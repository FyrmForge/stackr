package backup

import (
	"context"
	"io"
	"math"
	"path"
	"strings"
	"testing"

	bk "github.com/FyrmForge/stackr/internal/service/internal/leaf/backup"
)

func TestCheckMoveDestination(t *testing.T) {
	w := setup(t)
	must(t, w.f.CheckMoveDestination(ctx, w.dest, 100))
	if err := w.f.CheckMoveDestination(ctx, w.dest, math.MaxUint64); err == nil || !strings.Contains(err.Error(), "not enough space") {
		t.Fatalf("insufficient local space = %v", err)
	}
	noKey := w.dest
	noKey.ArchiveKey = ""
	if err := w.f.CheckMoveDestination(ctx, noKey, 1); err == nil || !strings.Contains(err.Error(), "archive key") {
		t.Fatalf("destination without a key = %v", err)
	}
	keys, err := open(w.dest).List(ctx, "stackr/")
	must(t, err)
	if len(keys) != 0 {
		t.Fatalf("destination probe left objects: %v", keys)
	}
}

func TestVerifyMoveArchiveUsesOnlyRecordedRun(t *testing.T) {
	w := setup(t)
	const moveID = "move-one"
	source := w.vol
	source.NodeID = "node-a"
	in := MoveBackup{MoveID: moveID, OrgID: "o1", Source: source, Destination: w.dest, CheckStopped: func(context.Context) error { return nil }}
	exact, err := w.f.BackupForMove(ctx, in, io.Discard)
	must(t, err)
	must(t, w.f.VerifyMoveArchive(ctx, moveID, exact.ID, w.vol.ID, w.dest.ID))
	if err := w.f.VerifyMoveArchive(ctx, moveID, exact.ID, "wrong-volume", w.dest.ID); err == nil {
		t.Error("archive from the wrong source volume was accepted")
	}
	if err := w.f.VerifyMoveArchive(ctx, moveID, exact.ID, w.vol.ID, "wrong-destination"); err == nil {
		t.Error("archive from the wrong destination was accepted")
	}
	if err := w.f.VerifyMoveArchive(ctx, "another-move", exact.ID, w.vol.ID, w.dest.ID); err == nil {
		t.Error("archive from the wrong move was accepted")
	}
	sp := w.spec(0)
	sp.Trigger = bk.PreRestore
	pre, err := w.f.Backup(ctx, Subject{Volume: w.vol}, sp, io.Discard)
	must(t, err)
	if err := w.f.VerifyMoveArchive(ctx, moveID, pre.ID, w.vol.ID, w.dest.ID); err == nil {
		t.Error("an unrelated pre-restore archive was accepted")
	}
	later, err := w.f.BackupForMove(ctx, in, io.Discard)
	must(t, err)
	if exact.ObjectKey == later.ObjectKey {
		t.Fatal("separate runs wrote the same archive object")
	}
	if gone := w.f.Backups.Prune(ctx, open(w.dest), path.Dir(exact.ObjectKey), 1); len(gone) != 0 {
		t.Fatalf("prune deleted a pinned archive: %v", gone)
	}
	for _, force := range []bool{false, true} {
		if err := w.f.Purge(ctx, w.dest, force); err == nil {
			t.Fatalf("purge (force = %t) accepted a destination with move pins", force)
		}
	}
	must(t, w.f.VerifyMoveArchive(ctx, moveID, exact.ID, w.vol.ID, w.dest.ID))
	must(t, open(w.dest).Put(ctx, exact.ObjectKey, strings.NewReader("damaged archive")))
	must(t, w.f.VerifyMoveArchive(ctx, moveID, later.ID, w.vol.ID, w.dest.ID))
	if err := w.f.VerifyMoveArchive(ctx, moveID, exact.ID, w.vol.ID, w.dest.ID); err == nil {
		t.Error("a damaged exact archive was accepted even though a later archive still exists")
	}
}

func TestBackupForMoveFailsBeforeRecordingCorruptArchiveAsDone(t *testing.T) {
	w := setup(t)
	w.fake.TarOut = damagedArchive("truncated gzip trailer", w.fake.TarOut)
	w.vol.NodeID = "node-a"
	run, err := w.f.BackupForMove(ctx, MoveBackup{
		MoveID: "move-one", OrgID: "o1", Source: w.vol, Destination: w.dest,
		CheckStopped: func(context.Context) error { return nil },
	}, io.Discard)
	requireVerificationError(t, err, w.vol.Slug, w.dest.Name)
	saved, err := w.f.Backups.GetRun(ctx, run.ID)
	must(t, err)
	if saved.Status != bk.Failed || saved.Trigger != bk.MoveTrigger("move-one") {
		t.Fatalf("run = %+v", saved)
	}
}
