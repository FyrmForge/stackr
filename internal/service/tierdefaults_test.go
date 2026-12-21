package service_test

import (
	"context"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
)

func tierIngress(t *testing.T, r planRig, slug string) string {
	t.Helper()
	tr, err := r.env.Orch.TierBySlug(context.Background(), r.org, slug)
	if err != nil {
		t.Fatal(err)
	}
	return tr.TileIngress
}

// A tier default must be a name every managed address it covers is offered;
// addresses outside a managed domain, or with their own pick, are not asked.
func TestSetTierIngressChecksCoveredHosts(t *testing.T) {
	t.Parallel()
	r := newPlanRig(t)
	ctx := context.Background()
	set := func(slug, name string) error {
		_, err := r.env.Orch.SetTierIngress(ctx, r.org, slug, name, "")
		return err
	}
	if err := set("dev", "proxy"); err != nil || tierIngress(t, r, "dev") != "proxy" {
		t.Fatalf("no address yet: %v, %q", err, tierIngress(t, r, "dev"))
	}
	r.env.Domain(t, r.dev.ID, "shop.acme.dev")
	r.env.Domain(t, r.dev.ID, "plain.example.org") // not managed: not asked
	if err := set("dev", "bogus"); err == nil || !strings.Contains(err.Error(), "Unknown tile ingress") {
		t.Errorf("bogus name: %v", err)
	}
	if tierIngress(t, r, "dev") != "proxy" {
		t.Error("a refused default was stored")
	}
	if err := set("dev", " Proxy "); err != nil || tierIngress(t, r, "dev") != "proxy" {
		t.Errorf("normalised name: %v, %q", err, tierIngress(t, r, "dev"))
	}
	// too deep for the offer (one label below the zone)
	r.env.Domain(t, r.prod.ID, "a.b.acme.dev")
	if err := set("prod", "proxy"); err == nil {
		t.Error("a name too deep for the ingress was accepted")
	}
	// an address with its own pick is not covered
	d, err := r.env.Orch.AttachDomain(ctx, r.prod.ID, service.DomainSpec{Host: "own.acme.dev", TileIngress: "direct"})
	must(t, err)
	_ = d
	must(t, set("dev", ""))
	if tierIngress(t, r, "dev") != "" {
		t.Error("clear left the default")
	}
	if _, err := r.env.Orch.SetTierIngress(ctx, r.org, "nope", "proxy", ""); err == nil {
		t.Error("an unknown tier took a default")
	}
}

// One host keeps one ingress: a default that would give the rows of a host
// different ones is refused, unless the host names its own.
func TestSetTierIngressRefusesConflict(t *testing.T) {
	t.Parallel()
	r := newPlanRig(t)
	ctx := context.Background()
	r.env.Domain(t, r.dev.ID, "shared.acme.dev")
	r.twin(t, r.prod.ID, "shared.acme.dev")
	_, err := r.env.Orch.SetTierIngress(ctx, r.org, "dev", "proxy", "")
	if _, ok := errs.IsConflict(err); !ok || !strings.Contains(err.Error(), "shared.acme.dev") {
		t.Fatalf("one tier set: %v", err)
	}
	if tierIngress(t, r, "dev") != "" {
		t.Error("a refused default was stored")
	}
	must(t, r.env.Orch.SetPRIngress(ctx, r.org, "proxy", ""))
	// an env renamed out of its tier would split the host
	r.tierDefault(t, "dev", "proxy")
	r.tierDefault(t, "prod", "proxy")
	if _, _, err := r.env.Orch.RenameEnv(ctx, r.prod.Env, "staging"); err == nil || !strings.Contains(err.Error(), "shared.acme.dev") {
		t.Errorf("env rename: %v", err)
	}
	// into a tier of the same default it is fine
	r.tierDefault(t, "prod", "proxy")
	if _, _, err := r.env.Orch.RenameEnv(ctx, r.prod.Env, "prod"); err != nil {
		t.Errorf("same slug: %v", err)
	}
}

func TestSetPRIngress(t *testing.T) {
	t.Parallel()
	r := newPlanRig(t)
	ctx := context.Background()
	must(t, r.env.Orch.SetPRIngress(ctx, r.org, "Proxy", ""))
	og, err := r.env.Store.Orgs.Get(ctx, r.org)
	if err != nil || og.PRTileIngress != "proxy" {
		t.Fatalf("pr default = %q, %v", og.PRTileIngress, err)
	}
	must(t, r.env.Orch.SetPRIngress(ctx, r.org, "", ""))
	if og, _ = r.env.Store.Orgs.Get(ctx, r.org); og.PRTileIngress != "" {
		t.Error("clear left the default")
	}
}

