package service

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/authz"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	fbackup "github.com/FyrmForge/stackr/internal/service/internal/flow/backup"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/backup"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/volume"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// pg is an operated postgres tile with its running container and data volume.
func (w *world) pg(t *testing.T, name string) (Tile, store.OperatedInstance, store.Volume) {
	t.Helper()
	ctx := context.Background()
	tl, err := w.orch.CreateOperatedTile(ctx, Tile{EnvironmentID: w.env, Name: name}, "postgres", 0)
	must(t, err)
	m, err := w.st.OperatedInstances.GetByTile(ctx, tl.ID)
	must(t, err)
	v, _, err := w.orch.volumes.Declare(ctx, volume.Scope{Kind: "env", ID: w.env}, name+"-data", &m.ID)
	must(t, err)
	w.fake.Containers = append(w.fake.Containers, docker.Container{
		ID:     "c-" + name,
		State:  "running",
		Labels: map[string]string{tile.LabelTile: tl.ID, tile.LabelRole: "replica"},
	})
	return tl, m, v
}

// dumpOf takes a whole-instance dump of v's instance, as pg_dumpall's would
// open.
func (w *world) dumpOf(t *testing.T, v store.Volume) store.BackupRun {
	t.Helper()
	ctx := context.Background()
	it, err := w.orch.instanceTile(ctx, *v.InstanceID)
	must(t, err)
	marker, err := w.orch.engines.DumpMarker(ctx, it)
	must(t, err)
	w.fake.ExecOut = marker + "\nSELECT 1;\n"
	sub, err := w.orch.subject(ctx, v, "dump")
	must(t, err)
	local, err := w.orch.localDest(ctx)
	must(t, err)
	r, err := w.orch.backup.Backup(ctx, sub, fbackup.Spec{
		Dest:    local,
		Prefix:  backup.Prefix(w.org, v.ID, ""),
		Trigger: "manual",
	}, io.Discard)
	must(t, err)
	return r
}

func (w *world) restore(src, dst store.Volume, run store.BackupRun) error {
	// the locks queueRestore gives the job
	ctx := context.Background()
	lock := []string{"volume:" + dst.ID}
	mounting, err := w.orch.mounters(ctx, dst)
	if err != nil {
		return err
	}
	for _, t := range mounting {
		lock = append(lock, t.ID)
	}
	held, err := w.orch.instanceLocks(ctx, dst)
	if err != nil {
		return err
	}
	r := &jobs.Run{Job: store.Job{LockSet: append(lock, held...)}, Log: io.Discard}
	return w.orch.runRestore(ctx, r, restoreJob{
		RunID:          run.ID,
		SourceVolumeID: src.ID,
		TargetVolumeID: dst.ID,
	})
}

// moves are the container calls a restore made, as "Method id".
func moves(w *world, from int) []string {
	var out []string
	for _, c := range w.fake.Calls()[from:] {
		switch c.Method {
		case "Stop", "Start", "ExecStream":
			out = append(out, c.Method+" "+c.Args[0])
		}
	}
	return out
}

// A cluster dump restored onto another instance drops that instance's
// slices and loads names it does not track: refused, nothing touched.
func TestClusterRestoreAcrossInstancesIsRefused(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	_, _, a := w.pg(t, "pga")
	_, _, b := w.pg(t, "pgb")
	run := w.dumpOf(t, a)
	before := len(w.fake.Calls())
	err := w.restore(a, b, run)
	if err == nil || !strings.Contains(err.Error(), "onto the instance it came from") {
		t.Fatalf("err = %v, want a refusal", err)
	}
	if got := moves(w, before); len(got) != 0 {
		t.Errorf("a refused restore touched containers: %v", got)
	}
}

// A slice or binding made after the backup is not in the dump; the restore
// would drop it. Refused with the list.
func TestClusterRestoreRefusesNewerSlicesAndBindings(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	_, m, v := w.pg(t, "pg")
	slice := w.tile(t, "ordersdb", false)
	api := w.tile(t, "api", true)
	run := w.dumpOf(t, v)
	later := time.Now().Add(time.Minute)
	p := store.Provision{
		ID: uuid.NewString(), TileID: slice.ID, InstanceID: m.ID,
		DBName: "shop_dev_orders", DBUser: "shop_dev_orders", CreatedAt: later,
	}
	must(t, w.st.Provisions.Create(ctx, p))
	before := len(w.fake.Calls())
	err := w.restore(v, v, run)
	if err == nil || !strings.Contains(err.Error(), "shop_dev_orders") {
		t.Fatalf("a newer slice: err = %v, want a refusal naming it", err)
	}
	if got := moves(w, before); len(got) != 0 {
		t.Errorf("a refused restore touched containers: %v", got)
	}

	// the slice is older than the run, its binding is not
	must(t, w.st.Provisions.Delete(ctx, p.ID))
	p.CreatedAt = time.Now().Add(-time.Hour)
	must(t, w.st.Provisions.Create(ctx, p))
	must(t, w.st.Bindings.Create(ctx, store.Binding{
		ID: uuid.NewString(), ProvisionID: p.ID, ConsumerTileID: api.ID, Access: "write",
		DBUser: "shop_dev_orders_api", Outputs: "{}", CreatedAt: later,
	}))
	err = w.restore(v, v, run)
	if err == nil || !strings.Contains(err.Error(), "shop_dev_orders_api") {
		t.Fatalf("a newer binding: err = %v, want a refusal naming it", err)
	}
}

