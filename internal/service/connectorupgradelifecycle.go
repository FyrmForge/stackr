package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/extmanifest"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connectorlifecycle"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connectorsnapshot"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/extconn"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

func connectorUpgradeRevision(in store.ConnectorInstall, settings []store.ConnectorSettings) string {
	settings = slices.Clone(settings)
	slices.SortFunc(settings, func(a, b store.ConnectorSettings) int { return strings.Compare(a.ID, b.ID) })
	mac := hmac.New(sha256.New, []byte(in.Token))
	_ = json.NewEncoder(mac).Encode([]string{in.Digest, in.Manifest, connectorRuntimeRevision(in)})
	_ = json.NewEncoder(mac).Encode(settings)
	return hex.EncodeToString(mac.Sum(nil))
}

func (o *Orchestrator) startConnectorUpgradeLifecycle(ctx context.Context, by *Principal, org *string, id string, req ConnectorUpdateIn) (store.ConnectorLifecycleRun, error) {
	if _, err := o.installAuth(ctx, by, org, id); err != nil {
		return store.ConnectorLifecycleRun{}, err
	}
	if req.Digest == "" || req.SettingsRevision == "" {
		return store.ConnectorLifecycleRun{}, errs.Invalidf("", "Review the target image and current connector settings before upgrading.")
	}
	defer o.xinst.lock(org)()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), installBudget)
	defer cancel()
	in, err := o.extconn.Get(ctx, id)
	if err != nil {
		return store.ConnectorLifecycleRun{}, err
	}
	legacy := !extmanifest.DeclaresLifecycle([]byte(in.Manifest))
	if err := o.connectorServingAvailable(ctx, id, !legacy); err != nil {
		return store.ConnectorLifecycleRun{}, err
	}
	old, err := extmanifest.ParseWithLifecycle([]byte(in.Manifest), o.builtinKind)
	if err != nil {
		return store.ConnectorLifecycleRun{}, err
	}
	if old.Version == "" || legacy && (!declaresTailscale(old) || !o.IsTailscaleInstall(ctx, id)) {
		return store.ConnectorLifecycleRun{}, errs.Conflictf("Only an active, versioned lifecycle connector can be upgraded this way.")
	}
	plan, m, err := o.planConnectorImage(ctx, in.OrgID, id, req.Image, req.Digest, req.User, req.Password, true)
	if err != nil {
		return store.ConnectorLifecycleRun{}, err
	}
	if m.Lifecycle == nil || m.Name != in.Name || m.Version == "" || in.Digest == req.Digest {
		return store.ConnectorLifecycleRun{}, errs.Conflictf("Choose a different reviewed image of this lifecycle connector.")
	}
	if err := connectorLocalUpgrade(m); err != nil {
		return store.ConnectorLifecycleRun{}, err
	}
	if err := approvedCovers(m, req.Approved); err != nil {
		return store.ConnectorLifecycleRun{}, err
	}
	settings, err := o.store.Connectors.SettingsByKind(ctx, connectorKindPrefix+id)
	if err != nil {
		return store.ConnectorLifecycleRun{}, err
	}
	if err := checkConnectorUpgradeSettings(in, req.SettingsRevision, settings, old, m); err != nil {
		return store.ConnectorLifecycleRun{}, err
	}
	if err := o.sameOnNode(ctx, in.NodeID, plan.Image, req.User, req.Password, m); err != nil {
		return store.ConnectorLifecycleRun{}, err
	}
	defer o.xinst.keep(req.Digest)()
	local, got, err := o.importInstall(ctx, in.OrgID, plan.Image, req.User, req.Password, by.User.ID)
	if err != nil {
		return store.ConnectorLifecycleRun{}, stepFail(in.Label, "copying the new image", err)
	}
	if got != req.Digest {
		return store.ConnectorLifecycleRun{}, errs.Conflictf("The image changed. Review the upgrade again.")
	}
	steps := []store.ConnectorLifecycleStep{{ID: connectorStopServing, Name: "Stop serving", RetrySafe: true}}
	if upgrade := m.Lifecycle.Upgrade; upgrade != nil {
		for _, step := range upgrade.Steps {
			steps = append(steps, store.ConnectorLifecycleStep{ID: step.ID, Name: step.Name, RetrySafe: bool(step.RetrySafe)})
		}
	}
	steps = append(steps, store.ConnectorLifecycleStep{ID: connectorActivateRuntime, Name: "Verify and activate upgraded runtime",
		RetrySafe: !connectorUpgradeInternet(m.Lifecycle.Active.Permissions)})
	run := store.ConnectorLifecycleRun{
		ID: uuid.NewString(), InstallID: id, Stage: connectorlifecycle.Upgrade, Steps: steps,
		Image: local, ImageDigest: req.Digest, Manifest: m.Raw, SettingsRevision: req.SettingsRevision,
		SourceVersion: old.Version, TargetVersion: m.Version, ActorID: by.User.ID, ActorKeyID: by.KeyID,
	}
	ctx = store.WithActor(ctx, run.ActorID, run.ActorKeyID)
	kind := connectorKindPrefix + id
	entry, registered := o.kinds.Entry(kind)
	o.RemoveConnectorKind(kind)
	queued, err := o.queueConnectorLifecycle(ctx, run, steps[0], "", connectorLifecycleStart{
		capture: func(ctx context.Context, tx store.Tx, run store.ConnectorLifecycleRun) error {
			l := extconn.New(tx.ConnectorInstalls, tx.ConnectorGrants, tx.ConnectorKV)
			row, err := l.Get(ctx, id)
			if err != nil {
				return err
			}
			current, err := tx.Connectors.SettingsByKind(ctx, kind)
			if err != nil {
				return err
			}
			if err := checkConnectorUpgradeSettings(row, req.SettingsRevision, current, old, m); err != nil {
				return err
			}
			if err := captureConnectorUpgradeSnapshot(ctx, tx, run); err != nil {
				return err
			}
			if legacy {
				if err := migrateTSLifecycle(ctx, tx, id); err != nil {
					return err
				}
			}
			row.Image, row.Digest, row.Manifest, row.Port, row.Label = local, req.Digest, m.Raw, m.Run.Port, m.Label
			row.Source = sourceOf(plan.Image, req.Digest, req.Source, req.Image)
			if _, err := l.Update(ctx, row); err != nil {
				return err
			}
			if _, err := l.NewToken(ctx, id); err != nil {
				return err
			}
			return l.SetGrants(ctx, id, grantsOf(id, m))
		},
	})
	if err != nil && registered {
		err = errors.Join(err, o.AddConnectorKind(entry.Kind, entry.Owner))
	}
	return queued, err
}

