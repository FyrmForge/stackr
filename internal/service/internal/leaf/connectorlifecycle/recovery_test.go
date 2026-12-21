package connectorlifecycle_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connectorlifecycle"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/internal/storetest"
)

func recoveryDB(t *testing.T) (string, *store.Store) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stackr.db")
	if err := os.WriteFile(path, storetest.Schema(t), 0o600); err != nil {
		t.Fatal(err)
	}
	return path, storetest.Open(t, path)
}

func TestLifecycleReconciliationPreservesOriginalResultOnRestart(t *testing.T) {
	t.Parallel()
	ctx := store.WithActor(context.Background(), "reviewer", "review-key")
	path, s := recoveryDB(t)
	l := connectorlifecycle.New(s.ConnectorLifecycleRuns)
	require := requireRun(t)
	run := require(l.Create(ctx, removalPlan(
		store.ConnectorLifecycleStep{ID: "retire", Name: "Retire device"},
		store.ConnectorLifecycleStep{ID: "_remove_runtime", Name: "Remove runtime"},
	)))
	run = require(l.Queue(ctx, run.ID, run.Generation, "retire", "provider-job"))
	started := require(l.Begin(ctx, run.ID, run.Generation, "provider-job"))
	run = require(l.Record(ctx, run.ID, started.Generation, "provider-job", connectorlifecycle.Unknown, "Provider response was lost"))
	decision := connectorlifecycle.RecoveryDecision{Evidence: "Provider console confirms the device was retired"}
	if _, err := l.Reconcile(ctx, run.ID, started.Generation, "provider-job", decision); !errors.Is(err, connectorlifecycle.ErrChanged) {
		t.Fatalf("stale generation reconciled: %v", err)
	}
	if _, err := l.Reconcile(ctx, run.ID, run.Generation, "different-job", decision); !errors.Is(err, connectorlifecycle.ErrChanged) {
		t.Fatalf("wrong job reconciled: %v", err)
	}
	if _, err := l.Reconcile(context.Background(), run.ID, run.Generation, "provider-job", decision); !errors.Is(err, errs.ErrRefused) {
		t.Fatalf("unattributed operator action accepted: %v", err)
	}
	if _, err := l.Reconcile(ctx, run.ID, run.Generation, "provider-job", connectorlifecycle.RecoveryDecision{Evidence: "  "}); err == nil {
		t.Fatal("empty evidence accepted")
	}
	rollback := errors.New("audit write failed")
	if err := s.Tx(ctx, func(tx store.Tx) error {
		if _, err := connectorlifecycle.New(tx.ConnectorLifecycleRuns).Reconcile(ctx, run.ID, run.Generation, "provider-job", decision); err != nil {
			return err
		}
		return rollback
	}); !errors.Is(err, rollback) {
		t.Fatalf("reconciliation transaction: %v", err)
	}
	if got := require(l.Get(ctx, run.ID)); got.Status != connectorlifecycle.Attention || got.Attempts[0].Recovery != nil {
		t.Fatal("reconciliation committed without its transaction")
	}
	confirmed := require(l.Reconcile(ctx, run.ID, run.Generation, "provider-job", decision))
	if err := s.DB().Close(); err != nil {
		t.Fatal(err)
	}
	l = connectorlifecycle.New(storetest.Open(t, path).ConnectorLifecycleRuns)
	got := require(l.Active(ctx, run.InstallID))
	attempt := got.Attempts[0]
	if got.Generation != confirmed.Generation || got.Status != connectorlifecycle.Ready || attempt.Status != connectorlifecycle.Unknown ||
		attempt.Error != "Provider response was lost" || attempt.Recovery == nil {
		t.Fatalf("reopened run lost provider outcome or operator decision: %+v", got)
	}
	if note := attempt.Recovery; note.Decision != connectorlifecycle.ConfirmedStep || note.Evidence != decision.Evidence ||
		note.ActorID != "reviewer" || note.ActorKeyID != "review-key" || note.RecordedAt.IsZero() {
		t.Fatalf("reopened recovery audit record: %+v", note)
	}
	if _, err := l.Queue(ctx, run.ID, got.Generation, "retire", "replay"); !errors.Is(err, connectorlifecycle.ErrChanged) {
		t.Fatalf("confirmed provider step replayed: %v", err)
	}
	next := require(l.Queue(ctx, run.ID, got.Generation, "_remove_runtime", "cleanup-job"))
	if len(next.Attempts) != 2 || next.Attempts[1].Number != 1 {
		t.Fatalf("unexpected next attempt: %+v", next.Attempts)
	}
}

