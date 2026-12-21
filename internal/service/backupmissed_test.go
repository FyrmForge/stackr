package service

import (
	"context"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/backup"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// A schedule with no run for longer than its interval runs once on the watch;
// a volume with no good backup in two intervals alerts once, and a good run
// clears it.
func TestBackupWatchCatchesUpAndAlerts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newWorld(t)
	o := w.orch
	vol := store.Volume{ID: "v-old", ScopeKind: "env", ScopeID: w.env, Slug: "data", Name: "data", CreatedAt: time.Now()}
	must(t, w.st.Volumes.Create(ctx, vol))
	must(t, w.st.BackupSchedules.Create(ctx, store.BackupSchedule{ID: "s-old", VolumeID: vol.ID, Method: "tar",
		Cron: "0 3 * * *", Timezone: "UTC", Keep: 3, Mode: "live", CreatedAt: time.Now().AddDate(0, 0, -4)}))

	o.backupWatch(ctx)
	if !hasRow(t, o, "problem.backup.stale."+vol.ID) || !hasRow(t, o, "alert.backup.stale."+vol.ID) {
		t.Fatal("no stale problem for a volume with no backup in 4 days")
	}
	js, err := w.st.Jobs.ListByState(ctx, "queued", "running", "done", "failed")
	must(t, err)
	var backups int
	for _, j := range js {
		if j.Kind == string(kindBackup) {
			backups++
		}
	}
	if backups != 1 {
		t.Errorf("%d catch-up backup jobs, want 1", backups)
	}

	local, err := o.localDest(ctx)
	must(t, err)
	r, err := o.backups.Start(ctx, backup.KindVolume, &vol.ID, nil, local.ID, "schedule")
	must(t, err)
	_, err = o.backups.Finish(ctx, r, "stackr/o/v-old/s/x.age", 1, nil)
	must(t, err)
	o.backupWatch(ctx)
	if hasRow(t, o, "problem.backup.stale."+vol.ID) || hasRow(t, o, "alert.backup.stale."+vol.ID) {
		t.Error("a good backup left the stale problem open")
	}
}

// The old "has no backup" rows go on the watch; a volume's schedule stays and
// nothing adds one.
func TestBackupWatchSweepsNoneRows(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newWorld(t)
	o := w.orch
	bare := store.Volume{ID: "v-bare", ScopeKind: "env", ScopeID: w.env, Slug: "bare", Name: "bare", CreatedAt: time.Now()}
	kept := store.Volume{ID: "v-kept", ScopeKind: "env", ScopeID: w.env, Slug: "kept", Name: "kept", CreatedAt: time.Now()}
	must(t, w.st.Volumes.Create(ctx, bare))
	must(t, w.st.Volumes.Create(ctx, kept))
	must(t, w.st.BackupSchedules.Create(ctx, store.BackupSchedule{ID: "s-kept", VolumeID: kept.ID, Method: "tar",
		Cron: "0 3 * * *", Timezone: "UTC", Keep: 3, Mode: "live", CreatedAt: time.Now()}))
	o.openProblem(ctx, "alert.backup.none."+bare.ID, SevWarning, "bare has no backup.")
	if !hasRow(t, o, "problem.backup.none."+bare.ID) {
		t.Fatal("seeded row missing")
	}

	o.backupWatch(ctx)
	if hasRow(t, o, "problem.backup.none."+bare.ID) || hasRow(t, o, "alert.backup.none."+bare.ID) {
		t.Error("none rows survived the watch")
	}
	if ss, err := o.backups.Schedules(ctx, bare.ID); err != nil || len(ss) != 0 {
		t.Errorf("bare volume schedules = %+v, %v; want none", ss, err)
	}
	if ss, err := o.backups.Schedules(ctx, kept.ID); err != nil || len(ss) != 1 || ss[0].Cron != "0 3 * * *" {
		t.Errorf("kept volume schedules = %+v, %v", ss, err)
	}
}

// A retry hours after a firing is a run of the schedule too; it must not hide
// that the next firing was missed.
func TestFiringMissed(t *testing.T) {
	at := func(day, h, m int) time.Time { return time.Date(2026, 12, day, h, m, 0, 0, time.UTC) }
	daily := store.BackupSchedule{Cron: "0 3 * * *", Timezone: "UTC"}
	weekly := store.BackupSchedule{Cron: "0 3 * * 1", Timezone: "UTC"} // 14-12 is a Monday
	for name, c := range map[string]struct {
		s         store.BackupSchedule
		last, now time.Time
		want      bool
	}{
		"ran on time":                {daily, at(16, 3, 0), at(16, 9, 0), false},
		"missed":                     {daily, at(15, 3, 0), at(16, 3, 5), true},
		"missed after a late retry":  {daily, at(15, 7, 0), at(16, 3, 5), true},
		"late retry, not due yet":    {daily, at(15, 7, 0), at(16, 2, 59), false},
		"back up a minute later":     {daily, at(15, 3, 0), at(16, 3, 1), true},
		"weekly, not due":            {weekly, at(14, 7, 0), at(20, 9, 0), false},
		"weekly missed, late retry":  {weekly, at(14, 7, 0), at(21, 3, 5), true},
		"a line that does not parse": {store.BackupSchedule{Cron: "x"}, at(1, 0, 0), at(16, 0, 0), false},
	} {
		if got := firingMissed(c.s, c.last, c.now); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}
