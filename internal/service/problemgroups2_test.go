package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/errs"
	fbackup "github.com/FyrmForge/stackr/internal/service/internal/flow/backup"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

func refused(err error) bool { var r errs.Refused; return errors.As(err, &r) }

// A manual run clears a schedule's problem only when the method matches too:
// "" is the engine's first method.
func TestManualRunClearsOnlyTheSameMethod(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := quietWorld(t)
	o := w.orch
	pg, err := o.CreateOperatedTile(ctx, Tile{EnvironmentID: w.env, Name: "pg"}, "postgres", 0)
	must(t, err)
	_, dj, err := o.SetPITR(ctx, pg.ID, 3)
	must(t, err)
	w.wait(t, dj.ID)
	data, err := o.dataVolume(ctx, pg)
	must(t, err)
	it, err := o.instanceTile(ctx, *data.InstanceID)
	must(t, err)
	first, err := o.firstMethod(ctx, it)
	must(t, err)
	if first == "" || first == "volume" {
		t.Fatalf("first method %q", first)
	}
	for id, m := range map[string]string{"first": first, "tar": "volume"} {
		must(t, w.st.BackupSchedules.Create(ctx, store.BackupSchedule{ID: id, VolumeID: data.ID, Method: m,
			Cron: "0 3 * * *", Timezone: "UTC", Keep: 3, Mode: "live", CreatedAt: time.Now()}))
	}
	fail := func() {
		schedFail(o, "first", errors.New("x"))
		schedFail(o, "tar", errors.New("x"))
	}
	fail()
	o.backupGood(ctx, backupJob{VolumeID: data.ID}, "") // no method: the first
	if hasRow(t, o, "problem.backup.schedule.first") || !hasRow(t, o, "problem.backup.schedule.tar") {
		t.Error("a run with no method must clear the first method's schedule only")
	}
	fail()
	o.backupGood(ctx, backupJob{VolumeID: data.ID, Method: "volume"}, "")
	if !hasRow(t, o, "problem.backup.schedule.first") || hasRow(t, o, "problem.backup.schedule.tar") {
		t.Error("a volume run must clear the volume schedule only")
	}
	fail()
	o.backupGood(ctx, backupJob{VolumeID: data.ID, Method: first}, "")
	if hasRow(t, o, "problem.backup.schedule.first") {
		t.Error("the named first method must match the empty one")
	}
}

func panelRowState(t *testing.T, o *Orchestrator) (problemRow, bool) {
	t.Helper()
	v, ok, err := o.store.Settings.Get(context.Background(), "problem.backup.panel")
	must(t, err)
	var r problemRow
	if ok {
		must(t, json.Unmarshal([]byte(v), &r))
	}
	return r, ok
}

