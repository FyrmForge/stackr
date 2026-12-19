package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/extmanifest"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connectorlifecycle"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

type ConnectorLifecycleStepView struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Warnings    []string `json:"warnings,omitempty"`
	RetrySafe   bool     `json:"retry_safe"`
}

type ConnectorLifecycleStageView struct {
	Stage          string                       `json:"stage"`
	Declared       bool                         `json:"declared"`
	PublicInternet bool                         `json:"public_internet"`
	Warnings       []string                     `json:"warnings,omitempty"`
	Steps          []ConnectorLifecycleStepView `json:"steps,omitempty"`
}

type ConnectorLifecycleView struct {
	RunID          string `json:"run_id"`
	InstallID      string `json:"install_id"`
	Stage          string `json:"stage"`
	Status         string `json:"status"`
	StatusText     string `json:"status_text"`
	Generation     int64  `json:"generation"`
	SourceVersion  string `json:"source_version,omitempty"`
	TargetVersion  string `json:"target_version,omitempty"`
	StepID         string `json:"step_id,omitempty"`
	StepName       string `json:"step_name,omitempty"`
	JobID          string `json:"job_id,omitempty"`
	Attempt        int    `json:"attempt,omitempty"`
	AttemptStatus  string `json:"attempt_status,omitempty"`
	Error          string `json:"error,omitempty"`
	CanRetry       bool   `json:"can_retry"`
	CanConfirm     bool   `json:"can_confirm"`
	CanResume      bool   `json:"can_resume"`
	CanForceRemove bool   `json:"can_force_remove"`
	CanRemove      bool   `json:"can_remove"`
}

// ConnectorLifecycleOutcome is a finished installation or upgrade. It
// carries only the version transition and a stackr-owned summary.
type ConnectorLifecycleOutcome struct {
	RunID         string    `json:"run_id"`
	Stage         string    `json:"stage"`
	Status        string    `json:"status" enum:"completed,rolled_back"`
	SourceVersion string    `json:"source_version,omitempty"`
	TargetVersion string    `json:"target_version,omitempty"`
	Message       string    `json:"message"`
	FinishedAt    time.Time `json:"finished_at"`
}

const connectorRollbackOutcome = "The previous connector version and local state were restored."

func connectorLifecycleOutcome(run store.ConnectorLifecycleRun) *ConnectorLifecycleOutcome {
	if run.FinishedAt == nil {
		return nil
	}
	out := &ConnectorLifecycleOutcome{
		RunID: run.ID, Stage: run.Stage, SourceVersion: run.SourceVersion,
		TargetVersion: run.TargetVersion, FinishedAt: *run.FinishedAt,
	}
	switch {
	case run.Stage == connectorlifecycle.Upgrade && run.Status == connectorlifecycle.Abandoned:
		out.Status, out.Message = "rolled_back", connectorRollbackOutcome
	case run.Stage == connectorlifecycle.Upgrade && run.Status == connectorlifecycle.Done:
		out.Status, out.Message = "completed", "The upgrade completed."
	case run.Stage == connectorlifecycle.Install && run.Status == connectorlifecycle.Done:
		out.Status, out.Message = "completed", "The installation completed."
	default:
		return nil
	}
	return out
}

type ConnectorRemovalPlan struct {
	InstallID      string                       `json:"install_id"`
	Digest         string                       `json:"digest"`
	Revision       string                       `json:"revision"`
	Accounts       int                          `json:"accounts"`
	CutsOffPanel   bool                         `json:"cuts_off_panel,omitempty"`
	PublicInternet bool                         `json:"public_internet"`
	Permissions    []ConnectorPermission        `json:"permissions"`
	Warnings       []string                     `json:"warnings,omitempty"`
	Steps          []ConnectorLifecycleStepView `json:"steps"`
	tailscale      bool
	dependencies   []connectorRemovalDependency
}

type ConnectorRemovalIn struct {
	Revision string   `json:"revision"`
	Approved []string `json:"approved"`
}

