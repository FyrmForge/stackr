package service_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/planfile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// One admin makes the dev tier's default direct while another clears the
// tailscale pick of the address in it. Alone, each change is harmless (the
// pick keeps it private; the default keeps it private); together they open
// it. The ingress lock lets one land and makes the other see the address, so
// exactly one succeeds and the other is asked.
func TestTwoAdminsCannotTogetherOpenAnAddress(t *testing.T) {
	ctx := context.Background()
	r, host := filesRig(t)
	must(t, r.env.Store.Domains.Delete(ctx, host+"b"))
	d, err := r.env.Store.Domains.Get(ctx, host+"a")
	must(t, err)
	d.TileIngress, d.ContainerPort = "tailscale", 80
	must(t, r.env.Store.Domains.Update(ctx, d))
	// each guard waits a moment for the other admin to pass its own, which
	// only happens when nothing orders the two changes
	var mu sync.Mutex
	passed := 0
	r.env.Orch.AfterGuardForTest(func() {
		mu.Lock()
		passed++
		mu.Unlock()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			mu.Lock()
			n := passed
			mu.Unlock()
			if n >= 2 {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	})
	errsOf := make([]error, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, errsOf[0] = r.env.Orch.SetTierIngress(ctx, r.org, "dev", "direct", "")
	}()
	go func() {
		defer wg.Done()
		_, errsOf[1] = r.env.Orch.SetDomainTileIngress(ctx, host+"a", "")
	}()
	wg.Wait()
	ok, asked := 0, 0
	for _, err := range errsOf {
		var cn *service.ConfirmNeeded
		switch {
		case err == nil:
			ok++
		case errors.As(err, &cn) && strings.Contains(strings.Join(cn.Lines(), "\n"), host):
			asked++
		default:
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if ok != 1 || asked != 1 {
		t.Fatalf("landed %d, asked %d; want one of each", ok, asked)
	}
	p, err := r.env.Orch.IngressPlanForTest(ctx)
	must(t, err)
	if !p.Hosts[host].Private {
		t.Error("the address opened without anyone being asked")
	}
}

// Renaming a domain resource moves the auto hosts under it to the new name:
// out of a private managed domain they open, so the rename names them and needs the
// code; a stale code and no code change nothing.
func TestRenameDomainResourceNamesTheHostsItOpens(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	z := newZoneRig(t)
	st, err := z.env.Store.Stacks.Get(ctx, z.tile.Stack)
	must(t, err)
	res, err := z.env.Orch.CreateDomainResource(ctx, "org", st.OrgID, "sub.acme.dev", false, "")
	must(t, err)
	auto, err := z.env.Orch.AttachDomain(ctx, z.tile.ID, service.DomainSpec{Auto: true})
	must(t, err)
	if !z.private(t, auto.Host) {
		t.Fatalf("setup: %s is not private", auto.Host)
	}
	_, err = z.env.Orch.RenameDomainResource(ctx, res.ID, "sub.elsewhere.org")
	var cn *service.ConfirmNeeded
	if !errors.As(err, &cn) || !strings.Contains(strings.Join(cn.Lines(), "\n"), "sub.elsewhere.org") {
		t.Fatalf("rename = %v, want ConfirmNeeded naming the new host", err)
	}
	if _, err := z.env.Orch.RenameDomainResource(ctx, res.ID, "sub.elsewhere.org", "deadbeef"); !errors.As(err, &cn) {
		t.Fatalf("rename with a wrong code = %v, want ConfirmNeeded", err)
	}
	if got, err := z.env.Store.Domains.Get(ctx, auto.ID); err != nil || got.Host != auto.Host {
		t.Fatalf("row %+v %v, want it untouched", got, err)
	}
	if _, err := z.env.Orch.RenameDomainResource(ctx, res.ID, "sub.elsewhere.org", cn.Code); err != nil {
		t.Fatal(err)
	}
	if got, err := z.env.Store.Domains.Get(ctx, auto.ID); err != nil || !strings.HasSuffix(got.Host, "sub.elsewhere.org") {
		t.Fatalf("row %+v %v, want it on elsewhere.org", got, err)
	}
}

// A server file that renames an instance domain names the addresses the
// rename opens in its plan, and its approval asks for the confirm.
func TestServerFileDomainRenameNamesTheAddressesItOpens(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	z := newZoneRig(t)
	_, err := z.env.Orch.CreateDomainResource(ctx, "instance", "", "sub.acme.dev", false, "")
	must(t, err)
	auto, err := z.env.Orch.AttachDomain(ctx, z.tile.ID, service.DomainSpec{Auto: true})
	must(t, err)
	if !strings.HasSuffix(auto.Host, "sub.acme.dev") || !z.private(t, auto.Host) {
		t.Fatalf("setup: auto host %s, want a private one under sub.acme.dev", auto.Host)
	}
	out, err := z.env.Orch.ExportServerConfig(ctx)
	must(t, err)
	file := strings.Replace(string(out), "  - host: sub.acme.dev\n", "  - host: sub.elsewhere.org\n    from: sub.acme.dev\n", 1)
	if file == string(out) {
		t.Fatalf("the export has no sub.acme.dev entry:\n%s", out)
	}
	in := []byte(file)
	pv, err := z.env.Orch.PreviewServerConfig(ctx, in)
	must(t, err)
	var impact string
	for _, c := range pv.Changes {
		impact += c.Impact
	}
	if len(pv.Blockers) > 0 || !strings.Contains(impact, "elsewhere.org") || !strings.Contains(impact, "public") {
		t.Fatalf("blockers %v, impact %q: want the opened address named", pv.Blockers, impact)
	}
	pl, err := z.env.Orch.PlanServerFile(ctx, in)
	must(t, err)
	if _, err := z.env.Orch.ApproveServerPlan(ctx, pl.ID, service.ApproveOpts{}); !isConflict(err) {
		t.Fatalf("approve without the confirm = %v, want Conflict", err)
	}
}

// A PR env row that names a private ingress for an address another env
// serves publicly must not take that site private: a PR env has no one to ask.
func TestPREnvRowCannotTakeASharedAddressPrivate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := newCutRig(t)
	ns, err := r.env.Store.Nodes.List(ctx)
	must(t, err)
	must(t, r.env.Store.Environments.Create(ctx, store.Environment{
		NodeID: ns[0].ID, ID: "pr8", StackID: r.dev.Stack, Name: "pr-8", Slug: "pr-8", Type: "ephemeral", Settings: "{}",
		Network: "n8", FromKind: "branch", FromBranch: "feat", CreatedAt: time.Now(),
	}))
	tl, err := r.env.Orch.CreateTile(ctx, service.Tile{StackID: r.dev.Stack, EnvironmentID: "pr8", Name: "pr", Kind: "image", ImageRef: "nginx:1", ContainerPort: 80})
	must(t, err)
	r.env.Domain(t, r.dev.ID, "shared.acme.dev")
	if r.want(t, "shared.acme.dev").Private {
		t.Fatal("setup: the address is private")
	}
	_, err = r.env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: "shared.acme.dev", Path: "/pr", TileIngress: "tailscale"})
	if err == nil || !strings.Contains(err.Error(), "a PR env cannot change who can reach it") {
		t.Fatalf("err = %v, want the plain refusal", err)
	}
	if r.want(t, "shared.acme.dev").Private {
		t.Error("the PR row took the address private")
	}
}