func TestLifecycleForceRemovalRequiresConfirmedLocalCleanup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path, s := recoveryDB(t)
	l := connectorlifecycle.New(s.ConnectorLifecycleRuns)
	require := requireRun(t)
	run := require(l.Create(ctx, removalPlan(store.ConnectorLifecycleStep{ID: "dns", Name: "Remove DNS"})))
	run = require(l.Queue(ctx, run.ID, run.Generation, "dns", "old-provider-job"))
	run = require(l.Begin(ctx, run.ID, run.Generation, "old-provider-job"))
	run = require(l.Record(ctx, run.ID, run.Generation, "old-provider-job", connectorlifecycle.Failed, "Provider refused cleanup"))
	force := connectorlifecycle.RecoveryDecision{ActorID: "first-admin", Evidence: "Accepted that remote DNS may remain"}
	run = require(l.QueueForceRemoval(ctx, run.ID, run.Generation, "old-provider-job", "force-job", force))
	if got := run.Attempts[1]; got.StepID != connectorlifecycle.ForceRemoveStepID || got.Number != 1 {
		t.Fatalf("force scheduled the wrong job: %+v", got)
	}
	run = require(l.Begin(ctx, run.ID, run.Generation, "force-job"))
	if _, err := l.Record(ctx, run.ID, run.Generation, "force-job", connectorlifecycle.Skipped, "No check ran"); !errors.Is(err, connectorlifecycle.ErrChanged) {
		t.Fatalf("local cleanup skipped: %v", err)
	}
	run = require(l.Record(ctx, run.ID, run.Generation, "force-job", connectorlifecycle.Unknown, "Node disconnected"))
	if err := s.DB().Close(); err != nil {
		t.Fatal(err)
	}
	l = connectorlifecycle.New(storetest.Open(t, path).ConnectorLifecycleRuns)
	run = require(l.Active(ctx, run.InstallID))
	if _, err := l.Complete(ctx, run.ID, run.Generation, connectorlifecycle.Abandoned, ""); !errors.Is(err, connectorlifecycle.ErrChanged) {
		t.Fatalf("unknown local cleanup completed force removal: %v", err)
	}
	if _, err := l.QueueForceRemoval(ctx, run.ID, run.Generation, "old-provider-job", "stale", force); !errors.Is(err, connectorlifecycle.ErrChanged) {
		t.Fatalf("stale force retry: %v", err)
	}
	retry := connectorlifecycle.RecoveryDecision{ActorID: "second-admin", Evidence: "Node reconnected and local cleanup can proceed"}
	run = require(l.QueueForceRemoval(ctx, run.ID, run.Generation, "force-job", "second-force-job", retry))
	if run.Attempts[0].Status != connectorlifecycle.Failed || run.Attempts[0].Recovery == nil || run.Attempts[0].Recovery.ActorID != "first-admin" ||
		run.Attempts[1].Status != connectorlifecycle.Unknown || run.Attempts[1].Recovery == nil || run.Attempts[1].Recovery.ActorID != "second-admin" ||
		run.Attempts[2].StepID != connectorlifecycle.ForceRemoveStepID || run.Attempts[2].Number != 2 {
		t.Fatalf("force history lost original evidence: %+v", run.Attempts)
	}
	run = require(l.Begin(ctx, run.ID, run.Generation, "second-force-job"))
	run = require(l.Record(ctx, run.ID, run.Generation, "second-force-job", connectorlifecycle.Succeeded, ""))
	if _, err := l.Complete(ctx, run.ID, run.Generation, connectorlifecycle.Done, ""); !errors.Is(err, connectorlifecycle.ErrChanged) {
		t.Fatalf("force removal represented as verified provider cleanup: %v", err)
	}
	run = require(l.Complete(ctx, run.ID, run.Generation, connectorlifecycle.Abandoned, "Provider cleanup was abandoned"))
	if run.Status != connectorlifecycle.Abandoned || run.FinishedAt == nil {
		t.Fatalf("force removal did not close the run: %+v", run)
	}
}

func TestLifecycleReconciledRetryOnlyReschedulesUncertainRuntime(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := storetest.Store(t)
	l := connectorlifecycle.New(s.ConnectorLifecycleRuns)
	require := requireRun(t)
	for _, stepID := range []string{connectorlifecycle.ActivateRuntimeStepID, connectorlifecycle.RollbackStepID} {
		plan := removalPlan(store.ConnectorLifecycleStep{ID: connectorlifecycle.ActivateRuntimeStepID, Name: "Activate"})
		plan.Stage, plan.SourceVersion, plan.TargetVersion = connectorlifecycle.Upgrade, "1", "2"
		run := require(l.Create(ctx, plan))
		run = require(l.Queue(ctx, run.ID, run.Generation, connectorlifecycle.ActivateRuntimeStepID, "start"))
		run = require(l.Begin(ctx, run.ID, run.Generation, "start"))
		prior := "start"
		if stepID == connectorlifecycle.RollbackStepID {
			run = require(l.Record(ctx, run.ID, run.Generation, prior, connectorlifecycle.Failed, "Runtime check failed"))
			prior = "rollback"
			run = require(l.QueueRollback(ctx, run.ID, run.Generation, prior))
			run = require(l.Begin(ctx, run.ID, run.Generation, prior))
		}
		run = require(l.Record(ctx, run.ID, run.Generation, prior, connectorlifecycle.Unknown, "Runtime outcome unknown"))
		decision := connectorlifecycle.RecoveryDecision{ActorID: "operator", Evidence: "Verified the target is safe to start"}
		if _, err := l.Reconcile(ctx, run.ID, run.Generation, prior, decision); !errors.Is(err, connectorlifecycle.ErrChanged) {
			t.Fatalf("synthetic runtime marked successful without a job: %v", err)
		}
		run = require(l.QueueReconciledRetry(ctx, run.ID, run.Generation, prior, "authorized-runtime-retry", decision))
		previous, retried := run.Attempts[len(run.Attempts)-2], run.Attempts[len(run.Attempts)-1]
		if previous.Status != connectorlifecycle.Unknown || previous.Recovery == nil || previous.Recovery.Decision != connectorlifecycle.RetryRuntime ||
			retried.StepID != stepID || retried.Number != 2 {
			t.Fatalf("runtime recovery did not preserve the original outcome: %+v", run.Attempts)
		}
		run = require(l.Begin(ctx, run.ID, run.Generation, retried.JobID))
		run = require(l.Record(ctx, run.ID, run.Generation, retried.JobID, connectorlifecycle.Succeeded, ""))
		require(l.Complete(ctx, run.ID, run.Generation, connectorlifecycle.Abandoned, "Test finished"))
	}
}