// The tiles bound to the instance are stopped for the wipe and load, and
// started after.
func TestClusterRestoreStopsBoundTiles(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	_, m, v := w.pg(t, "pg")
	slice := w.tile(t, "ordersdb", false)
	api := w.tile(t, "api", true)
	p := store.Provision{
		ID: uuid.NewString(), TileID: slice.ID, InstanceID: m.ID,
		DBName: "shop_dev_orders", DBUser: "shop_dev_orders", CreatedAt: time.Now().Add(-time.Hour),
	}
	must(t, w.st.Provisions.Create(ctx, p))
	must(t, w.st.Bindings.Create(ctx, store.Binding{
		ID: uuid.NewString(), ProvisionID: p.ID, ConsumerTileID: api.ID, Access: "write",
		DBUser: "shop_dev_orders_api", Outputs: "{}", CreatedAt: time.Now().Add(-time.Hour),
	}))
	run := w.dumpOf(t, v)
	before := len(w.fake.Calls())
	must(t, w.restore(v, v, run))
	want := []string{"ExecStream c-pg", "Stop c-api", "ExecStream c-pg", "Start c-api"}
	if got := moves(w, before); !slices.Equal(got, want) {
		t.Errorf("restore = %v, want %v", got, want)
	}
}

// A restore and a deploy that provisions or binds on the instance must not
// overlap the load: the restore job holds the instance tile's lock, and the
// slice and consumer tiles' too (a single-tile deploy locks only its own id).
func TestRestoreLocksTheInstanceTile(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	tl, m, v := w.pg(t, "pg")
	slice := w.tile(t, "ordersdb", false)
	api := w.tile(t, "api", true)
	p := store.Provision{
		ID: uuid.NewString(), TileID: slice.ID, InstanceID: m.ID,
		DBName: "shop_dev_orders", DBUser: "shop_dev_orders", CreatedAt: time.Now(),
	}
	must(t, w.st.Provisions.Create(ctx, p))
	must(t, w.st.Bindings.Create(ctx, store.Binding{
		ID: uuid.NewString(), ProvisionID: p.ID, ConsumerTileID: api.ID, Access: "write",
		DBUser: "shop_dev_orders_api", Outputs: "{}", CreatedAt: time.Now(),
	}))
	run := w.dumpOf(t, v)
	j, err := w.orch.RestoreBackup(ctx, nil, run.ID, v.ID, v.ID)
	must(t, err)
	for _, want := range []string{tl.ID, slice.ID, api.ID} {
		if !slices.Contains(j.LockSet, want) {
			t.Errorf("lock set = %v, want it to hold %s", j.LockSet, want)
		}
	}
}

// A stack key restores only inside its stack (404 otherwise); other callers keep the org-wide rule, and a job carries its stack_id.
func TestRestoreStaysInTheStack(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	mk := func(kind, scope, slug string) store.Volume {
		v := store.Volume{ID: uuid.NewString(), ScopeKind: kind, ScopeID: scope, Slug: slug, Name: slug, CreatedAt: time.Now()}
		must(t, w.st.Volumes.Create(ctx, v))
		return v
	}
	st, err := w.orch.CreateStack(ctx, w.org, "other", "")
	must(t, err)
	a, a2, b, o := mk("stack", w.stack, "a"), mk("stack", w.stack, "a2"), mk("stack", st.ID, "b"), mk("org", w.org, "o")
	key := &Principal{Access: authz.User{KeyStack: w.stack}}
	j, err := w.orch.RestoreBackup(ctx, key, "r", a.ID, a2.ID)
	must(t, err)
	if !strings.Contains(j.Payload, `"stack_id":"`+w.stack+`"`) {
		t.Errorf("payload = %s, want stack_id %s", j.Payload, w.stack)
	}
	for _, c := range [][2]string{{a.ID, b.ID}, {a.ID, o.ID}, {b.ID, a.ID}, {o.ID, a.ID}} {
		if _, err := w.orch.RestoreBackup(ctx, key, "r", c[0], c[1]); !errors.Is(err, errs.ErrNotFound) {
			t.Errorf("stack key restore %s into %s = %v, want not found", c[0], c[1], err)
		}
		if _, err := w.orch.RestoreBackup(ctx, nil, "r", c[0], c[1]); err != nil {
			t.Errorf("session restore %s into %s = %v, want allowed", c[0], c[1], err)
		}
	}
}

