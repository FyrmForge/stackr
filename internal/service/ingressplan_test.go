package service_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

func strp(s string) *string { return &s }

// planRig is ingressRig with tiers dev and prod, a dev tile (shop.acme.dev)
// and a prod tile in the same stack.
type planRig struct {
	env       *servicetest.Env
	dev, prod servicetest.Tile
	org, conn string
}

func newPlanRig(t *testing.T, opts ...service.Option) planRig {
	t.Helper()
	env, dev, conn, org := ingressRig(t, opts...)
	ctx := context.Background()
	for _, sl := range []string{"dev", "prod"} {
		if _, err := env.Orch.CreateTier(ctx, org, sl); err != nil {
			t.Fatal(err)
		}
	}
	en, err := env.Orch.CreateEnv(ctx, dev.Stack, "prod", service.EnvSpec{Type: "static", FromKind: "branch", FromBranch: "main"})
	if err != nil {
		t.Fatal(err)
	}
	tl, err := env.Orch.CreateTile(ctx, service.Tile{StackID: dev.Stack, EnvironmentID: en.ID, Name: "web", Kind: "image", ImageRef: "nginx:1", ContainerPort: 80})
	if err != nil {
		t.Fatal(err)
	}
	return planRig{env, dev, servicetest.Tile{Stack: dev.Stack, Env: en.ID, ID: tl.ID}, org, conn}
}

func (r planRig) tierDefault(t *testing.T, slug, ing string) {
	t.Helper()
	ctx := context.Background()
	tr, err := r.env.Store.Tiers.GetBySlug(ctx, r.org, slug)
	if err != nil {
		t.Fatal(err)
	}
	tr.TileIngress = ing
	if err := r.env.Store.Tiers.Update(ctx, tr); err != nil {
		t.Fatal(err)
	}
}

// twin seeds a second row of host on the tile (another path).
func (r planRig) twin(t *testing.T, tileID, host string) string {
	t.Helper()
	id := host + tileID
	must(t, r.env.Store.Domains.Create(context.Background(), store.Domain{ID: id, TileID: tileID, Host: host, Path: "/" + tileID, HTTPS: true, ProxyJSON: "{}", CreatedAt: time.Now()}))
	return id
}

func (r planRig) want(t *testing.T, host string) service.HostPolicy {
	t.Helper()
	p, err := r.env.Orch.IngressPlanForTest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	h, ok := p.Hosts[host]
	if !ok {
		t.Fatalf("host %s not in plan %+v", host, p)
	}
	return h
}

func TestIngressPlanLadder(t *testing.T) {
	t.Parallel()
	r := newPlanRig(t)
	ctx := context.Background()
	d, err := r.env.Orch.AttachDomain(ctx, r.dev.ID, service.DomainSpec{Host: "shop.acme.dev"})
	if err != nil {
		t.Fatal(err)
	}
	// nothing set: direct, public
	if h := r.want(t, "shop.acme.dev"); h.Want != "direct" || h.Source != "default" || !h.PublicRoute || !h.PublicRecords || h.PrivateRoute || h.SplitDNS || h.ConnectorID != "" {
		t.Errorf("nothing set: %+v", h)
	}
	// zone default
	if _, err := r.env.Orch.SetDNSDomainTileIngress(ctx, nil, r.conn, "acme.dev", "proxy"); err != nil {
		t.Fatal(err)
	}
	if h := r.want(t, "shop.acme.dev"); h.Want != "proxy" || h.Source != "zone" || h.ConnectorID != r.conn {
		t.Errorf("zone default: %+v", h)
	}
	// tier default beats the zone's
	r.tierDefault(t, "dev", "direct")
	if h := r.want(t, "shop.acme.dev"); h.Want != "direct" || h.Source != "tier" {
		t.Errorf("tier default: %+v", h)
	}
	v := viewOf(t, r.env, r.dev, d)
	if v.Picked != "direct" {
		t.Errorf("view picked %q, want the tier default", v.Picked)
	}
	// its own pick beats the tier's
	r.tierDefault(t, "dev", "proxy")
	if _, err := r.env.Orch.SetDomainTileIngress(ctx, d.ID, "direct"); err != nil {
		t.Fatal(err)
	}
	if h := r.want(t, "shop.acme.dev"); h.Want != "direct" || h.Source != "host" {
		t.Errorf("own pick: %+v", h)
	}
	if got, err := r.env.Orch.EffectiveIngress(ctx, r.org, "shop.acme.dev", "direct"); err != nil || got != "direct" {
		t.Errorf("effective with an own pick: %q %v", got, err)
	}
}

