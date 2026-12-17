package service_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// filesRig is an org with tiers dev and prod, both private by default, and
// one address, app.example.com, held by a tile in each tier's env.
func filesRig(t *testing.T) (orgRig, string) {
	t.Helper()
	ctx := context.Background()
	r := newOrgRig(t)
	dev := r.env.Tile(t, r.org)
	prod, err := r.env.Orch.CreateEnv(ctx, dev.Stack, "prod", service.EnvSpec{Type: "static", FromKind: "branch", FromBranch: "main"})
	must(t, err)
	tl, err := r.env.Orch.CreateTile(ctx, service.Tile{StackID: dev.Stack, EnvironmentID: prod.ID, Name: "web", Kind: "image", ImageRef: "nginx:1", ContainerPort: 80})
	must(t, err)
	for _, sl := range []string{"dev", "prod"} {
		tr, err := r.env.Orch.CreateTier(ctx, r.org, sl)
		must(t, err)
		tr.TileIngress = "tailscale"
		must(t, r.env.Store.Tiers.Update(ctx, tr))
	}
	const host = "app.example.com"
	for i, tile := range []string{dev.ID, tl.ID} {
		must(t, r.env.Store.Domains.Create(ctx, store.Domain{ID: host + string(rune('a'+i)), TileID: tile, Host: host, Path: "/" + string(rune('a'+i)), HTTPS: true, ProxyJSON: "{}", CreatedAt: time.Now()}))
	}
	return r, host
}

// Two tiers that share an address and change together in one org file are
// one change: the plan checks the end state, names the address, and the
// approve applies it (C8). A set that grew after the plan is refused.
func TestOrgFileTiersSharingAHostChangeTogether(t *testing.T) {
	ctx := context.Background()
	r, host := filesRig(t)
	r.orgFile(t, "version: 1\norg: acme\ntiers:\n  dev: {locked: false, tile_ingress: direct}\n  prod: {tile_ingress: direct}\n")
	r.bind(t, false)
	pl := r.plans(t)[0]
	if pl.Status != "pending" || !strings.Contains(pl.Plan, "move between public and private: "+host+" becomes public") {
		t.Fatalf("plan %s: status %s, plan:\n%s", pl.ID, pl.Status, pl.Plan)
	}
	if _, err := r.env.Orch.ApproveOrgPlan(ctx, pl.ID, service.ApproveOpts{}); !isConflict(err) {
		t.Fatalf("approve without the confirm = %v, want Conflict", err)
	}
	if _, err := r.env.Orch.ApproveOrgPlan(ctx, pl.ID, service.ApproveOpts{Confirm: true}); err != nil {
		t.Fatal(err)
	}
	r.applied(t, pl.ID)
	p, err := r.env.Orch.IngressPlanForTest(ctx)
	must(t, err)
	if p.Hosts[host].Private {
		t.Error("the address is still private after the approved plan")
	}
}

// An approved plan whose address list grew before it ran does not run: the
// approver saw one list and gets a new plan.
func TestOrgFileApproveRefusesAGrownList(t *testing.T) {
	ctx := context.Background()
	r, host := filesRig(t)
	r.orgFile(t, "version: 1\norg: acme\ntiers:\n  dev: {locked: false, tile_ingress: direct}\n  prod: {tile_ingress: direct}\n")
	r.bind(t, false)
	pl := r.plans(t)[0]
	devEnv, err := r.env.Orch.Stacks(ctx, r.org)
	must(t, err)
	if len(devEnv) != 1 {
		t.Fatalf("stacks = %d", len(devEnv))
	}
	tiles, err := r.env.Store.Tiles.ListByStack(ctx, devEnv[0].ID)
	must(t, err)
	// another private address joins after the plan was read
	must(t, r.env.Store.Domains.Create(ctx, store.Domain{ID: "late", TileID: tiles[0].ID, Host: "late.example.com", Path: "/", HTTPS: true, ProxyJSON: "{}", CreatedAt: time.Now()}))
	if _, err := r.env.Orch.ApproveOrgPlan(ctx, pl.ID, service.ApproveOpts{Confirm: true}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the plan stops", func() bool {
		p, err := r.env.Orch.OrgPlan(ctx, pl.ID)
		must(t, err)
		return p.Status == "error" || p.Status == "applied"
	})
	p, err := r.env.Orch.OrgPlan(ctx, pl.ID)
	must(t, err)
	if p.Status != "error" || !strings.Contains(p.Error, "plan again") {
		t.Fatalf("plan = %s %q, want the grown list refused", p.Status, p.Error)
	}
	ip, err := r.env.Orch.IngressPlanForTest(ctx)
	must(t, err)
	if !ip.Hosts[host].Private {
		t.Error("the address opened although the plan was refused")
	}
}