// mounted gives tile tl the volumes lines of the env volumes vs.
func (w *world) mounted(t *testing.T, tl Tile, vs ...store.Volume) {
	t.Helper()
	var lines []string
	for _, v := range vs {
		lines = append(lines, v.Slug+":/"+v.Slug)
	}
	_, err := w.st.DB().ExecContext(context.Background(), `UPDATE tiles SET volumes = ? WHERE id = ?`,
		strings.Join(lines, "\n"), tl.ID)
	must(t, err)
}

// plain is an env volume.
func (w *world) plain(t *testing.T, slug string) store.Volume {
	t.Helper()
	v, _, err := w.orch.volumes.Declare(context.Background(), volume.Scope{Kind: "env", ID: w.env}, slug, nil)
	must(t, err)
	return v
}

// archived is a done backup of v to the local store.
func (w *world) archived(t *testing.T, v store.Volume) store.BackupRun {
	t.Helper()
	ctx := context.Background()
	w.fake.TarOut = emptyTarGz(t)
	sub, err := w.orch.subject(ctx, v, "")
	must(t, err)
	local, err := w.orch.localDest(ctx)
	must(t, err)
	r, err := w.orch.backup.Backup(ctx, sub, fbackup.Spec{
		Dest: local, Prefix: backup.Prefix(w.org, v.ID, ""), Trigger: "manual",
	}, io.Discard)
	must(t, err)
	return r
}

func emptyTarGz(t *testing.T) []byte {
	t.Helper()
	var b bytes.Buffer
	zw := gzip.NewWriter(&b)
	_, err := zw.Write(make([]byte, 1024))
	must(t, err)
	must(t, zw.Close())
	return b.Bytes()
}

// stays reports the job's state after it had time to start: "queued" when the
// runner holds it back.
func (w *world) stays(t *testing.T, id string) string {
	t.Helper()
	state := ""
	for range 100 {
		j, err := w.orch.GetJob(context.Background(), id)
		if err != nil {
			t.Error(err)
			return ""
		}
		if state = j.State; state != job.Queued {
			return state
		}
		time.Sleep(10 * time.Millisecond)
	}
	return state
}

// restoreWorld is app "api" running with volumes a and b, and a backup of a.
func restoreWorld(t *testing.T) (w *world, api Tile, a, b store.Volume, run store.BackupRun) {
	t.Helper()
	w = newWorld(t)
	api = w.tile(t, "api", true)
	a, b = w.plain(t, "a"), w.plain(t, "b")
	w.mounted(t, api, a, b)
	w.fake.StopExits = map[string]bool{"c-api": true}
	return w, api, a, b, w.archived(t, a)
}

// A stop mode backup of another volume of the same app would start it again
// in the middle of the unpack.
func TestRestoreHoldsBackStopBackupOfTheSameApp(t *testing.T) {
	t.Parallel()
	w, _, a, b, run := restoreWorld(t)
	ctx := context.Background()
	var second, during string
	ready := make(chan struct{})
	w.fake.OnUntar = func(string) {
		<-ready
		during = w.stays(t, second)
	}
	first, err := w.orch.RestoreBackup(ctx, nil, run.ID, a.ID, a.ID)
	must(t, err)
	j, err := w.orch.BackupNow(ctx, b.ID, "", "", backup.Stop)
	must(t, err)
	second = j.ID
	close(ready)
	if got := w.wait(t, first.ID); got.State != job.Done {
		t.Fatalf("restore = %s %s", got.State, got.Error)
	}
	w.wait(t, second)
	if during != job.Queued {
		t.Errorf("the backup was %s during the unpack, want queued", during)
	}
}

