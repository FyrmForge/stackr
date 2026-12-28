package service

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/volume"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// verdictRebuildRecord is the whole record of volID, empty when there is none.
func verdictRebuildRecord(t *testing.T, st *store.Store, volID string) volVerdict {
	t.Helper()
	r, _, err := getVolVerdict(context.Background(), st.Settings, volID)
	must(t, err)
	return r
}

// verdictRebuildFailedRestore is a restore of v that failed part way, so the volume
// holds data no restore has finished for.
func verdictRebuildFailedRestore(t *testing.T, st *store.Store, v store.Volume) {
	t.Helper()
	at := time.Now()
	must(t, st.Jobs.Create(context.Background(), store.Job{
		ID: uuid.NewString(), Kind: string(kindRestore), State: job.Failed, Payload: halfWritten,
		LockSet: store.StringList{"volume:" + v.ID}, CreatedAt: at, StartedAt: &at, FinishedAt: &at,
	}))
}

// After a rebuild moves the env to another server, a live volume with no record
// waits for its restore. A record that is there keeps its state, an orphan
// gets none.
func TestVerdictRebuildWaitsEveryLiveVolumeWithoutRecord(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newTwoNodes(t)
	scope := volume.Scope{Kind: "env", ID: n.dev.ID}
	a, _, err := n.orch.volumes.Declare(ctx, scope, "a", nil)
	must(t, err)
	b, _, err := n.orch.volumes.Declare(ctx, scope, "b", nil)
	must(t, err)
	c, _, err := n.orch.volumes.Declare(ctx, scope, "c", nil)
	must(t, err)
	gone := time.Now()
	c.OrphanedAt = &gone
	must(t, n.st.Volumes.Update(ctx, c))
	// a and b hold data and no restore of them can finish, so both stay as they are
	data := []docker.VolumeInfo{{Name: a.Name, SizeBytes: 10}, {Name: b.Name, SizeBytes: 10}}
	n.ctlFake.Volumes, n.wFake.Volumes = data, data
	verdictRebuildFailedRestore(t, n.st, a)
	incomplete, err := setVolVerdict(ctx, n.st.Settings, b.ID, volVerdict{State: volIncomplete})
	must(t, err)
	e, err := n.st.Environments.Get(ctx, n.dev.ID)
	must(t, err)
	var warn []error
	_, err = n.orch.pmRestoreEnv(ctx, adminP(), e, "w1", &warn)
	must(t, err)
	if got := verdictState(t, n.st, a.ID); got != volWaiting {
		t.Errorf("a = %q, want waiting", got)
	}
	if r := verdictRebuildRecord(t, n.st, b.ID); r.State != volIncomplete || r.Rev != incomplete.Rev {
		t.Errorf("b = %+v, want its incomplete record kept", r)
	}
	if got := verdictState(t, n.st, c.ID); got != "" {
		t.Errorf("orphaned volume got a record %q", got)
	}
}

// An empty volume with a good tar backup waits for its restore, and so does
// one that held an incomplete record: that was not on this empty volume.
func TestVerdictEmptyWithTarBackupWaits(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newWorld(t)
	tar := w.plain(t, "tar")
	w.archived(t, tar)
	inc := w.plain(t, "inc")
	w.archived(t, inc)
	_, err := setVolVerdict(ctx, w.st.Settings, inc.ID, volVerdict{State: volIncomplete})
	must(t, err)
	_, _, err = w.orch.restoreThenDeploy(ctx, w.env, nil)
	must(t, err)
	if r := verdictRebuildRecord(t, w.st, tar.ID); r.State != volWaiting || r.Dump {
		t.Errorf("tar = %+v, want waiting without dump", r)
	}
	if r := verdictRebuildRecord(t, w.st, inc.ID); r.State != volWaiting || r.Dump {
		t.Errorf("inc = %+v, want waiting without dump", r)
	}
}

// An empty database volume with a dump waits with dump set, so its engine
// starts before the dump is loaded.
func TestVerdictEmptyWithDumpWaitsWithDump(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newWorld(t)
	tl, _, v := w.pg(t, "db")
	w.dumpOf(t, v)
	// the deploy may fail on the fake; the record is what is checked
	_, _, _ = w.orch.restoreThenDeploy(ctx, w.env, []Tile{tl})
	if r := verdictRebuildRecord(t, w.st, v.ID); r.State != volWaiting || !r.Dump {
		t.Errorf("db = %+v, want waiting with dump", r)
	}
}

// Empty with no backup at all: nothing is waiting for anything, so the record
// goes.
func TestVerdictEmptyWithoutBackupHasNoRecord(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newWorld(t)
	a := w.plain(t, "a")
	_, err := setVolVerdict(ctx, w.st.Settings, a.ID, volVerdict{State: volWaiting})
	must(t, err)
	_, _, err = w.orch.restoreThenDeploy(ctx, w.env, nil)
	must(t, err)
	if got := verdictState(t, w.st, a.ID); got != "" {
		t.Errorf("record %q kept, want none", got)
	}
}

