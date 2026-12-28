package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	fbackup "github.com/FyrmForge/stackr/internal/service/internal/flow/backup"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/backup"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// Keep the next scheduled backup beyond even the four-hour retry.
func leaveRetryWindow(t *testing.T, w *world, id string) {
	t.Helper()
	s, err := w.orch.backups.GetSchedule(t.Context(), id)
	must(t, err)
	s.Cron, s.Timezone = fmt.Sprintf("0 %d * * *", time.Now().UTC().Add(12*time.Hour).Hour()), "UTC"
	must(t, w.st.BackupSchedules.Update(t.Context(), s))
}

// A user's cancel, a replacement and a skip are no failure; the 12 hour cap and
// a panel restart are, and are reported although the job's context is dead.
func TestCutOffRunsAreReportedOthersAreNot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := quietWorld(t)
	o := w.orch
	for _, id := range []string{"a", "b", "c", "d"} {
		backupSchedule(t, w, id)
		leaveRetryWindow(t, w, id)
	}
	boom := errors.New("context canceled")
	o.backupResult(cancelledCtx(jobs.ErrCancelled), "schedule.a", "", "volume data-a", boom)
	o.backupResult(cancelledCtx(jobs.ErrSuperseded), "schedule.a", "", "volume data-a", boom)
	o.backupResult(ctx, "schedule.a", "", "volume data-a", jobs.ErrSkipped)
	if hasRow(t, o, "problem.backup.schedule.a") || hasRow(t, o, "alert.backup.schedule.a") {
		t.Fatal("a cancel, a replacement or a skip opened a problem")
	}
	capped, stop := context.WithTimeout(ctx, time.Nanosecond)
	defer stop()
	<-capped.Done()
	o.backupResult(capped, "schedule.a", "", "volume data-a", capped.Err())
	o.backupResult(capped, "schedule.b", "", "volume data-b", capped.Err())
	if r := readRow(t, o, "backup.schedule.a"); r.Cause != "backup||cap" || r.CauseText != "stopped after 12 hours" || !r.Due {
		t.Errorf("capped run: %+v", r)
	}
	o.backupResult(cancelledCtx(errors.New("stackrd is shutting down")), "schedule.c", "", "volume data-c", context.Canceled)
	o.backupResult(cancelledCtx(errors.New("stackrd is shutting down")), "schedule.d", "", "volume data-d", context.Canceled)
	if r := readRow(t, o, "backup.schedule.c"); r.Cause != "backup||restart" || r.CauseText != "cut off by a panel restart" {
		t.Errorf("run cut by a shutdown: %+v", r)
	}
	ps, err := o.Problems(ctx)
	must(t, err)
	for _, k := range []string{"group.backup||cap", "group.backup||restart"} {
		if g, ok := problemByKey(ps, k); !ok || len(g.Members) != 2 {
			t.Errorf("%s: %+v", k, g)
		}
	}
}

// An error that wraps context.Canceled on a live context is a failure.
func TestCanceledErrorOnLiveContextFails(t *testing.T) {
	t.Parallel()
	w := quietWorld(t)
	backupSchedule(t, w, "a")
	w.orch.backupResult(context.Background(), "schedule.a", "", "volume data-a", context.Canceled)
	if !hasRow(t, w.orch, "problem.backup.schedule.a") {
		t.Error("no problem for a canceled error on a live context")
	}
}

// A run cut off while it checks its destination leaves a failed run row and a
// problem, though the job's context is dead by then.
func TestRunCutDuringDestinationCheck(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := quietWorld(t)
	o := w.orch
	v := w.dataVol(t)
	d := hangDest(t, w)
	ss, err := o.backups.Schedules(ctx, v.ID)
	must(t, err)
	s := ss[0]
	s.DestID = &d.ID
	must(t, w.st.BackupSchedules.Update(ctx, s))
	jctx, cancel := context.WithCancelCause(ctx)
	time.AfterFunc(300*time.Millisecond, func() { cancel(errors.New("stackrd is shutting down")) })
	b, _ := json.Marshal(backupJob{ScheduleID: s.ID, VolumeID: v.ID, Method: "volume", Mode: "live"})
	_ = o.handlers()[kindBackup](jctx, &jobs.Run{Job: store.Job{Payload: string(b)}, Log: io.Discard})
	if r := readRow(t, o, "backup.schedule."+s.ID); r.Cause != "backup||restart" {
		t.Errorf("cause %q", r.Cause)
	}
	rs, _ := o.BackupRuns(ctx, v.ID)
	if len(rs) != 1 || rs[0].Status != "failed" {
		t.Errorf("runs %+v", rs)
	}
}