func TestRestoreHoldsBackADeployOfTheApp(t *testing.T) {
	t.Parallel()
	w, api, a, _, run := restoreWorld(t)
	ctx := context.Background()
	var during, id string
	w.fake.OnUntar = func(string) {
		j, err := w.orch.deployNoted(ctx, api.ID, "")
		if err != nil {
			t.Error(err)
			return
		}
		id = j.ID
		during = w.stays(t, id)
	}
	first, err := w.orch.RestoreBackup(ctx, nil, run.ID, a.ID, a.ID)
	must(t, err)
	w.wait(t, first.ID)
	w.wait(t, id)
	if during != job.Queued {
		t.Errorf("the deploy was %s during the unpack, want queued", during)
	}
}

func TestScheduledStopBackupLocksTheApp(t *testing.T) {
	t.Parallel()
	w, api, a, _, run := restoreWorld(t)
	ctx := context.Background()
	s := store.BackupSchedule{
		ID: uuid.NewString(), VolumeID: a.ID, DestID: &run.DestID,
		Cron: "0 3 * * *", Mode: backup.Stop, Keep: 1, CreatedAt: time.Now(),
	}
	must(t, w.st.BackupSchedules.Create(ctx, s))
	must(t, w.orch.queueScheduled(ctx, s, true))
	js, err := w.orch.jobRows.List(ctx)
	must(t, err)
	if len(js) != 1 || !slices.Contains(js[0].LockSet, api.ID) {
		t.Errorf("jobs = %+v, want one that locks %s", js, api.ID)
	}
}

// restoreJobs are the restore job rows, oldest first.
func (w *world) restoreJobs(t *testing.T) []store.Job {
	t.Helper()
	js, err := w.orch.jobRows.List(context.Background())
	must(t, err)
	return slices.DeleteFunc(js, func(j store.Job) bool { return j.Kind != string(kindRestore) })
}