type ConnectorRecoveryIn struct {
	RunID      string `json:"run_id"`
	JobID      string `json:"job_id"`
	Generation int64  `json:"generation"`
	Evidence   string `json:"evidence"`
}

func lifecyclePlanOf(m *extmanifest.Manifest) []ConnectorLifecycleStageView {
	if m.Lifecycle == nil {
		return nil
	}
	l := m.Lifecycle
	var upgrade *extmanifest.LifecycleStage
	if l.Upgrade != nil {
		upgrade = &l.Upgrade.LifecycleStage
	}
	return []ConnectorLifecycleStageView{
		lifecycleStageView(connectorlifecycle.Install, l.Install),
		{Stage: "active", Declared: true, PublicInternet: slices.Contains(l.Active.Permissions, extmanifest.LifecyclePublicInternet)},
		lifecycleStageView(connectorlifecycle.Upgrade, upgrade),
		lifecycleStageView(connectorlifecycle.Remove, l.Remove),
	}
}

func lifecycleStageView(stage string, declared *extmanifest.LifecycleStage) ConnectorLifecycleStageView {
	view := ConnectorLifecycleStageView{Stage: stage, Declared: declared != nil}
	if declared != nil {
		view.PublicInternet = slices.Contains(declared.Permissions, extmanifest.LifecyclePublicInternet)
		view.Warnings = declared.Warnings
		for _, step := range declared.Steps {
			view.Steps = append(view.Steps, ConnectorLifecycleStepView{
				ID: step.ID, Name: step.Name, Description: step.Description, Warnings: step.Warnings, RetrySafe: bool(step.RetrySafe),
			})
		}
	}
	return view
}

func (o *Orchestrator) PlanConnectorRemoval(ctx context.Context, by *Principal, org *string, id string) (ConnectorRemovalPlan, error) {
	in, err := o.installAuth(ctx, by, org, id)
	if err != nil {
		return ConnectorRemovalPlan{}, err
	}
	plan, _, _, err := o.connectorRemovalPlan(ctx, in)
	return plan, err
}

