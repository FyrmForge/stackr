package jobs_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

func TestPauseRechecksBacklogAfterRestart(t *testing.T) {
	t.Parallel()
	s := servicetest.Store(t)
	l := job.New(s.Jobs)
	var changed, unavailable atomic.Bool
	opt := pauseOptions(s, 2)
	opt.Review = func(_ context.Context, _ *store.Tx, j store.Job) (string, error) {
		if j.Kind == "delete" && changed.Load() {
			if unavailable.Load() {
				return "", errors.New("temporary read failure")
			}
			return "changed revision", nil
		}
		return "initial revision", nil
	}
	var deletes atomic.Int32
	handlers := map[jobs.Kind]jobs.Handler{
		"move": func(context.Context, *jobs.Run) error { return nil },
		"cron": func(context.Context, *jobs.Run) error { return nil },
		"delete": func(context.Context, *jobs.Run) error {
			deletes.Add(1)
			return nil
		},
	}
	dir := t.TempDir()
	r := jobs.New(l, handlers, dir, opt)
	beforePause := enqueue(t, r, "delete", "prod-a")
	move := enqueueStep(t, r, jobs.Step{OperationID: "move", Phase: "move", Resources: []string{"env:prod"}, Kind: "move"})
	duringPause := enqueue(t, r, "delete", "prod-b")
	unchanged := enqueue(t, r, "cron", "prod-b")
	for _, id := range []string{beforePause, duringPause, unchanged} {
		j, err := l.Get(ctx, id)
		if err != nil || j.DispatchReview == "" {
			t.Fatalf("job %q has no stored review: %+v, %v", id, j, err)
		}
	}

	// The second runner only has the durable jobs and pause.
	r = jobs.New(l, handlers, dir, opt)
	start(t, r)
	waitState(t, l, move.ID, job.Done)
	changed.Store(true)
	unavailable.Store(true)
	if err := r.Resolve(ctx, move.OperationID, move.ID); err != nil {
		t.Fatal(err)
	}
	independent := enqueue(t, r, "cron", "dev-a")
	waitState(t, l, independent, job.Done)
	waitState(t, l, beforePause, job.Queued)
	unavailable.Store(false)
	r.Wake()
	for _, id := range []string{beforePause, duringPause} {
		waitState(t, l, id, job.Cancelled)
		j, err := l.Get(ctx, id)
		if err != nil || !strings.Contains(j.Error, "changed during its pause") || j.StartedAt != nil {
			t.Fatalf("stale job %q = %+v, %v", id, j, err)
		}
	}
	waitState(t, l, unchanged, job.Done)
	if deletes.Load() != 0 {
		t.Fatal("a stale delete ran")
	}
}