// Boot reports each run a hard kill left running: a schedule's, and a scheduled
// panel run's, not a manual or pre-upgrade one. An open row keeps its place in
// the chain; a removed volume opens nothing; a run already closed is not
// reported again.
func TestBootReportsInterruptedRuns(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := quietWorld(t)
	o := w.orch
	for _, id := range []string{"a", "b", "c"} {
		backupSchedule(t, w, id)
		leaveRetryWindow(t, w, id)
	}
	local, err := o.localDest(ctx)
	must(t, err)
	start := func(kind string, vol, sched *string, trigger string) store.BackupRun {
		r, err := o.backups.Start(ctx, kind, vol, sched, local.ID, trigger)
		must(t, err)
		return r
	}
	str := func(s string) *string { return &s }
	start(backup.KindVolume, str("v-a"), str("a"), "schedule")
	start(backup.KindVolume, str("v-b"), nil, "manual") // a manual one
	start(backup.KindVolume, str("v-c"), str("c"), "schedule")
	start(backup.KindPanel, nil, nil, "schedule")
	start(backup.KindPanel, nil, nil, "manual")
	start(backup.KindPanel, nil, nil, "pre-upgrade")
	done := start(backup.KindPanel, nil, nil, "schedule") // closed by the shutdown itself
	_, err = o.backups.Finish(ctx, done, "", 0, errors.New("cut"))
	must(t, err)
	v, err := w.st.Volumes.Get(ctx, "v-c")
	must(t, err)
	now := time.Now()
	v.OrphanedAt = &now
	must(t, w.st.Volumes.Update(ctx, v))
	// schedule a already waits on its second retry
	schedFail(o, "a", errors.New("x"), attempt{Retry: 1, Auto: true})
	if readRow(t, o, "backup.schedule.a").Tries != 2 {
		t.Fatal("setup: the chain is not at step 2")
	}
	cut, err := o.backups.Interrupted(ctx)
	must(t, err)
	if len(cut) != 6 {
		t.Fatalf("%d runs closed, want the 6 still running", len(cut))
	}
	o.reportInterrupted(ctx, cut)
	if r := readRow(t, o, "backup.schedule.a"); r.Cause != "backup||restart" || r.Tries != 2 || !r.Due {
		t.Errorf("schedule a: %+v", r)
	}
	if hasRow(t, o, "problem.backup.schedule.c") {
		t.Error("a removed volume opened a problem")
	}
	if hasRow(t, o, "problem.backup.schedule.b") {
		t.Error("a manual run opened a problem")
	}
	if r := readRow(t, o, "backup.panel"); r.Cause != "backup||restart" {
		t.Errorf("panel: %+v", r)
	}
	o.reportInterrupted(ctx, nil)
	cut, err = o.backups.Interrupted(ctx)
	must(t, err)
	if len(cut) != 0 {
		t.Errorf("%d runs closed twice", len(cut))
	}
}