// A PR env has no one to ask: a row there that would open a private address
// is refused with a plain reason, and the address stays closed.
func TestPREnvRowCannotOpenAnAddress(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := newCutRig(t)
	ns, err := r.env.Store.Nodes.List(ctx)
	must(t, err)
	must(t, r.env.Store.Environments.Create(ctx, store.Environment{
		NodeID: ns[0].ID, ID: "pr7", StackID: r.dev.Stack, Name: "pr-7", Slug: "pr-7", Type: "ephemeral", Settings: "{}",
		Network: "n7", FromKind: "branch", FromBranch: "feat", CreatedAt: time.Now(),
	}))
	tl, err := r.env.Orch.CreateTile(ctx, service.Tile{StackID: r.dev.Stack, EnvironmentID: "pr7", Name: "pr", Kind: "image", ImageRef: "nginx:1", ContainerPort: 80})
	must(t, err)
	r.env.Domain(t, tl.ID, "pr7.acme.dev")
	o, err := r.env.Store.Orgs.Get(ctx, r.org)
	must(t, err)
	o.PRTileIngress = "tailscale"
	must(t, r.env.Store.Orgs.Update(ctx, o))
	if !r.want(t, "pr7.acme.dev").Private {
		t.Fatal("setup: the PR address is not private")
	}
	_, err = r.env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: "pr7.acme.dev", Path: "/x", TileIngress: "direct"})
	if err == nil || !strings.Contains(err.Error(), "a PR env cannot change who can reach it") || !strings.Contains(err.Error(), "pr7.acme.dev") {
		t.Fatalf("err = %v, want the plain refusal naming the address", err)
	}
	if !r.want(t, "pr7.acme.dev").Private {
		t.Error("the PR address opened")
	}
}

// An address whose connection is broken cannot be resolved, so a change of
// its own org refuses instead of guessing it is direct (B7). Nothing is
// written.
func TestBrokenConnectionRefusesAChangeOfItsOrg(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := newPlanRig(t)
	r.env.Domain(t, r.dev.ID, "shop.acme.dev")
	c, err := r.env.Store.Connectors.Get(ctx, r.conn)
	must(t, err)
	c.Kind = "gone"
	must(t, r.env.Store.Connectors.Update(ctx, c))
	_, err = r.env.Orch.SetTierIngress(ctx, r.org, "dev", "direct", "")
	if err == nil || !strings.Contains(err.Error(), "could not be checked") {
		t.Fatalf("err = %v, want the refusal", err)
	}
	tr, err := r.env.Store.Tiers.GetBySlug(ctx, r.org, "dev")
	must(t, err)
	if tr.TileIngress != "" {
		t.Errorf("the default was written: %q", tr.TileIngress)
	}
}

// A server file that moves a managed domain off a private default names each
// address it opens in the plan, and an auto apply needs the approver's confirm.
func TestServerFileDomainDefaultNamesTheAddressesItOpens(t *testing.T) {
	ctx := context.Background()
	env, tl, _, _ := ingressRig(t)
	_, err := env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: "shop.acme.dev"})
	must(t, err)
	zone, err := env.Store.DNSDomains.GetByName(ctx, "acme.dev")
	must(t, err)
	must(t, env.Store.DNSDomains.SetTileIngress(ctx, zone.ID, "tailscale"))
	out, err := env.Orch.ExportServerConfig(ctx)
	must(t, err)
	in := []byte(strings.Replace(string(out), "tile_ingress: tailscale", "tile_ingress: proxy", 1))
	pv, err := env.Orch.PreviewServerConfig(ctx, in)
	must(t, err)
	var impact string
	for _, c := range pv.Changes {
		impact += c.Impact
	}
	if len(pv.Blockers) > 0 || !strings.Contains(impact, "shop.acme.dev") {
		t.Fatalf("blockers %v, impact %q: want shop.acme.dev named", pv.Blockers, impact)
	}
	pl, err := env.Orch.PlanServerFile(ctx, in)
	must(t, err)
	if _, err := env.Orch.ApproveServerPlan(ctx, pl.ID, service.ApproveOpts{}); !isConflict(err) {
		t.Fatalf("approve without the confirm = %v, want Conflict", err)
	}
}

// An org file that renames a tier and changes its ingress in one commit is two
// steps: the rename gives the envs already named like it the old default, the
// ingress then changes it. The plan carries each step's own addresses, so the
// approve does not stop halfway on one the second row never named.
func TestOrgFileTierRenameAndIngressChangeApplies(t *testing.T) {
	ctx := context.Background()
	r := newOrgRig(t)
	dev := r.env.Tile(t, r.org)
	prod, err := r.env.Orch.CreateEnv(ctx, dev.Stack, "prod", service.EnvSpec{Type: "static", FromKind: "branch", FromBranch: "main"})
	must(t, err)
	tl, err := r.env.Orch.CreateTile(ctx, service.Tile{StackID: dev.Stack, EnvironmentID: prod.ID, Name: "web", Kind: "image", ImageRef: "nginx:1", ContainerPort: 80})
	must(t, err)
	const host = "app.example.com"
	must(t, r.env.Store.Domains.Create(ctx, store.Domain{ID: "app", TileID: tl.ID, Host: host, Path: "/", HTTPS: true, ProxyJSON: "{}", CreatedAt: time.Now()}))
	st, err := r.env.Orch.CreateTier(ctx, r.org, "stage")
	must(t, err)
	st.TileIngress = "tailscale"
	must(t, r.env.Store.Tiers.Update(ctx, st))
	r.orgFile(t, "version: 1\norg: acme\ntiers:\n  prod: {locked: true, tile_ingress: direct}\nmoved:\n  - from: tier.stage\n    to: tier.prod\n")
	r.bind(t, false)
	pl := r.plans(t)[0]
	if !strings.Contains(pl.Plan, host+" becomes public") {
		t.Fatalf("the ingress row does not carry %s opening:\n%s", host, pl.Plan)
	}
	if _, err := r.env.Orch.ApproveOrgPlan(ctx, pl.ID, service.ApproveOpts{Confirm: true}); err != nil {
		t.Fatal(err)
	}
	r.applied(t, pl.ID)
	p, err := r.env.Orch.IngressPlanForTest(ctx)
	must(t, err)
	if p.Hosts[host].Private {
		t.Error("the file says direct, the address is still private")
	}
}