// A manual panel run touches the panel problem only for the same destination.
func TestManualPanelRunNeedsTheSameDestination(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	manual := func(dest string) attempt { return attempt{Manual: true, Dest: dest, HasDest: true} }
	setup := func(t *testing.T, on bool, scheduled string) *Orchestrator {
		o := quietWorld(t).orch
		must(t, o.store.Settings.Set(ctx, "panel_backup_enabled", fmt.Sprint(on)))
		must(t, o.store.Settings.Set(ctx, "panel_backup_dest", scheduled))
		return o
	}
	failS := destFail("off", "unreachable", "cannot reach s3", "x")

	t.Run("good run elsewhere leaves row, alert and retries", func(t *testing.T) {
		o := setup(t, true, "off")
		o.backupResult(ctx, "panel", "", "x", failS)
		before, _ := panelRowState(t, o)
		o.backupResult(ctx, "panel", "", "x", nil, manual(""))
		after, ok := panelRowState(t, o)
		if !ok || after != before || !hasRow(t, o, "alert.backup.panel") {
			t.Errorf("row %v %+v want %+v", ok, after, before)
		}
		o.backupResult(ctx, "panel", "", "x", nil, manual("off"))
		if _, ok := panelRowState(t, o); ok {
			t.Error("a good run to the problem's destination left it")
		}
	})
	t.Run("failed run elsewhere opens nothing and keeps the cause", func(t *testing.T) {
		o := setup(t, true, "off")
		o.backupResult(ctx, "panel", "", "x", errors.New("a"), manual(""))
		if _, ok := panelRowState(t, o); ok {
			t.Error("a failed manual run elsewhere opened the problem")
		}
		o.backupResult(ctx, "panel", "", "x", failS)
		o.backupResult(ctx, "panel", "", "x", errors.New("other"), manual(""))
		if r, _ := panelRowState(t, o); r.Cause != "backup|off|unreachable" {
			t.Errorf("cause overwritten: %+v", r)
		}
	})
	t.Run("cause names the off-box copy while the schedule says local", func(t *testing.T) {
		o := setup(t, true, "")
		o.backupResult(ctx, "panel", "", "x", failS)
		o.backupResult(ctx, "panel", "", "x", nil, manual(""))
		if _, ok := panelRowState(t, o); !ok {
			t.Error("a local run cleared the off-box problem")
		}
		o.backupResult(ctx, "panel", "", "x", nil, manual("off"))
		if _, ok := panelRowState(t, o); ok {
			t.Error("a run to the off-box destination left it")
		}
	})
	t.Run("failed run to the same destination shows the schedule's next run", func(t *testing.T) {
		o := setup(t, true, "off")
		o.backupResult(ctx, "panel", "", "x", failS, manual("off"))
		r, ok := panelRowState(t, o)
		if !ok || r.Due || !r.NextAt.After(time.Now()) {
			t.Errorf("row %v %+v, want the next firing as its next try", ok, r)
		}
	})
	t.Run("schedule off: any run counts", func(t *testing.T) {
		o := setup(t, false, "off")
		o.backupResult(ctx, "panel", "", "x", errors.New("a"), manual("elsewhere"))
		if _, ok := panelRowState(t, o); !ok {
			t.Error("a failed run opened nothing")
		}
		o.backupResult(ctx, "panel", "", "x", nil, manual("elsewhere"))
		if _, ok := panelRowState(t, o); ok {
			t.Error("a good run left it")
		}
	})
}

// A row handed to the cron is due again once its firing is over by two
// minutes; a disarmed one never is.
func TestRowDue(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	for _, tt := range []struct {
		name string
		r    problemRow
		want bool
	}{
		{"armed, not yet", problemRow{Due: true, NextAt: now.Add(time.Second)}, false},
		{"armed, now", problemRow{Due: true, NextAt: now}, true},
		{"handed over, firing ahead", problemRow{NextAt: now.Add(time.Hour)}, false},
		{"handed over, firing just now", problemRow{NextAt: now.Add(-time.Minute)}, false},
		{"handed over, firing 3 min ago", problemRow{NextAt: now.Add(-3 * time.Minute)}, true},
		{"disarmed", problemRow{}, false},
	} {
		if got := tt.r.due(now); got != tt.want {
			t.Errorf("%s: %v", tt.name, got)
		}
	}
}

func TestHandedOverRowIsPickedUp(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := holdWorld(t)
	o := w.orch
	backupSchedule(t, w, "a")
	schedFail(o, "a", errors.New("x"))
	now := time.Now().UTC()
	must(t, o.editProblemErr(ctx, "backup.schedule.a", func(r *problemRow) {
		r.Due, r.NextAt, r.Tries = false, now.Add(-10*time.Minute), 4 // the firing was 10 minutes ago
	}))
	if ps, _ := o.Problems(ctx); !ps[0].Waiting {
		t.Errorf("a row past its firing is not waiting: %+v", ps[0])
	}
	// a firing queued right now is not doubled
	s, err := o.backups.GetSchedule(ctx, "a")
	must(t, err)
	must(t, o.scheduleBackup(ctx, s))
	o.retryMu.Lock()
	defer o.retryMu.Unlock()
	if res := o.retryPass(ctx, now); res["backup.schedule.a"] != retryBusy || len(liveJobs(t, o)) != 1 {
		t.Fatalf("%v, %d live", res, len(liveJobs(t, o)))
	}
	finishJobs(t, o)
	if n := o.retryBackups(ctx, now); n != 1 {
		t.Errorf("a missed firing was not retried: %d", n)
	}
}