func connectorLocalUpgrade(m *extmanifest.Manifest) error {
	if m == nil || m.Lifecycle == nil {
		return errs.Conflictf("This upgrade has no supported lifecycle manifest.")
	}
	if step := m.Lifecycle.Upgrade; step != nil && connectorUpgradeInternet(step.Permissions) {
		return errs.Conflictf("Upgrade steps that require outbound access are unavailable.")
	}
	return nil
}

func connectorUpgradeInternet(permissions []string) bool {
	return slices.Contains(permissions, extmanifest.LifecyclePublicInternet)
}

func checkConnectorUpgradeSettings(in store.ConnectorInstall, revision string, settings []store.ConnectorSettings, old, target *extmanifest.Manifest) error {
	if !hmac.Equal([]byte(revision), []byte(connectorUpgradeRevision(in, settings))) {
		return errs.Conflictf("The connector settings changed. Review the upgrade again.")
	}
	had := map[string]string{}
	for _, step := range old.Setup {
		for _, f := range step.Fields {
			if f.Required {
				had[f.Name] = f.Type
			}
		}
	}
	for _, step := range target.Setup {
		for _, f := range step.Fields {
			if !f.Required || had[f.Name] == f.Type {
				continue
			}
			for _, account := range settings {
				var stored struct {
					Settings map[string]json.RawMessage `json:"settings"`
				}
				if err := json.Unmarshal([]byte(account.Settings), &stored); err != nil {
					return errs.Conflictf("Review the stored connection settings before upgrading.")
				}
				if value := strings.TrimSpace(string(stored.Settings[f.Name])); value == "" || value == "null" || value == "\"\"" {
					return errs.Conflictf("A connection needs %q before this update can start.", f.Label)
				}
			}
		}
	}
	return nil
}

func (o *Orchestrator) retryConnectorUpgrade(ctx context.Context, by *Principal, org *string, id, runID string, generation int64) (store.ConnectorLifecycleRun, error) {
	return o.retryConnectorLifecycle(ctx, by, org, id, runID, generation, connectorlifecycle.Upgrade)
}

func (o *Orchestrator) mayRetryConnectorRollback(ctx context.Context, run store.ConnectorLifecycleRun, attempt store.ConnectorLifecycleAttempt) error {
	if attempt.Status != connectorlifecycle.Unknown {
		return nil
	}
	old, err := connectorsnapshot.New(o.store.ConnectorUpgradeSnapshots).Load(ctx, run.ID, run.InstallID)
	if err != nil {
		return err
	}
	stage, err := o.connectorActiveStage(old.Install)
	if err != nil {
		return err
	}
	if stage == nil || connectorUpgradeInternet(stage.Permissions) {
		return connectorlifecycle.ErrUnsafeRetry
	}
	return nil
}