// requeued waits for the restore to hand over to a second job and returns it
// finished.
func (w *world) requeued(t *testing.T, first string) Job {
	t.Helper()
	var state string
	for range 3000 {
		if state = w.jobState(t, first); state != job.Queued && state != job.Running {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	js := w.restoreJobs(t)
	if state != job.Superseded || len(js) != 2 {
		t.Fatalf("restore = %s with %d restore jobs, want superseded and 2", state, len(js))
	}
	return w.wait(t, js[1].ID)
}

// stoppedBeforeUntar says that id was stopped before the one unpack.
func (w *world) stoppedBeforeUntar(t *testing.T, id string) {
	t.Helper()
	stopped, unpacks := false, 0
	for _, c := range w.fake.Calls() {
		switch {
		case c.Method == "Stop" && c.Args[0] == id && unpacks == 0:
			stopped = true
		case c.Method == "UntarVolume":
			unpacks++
		}
	}
	if !stopped || unpacks != 1 {
		t.Errorf("%s stopped first = %v, unpacks = %d", id, stopped, unpacks)
	}
}

func TestRestoreQueuesItselfAgainForAMountAddedLater(t *testing.T) {
	t.Parallel()
	w, _, a, _, run := restoreWorld(t)
	ctx := context.Background()
	release := make(chan struct{})
	var once sync.Once
	w.fake.OnTar = func(string) { once.Do(func() { <-release }) }
	// a backup of a holds the restore in the queue while the mount is added
	ahead, err := w.orch.BackupNow(ctx, a.ID, "", "", backup.Live)
	must(t, err)
	first, err := w.orch.RestoreBackup(ctx, nil, run.ID, a.ID, a.ID)
	must(t, err)
	worker := w.tile(t, "worker", true)
	w.mounted(t, worker, a)
	w.fake.Locked(func() { w.fake.StopExits["c-worker"] = true })
	close(release)
	w.wait(t, ahead.ID)
	second := w.requeued(t, first.ID)
	if second.State != job.Done || !slices.Contains(second.LockSet, worker.ID) {
		t.Fatalf("second = %s %s, locks %v", second.State, second.Error, second.LockSet)
	}
	w.stoppedBeforeUntar(t, "c-worker")
	if !strings.Contains(second.Payload, `"requeued":true`) {
		t.Errorf("payload = %s, want requeued", second.Payload)
	}
}

// The backup before the restore takes long: a mount added meanwhile is caught
// right before the wipe.
func TestRestoreQueuesItselfAgainForAMountAddedDuringThePreBackup(t *testing.T) {
	t.Parallel()
	w, _, a, _, run := restoreWorld(t)
	worker := w.tile(t, "worker", true)
	w.fake.Locked(func() { w.fake.StopExits["c-worker"] = true })
	var once sync.Once
	w.fake.OnTar = func(string) { once.Do(func() { w.mounted(t, worker, a) }) }
	first, err := w.orch.RestoreBackup(context.Background(), nil, run.ID, a.ID, a.ID)
	must(t, err)
	second := w.requeued(t, first.ID)
	if second.State != job.Done || !slices.Contains(second.LockSet, worker.ID) {
		t.Fatalf("second = %s %s, locks %v", second.State, second.Error, second.LockSet)
	}
	w.stoppedBeforeUntar(t, "c-worker")
}

// An engine with no backup method is tarred, so a stop backup stops it.
func TestStopBackupOfAnEngineWithNoMethodLocksIt(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	tl, err := w.orch.CreateOperatedTile(ctx, Tile{EnvironmentID: w.env, Name: "files"}, "s3", 0)
	must(t, err)
	m, err := w.st.OperatedInstances.GetByTile(ctx, tl.ID)
	must(t, err)
	v, _, err := w.orch.volumes.Declare(ctx, volume.Scope{Kind: "env", ID: w.env}, "files-store", &m.ID)
	must(t, err)
	j, err := w.orch.BackupNow(ctx, v.ID, "", "", backup.Stop)
	must(t, err)
	if !slices.Contains(j.LockSet, tl.ID) {
		t.Errorf("lock set = %v, want it to hold %s", j.LockSet, tl.ID)
	}
}

// A container keeps its mount until it is replaced, whatever its row says now.
func TestRestoreStopsAContainerThatStillHasTheMount(t *testing.T) {
	t.Parallel()
	w, _, a, _, run := restoreWorld(t)
	old := w.tile(t, "old", true)
	w.fake.Locked(func() {
		w.fake.Details["c-old"] = docker.Detail{Mounts: []string{a.Name + " -> /data"}}
		w.fake.StopExits["c-old"] = true
	})
	first, err := w.orch.RestoreBackup(context.Background(), nil, run.ID, a.ID, a.ID)
	must(t, err)
	second := w.requeued(t, first.ID)
	if second.State != job.Done || !slices.Contains(second.LockSet, old.ID) {
		t.Fatalf("second = %s %s, locks %v", second.State, second.Error, second.LockSet)
	}
	w.stoppedBeforeUntar(t, "c-old")
}

func TestRestoreQueuesItselfAgainOnlyOnce(t *testing.T) {
	t.Parallel()
	w, _, a, _, run := restoreWorld(t)
	r := &jobs.Run{
		Job: store.Job{LockSet: []string{"volume:" + a.ID}, Payload: `{"requeued":true}`},
		Log: io.Discard,
	}
	err := w.orch.runRestore(context.Background(), r, restoreJob{RunID: run.ID, SourceVolumeID: a.ID, TargetVolumeID: a.ID})
	if err == nil || !strings.Contains(err.Error(), "api") {
		t.Errorf("err = %v, want a failure that names api", err)
	}
	if w.fake.Untarred != nil || len(w.restoreJobs(t)) != 0 {
		t.Error("the volume was wiped or the job queued again")
	}
}

func TestNodeBackupReportsTilesThatDidNotStart(t *testing.T) {
	t.Parallel()
	w, _, _, _, run := restoreWorld(t)
	ctx := context.Background()
	e, err := w.orch.envs.Get(ctx, w.env)
	must(t, err)
	dest, err := w.orch.backups.Get(ctx, run.DestID)
	must(t, err)
	w.fake.Edit(func() { w.fake.Err = map[string]error{"Start": errors.New("daemon down")} })
	err = w.orch.backupEnvInto(ctx, io.Discard, e, fbackup.Spec{
		Dest: dest, Prefix: "node-test", Trigger: "manual", Mode: backup.Live, Held: true,
	})
	var failed interface{ NotStarted() []string }
	if !errors.As(err, &failed) || !slices.Equal(failed.NotStarted(), []string{"api"}) {
		t.Errorf("err = %v, want api named as not started", err)
	}
}

// The automatic retry stops the app like the run it repeats.
func TestRetryOfAStopBackupLocksTheApp(t *testing.T) {
	t.Parallel()
	w, api, a, _, run := restoreWorld(t)
	ctx := context.Background()
	s := store.BackupSchedule{
		ID: uuid.NewString(), VolumeID: a.ID, DestID: &run.DestID,
		Cron: "0 3 * * *", Mode: backup.Stop, Keep: 1, CreatedAt: time.Now(),
	}
	must(t, w.st.BackupSchedules.Create(ctx, s))
	w.orch.retryOne(ctx, "backup.schedule."+s.ID, 1, time.Now())
	js, err := w.orch.jobRows.List(ctx)
	must(t, err)
	if len(js) != 1 || !slices.Contains(js[0].LockSet, api.ID) {
		t.Errorf("jobs = %+v, want one that locks %s", js, api.ID)
	}
}