func (o *Orchestrator) connectorRemovalPlan(ctx context.Context, in store.ConnectorInstall) (ConnectorRemovalPlan, store.ConnectorLifecycleRun, store.ConnectorLifecycleRun, error) {
	var plan ConnectorRemovalPlan
	var run store.ConnectorLifecycleRun
	prior, err := o.connectorRemovalPrior(ctx, in.ID)
	if err != nil {
		return plan, run, prior, err
	}
	m, err := o.parseStored(in)
	if err != nil {
		return plan, run, prior, err
	}
	if m.Lifecycle == nil {
		return plan, run, prior, errs.Conflictf("This connector uses legacy removal.")
	}
	if in.Image == "" || in.Digest == "" {
		return plan, run, prior, errs.Conflictf("The connector's reviewed image is unavailable.")
	}
	rows, err := removalAccountRows(ctx, o.store.Tables, in)
	if err != nil {
		return plan, run, prior, err
	}
	dependencies, err := connectorRemovalDependencies(ctx, o.store.Tables, rows)
	if err != nil {
		return plan, run, prior, err
	}
	remove := lifecycleStageView(connectorlifecycle.Remove, m.Lifecycle.Remove)
	tailscale := declaresTailscale(m)
	var cutsOffPanel bool
	if tailscale {
		if _, err := reviewedTSBinding(ctx, o.store.Tables, in.ID); err != nil {
			return plan, run, prior, err
		}
		cutsOffPanel, err = o.panelTailnetOnly(ctx)
		if err != nil {
			return plan, run, prior, err
		}
	}
	if len(dependencies) != 0 {
		remove.Warnings = append(remove.Warnings, "Managed DNS domains, configuration bindings, and shares will be kept. They cannot use a removed connection. Private access stays closed if it depended on this connector.")
		for _, dep := range dependencies {
			if dep.Kind == "zone" {
				remove.Warnings = append(remove.Warnings, "DNS management stops for "+dep.Review[0]+".")
			}
		}
	}
	if cutsOffPanel {
		remove.Warnings = append(remove.Warnings, PanelRemovalWarning)
	}
	if prior.ID != "" && !remove.Declared {
		remove.Warnings = append(remove.Warnings, "The incomplete installation may have created external resources. This removal has no provider cleanup steps.")
	}
	permissions := []ConnectorPermission{}
	if remove.PublicInternet {
		permissions = append(permissions, connectorPublicPermission(connectorlifecycle.Remove))
	}
	if asksConnectorRemovalAccounts(m) {
		permissions = append(permissions, connectorRemovalAccountPermission())
	}
	for _, permission := range permissions {
		granted, err := o.extconn.HasGrant(ctx, in.ID, permission.Name)
		if err != nil {
			return plan, run, prior, err
		}
		if !granted {
			return plan, run, prior, errs.Refusedf("%q was not approved for this installation.", permission.Name)
		}
	}
	steps := []ConnectorLifecycleStepView{{ID: connectorStopServing, Name: "Stop serving", RetrySafe: true}}
	steps = append(steps, remove.Steps...)
	steps = append(steps, ConnectorLifecycleStepView{ID: connectorRemoveRuntime, Name: "Remove local runtime", RetrySafe: true})
	revision := connectorRemovalRevision(in, rows)
	mac := hmac.New(sha256.New, []byte(in.Token))
	_ = json.NewEncoder(mac).Encode([]any{in.ID, in.Image, in.Digest, in.Manifest, revision, prior.ID, prior.Generation, cutsOffPanel, dependencies})
	plan = ConnectorRemovalPlan{
		InstallID: in.ID, Digest: in.Digest, Revision: hex.EncodeToString(mac.Sum(nil)), Accounts: len(rows), CutsOffPanel: cutsOffPanel,
		Permissions: permissions, PublicInternet: remove.PublicInternet, Warnings: remove.Warnings, Steps: steps, tailscale: tailscale, dependencies: dependencies,
	}
	run = store.ConnectorLifecycleRun{
		InstallID: in.ID, Stage: connectorlifecycle.Remove, Image: in.Image, ImageDigest: in.Digest,
		Manifest: in.Manifest, SourceVersion: m.Version, SettingsRevision: revision,
	}
	for _, step := range steps {
		run.Steps = append(run.Steps, store.ConnectorLifecycleStep{ID: step.ID, Name: step.Name, RetrySafe: step.RetrySafe})
	}
	return plan, run, prior, nil
}

func (o *Orchestrator) StartConnectorRemoval(ctx context.Context, by *Principal, org *string, id string, in ConnectorRemovalIn) (ConnectorLifecycleView, error) {
	run, err := o.startConnectorRemoval(ctx, by, org, id, in)
	return o.connectorLifecycleResponse(ctx, run, err)
}

func (o *Orchestrator) RetryConnectorLifecycle(ctx context.Context, by *Principal, org *string, id, runID string, generation int64) (ConnectorLifecycleView, error) {
	run, err := o.retryConnectorLifecycle(ctx, by, org, id, runID, generation, "")
	return o.connectorLifecycleResponse(ctx, run, err)
}

func (o *Orchestrator) ConfirmConnectorLifecycleStep(ctx context.Context, by *Principal, org *string, id string, in ConnectorRecoveryIn) (ConnectorLifecycleView, error) {
	run, err := o.confirmConnectorLifecycleStep(ctx, by, org, id, connectorRecoveryRequest(in))
	return o.connectorLifecycleResponse(ctx, run, err)
}

func (o *Orchestrator) ResumeConnectorLifecycle(ctx context.Context, by *Principal, org *string, id string, in ConnectorRecoveryIn) (ConnectorLifecycleView, error) {
	run, err := o.resumeReconciledConnectorRuntime(ctx, by, org, id, connectorRecoveryRequest(in))
	return o.connectorLifecycleResponse(ctx, run, err)
}

