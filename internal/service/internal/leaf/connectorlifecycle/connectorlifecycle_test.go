package connectorlifecycle_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connectorlifecycle"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/internal/storetest"
)

func removalPlan(steps ...store.ConnectorLifecycleStep) store.ConnectorLifecycleRun {
	return store.ConnectorLifecycleRun{
		InstallID: "installation", Stage: connectorlifecycle.Remove,
		Image: "registry/connector:stable", ImageDigest: "sha256:pinned", Manifest: "pinned manifest",
		SettingsRevision: "reviewed-settings", Steps: steps,
	}
}

func requireRun(t *testing.T) func(store.ConnectorLifecycleRun, error) store.ConnectorLifecycleRun {
	t.Helper()
	return func(run store.ConnectorLifecycleRun, err error) store.ConnectorLifecycleRun {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return run
	}
}

func TestLifecycleRunPersistsPlanAndFencesAttempts(t *testing.T) {
	t.Parallel()
	s := storetest.Store(t)
	l := connectorlifecycle.New(s.ConnectorLifecycleRuns)
	ctx := store.WithActor(context.Background(), "operator", "api-key")
	require := requireRun(t)
	plan := removalPlan(
		store.ConnectorLifecycleStep{ID: "dns", Name: "Remove DNS", RetrySafe: true},
		store.ConnectorLifecycleStep{ID: "device", Name: "Retire device"},
	)
	if err := s.ConnectorInstalls.Create(ctx, store.ConnectorInstall{ID: plan.InstallID, TokenHash: "hash", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	run := require(l.Create(ctx, plan))
	if _, err := l.Create(ctx, plan); err == nil {
		t.Fatal("second active run was allowed")
	} else if _, conflict := errs.IsConflict(err); !conflict {
		t.Fatalf("second active run: %v", err)
	}
	if _, err := l.Queue(ctx, run.ID, run.Generation, "device", "job-1"); !errors.Is(err, connectorlifecycle.ErrChanged) {
		t.Fatalf("out-of-order step: %v", err)
	}
	rollback := errors.New("queue write failed")
	if err := s.Tx(ctx, func(tx store.Tx) error {
		if _, err := connectorlifecycle.New(tx.ConnectorLifecycleRuns).Queue(ctx, run.ID, run.Generation, "dns", "rolled-back-job"); err != nil {
			return err
		}
		return rollback
	}); !errors.Is(err, rollback) {
		t.Fatalf("transaction: %v", err)
	}
	queued := require(l.Queue(ctx, run.ID, run.Generation, "dns", "job-1"))
	if _, err := l.Record(ctx, run.ID, queued.Generation, "job-1", connectorlifecycle.Succeeded, ""); !errors.Is(err, connectorlifecycle.ErrChanged) {
		t.Fatalf("success before begin: %v", err)
	}
	started := require(l.Begin(ctx, run.ID, queued.Generation, "job-1"))
	if _, err := l.Begin(ctx, run.ID, queued.Generation, "job-1"); !errors.Is(err, connectorlifecycle.ErrChanged) {
		t.Fatalf("duplicate begin: %v", err)
	}
	failed := require(l.Record(ctx, run.ID, started.Generation, "job-1", connectorlifecycle.Failed, "DNS update failed"))
	if failed.Status != connectorlifecycle.Attention || failed.Error != "DNS update failed" {
		t.Fatalf("failed run state: %q, %q", failed.Status, failed.Error)
	}

	// A new leaf reads the durable state, with no dependency on a running job.
	l = connectorlifecycle.New(s.ConnectorLifecycleRuns)
	current := require(l.Active(ctx, plan.InstallID))
	retry := require(l.Queue(ctx, current.ID, current.Generation, "dns", "job-2"))
	started = require(l.Begin(ctx, run.ID, retry.Generation, "job-2"))
	if _, err := l.Record(ctx, run.ID, started.Generation, "job-1", connectorlifecycle.Succeeded, ""); !errors.Is(err, connectorlifecycle.ErrChanged) {
		t.Fatalf("late result with current generation and old job ID: %v", err)
	}
	ready := require(l.Record(ctx, run.ID, started.Generation, "job-2", connectorlifecycle.Succeeded, ""))
	if _, err := l.Complete(ctx, ready.ID, ready.Generation, connectorlifecycle.Done, ""); !errors.Is(err, connectorlifecycle.ErrChanged) {
		t.Fatalf("completed before last step: %v", err)
	}
	queued = require(l.Queue(ctx, ready.ID, ready.Generation, "device", "job-3"))
	started = require(l.Begin(ctx, run.ID, queued.Generation, "job-3"))
	ready = require(l.Record(ctx, run.ID, started.Generation, "job-3", connectorlifecycle.Skipped, "No enrolled device"))
	if err := s.Tx(ctx, func(tx store.Tx) error {
		if _, err := connectorlifecycle.New(tx.ConnectorLifecycleRuns).Complete(ctx, ready.ID, ready.Generation, connectorlifecycle.Done, ""); err != nil {
			return err
		}
		return tx.ConnectorInstalls.Delete(ctx, plan.InstallID)
	}); err != nil {
		t.Fatal(err)
	}
	done := require(l.Get(ctx, ready.ID))
	if done.FinishedAt == nil || done.Status != connectorlifecycle.Done || len(done.Attempts) != 3 {
		t.Fatalf("terminal run: status=%q, attempts=%d", done.Status, len(done.Attempts))
	}
	if done.Image != plan.Image || done.ImageDigest != plan.ImageDigest || done.Manifest != plan.Manifest ||
		done.SettingsRevision != plan.SettingsRevision || done.ActorID != "operator" || done.ActorKeyID != "api-key" {
		t.Fatal("approved pins or originating actor changed")
	}
	if done.Attempts[0].Number != 1 || done.Attempts[0].StartedAt == nil || done.Attempts[0].FinishedAt == nil ||
		done.Attempts[1].Number != 2 || done.Attempts[2].Number != 1 || done.Attempts[2].Error != "No enrolled device" {
		t.Fatalf("attempt history: %+v", done.Attempts)
	}
	if _, err := l.Active(ctx, plan.InstallID); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("finished run still active: %v", err)
	}
}

func TestLifecycleUnknownOutcomeCannotRetryUnsafeStep(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := storetest.Store(t)
	l := connectorlifecycle.New(s.ConnectorLifecycleRuns)
	require := requireRun(t)
	run := require(l.Create(ctx, removalPlan(store.ConnectorLifecycleStep{ID: "unsafe", Name: "Retire device"})))
	run = require(l.Queue(ctx, run.ID, run.Generation, "unsafe", "cancel-before-start"))
	run = require(l.Record(ctx, run.ID, run.Generation, "cancel-before-start", connectorlifecycle.Cancelled, "Job was cancelled"))
	run = require(l.Queue(ctx, run.ID, run.Generation, "unsafe", "lost-job"))
	started := require(l.Begin(ctx, run.ID, run.Generation, "lost-job"))
	run = require(l.Record(ctx, run.ID, started.Generation, "lost-job", connectorlifecycle.Unknown, "Worker disconnected"))
	if run.Attempts[0].StartedAt != nil || run.Attempts[1].StartedAt == nil || run.Status != connectorlifecycle.Attention {
		t.Fatalf("lost and cancelled attempts: %+v", run.Attempts)
	}
	if _, err := l.Record(ctx, run.ID, started.Generation, "lost-job", connectorlifecycle.Succeeded, ""); !errors.Is(err, connectorlifecycle.ErrChanged) {
		t.Fatalf("late success overwrote unknown result: %v", err)
	}
	if _, err := l.Queue(ctx, run.ID, run.Generation, "unsafe", "blind-retry"); !errors.Is(err, connectorlifecycle.ErrUnsafeRetry) {
		t.Fatalf("unknown unsafe attempt retried: %v", err)
	}
	if _, err := l.Complete(ctx, run.ID, run.Generation, connectorlifecycle.Done, ""); !errors.Is(err, connectorlifecycle.ErrChanged) {
		t.Fatalf("unknown unsafe attempt marked done: %v", err)
	}
	run = require(l.Complete(ctx, run.ID, run.Generation, connectorlifecycle.Abandoned, "Administrator abandoned cleanup"))
	if run.Status != connectorlifecycle.Abandoned || run.FinishedAt == nil || len(run.Attempts) != 2 {
		t.Fatalf("abandoned run: %+v", run)
	}
}

func TestLifecycleAttemptBeginsOnlyOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := storetest.Store(t)
	l := connectorlifecycle.New(s.ConnectorLifecycleRuns)
	require := requireRun(t)
	run := require(l.Create(ctx, removalPlan(store.ConnectorLifecycleStep{ID: "device", Name: "Retire device"})))
	run = require(l.Queue(ctx, run.ID, run.Generation, "device", "job"))
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for range 2 {
		wg.Go(func() {
			_, err := l.Begin(ctx, run.ID, run.Generation, "job")
			results <- err
		})
	}
	wg.Wait()
	close(results)
	started := 0
	for err := range results {
		if err == nil {
			started++
		} else if !errors.Is(err, connectorlifecycle.ErrChanged) {
			t.Fatalf("begin: %v", err)
		}
	}
	if started != 1 {
		t.Fatalf("started %d attempts, want one", started)
	}
}

