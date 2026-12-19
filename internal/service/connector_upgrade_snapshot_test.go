package service

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connectorlifecycle"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connectorsnapshot"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

func TestConnectorUpgradeSnapshotTransaction(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newKeyBox(t).st
	const id = "connector"
	in, err := s.ConnectorInstalls.Get(ctx, id)
	must(t, err)
	in.Image, in.Digest, in.Manifest = "image:old", "sha256:old", "old manifest"
	must(t, s.ConnectorInstalls.Update(ctx, in))
	must(t, s.ConnectorGrants.Set(ctx, id, []store.ConnectorGrant{{Permission: "old"}}))
	must(t, s.Connectors.Create(ctx, store.Connector{
		ID: "account", Kind: connectorKindPrefix + id, Name: "account", Settings: "old", CreatedAt: time.Now(),
	}))
	step := store.ConnectorLifecycleStep{ID: "migrate", Name: "Migrate"}
	lifecycle := connectorlifecycle.New(s.ConnectorLifecycleRuns)
	run, err := lifecycle.Create(ctx, store.ConnectorLifecycleRun{
		InstallID: id, Stage: connectorlifecycle.Upgrade, Image: "image:new", ImageDigest: "sha256:new",
		Manifest: "new manifest", SourceVersion: "1", TargetVersion: "2", Steps: []store.ConnectorLifecycleStep{step},
	})
	must(t, err)
	rolledBack := errors.New("could not commit operation")
	err = s.Tx(ctx, func(tx store.Tx) error {
		if err := captureConnectorUpgradeSnapshot(ctx, tx, run); err != nil {
			return err
		}
		return rolledBack
	})
	if !errors.Is(err, rolledBack) {
		t.Fatalf("capture rollback: %v", err)
	}
	if _, err := connectorsnapshot.New(s.ConnectorUpgradeSnapshots).Load(ctx, run.ID, id); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("snapshot committed without the operation: %v", err)
	}
	must(t, s.Tx(ctx, func(tx store.Tx) error { return captureConnectorUpgradeSnapshot(ctx, tx, run) }))
	in.Image, in.Digest, in.Manifest = run.Image, run.ImageDigest, run.Manifest
	must(t, s.ConnectorInstalls.Update(ctx, in))
	must(t, s.ConnectorGrants.Set(ctx, id, []store.ConnectorGrant{{Permission: "new"}}))
	must(t, s.Connectors.SetSettings(ctx, "account", "new"))
	must(t, s.ConnectorKV.Put(ctx, id, "state", []byte("new")))
	queued, err := lifecycle.Queue(ctx, run.ID, run.Generation, step.ID, "job")
	must(t, err)
	if err := s.Tx(ctx, func(tx store.Tx) error {
		return restoreConnectorUpgradeSnapshot(ctx, tx, run)
	}); !errors.Is(err, connectorlifecycle.ErrChanged) {
		t.Fatalf("stale snapshot restore: %v", err)
	}
	err = s.Tx(ctx, func(tx store.Tx) error {
		if err := restoreConnectorUpgradeSnapshot(ctx, tx, queued); err != nil {
			return err
		}
		return rolledBack
	})
	if !errors.Is(err, rolledBack) {
		t.Fatalf("restore rollback: %v", err)
	}
	assertState := func(image, expected string, kv []byte) {
		t.Helper()
		install, err := s.ConnectorInstalls.Get(ctx, id)
		must(t, err)
		settings, err := s.Connectors.Get(ctx, "account")
		must(t, err)
		grants, err := s.ConnectorGrants.List(ctx, id)
		must(t, err)
		value, err := s.ConnectorKV.Get(ctx, id, "state")
		must(t, err)
		if install.Image != image || settings.Settings != expected || len(grants) != 1 || grants[0].Permission != expected || !bytes.Equal(value.Value, kv) {
			t.Fatalf("inconsistent local state after transaction: image=%q grants=%+v", install.Image, grants)
		}
	}
	assertState(run.Image, "new", []byte("new"))
	must(t, s.Tx(ctx, func(tx store.Tx) error { return restoreConnectorUpgradeSnapshot(ctx, tx, queued) }))
	assertState("image:old", "old", connectorKVValue)
	if _, err := connectorsnapshot.New(s.ConnectorUpgradeSnapshots).Load(ctx, run.ID, id); err != nil {
		t.Fatalf("snapshot disappeared before settling the rollback: %v", err)
	}
}

func TestConnectorAccountWritesPauseOnlyTheOwnedInstallation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newKeyBox(t).st
	write := connectorAccountWrites{s.Connectors, s.Tx}
	account := store.Connector{ID: "owned", Kind: connectorKindPrefix + "connector", Name: "owned", Settings: "previous", CreatedAt: time.Now()}
	must(t, write.Create(ctx, account))
	lifecycle := connectorlifecycle.New(s.ConnectorLifecycleRuns)
	run, err := lifecycle.Create(ctx, store.ConnectorLifecycleRun{
		InstallID: "connector", Stage: connectorlifecycle.Upgrade, Image: "image:new", ImageDigest: "sha256:new",
		Manifest: "new manifest", SourceVersion: "1", TargetVersion: "2",
	})
	must(t, err)
	other := account
	other.ID, other.Name = "blocked-add", "blocked-add"
	for _, err := range []error{
		write.SetApp(ctx, account.ID, account.Name, "changed"), write.Delete(ctx, account.ID), write.Create(ctx, other),
	} {
		if !errors.Is(err, errConnectorLifecycleActive) {
			t.Fatalf("account mutation during upgrade: %v", err)
		}
	}
	other.ID, other.Name, other.Kind = "other", "other", connectorKindPrefix+"other-install"
	must(t, write.Create(ctx, other))
	must(t, write.SetSettings(ctx, other.ID, "changed"))
	_, err = lifecycle.Complete(ctx, run.ID, run.Generation, connectorlifecycle.Abandoned, "")
	must(t, err)
	stale := context.WithValue(ctx, connectorAccountRevisionKey{}, connectorAccountRevision{installID: "connector"})
	if err := write.SetApp(stale, account.ID, account.Name, "stale"); !errors.Is(err, errConnectorWriteChanged) {
		t.Fatalf("account write crossed the upgrade: %v", err)
	}
	must(t, write.SetApp(ctx, account.ID, account.Name, "changed"))
}
