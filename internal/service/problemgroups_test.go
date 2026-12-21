package service

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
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
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// destFail is a failed Put to destination dest, the way flow/backup makes it.
func destFail(dest, class, text, raw string) error {
	return &DestErr{DestID: dest, Class: class, Text: text, Err: errors.New(raw)}
}

type DestErr = fbackup.DestError

func readRow(t *testing.T, o *Orchestrator, key string) problemRow {
	t.Helper()
	v, ok, err := o.store.Settings.Get(context.Background(), "problem."+key)
	if err != nil || !ok {
		t.Fatalf("no row %s (%v)", key, err)
	}
	var r problemRow
	must(t, json.Unmarshal([]byte(v), &r))
	return r
}

func schedFail(o *Orchestrator, id string, err error, at ...attempt) {
	o.backupResult(context.Background(), "schedule."+id, "", "volume data-"+id, err, at...)
}

func problemByKey(ps []Problem, key string) (Problem, bool) {
	for _, p := range ps {
		if p.Key == key {
			return p, true
		}
	}
	return Problem{}, false
}

func TestGroupingByCause(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := quietWorld(t)
	o := w.orch
	for _, id := range []string{"a", "b", "c", "d"} {
		backupSchedule(t, w, id)
	}
	cause := func(dest, class string) error {
		return destFail(dest, class, "cannot reach s3.vulpe.dev", "put /x/"+dest+": dial")
	}
	schedFail(o, "a", destFail("d1", "unreachable", "cannot reach s3.vulpe.dev", "put /b/one: dial tcp"))
	schedFail(o, "b", destFail("d1", "unreachable", "cannot reach s3.vulpe.dev", "put /b/two: i/o timeout"))
	schedFail(o, "c", cause("d1", "unreachable"))
	schedFail(o, "d", errors.New("disk full")) // unclassified: never grouped
	o.backupResult(ctx, "panel", "", "the panel database", destFail("d1", "unreachable", "cannot reach s3.vulpe.dev", "put /p"))
	ps, err := o.Problems(ctx)
	must(t, err)
	g, ok := problemByKey(ps, "group.backup|d1|unreachable")
	if !ok || len(ps) != 2 || len(g.Members) != 4 || g.Message != "4 backups failing: cannot reach s3.vulpe.dev." || !g.CanDismiss || !g.CanRetry {
		t.Fatalf("%+v", ps)
	}
	if !strings.HasPrefix(g.Members[0].Name, "Panel backup") && g.Members[0].Name > g.Members[1].Name {
		t.Errorf("members not sorted: %+v", g.Members)
	}
	var names []string
	for _, m := range g.Members {
		names = append(names, m.Name)
	}
	if !slicesContain(names, "Panel backup") || !slicesContain(names, "acme/shop/dev/data-a") {
		t.Errorf("member names %v", names)
	}
	// another destination or class stays apart
	schedFail(o, "a", destFail("d2", "unreachable", "cannot reach other", "x"))
	schedFail(o, "b", destFail("d1", "auth", "s3.vulpe.dev refused the credentials", "x"))
	ps, _ = o.Problems(ctx)
	if len(ps) != 4 {
		t.Fatalf("want a group of 2 plus 3 singles, got %+v", ps)
	}
	if p, ok := problemByKey(ps, "backup.schedule.a"); !ok || p.Message != "Backup of acme/shop/dev/data-a failing: cannot reach other." || len(p.Members) != 0 {
		t.Errorf("single member: %+v", p)
	}
}