// A hand edit that takes an address private is quiet only when the address
// has no other rows: with rows in other tiles or envs the person changes
// more than they look at, so they are asked.
func TestHandEditOfASharedAddressGoingPrivateAsks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := newCutRig(t)
	other, err := r.env.Orch.CreateTile(ctx, service.Tile{StackID: r.dev.Stack, EnvironmentID: r.dev.Env, Name: "web2", Kind: "image", ImageRef: "nginx:1", ContainerPort: 80})
	must(t, err)
	a := r.env.Domain(t, r.dev.ID, "shared2.acme.dev")
	must(t, r.env.Store.Domains.Create(ctx, store.Domain{ID: "shared2b", TileID: other.ID, Host: "shared2.acme.dev", Path: "/b", HTTPS: true, ProxyJSON: "{}", CreatedAt: time.Now()}))
	r.env.Domain(t, r.dev.ID, "solo.acme.dev")
	solo, err := r.env.Store.Domains.ListByTile(ctx, r.dev.ID)
	must(t, err)
	var soloID string
	for _, d := range solo {
		if d.Host == "solo.acme.dev" {
			soloID = d.ID
		}
	}
	for _, id := range []string{a, soloID} {
		d, err := r.env.Store.Domains.Get(ctx, id)
		must(t, err)
		d.ContainerPort = 80
		must(t, r.env.Store.Domains.Update(ctx, d))
	}
	_, err = r.env.Orch.SetDomainTileIngress(ctx, a, "tailscale")
	var cn *service.ConfirmNeeded
	if !errors.As(err, &cn) {
		t.Fatalf("shared address going private = %v, want ConfirmNeeded", err)
	}
	if _, err := r.env.Orch.SetDomainTileIngress(ctx, soloID, "tailscale"); err != nil {
		t.Fatalf("a sole row going private = %v, want it quiet", err)
	}
}