func (o *Orchestrator) ForceConnectorRemoval(ctx context.Context, by *Principal, org *string, id string, in ConnectorRecoveryIn) (ConnectorLifecycleView, error) {
	run, err := o.forceConnectorRemoval(ctx, by, org, id, connectorRecoveryRequest(in))
	return o.connectorLifecycleResponse(ctx, run, err)
}

func (o *Orchestrator) connectorLifecycleResponse(ctx context.Context, run store.ConnectorLifecycleRun, err error) (ConnectorLifecycleView, error) {
	if err != nil {
		return ConnectorLifecycleView{}, err
	}
	if current, err := o.connectorLifecycle.Get(ctx, run.ID); err == nil {
		run = current
	}
	return o.connectorLifecycleView(ctx, run), nil
}

func (o *Orchestrator) connectorLifecycleView(ctx context.Context, run store.ConnectorLifecycleRun) ConnectorLifecycleView {
	view := ConnectorLifecycleView{
		RunID: run.ID, InstallID: run.InstallID, Stage: run.Stage, Status: run.Status, Generation: run.Generation,
		SourceVersion: run.SourceVersion, TargetVersion: run.TargetVersion, Error: run.Error,
		StatusText: connectorLifecycleStatusText(run),
	}
	if len(run.Attempts) == 0 {
		return view
	}
	attempt := run.Attempts[len(run.Attempts)-1]
	view.JobID, view.StepID, view.Attempt, view.AttemptStatus = attempt.JobID, attempt.StepID, attempt.Number, attempt.Status
	var retrySafe bool
	if i := slices.IndexFunc(run.Steps, func(step store.ConnectorLifecycleStep) bool { return step.ID == attempt.StepID }); i >= 0 {
		view.StepName, retrySafe = run.Steps[i].Name, run.Steps[i].RetrySafe
	}
	switch attempt.StepID {
	case connectorlifecycle.RollbackStepID:
		view.StepName = connectorRollbackStep().Name
		retrySafe = o.mayRetryConnectorRollback(ctx, run, attempt) == nil
	case connectorlifecycle.ForceRemoveStepID:
		view.StepName = "Force local removal"
	}
	if run.Status != connectorlifecycle.Attention || attempt.FinishedAt == nil || attempt.Recovery != nil {
		return view
	}
	previous, err := o.jobs.Get(ctx, attempt.JobID)
	if err != nil || !job.Terminal(previous.State) {
		return view
	}
	if run.Stage == connectorlifecycle.Upgrade && attempt.Status == connectorlifecycle.Failed && attempt.StepID != connectorlifecycle.RollbackStepID {
		return view // a known local failure goes straight to rollback
	}
	view.CanRetry = attempt.StepID != connectorlifecycle.ForceRemoveStepID && (retrySafe || attempt.Status == connectorlifecycle.Cancelled)
	view.CanConfirm = !strings.HasPrefix(attempt.StepID, "_") &&
		(attempt.Status == connectorlifecycle.Failed || attempt.Status == connectorlifecycle.Unknown)
	view.CanResume = attempt.Status == connectorlifecycle.Unknown && !view.CanRetry &&
		(attempt.StepID == connectorActivateRuntime || attempt.StepID == connectorlifecycle.RollbackStepID)
	view.CanForceRemove = run.Stage == connectorlifecycle.Remove
	view.CanRemove = run.Stage == connectorlifecycle.Install
	return view
}

func connectorLifecycleStatusText(run store.ConnectorLifecycleRun) string {
	switch run.Status {
	case connectorlifecycle.Attention:
		return "Needs attention."
	case connectorlifecycle.Done:
		return "Completed."
	case connectorlifecycle.Abandoned:
		return "Abandoned."
	}
	switch run.Stage {
	case connectorlifecycle.Install:
		return "Installing."
	case connectorlifecycle.Upgrade:
		return "Updating."
	case connectorlifecycle.Remove:
		return "Removing."
	}
	return "In progress."
}
