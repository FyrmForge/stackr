package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/FyrmForge/stackr/internal/installspec"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/dockerfake"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
)

// verdictRestoreOf reads a volume's record and fails the test on a broken row.
func verdictRestoreOf(t *testing.T, w *world, volID string) (volVerdict, bool) {
	t.Helper()
	r, ok, err := getVolVerdict(context.Background(), w.st.Settings, volID)
	must(t, err)
	return r, ok
}

// A good restore writes writing before the unpack and leaves no record.
func TestVerdictGoodRestoreClears(t *testing.T) {
	t.Parallel()
	w, _, a, _, run := restoreWorld(t)
	ctx := context.Background()
	_, err := setVolVerdict(ctx, w.st.Settings, a.ID, volVerdict{State: volWaiting})
	must(t, err)
	var during volState
	w.fake.OnUntar = func(string) {
		r, _, _ := getVolVerdict(ctx, w.st.Settings, a.ID)
		during = r.State
	}
	j, err := w.orch.RestoreBackup(ctx, nil, run.ID, a.ID, a.ID)
	must(t, err)
	if got := w.wait(t, j.ID); got.State != job.Done {
		t.Fatalf("restore = %s %s", got.State, got.Error)
	}
	if during != volWriting {
		t.Errorf("record during the unpack = %q, want writing", during)
	}
	if _, ok := verdictRestoreOf(t, w, a.ID); ok {
		t.Error("a record is left after a good restore")
	}
}

// An unpack that fails after the first write leaves the data incomplete.
func TestVerdictRestoreFailedAfterWriteIsIncomplete(t *testing.T) {
	t.Parallel()
	w, _, a, _, run := restoreWorld(t)
	ctx := context.Background()
	w.fake.Edit(func() { w.fake.Err = map[string]error{"UntarVolume": errors.New("short archive")} })
	j, err := w.orch.RestoreBackup(ctx, nil, run.ID, a.ID, a.ID)
	must(t, err)
	if got := w.wait(t, j.ID); got.State != job.Failed {
		t.Fatalf("restore = %s %s", got.State, got.Error)
	}
	r, ok := verdictRestoreOf(t, w, a.ID)
	if !ok || r.State != volIncomplete || r.FromBackup {
		t.Errorf("record = %+v, %v; want incomplete from a good backup", r, ok)
	}
}

// A backup of incomplete data that fails part way is a failed restore, not a
// restored bad backup: the warning says so.
func TestVerdictBadSourceFailedIsNotFromBackup(t *testing.T) {
	t.Parallel()
	w, _, a, _, run := restoreWorld(t)
	ctx := context.Background()
	must(t, markBadBackup(ctx, w.st.Settings, run.ID))
	w.fake.Edit(func() { w.fake.Err = map[string]error{"UntarVolume": errors.New("short archive")} })
	j, err := w.orch.RestoreBackup(ctx, nil, run.ID, a.ID, a.ID)
	must(t, err)
	w.wait(t, j.ID)
	if r, ok := verdictRestoreOf(t, w, a.ID); !ok || r.State != volIncomplete || r.FromBackup {
		t.Errorf("record = %+v, %v; want incomplete, not from a backup", r, ok)
	}
}

// A download that fails before the first write leaves the record as it was.
func TestVerdictFailedDownloadKeepsWaiting(t *testing.T) {
	t.Parallel()
	w, _, a, _, run := restoreWorld(t)
	ctx := context.Background()
	before, err := setVolVerdict(ctx, w.st.Settings, a.ID, volVerdict{State: volWaiting})
	must(t, err)
	dest, err := w.orch.backups.Get(ctx, run.DestID)
	must(t, err)
	must(t, os.Remove(filepath.Join(dest.Endpoint, run.ObjectKey)))
	j, err := w.orch.RestoreBackup(ctx, nil, run.ID, a.ID, a.ID)
	must(t, err)
	if got := w.wait(t, j.ID); got.State != job.Failed {
		t.Fatalf("restore = %s %s", got.State, got.Error)
	}
	r, ok := verdictRestoreOf(t, w, a.ID)
	if !ok || r.State != volWaiting || r.Rev != before.Rev {
		t.Errorf("record = %+v, %v; want waiting with rev %s", r, ok, before.Rev)
	}
}

// A restore from a backup of incomplete data leaves the target incomplete from a backup.
func TestVerdictBadSourceIsIncompleteFromBackup(t *testing.T) {
	t.Parallel()
	w, _, a, _, run := restoreWorld(t)
	ctx := context.Background()
	must(t, markBadBackup(ctx, w.st.Settings, run.ID))
	j, err := w.orch.RestoreBackup(ctx, nil, run.ID, a.ID, a.ID)
	must(t, err)
	w.wait(t, j.ID)
	r, ok := verdictRestoreOf(t, w, a.ID)
	if !ok || r.State != volIncomplete || !r.FromBackup {
		t.Errorf("record = %+v, %v; want incomplete from a backup", r, ok)
	}
}

