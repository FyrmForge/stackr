package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/extmanifest"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connectorlifecycle"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/dnscap"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/extconn"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

const (
	kindConnectorRemoval     jobs.Kind = "connector-removal"
	kindConnectorInstall     jobs.Kind = "connector-install"
	kindConnectorUpgrade     jobs.Kind = "connector-upgrade"
	connectorStopServing               = "_stop_serving"
	connectorRemoveRuntime             = "_remove_runtime"
	connectorActivateRuntime           = connectorlifecycle.ActivateRuntimeStepID
)

var errConnectorLifecycleActive = errs.Conflictf("A lifecycle operation is in progress for this connector.")

type connectorLifecycleJob struct {
	RunID  string `json:"run_id"`
	StepID string `json:"step_id"`
}

type connectorLifecycleStart struct {
	prepare func(context.Context, store.Tx) error
	capture func(context.Context, store.Tx, store.ConnectorLifecycleRun) error
	replace store.ConnectorLifecycleRun
	queue   func(context.Context, store.Tx, store.ConnectorLifecycleRun, store.Job) (store.ConnectorLifecycleRun, error)
}

func connectorLifecycleKind(stage string) jobs.Kind {
	switch stage {
	case connectorlifecycle.Install:
		return kindConnectorInstall
	case connectorlifecycle.Remove:
		return kindConnectorRemoval
	case connectorlifecycle.Upgrade:
		return kindConnectorUpgrade
	default:
		return ""
	}
}

