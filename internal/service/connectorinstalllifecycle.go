package service

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/internal/extmanifest"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connectorlifecycle"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/extconn"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

func (o *Orchestrator) queueConnectorInstallLifecycle(ctx context.Context, by *Principal, row store.ConnectorInstall, m *extmanifest.Manifest) (store.ConnectorLifecycleRun, error) {
	row.ID = uuid.NewString()
	var steps []store.ConnectorLifecycleStep
	if install := m.Lifecycle.Install; install != nil {
		for _, step := range install.Steps {
			steps = append(steps, store.ConnectorLifecycleStep{ID: step.ID, Name: step.Name, RetrySafe: bool(step.RetrySafe)})
		}
	}
	steps = append(steps, store.ConnectorLifecycleStep{ID: connectorActivateRuntime, Name: "Verify and activate runtime",
		RetrySafe: !connectorUpgradeInternet(m.Lifecycle.Active.Permissions)})
	run := store.ConnectorLifecycleRun{
		ID: uuid.NewString(), InstallID: row.ID, Stage: connectorlifecycle.Install, Steps: steps,
		Image: row.Image, ImageDigest: row.Digest, Manifest: row.Manifest, TargetVersion: m.Version,
		SettingsRevision: connectorRuntimeRevision(row),
		ActorID:          by.User.ID, ActorKeyID: by.KeyID,
	}
	ctx = store.WithActor(ctx, run.ActorID, run.ActorKeyID)
	return o.queueConnectorLifecycle(ctx, run, steps[0], "", connectorLifecycleStart{prepare: func(ctx context.Context, tx store.Tx) error {
		installs := extconn.New(tx.ConnectorInstalls, tx.ConnectorGrants, tx.ConnectorKV)
		if _, err := installs.Create(ctx, row); err != nil {
			return err
		}
		if declaresTailscale(m) {
			if err := bindTSLifecycle(ctx, tx, row.ID); err != nil {
				return err
			}
		}
		return installs.SetGrants(ctx, row.ID, grantsOf(row.ID, m))
	}})
}

func (o *Orchestrator) retryConnectorInstall(ctx context.Context, by *Principal, org *string, id, runID string, generation int64) (store.ConnectorLifecycleRun, error) {
	return o.retryConnectorLifecycle(ctx, by, org, id, runID, generation, connectorlifecycle.Install)
}

func (o *Orchestrator) finishConnectorInstall(ctx context.Context, run store.ConnectorLifecycleRun, jobID string) error {
	in, err := o.extconn.Get(ctx, run.InstallID)
	if err != nil {
		return err
	}
	defer o.xinst.lock(in.OrgID)()
	m, err := extmanifest.ParseWithLifecycle([]byte(run.Manifest), o.builtinKind)
	if err != nil {
		return err
	}
	if m.Lifecycle == nil {
		return jobs.ErrPauseChanged
	}
	if err := o.jobs.ResolveWith(ctx, run.ID, jobID, func(ctx context.Context, tx store.Tx) error {
		if _, err := connectorlifecycle.New(tx.ConnectorLifecycleRuns).Complete(ctx, run.ID, run.Generation, connectorlifecycle.Done, ""); err != nil {
			return err
		}
		return audit(tx).Append(ctx, securitylog.Event{
			Action: securitylog.ConnectorInstall, ActorID: run.ActorID, KeyID: run.ActorKeyID,
			TargetKind: "connector_install", TargetID: in.ID,
			Detail: fmt.Sprintf("operation=%s digest=%s", run.ID, run.ImageDigest),
		})
	}); err != nil {
		return err
	}
	return o.addInstallKind(in, m)
}
