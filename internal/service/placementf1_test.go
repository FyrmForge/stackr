package service

import (
	"context"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/errs"
)

// Unsharing a placement from an org that still has a tier or env pin on it is
// refused; once the pins are gone it goes through.
func TestUnshareCountsTierAndEnvPins(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newTwoNodes(t)
	adm := adminP()
	acme := acmeID(t, n)
	addPlacement(t, n, "c2", n.ctl.ID, true)
	_, err := n.orch.CreateTier(ctx, acme, "dev")
	must(t, err)
	_, err = n.orch.SetTierPin(ctx, ownerP(acme), acme, "dev", "c2", "")
	must(t, err)
	if err := n.orch.SetPlacementOpen(ctx, adm, "c2", false, nil); err == nil {
		t.Fatal("unshared a placement a tier pins")
	} else if _, ok := errs.IsConflict(err); !ok {
		t.Fatalf("err = %v, want a conflict", err)
	}
	if err := n.orch.SetPlacementOpen(ctx, adm, "c2", false, []string{"acme"}); err != nil {
		t.Fatalf("keeping the pinned org = %v", err)
	}
	_, err = n.orch.SetTierPin(ctx, ownerP(acme), acme, "dev", "", "")
	must(t, err)
	_, err = n.orch.PinScope(ctx, adm, ScopeEnv, n.dev.ID, "c2", "")
	must(t, err)
	if err := n.orch.SetPlacementOpen(ctx, adm, "c2", false, nil); err == nil {
		t.Fatal("unshared a placement an env pins")
	}
	_, err = n.orch.PinScope(ctx, adm, ScopeEnv, n.dev.ID, "", "")
	must(t, err)
	if err := n.orch.SetPlacementOpen(ctx, adm, "c2", false, nil); err != nil {
		t.Fatalf("unshare with no pins = %v", err)
	}
}

// The stack file reads the explicit env pin and the inherited placement the
// way the resolver does: an env a tier places is not pinned, and the tier's
// pin is what it inherits. An org pin covers only the envs nothing else pins.
func TestStackFilePlacementsUseTheResolver(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newTwoNodes(t)
	acme := acmeID(t, n)
	addPlacement(t, n, "c2", n.ctl.ID, true)
	_, err := n.orch.CreateTier(ctx, acme, "dev")
	must(t, err)
	_, err = n.orch.SetTierPin(ctx, ownerP(acme), acme, "dev", "c2", "")
	must(t, err)
	live, err := n.orch.stackPlacements(ctx, n.dev.ID)
	must(t, err)
	if live.Env.Pin != "" || live.Inherit != "c2" {
		t.Errorf("env pin %q, inherit %q; want none and c2", live.Env.Pin, live.Inherit)
	}
	got, err := n.orch.pinCovered(ctx, acme, ScopeOrg, acme)
	must(t, err)
	if _, ok := got["acme/dev"]; ok {
		t.Errorf("an org pin covers the tier-pinned env: %v", got)
	}
}

// A tier the org file creates with a pin shows the envs it would move.
func TestNewTierPinPlansMoves(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newTwoNodes(t)
	acme := acmeID(t, n)
	n.placeW1(t, true)
	plans, err := n.orch.planNewTierPin(ctx, acme, "dev", "w1")
	must(t, err)
	if len(plans) == 0 {
		t.Fatal("a new tier pinned to another node plans no move")
	}
}