// A destination that is down is tested before the volume is touched, and the
// cause stays the same so the group goes on.
func TestRetryProbesTheDestinationFirst(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := quietWorld(t)
	o := w.orch
	dead, err := o.CreateBackupDest(ctx, nil, BackupDestSpec{Name: "dead", Endpoint: "http://127.0.0.1:1", Bucket: "b", AccessKey: "a", SecretKey: "s", Shared: true})
	must(t, err)
	v, err := o.DeclareVolume(ctx, VolumeScope{Kind: "env", ID: w.env}, "data")
	must(t, err)
	must(t, w.st.BackupSchedules.Create(ctx, store.BackupSchedule{ID: "a", VolumeID: v.ID, Method: "volume", DestID: &dead.ID,
		Cron: "0 3 * * *", Timezone: "UTC", Keep: 3, Mode: "live", CreatedAt: time.Now()}))
	schedFail(o, "a", destFail(dead.ID, "unreachable", "cannot reach 127.0.0.1:1", "x"))
	run := func(auto bool) error {
		return runBackupHandler(o, backupJob{VolumeID: v.ID, ScheduleID: "a", Auto: auto, Retry: 1})
	}
	err = run(true)
	var de *fbackup.DestError
	if !errors.As(err, &de) || de.DestID != dead.ID || de.Class != "unreachable" {
		t.Fatalf("probe error: %v", err)
	}
	if sawCall(w.fake, "TarVolume") {
		t.Error("the volume was dumped before the destination was tested")
	}
	if r := readRow(t, o, "backup.schedule.a"); r.Cause != "backup|"+dead.ID+"|unreachable" || r.Tries != 2 {
		t.Errorf("row: %+v", r)
	}
}

// A retry of a row that was handed to a node that is down moves on like a
// skip; a row whose schedule or volume is gone is cleared with its alert.
func TestRetryPassMovesOnOrClears(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	o, env, _ := gateWorld(t)
	mk := func(id string) store.Volume {
		v := store.Volume{ID: "v-" + id, ScopeKind: "env", ScopeID: env.ID, Slug: "d" + id, Name: "d" + id, CreatedAt: time.Now()}
		must(t, o.store.Volumes.Create(ctx, v))
		must(t, o.store.BackupSchedules.Create(ctx, store.BackupSchedule{ID: id, VolumeID: v.ID, Method: "volume",
			Cron: "0 3 * * *", Timezone: "UTC", Keep: 3, Mode: "live", CreatedAt: time.Now()}))
		return v
	}
	mk("off")
	setStatus(t, o, "w1", node.StatusOffline)
	o.backupResult(ctx, "schedule.off", "", "x", errors.New("x"))
	at := readRow(t, o, "backup.schedule.off").NextAt
	o.retryMu.Lock()
	res := o.retryPass(ctx, at)
	o.retryMu.Unlock()
	r := readRow(t, o, "backup.schedule.off")
	if res["backup.schedule.off"] != retryOffline || !r.Due || !r.NextAt.After(at) || r.Tries != 2 {
		t.Errorf("%v %+v", res, r)
	}
	// gone: the schedule, then an orphaned volume
	mk("gone")
	mk("orph")
	for _, id := range []string{"gone", "orph"} {
		o.backupResult(ctx, "schedule."+id, "", "x", errors.New("x"))
		must(t, o.store.Settings.Set(ctx, "alert.backup.schedule."+id, "1"))
	}
	must(t, o.store.BackupSchedules.Delete(ctx, "gone"))
	ov, err := o.volumes.Get(ctx, "v-orph")
	must(t, err)
	_, err = o.volumes.Orphan(ctx, ov)
	must(t, err)
	setStatus(t, o, "w1", node.StatusOnline)
	o.retryMu.Lock()
	res = o.retryPass(ctx, time.Now().Add(time.Hour))
	o.retryMu.Unlock()
	for _, id := range []string{"gone", "orph"} {
		if res["backup.schedule."+id] != retryGone || hasRow(t, o, "problem.backup.schedule."+id) || hasRow(t, o, "alert.backup.schedule."+id) {
			t.Errorf("%s: %v", id, res)
		}
	}
}

