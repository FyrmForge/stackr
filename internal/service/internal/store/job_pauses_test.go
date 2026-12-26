package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/jobpause"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

func TestJobPauses(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := servicetest.Store(t)
	pauses := jobpause.New(s.JobPauses)
	a := store.JobPause{Resource: "env:a", OperationID: "move-a", Phase: "prepare", Reason: "Waiting", JobID: "step-a"}
	b := store.JobPause{Resource: "env:b", OperationID: "move-b", Phase: "prepare", Reason: "Waiting", JobID: "step-b"}
	step := store.Job{ID: a.JobID, Kind: "move", State: "queued", CreatedAt: t0,
		Lane: store.JobLaneSystem, OperationID: a.OperationID, Claims: store.StringList{a.Resource}}
	mustNil(t, s.Tx(ctx, func(tx store.Tx) error {
		if err := jobpause.New(tx.JobPauses).Acquire(ctx, []store.JobPause{a}); err != nil {
			return err
		}
		return tx.Jobs.Create(ctx, step)
	}))

	// The second insert clashes. The first insert must not survive even when
	// the outer transaction handles the error and then commits.
	mustNil(t, s.Tx(ctx, func(tx store.Tx) error {
		err := jobpause.New(tx.JobPauses).Acquire(ctx, []store.JobPause{b, a})
		if _, conflict := errs.IsConflict(err); !conflict {
			t.Fatalf("acquiring a paused resource: %v", err)
		}
		return nil
	}))

	// A failed enqueue rolls back the pause written earlier in the same tx.
	err := s.Tx(ctx, func(tx store.Tx) error {
		if err := jobpause.New(tx.JobPauses).Acquire(ctx, []store.JobPause{b}); err != nil {
			return err
		}
		return tx.Jobs.Create(ctx, step)
	})
	if _, conflict := errs.IsConflict(err); !conflict {
		t.Fatalf("enqueuing a duplicate job: %v", err)
	}
	got, err := pauses.List(ctx)
	mustNil(t, err)
	if len(got) != 1 || got[0] != a {
		t.Fatalf("pauses after failed writes: %+v", got)
	}

	wrongOperation := a
	wrongOperation.OperationID = b.OperationID
	if changed, err := pauses.Update(ctx, wrongOperation, a.JobID); err != nil || changed {
		t.Fatalf("update from another operation: %v, %v", changed, err)
	}
	if changed, err := pauses.Release(ctx, a.Resource, b.OperationID); err != nil || changed {
		t.Fatalf("release from another operation: %v, %v", changed, err)
	}

	next := a
	next.Phase, next.Reason, next.JobID = "attention", "Step failed", ""
	if changed, err := pauses.Update(ctx, next, a.JobID); err != nil || !changed {
		t.Fatalf("update from current step: %v, %v", changed, err)
	}
	if changed, err := pauses.Update(ctx, a, a.JobID); err != nil || changed {
		t.Fatalf("update from previous step: %v, %v", changed, err)
	}
	got, err = pauses.List(ctx)
	mustNil(t, err)
	if len(got) != 1 || got[0] != next {
		t.Fatalf("pauses after update: %+v", got)
	}
	if changed, err := pauses.Release(ctx, a.Resource, a.OperationID); err != nil || !changed {
		t.Fatalf("release from current operation: %v, %v", changed, err)
	}
	if got, err := pauses.List(ctx); err != nil || len(got) != 0 {
		t.Fatalf("pauses after release: %+v, %v", got, err)
	}

	// The pause is independent of the lifetime of its job.
	mustNil(t, pauses.Acquire(ctx, []store.JobPause{a, b}))
	mustNil(t, s.Jobs.Delete(ctx, step.ID))
	if got, err := pauses.List(ctx); err != nil || len(got) != 2 {
		t.Fatalf("pauses after deleting a job: %+v, %v", got, err)
	}
}

func TestJobPruneKeepsCurrentPausedStep(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := servicetest.Store(t)
	for _, id := range []string{"held", "ordinary"} {
		mustNil(t, s.Jobs.Create(ctx, store.Job{ID: id, Kind: "step", State: "failed", CreatedAt: t0, FinishedAt: &t0}))
	}
	pauses := jobpause.New(s.JobPauses)
	pause := store.JobPause{Resource: "connector:install", OperationID: "removal", Phase: "attention", JobID: "held"}
	mustNil(t, pauses.Acquire(ctx, []store.JobPause{pause}))
	got, err := s.Jobs.ListFinishedBefore(ctx, t1, 10)
	mustNil(t, err)
	if len(got) != 1 || got[0].ID != "ordinary" {
		t.Fatalf("prune candidates with active pause: %+v", got)
	}
	changed, err := pauses.Release(ctx, pause.Resource, pause.OperationID)
	if err != nil || !changed {
		t.Fatalf("release = %v, %v", changed, err)
	}
	got, err = s.Jobs.ListFinishedBefore(ctx, t1, 10)
	mustNil(t, err)
	if len(got) != 2 {
		t.Fatalf("prune candidates after release: %+v", got)
	}
}

// Rows the panel keeps for good are no candidates: they would fill the oldest
// batch and nothing else would ever be pruned.
func TestJobPruneLeavesOutTheRowsKeptForGood(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := servicetest.Store(t)
	before := t0.Add(-time.Hour)
	for _, j := range []store.Job{
		{ID: "restore", Kind: store.JobKindRestore, State: "done", FinishedAt: &before},
		{ID: "refused", Kind: "deploy", State: "failed", Payload: `{"restores":["restore"]}`, FinishedAt: &before},
		{ID: "ran", Kind: "deploy", State: "done", Payload: `{"restores":["restore"]}`, FinishedAt: &t0},
	} {
		j.CreatedAt = before
		mustNil(t, s.Jobs.Create(ctx, j))
	}
	got, err := s.Jobs.ListFinishedBefore(ctx, t1, 1)
	mustNil(t, err)
	if len(got) != 1 || got[0].ID != "ran" {
		t.Fatalf("prune candidates: %+v", got)
	}
}
