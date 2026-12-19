package connectorlifecycle

import (
	"context"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

const (
	ActivateRuntimeStepID = "_activate_runtime"
	ForceRemoveStepID     = "_force_remove_runtime"

	ConfirmedStep = "confirmed_step"
	RetryRuntime  = "retry_runtime"
	ForceRemoval  = "force_removal"
)

type RecoveryDecision struct {
	ActorID, ActorKeyID string
	Evidence            string
}

// Reconcile confirms a declared provider step after an operator checked its
// effects. The original result stays in the attempt history. Local runtime
// work still needs a successful job before the installation can advance.
func (l *Leaf) Reconcile(ctx context.Context, runID string, generation int64, previousJobID string, decision RecoveryDecision) (store.ConnectorLifecycleRun, error) {
	run, err := l.current(ctx, runID, generation)
	if err != nil {
		return store.ConnectorLifecycleRun{}, err
	}
	attempt, err := recoveryAttempt(run, previousJobID)
	if err != nil || (attempt.Status != Failed && attempt.Status != Unknown) || strings.HasPrefix(attempt.StepID, "_") {
		return store.ConnectorLifecycleRun{}, ErrChanged
	}
	if err := recordRecovery(ctx, attempt, ConfirmedStep, decision); err != nil {
		return store.ConnectorLifecycleRun{}, err
	}
	run.Status, run.Error = Ready, ""
	return l.save(ctx, run, attempt.Recovery.RecordedAt)
}

// QueueReconciledRetry admits a new readiness attempt after an operator has
// checked the effects of the preceding uncertain runtime attempt.
func (l *Leaf) QueueReconciledRetry(ctx context.Context, runID string, generation int64, previousJobID, newJobID string, decision RecoveryDecision) (store.ConnectorLifecycleRun, error) {
	run, err := l.current(ctx, runID, generation)
	if err != nil {
		return store.ConnectorLifecycleRun{}, err
	}
	attempt, err := recoveryAttempt(run, previousJobID)
	if err != nil || attempt.Status != Unknown || !reconciledRuntime(run.Stage, attempt.StepID) {
		return store.ConnectorLifecycleRun{}, ErrChanged
	}
	if err := recordRecovery(ctx, attempt, RetryRuntime, decision); err != nil {
		return store.ConnectorLifecycleRun{}, err
	}
	return l.queueAttempt(ctx, run, attempt.StepID, attempt.Number+1, newJobID)
}

func reconciledRuntime(stage, stepID string) bool {
	return (stage == Install || stage == Upgrade) && stepID == ActivateRuntimeStepID ||
		stage == Upgrade && stepID == RollbackStepID
}

// QueueForceRemoval leaves unfinished provider work in the audit history
// and queues only removal of the local runtime. A failed local attempt may
// be explicitly retried using its own job ID and generation.
func (l *Leaf) QueueForceRemoval(ctx context.Context, runID string, generation int64, previousJobID, newJobID string, decision RecoveryDecision) (store.ConnectorLifecycleRun, error) {
	run, err := l.current(ctx, runID, generation)
	if err != nil {
		return store.ConnectorLifecycleRun{}, err
	}
	attempt, err := recoveryAttempt(run, previousJobID)
	if err != nil || run.Stage != Remove {
		return store.ConnectorLifecycleRun{}, ErrChanged
	}
	if err := recordRecovery(ctx, attempt, ForceRemoval, decision); err != nil {
		return store.ConnectorLifecycleRun{}, err
	}
	number := 1
	if attempt.StepID == ForceRemoveStepID {
		number = attempt.Number + 1
	}
	return l.queueAttempt(ctx, run, ForceRemoveStepID, number, newJobID)
}

func recoveryAttempt(run store.ConnectorLifecycleRun, jobID string) (*store.ConnectorLifecycleAttempt, error) {
	if run.Status != Attention || len(run.Attempts) == 0 {
		return nil, ErrChanged
	}
	attempt := &run.Attempts[len(run.Attempts)-1]
	if attempt.JobID != jobID || attempt.Recovery != nil || attempt.FinishedAt == nil {
		return nil, ErrChanged
	}
	switch attempt.Status {
	case Unknown, Failed, Cancelled:
	default:
		return nil, ErrChanged
	}
	return attempt, nil
}

func recordRecovery(ctx context.Context, attempt *store.ConnectorLifecycleAttempt, action string, decision RecoveryDecision) error {
	if decision.ActorID == "" && decision.ActorKeyID == "" {
		decision.ActorID, decision.ActorKeyID = store.ActorFrom(ctx)
	}
	if decision.ActorID == "" {
		return errs.ErrRefused
	}
	evidence := strings.TrimSpace(decision.Evidence)
	if evidence == "" || !utf8.ValidString(evidence) || utf8.RuneCountInString(evidence) > 512 || strings.ContainsFunc(evidence, unicode.IsControl) {
		return errs.Invalidf("evidence", "Enter a short, redacted description of the recovery decision (at most 512 characters).")
	}
	attempt.Recovery = &store.ConnectorLifecycleRecovery{
		Decision: action, Evidence: evidence, ActorID: decision.ActorID, ActorKeyID: decision.ActorKeyID, RecordedAt: time.Now().UTC(),
	}
	return nil
}
