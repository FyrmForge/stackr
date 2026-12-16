package service

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

func jobState(t *testing.T, o *Orchestrator, id string) string {
	t.Helper()
	j, err := o.store.Jobs.Get(context.Background(), id)
	must(t, err)
	return j.State
}

// newestBackupJob is the id of the newest backup job of schedule sid.
func queuedFor(t *testing.T, o *Orchestrator, kind jobs.Kind, pick func(store.Job) bool) string {
	t.Helper()
	js, err := o.store.Jobs.ListByState(context.Background(), job.Queued, job.Running)
	must(t, err)
	for _, j := range js { // newest first
		if j.Kind == string(kind) && pick(j) {
			return j.ID
		}
	}
	t.Fatal("no such queued job")
	return ""
}

func forSchedule(id string) func(store.Job) bool {
	return func(j store.Job) bool {
		var p backupJob
		return json.Unmarshal([]byte(j.Payload), &p) == nil && p.ScheduleID == id && !p.Auto
	}
}

// Backups of one volume from different origins queue behind each other; only
// the same origin replaces a waiting one. The auto retry never replaces and is
// never replaced.
func TestBackupOriginsQueueNotReplace(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := holdWorld(t)
	o := w.orch
	backupSchedule(t, w, "a")
	must(t, w.st.BackupSchedules.Create(ctx, store.BackupSchedule{ID: "b", VolumeID: "v-a", Method: "base",
		Cron: "0 0 * * 0", Timezone: "UTC", Keep: 3, Mode: "live", CreatedAt: time.Now()}))
	sa, err := o.backups.GetSchedule(ctx, "a")
	must(t, err)
	sb, err := o.backups.GetSchedule(ctx, "b")
	must(t, err)
	fire := func(s store.BackupSchedule) string {
		must(t, o.scheduleBackup(ctx, s))
		return queuedFor(t, o, kindBackup, forSchedule(s.ID))
	}
	manual := func(dest, method string) string {
		j, err := o.BackupNow(ctx, "v-a", dest, method, "live")
		must(t, err)
		return j.ID
	}
	want := func(id, state, what string) {
		t.Helper()
		if got := jobState(t, o, id); got != state {
			t.Errorf("%s: job is %q, want %q", what, got, state)
		}
	}

	// two schedules at once
	a1, b1 := fire(sa), fire(sb)
	want(a1, job.Queued, "a replaced by b")
	want(b1, job.Queued, "b")
	// the same schedule again replaces its waiting job only
	a2 := fire(sa)
	want(a1, job.Superseded, "same schedule, waiting")
	want(a2, job.Queued, "same schedule, newer")
	want(b1, job.Queued, "other schedule")
	// scheduled vs manual, both ways
	m1 := manual("", "volume")
	want(a2, job.Queued, "scheduled replaced by manual")
	want(b1, job.Queued, "scheduled replaced by manual")
	a3 := fire(sa)
	want(m1, job.Queued, "manual replaced by scheduled")
	want(a2, job.Superseded, "scheduled, newer scheduled")
	// two different manual backups, then an identical press
	m2 := manual("", "base")
	want(m1, job.Queued, "manual replaced by another manual")
	m3 := manual("", "volume")
	want(m1, job.Superseded, "identical manual press while waiting")
	want(m2, job.Queued, "other manual")
	want(m3, job.Queued, "newest identical press")
	// the auto retry waits while any backup of the volume is live
	schedFail(o, "a", errors.New("x"))
	if n, err := o.RetryProblem(ctx, "backup.schedule.a"); err != nil || n != "Already running." {
		t.Fatalf("retry while live: %q, %v", n, err)
	}
	for _, id := range []string{a3, m2, m3, b1} {
		want(id, job.Queued, "replaced by a refused retry")
		j, _ := o.store.Jobs.Get(ctx, id)
		j.State = job.Done
		must(t, o.store.Jobs.Update(ctx, j))
	}
	// a queued retry is not replaced by a firing, and does not replace it
	if _, err := o.RetryProblem(ctx, "backup.schedule.a"); err != nil {
		t.Fatal(err)
	}
	retry := queuedFor(t, o, kindBackup, func(j store.Job) bool {
		var p backupJob
		return json.Unmarshal([]byte(j.Payload), &p) == nil && p.Auto
	})
	a4 := fire(sa)
	want(retry, job.Queued, "retry replaced by a firing")
	want(a4, job.Queued, "firing replaced by the retry")
}