func TestRetryNotes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := holdWorld(t)
	o := w.orch
	backupSchedule(t, w, "a")
	schedFail(o, "a", errors.New("x"))
	if note, err := o.RetryProblem(ctx, "backup.schedule.a"); err != nil || note != "Retry queued." {
		t.Errorf("%q %v", note, err)
	}
	if note, err := o.RetryProblem(ctx, "backup.schedule.a"); err != nil || note != "Already running." {
		t.Errorf("second: %q %v", note, err)
	}
	finishJobs(t, o)
	// waiting behind another backup of the same volume still counts as queued
	must(t, o.editProblemErr(ctx, "backup.schedule.a", func(r *problemRow) { r.Due, r.NextAt = false, time.Time{} }))
	_, err := o.BackupNow(ctx, "v-a", "", "", "")
	must(t, err)
	if note, err := o.RetryProblem(ctx, "backup.schedule.a"); err != nil || note != "Retry queued." {
		t.Errorf("busy: %q %v", note, err)
	}
	for _, k := range []string{"backup.schedule.nope", "group.nope"} {
		if _, err := o.RetryProblem(ctx, k); !refused(err) || !strings.Contains(err.Error(), "That problem is gone.") {
			t.Errorf("retry %s: %v", k, err)
		}
		if err := o.DismissProblem(ctx, k); !refused(err) || !strings.Contains(err.Error(), "That problem is gone.") {
			t.Errorf("dismiss %s: %v", k, err)
		}
	}
	// every node offline
	o2, env, _ := gateWorld(t)
	v := store.Volume{ID: uuid.NewString(), ScopeKind: "env", ScopeID: env.ID, Slug: "d", Name: "d", CreatedAt: time.Now()}
	must(t, o2.store.Volumes.Create(ctx, v))
	must(t, o2.store.BackupSchedules.Create(ctx, store.BackupSchedule{ID: "z", VolumeID: v.ID, Method: "volume",
		Cron: "0 3 * * *", Timezone: "UTC", Keep: 3, Mode: "live", CreatedAt: time.Now()}))
	o2.backupResult(ctx, "schedule.z", "", "x", errors.New("x"))
	setStatus(t, o2, "w1", node.StatusOffline)
	if _, err := o2.RetryProblem(ctx, "backup.schedule.z"); !refused(err) || !strings.Contains(err.Error(), "node is offline") {
		t.Errorf("offline: %v", err)
	}
	ps, _ := o2.Problems(ctx)
	if p, ok := problemByKey(ps, "backup.schedule.z"); !ok || p.NextTry.IsZero() || !p.CanRetry {
		t.Errorf("offline row shows no next try: %+v", p)
	}
}

// The live streams share one read a second; a click drops it.
func TestProblemsSnapshot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := quietWorld(t)
	o := w.orch
	backupSchedule(t, w, "a")
	schedFail(o, "a", errors.New("x"))
	ps, err := o.ProblemsSnapshot(ctx)
	must(t, err)
	if len(ps) != 1 {
		t.Fatalf("%+v", ps)
	}
	o.clearProblem(ctx, "alert.backup.schedule.a") // changed behind its back: still the cached read
	if ps, _ = o.ProblemsSnapshot(ctx); len(ps) != 1 {
		t.Error("the snapshot was read again within a second")
	}
	schedFail(o, "a", errors.New("x"))
	must(t, o.DismissProblem(ctx, "backup.schedule.a"))
	if ps, _ = o.ProblemsSnapshot(ctx); len(ps) != 0 {
		t.Errorf("a dismiss left the old snapshot: %+v", ps)
	}
	schedFail(o, "a", errors.New("x"), attempt{})
	if _, err := o.RetryProblem(ctx, "backup.schedule.a"); err != nil {
		t.Fatal(err)
	}
	if ps, _ = o.ProblemsSnapshot(ctx); len(ps) != 1 || !ps[0].Trying && !ps[0].Waiting {
		t.Errorf("after a retry: %+v", ps)
	}
}

