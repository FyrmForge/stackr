package backup_test

import (
	"slices"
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

func TestReleasedMoveArchiveUsesNormalPruning(t *testing.T) {
	st := servicetest.Store(t)
	l := leaf(st)
	org := seedOrg(t, st)
	vol := seedVolume(t, st, org)
	dest, err := l.EnsureLocal(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const id = "move-for-retention"
	prefix := backup.MovePrefix(org, vol, id)
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	obj := &objects{}
	var runs []store.BackupRun
	for i := range 3 {
		run, err := l.StartMove(ctx, vol, id, dest)
		if err != nil {
			t.Fatal(err)
		}
		key := backup.ObjectKey(prefix, "volume.tar.gz.age", base.Add(time.Duration(i)*time.Hour))
		run, err = l.Finish(ctx, run, key, 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		obj.keys = append(obj.keys, key)
		runs = append(runs, run)
	}
	if gone := l.Prune(ctx, obj, prefix, 1); len(gone) != 0 {
		t.Fatalf("protected archives pruned: %v", gone)
	}
	if err := l.ReleaseMoveArchive(ctx, runs[0], time.Now()); err != nil {
		t.Fatal(err)
	}
	if len(obj.keys) != 3 {
		t.Fatal("release removed an archive")
	}
	// Keep one. The oldest released run may expire. The other two remain
	// protected, including the normal newest-successful anchor.
	if gone := l.Prune(ctx, obj, prefix, 1); !slices.Equal(gone, []string{runs[0].ObjectKey}) {
		t.Fatalf("normal prune deleted %v", gone)
	}
}