// A job queued by v0.8.59 has only the volume key. A new backup, of any
// origin, never replaces it.
func TestOldBareLockJobIsNotReplaced(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := holdWorld(t)
	o := w.orch
	backupSchedule(t, w, "a")
	b, _ := json.Marshal(backupJob{ScheduleID: "a", VolumeID: "v-a"})
	old, err := o.jobs.Enqueue(ctx, kindBackup, []string{"volume:v-a"}, string(b), nil)
	must(t, err)
	sa, err := o.backups.GetSchedule(ctx, "a")
	must(t, err)
	must(t, o.scheduleBackup(ctx, sa))
	_, err = o.BackupNow(ctx, "v-a", "", "volume", "live")
	must(t, err)
	if got := jobState(t, o, old.ID); got != job.Queued {
		t.Errorf("the old queued job is %q", got)
	}
}

// A manual and a scheduled panel backup queue behind each other; the same
// origin replaces a waiting one.
func TestPanelBackupOriginsQueue(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := holdWorld(t)
	o := w.orch
	sched := func() string {
		j, err := o.enqueue(ctx, kindPanelBackup, panelBackupJob{Scheduled: true}, o.panelLock(true)...)
		must(t, err)
		return j.ID
	}
	m1, err := o.PanelBackupNow(ctx, "")
	must(t, err)
	s1 := sched()
	if jobState(t, o, m1.ID) != job.Queued || jobState(t, o, s1) != job.Queued {
		t.Fatal("a panel backup replaced the other origin")
	}
	s2 := sched()
	if jobState(t, o, s1) != job.Superseded || jobState(t, o, s2) != job.Queued {
		t.Error("a waiting scheduled panel backup was not replaced by the next one")
	}
}

// A removed volume is not backed up by its schedule: the firing and the
// catch-up both queue nothing. Taken back, the schedule fires again.
func TestOrphanedVolumeQueuesNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := holdWorld(t)
	o := w.orch
	backupSchedule(t, w, "a")
	sa, err := o.backups.GetSchedule(ctx, "a")
	must(t, err)
	sa.CreatedAt = time.Now().Add(-10 * 24 * time.Hour) // a firing is owed
	must(t, w.st.BackupSchedules.Update(ctx, sa))
	v, err := w.st.Volumes.Get(ctx, "v-a")
	must(t, err)
	now := time.Now()
	v.OrphanedAt = &now
	must(t, w.st.Volumes.Update(ctx, v))
	must(t, o.scheduleBackup(ctx, sa))
	o.backupWatch(ctx)
	if n := len(liveJobs(t, o)); n != 0 {
		t.Fatalf("%d backups queued for a removed volume", n)
	}
	v.OrphanedAt = nil
	must(t, w.st.Volumes.Update(ctx, v))
	must(t, o.scheduleBackup(ctx, sa))
	if n := len(liveJobs(t, o)); n != 1 {
		t.Errorf("%d queued after the volume came back", n)
	}
}

