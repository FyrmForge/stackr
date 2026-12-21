package connectorsnapshot_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connectorlifecycle"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connectorsnapshot"
	"github.com/FyrmForge/stackr/internal/service/internal/secrets"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

func require(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func newUpgrade(t *testing.T, ctx context.Context, s *store.Store, installID string) store.ConnectorLifecycleRun {
	t.Helper()
	run, err := connectorlifecycle.New(s.ConnectorLifecycleRuns).Create(ctx, store.ConnectorLifecycleRun{
		InstallID: installID, Stage: connectorlifecycle.Upgrade, Image: "image:next", ImageDigest: "sha256:next", Manifest: "new manifest",
		SourceVersion: "1", TargetVersion: "2",
	})
	require(t, err)
	return run
}

func capture(ctx context.Context, s *store.Store, run store.ConnectorLifecycleRun, kind string) error {
	return s.Tx(ctx, func(tx store.Tx) error {
		in, err := tx.ConnectorInstalls.Get(ctx, run.InstallID)
		if err != nil {
			return err
		}
		grants, err := tx.ConnectorGrants.List(ctx, run.InstallID)
		if err != nil {
			return err
		}
		connections, err := tx.Connectors.SettingsByKind(ctx, kind)
		if err != nil {
			return err
		}
		kv, err := tx.ConnectorKV.Snapshot(ctx, run.InstallID)
		if err != nil {
			return err
		}
		return connectorsnapshot.New(tx.ConnectorUpgradeSnapshots).Save(ctx, run, connectorsnapshot.State{
			Install: in, Grants: grants, Connections: connections, KV: kv,
		})
	})
}

func restore(ctx context.Context, s *store.Store, run store.ConnectorLifecycleRun, kind string) error {
	return s.Tx(ctx, func(tx store.Tx) error {
		state, err := connectorsnapshot.New(tx.ConnectorUpgradeSnapshots).Load(ctx, run.ID, run.InstallID)
		if err != nil {
			return err
		}
		if err := tx.ConnectorInstalls.Update(ctx, state.Install); err != nil {
			return err
		}
		if err := tx.ConnectorGrants.Set(ctx, run.InstallID, state.Grants); err != nil {
			return err
		}
		if err := tx.Connectors.RestoreSettingsByKind(ctx, kind, state.Connections); err != nil {
			return err
		}
		return tx.ConnectorKV.Restore(ctx, run.InstallID, state.KV)
	})
}

func TestUpgradeSnapshotRestoresOnlyItsInstallation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := servicetest.Store(t)
	const plainSetting = `{"key":"before-upgrade"}`
	for _, id := range []string{"one", "two"} {
		require(t, s.ConnectorInstalls.Create(ctx, store.ConnectorInstall{
			ID: id, Image: "image:prior", Digest: "sha256:prior", Manifest: "prior manifest", TokenHash: id, Token: "token:" + id, CreatedAt: time.Now(),
		}))
	}
	require(t, s.ConnectorGrants.Set(ctx, "one", []store.ConnectorGrant{{Permission: "old-grant"}}))
	for _, row := range []struct{ id, kind, settings string }{
		{"a", "one", plainSetting}, {"b", "one", plainSetting}, {"c", "two", "original"},
	} {
		require(t, s.Connectors.Create(ctx, store.Connector{ID: row.id, Kind: row.kind, Name: row.id, Settings: row.settings, CreatedAt: time.Now()}))
	}
	oldKV := []byte{0, 255, 128, 2}
	require(t, s.ConnectorKV.Put(ctx, "one", "state", oldKV))
	require(t, s.ConnectorKV.Put(ctx, "two", "state", []byte("other installation")))
	run := newUpgrade(t, ctx, s, "one")
	require(t, capture(ctx, s, run, "one"))
	if _, err := connectorsnapshot.New(s.ConnectorUpgradeSnapshots).Load(ctx, run.ID, "two"); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("loaded snapshot from another installation: %v", err)
	}
	var ciphertext []byte
	require(t, s.DB().Get(&ciphertext, `SELECT data FROM connector_upgrade_snapshots WHERE run_id = ?`, run.ID))
	if bytes.Contains(ciphertext, []byte(plainSetting)) || bytes.Contains(ciphertext, []byte("prior manifest")) {
		t.Fatal("snapshot was readable at rest")
	}
	// Put the installation in changed local state, as a failed upgrade would.
	in, err := s.ConnectorInstalls.Get(ctx, "one")
	require(t, err)
	in.Image, in.Digest, in.Manifest = run.Image, run.ImageDigest, run.Manifest
	require(t, s.ConnectorInstalls.Update(ctx, in))
	require(t, s.ConnectorInstalls.SetToken(ctx, "one", "recent token", "recent-token-hash"))
	require(t, s.ConnectorGrants.Set(ctx, "one", []store.ConnectorGrant{{Permission: "new-grant"}}))
	for _, id := range []string{"a", "b", "c"} {
		require(t, s.Connectors.SetSettings(ctx, id, "changed"))
	}
	require(t, s.ConnectorKV.Delete(ctx, "one", "state"))
	require(t, s.ConnectorKV.Put(ctx, "one", "new-key", []byte("new")))
	if err := capture(ctx, s, run, "one"); err == nil {
		t.Fatal("a retry overwrote the original snapshot")
	}
	old, err := secrets.New(servicetest.Key)
	require(t, err)
	next, err := secrets.New(strings.Repeat("de", 32))
	require(t, err)
	require(t, s.Reseal(ctx, old, next))
	if _, err := connectorsnapshot.New(s.ConnectorUpgradeSnapshots).Load(ctx, run.ID, "one"); !errors.Is(err, secrets.ErrDecrypt) {
		t.Fatalf("snapshot still opened with the old key: %v", err)
	}
	s = store.New(s.DB(), next)
	// A changed membership prevents restoring settings and rolls back image
	// and grants written earlier in the same transaction.
	_, err = s.DB().Exec(`UPDATE connectors SET kind = 'two' WHERE id = 'b'`)
	require(t, err)
	if err := restore(ctx, s, run, "one"); err == nil {
		t.Fatal("restored settings after connection ownership changed")
	}
	in, err = s.ConnectorInstalls.Get(ctx, "one")
	require(t, err)
	if in.Image != run.Image {
		t.Fatalf("failed restore changed the image: %q", in.Image)
	}
	_, err = s.DB().Exec(`UPDATE connectors SET kind = 'one' WHERE id = 'b'`)
	require(t, err)
	require(t, restore(ctx, s, run, "one"))
	in, err = s.ConnectorInstalls.Get(ctx, "one")
	require(t, err)
	if in.Image != "image:prior" || in.Digest != "sha256:prior" || in.Manifest != "prior manifest" || in.Token != "recent token" {
		t.Fatal("restore did not return to the pinned prior image and keep the current token")
	}
	grants, err := s.ConnectorGrants.List(ctx, "one")
	require(t, err)
	if len(grants) != 1 || grants[0].Permission != "old-grant" {
		t.Fatalf("grants after restore: %+v", grants)
	}
	for _, id := range []string{"a", "b", "c"} {
		want := plainSetting
		if id == "c" {
			want = "changed"
		}
		row, err := s.Connectors.Get(ctx, id)
		if err != nil || row.Settings != want {
			t.Fatalf("connection %q has incorrect settings: %v", id, err)
		}
	}
	entry, err := s.ConnectorKV.Get(ctx, "one", "state")
	if err != nil || !bytes.Equal(entry.Value, oldKV) || entry.Size != len("state")+len(oldKV) {
		t.Fatalf("KV after restore: size=%d, err=%v", entry.Size, err)
	}
	if _, err := s.ConnectorKV.Get(ctx, "one", "new-key"); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("partial upgrade's new key survived rollback: %v", err)
	}
	entry, err = s.ConnectorKV.Get(ctx, "two", "state")
	if err != nil || string(entry.Value) != "other installation" {
		t.Fatalf("other installation's KV changed: %v", err)
	}
	require(t, connectorsnapshot.New(s.ConnectorUpgradeSnapshots).Delete(ctx, run.ID, "one"))
	if _, err := connectorsnapshot.New(s.ConnectorUpgradeSnapshots).Load(ctx, run.ID, "one"); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("deleted snapshot: %v", err)
	}
}

