// Package connectorlifecycle owns durable progress for connector lifecycle runs.
package connectorlifecycle

import (
	"context"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

const (
	Install = "install"
	Upgrade = "upgrade"
	Remove  = "remove"

	Pending   = "pending"
	Queued    = "queued"
	Running   = "running"
	Ready     = "ready"
	Attention = "attention"
	Done      = "done"
	Abandoned = "abandoned"

	Succeeded = "succeeded"
	Skipped   = "skipped"
	Failed    = "failed"
	Unknown   = "unknown"
	Cancelled = "cancelled"

	RollbackStepID = "_rollback_runtime"

	currentVersion = 1
)

var (
	ErrChanged     = errs.Conflictf("The connector lifecycle run changed. Check the current step.")
	ErrUnsafeRetry = errs.Conflictf("This connector step needs reconciliation before it can run again.")
)

type Leaf struct {
	runs store.ConnectorLifecycleRunStore
}

func New(runs store.ConnectorLifecycleRunStore) *Leaf {
	return &Leaf{runs: runs}
}

func (l *Leaf) Create(ctx context.Context, run store.ConnectorLifecycleRun) (store.ConnectorLifecycleRun, error) {
	if run.Stage != Install && run.Stage != Upgrade && run.Stage != Remove {
		return store.ConnectorLifecycleRun{}, errs.Invalidf("stage", "Choose install, upgrade or remove.")
	}
	if run.InstallID == "" || run.Image == "" || run.ImageDigest == "" || run.Manifest == "" {
		return store.ConnectorLifecycleRun{}, errs.Invalidf("", "Lifecycle work requires an installation, pinned image and manifest.")
	}
	if run.Stage == Upgrade && (run.SourceVersion == "" || run.TargetVersion == "") {
		return store.ConnectorLifecycleRun{}, errs.Invalidf("", "An upgrade requires both the original and target versions.")
	}
	if run.Version != 0 && run.Version != currentVersion {
		return store.ConnectorLifecycleRun{}, errs.Invalidf("version", "This lifecycle record version is unsupported.")
	}
	seen := make(map[string]bool, len(run.Steps))
	for _, step := range run.Steps {
		if step.ID == "" || step.ID == RollbackStepID || step.ID == ForceRemoveStepID || step.Name == "" || seen[step.ID] {
			return store.ConnectorLifecycleRun{}, errs.Invalidf("steps", "Lifecycle steps require distinct IDs and names.")
		}
		seen[step.ID] = true
	}
	if run.ID == "" {
		run.ID = uuid.NewString()
	}
	if run.ActorID == "" && run.ActorKeyID == "" {
		run.ActorID, run.ActorKeyID = store.ActorFrom(ctx)
	}
	run.Version, run.Generation, run.Status = currentVersion, 1, Pending
	run.Attempts, run.Error, run.FinishedAt = nil, "", nil
	run.CreatedAt = time.Now().UTC()
	run.UpdatedAt = run.CreatedAt
	if err := l.runs.Create(ctx, run); err != nil {
		if _, conflict := errs.IsConflict(err); conflict {
			return store.ConnectorLifecycleRun{}, errs.Conflictf("A connector lifecycle run already exists.")
		}
		return store.ConnectorLifecycleRun{}, err
	}
	return run, nil
}

func (l *Leaf) Get(ctx context.Context, id string) (store.ConnectorLifecycleRun, error) {
	return l.runs.Get(ctx, id)
}

func (l *Leaf) Active(ctx context.Context, installID string) (store.ConnectorLifecycleRun, error) {
	return l.runs.GetOpen(ctx, installID)
}

func (l *Leaf) Latest(ctx context.Context, installID string) (store.ConnectorLifecycleRun, error) {
	return l.runs.GetLatest(ctx, installID)
}

// Activated reports whether this installation finished a run that activated
// it: its install, or the upgrade that moved a contract 1 install here.
func (l *Leaf) Activated(ctx context.Context, installID string) (bool, error) {
	done, err := l.runs.HasResult(ctx, installID, Install, Done)
	if done || err != nil {
		return done, err
	}
	return l.runs.HasResult(ctx, installID, Upgrade, Done)
}

func (l *Leaf) ListOpen(ctx context.Context) ([]store.ConnectorLifecycleRun, error) {
	return l.runs.ListOpen(ctx)
}

func (l *Leaf) current(ctx context.Context, id string, generation int64) (store.ConnectorLifecycleRun, error) {
	run, err := l.Get(ctx, id)
	if err != nil {
		return store.ConnectorLifecycleRun{}, err
	}
	if run.Generation != generation || run.Version != currentVersion || run.FinishedAt != nil {
		return store.ConnectorLifecycleRun{}, ErrChanged
	}
	return run, nil
}

func (l *Leaf) save(ctx context.Context, run store.ConnectorLifecycleRun, now time.Time) (store.ConnectorLifecycleRun, error) {
	previous := run.Generation
	run.Generation++
	run.UpdatedAt = now
	changed, err := l.runs.UpdateProgress(ctx, run, previous)
	if err != nil {
		return store.ConnectorLifecycleRun{}, err
	}
	if !changed {
		return store.ConnectorLifecycleRun{}, ErrChanged
	}
	return run, nil
}

// Queue records the next job before it can run. For a failed or unknown
// attempt the orchestrator calls this only on an explicit retry request.
func (l *Leaf) Queue(ctx context.Context, runID string, generation int64, stepID, jobID string) (store.ConnectorLifecycleRun, error) {
	run, err := l.current(ctx, runID, generation)
	if err != nil {
		return store.ConnectorLifecycleRun{}, err
	}
	step, number, err := next(run)
	if err != nil {
		return store.ConnectorLifecycleRun{}, err
	}
	if step.ID != stepID {
		return store.ConnectorLifecycleRun{}, ErrChanged
	}
	return l.queueAttempt(ctx, run, stepID, number, jobID)
}

// QueueRollback records a recovery step outside the nominal plan. The first
// rollback needs a known failure. An operator can retry the local recovery
// step itself when an earlier rollback failed or its outcome is unknown.
func (l *Leaf) QueueRollback(ctx context.Context, runID string, generation int64, jobID string) (store.ConnectorLifecycleRun, error) {
	run, err := l.current(ctx, runID, generation)
	if err != nil {
		return store.ConnectorLifecycleRun{}, err
	}
	if run.Stage != Upgrade || run.Status != Attention || len(run.Attempts) == 0 {
		return store.ConnectorLifecycleRun{}, ErrChanged
	}
	last := run.Attempts[len(run.Attempts)-1]
	if last.StepID == RollbackStepID {
		return l.queueAttempt(ctx, run, RollbackStepID, last.Number+1, jobID)
	}
	if last.Status != Failed {
		return store.ConnectorLifecycleRun{}, ErrUnsafeRetry
	}
	return l.queueAttempt(ctx, run, RollbackStepID, 1, jobID)
}

func (l *Leaf) queueAttempt(ctx context.Context, run store.ConnectorLifecycleRun, stepID string, number int, jobID string) (store.ConnectorLifecycleRun, error) {
	if jobID == "" || slices.ContainsFunc(run.Attempts, func(a store.ConnectorLifecycleAttempt) bool { return a.JobID == jobID }) {
		return store.ConnectorLifecycleRun{}, ErrChanged
	}
	now := time.Now().UTC()
	run.Attempts = append(run.Attempts, store.ConnectorLifecycleAttempt{
		StepID: stepID, Number: number, JobID: jobID, Status: Queued, QueuedAt: now,
	})
	run.Status, run.Error = Queued, ""
	return l.save(ctx, run, now)
}

func next(run store.ConnectorLifecycleRun) (store.ConnectorLifecycleStep, int, error) {
	if run.Status == Pending && len(run.Attempts) == 0 && len(run.Steps) > 0 {
		return run.Steps[0], 1, nil
	}
	if (run.Status != Ready && run.Status != Attention) || len(run.Attempts) == 0 {
		return store.ConnectorLifecycleStep{}, 0, ErrChanged
	}
	last := run.Attempts[len(run.Attempts)-1]
	i := slices.IndexFunc(run.Steps, func(step store.ConnectorLifecycleStep) bool { return step.ID == last.StepID })
	if i < 0 {
		return store.ConnectorLifecycleStep{}, 0, ErrChanged
	}
	if run.Status == Ready {
		if i+1 >= len(run.Steps) {
			return store.ConnectorLifecycleStep{}, 0, ErrChanged
		}
		return run.Steps[i+1], 1, nil
	}
	if last.Status != Cancelled && !run.Steps[i].RetrySafe {
		return store.ConnectorLifecycleStep{}, 0, ErrUnsafeRetry
	}
	return run.Steps[i], last.Number + 1, nil
}

// Begin claims one attempt. A duplicate command invocation cannot reuse the
// queued generation once another invocation has begun.
func (l *Leaf) Begin(ctx context.Context, runID string, generation int64, jobID string) (store.ConnectorLifecycleRun, error) {
	run, err := l.current(ctx, runID, generation)
	if err != nil {
		return store.ConnectorLifecycleRun{}, err
	}
	attempt, err := currentAttempt(run, jobID)
	if err != nil || attempt.Status != Queued {
		return store.ConnectorLifecycleRun{}, ErrChanged
	}
	now := time.Now().UTC()
	attempt.Status, attempt.StartedAt = Running, &now
	run.Status = Running
	return l.save(ctx, run, now)
}

// Record accepts a result and a redacted reason from the current attempt.
// Recovery may record unknown or cancelled for a job that was still queued.
func (l *Leaf) Record(ctx context.Context, runID string, generation int64, jobID, status, reason string) (store.ConnectorLifecycleRun, error) {
	run, err := l.current(ctx, runID, generation)
	if err != nil {
		return store.ConnectorLifecycleRun{}, err
	}
	attempt, err := currentAttempt(run, jobID)
	if err != nil {
		return store.ConnectorLifecycleRun{}, err
	}
	switch status {
	case Succeeded, Skipped, Failed:
		if attempt.Status != Running {
			return store.ConnectorLifecycleRun{}, ErrChanged
		}
		if status == Skipped && attempt.StepID == ForceRemoveStepID {
			return store.ConnectorLifecycleRun{}, ErrChanged
		}
	case Unknown:
	case Cancelled:
		if attempt.Status != Queued {
			return store.ConnectorLifecycleRun{}, ErrChanged
		}
	default:
		return store.ConnectorLifecycleRun{}, errs.Invalidf("status", "Unknown lifecycle step result.")
	}
	now := time.Now().UTC()
	attempt.Status, attempt.Error, attempt.FinishedAt = status, reason, &now
	if status == Succeeded || status == Skipped {
		run.Status, run.Error = Ready, ""
	} else {
		run.Status, run.Error = Attention, reason
	}
	return l.save(ctx, run, now)
}

func currentAttempt(run store.ConnectorLifecycleRun, jobID string) (*store.ConnectorLifecycleAttempt, error) {
	if (run.Status != Queued && run.Status != Running) || len(run.Attempts) == 0 {
		return nil, ErrChanged
	}
	attempt := &run.Attempts[len(run.Attempts)-1]
	if attempt.JobID != jobID || attempt.Status != run.Status {
		return nil, ErrChanged
	}
	return attempt, nil
}

// Complete ends an idle run. Keep it in the same transaction as final
// install changes and resolving the queue pause.
func (l *Leaf) Complete(ctx context.Context, runID string, generation int64, status, reason string) (store.ConnectorLifecycleRun, error) {
	run, err := l.current(ctx, runID, generation)
	if err != nil {
		return store.ConnectorLifecycleRun{}, err
	}
	switch status {
	case Done:
		if !completedSteps(run) {
			return store.ConnectorLifecycleRun{}, ErrChanged
		}
	case Abandoned:
		if run.Status != Pending && run.Status != Ready && run.Status != Attention {
			return store.ConnectorLifecycleRun{}, ErrChanged
		}
		if len(run.Attempts) != 0 {
			last := run.Attempts[len(run.Attempts)-1]
			if last.StepID == ForceRemoveStepID && (run.Status != Ready || last.Status != Succeeded) {
				return store.ConnectorLifecycleRun{}, ErrChanged
			}
		}
	default:
		return store.ConnectorLifecycleRun{}, errs.Invalidf("status", "Choose done or abandoned.")
	}
	now := time.Now().UTC()
	run.Status, run.Error, run.FinishedAt = status, reason, &now
	return l.save(ctx, run, now)
}

func completedSteps(run store.ConnectorLifecycleRun) bool {
	if len(run.Steps) == 0 {
		return run.Status == Pending && len(run.Attempts) == 0
	}
	if run.Status != Ready || len(run.Attempts) == 0 {
		return false
	}
	last := run.Attempts[len(run.Attempts)-1]
	return last.StepID == run.Steps[len(run.Steps)-1].ID &&
		(last.Status == Succeeded || last.Status == Skipped || (last.Recovery != nil && last.Recovery.Decision == ConfirmedStep))
}
