package service

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

func TestOfflineForgetHonorsMovePauseBeforeMeshTeardown(t *testing.T) {
	ctx := t.Context()
	o := newClusterPanel(t)
	o.upgrading.Store(true)
	n := store.Node{ID: "paused-worker", Name: "paused-worker", Slug: "paused-worker", Role: node.Worker,
		Tags: "[]", RangeCIDR: "10.209.0.0/16", WGAddress: "10.207.255.2", Status: node.StatusOffline, CreatedAt: time.Now()}
	must(t, o.store.Nodes.Create(ctx, n))
	keys := []string{publicKey(n.ID), memoryKey(n.ID)}
	for _, key := range keys {
		must(t, o.store.Settings.Set(ctx, key, "mesh-state"))
	}
	step, err := o.jobs.EnqueueStep(ctx, jobs.Step{OperationID: "move-hold", Phase: "inspect",
		Kind: "test-move-step", Resources: job.ClaimSet(job.Node(n.ID))})
	must(t, err)
	if _, err := o.ForgetNode(ctx, adminP(), n.ID, n.Name); !errors.Is(err, jobs.ErrPaused) {
		t.Fatalf("forget returned %v, want pause conflict", err)
	}
	if _, err := o.store.Nodes.Get(ctx, n.ID); err != nil {
		t.Fatalf("paused node disappeared: %v", err)
	}
	for _, key := range keys {
		if value, found, err := o.store.Settings.Get(ctx, key); err != nil || !found || value != "mesh-state" {
			t.Fatalf("forget changed paused mesh setting %q: %q %v %v", key, value, found, err)
		}
	}

	must(t, o.jobs.ResolveIdleWith(ctx, step.OperationID, step.ID, nil))
	forgot, err := o.ForgetNode(ctx, adminP(), n.ID, n.Name)
	must(t, err)
	if forgot.ID != "" {
		t.Fatalf("offline forget returned job %s", forgot.ID)
	}
	if _, err := o.store.Nodes.Get(ctx, n.ID); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("forgotten node still exists: %v", err)
	}
	for _, key := range keys {
		if _, found, err := o.store.Settings.Get(ctx, key); err != nil || found {
			t.Fatalf("forget left mesh setting %q: %v %v", key, found, err)
		}
	}
}

func TestOnlineForgetExcludesNewPauseDuringUninstall(t *testing.T) {
	ctx := t.Context()
	n := newTwoNodes(t)
	seedRemovable(t, n, "w2")

	type pauseAttempts struct{ overlap, disjoint error }
	attempts := make(chan pauseAttempts, 1)
	previous := hostUninstall
	hostUninstall = func(o *Orchestrator, ctx context.Context, id string, _ io.Writer) error {
		_, overlap := o.jobs.EnqueueStep(ctx, jobs.Step{OperationID: "overlap", Phase: "inspect",
			Kind: "test-move-step", Resources: job.ClaimSet(job.Node(id))})
		_, disjoint := o.jobs.EnqueueStep(ctx, jobs.Step{OperationID: "disjoint", Phase: "inspect",
			Kind: "test-move-step", Resources: job.ClaimSet(job.Node("w1"))})
		attempts <- pauseAttempts{overlap, disjoint}
		return nil
	}
	t.Cleanup(func() { hostUninstall = previous })
	forget, err := n.orch.ForgetNode(ctx, adminP(), "w2", "w2")
	must(t, err)
	if finished := n.wait(t, forget); finished.State != job.Done {
		t.Fatalf("forget = %s: %s", finished.State, finished.Error)
	}
	select {
	case got := <-attempts:
		if _, conflict := errs.IsConflict(got.overlap); !conflict || got.disjoint != nil {
			t.Fatalf("pause results during uninstall: overlap %v, disjoint %v", got.overlap, got.disjoint)
		}
	default:
		t.Fatal("uninstall did not run")
	}
	if _, err := n.st.Nodes.Get(ctx, "w2"); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("forgotten node still exists: %v", err)
	}
}