// Only bad backups: the volume waits, nothing is queued, the rebuild refuses.
func TestVerdictOnlyBadBackupWaitsAndQueuesNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newWorld(t)
	a := w.plain(t, "a")
	run := w.archived(t, a)
	must(t, markBadBackup(ctx, w.st.Settings, run.ID))
	_, _, err := w.orch.restoreThenDeploy(ctx, w.env, nil)
	if !errors.Is(err, errOnlyHalfBackups) {
		t.Errorf("err = %v, want errOnlyHalfBackups", err)
	}
	if n := len(w.restoreJobs(t)); n != 0 {
		t.Errorf("%d restores queued, want none", n)
	}
	if got := verdictState(t, w.st, a.ID); got != volWaiting {
		t.Errorf("a = %q, want waiting", got)
	}
}

// Data under a plain waiting record: the rebuild did not put it there, so the
// record goes and the note says the volume was left alone.
func TestVerdictDataWithPlainWaitingIsClearedAndNoted(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newWorld(t)
	a := w.plain(t, "a")
	w.fake.Edit(func() { w.fake.Volumes = []docker.VolumeInfo{{Name: a.Name, SizeBytes: 10}} })
	_, err := setVolVerdict(ctx, w.st.Settings, a.ID, volVerdict{State: volWaiting})
	must(t, err)
	_, notes, err := w.orch.restoreThenDeploy(ctx, w.env, nil)
	must(t, err)
	if got := verdictState(t, w.st, a.ID); got != "" {
		t.Errorf("record %q kept, want cleared", got)
	}
	if !strings.Contains(strings.Join(notes, "\n"), "a holds data") {
		t.Errorf("notes = %q, want the data note", notes)
	}
}

// Data under a waiting record with dump: the engine started before its dump
// came, so the dump is queued again and the record stays.
func TestVerdictDataWithDumpWaitingIsDumpedAgain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newWorld(t)
	tl, _, v := w.pg(t, "db")
	w.dumpOf(t, v)
	w.fake.Edit(func() { w.fake.Volumes = []docker.VolumeInfo{{Name: v.Name, SizeBytes: 10}} })
	_, err := setVolVerdict(ctx, w.st.Settings, v.ID, volVerdict{State: volWaiting, Dump: true})
	must(t, err)
	// the deploy may fail on the fake; the queued dump is what is checked
	_, _, _ = w.orch.restoreThenDeploy(ctx, w.env, []Tile{tl})
	queued := slices.ContainsFunc(w.restoreJobs(t), func(j store.Job) bool {
		return slices.Contains(j.LockSet, "volume:"+v.ID)
	})
	if !queued {
		t.Error("no restore of the dump queued")
	}
	if r := verdictRebuildRecord(t, w.st, v.ID); r.State != volWaiting || !r.Dump {
		t.Errorf("db = %+v, want waiting with dump", r)
	}
}

// Data under an incomplete record refuses the rebuild and keeps the record.
func TestVerdictDataWithIncompleteIsRefused(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newWorld(t)
	a := w.plain(t, "a")
	w.fake.Edit(func() { w.fake.Volumes = []docker.VolumeInfo{{Name: a.Name, SizeBytes: 10}} })
	before, err := setVolVerdict(ctx, w.st.Settings, a.ID, volVerdict{State: volIncomplete})
	must(t, err)
	_, _, err = w.orch.restoreThenDeploy(ctx, w.env, nil)
	if !errors.Is(err, errs.ErrRefused) {
		t.Errorf("err = %v, want a refusal", err)
	}
	if r := verdictRebuildRecord(t, w.st, a.ID); r.State != volIncomplete || r.Rev != before.Rev {
		t.Errorf("a = %+v, want the incomplete record kept", r)
	}
	if n := len(w.restoreJobs(t)); n != 0 {
		t.Errorf("%d restores queued, want none", n)
	}
}

// A live standby refuses the rebuild before anything is resolved: a waiting
// record already there stays.
func TestVerdictLiveMemberRefusalKeepsWaiting(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newTwoNodes(t)
	m := pgOn(t, n)
	v, _, err := n.orch.volumes.Declare(ctx, volume.Scope{Kind: "env", ID: n.dev.ID}, n.devT.Slug+"-data", &m.ID)
	must(t, err)
	_, err = n.orch.AddStandby(ctx, adminP(), n.devT.ID, "w1")
	must(t, err)
	before, err := setVolVerdict(ctx, n.st.Settings, v.ID, volVerdict{State: volWaiting})
	must(t, err)
	if _, _, err = n.orch.restoreThenDeploy(ctx, n.dev.ID, nil); !conflict(err) {
		t.Fatalf("restore with a live standby: %v, want a conflict", err)
	}
	if r := verdictRebuildRecord(t, n.st, v.ID); r.State != volWaiting || r.Rev != before.Rev {
		t.Errorf("v = %+v, want the waiting record kept", r)
	}
}

// A run marked bad is skipped for an older good one.
func TestVerdictMarkedRunIsSkippedForAnOlderGoodOne(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newWorld(t)
	a := w.plain(t, "a")
	good := w.archived(t, a)
	bad := w.archived(t, a)
	must(t, markBadBackup(ctx, w.st.Settings, bad.ID))
	got, err := w.orch.newestBackup(ctx, a.ID)
	must(t, err)
	if got == nil || got.ID != good.ID {
		t.Errorf("newest = %v, want the older good run %s", got, good.ID)
	}
}
