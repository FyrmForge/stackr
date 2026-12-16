package service

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// The next firing of a line with no CRON_TZ is read in the process's local
// time, the way the scheduler runs it, not in the UTC of the time passed in.
// Not parallel: it sets time.Local.
func TestCronLineWithoutZoneUsesLocalTime(t *testing.T) {
	loc, err := time.LoadLocation("Pacific/Auckland")
	if err != nil {
		t.Skip("no tzdata")
	}
	was := time.Local
	time.Local = loc
	t.Cleanup(func() { time.Local = was })
	s := store.BackupSchedule{Cron: "0 3 * * *"} // no Timezone
	sc, err := parseSchedule(s)
	must(t, err)
	got := nextAfter(sc, time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	if h := got.In(loc).Hour(); h != 3 {
		t.Errorf("next firing %v is at %d:00 local, want 3:00", got.In(loc), h)
	}
	// a firing at 3:00 Auckland on 2 June is 15:00 UTC on 1 June: owed by 15:30 UTC
	if !firingMissed(s, time.Date(2026, 6, 1, 14, 0, 0, 0, time.UTC), time.Date(2026, 6, 1, 15, 30, 0, 0, time.UTC)) {
		t.Error("the local firing was not seen as owed")
	}
}

// The interval is the longest gap near now: an uneven line and the October
// clock change do not read short.
func TestScheduleIntervalIsTheLongestNearGap(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC)
	if iv, ok := scheduleInterval(store.BackupSchedule{Cron: "0 3 * * 1,3", Timezone: "UTC"}, now); !ok || iv != 5*24*time.Hour {
		t.Errorf("uneven line: %v %v, want 5 days", iv, ok)
	}
	if iv, ok := scheduleInterval(store.BackupSchedule{Cron: "0 3 * * *", Timezone: "Europe/London"}, now); !ok || iv != 25*time.Hour {
		t.Errorf("clock change: %v %v, want 25h", iv, ok)
	}
}

// The watch queues nothing while a job of the schedule is queued, waiting or
// running, even one with no run row yet and one with the bare lock set an old
// version wrote.
func TestWatchQueuesNothingWhileAJobIsLive(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct {
		name  string
		state string
		lock  []string
	}{
		{"queued", job.Queued, []string{"volume:v-a", "backup:schedule:a"}},
		{"running", job.Running, []string{"volume:v-a", "backup:schedule:a"}},
		{"old bare lock", job.Queued, []string{"volume:v-a"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := holdWorld(t)
			o := w.orch
			backupSchedule(t, w, "a")
			sa, err := o.backups.GetSchedule(ctx, "a")
			must(t, err)
			sa.CreatedAt = time.Now().Add(-10 * 24 * time.Hour)
			must(t, w.st.BackupSchedules.Update(ctx, sa))
			b, _ := json.Marshal(backupJob{ScheduleID: "a", VolumeID: "v-a"})
			must(t, w.st.Jobs.Create(ctx, store.Job{ID: "live", Kind: string(kindBackup), State: c.state, Payload: string(b),
				LockSet: store.StringList(c.lock), CreatedAt: time.Now()}))
			o.backupWatch(ctx)
			js, err := w.st.Jobs.ListByState(ctx, job.Queued, job.Running)
			must(t, err)
			if len(js) != 1 || js[0].ID != "live" {
				t.Errorf("%d live jobs after the watch, want only the old one", len(js))
			}
		})
	}
}

// The catch-up is exclusive on the schedule's key in the same step as the
// enqueue: a job queued between the read and the enqueue is not replaced.
func TestCatchUpEnqueueIsExclusive(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := holdWorld(t)
	o := w.orch
	backupSchedule(t, w, "a")
	sa, err := o.backups.GetSchedule(ctx, "a")
	must(t, err)
	must(t, o.scheduleBackup(ctx, sa)) // a firing queued
	first := queuedFor(t, o, kindBackup, forSchedule("a"))
	must(t, o.queueScheduled(ctx, sa, true))
	if n := len(liveJobs(t, o)); n != 1 || jobState(t, o, first) != job.Queued {
		t.Errorf("catch-up queued again: %d live, first is %q", n, jobState(t, o, first))
	}
}

// lateDead is a context that is cancelled as far as Err goes, while the
// store still answers: the state of a read whose context ends part way.
type lateDead struct{ context.Context }

func (lateDead) Err() error { return context.Canceled }

// A read cut by its context is no answer: a lookup that failed on it is no
// proof the subject is gone, so nothing is deleted, and nothing is kept.
func TestProblemsReadCutByContextKeepsRows(t *testing.T) {
	t.Parallel()
	w := quietWorld(t)
	o := w.orch
	backupSchedule(t, w, "a")
	schedFail(o, "a", errString("x"))
	schedFail(o, "gone", errString("x")) // a schedule that does not exist: a row the read would delete
	dead := lateDead{context.Background()}
	if _, err := o.ProblemsSnapshot(dead); err == nil {
		t.Error("a cut read got an answer")
	}
	if !hasRow(t, o, "problem.backup.schedule.gone") {
		t.Error("a row was deleted as gone on a read that was cut")
	}
	if o.snap != nil {
		t.Error("a cut read was stored")
	}
	if ps, err := o.ProblemsSnapshot(context.Background()); err != nil || len(ps) != 1 {
		t.Errorf("after: %v %+v", err, ps)
	}
	if hasRow(t, o, "problem.backup.schedule.gone") {
		t.Error("the gone row was never swept by a whole read")
	}
}

// A read with nothing to delete is still refused when its context ended.
func TestProblemsReadCutAtTheEndIsRefused(t *testing.T) {
	t.Parallel()
	w := quietWorld(t)
	backupSchedule(t, w, "a")
	schedFail(w.orch, "a", errString("x"))
	if _, err := w.orch.Problems(lateDead{context.Background()}); err == nil {
		t.Error("a cut read got an answer")
	}
}

type errString string

func (e errString) Error() string { return string(e) }
