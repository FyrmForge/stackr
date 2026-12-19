package service

import (
	"context"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connectorlifecycle"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connectorsnapshot"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/extconn"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// Capture reads the frozen local state and saves it in the caller's upgrade
// transaction. A retry cannot replace a snapshot that has already committed.
func captureConnectorUpgradeSnapshot(ctx context.Context, tx store.Tx, run store.ConnectorLifecycleRun) error {
	if err := checkConnectorUpgradeGeneration(ctx, tx, run); err != nil {
		return err
	}
	installs := extconn.New(tx.ConnectorInstalls, tx.ConnectorGrants, tx.ConnectorKV)
	in, err := installs.Get(ctx, run.InstallID)
	if err != nil {
		return err
	}
	grants, err := installs.Grants(ctx, run.InstallID)
	if err != nil {
		return err
	}
	settings, err := tx.Connectors.SettingsByKind(ctx, connectorKindPrefix+run.InstallID)
	if err != nil {
		return err
	}
	kv, err := tx.ConnectorKV.Snapshot(ctx, run.InstallID)
	if err != nil {
		return err
	}
	return connectorsnapshot.New(tx.ConnectorUpgradeSnapshots).Save(ctx, run, connectorsnapshot.State{
		Install: in, Grants: grants, Connections: settings, KV: kv,
	})
}

// Restore rolls back local state in the caller's upgrade transaction. Keep
// the snapshot until the new runtime outcome and the lifecycle run settle.
func restoreConnectorUpgradeSnapshot(ctx context.Context, tx store.Tx, run store.ConnectorLifecycleRun) error {
	if err := checkConnectorUpgradeGeneration(ctx, tx, run); err != nil {
		return err
	}
	saved, err := connectorsnapshot.New(tx.ConnectorUpgradeSnapshots).Load(ctx, run.ID, run.InstallID)
	if err != nil {
		return err
	}
	installs := extconn.New(tx.ConnectorInstalls, tx.ConnectorGrants, tx.ConnectorKV)
	if _, err := installs.Update(ctx, saved.Install); err != nil {
		return err
	}
	if err := installs.SetGrants(ctx, run.InstallID, saved.Grants); err != nil {
		return err
	}
	if err := tx.Connectors.RestoreSettingsByKind(ctx, connectorKindPrefix+run.InstallID, saved.Connections); err != nil {
		return err
	}
	return tx.ConnectorKV.Restore(ctx, run.InstallID, saved.KV)
}

func checkConnectorUpgradeGeneration(ctx context.Context, tx store.Tx, expected store.ConnectorLifecycleRun) error {
	current, err := connectorlifecycle.New(tx.ConnectorLifecycleRuns).Get(ctx, expected.ID)
	if err != nil {
		return err
	}
	if expected.Stage != connectorlifecycle.Upgrade || current.Stage != expected.Stage || current.InstallID != expected.InstallID ||
		current.Generation != expected.Generation || current.Version != expected.Version || current.FinishedAt != nil {
		return connectorlifecycle.ErrChanged
	}
	return nil
}