// Moving the root domain in the settings renames the instance domain: the
// addresses it opens are named and need the code, on the settings road too.
func TestRootDomainSettingNamesTheAddressesItOpens(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	z := newZoneRig(t)
	_, err := z.env.Orch.CreateDomainResource(ctx, "instance", "", "sub.acme.dev", false, "")
	must(t, err)
	must(t, z.env.Orch.SetSetting(ctx, "root_domain", "sub.acme.dev"))
	auto, err := z.env.Orch.AttachDomain(ctx, z.tile.ID, service.DomainSpec{Auto: true})
	must(t, err)
	if !strings.HasSuffix(auto.Host, "sub.acme.dev") || !z.private(t, auto.Host) {
		t.Fatalf("setup: auto host %s, want a private one under sub.acme.dev", auto.Host)
	}
	err = z.env.Orch.SetSetting(ctx, "root_domain", "sub.elsewhere.org")
	var cn *service.ConfirmNeeded
	if !errors.As(err, &cn) || !strings.Contains(strings.Join(cn.Lines(), "\n"), "sub.elsewhere.org") {
		t.Fatalf("setting = %v, want ConfirmNeeded naming the new host", err)
	}
	if v, _ := z.env.Orch.Setting(ctx, "root_domain"); v != "sub.acme.dev" {
		t.Fatalf("root_domain = %q after the refusal", v)
	}
	if err := z.env.Orch.SetSetting(ctx, "root_domain", "sub.elsewhere.org", "deadbeef"); !errors.As(err, &cn) {
		t.Fatalf("wrong code = %v, want ConfirmNeeded", err)
	}
	must(t, z.env.Orch.SetSetting(ctx, "root_domain", "sub.elsewhere.org", cn.Code))
	if got, err := z.env.Store.Domains.Get(ctx, auto.ID); err != nil || !strings.HasSuffix(got.Host, "sub.elsewhere.org") {
		t.Fatalf("row %+v %v, want it on sub.elsewhere.org", got, err)
	}
}

// An approved org file apply opens only what its plan showed. Another
// admin's change that lands between the compare and the first step would
// open a host the approver never saw: the apply stops and nothing opens.
func TestOrgFileApplyStopsOnAHostThatChangedAfterTheCompare(t *testing.T) {
	ctx := context.Background()
	r, host := filesRig(t)
	r.orgFile(t, "version: 1\norg: acme\ntiers:\n  dev: {locked: false, tile_ingress: direct}\n  prod: {tile_ingress: direct}\n")
	r.bind(t, false)
	pl := r.plans(t)[0]
	devEnv, err := r.env.Orch.Stacks(ctx, r.org)
	must(t, err)
	tiles, err := r.env.Store.Tiles.ListByStack(ctx, devEnv[0].ID)
	must(t, err)
	const late = "late.example.com"
	r.env.Orch.AfterCompareForTest(func() {
		// a private address in the dev tier joins after the compare
		must(t, r.env.Store.Domains.Create(ctx, store.Domain{ID: "late", TileID: tiles[0].ID, Host: late, Path: "/", HTTPS: true, ProxyJSON: "{}", CreatedAt: time.Now()}))
	})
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
	if p.Status != "error" || !strings.Contains(p.Error, late) || !strings.Contains(p.Error, "Plan again") {
		t.Fatalf("plan = %s %q, want it stopped naming %s", p.Status, p.Error, late)
	}
	ip, err := r.env.Orch.IngressPlanForTest(ctx)
	must(t, err)
	for _, h := range []string{host, late} {
		if !ip.Hosts[h].Private {
			t.Errorf("%s opened although the apply stopped", h)
		}
	}
}