// A run cut short by a newer job is not a run of its schedule: the catch-up
// still owes the firing, once. A run a user cancelled counts as ran.
func TestCatchUpIgnoresSupersededRuns(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct {
		name  string
		state string
		want  int
	}{{"superseded", job.Superseded, 1}, {"cancelled", job.Cancelled, 0}} {
		t.Run(c.name, func(t *testing.T) {
			w := holdWorld(t)
			o := w.orch
			backupSchedule(t, w, "a")
			sa, err := o.backups.GetSchedule(ctx, "a")
			must(t, err)
			sa.CreatedAt = time.Now().Add(-10 * 24 * time.Hour)
			must(t, w.st.BackupSchedules.Update(ctx, sa))
			now := time.Now().UTC()
			start, end := now.Add(-time.Second), now
			b, _ := json.Marshal(backupJob{ScheduleID: "a", VolumeID: "v-a"})
			must(t, w.st.Jobs.Create(ctx, store.Job{ID: "old", Kind: string(kindBackup), State: c.state, Payload: string(b),
				LockSet: store.StringList{"volume:v-a"}, CreatedAt: start, StartedAt: &start, FinishedAt: &end}))
			// the run the cut-short job made, failed, a moment ago
			sid, vid := "a", "v-a"
			local, err := o.localDest(ctx)
			must(t, err)
			must(t, w.st.BackupRuns.Create(ctx, store.BackupRun{ID: "r1", Kind: "volume", VolumeID: &vid, ScheduleID: &sid,
				DestID: local.ID, Status: "failed", Trigger: "schedule", CreatedAt: now.Add(-10 * time.Millisecond)}))
			o.backupWatch(ctx)
			if n := len(liveJobs(t, o)); n != c.want {
				t.Fatalf("%d queued, want %d", n, c.want)
			}
			if c.want == 0 {
				return
			}
			first := queuedFor(t, o, kindBackup, forSchedule("a"))
			o.backupWatch(ctx) // not again, and the queued one is not replaced
			if n := len(liveJobs(t, o)); n != 1 || jobState(t, o, first) != job.Queued {
				t.Errorf("the next watch queued again: %d, first is %q", n, jobState(t, o, first))
			}
		})
	}
}

// A firing replaced while it still waited made no run row: the catch-up owes it.
func TestCatchUpOwesAFiringReplacedWhileWaiting(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := holdWorld(t)
	o := w.orch
	backupSchedule(t, w, "a")
	sa, err := o.backups.GetSchedule(ctx, "a")
	must(t, err)
	sa.CreatedAt = time.Now().Add(-10 * 24 * time.Hour)
	must(t, w.st.BackupSchedules.Update(ctx, sa))
	now := time.Now().UTC()
	b, _ := json.Marshal(backupJob{ScheduleID: "a", VolumeID: "v-a"})
	must(t, w.st.Jobs.Create(ctx, store.Job{ID: "old", Kind: string(kindBackup), State: job.Superseded, Payload: string(b),
		LockSet: store.StringList{"volume:v-a"}, CreatedAt: now, FinishedAt: &now}))
	o.backupWatch(ctx)
	if n := len(liveJobs(t, o)); n != 1 {
		t.Errorf("%d queued, want 1", n)
	}
}

// A run cut by its job's context opens no problem and sends no alert.
func TestCutShortRunOpensNoProblem(t *testing.T) {
	t.Parallel()
	w := quietWorld(t)
	o := w.orch
	backupSchedule(t, w, "a")
	o.backupResult(cancelledCtx(jobs.ErrSuperseded), "schedule.a", "", "volume data-a", errors.New("x"))
	if hasRow(t, o, "problem.backup.schedule.a") || hasRow(t, o, "alert.backup.schedule.a") {
		t.Error("a cut-short run opened a problem")
	}
}

// cancelledCtx is a job context that ended with cause.
func cancelledCtx(cause error) context.Context {
	c, cancel := context.WithCancelCause(context.Background())
	cancel(cause)
	return c
}

func setWorkers(t *testing.T, o *Orchestrator, n string) {
	t.Helper()
	must(t, o.settings.Set(context.Background(), "workers", n))
}