func TestIngressPlanTierDefaultReason(t *testing.T) {
	t.Parallel()
	r := newPlanRig(t)
	ctx := context.Background()
	d, err := r.env.Orch.AttachDomain(ctx, r.prod.ID, service.DomainSpec{Host: "www.acme.dev"})
	if err != nil {
		t.Fatal(err)
	}
	r.tierDefault(t, "prod", "proxy")
	if v := viewOf(t, r.env, r.prod, d); v.Picked != "proxy" || v.Why != "From tier prod." {
		t.Errorf("view = %+v", v)
	}
	if got, err := r.env.Orch.EffectiveIngress(ctx, r.org, "www.acme.dev", ""); err != nil || got != "proxy" {
		t.Errorf("effective = %q %v", got, err)
	}
}

func TestIngressPlanPREnvUsesOrgDefault(t *testing.T) {
	t.Parallel()
	r := newPlanRig(t)
	ctx := context.Background()
	ns, _ := r.env.Store.Nodes.List(ctx)
	must(t, r.env.Store.Environments.Create(ctx, store.Environment{
		NodeID: ns[0].ID, ID: "pr7", StackID: r.dev.Stack, Name: "pr-7", Slug: "pr-7", Type: "ephemeral", Settings: "{}",
		Network: "n7", FromKind: "branch", FromBranch: "feat", CreatedAt: time.Now(),
	}))
	tl, err := r.env.Orch.CreateTile(ctx, service.Tile{StackID: r.dev.Stack, EnvironmentID: "pr7", Name: "pr", Kind: "image", ImageRef: "nginx:1", ContainerPort: 80})
	if err != nil {
		t.Fatal(err)
	}
	r.env.Domain(t, tl.ID, "pr7.acme.dev")
	r.tierDefault(t, "dev", "proxy") // a tier default must not reach a PR env
	if h := r.want(t, "pr7.acme.dev"); h.Want != "direct" {
		t.Errorf("no pr default: %+v", h)
	}
	o, err := r.env.Store.Orgs.Get(ctx, r.org)
	must(t, err)
	o.PRTileIngress = "proxy"
	must(t, r.env.Store.Orgs.Update(ctx, o))
	if h := r.want(t, "pr7.acme.dev"); h.Want != "proxy" || h.Source != "pr" {
		t.Errorf("pr default: %+v", h)
	}
}

func TestIngressPlanGeneration(t *testing.T) {
	t.Parallel()
	r := newPlanRig(t)
	ctx := context.Background()
	if _, err := r.env.Orch.AttachDomain(ctx, r.dev.ID, service.DomainSpec{Host: "shop.acme.dev"}); err != nil {
		t.Fatal(err)
	}
	gen := func() service.HostPlan {
		p, err := r.env.Orch.IngressPlanForTest(ctx)
		if err != nil || !p.Complete {
			t.Fatalf("plan %+v %v", p, err)
		}
		return p
	}
	a, b := gen(), gen()
	if a.Generation == "" || a.Generation != b.Generation {
		t.Errorf("generation not stable: %q %q", a.Generation, b.Generation)
	}
	r.tierDefault(t, "dev", "proxy")
	c := gen()
	if c.Generation == a.Generation {
		t.Error("generation did not change with the want")
	}
	if a.Panel != nil {
		t.Error("panel in plan while the setting is off")
	}
	must(t, r.env.Orch.SetSetting(ctx, "panel_domain", "stkr.acme.dev"))
	must(t, r.env.Store.Settings.Set(ctx, "panel_tailscale", "true")) // no connector here: SetSetting refuses it
	d := gen()
	if d.Panel == nil || d.Panel.Host != "stkr.acme.dev" || d.Generation == c.Generation {
		t.Errorf("panel plan = %+v", d)
	}
}

