package service

import (
	"context"
	"fmt"
	"slices"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connectorlifecycle"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/extconn"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

const (
	connectorReconcileAction = "connector.lifecycle_reconcile"
	connectorResumeAction    = "connector.lifecycle_resume"
	connectorForceAction     = "connector.force_remove_requested"
	connectorForceDoneAction = "connector.force_remove"
)

// Evidence is a redacted reference to the operator's verification or
// abandonment decision. The job and generation identify what they inspected.
type connectorRecoveryRequest struct {
	RunID      string
	JobID      string
	Generation int64
	Evidence   string
}

func recoveryConnectorRun(ctx context.Context, leaf *connectorlifecycle.Leaf, installID string, req connectorRecoveryRequest) (store.ConnectorLifecycleRun, error) {
	run, err := leaf.Active(ctx, installID)
	if err != nil {
		return store.ConnectorLifecycleRun{}, err
	}
	if run.ID != req.RunID || run.Generation != req.Generation || run.Status != connectorlifecycle.Attention ||
		len(run.Attempts) == 0 || run.Attempts[len(run.Attempts)-1].JobID != req.JobID {
		return store.ConnectorLifecycleRun{}, jobs.ErrPauseChanged
	}
	return run, nil
}

// confirmConnectorLifecycleStep records a verified provider result without
// replaying the command. Runtime verification remains job-owned.
func (o *Orchestrator) confirmConnectorLifecycleStep(ctx context.Context, by *Principal, org *string, installID string, req connectorRecoveryRequest) (store.ConnectorLifecycleRun, error) {
	if _, err := o.installAuth(ctx, by, org, installID); err != nil {
		return store.ConnectorLifecycleRun{}, err
	}
	var confirmed store.ConnectorLifecycleRun
	err := func() error {
		defer o.xinst.lock(org)()
		return o.store.Tx(ctx, func(tx store.Tx) error {
			leaf := connectorlifecycle.New(tx.ConnectorLifecycleRuns)
			run, err := recoveryConnectorRun(ctx, leaf, installID, req)
			if err != nil {
				return err
			}
			if run.Stage == connectorlifecycle.Upgrade && run.Attempts[len(run.Attempts)-1].Status == connectorlifecycle.Failed {
				return errs.Conflictf("A known local upgrade failure must roll back.")
			}
			previous, err := tx.Jobs.Get(ctx, req.JobID)
			if err != nil {
				return err
			}
			if previous.Lane != job.System || previous.OperationID != req.RunID || previous.FinishedAt == nil || !job.Terminal(previous.State) {
				return jobs.ErrPauseChanged
			}
			pauses, err := tx.JobPauses.List(ctx)
			if err != nil {
				return err
			}
			keys := job.ClaimSet(job.Connector(installID))
			if !slices.ContainsFunc(pauses, func(p store.JobPause) bool {
				return p.OperationID == run.ID && p.JobID == req.JobID && slices.Contains(keys, p.Resource)
			}) {
				return jobs.ErrPauseChanged
			}
			decision := connectorlifecycle.RecoveryDecision{ActorID: by.User.ID, ActorKeyID: by.KeyID, Evidence: req.Evidence}
			confirmed, err = leaf.Reconcile(ctx, run.ID, run.Generation, req.JobID, decision)
			if err != nil {
				return err
			}
			return auditConnectorRecovery(ctx, tx, run, previous, decision, connectorReconcileAction)
		})
	}()
	if err != nil {
		return store.ConnectorLifecycleRun{}, err
	}
	o.advanceConnectorLifecycle(ctx, confirmed.ID)
	return confirmed, nil
}

// resumeReconciledConnectorRuntime authorizes one fresh runtime readiness
// attempt after the operator verifies the possible external effects.
func (o *Orchestrator) resumeReconciledConnectorRuntime(ctx context.Context, by *Principal, org *string, installID string, req connectorRecoveryRequest) (store.ConnectorLifecycleRun, error) {
	return o.queueConnectorRecovery(ctx, by, org, installID, req, false)
}

// forceConnectorRemoval authorizes local teardown while leaving unfinished
// external cleanup recorded in the lifecycle history.
func (o *Orchestrator) forceConnectorRemoval(ctx context.Context, by *Principal, org *string, installID string, req connectorRecoveryRequest) (store.ConnectorLifecycleRun, error) {
	return o.queueConnectorRecovery(ctx, by, org, installID, req, true)
}

func (o *Orchestrator) queueConnectorRecovery(ctx context.Context, by *Principal, org *string, installID string, req connectorRecoveryRequest, force bool) (store.ConnectorLifecycleRun, error) {
	if _, err := o.installAuth(ctx, by, org, installID); err != nil {
		return store.ConnectorLifecycleRun{}, err
	}
	defer o.xinst.lock(org)()
	run, err := recoveryConnectorRun(ctx, o.connectorLifecycle, installID, req)
	if err != nil {
		return store.ConnectorLifecycleRun{}, err
	}
	attempt := run.Attempts[len(run.Attempts)-1]
	step := store.ConnectorLifecycleStep{ID: attempt.StepID}
	if force {
		if run.Stage != connectorlifecycle.Remove {
			return store.ConnectorLifecycleRun{}, errs.Conflictf("Force removal needs an incomplete removal operation.")
		}
		step.ID = connectorlifecycle.ForceRemoveStepID
	}
	ctx = store.WithActor(ctx, by.User.ID, by.KeyID)
	return o.queueConnectorLifecycle(ctx, run, step, req.JobID, connectorLifecycleStart{
		queue: func(ctx context.Context, tx store.Tx, run store.ConnectorLifecycleRun, next store.Job) (store.ConnectorLifecycleRun, error) {
			leaf := connectorlifecycle.New(tx.ConnectorLifecycleRuns)
			decision := connectorlifecycle.RecoveryDecision{ActorID: by.User.ID, ActorKeyID: by.KeyID, Evidence: req.Evidence}
			record, action := leaf.QueueReconciledRetry, connectorResumeAction
			if force {
				record, action = leaf.QueueForceRemoval, connectorForceAction
			}
			queued, err := record(ctx, run.ID, run.Generation, req.JobID, next.ID, decision)
			if err != nil {
				return store.ConnectorLifecycleRun{}, err
			}
			previous, err := tx.Jobs.Get(ctx, req.JobID)
			if err != nil {
				return store.ConnectorLifecycleRun{}, err
			}
			return queued, auditConnectorRecovery(ctx, tx, run, previous, decision, action)
		},
	})
}

func auditConnectorRecovery(ctx context.Context, tx store.Tx, run store.ConnectorLifecycleRun, previous store.Job, decision connectorlifecycle.RecoveryDecision, action string) error {
	attempt := run.Attempts[len(run.Attempts)-1]
	return audit(tx).Append(ctx, securitylog.Event{
		Action: action, ActorID: decision.ActorID, KeyID: decision.ActorKeyID,
		TargetKind: "connector_install", TargetID: run.InstallID,
		Detail: fmt.Sprintf("operation=%s step=%s prior_job=%s prior_status=%s", run.ID, attempt.StepID, previous.ID, attempt.Status),
	})
}

func (o *Orchestrator) executeConnectorForceRemoval(ctx context.Context, in store.ConnectorInstall, run store.ConnectorLifecycleRun) connectorStepResult {
	if run.Stage != connectorlifecycle.Remove {
		return connectorStepResult{Status: connectorlifecycle.Failed, Reason: "An active removal operation is required."}
	}
	if reachable, err := o.nodeAskable(ctx, in.NodeID); err != nil || !reachable {
		return connectorStepResult{Status: connectorlifecycle.Failed, Reason: "The connector node is unavailable. Local cleanup is still required."}
	}
	if o.IsTailscaleInstall(ctx, in.ID) {
		if err := o.detachProxyPrivate(ctx, in.ID); err != nil {
			return connectorStepResult{Status: connectorlifecycle.Failed, Reason: "Could not confirm private serving was closed."}
		}
	}
	if err := o.stopConnectorServing(ctx, in.ID, in.NodeID); err != nil {
		return connectorStepResult{Status: connectorlifecycle.Unknown, Reason: "Could not confirm that connector processes stopped. Local cleanup is still required."}
	}
	if err := o.RemoveConnectorRuntime(ctx, in.ID, in.NodeID); err != nil {
		return connectorStepResult{Status: connectorlifecycle.Failed, Reason: "Could not remove the connector runtime network. Local cleanup is still required."}
	}
	return connectorStepResult{Status: connectorlifecycle.Succeeded}
}

func (o *Orchestrator) finishConnectorForceRemoval(ctx context.Context, run store.ConnectorLifecycleRun, jobID string) error {
	err := o.jobs.ResolveWith(ctx, run.ID, jobID, func(ctx context.Context, tx store.Tx) error {
		previous, err := tx.Jobs.Get(ctx, jobID)
		if err != nil {
			return err
		}
		if _, err := connectorlifecycle.New(tx.ConnectorLifecycleRuns).Complete(ctx, run.ID, run.Generation,
			connectorlifecycle.Abandoned, "Local cleanup completed. Unfinished provider work was abandoned by the operator."); err != nil {
			return err
		}
		if err := audit(tx).Append(ctx, securitylog.Event{
			Action: connectorForceDoneAction, ActorID: previous.ActorID, KeyID: previous.ActorKeyID,
			TargetKind: "connector_install", TargetID: run.InstallID,
			Detail: fmt.Sprintf("operation=%s job=%s provider_cleanup=abandoned", run.ID, previous.ID),
		}); err != nil {
			return err
		}
		if err := deleteConnectorRemovalAccounts(ctx, tx, run); err != nil {
			return err
		}
		if err := finishTSRemoval(ctx, tx, run.InstallID); err != nil {
			return err
		}
		return extconn.New(tx.ConnectorInstalls, tx.ConnectorGrants, tx.ConnectorKV).Delete(ctx, run.InstallID)
	})
	if err == nil {
		o.clearInstallProblems(ctx, run.InstallID)
	}
	return err
}