func (o *Orchestrator) rollbackConnectorUpgrade(ctx context.Context, in store.ConnectorInstall, run store.ConnectorLifecycleRun) connectorStepResult {
	manifest, err := extmanifest.ParseWithLifecycle([]byte(run.Manifest), o.builtinKind)
	if err != nil || connectorLocalUpgrade(manifest) != nil {
		return connectorStepResult{Status: connectorlifecycle.Failed, Reason: "This upgrade cannot be verified as local-only."}
	}
	if err := o.stopConnectorServing(ctx, in.ID, in.NodeID); err != nil {
		return connectorStepResult{Status: connectorlifecycle.Unknown, Reason: "Could not confirm that the upgraded runtime stopped."}
	}
	if err := o.store.Tx(ctx, func(tx store.Tx) error {
		if err := restoreConnectorUpgradeSnapshot(ctx, tx, run); err != nil {
			return err
		}
		_, err := extconn.New(tx.ConnectorInstalls, tx.ConnectorGrants, tx.ConnectorKV).NewToken(ctx, in.ID)
		return err
	}); err != nil {
		return connectorStepResult{Status: connectorlifecycle.Failed, Reason: "Could not restore the connector's saved local state."}
	}
	restored, err := o.extconn.Get(ctx, in.ID)
	if err != nil {
		return connectorStepResult{Status: connectorlifecycle.Failed, Reason: "Could not load the restored connector."}
	}
	result := o.activateConnectorRuntime(ctx, restored)
	if result.Status != connectorlifecycle.Succeeded {
		stage, err := o.connectorActiveStage(restored)
		if err != nil || stage == nil || connectorUpgradeInternet(stage.Permissions) {
			return connectorStepResult{Status: connectorlifecycle.Unknown, Reason: "The previous runtime may have changed external state before its readiness check ended."}
		}
	}
	return result
}

func (o *Orchestrator) finishConnectorUpgrade(ctx context.Context, run store.ConnectorLifecycleRun, jobID string, rolledBack bool) error {
	in, err := o.extconn.Get(ctx, run.InstallID)
	if err != nil {
		return err
	}
	defer o.xinst.lock(in.OrgID)()
	m, err := extmanifest.ParseWithLifecycle([]byte(in.Manifest), o.builtinKind)
	if err != nil {
		return err
	}
	if m.Lifecycle == nil && (!rolledBack || !declaresTailscale(m)) {
		return jobs.ErrPauseChanged
	}
	b, bound, err := o.tsBoundTo(ctx, in.ID)
	if err != nil {
		return err
	}
	// a connected Tailscale waits for its new device; held before the run ends, so no screen sees neither
	undo := func() {}
	if bound && b.ConnectorID != "" && !rolledBack {
		undo = o.ts.holdUpdate(in.ID)
	}
	if err := o.jobs.ResolveWith(ctx, run.ID, jobID, func(ctx context.Context, tx store.Tx) error {
		status, reason, action := connectorlifecycle.Done, "", securitylog.ConnectorUpdate
		if rolledBack {
			status, reason, action = connectorlifecycle.Abandoned, connectorRollbackOutcome, "connector.upgrade_rollback"
		}
		if _, err := connectorlifecycle.New(tx.ConnectorLifecycleRuns).Complete(ctx, run.ID, run.Generation, status, reason); err != nil {
			return err
		}
		if err := audit(tx).Append(ctx, securitylog.Event{
			Action: action, ActorID: run.ActorID, KeyID: run.ActorKeyID,
			TargetKind: "connector_install", TargetID: in.ID,
			Detail: fmt.Sprintf("operation=%s digest=%s", run.ID, in.Digest),
		}); err != nil {
			return err
		}
		return connectorsnapshot.New(tx.ConnectorUpgradeSnapshots).Delete(ctx, run.ID, run.InstallID)
	}); err != nil {
		undo()
		return err
	}
	if err := o.addInstallKind(in, m); err != nil {
		return err
	}
	if declaresTailscale(m) {
		return o.attachProxyPrivate(ctx)
	}
	return nil
}

func (o *Orchestrator) connectorUpgradeImagePins(ctx context.Context, used map[string]bool) error {
	return o.store.Tx(ctx, func(tx store.Tx) error {
		rows, err := tx.ConnectorInstalls.ListAll(ctx)
		if err != nil {
			return err
		}
		for _, in := range rows {
			used[in.Digest] = true
		}
		runs, err := connectorlifecycle.New(tx.ConnectorLifecycleRuns).ListOpen(ctx)
		if err != nil {
			return err
		}
		for _, run := range runs {
			if run.Stage != connectorlifecycle.Upgrade {
				continue
			}
			snapshot, err := connectorsnapshot.New(tx.ConnectorUpgradeSnapshots).Load(ctx, run.ID, run.InstallID)
			if err != nil {
				return err
			}
			used[run.ImageDigest], used[snapshot.Install.Digest] = true, true
		}
		return nil
	})
}