func slicesContain(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

func TestStaleHiddenBehindFailingSchedule(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := quietWorld(t)
	o := w.orch
	for _, id := range []string{"a", "b", "c"} {
		backupSchedule(t, w, id)
		o.openProblem(ctx, staleKey("v-"+id), SevWarning, "No good backup of data-"+id+" in 3 days.")
	}
	ps, _ := o.Problems(ctx)
	if g, ok := problemByKey(ps, "group.backup.stale"); !ok || len(ps) != 1 || g.Message != "3 volumes have no recent good backup." || g.CanRetry {
		t.Fatalf("%+v", ps)
	}
	schedFail(o, "a", errors.New("boom"))
	_ = o.DismissProblem(ctx, "backup.schedule.a") // dismissed or not, it hides the stale row
	ps, _ = o.Problems(ctx)
	if g, ok := problemByKey(ps, "group.backup.stale"); !ok || len(g.Members) != 2 || len(ps) != 1 {
		t.Fatalf("%+v", ps)
	}
}

func TestDismiss(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := quietWorld(t)
	o := w.orch
	backupSchedule(t, w, "a")
	schedFail(o, "a", errors.New("boom"))
	must(t, o.DismissProblem(store.WithActor(ctx, "u1", "k1"), "backup.schedule.a"))
	if ps, _ := o.Problems(ctx); len(ps) != 0 {
		t.Fatalf("shown: %+v", ps)
	}
	evs, err := o.SecurityLog(ctx, SecurityFilter{Action: "problem.dismiss"})
	must(t, err)
	if len(evs) != 1 || evs[0].ActorID != "u1" || evs[0].KeyID != "k1" || evs[0].TargetKind != "problem" || evs[0].TargetID != "backup.schedule.a" || evs[0].Detail != "1" {
		t.Errorf("audit: %+v", evs)
	}
	// the same continuous problem seen again stays hidden
	o.openProblem(ctx, "alert.backup.schedule.a", SevCritical, "Backup of volume data-a failing: boom again")
	if ps, _ := o.Problems(ctx); len(ps) != 0 {
		t.Errorf("re-observed: %+v", ps)
	}
	// a severity rise brings it back
	o.openProblem(ctx, "alert.backup.schedule.a", SevWarning, "x")
	o.openProblem(ctx, "alert.backup.schedule.a", SevCritical, "x")
	if ps, _ := o.Problems(ctx); len(ps) != 1 {
		t.Errorf("severity rise: %+v", ps)
	}
	// a failed run the schedule started brings it back; a retry does not
	must(t, o.DismissProblem(ctx, "backup.schedule.a"))
	schedFail(o, "a", errors.New("boom"), attempt{Retry: 1, Auto: true})
	if ps, _ := o.Problems(ctx); len(ps) != 0 {
		t.Errorf("failed retry brought it back: %+v", ps)
	}
	if r := readRow(t, o, "backup.schedule.a"); r.Tries != 2 || !r.Due {
		t.Errorf("the chain went on: %+v", r)
	}
	schedFail(o, "a", errors.New("boom"))
	if ps, _ := o.Problems(ctx); len(ps) != 1 {
		t.Errorf("failed cron run: %+v", ps)
	}
	// a pressed Retry, dismissed while it runs, fails: still hidden
	must(t, o.DismissProblem(ctx, "backup.schedule.a"))
	schedFail(o, "a", errors.New("boom"), attempt{Auto: true})
	if ps, _ := o.Problems(ctx); len(ps) != 0 {
		t.Errorf("pressed retry: %+v", ps)
	}
	// a manual panel failure does not bring a dismissed panel problem back
	o.backupResult(ctx, "panel", "", "x", errors.New("a"))
	must(t, o.DismissProblem(ctx, "backup.panel"))
	o.backupResult(ctx, "panel", "", "x", errors.New("a"), attempt{Manual: true})
	if ps, _ := o.Problems(ctx); len(ps) != 0 {
		t.Errorf("manual panel: %+v", ps)
	}
	// cleared, then opened again: shown
	o.backupResult(ctx, "panel", "", "x", nil)
	o.backupResult(ctx, "panel", "", "x", errors.New("a"))
	if ps, _ := o.Problems(ctx); len(ps) != 1 {
		t.Errorf("reopened: %+v", ps)
	}
	// computed problems refuse
	if err := o.DismissProblem(ctx, "recovery.unsaved"); err == nil {
		t.Error("dismissed a computed problem")
	}
}

// liveJobs is every backup job row that has not ended, as its payload.
func liveJobs(t *testing.T, o *Orchestrator) (out []backupJob) {
	t.Helper()
	js, err := o.store.Jobs.ListByState(context.Background(), job.Queued, job.Running)
	must(t, err)
	for _, j := range js {
		var p backupJob
		if j.Kind == string(kindBackup) && json.Unmarshal([]byte(j.Payload), &p) == nil {
			out = append(out, p)
		}
	}
	return out
}

func finishJobs(t *testing.T, o *Orchestrator) {
	t.Helper()
	js, err := o.store.Jobs.ListByState(context.Background(), job.Queued, job.Running)
	must(t, err)
	for _, j := range js {
		j.State = job.Done
		must(t, o.store.Jobs.Update(context.Background(), j))
	}
}

func holdWorld(t *testing.T) *world {
	w := quietWorld(t)
	w.orch.upgrading.Store(true) // queued jobs stay queued
	return w
}

func TestRetryAll(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := holdWorld(t)
	o := w.orch
	for _, id := range []string{"a", "b", "c"} {
		backupSchedule(t, w, id)
		schedFail(o, id, destFail("d1", "unreachable", "cannot reach s3.vulpe.dev", "x "+id))
	}
	n, err := o.RetryProblem(ctx, "group.backup|d1|unreachable")
	must(t, err)
	if n != "Retry queued." || len(liveJobs(t, o)) != 3 {
		t.Fatalf("%q, queued %d", n, len(liveJobs(t, o)))
	}
	for _, p := range liveJobs(t, o) {
		if !p.Auto || p.Retry != 0 {
			t.Errorf("payload %+v", p)
		}
	}
	// no window: every key reads Trying right away, with no Retry offered
	ps, _ := o.Problems(ctx)
	g, _ := problemByKey(ps, "group.backup|d1|unreachable")
	if !g.Trying || g.CanRetry || len(g.Members) != 3 {
		t.Fatalf("%+v", g)
	}
	for _, m := range g.Members {
		if !m.Trying || m.Waiting || m.CanRetry {
			t.Errorf("member %+v", m)
		}
	}
	n, err = o.RetryProblem(ctx, "group.backup|d1|unreachable")
	must(t, err)
	if n != "Already running." || len(liveJobs(t, o)) != 3 {
		t.Errorf("second press: %q, %d jobs", n, len(liveJobs(t, o)))
	}
	// the failed result is written while the job still runs: still Trying
	schedFail(o, "a", errors.New("boom"), attempt{Retry: 0, Auto: true})
	ps, _ = o.Problems(ctx)
	if p, _ := problemByKey(ps, "group.backup|d1|unreachable"); !p.Trying {
		t.Errorf("job still live, not Trying: %+v", p)
	}
	finishJobs(t, o)
	ps, _ = o.Problems(ctx)
	for _, p := range ps {
		if p.Trying || p.Waiting {
			t.Errorf("after the jobs ended: %+v", p)
		}
	}
	// one member of a group by its own key queues exactly that volume
	for _, id := range []string{"a", "b", "c"} {
		schedFail(o, id, destFail("d1", "unreachable", "cannot reach s3.vulpe.dev", "y "+id))
	}
	n, err = o.RetryProblem(ctx, "backup.schedule.b")
	must(t, err)
	if lj := liveJobs(t, o); n != "Retry queued." || len(lj) != 1 || lj[0].ScheduleID != "b" {
		t.Errorf("one member: %q %+v", n, lj)
	}
	// dismiss one member by its own key
	must(t, o.DismissProblem(ctx, "backup.schedule.c"))
	ps, _ = o.Problems(ctx)
	if g, _ := problemByKey(ps, "group.backup|d1|unreachable"); len(g.Members) != 2 {
		t.Errorf("%+v", g)
	}
	if _, err := o.RetryProblem(ctx, "recovery.unsaved"); err == nil {
		t.Error("retried a computed problem")
	}
}

func TestRetryTwoSchedulesOneVolume(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := holdWorld(t)
	o := w.orch
	backupSchedule(t, w, "a")
	must(t, w.st.BackupSchedules.Create(ctx, store.BackupSchedule{ID: "b", VolumeID: "v-a", Method: "tar",
		Cron: "0 4 * * *", Timezone: "UTC", Keep: 3, Mode: "live", CreatedAt: time.Now()}))
	schedFail(o, "a", errors.New("x"))
	schedFail(o, "b", errors.New("x"))
	n, err := o.RetryProblem(ctx, "backup.schedule.a")
	must(t, err)
	n2, err := o.RetryProblem(ctx, "backup.schedule.b")
	must(t, err)
	if n != "Retry queued." || n2 != "Retry queued." || len(liveJobs(t, o)) != 1 {
		t.Fatalf("%q %q %+v", n, n2, liveJobs(t, o))
	}
	ps, _ := o.Problems(ctx)
	a, _ := problemByKey(ps, "backup.schedule.a")
	b, _ := problemByKey(ps, "backup.schedule.b")
	if !a.Trying || b.Trying || !b.Waiting || b.CanRetry || a.CanRetry {
		t.Errorf("a %+v b %+v", a, b)
	}
	if !strings.Contains(a.Name, "(0 3 * * *)") {
		t.Errorf("two schedules need the cron in the name: %q", a.Name)
	}
	// a ends: the next pass runs b, a is not superseded or cancelled
	finishJobs(t, o)
	o.retryMu.Lock()
	got := o.retryBackups(ctx, time.Now().UTC())
	o.retryMu.Unlock()
	if lj := liveJobs(t, o); got != 1 || len(lj) != 1 || lj[0].ScheduleID != "b" {
		t.Errorf("%d %+v", got, lj)
	}
	if js, _ := o.store.Jobs.ListByState(ctx, job.Superseded, job.Cancelled); len(js) != 0 {
		t.Errorf("%d jobs superseded or cancelled", len(js))
	}
	// a manual backup of the volume is busy: due rows wait, they do not try
	finishJobs(t, o)
	_, err = o.BackupNow(ctx, "v-a", "", "", "")
	must(t, err)
	_, err = o.RetryProblem(ctx, "backup.schedule.a")
	must(t, err)
	ps, _ = o.Problems(ctx)
	if a, _ = problemByKey(ps, "backup.schedule.a"); a.Trying || !a.Waiting || a.CanRetry {
		t.Errorf("%+v", a)
	}
}

func TestBackoff(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	nextDay := now.Add(24 * time.Hour)
	for _, tt := range []struct {
		k      int
		firing time.Time
		at     time.Time
		due    bool
	}{
		{0, nextDay, now.Add(15 * time.Minute), true},
		{1, nextDay, now.Add(time.Hour), true},
		{2, nextDay, now.Add(4 * time.Hour), true},
		{3, nextDay, now.Add(4 * time.Hour), true}, // the last step repeats
		{10, nextDay, now.Add(4 * time.Hour), true},
		{5, now.Add(3 * time.Hour), now.Add(3 * time.Hour), false},
		{4, now.Add(4*time.Hour + time.Second), now.Add(4 * time.Hour), true},
		{0, now.Add(time.Hour), now.Add(15 * time.Minute), true},
		{1, now.Add(time.Hour), now.Add(time.Hour), false}, // an hourly schedule hands over
		{2, now.Add(time.Hour), now.Add(time.Hour), false},
		{0, time.Time{}, now.Add(15 * time.Minute), true},
	} {
		var r problemRow
		r.arm(tt.k, now, tt.firing)
		if !r.NextAt.Equal(tt.at) || r.Due != tt.due || r.Tries != tt.k+1 {
			t.Errorf("k=%d firing %v: %+v", tt.k, tt.firing, r)
		}
	}
}

func TestBackoffThroughResults(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := quietWorld(t)
	o := w.orch
	backupSchedule(t, w, "a")
	schedFail(o, "a", errors.New("x"))
	r := readRow(t, o, "backup.schedule.a")
	if !r.Due || r.Tries != 1 || time.Until(r.NextAt) < 14*time.Minute || time.Until(r.NextAt) > 15*time.Minute {
		t.Fatalf("cron failure: %+v", r)
	}
	// a skip or a user's cancel leaves the pending retry alone
	o.backupResult(ctx, "schedule.a", "", "x", fmtSkip())
	stopped, stop := context.WithCancelCause(ctx)
	stop(jobs.ErrCancelled)
	o.backupResult(stopped, "schedule.a", "", "x", context.Canceled)
	if r2 := readRow(t, o, "backup.schedule.a"); !r2.NextAt.Equal(r.NextAt) || r2.Tries != r.Tries || !r2.Due {
		t.Errorf("skip changed the row: %+v", r2)
	}
	// deep in the chain, a cron failure starts over at 15 minutes
	schedFail(o, "a", errors.New("x"), attempt{Retry: 3, Auto: true})
	if r3 := readRow(t, o, "backup.schedule.a"); r3.Tries != 4 {
		t.Fatalf("%+v", r3)
	}
	schedFail(o, "a", errors.New("x"))
	if r4 := readRow(t, o, "backup.schedule.a"); r4.Tries != 1 || !r4.Due {
		t.Errorf("restart: %+v", r4)
	}
	// a disabled panel schedule never retries on its own
	must(t, o.SetSetting(ctx, "panel_backup_enabled", "false"))
	o.backupResult(ctx, "panel", "", "x", errors.New("x"))
	if r5 := readRow(t, o, "backup.panel"); r5.Due || !r5.NextAt.IsZero() {
		t.Errorf("disabled panel: %+v", r5)
	}
	// the pass takes now: nothing is due before its time, the row is due after
	w2 := holdWorld(t)
	backupSchedule(t, w2, "a")
	schedFail(w2.orch, "a", errors.New("x"))
	at := readRow(t, w2.orch, "backup.schedule.a").NextAt
	w2.orch.retryMu.Lock()
	defer w2.orch.retryMu.Unlock()
	if n := w2.orch.retryBackups(ctx, at.Add(-time.Second)); n != 0 {
		t.Errorf("early pass queued %d", n)
	}
	if n := w2.orch.retryBackups(ctx, at); n != 1 {
		t.Errorf("due pass queued %d", n)
	}
	got := readRow(t, w2.orch, "backup.schedule.a")
	if !got.NextAt.Equal(at.Add(time.Hour)) || got.Tries != 2 {
		t.Errorf("claimed: %+v want next %v", got, at.Add(time.Hour))
	}
}

func fmtSkip() error { return errors.Join(jobs.ErrSkipped, errors.New("node offline")) }

func TestManualSuccessClears(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := quietWorld(t)
	o := w.orch
	backupSchedule(t, w, "a")
	dest := "d-s3"
	must(t, w.st.BackupDests.Create(ctx, store.BackupDest{ID: dest, Kind: "s3", Name: dest, Endpoint: "e", Bucket: "b", AccessKey: "a", SecretKey: "s", CreatedAt: time.Now()}))
	must(t, w.st.BackupSchedules.Create(ctx, store.BackupSchedule{ID: "b", VolumeID: "v-a", Method: "volume", DestID: &dest,
		Cron: "0 4 * * *", Timezone: "UTC", Keep: 3, Mode: "live", CreatedAt: time.Now()}))
	fail := func() {
		schedFail(o, "a", errors.New("x"))
		schedFail(o, "b", errors.New("x"))
		o.openProblem(ctx, staleKey("v-a"), SevWarning, "stale")
	}
	fail()
	o.backupGood(ctx, backupJob{VolumeID: "v-a"}, "") // a local copy: the local schedule only
	if hasRow(t, o, "problem.backup.schedule.a") || !hasRow(t, o, "problem.backup.schedule.b") || hasRow(t, o, "problem."+strings.TrimPrefix(staleKey("v-a"), "alert.")) {
		t.Error("manual local run")
	}
	fail()
	o.backupGood(ctx, backupJob{VolumeID: "v-a", DestID: dest}, dest)
	if !hasRow(t, o, "problem.backup.schedule.a") || hasRow(t, o, "problem.backup.schedule.b") {
		t.Error("manual run to the schedule's destination")
	}
	// any good run of a schedule clears the stale one
	fail()
	o.backupGood(ctx, backupJob{VolumeID: "v-a", ScheduleID: "a"}, "")
	if hasRow(t, o, "problem.backup.stale.v-a") || !hasRow(t, o, "problem.backup.schedule.a") {
		t.Error("scheduled run")
	}
}

// runManualBackup runs a manual volume backup through the job handler.
func runManualBackup(t *testing.T, o *Orchestrator, volumeID, destID string) {
	t.Helper()
	b, _ := json.Marshal(backupJob{VolumeID: volumeID, DestID: destID, Method: "volume", Mode: "live"})
	if err := o.handlers()[kindBackup](context.Background(), &jobs.Run{Job: store.Job{Payload: string(b)}, Log: io.Discard}); err != nil {
		t.Fatalf("backup: %v", err)
	}
}

// A good manual run through the job handler clears the problem of the
// schedule that sends to the same destination, and the volume's stale one;
// a run to another destination leaves the problem. A schedule that names the
// local destination by its row id matches a local run.
func TestManualBackupRunClearsThroughHandler(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := quietWorld(t)
	o := w.orch
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	must(t, tar.NewWriter(gz).Close())
	must(t, gz.Close())
	w.fake.TarOut = buf.Bytes()
	mk := func(name string) BackupDest {
		_, srv := newFakeS3(t)
		d, err := o.CreateBackupDest(ctx, nil, BackupDestSpec{Name: name, Endpoint: srv.URL, Bucket: "b", AccessKey: "a", SecretKey: "s", Shared: true})
		must(t, err)
		return d
	}
	d1, d2 := mk("one"), mk("two")
	local, err := o.localDest(ctx)
	must(t, err)
	v, err := o.DeclareVolume(ctx, VolumeScope{Kind: "env", ID: w.env}, "data")
	must(t, err)
	for id, dest := range map[string]*string{"s1": &d1.ID, "s2": &local.ID} {
		must(t, w.st.BackupSchedules.Create(ctx, store.BackupSchedule{ID: id, VolumeID: v.ID, Method: "volume", DestID: dest,
			Cron: "0 3 * * *", Timezone: "UTC", Keep: 3, Mode: "live", CreatedAt: time.Now()}))
	}
	fail := func() {
		schedFail(o, "s1", errors.New("x"))
		schedFail(o, "s2", errors.New("x"))
		o.openProblem(ctx, staleKey(v.ID), SevWarning, "stale")
	}
	has := func(key string) bool { return hasRow(t, o, key) }
	fail()
	runManualBackup(t, o, v.ID, d2.ID) // another destination
	if !has("problem.backup.schedule.s1") || !has("problem.backup.schedule.s2") {
		t.Error("a run to another destination cleared a schedule's problem")
	}
	if has("problem.backup.stale." + v.ID) {
		t.Error("any good run clears the stale problem")
	}
	fail()
	runManualBackup(t, o, v.ID, d1.ID)
	if has("problem.backup.schedule.s1") || !has("problem.backup.schedule.s2") {
		t.Errorf("run to d1: s1 %v, s2 %v", has("problem.backup.schedule.s1"), has("problem.backup.schedule.s2"))
	}
	fail()
	runManualBackup(t, o, v.ID, "") // local, by no id
	if !has("problem.backup.schedule.s1") || has("problem.backup.schedule.s2") {
		t.Error("a local run must clear only the local schedule, named by its row id")
	}
	fail()
	runManualBackup(t, o, v.ID, local.ID) // local, by id
	if has("problem.backup.schedule.s2") {
		t.Error("a local run by id left the local schedule's problem")
	}
}

// A volume dropped from its stack file (orphaned) opens no backup problem,
// raises no alert, is not watched for a stale backup, and the rows it had are
// swept on read.
func TestOrphanedVolumeHasNoBackupProblem(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := holdWorld(t)
	o := w.orch
	backupSchedule(t, w, "gone")
	backupSchedule(t, w, "live")
	schedFail(o, "gone", errors.New("x"))
	o.openProblem(ctx, staleKey("v-gone"), SevWarning, "stale")
	must(t, o.store.Settings.Set(ctx, staleKey("v-gone"), "1"))
	vol, err := o.volumes.Get(ctx, "v-gone")
	must(t, err)
	_, err = o.volumes.Orphan(ctx, vol)
	must(t, err)
	ps, err := o.Problems(ctx)
	must(t, err)
	if len(ps) != 0 || hasRow(t, o, "problem.backup.schedule.gone") || hasRow(t, o, "alert.backup.schedule.gone") || hasRow(t, o, "problem.backup.stale.v-gone") {
		t.Fatalf("not swept: %+v", ps)
	}
	// a failed run of its schedule opens nothing, not even the alert row that would send a webhook
	schedFail(o, "gone", errors.New("x"))
	if hasRow(t, o, "problem.backup.schedule.gone") || hasRow(t, o, "alert.backup.schedule.gone") {
		t.Error("an orphaned volume opened a problem")
	}
	schedFail(o, "live", errors.New("x"))
	if !hasRow(t, o, "problem.backup.schedule.live") {
		t.Error("a live volume lost its problem")
	}
	// the stale check leaves it out and keeps watching the live one
	old := time.Now().Add(-10 * 24 * time.Hour)
	for _, id := range []string{"gone", "live"} {
		s, err := o.backups.GetSchedule(ctx, id)
		must(t, err)
		s.CreatedAt = old
		must(t, w.st.BackupSchedules.Update(ctx, s))
	}
	o.backupWatch(ctx)
	if hasRow(t, o, "problem.backup.stale.v-gone") || !hasRow(t, o, "problem.backup.stale.v-live") {
		t.Errorf("stale: gone %v, live %v", hasRow(t, o, "problem.backup.stale.v-gone"), hasRow(t, o, "problem.backup.stale.v-live"))
	}
}

// Every way a backup problem's subject can go leaves no row behind on the
// next read: problem and alert rows both.
func TestBackupRowsGoWithTheirSubject(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		gone func(t *testing.T, w *world)
	}{
		{"schedule deleted", func(t *testing.T, w *world) { must(t, w.orch.deleteBackupSchedule(context.Background(), "s1")) }},
		{"schedule row deleted", func(t *testing.T, w *world) { must(t, w.st.BackupSchedules.Delete(context.Background(), "s1")) }},
		{"volume deleted", func(t *testing.T, w *world) { must(t, w.st.Volumes.Delete(context.Background(), "v-s1")) }},
		{"volume orphaned", func(t *testing.T, w *world) {
			v, err := w.orch.volumes.Get(context.Background(), "v-s1")
			must(t, err)
			_, err = w.orch.volumes.Orphan(context.Background(), v)
			must(t, err)
		}},
		{"env deleted", func(t *testing.T, w *world) { must(t, w.st.Environments.Delete(context.Background(), w.env)) }},
		{"stack deleted", func(t *testing.T, w *world) { must(t, w.st.Stacks.Delete(context.Background(), w.stack)) }},
		{"org deleted", func(t *testing.T, w *world) { must(t, w.st.Orgs.Delete(context.Background(), w.org)) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			w := quietWorld(t)
			o := w.orch
			backupSchedule(t, w, "s1")
			schedFail(o, "s1", errors.New("x"))
			o.openProblem(ctx, staleKey("v-s1"), SevWarning, "stale")
			must(t, o.store.Settings.Set(ctx, staleKey("v-s1"), "1"))
			if ps, _ := o.Problems(ctx); len(ps) == 0 {
				t.Fatal("no problem before")
			}
			tt.gone(t, w)
			ps, err := o.Problems(ctx)
			must(t, err)
			for _, k := range []string{"problem.backup.schedule.s1", "alert.backup.schedule.s1", "problem.backup.stale.v-s1", "alert.backup.stale.v-s1"} {
				if hasRow(t, o, k) {
					t.Errorf("%s outlived it", k)
				}
			}
			if len(ps) != 0 {
				t.Errorf("shown: %+v", ps)
			}
		})
	}
}

