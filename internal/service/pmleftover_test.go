package service

import (
	"context"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
)

// leftoverRig: placement eu was repointed to w1 and dev landed there; edge was
// added to eu meanwhile and still runs on the old node.
func leftoverRig(t *testing.T) (*pmFix, string) {
	t.Helper()
	ctx := context.Background()
	n := newPMFix(t)
	pm, end, err := n.orch.pmBegin(ctx, n.admin, n.eu, "w1", false)
	must(t, err)
	must(t, n.st.Environments.SetNode(ctx, n.dev.ID, "w1"))
	must(t, n.st.Environments.SetPlacement(ctx, n.edge.ID, n.eu.ID))
	must(t, n.st.Environments.SetNode(ctx, n.edge.ID, n.ctl.ID))
	must(t, n.orch.placementMoveSettle(ctx, pm.ID, nil)) // another env's move ends before pmRun queued anything
	if got, _ := n.st.PlacementMoves.Get(ctx, pm.ID); got.State != pmRunning {
		t.Fatalf("ended as it began: %s %q", got.State, got.Error)
	}
	end()
	return n, pm.ID
}

// An env that lands in the placement while it moves ends the move failed, with
// a sentence naming it, and Retry moves it.
func TestPlacementMoveEndsFailedForAnEnvAddedMeanwhile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n, id := leftoverRig(t)
	must(t, n.orch.placementMoveSettle(ctx, id, nil))
	pm, err := n.st.PlacementMoves.Get(ctx, id)
	must(t, err)
	if pm.State != pmFailed || !strings.HasPrefix(pm.Error, "shop/edge still runs on ") || !strings.HasSuffix(pm.Error, ". Try again to move it.") {
		t.Fatalf("move = %s %q", pm.State, pm.Error)
	}
	n.wFake.Details["new"] = docker.Detail{Running: true, Networks: map[string]string{n.dev.Network: "10.209.0.2", n.edge.Network: "10.209.1.2"}}
	j, err := n.orch.RetryPlacementMove(ctx, n.admin, "eu")
	must(t, err)
	if j = n.wait(t, j); j.State != job.Done {
		t.Fatalf("retry job = %s %q", j.State, j.Error)
	}
	if pm, _ = n.st.PlacementMoves.Get(ctx, id); pm.State != pmDone {
		t.Fatalf("after the retry: %s %q", pm.State, pm.Error)
	}
}

// While the repoint is still queueing its envs, one that has not begun yet is
// not a leftover.
func TestPlacementMoveQueueingIsNoLeftover(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n, id := leftoverRig(t)
	end := pmQueueing(id)
	must(t, n.orch.placementMoveSettle(ctx, id, nil))
	if pm, _ := n.st.PlacementMoves.Get(ctx, id); pm.State != pmRunning {
		t.Fatalf("ended while queueing: %s %q", pm.State, pm.Error)
	}
	end()
	must(t, n.orch.placementMoveSettle(ctx, id, nil))
	if pm, _ := n.st.PlacementMoves.Get(ctx, id); pm.State != pmFailed {
		t.Fatalf("after queueing: %s", pm.State)
	}
}

// A move with an unfinished env move of its own is not a leftover either.
func TestPlacementMoveWaitsForAnEnvWithAMove(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n, id := leftoverRig(t)
	n.seedMove(t, "m-edge", n.edge.ID, "final", true)
	must(t, n.orch.placementMoveSettle(ctx, id, nil))
	if pm, _ := n.st.PlacementMoves.Get(ctx, id); pm.State != pmRunning {
		t.Fatalf("state = %s %q", pm.State, pm.Error)
	}
}

// Boot ends what v0.8.62 left running with nothing to do.
func TestBootEndsAPlacementMoveWithNothingLeft(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	pm, end, err := n.orch.pmBegin(ctx, n.admin, n.eu, "w1", false)
	must(t, err)
	must(t, n.st.Environments.SetNode(ctx, n.dev.ID, "w1"))
	end()
	n.orch.healPlacementMoves(ctx)
	if got, _ := n.st.PlacementMoves.Get(ctx, pm.ID); got.State != pmDone {
		t.Fatalf("state = %s %q", got.State, got.Error)
	}
	if p, _ := n.st.Placements.Get(ctx, n.eu.ID); p.NodeID != "w1" {
		t.Fatalf("placement on %q", p.NodeID)
	}
}