// Members keep one order whatever the read order, and a suffix appears only
// where the label tells nothing else.
func TestMemberOrderAndSuffix(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := quietWorld(t)
	o := w.orch
	backupSchedule(t, w, "a") // volume v-a
	mk := func(id, vol, cron, method, mode string) {
		must(t, w.st.BackupSchedules.Create(ctx, store.BackupSchedule{ID: id, VolumeID: vol, Method: method,
			Cron: cron, Timezone: "UTC", Keep: 3, Mode: mode, CreatedAt: time.Now()}))
	}
	mk("b", "v-a", "0 3 * * *", "volume", "stop") // same cron as "a", other mode
	mk("c", "v-a", "0 4 * * *", "volume", "live")
	backupSchedule(t, w, "solo")
	backupSchedule(t, w, "u") // three identical schedules on v-u: only the key tells them apart
	mk("d", "v-u", "0 3 * * *", "volume", "live")
	mk("e", "v-u", "0 3 * * *", "volume", "live")
	cause := func(id string) {
		schedFail(o, id, destFail("d1", "unreachable", "cannot reach s3", "x "+id))
	}
	for _, id := range []string{"a", "b", "c", "solo", "u", "d", "e"} {
		cause(id)
	}
	var first []string
	for range 15 {
		ps, err := o.Problems(ctx)
		must(t, err)
		g, ok := problemByKey(ps, "group.backup|d1|unreachable")
		if !ok {
			t.Fatalf("%+v", ps)
		}
		var keys []string
		for _, m := range g.Members {
			keys = append(keys, m.Key)
		}
		if first == nil {
			first = keys
		} else if !slices.Equal(first, keys) {
			t.Fatalf("order changed: %v then %v", first, keys)
		}
	}
	ps, _ := o.Problems(ctx)
	g, _ := problemByKey(ps, "group.backup|d1|unreachable")
	names := map[string]string{}
	for _, m := range g.Members {
		names[m.Key] = m.Name
	}
	if n := names["backup.schedule.solo"]; strings.Contains(n, "(") {
		t.Errorf("a row with no twin got a suffix: %q", n)
	}
	if n := names["backup.schedule.c"]; !strings.HasSuffix(n, "(0 4 * * *)") {
		t.Errorf("c: %q", n)
	}
	// a and b share a cron line and a method: what differs is the mode
	if a, b := names["backup.schedule.a"], names["backup.schedule.b"]; !strings.HasSuffix(a, "(0 3 * * *, live)") || !strings.HasSuffix(b, "(0 3 * * *, stop)") {
		t.Errorf("a %q b %q", a, b)
	}
}

func runBackupHandler(o *Orchestrator, p backupJob) error {
	b, _ := json.Marshal(p)
	return o.handlers()[kindBackup](context.Background(), &jobs.Run{Job: store.Job{Payload: string(b)}, Log: io.Discard})
}

func (o *Orchestrator) editProblemErr(ctx context.Context, key string, f func(*problemRow)) error {
	if !o.editProblem(ctx, key, f) {
		return errors.New("no such problem row " + key)
	}
	return nil
}