// A weekly schedule keeps trying every 4 hours until its own firing is
// nearer, then hands over; a good retry clears the problem.
func TestWeeklyScheduleKeepsRetrying(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := quietWorld(t)
	o := w.orch
	backupSchedule(t, w, "w")
	s, err := o.backups.GetSchedule(ctx, "w")
	must(t, err)
	// Keep the weekly firing at least a day away so all retry delays fit,
	// including when the test runs just before midnight UTC.
	weekday := time.Now().UTC().AddDate(0, 0, 2).Weekday()
	s.Cron, s.Timezone, s.Method = fmt.Sprintf("0 0 * * %d", weekday), "UTC", "base"
	must(t, w.st.BackupSchedules.Update(ctx, s))
	schedFail(o, "w", errors.New("x"))
	if r := readRow(t, o, "backup.schedule.w"); !r.Due || r.Tries != 1 || time.Until(r.NextAt) > 15*time.Minute {
		t.Fatalf("cron failure: %+v", r)
	}
	for k := 1; k <= 10; k++ {
		schedFail(o, "w", errors.New("x"), attempt{Retry: k, Auto: true})
		r := readRow(t, o, "backup.schedule.w")
		want := retryBackoff[min(k, 2)]
		if d := time.Until(r.NextAt); !r.Due || r.Tries != k+1 || d > want || d < want-time.Minute {
			t.Fatalf("k=%d: %+v in %v, want %v", k, r, d, want)
		}
	}
	var r problemRow
	firing, ok := o.nextFiring(ctx, "schedule.w", time.Now())
	if !ok {
		t.Fatal("no firing")
	}
	r.arm(30, firing.Add(-3*time.Hour), firing) // 4 hours would pass the firing
	if r.Due || !r.NextAt.Equal(firing) {
		t.Errorf("hand over: %+v", r)
	}
	schedFail(o, "w", nil, attempt{Retry: 4, Auto: true})
	if hasRow(t, o, "problem.backup.schedule.w") {
		t.Error("a good retry left the problem")
	}
}