// connectorLifecycleAvailable gates ordinary use and mutations even if a
// caller still holds a reference to the previous connector kind.
func (o *Orchestrator) connectorLifecycleAvailable(ctx context.Context, id string) error {
	_, err := o.connectorLifecycle.Active(ctx, id)
	if errors.Is(err, errs.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return errConnectorLifecycleActive
}

func (o *Orchestrator) connectorRemovalPrior(ctx context.Context, id string) (store.ConnectorLifecycleRun, error) {
	prior, err := o.connectorLifecycle.Active(ctx, id)
	switch {
	case errors.Is(err, errs.ErrNotFound):
		return store.ConnectorLifecycleRun{}, nil
	case err != nil:
		return store.ConnectorLifecycleRun{}, err
	case prior.Stage == connectorlifecycle.Install && prior.Status == connectorlifecycle.Attention && len(prior.Attempts) > 0:
		return prior, nil
	default:
		return store.ConnectorLifecycleRun{}, errConnectorLifecycleActive
	}
}

func (o *Orchestrator) startConnectorRemoval(ctx context.Context, by *Principal, org *string, id string, req ConnectorRemovalIn) (store.ConnectorLifecycleRun, error) {
	if _, err := o.installAuth(ctx, by, org, id); err != nil {
		return store.ConnectorLifecycleRun{}, err
	}
	defer o.xinst.lock(org)()
	in, err := o.extconn.Get(ctx, id)
	if err != nil {
		return store.ConnectorLifecycleRun{}, err
	}
	plan, run, prior, err := o.connectorRemovalPlan(ctx, in)
	if err != nil {
		return store.ConnectorLifecycleRun{}, err
	}
	if req.Revision == "" || !hmac.Equal([]byte(req.Revision), []byte(plan.Revision)) {
		return store.ConnectorLifecycleRun{}, errs.Conflictf("The removal review changed. Review the connector removal again.")
	}
	if err := approvedConnectorPermissions(in.Label, plan.Permissions, req.Approved); err != nil {
		return store.ConnectorLifecycleRun{}, err
	}
	kind := connectorKindPrefix + in.ID
	run.ID = uuid.NewString()
	run.ActorID, run.ActorKeyID = by.User.ID, by.KeyID
	ctx = store.WithActor(ctx, run.ActorID, run.ActorKeyID)
	// Remove the kind before the transaction rechecks the reviewed account
	// set. Concurrent account writes either precede the freeze or fail it.
	entry, registered := o.kinds.Entry(kind)
	o.RemoveConnectorKind(kind)
	queued, err := o.queueConnectorLifecycle(ctx, run, run.Steps[0], "", connectorLifecycleStart{replace: prior, prepare: func(ctx context.Context, tx store.Tx) error {
		if err := prepareConnectorRemovalAccounts(ctx, tx, run, plan.dependencies); err != nil {
			return err
		}
		if plan.tailscale {
			return prepareTSRemoval(ctx, tx, in.ID, plan.CutsOffPanel)
		}
		return nil
	}})
	if err != nil && registered {
		if restoreErr := o.AddConnectorKind(entry.Kind, entry.Owner); restoreErr != nil {
			return store.ConnectorLifecycleRun{}, errors.Join(err, restoreErr)
		}
	}
	return queued, err
}

func (o *Orchestrator) queueConnectorLifecycle(ctx context.Context, run store.ConnectorLifecycleRun, step store.ConnectorLifecycleStep, previous string, start connectorLifecycleStart) (store.ConnectorLifecycleRun, error) {
	kind := connectorLifecycleKind(run.Stage)
	if kind == "" {
		return store.ConnectorLifecycleRun{}, errs.Invalidf("stage", "This connector lifecycle stage is unavailable.")
	}
	payload, err := json.Marshal(connectorLifecycleJob{RunID: run.ID, StepID: step.ID})
	if err != nil {
		return store.ConnectorLifecycleRun{}, err
	}
	var queued store.ConnectorLifecycleRun
	q := jobs.Step{
		OperationID: run.ID, PreviousJobID: previous, Phase: step.ID, Reason: "Connector lifecycle work is in progress",
		Resources: job.ClaimSet(job.Connector(run.InstallID)), Kind: kind, Payload: string(payload),
		Record: func(ctx context.Context, tx store.Tx, j store.Job) error {
			leaf := connectorlifecycle.New(tx.ConnectorLifecycleRuns)
			if previous == "" {
				if run.Stage == connectorlifecycle.Remove {
					if err := checkConnectorRemovalAccounts(ctx, tx, run); err != nil {
						return err
					}
				}
				if start.replace.ID != "" {
					if _, err := leaf.Complete(ctx, start.replace.ID, start.replace.Generation, connectorlifecycle.Abandoned, "Removal was requested for this incomplete installation."); err != nil {
						return err
					}
				}
				if start.prepare != nil {
					if err := start.prepare(ctx, tx); err != nil {
						return err
					}
				}
				var err error
				run, err = leaf.Create(ctx, run)
				if err != nil {
					return err
				}
				if start.capture != nil {
					if err := start.capture(ctx, tx, run); err != nil {
						return err
					}
				}
			}
			var err error
			switch {
			case start.queue != nil:
				queued, err = start.queue(ctx, tx, run, j)
			case step.ID == connectorlifecycle.RollbackStepID:
				queued, err = leaf.QueueRollback(ctx, run.ID, run.Generation, j.ID)
			default:
				queued, err = leaf.Queue(ctx, run.ID, run.Generation, step.ID, j.ID)
			}
			if err != nil || j.ActorID == "" {
				return err
			}
			return audit(tx).Append(ctx, securitylog.Event{
				Action: securitylog.JobQueue, ActorID: j.ActorID, KeyID: j.ActorKeyID,
				TargetKind: "job", TargetID: j.ID, Detail: fmt.Sprintf("kind=%s operation=%s step=%s", j.Kind, run.ID, step.ID),
			})
		},
	}
	if start.replace.ID != "" {
		_, err = o.jobs.ReplaceStep(ctx, start.replace.ID, start.replace.Attempts[len(start.replace.Attempts)-1].JobID, q)
	} else {
		_, err = o.jobs.EnqueueStep(ctx, q)
	}
	if err != nil {
		return store.ConnectorLifecycleRun{}, err
	}
	return queued, nil
}

// retryConnectorRemoval retries exactly the attempt the operator inspected.
// The lifecycle leaf also checks the pinned step's retry declaration.
func (o *Orchestrator) retryConnectorRemoval(ctx context.Context, by *Principal, org *string, id, runID string, generation int64) (store.ConnectorLifecycleRun, error) {
	return o.retryConnectorLifecycle(ctx, by, org, id, runID, generation, connectorlifecycle.Remove)
}

func (o *Orchestrator) retryConnectorLifecycle(ctx context.Context, by *Principal, org *string, id, runID string, generation int64, stage string) (store.ConnectorLifecycleRun, error) {
	if _, err := o.installAuth(ctx, by, org, id); err != nil {
		return store.ConnectorLifecycleRun{}, err
	}
	defer o.xinst.lock(org)()
	run, err := o.connectorLifecycle.Active(ctx, id)
	if err != nil {
		return store.ConnectorLifecycleRun{}, err
	}
	if run.ID != runID || run.Generation != generation || (stage != "" && run.Stage != stage) || run.Status != connectorlifecycle.Attention || len(run.Attempts) == 0 {
		return store.ConnectorLifecycleRun{}, jobs.ErrPauseChanged
	}
	attempt := run.Attempts[len(run.Attempts)-1]
	if by != nil {
		ctx = store.WithActor(ctx, by.User.ID, by.KeyID)
	}
	if run.Stage == connectorlifecycle.Upgrade && attempt.StepID == connectorlifecycle.RollbackStepID {
		if err := o.mayRetryConnectorRollback(ctx, run, attempt); err != nil {
			return store.ConnectorLifecycleRun{}, err
		}
		return o.queueConnectorLifecycle(ctx, run, connectorRollbackStep(), attempt.JobID, connectorLifecycleStart{})
	}
	if run.Stage == connectorlifecycle.Upgrade && attempt.Status == connectorlifecycle.Failed {
		return store.ConnectorLifecycleRun{}, errs.Conflictf("This upgrade is waiting for rollback.")
	}
	for _, step := range run.Steps {
		if step.ID == attempt.StepID {
			return o.queueConnectorLifecycle(ctx, run, step, attempt.JobID, connectorLifecycleStart{})
		}
	}
	return store.ConnectorLifecycleRun{}, jobs.ErrPauseChanged
}

func (o *Orchestrator) runConnectorLifecycle(ctx context.Context, j *jobs.Run, p connectorLifecycleJob) error {
	if j.Job.Lane != job.System || j.Job.OperationID != p.RunID {
		return jobs.ErrPauseChanged
	}
	run, err := o.connectorLifecycle.Get(ctx, p.RunID)
	if err != nil {
		return err
	}
	if string(connectorLifecycleKind(run.Stage)) != j.Job.Kind || len(run.Attempts) == 0 {
		return jobs.ErrPauseChanged
	}
	attempt := run.Attempts[len(run.Attempts)-1]
	if attempt.StepID != p.StepID || attempt.JobID != j.Job.ID {
		return jobs.ErrPauseChanged
	}
	run, err = o.connectorLifecycle.Begin(ctx, run.ID, run.Generation, j.Job.ID)
	if err != nil {
		return err
	}
	result := o.executeConnectorLifecycle(ctx, run, p.StepID)
	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if _, err := o.connectorLifecycle.Record(recordCtx, run.ID, run.Generation, j.Job.ID, result.Status, result.Reason); err != nil {
		return err
	}
	if result.Status != connectorlifecycle.Succeeded && result.Status != connectorlifecycle.Skipped {
		return errors.New("connector lifecycle step requires recovery")
	}
	return nil
}

func (o *Orchestrator) executeConnectorLifecycle(ctx context.Context, run store.ConnectorLifecycleRun, step string) connectorStepResult {
	fail := func(reason string) connectorStepResult {
		return connectorStepResult{Status: connectorlifecycle.Failed, Reason: reason}
	}
	in, err := o.extconn.Get(ctx, run.InstallID)
	if err != nil {
		return fail("Could not load the connector installation.")
	}
	if run.Stage == connectorlifecycle.Upgrade && step == connectorlifecycle.RollbackStepID {
		return o.rollbackConnectorUpgrade(ctx, in, run)
	}
	if step == connectorlifecycle.ForceRemoveStepID {
		return o.executeConnectorForceRemoval(ctx, in, run)
	}
	if run.Stage == connectorlifecycle.Remove {
		if err := o.checkConnectorRemovalRuntime(ctx, in, run); err != nil {
			return fail("The connector's account settings or removal dependencies changed.")
		}
		ctx = withConnectorRemovalRun(ctx, run)
	} else if in.Image != run.Image || in.Digest != run.ImageDigest || in.Manifest != run.Manifest ||
		(run.Stage != connectorlifecycle.Upgrade && connectorRuntimeRevision(in) != run.SettingsRevision) {
		return fail("The connector no longer matches its reviewed image and runtime settings.")
	}
	var upgradeManifest *extmanifest.Manifest
	if run.Stage == connectorlifecycle.Upgrade {
		upgradeManifest, err = extmanifest.ParseWithLifecycle([]byte(run.Manifest), o.builtinKind)
		if err != nil || connectorLocalUpgrade(upgradeManifest) != nil {
			return fail("This upgrade cannot be verified as local-only.")
		}
	}
	switch step {
	case connectorStopServing:
		if err := o.closeConnectorRoutes(ctx, in); err != nil {
			return fail("Could not confirm connector serving was closed.")
		}
		err = o.stopConnectorServing(ctx, in.ID, in.NodeID)
	case connectorRemoveRuntime:
		err = o.RemoveConnectorRuntime(ctx, in.ID, in.NodeID)
	case connectorActivateRuntime:
		result := o.activateConnectorRuntime(ctx, in)
		if result.Status != connectorlifecycle.Succeeded {
			activeStage, err := o.connectorActiveStage(in)
			if err == nil && activeStage != nil && connectorUpgradeInternet(activeStage.Permissions) {
				return connectorStepResult{Status: connectorlifecycle.Unknown, Reason: "The active runtime may have changed external state before its readiness check ended."}
			}
		}
		return result
	default:
		m := upgradeManifest
		if m == nil {
			m, err = extmanifest.ParseWithLifecycle([]byte(run.Manifest), o.builtinKind)
			if err != nil {
				return fail("Could not read the connector's reviewed manifest.")
			}
		}
		return o.runConnectorLifecycleStep(ctx, in, m, run.Stage, step, run.SourceVersion, run.TargetVersion)
	}
	if ctx.Err() != nil && err != nil {
		return connectorStepResult{Status: connectorlifecycle.Unknown, Reason: "The local runtime operation was interrupted."}
	}
	if err != nil {
		return fail("Could not confirm that the connector stopped on its node.")
	}
	return connectorStepResult{Status: connectorlifecycle.Succeeded}
}

// The subnet can change when a finite step needs an isolated storage bridge.
func connectorRuntimeRevision(in store.ConnectorInstall) string {
	settings := fmt.Sprintf("%q:%d:%d:%g", in.NodeID, in.Port, in.MemoryMB, in.CPULimit)
	return fmt.Sprintf("%x", sha256.Sum256([]byte(settings)))
}

func (o *Orchestrator) reconcileConnectorLifecycle(ctx context.Context) {
	runs, err := o.connectorLifecycle.ListOpen(ctx)
	if err != nil {
		slog.Warn("connector lifecycle: read active operations", "err", err)
		return
	}
	for _, run := range runs {
		if connectorLifecycleKind(run.Stage) != "" {
			o.advanceConnectorLifecycle(ctx, run.ID)
		}
	}
}

func (o *Orchestrator) connectorLifecycleEnded(j store.Job) {
	if (j.Kind != string(kindConnectorRemoval) && j.Kind != string(kindConnectorInstall) && j.Kind != string(kindConnectorUpgrade)) || j.Lane != job.System || j.OperationID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	o.advanceConnectorLifecycle(ctx, j.OperationID)
}

// advanceConnectorLifecycle never starts a step after an uncertain outcome.
// It can continue after a restart when the prior result was already durable.
func (o *Orchestrator) advanceConnectorLifecycle(ctx context.Context, runID string) {
	if err := o.advanceConnectorLifecycleStep(ctx, runID); err != nil && !errors.Is(err, jobs.ErrPauseChanged) && !errors.Is(err, connectorlifecycle.ErrChanged) {
		slog.Warn("connector lifecycle: advance", "operation", runID, "err", err)
	}
}

func (o *Orchestrator) advanceConnectorLifecycleStep(ctx context.Context, runID string) error {
	run, err := o.connectorLifecycle.Get(ctx, runID)
	if err != nil {
		return err
	}
	if run.FinishedAt != nil {
		return nil
	}
	if len(run.Attempts) == 0 {
		return jobs.ErrPauseChanged
	}
	a := run.Attempts[len(run.Attempts)-1]
	j, err := o.jobs.Get(ctx, a.JobID)
	if err != nil || !job.Terminal(j.State) {
		return err
	}
	switch run.Status {
	case connectorlifecycle.Attention:
		if run.Stage == connectorlifecycle.Upgrade && a.Status == connectorlifecycle.Failed && a.StepID != connectorlifecycle.RollbackStepID {
			manifest, err := extmanifest.ParseWithLifecycle([]byte(run.Manifest), o.builtinKind)
			if err != nil {
				return err
			}
			if err := connectorLocalUpgrade(manifest); err != nil {
				return err
			}
			_, err = o.queueConnectorLifecycle(ctx, run, connectorRollbackStep(), a.JobID, connectorLifecycleStart{})
			return err
		}
		return nil
	case connectorlifecycle.Queued, connectorlifecycle.Running:
		status, reason := connectorlifecycle.Unknown, "The step ended without a confirmed result."
		if j.State == job.Cancelled && a.StartedAt == nil {
			status, reason = connectorlifecycle.Cancelled, "The step was stopped before it ran."
		}
		_, err = o.connectorLifecycle.Record(ctx, run.ID, run.Generation, j.ID, status, reason)
		return err
	case connectorlifecycle.Ready:
		if a.Status == connectorlifecycle.Succeeded {
			switch a.StepID {
			case connectorRemoveRuntime:
				return o.finishConnectorRemoval(ctx, run, j.ID)
			case connectorlifecycle.ForceRemoveStepID:
				return o.finishConnectorForceRemoval(ctx, run, j.ID)
			case connectorActivateRuntime:
				if run.Stage == connectorlifecycle.Upgrade {
					return o.finishConnectorUpgrade(ctx, run, j.ID, false)
				}
				return o.finishConnectorInstall(ctx, run, j.ID)
			case connectorlifecycle.RollbackStepID:
				return o.finishConnectorUpgrade(ctx, run, j.ID, true)
			}
		}
		for i := 0; i+1 < len(run.Steps); i++ {
			if run.Steps[i].ID == a.StepID {
				_, err = o.queueConnectorLifecycle(ctx, run, run.Steps[i+1], j.ID, connectorLifecycleStart{})
				return err
			}
		}
	}
	return jobs.ErrPauseChanged
}

func (o *Orchestrator) closeConnectorRoutes(ctx context.Context, in store.ConnectorInstall) error {
	rows, err := removalAccountRows(ctx, o.store.Tables, in)
	if err != nil {
		return err
	}
	accounts := make(map[string]bool, len(rows))
	for _, row := range rows {
		accounts[row.ID] = true
	}
	tailscale := o.IsTailscaleInstall(ctx, in.ID)
	if len(accounts) == 0 && !tailscale {
		return nil
	}
	plan, err := o.ingressPlan(ctx)
	if err != nil {
		return err
	}
	affected := map[string]bool{}
	for _, p := range plan.Hosts {
		if tailscale && p.Private {
			affected[p.Host] = true
		}
	}
	zones, err := o.dns.All(ctx)
	if err != nil {
		return err
	}
	if (tailscale && len(plan.Unknown) != 0) || slices.ContainsFunc(zones, func(z store.DNSDomain) bool { return accounts[z.ConnectorID] }) {
		domains, err := o.domains.List(ctx)
		if err != nil {
			return err
		}
		for _, d := range domains {
			if z, ok := dnscap.ZoneOf(d.Host, zones); ok && accounts[z.ConnectorID] {
				affected[canonHost(d.Host)] = true
			}
		}
		if tailscale {
			picks, memo := domain.HostIngresses(domains), map[string]rowFacts{}
			for host := range plan.Unknown {
				if o.couldBeTailscale(ctx, host, domains, picks, memo) {
					affected[host] = true
				}
			}
		}
	}
	for host := range affected {
		p, known := plan.Hosts[host]
		if !known || p.PublicRoute || p.PublicRecords || p.PrivateRoute || p.SplitDNS {
			return errs.Conflictf("Could not confirm that the route for %s is closed.", host)
		}
	}
	if tailscale && plan.Panel != nil && (plan.Panel.PrivateRoute || plan.Panel.SplitDNS) {
		return errs.Conflictf("The panel's private route is still open.")
	}
	if len(affected) == 0 {
		if tailscale {
			return o.detachProxyPrivate(ctx, in.ID)
		}
		return nil
	}
	need, err := o.proxyNodes(ctx, nil)
	if err != nil {
		return err
	}
	// The build gives every public proxy the closed-host deny routes, even
	// where no exact app route was placed. They carry no app-row ID, so the
	// route repair path cannot substitute a held route for a deny route.
	if err := o.proxyConfigApplied(ctx, need); err != nil {
		return err
	}
	if tailscale {
		return o.disconnectProxyPrivate(ctx, in.ID)
	}
	return nil
}

func (o *Orchestrator) finishConnectorRemoval(ctx context.Context, run store.ConnectorLifecycleRun, jobID string) error {
	err := o.jobs.ResolveWith(ctx, run.ID, jobID, func(ctx context.Context, tx store.Tx) error {
		leaf := connectorlifecycle.New(tx.ConnectorLifecycleRuns)
		if _, err := leaf.Complete(ctx, run.ID, run.Generation, connectorlifecycle.Done, ""); err != nil {
			return err
		}
		if err := audit(tx).Append(ctx, securitylog.Event{
			Action: securitylog.ConnectorRemove, ActorID: run.ActorID, KeyID: run.ActorKeyID,
			TargetKind: "connector_install", TargetID: run.InstallID,
			Detail: fmt.Sprintf("operation=%s digest=%s", run.ID, run.ImageDigest),
		}); err != nil {
			return err
		}
		if err := finishConnectorRemovalAccounts(ctx, tx, run); err != nil {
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

func connectorRollbackStep() store.ConnectorLifecycleStep {
	return store.ConnectorLifecycleStep{ID: connectorlifecycle.RollbackStepID, Name: "Restore and verify the previous runtime", RetrySafe: true}
}