// A good archive whose app stays paused: the problem opens with that text, with
// no retry, no Retry button and no next try; Dismiss works; the next good run
// clears it. It replaces an older failure of the same schedule (retry disarmed)
// and the volume's stale row goes.
func TestSavedButPausedProblem(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := quietWorld(t)
	o := w.orch
	v := w.dataVol(t)
	w.mountedBy(t, "api", true)
	ss, err := o.backups.Schedules(ctx, v.ID)
	must(t, err)
	sid := ss[0].ID
	leaveRetryWindow(t, w, sid)
	key := "backup.schedule." + sid
	schedFail(o, sid, destFail("d1", "unreachable", "cannot reach s3", "x")) // an older failure, armed
	if !readRow(t, o, key).Due {
		t.Fatal("setup: the failure is not armed")
	}
	o.openProblem(ctx, staleKey(v.ID), SevWarning, "stale")
	w.fake.Edit(func() { w.fake.Err = map[string]error{"Unpause": errors.New("daemon down")} })
	run := backupJob{ScheduleID: sid, VolumeID: v.ID, Method: "volume", Mode: "pause"}
	err = runBackupHandler(o, run)
	var saved *fbackup.SavedPausedError
	if !errors.As(err, &saved) {
		t.Fatalf("the run said %v", err)
	}
	row := readRow(t, o, key)
	if !strings.Contains(row.Message, "saved, but api may still be paused") || row.Due || row.Tries != 0 || !row.NextAt.IsZero() ||
		strings.Contains(row.Cause, "unreachable") {
		t.Errorf("row %+v", row)
	}
	if hasRow(t, o, "problem.backup.stale."+v.ID) {
		t.Error("the stale row stayed behind a good archive")
	}
	ps, err := o.Problems(ctx)
	must(t, err)
	p, ok := problemByKey(ps, key)
	if !ok || p.CanRetry || !p.NextTry.IsZero() || !p.CanDismiss {
		t.Fatalf("problem %+v", p)
	}
	if want := "Backup of " + o.volumeLabel(ctx, v.ID) + " saved, but api may still be paused."; p.Message != want {
		t.Errorf("message %q, want %q", p.Message, want)
	}
	if _, err := o.RetryProblem(ctx, key); err == nil {
		if n := len(liveJobs(t, o)); n != 0 {
			t.Errorf("Retry queued %d runs", n)
		}
	}
	must(t, o.DismissProblem(ctx, key))
	if ps, _ = o.Problems(ctx); len(ps) != 0 {
		t.Errorf("dismissed, still shown: %+v", ps)
	}
	// the next good scheduled run clears it
	w.fake.Edit(func() { w.fake.Err = nil })
	must(t, runBackupHandler(o, run))
	if hasRow(t, o, "problem."+key) {
		t.Error("a good run left the problem")
	}
}

// A retry cut off keeps its place in the chain: it is the same step, again.
func TestCutRetryKeepsItsPlace(t *testing.T) {
	t.Parallel()
	w := quietWorld(t)
	o := w.orch
	backupSchedule(t, w, "a")
	leaveRetryWindow(t, w, "a")
	schedFail(o, "a", errors.New("x"))                                // step 1
	schedFail(o, "a", errors.New("x"), attempt{Retry: 1, Auto: true}) // step 2 failed: Tries 2
	cut := cancelledCtx(errors.New("stackrd is shutting down"))
	o.backupResult(cut, "schedule.a", "", "volume data-a", context.Canceled, attempt{Retry: 2, Auto: true})
	if r := readRow(t, o, "backup.schedule.a"); r.Tries != 3 || r.Cause != "backup||restart" || !r.Due {
		t.Errorf("row %+v", r)
	}
}

// A good archive whose app did not start again after a stop backup says that,
// not that it may be paused.
func TestSavedButNotStartedProblem(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := quietWorld(t)
	o := w.orch
	v := w.dataVol(t)
	app := w.mountedBy(t, "api", true)
	ss, err := o.backups.Schedules(ctx, v.ID)
	must(t, err)
	leaveRetryWindow(t, w, ss[0].ID)
	_, err = w.st.DB().ExecContext(ctx, "UPDATE backup_schedules SET mode = 'stop' WHERE id = ?", ss[0].ID)
	must(t, err)
	w.fake.Edit(func() { w.fake.Err = map[string]error{"Start": errors.New("daemon down")} })
	b, _ := json.Marshal(backupJob{ScheduleID: ss[0].ID, VolumeID: v.ID, Method: "volume"})
	j := store.Job{Payload: string(b), LockSet: []string{app.ID}}
	if err := o.handlers()[kindBackup](ctx, &jobs.Run{Job: j, Log: io.Discard}); err == nil {
		t.Fatal("the run ended done with the app down")
	}
	row := readRow(t, o, "backup.schedule."+ss[0].ID)
	if !strings.Contains(row.Message, "saved, but api did not start again.") {
		t.Errorf("message %q", row.Message)
	}
}