// A try time that has passed shows as waiting, never as a "next try" in the
// past, and a group's next try ignores members that are waiting or trying.
func TestPastTryTimeIsWaiting(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := holdWorld(t)
	o := w.orch
	for _, id := range []string{"a", "b", "c"} {
		backupSchedule(t, w, id)
		schedFail(o, id, destFail("d1", "unreachable", "cannot reach s3", "x "+id))
	}
	// c is trying, with an earlier try time than b's
	sc, err := o.backups.GetSchedule(ctx, "c")
	must(t, err)
	must(t, o.scheduleBackup(ctx, sc))
	future := time.Now().Add(time.Hour).UTC()
	// a: handed to the cron, its firing 1 minute ago (inside the pass's grace)
	must(t, o.editProblemErr(ctx, "backup.schedule.a", func(r *problemRow) {
		r.Due, r.NextAt = false, time.Now().Add(-time.Minute).UTC()
	}))
	must(t, o.editProblemErr(ctx, "backup.schedule.b", func(r *problemRow) { r.Due, r.NextAt = true, future }))
	must(t, o.editProblemErr(ctx, "backup.schedule.c", func(r *problemRow) { r.Due, r.NextAt = true, time.Now().Add(10*time.Minute).UTC() }))
	ps, err := o.Problems(ctx)
	must(t, err)
	g, ok := problemByKey(ps, "group.backup|d1|unreachable")
	if !ok {
		t.Fatalf("%+v", ps)
	}
	for _, m := range g.Members {
		if m.Key == "backup.schedule.a" && (!m.Waiting || !m.NextTry.IsZero() || m.CanRetry) {
			t.Errorf("a: %+v", m)
		}
	}
	if !g.NextTry.Equal(future) || g.NextTry.Before(time.Now()) {
		t.Errorf("group next try %v, want %v", g.NextTry, future)
	}
}

// Retry on a group retries the idle members while another one is trying.
func TestGroupRetrySkipsOnlyTheBusyMember(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := holdWorld(t)
	o := w.orch
	for _, id := range []string{"a", "b", "c"} {
		backupSchedule(t, w, id)
		schedFail(o, id, destFail("d1", "unreachable", "cannot reach s3", "x "+id))
	}
	_, err := o.RetryProblem(ctx, "backup.schedule.a") // a is trying now
	must(t, err)
	ps, _ := o.Problems(ctx)
	if g, _ := problemByKey(ps, "group.backup|d1|unreachable"); !g.Trying || g.CanRetry {
		t.Fatalf("%+v", g)
	}
	note, err := o.RetryProblem(ctx, "group.backup|d1|unreachable")
	must(t, err)
	var got []string
	for _, p := range liveJobs(t, o) {
		got = append(got, p.ScheduleID)
	}
	slices.Sort(got)
	if note != "Retry queued." || !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Errorf("%q, jobs for %v", note, got)
	}
	if note, _ := o.RetryProblem(ctx, "group.backup|d1|unreachable"); note != "Already running." {
		t.Errorf("nothing idle: %q", note)
	}
}

// One problem alone with a cause names the full path of its volume.
func TestSingleCauseProblemNamesTheFullPath(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := quietWorld(t)
	o := w.orch
	backupSchedule(t, w, "a")
	backupSchedule(t, w, "b")
	schedFail(o, "a", destFail("d1", "unreachable", "cannot reach s3", "x"))
	schedFail(o, "b", errors.New("plain"))
	o.backupResult(ctx, "panel", "", "x", destFail("d2", "unreachable", "cannot reach s3", "x"))
	ps, _ := o.Problems(ctx)
	want := map[string]string{
		"backup.schedule.a": "Backup of acme/shop/dev/data-a failing: cannot reach s3.",
		"backup.schedule.b": "Backup of volume data-b failing: plain",
		"backup.panel":      "Panel backup failing: cannot reach s3.",
	}
	for k, m := range want {
		if p, ok := problemByKey(ps, k); !ok || p.Message != m {
			t.Errorf("%s: %q, want %q", k, p.Message, m)
		}
	}
}

// shortProbe makes a destination check give up quickly.
var shortProbe = withSetup(func(o *Orchestrator) { o.backup.ProbeLimit = 150 * time.Millisecond })

// hangDest is a destination that accepts the connection and never answers.
func hangDest(t *testing.T, w *world) BackupDest {
	t.Helper()
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-done:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(done); srv.Close() })
	d, err := w.orch.CreateBackupDest(context.Background(), nil, BackupDestSpec{Name: "hang", Endpoint: srv.URL, Bucket: "b", AccessKey: "a", SecretKey: "s", Shared: true})
	must(t, err)
	return d
}