func TestUpgradeSnapshotRejectsWrongOwnerAndTransplantedCiphertext(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := servicetest.Store(t)
	for _, id := range []string{"one", "two"} {
		require(t, s.ConnectorInstalls.Create(ctx, store.ConnectorInstall{ID: id, TokenHash: id, CreatedAt: time.Now()}))
	}
	first := newUpgrade(t, ctx, s, "one")
	second := newUpgrade(t, ctx, s, "two")
	if err := s.ConnectorUpgradeSnapshots.Create(ctx, store.ConnectorUpgradeSnapshot{
		RunID: first.ID, InstallID: "two", RunGeneration: first.Generation, CreatedAt: time.Now(),
	}); err == nil {
		t.Fatal("snapshot accepted a run belonging to another installation")
	}
	require(t, capture(ctx, s, first, "one"))
	require(t, capture(ctx, s, second, "two"))
	_, err := s.DB().Exec(`UPDATE connector_upgrade_snapshots SET data =
		(SELECT data FROM connector_upgrade_snapshots WHERE run_id = ?) WHERE run_id = ?`, first.ID, second.ID)
	require(t, err)
	if _, err := connectorsnapshot.New(s.ConnectorUpgradeSnapshots).Load(ctx, second.ID, "two"); !errors.Is(err, secrets.ErrDecrypt) {
		t.Fatalf("transplanted ciphertext was accepted: %v", err)
	}
	require(t, connectorsnapshot.New(s.ConnectorUpgradeSnapshots).Delete(ctx, second.ID, "two"))
	_, err = connectorlifecycle.New(s.ConnectorLifecycleRuns).Complete(ctx, second.ID, second.Generation, connectorlifecycle.Abandoned, "")
	require(t, err)
	if err := capture(ctx, s, second, "two"); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("stale generation saved a snapshot after the run ended: %v", err)
	}
}