// waitRuns waits until the volume has n finished runs.
func waitRuns(t *testing.T, o *Orchestrator, volumeID string, n int) []store.BackupRun {
	t.Helper()
	var out []store.BackupRun
	waitUntil(t, "finished backup runs", func() bool {
		rs, err := o.BackupRuns(context.Background(), volumeID)
		must(t, err)
		out = out[:0]
		for _, r := range rs {
			if r.FinishedAt != nil {
				out = append(out, r)
			}
		}
		return len(out) >= n
	})
	return out
}

// Schedules of one volume that fire in the same minute all run, one after the
// other, each run under its own schedule id: with two workers and with one.
func TestSameMinuteSchedulesAllRun(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, workers := range []string{"2", "1"} {
		t.Run("workers="+workers, func(t *testing.T) {
			w := quietWorld(t)
			o := w.orch
			setWorkers(t, o, workers)
			v := w.dataVol(t)
			first, err := o.backups.Schedules(ctx, v.ID)
			must(t, err)
			ids := []string{first[0].ID, "s2", "s3"}
			for _, id := range ids[1:] {
				must(t, w.st.BackupSchedules.Create(ctx, store.BackupSchedule{ID: id, VolumeID: v.ID, Method: "volume",
					Cron: "0 0 * * *", Timezone: "UTC", Keep: 3, Mode: "live", CreatedAt: time.Now()}))
			}
			for _, id := range ids {
				s, err := o.backups.GetSchedule(ctx, id)
				must(t, err)
				must(t, o.scheduleBackup(ctx, s))
			}
			rs := waitRuns(t, o, v.ID, 3)
			seen := map[string]bool{}
			for _, r := range rs {
				if r.Status != "done" || r.ScheduleID == nil {
					t.Errorf("run %+v", r)
					continue
				}
				seen[*r.ScheduleID] = true
			}
			if len(seen) != 3 {
				t.Errorf("runs of schedules %v, want all three", seen)
			}
			slices.SortFunc(rs, func(a, b store.BackupRun) int { return a.CreatedAt.Compare(b.CreatedAt) })
			for i := 1; i < len(rs); i++ {
				if rs[i].CreatedAt.Before(*rs[i-1].FinishedAt) {
					t.Errorf("run %d started before run %d finished", i, i-1)
				}
			}
		})
	}
}

// The first of two same-minute schedules fails: the second still runs, and
// only the first one's problem opens.
func TestSameMinuteFirstFailsSecondRuns(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := quietWorld(t)
	o := w.orch
	v := w.dataVol(t)
	first, err := o.backups.Schedules(ctx, v.ID)
	must(t, err)
	_, srv := newFakeS3(t)
	d, err := o.CreateBackupDest(ctx, nil, BackupDestSpec{Name: "dead", Endpoint: srv.URL, Bucket: "b", AccessKey: "a", SecretKey: "s", Shared: true})
	must(t, err)
	srv.Close()
	bad := first[0]
	bad.DestID = &d.ID
	must(t, w.st.BackupSchedules.Update(ctx, bad))
	must(t, w.st.BackupSchedules.Create(ctx, store.BackupSchedule{ID: "s2", VolumeID: v.ID, Method: "volume",
		Cron: "0 0 * * *", Timezone: "UTC", Keep: 3, Mode: "live", CreatedAt: time.Now()}))
	s2, err := o.backups.GetSchedule(ctx, "s2")
	must(t, err)
	must(t, o.scheduleBackup(ctx, bad))
	must(t, o.scheduleBackup(ctx, s2))
	rs := waitRuns(t, o, v.ID, 2)
	status := map[string]string{}
	for _, r := range rs {
		if r.ScheduleID != nil {
			status[*r.ScheduleID] = r.Status
		}
	}
	if status[bad.ID] != "failed" || status["s2"] != "done" {
		t.Fatalf("runs: %v", status)
	}
	waitUntil(t, "the first one's problem", func() bool { return hasRow(t, o, "problem.backup.schedule."+bad.ID) })
	if hasRow(t, o, "problem.backup.schedule.s2") {
		t.Error("the second schedule opened a problem")
	}
}

func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}