func wantUnreachable(t *testing.T, err error, dest string) {
	t.Helper()
	var de *fbackup.DestError
	if !errors.As(err, &de) || de.DestID != dest || de.Class != "unreachable" {
		t.Fatalf("not a cause for %s: %v", dest, err)
	}
}

// A destination that never answers is found by the probe, with its cause,
// before anything of the volume is touched: scheduled run, manual run.
func TestVolumeBackupProbesAHangingDestination(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newQuietWorld(t, shortProbe)
	o := w.orch
	d := hangDest(t, w)
	v, err := o.DeclareVolume(ctx, VolumeScope{Kind: "env", ID: w.env}, "data")
	must(t, err)
	must(t, w.st.BackupSchedules.Create(ctx, store.BackupSchedule{ID: "a", VolumeID: v.ID, Method: "volume", DestID: &d.ID,
		Cron: "0 3 * * *", Timezone: "UTC", Keep: 3, Mode: "live", CreatedAt: time.Now()}))
	// the first scheduled run, no problem known yet
	wantUnreachable(t, runBackupHandler(o, backupJob{VolumeID: v.ID, ScheduleID: "a"}), d.ID)
	if sawCall(w.fake, "TarVolume") {
		t.Error("the volume was dumped for a dead destination")
	}
	if r := readRow(t, o, "backup.schedule.a"); r.Cause != "backup|"+d.ID+"|unreachable" {
		t.Errorf("row: %+v", r)
	}
	runs, err := o.store.BackupRuns.ListByVolume(ctx, v.ID)
	must(t, err)
	if len(runs) != 1 || runs[0].Status != "failed" || runs[0].DestID != d.ID || !strings.Contains(runs[0].Error, "destination check") {
		t.Fatalf("the refused run left no failed row: %+v", runs)
	}
	// a manual run
	wantUnreachable(t, runBackupHandler(o, backupJob{VolumeID: v.ID, DestID: d.ID, Method: "volume", Mode: "live"}), d.ID)
	if sawCall(w.fake, "TarVolume") {
		t.Error("the volume was dumped for a dead destination (manual)")
	}
	if runs, _ = o.store.BackupRuns.ListByVolume(ctx, v.ID); len(runs) != 2 {
		t.Errorf("%d run rows after two refused runs", len(runs))
	}
	// the watch sees the failed run: the schedule is not caught up again
	s, err := o.backups.GetSchedule(ctx, "a")
	must(t, err)
	s.CreatedAt = time.Now().Add(-10 * 24 * time.Hour)
	must(t, w.st.BackupSchedules.Update(ctx, s))
	o.upgrading.Store(true) // a queued job would stay queued
	o.backupWatch(ctx)
	if lj := liveJobs(t, o); len(lj) != 0 {
		t.Errorf("backupWatch queued %+v", lj)
	}
}

func TestPanelBackupProbesAHangingDestination(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newQuietWorld(t, shortProbe)
	o := w.orch
	d := hangDest(t, w)
	must(t, o.store.Settings.Set(ctx, "panel_backup_dest", d.ID))
	b, _ := json.Marshal(panelBackupJob{Scheduled: true})
	err := o.handlers()[kindPanelBackup](ctx, &jobs.Run{Job: store.Job{Payload: string(b)}, Log: io.Discard})
	wantUnreachable(t, err, d.ID)
	if r, ok := panelRowState(t, o); !ok || r.Cause != "backup|"+d.ID+"|unreachable" {
		t.Errorf("row: %+v %v", r, ok)
	}
	if sawCall(w.fake, "TarVolume") {
		t.Error("the proxy volume was read for a dead destination")
	}
	rs, err := o.PanelBackups(ctx)
	must(t, err)
	if len(rs) != 1 || rs[0].Status != "failed" || rs[0].DestID != d.ID || !strings.Contains(rs[0].Error, "destination check") || rs[0].ObjectKey != "" {
		t.Errorf("panel runs: %+v", rs)
	}
}