// The same for a server file: a private address that joins the managed
// domain after the compare is not in the approved lines, so the apply stops.
func TestServerFileApplyStopsOnAHostThatChangedAfterTheCompare(t *testing.T) {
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
	pl, err := env.Orch.PlanServerFile(ctx, in)
	must(t, err)
	const late = "late.acme.dev"
	env.Orch.AfterCompareForTest(func() {
		_, err := env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: late})
		must(t, err)
	})
	if _, err := env.Orch.ApproveServerPlan(ctx, pl.ID, service.ApproveOpts{Confirm: true}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the plan stops", func() bool {
		p, err := env.Orch.ServerPlan(ctx, pl.ID)
		must(t, err)
		return p.Status == "error" || p.Status == "applied"
	})
	p, err := env.Orch.ServerPlan(ctx, pl.ID)
	must(t, err)
	if p.Status != "error" || !strings.Contains(p.Error, late) {
		t.Fatalf("plan = %s %q, want it stopped naming %s", p.Status, p.Error, late)
	}
	ip, err := env.Orch.IngressPlanForTest(ctx)
	must(t, err)
	for _, h := range []string{"shop.acme.dev", late} {
		if !ip.Hosts[h].Private {
			t.Errorf("%s opened although the apply stopped", h)
		}
	}
}

// A trusted step may open only the hosts the plan's changes carry as data.
// A host the plan showed as becoming private is in its words but not in its
// Opens: a step that opens it is stopped.
func TestTrustedStepOpensOnlyWhatThePlanCarries(t *testing.T) {
	ctx := context.Background()
	r, host := filesRig(t)
	both := service.HostChange{OrgID: r.org, Tiers: map[string]*string{"dev": new(string), "prod": new(string)}}
	shown := planfile.Plan{Changes: []planfile.Change{{
		Kind: "tier-ingress", Tile: "dev", Impact: "1 address(es) move between public and private: " + host + " becomes private",
		Opens: "other.example.com",
	}}}
	err := r.env.Orch.GuardTrustedForTest(ctx, shown, both)
	if _, ok := errs.IsConflict(err); !ok || !strings.Contains(err.Error(), host) {
		t.Fatalf("a step opening %s, shown only as becoming private = %v, want it stopped", host, err)
	}
	shown.Changes[0].Opens = host
	if err := r.env.Orch.GuardTrustedForTest(ctx, shown, both); err != nil {
		t.Fatalf("a step opening %s, carried as data = %v, want it to pass", host, err)
	}
	if err := r.env.Orch.GuardTrustedForTest(ctx, planfile.Plan{}, both); err == nil {
		t.Fatal("a plan with no Opens let a step open a host")
	}
}

// A root move confirmed for one root is refused when the root is another by
// the time it is made: the yes was for a move that no longer exists.
func TestRootMoveIsRefusedWhenTheRootIsNotTheOneConfirmed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	z := newZoneRig(t)
	_, err := z.env.Orch.CreateDomainResource(ctx, "instance", "", "sub.acme.dev", false, "")
	must(t, err)
	must(t, z.env.Orch.SetSetting(ctx, "root_domain", "sub.acme.dev"))
	err = z.env.Orch.SetSettings(service.WithRootFrom(ctx, "old.acme.dev"), map[string]string{"root_domain": "sub.elsewhere.org"})
	if err == nil {
		t.Fatal("a move confirmed for another root went in")
	}
	var cn *service.ConfirmNeeded
	if errors.As(err, &cn) {
		t.Fatalf("err = %v, want the refusal of the stale move, not the ask", err)
	}
	if v, _ := z.env.Orch.Setting(ctx, "root_domain"); v != "sub.acme.dev" {
		t.Errorf("root_domain = %q", v)
	}
}
