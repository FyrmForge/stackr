package service

import (
	"context"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/environment"
)

func envPin(t *testing.T, n *twoNodes, id string) string {
	t.Helper()
	e, err := n.st.Environments.Get(context.Background(), id)
	must(t, err)
	return pinID(e.PinPlacementID)
}

func envPlacement(t *testing.T, n *twoNodes, id string) string {
	t.Helper()
	e, err := n.st.Environments.Get(context.Background(), id)
	must(t, err)
	return e.PlacementID
}

// An env pin is stored even when the env is already there, and cleared on inherit.
func TestEnvPinRecordedWithoutMove(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newTwoNodes(t)
	adm := adminP()
	def := mustPlacement(t, n, DefaultPlacement)
	e, err := n.orch.CreateEnv(ctx, n.stack, "qa", EnvSpec{Type: environment.Static, FromKind: "branch", FromBranch: "main"})
	must(t, err)
	if envPin(t, n, e.ID) != "" {
		t.Fatal("a new env carries a pin it was not given")
	}
	jobs, err := n.orch.PinScope(ctx, adm, ScopeEnv, e.ID, DefaultPlacement, "")
	must(t, err)
	if len(jobs) != 0 || envPin(t, n, e.ID) != def.ID {
		t.Fatalf("jobs %d, pin %q; want none and the default", len(jobs), envPin(t, n, e.ID))
	}
	_, err = n.orch.PinScope(ctx, adm, ScopeEnv, e.ID, "", "")
	must(t, err)
	if envPin(t, n, e.ID) != "" {
		t.Fatal("inherit left the pin")
	}
}

// A tier pin moves only the envs whose placement changes; clearing it falls
// back to the org's pin; a pin holds the placement against deletion.
func TestTierPin(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newTwoNodes(t)
	adm := adminP()
	acme := acmeID(t, n)
	own := ownerP(acme)
	c2 := addPlacement(t, n, "c2", n.ctl.ID, true)
	c3 := addPlacement(t, n, "c3", n.ctl.ID, true)
	_, err := n.orch.CreateTier(ctx, acme, "dev")
	must(t, err)
	jobs, err := n.orch.SetTierPin(ctx, own, acme, "dev", "c2", "")
	must(t, err)
	if len(jobs) != 0 || envPlacement(t, n, n.dev.ID) != c2.ID {
		t.Fatalf("same node: %d jobs, dev in %q", len(jobs), envPlacement(t, n, n.dev.ID))
	}
	if envPlacement(t, n, n.edge.ID) == c2.ID {
		t.Error("an env outside the tier followed its pin")
	}
	if err := n.orch.DeletePlacement(ctx, adm, "c2"); err == nil {
		t.Error("deleted a placement a tier pins")
	}
	if uses, err := n.orch.pinUses(ctx); err != nil || len(uses[c2.ID]) != 1 || !strings.Contains(uses[c2.ID][0], "tier acme/dev") {
		t.Errorf("pin uses = %v, %v", uses[c2.ID], err)
	}
	_, err = n.orch.PinScope(ctx, adm, ScopeOrg, acme, "c3", "", "edge")
	must(t, err)
	if envPlacement(t, n, n.dev.ID) != c2.ID {
		t.Error("the org pin beat the tier's")
	}
	_, err = n.orch.SetTierPin(ctx, own, acme, "dev", "", "")
	must(t, err)
	if got := envPlacement(t, n, n.dev.ID); got != c3.ID {
		t.Errorf("after clearing the tier pin dev is in %q, want the org's c3", got)
	}
	if err := n.orch.DeletePlacement(ctx, adm, "c2"); err != nil {
		t.Errorf("delete of a free placement = %v", err)
	}
}

// A PR env copies its base env even when its slug names a pinned tier.
func TestPREnvIgnoresTierSlug(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newTwoNodes(t)
	acme := acmeID(t, n)
	w1 := n.placeW1(t, true)
	_, err := n.orch.CreateTier(ctx, acme, "dev")
	must(t, err)
	c2 := addPlacement(t, n, "c2", n.ctl.ID, true)
	_, err = n.orch.SetTierPin(ctx, ownerP(acme), acme, "dev", "c2", "")
	must(t, err)
	got, err := n.orch.resolvePlacement(ctx, envLike{StackID: n.stack, Slug: "dev", Type: environment.Ephemeral, BaseEnvID: &n.edge.ID})
	must(t, err)
	if got.ID != w1.ID {
		t.Errorf("PR env of edge resolved to %q, want %q (c2 is %q)", got.Name, w1.Name, c2.Name)
	}
}

func TestTierRenamePlacesAnEmptyEnv(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"tier", "env", "pinned env"} {
		t.Run(kind, func(t *testing.T) {
			ctx := t.Context()
			n := newTwoNodes(t)
			acme := acmeID(t, n)
			own := ownerP(acme)
			n.placeW1(t, true)
			dest := addPlacement(t, n, "eu", "w1", true)
			_, err := n.orch.CreateTier(ctx, acme, "prod")
			must(t, err)
			_, err = n.orch.SetTierPin(ctx, own, acme, "prod", "eu", "")
			must(t, err)

			target := dest.ID
			switch kind {
			case "tier":
				_, err = n.orch.RenameTier(ctx, acme, "prod", "dev")
				must(t, err)
			case "env":
				_, _, err = n.orch.RenameEnv(ctx, n.dev.ID, "prod")
				must(t, err)
			case "pinned env":
				target = envPlacement(t, n, n.dev.ID)
				_, err = n.orch.PinScope(ctx, own, ScopeEnv, n.dev.ID, DefaultPlacement, "")
				must(t, err)
				_, _, err = n.orch.RenameEnv(ctx, n.dev.ID, "prod")
				must(t, err)
			}
			if got := envPlacement(t, n, n.dev.ID); got != target {
				t.Fatalf("placement = %s, want %s", got, target)
			}
		})
	}
}

// A new env in a pinned tier starts on the tier's placement.
func TestNewEnvInPinnedTier(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newTwoNodes(t)
	acme := acmeID(t, n)
	_, err := n.orch.CreateTier(ctx, acme, "prod")
	must(t, err)
	n.placeW1(t, true)
	eu := addPlacement(t, n, "eu", "w1", true)
	_, err = n.orch.SetTierPin(ctx, ownerP(acme), acme, "prod", "eu", "")
	must(t, err)
	e, err := n.orch.CreateEnv(ctx, n.stack, "prod", EnvSpec{Type: environment.Static, FromKind: "branch", FromBranch: "main"})
	must(t, err)
	if e.PlacementID != eu.ID || e.NodeID != "w1" || envPin(t, n, e.ID) != "" {
		t.Errorf("env in %q on %q pin %q; want eu on w1, no own pin", e.PlacementID, e.NodeID, envPin(t, n, e.ID))
	}
}
