package backup_test

import (
	"errors"
	"time"

	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/backup"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

func TestMoveArchivePinProtectsDestinationLocation(t *testing.T) {
	t.Parallel()
	st := servicetest.Store(t)
	l := leaf(st)
	org := seedOrg(t, st)
	volume := seedVolume(t, st, org)
	spec := s3("archives", true)
	before, err := l.Create(ctx, nil, spec, nil)
	if err != nil {
		t.Fatal(err)
	}
	changed := spec
	changed.Bucket = "other"
	dest, err := l.Update(ctx, before, changed, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.StartMove(ctx, volume, "move-one", before); err == nil {
		t.Fatal("move reserved the destination using its previous location")
	}
	run, err := l.StartMove(ctx, volume, "move-one", dest)
	if err != nil || !backup.MovePinned(run) || run.ObjectKey != "" {
		t.Fatalf("move reservation = %+v, error = %v", run, err)
	}
	if _, err := l.Update(ctx, dest, spec, nil); err == nil {
		t.Fatal("destination location changed while a move run was still uploading")
	}
	changed.AccessKey = "new-access"
	changed.SecretKey = "new-secret"
	if _, err := l.Update(ctx, dest, changed, nil); err != nil {
		t.Fatalf("rotate credentials for an unchanged location: %v", err)
	}
}

func TestMoveArchiveExpiryRetriesExactKeyAfterVolumeIsGone(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := servicetest.Store(t)
	l := leaf(st)
	org := seedOrg(t, st)
	vol := seedVolume(t, st, org)
	dest, err := l.EnsureLocal(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const moveID = "move-for-retention"
	prefix := backup.MovePrefix(org, vol, moveID)
	now := time.Now().UTC()
	run, err := l.StartMove(ctx, vol, moveID, dest)
	if err != nil {
		t.Fatal(err)
	}
	key := backup.ObjectKey(prefix, "volume-"+run.ID+".tar.gz.age", now)
	run, err = l.Finish(ctx, run, key, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.BackupRuns.ScheduleMoveExpiry(ctx, run.ID, "env", "org/stack", prefix, backup.MoveArchiveLocation(dest), now); err != nil {
		t.Fatal(err)
	}
	if err := st.Volumes.Delete(ctx, vol); err != nil {
		t.Fatal(err)
	}
	_, err = l.EnsureLocal(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.RemoveMoveArchiveObject(ctx, run.ID, now, func(store.BackupDest, string) error {
		t.Fatal("expiry reached a retargeted local destination")
		return nil
	}); err == nil {
		t.Fatal("expiry accepted a retargeted local destination")
	}
	if _, err := l.EnsureLocal(ctx, dest.Endpoint); err != nil {
		t.Fatal(err)
	}
	failure := errors.New("storage unavailable")
	if _, err := l.RemoveMoveArchiveObject(ctx, run.ID, now, func(store.BackupDest, string) error { return failure }); !errors.Is(err, failure) {
		t.Fatalf("first deletion = %v, want storage failure", err)
	}
	pending, err := st.BackupRuns.Get(ctx, run.ID)
	if err != nil || pending.VolumeID != nil || pending.MoveDeletedAt != nil || pending.ObjectKey != key {
		t.Fatalf("retry state = %+v, %v", pending, err)
	}
	if removed, err := l.RemoveMoveArchiveObject(ctx, run.ID, now, func(d store.BackupDest, got string) error {
		if got != key || d.ID != dest.ID {
			t.Fatalf("deletion = %s / %s", d.ID, got)
		}
		return nil
	}); err != nil || !removed {
		t.Fatalf("retry removed=%t error=%v", removed, err)
	}
	ordinary := store.BackupRun{ID: "ordinary", DestID: dest.ID, Kind: backup.KindVolume, Status: backup.Done,
		ObjectKey: "ordinary.tar.gz.age", Trigger: "schedule", CreatedAt: now, FinishedAt: &now, SizeBytes: 1}
	if err := st.BackupRuns.Create(ctx, ordinary); err != nil {
		t.Fatal(err)
	}
	if _, err := l.RemoveMoveArchiveObject(ctx, ordinary.ID, now, func(store.BackupDest, string) error {
		t.Fatal("ordinary archive entered automatic move cleanup")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestMoveArchiveExpiryRejectsInexactKeys(t *testing.T) {
	t.Parallel()
	now := time.Now()
	const prefix = "stackr/org/volume/moves/move"
	r := store.BackupRun{ID: "run", Kind: backup.KindVolume, Status: backup.Done, FinishedAt: &now,
		SizeBytes: 1, Trigger: backup.MoveTrigger("move")}
	for _, tc := range []struct {
		key  string
		want bool
	}{
		{prefix + "/20261219-120000-uploads-run.tar.gz.age", true},
		{prefix + "2/20261219-120000-uploads-run.tar.gz.age", false},
		{prefix + "/../20261219-120000-uploads-run.tar.gz.age", false},
		{prefix + "/20261219-120000-uploads-other.tar.gz.age", false},
		{prefix + "/nested/20261219-120000-uploads-run.tar.gz.age", false},
	} {
		r.ObjectKey = tc.key
		if got := backup.IsExactMoveArchive(r, prefix); got != tc.want {
			t.Errorf("exact archive for %q = %t, want %t", tc.key, got, tc.want)
		}
	}
}