// A job left running by a dead panel is failed at boot without its handler;
// the row still has its due retry, and the next pass picks it up.
func TestRetrySurvivesARestart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := holdWorld(t)
	o := w.orch
	backupSchedule(t, w, "a")
	schedFail(o, "a", errors.New("x"))
	at := readRow(t, o, "backup.schedule.a").NextAt
	o.retryMu.Lock()
	defer o.retryMu.Unlock()
	if n := o.retryBackups(ctx, at); n != 1 {
		t.Fatalf("queued %d", n)
	}
	js, err := o.store.Jobs.ListByState(ctx, job.Queued)
	must(t, err)
	if len(js) != 1 {
		t.Fatalf("%d queued jobs", len(js))
	}
	js[0].State = job.Running // the panel dies here
	must(t, o.store.Jobs.Update(ctx, js[0]))
	rn := jobs.New(o.jobRows, o.handlers(), t.TempDir(), jobs.Options{Hold: func() bool { return true }})
	must(t, rn.Start(ctx))
	t.Cleanup(rn.Close)
	got, err := o.store.Jobs.Get(ctx, js[0].ID)
	must(t, err)
	if got.State != job.Failed {
		t.Fatalf("the dead job is %s", got.State)
	}
	r := readRow(t, o, "backup.schedule.a")
	if !r.Due || !r.NextAt.Equal(at.Add(time.Hour)) {
		t.Fatalf("row after the restart: %+v", r)
	}
	if n := o.retryBackups(ctx, r.NextAt); n != 1 || len(liveJobs(t, o)) != 1 {
		t.Errorf("next pass queued %d, live %d", n, len(liveJobs(t, o)))
	}
}