func TestIngressPlanFailedLookupIsIncomplete(t *testing.T) {
	t.Parallel()
	r := newPlanRig(t)
	ctx := context.Background()
	r.env.Domain(t, r.dev.ID, "shop.acme.dev")
	r.env.Domain(t, r.dev.ID, "away.example.org") // outside every managed domain
	c, err := r.env.Store.Connectors.Get(ctx, r.conn)
	must(t, err)
	c.Kind = "gone" // a connection whose kind is not loaded
	must(t, r.env.Store.Connectors.Update(ctx, c))
	p, err := r.env.Orch.IngressPlanForTest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if p.Complete {
		t.Error("plan complete with a failed lookup")
	}
	if _, ok := p.Hosts["shop.acme.dev"]; ok {
		t.Error("failed host assumed in the plan")
	}
	if h, ok := p.Hosts["away.example.org"]; !ok || h.Want != "direct" {
		t.Error("healthy host missing")
	}
}

func TestCheckHostConflicts(t *testing.T) {
	t.Parallel()
	r := newPlanRig(t)
	ctx := context.Background()
	r.env.Domain(t, r.dev.ID, "shared.acme.dev")
	r.twin(t, r.prod.ID, "shared.acme.dev")
	proxy := strp("proxy")
	conflict := func(c service.HostChange) error {
		err := r.env.Orch.CheckHostConflictsForTest(ctx, c)
		if err != nil {
			if _, ok := errs.IsConflict(err); !ok {
				t.Errorf("not a conflict: %v", err)
			}
		}
		return err
	}
	if err := conflict(service.HostChange{OrgID: r.org, Tiers: map[string]*string{"dev": proxy}}); err == nil || !strings.Contains(err.Error(), "shared.acme.dev") {
		t.Errorf("one tier set: err = %v", err)
	}
	if err := conflict(service.HostChange{OrgID: r.org, Tiers: map[string]*string{"dev": proxy, "prod": proxy}}); err != nil {
		t.Errorf("both tiers alike: %v", err)
	}
	if err := conflict(service.HostChange{OrgID: r.org}); err != nil {
		t.Errorf("no change: %v", err)
	}
	// a tier renamed away takes its default with it
	r.tierDefault(t, "dev", "proxy")
	r.tierDefault(t, "prod", "proxy")
	if err := conflict(service.HostChange{OrgID: r.org, Tiers: map[string]*string{"prod": nil, "live": proxy}}); err == nil {
		t.Error("env prod left with no tier: want a conflict")
	}
	// an env renamed into a tier of another default
	if err := conflict(service.HostChange{OrgID: r.org, Envs: map[string]string{r.prod.Env: "staging"}}); err == nil {
		t.Error("env renamed out of its tier: want a conflict")
	}
	// rows an import adds
	if err := conflict(service.HostChange{OrgID: r.org, Rows: []service.HostRow{{Host: "Shared.acme.dev.", EnvSlug: "dev"}}}); err != nil {
		t.Errorf("import row in a tier alike: %v", err)
	}
	if err := conflict(service.HostChange{OrgID: r.org, Rows: []service.HostRow{{Host: "shared.acme.dev", EnvSlug: "nowhere"}}}); err == nil {
		t.Error("import row off every tier: want a conflict")
	}
	// the PR default
	if err := conflict(service.HostChange{OrgID: r.org, PR: proxy, Rows: []service.HostRow{{Host: "shared.acme.dev", EnvSlug: "pr-1", PR: true}}}); err != nil {
		t.Errorf("pr row alike: %v", err)
	}
	// its own pick: never a conflict
	d := r.env.Domain(t, r.dev.ID, "own.acme.dev")
	r.twin(t, r.prod.ID, "own.acme.dev")
	row, _ := r.env.Store.Domains.Get(ctx, d)
	row.TileIngress = "direct"
	must(t, r.env.Store.Domains.Update(ctx, row))
	r.tierDefault(t, "dev", "")
	r.tierDefault(t, "prod", "")
	if err := conflict(service.HostChange{OrgID: r.org, Tiers: map[string]*string{"dev": proxy}}); err == nil || strings.Contains(err.Error(), "own.acme.dev") {
		t.Errorf("host with its own pick: err = %v", err)
	}
}

func TestPlanFlipsFindsNothingWhileNoIngressIsPrivate(t *testing.T) {
	t.Parallel()
	r := newPlanRig(t)
	r.env.Domain(t, r.dev.ID, "shop.acme.dev")
	flips, err := r.env.Orch.PlanFlipsForTest(context.Background(), service.HostChange{OrgID: r.org, Tiers: map[string]*string{"dev": strp("proxy")}})
	if err != nil || len(flips) != 0 {
		t.Errorf("flips = %+v %v", flips, err)
	}
}