func TestConfirmNeededMessage(t *testing.T) {
	e := &service.ConfirmNeeded{Flips: []service.IngressFlip{{Host: "a.acme.dev"}, {Host: "b.acme.dev", ToPrivate: true}}}
	if got := e.Error(); !strings.Contains(got, "a.acme.dev becomes public") || !strings.Contains(got, "b.acme.dev becomes private") {
		t.Errorf("message = %q", got)
	}
}

// The org file sets tier defaults and the PR default, and exports them back.
func TestOrgFileTierDefaultsApply(t *testing.T) {
	ctx := context.Background()
	r := newOrgRig(t)
	r.orgFile(t, `version: 1
org: acme
tiers:
  dev: {locked: false}
  prod:
    tile_ingress: direct
    pin: default
  pr:
    tile_ingress: direct
`)
	r.bind(t, false)
	pl := r.plans(t)[0]
	for _, k := range []string{`"kind":"tier-ingress"`, `"kind":"tier-pin"`} {
		if !strings.Contains(pl.Plan, k) {
			t.Errorf("plan lacks %s: %s", k, pl.Plan)
		}
	}
	if _, err := r.env.Orch.ApproveOrgPlan(ctx, pl.ID, service.ApproveOpts{Confirm: true}); err != nil {
		t.Fatal(err)
	}
	r.applied(t, pl.ID)
	prod, err := r.env.Orch.TierBySlug(ctx, r.org, "prod")
	if err != nil || prod.TileIngress != "direct" || prod.PlacementID == nil {
		t.Fatalf("prod = %+v, %v", prod, err)
	}
	if og, _ := r.env.Store.Orgs.Get(ctx, r.org); og.PRTileIngress != "direct" {
		t.Errorf("pr default = %q", og.PRTileIngress)
	}
	out, err := r.env.Orch.ExportOrgConfig(ctx, r.org)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"tile_ingress: direct", "pin: default"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("export lacks %q:\n%s", want, out)
		}
	}
	pv, err := r.env.Orch.PreviewOrgConfig(ctx, r.org, out)
	if err != nil || len(pv.Changes) > 0 || len(pv.Blockers) > 0 {
		t.Fatalf("export previews %+v, %v\n%s", pv, err, out)
	}
}

// A tier or PR default of tailscale is refused while no connector is connected.
func TestTierDefaultTailscaleNeedsConnector(t *testing.T) {
	t.Parallel()
	r := newPlanRig(t)
	ctx := context.Background()
	_, err := r.env.Orch.SetTierIngress(ctx, r.org, "dev", "tailscale", "")
	if err == nil || !strings.Contains(err.Error(), "Tailscale is not connected") {
		t.Errorf("tier = %v", err)
	}
	if err := r.env.Orch.SetPRIngress(ctx, r.org, "tailscale", ""); err == nil || !strings.Contains(err.Error(), "Tailscale is not connected") {
		t.Errorf("pr = %v", err)
	}
	if tierIngress(t, r, "dev") != "" {
		t.Error("a refused default was stored")
	}
}

// A file that leaves out the tile_ingress of a tier whose default is private
// clears it, and the plan says so even with no address on the tier today, so
// an auto apply never does it silently.
func TestOrgFileClearingPrivateDefaultHasImpact(t *testing.T) {
	ctx := context.Background()
	r := newOrgRig(t)
	tr, err := r.env.Orch.CreateTier(ctx, r.org, "prod")
	must(t, err)
	tr.TileIngress = "tailscale"
	must(t, r.env.Store.Tiers.Update(ctx, tr))
	r.orgFile(t, "version: 1\norg: acme\n")
	r.bind(t, false)
	pv, err := r.env.Orch.PreviewOrgConfig(ctx, r.org, []byte("version: 1\norg: acme\ntiers:\n  prod: {locked: true}\n"))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range pv.Changes {
		if c.Kind == "tier-ingress" && c.Tile == "prod" {
			if !strings.Contains(c.Impact, "private default goes") {
				t.Fatalf("impact = %q", c.Impact)
			}
			return
		}
	}
	t.Fatalf("no tier-ingress row: %+v", pv.Changes)
}