// A dump that fails to load and is rolled back puts the record from before back.
func TestVerdictRolledBackDumpKeepsRecordFromBefore(t *testing.T) {
	t.Parallel()
	d := failFirstLoad{Fake: dockerfake.New(), left: &atomic.Int32{}}
	d.Details = map[string]docker.Detail{installspec.ProxyName: {}}
	w := newWorld(t, WithDocker(d))
	w.fake = d.Fake
	ctx := context.Background()
	_, _, v := w.pg(t, "pg")
	run := w.dumpOf(t, v)
	before, err := setVolVerdict(ctx, w.st.Settings, v.ID, volVerdict{State: volWaiting, Dump: true})
	must(t, err)
	d.left.Store(1)
	j, err := w.orch.RestoreBackup(ctx, nil, run.ID, v.ID, v.ID)
	must(t, err)
	if got := w.wait(t, j.ID); got.State != job.Failed || !strings.Contains(got.Error, "rolled back") {
		t.Fatalf("restore = %s %s", got.State, got.Error)
	}
	r, ok := verdictRestoreOf(t, w, v.ID)
	if !ok || r.State != volWaiting || !r.Dump || !r.Since.Equal(before.Since) {
		t.Errorf("record = %+v, %v; want the waiting dump record from before", r, ok)
	}
}

// A good wipe writes writing before the wipe, clears the record, then starts the tiles.
func TestVerdictWipeGoodClearsAndStartsTiles(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	v := w.dataVol(t)
	w.mountedBy(t, "api", true)
	var during volState
	w.fake.OnUntar = func(string) {
		r, _, _ := getVolVerdict(ctx, w.st.Settings, v.ID)
		during = r.State
	}
	before := len(w.fake.Calls())
	j, err := w.orch.WipeVolume(ctx, v.ID, true, false)
	must(t, err)
	if got := w.wait(t, j.ID); got.State != job.Done {
		t.Fatalf("wipe = %s %s", got.State, got.Error)
	}
	if during != volWriting {
		t.Errorf("record during the wipe = %q, want writing", during)
	}
	if _, ok := verdictRestoreOf(t, w, v.ID); ok {
		t.Error("a record is left after a good wipe")
	}
	if got := w.callsFrom(before, "Start"); len(got) != 1 || got[0] != "Start c-api" {
		t.Errorf("starts after the wipe = %v, want Start c-api", got)
	}
}

// A failed wipe leaves the volume incomplete and the tiles stopped.
func TestVerdictWipeFailedStaysStopped(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	v := w.dataVol(t)
	w.mountedBy(t, "api", true)
	w.fake.Edit(func() { w.fake.Err = map[string]error{"UntarVolume": errors.New("disk full")} })
	before := len(w.fake.Calls())
	j, err := w.orch.WipeVolume(ctx, v.ID, true, false)
	must(t, err)
	got := w.wait(t, j.ID)
	if got.State != job.Failed || !strings.Contains(got.Error, "stay stopped") {
		t.Fatalf("wipe = %s %q, want failed and the tiles stay stopped", got.State, got.Error)
	}
	if starts := w.callsFrom(before, "Start"); len(starts) != 0 {
		t.Errorf("starts after a failed wipe = %v, want none", starts)
	}
	r, ok := verdictRestoreOf(t, w, v.ID)
	if !ok || r.State != volIncomplete || !r.Wipe {
		t.Errorf("record = %+v, %v; want incomplete by a wipe", r, ok)
	}
}

// A safety backup of a volume with no record is not marked.
func TestVerdictWipeBackupFirstOfUnrecordedVolumeIsNotMarked(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	v := w.dataVol(t)
	j, err := w.orch.WipeVolume(ctx, v.ID, false, true)
	must(t, err)
	w.wait(t, j.ID)
	runs, err := w.st.BackupRuns.ListByVolume(ctx, v.ID)
	must(t, err)
	if len(runs) == 0 {
		t.Fatal("no backup was taken before the wipe")
	}
	for _, r := range runs {
		if bad, err := isBadBackup(ctx, w.st.Settings, r.ID); err != nil || bad {
			t.Errorf("run %s marked bad = %v, %v; want not marked", r.ID, bad, err)
		}
	}
}

// A backup taken while its volume has a record is marked; one taken without is not.
func TestVerdictBackupMarkedOnlyWhenVolumeHasRecord(t *testing.T) {
	t.Parallel()
	w, _, a, b, _ := restoreWorld(t)
	ctx := context.Background()
	_, err := setVolVerdict(ctx, w.st.Settings, a.ID, volVerdict{State: volWaiting})
	must(t, err)
	marked := w.archived(t, a)
	if bad, err := isBadBackup(ctx, w.st.Settings, marked.ID); err != nil || !bad {
		t.Errorf("backup of a volume with a record marked = %v, %v; want marked", bad, err)
	}
	clean := w.archived(t, b)
	if bad, err := isBadBackup(ctx, w.st.Settings, clean.ID); err != nil || bad {
		t.Errorf("backup of a volume without a record marked = %v, %v; want not marked", bad, err)
	}
}