func TestLifecycleActivationRequiresCompletedInstall(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := storetest.Store(t)
	l := connectorlifecycle.New(s.ConnectorLifecycleRuns)
	require := requireRun(t)
	plan := removalPlan()
	run := require(l.Create(ctx, plan))
	require(l.Complete(ctx, run.ID, run.Generation, connectorlifecycle.Done, ""))
	if active, err := l.Activated(ctx, plan.InstallID); err != nil || active {
		t.Fatalf("completed removal activated installation: %v, %v", active, err)
	}
	plan.Stage = connectorlifecycle.Install
	run = require(l.Create(ctx, plan))
	if active, err := l.Activated(ctx, plan.InstallID); err != nil || active {
		t.Fatalf("incomplete installation activated: %v, %v", active, err)
	}
	require(l.Complete(ctx, run.ID, run.Generation, connectorlifecycle.Done, ""))
	if active, err := l.Activated(ctx, plan.InstallID); err != nil || !active {
		t.Fatalf("completed installation did not activate: %v, %v", active, err)
	}
}

func TestLifecycleRollbackRequiresKnownFailureAndAllowsManualRecoveryRetry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := storetest.Store(t)
	l := connectorlifecycle.New(s.ConnectorLifecycleRuns)
	require := requireRun(t)
	plan := removalPlan(store.ConnectorLifecycleStep{ID: "migrate", Name: "Migrate"})
	plan.Stage, plan.SourceVersion, plan.TargetVersion = connectorlifecycle.Upgrade, "1", "2"
	for _, status := range []string{connectorlifecycle.Unknown, connectorlifecycle.Failed} {
		run := require(l.Create(ctx, plan))
		run = require(l.Queue(ctx, run.ID, run.Generation, "migrate", "upgrade"))
		run = require(l.Begin(ctx, run.ID, run.Generation, "upgrade"))
		run = require(l.Record(ctx, run.ID, run.Generation, "upgrade", status, "Migration did not complete"))
		if status == connectorlifecycle.Unknown {
			if _, err := l.QueueRollback(ctx, run.ID, run.Generation, "rollback"); !errors.Is(err, connectorlifecycle.ErrUnsafeRetry) {
				t.Fatalf("rollback after unknown upgrade: %v", err)
			}
		} else {
			run = require(l.QueueRollback(ctx, run.ID, run.Generation, "rollback"))
			run = require(l.Begin(ctx, run.ID, run.Generation, "rollback"))
			run = require(l.Record(ctx, run.ID, run.Generation, "rollback", connectorlifecycle.Unknown, "Rollback interrupted"))
			run = require(l.QueueRollback(ctx, run.ID, run.Generation, "rollback-retry"))
			if a := run.Attempts[len(run.Attempts)-1]; a.StepID != connectorlifecycle.RollbackStepID || a.Number != 2 {
				t.Fatalf("rollback retry: %+v", a)
			}
			run = require(l.Begin(ctx, run.ID, run.Generation, "rollback-retry"))
			run = require(l.Record(ctx, run.ID, run.Generation, "rollback-retry", connectorlifecycle.Succeeded, ""))
		}
		require(l.Complete(ctx, run.ID, run.Generation, connectorlifecycle.Abandoned, ""))
	}
}
