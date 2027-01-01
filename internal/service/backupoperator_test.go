package service_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/operated"
	"github.com/FyrmForge/stackr/internal/service/internal/opfile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

type kvRig struct {
	env       *servicetest.Env
	o         *service.Orchestrator
	kv        *servicetest.KV
	inst      service.Tile
	m         store.OperatedInstance
	vol       store.Volume
	container string
	archive   []byte
	t         *testing.T
}

func (r *kvRig) must(err error) {
	r.t.Helper()
	if err != nil {
		r.t.Fatal(err)
	}
}

// newKVRig is a deployed instance of the test engine, with a restored action,
// and an app bound to one slice. Not parallel: one engine registry.
func newKVRig(t *testing.T, opts ...service.Option) *kvRig {
	t.Helper()
	ctx := context.Background()
	env := servicetest.NewWith(t, opts)
	env.Orch.WaitMail() // the boot steps: the harness skips the wait when there are options
	r := &kvRig{env: env, o: env.Orch, kv: servicetest.NewKV(), t: t}
	rev := servicetest.SeedKV(t, env.Store)
	f, err := opfile.Parse([]byte(strings.Replace(rev.File.Raw, "  grant_drop:\n",
		"  restored:\n    command:\n      - tinykv-op\n      - restored\n  observe:\n    command:\n      - tinykv-op\n      - observe\n  grant_drop:\n", 1)), nil)
	r.must(err)
	rev.File = f
	op, err := env.Store.Operators.GetByName(ctx, f.Name)
	r.must(err)
	r.must(env.Store.Operators.SetAllOrgs(ctx, op.ID, true, time.Now()))
	operated.SetOutside([]operated.Outside{rev})
	env.Docker.OnAction = r.kv.Action
	env.Docker.ListRuns = true
	tl := env.Tile(t, env.Org(t, "acme"))
	env.Healthy(tl.Env)

	r.inst, err = r.o.CreateOperatedTile(ctx, service.Tile{EnvironmentID: tl.Env, Name: "store"}, f.Name, 0)
	r.must(err)
	r.m, err = env.Store.OperatedInstances.GetByTile(ctx, r.inst.ID)
	r.must(err)
	j, err := r.o.Deploy(ctx, r.inst.ID)
	r.must(err)
	deployed(t, r.o, j)
	r.slice(tl.Env, "cut")
	_, _, err = r.o.UpdateTile(ctx, tl.ID, func(x *service.Tile) error { x.EnvJSON = `{"STORE":"${{ tile.cut.url }}"}`; return nil })
	r.must(err)
	j, err = r.o.Deploy(ctx, tl.ID)
	r.must(err)
	deployed(t, r.o, j)

	vs, err := env.Store.Volumes.ListLive(ctx)
	r.must(err)
	for _, v := range vs {
		if v.InstanceID != nil && *v.InstanceID == r.m.ID {
			r.vol = v
		}
	}
	cs, err := env.Docker.List(ctx, map[string]string{"stackr.tile": r.inst.ID, "stackr.role": "replica"})
	r.must(err)
	r.container = cs[0].ID
	env.Docker.StopExits = map[string]bool{r.container: true}

	var b bytes.Buffer
	zw := gzip.NewWriter(&b)
	tw := tar.NewWriter(zw)
	r.must(tw.WriteHeader(&tar.Header{Name: "data", Mode: 0o600, Typeflag: tar.TypeReg}))
	r.must(tw.Close())
	r.must(zw.Close())
	r.archive = b.Bytes()
	env.Docker.Locked(func() { env.Docker.TarOut = r.archive })
	// the logins live in the engine's memory: new data loses them
	env.Docker.OnUntar = func(string) { r.kv.Restart() }
	return r
}

func (r *kvRig) slice(envID, name string) {
	r.t.Helper()
	_, err := r.o.CreateSliceTile(context.Background(), envID, name, "shop:dev:store", "", nil)
	r.must(err)
}

func (r *kvRig) job(j service.Job, err error) service.Job {
	r.t.Helper()
	r.must(err)
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end) && j.FinishedAt == nil; time.Sleep(20 * time.Millisecond) {
		j, err = r.o.GetJob(context.Background(), j.ID)
		r.must(err)
	}
	return j
}

func (r *kvRig) backup() service.BackupRun {
	r.t.Helper()
	ctx := context.Background()
	if j := r.job(r.o.BackupNow(ctx, r.vol.ID, "", "", "")); j.State != "done" {
		r.t.Fatalf("backup = %s %q", j.State, j.Error)
	}
	rs, err := r.o.BackupRuns(ctx, r.vol.ID)
	r.must(err)
	return rs[0]
}

func (r *kvRig) restore(run service.BackupRun) service.Job {
	r.t.Helper()
	return r.job(r.o.RestoreBackup(context.Background(), nil, run.ID, r.vol.ID, r.vol.ID))
}

func (r *kvRig) count(method string) int {
	n := 0
	for _, c := range r.env.Docker.Calls() {
		if c.Method == method {
			n++
		}
	}
	return n
}

func (r *kvRig) eventually(what string, ok func() bool) {
	r.t.Helper()
	for end := time.Now().Add(20 * time.Second); !ok(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			r.t.Fatal(what)
		}
	}
}

func TestImportedBackupAlwaysStops(t *testing.T) {
	ctx := context.Background()
	r := newKVRig(t)
	modes, err := r.o.BackupModes(ctx, r.vol.ID)
	r.must(err)
	methods, err := r.o.BackupMethods(ctx, r.vol.ID)
	r.must(err)
	if !slices.Equal(modes, []string{"stop"}) || !slices.Equal(methods, []string{"volume"}) {
		t.Errorf("modes %v methods %v", modes, methods)
	}
	for _, mode := range []string{"live", "pause"} {
		if _, err := r.o.BackupNow(ctx, r.vol.ID, "", "", mode); err == nil {
			t.Errorf("%s backup was queued", mode)
		}
		if _, err := r.o.AddBackupSchedule(ctx, r.vol.ID, service.ScheduleSpec{Cron: "@daily", Mode: mode}); err == nil {
			t.Errorf("%s schedule was saved", mode)
		}
	}
	s, err := r.o.AddBackupSchedule(ctx, r.vol.ID, service.ScheduleSpec{Cron: "@daily"})
	r.must(err)
	if s.Mode != "stop" {
		t.Errorf("schedule mode %q", s.Mode)
	}
	if _, err := r.o.UpdateBackupSchedule(ctx, s.ID, service.ScheduleSpec{Cron: "@daily", Mode: "live"}); err == nil {
		t.Error("a schedule was changed to live")
	}

	// a row saved as live still stops
	s.Mode = "live"
	r.must(r.env.Store.BackupSchedules.Update(ctx, s))
	stops, pauses := r.count("Stop"), r.count("Pause")
	r.must(r.o.RunSchedule(ctx, s))
	var runs []service.BackupRun
	r.eventually("no scheduled run", func() bool {
		runs, err = r.o.BackupRuns(ctx, r.vol.ID)
		r.must(err)
		return len(runs) == 1 && runs[0].Status == "done"
	})
	if r.count("Stop") != stops+1 || r.count("Pause") != pauses || r.count("Start") == 0 {
		t.Errorf("stops %d pauses %d", r.count("Stop")-stops, r.count("Pause")-pauses)
	}
	held, err := r.env.Store.OperatedSlots.ListByInstance(ctx, r.m.ID)
	r.must(err)
	for _, want := range []string{held[0].ID, held[0].DBName, `"operator":"tinykv"`, *r.m.OperatorRevisionID} {
		if !strings.Contains(runs[0].SlotMap, want) {
			t.Errorf("slot map %s lacks %s", runs[0].SlotMap, want)
		}
	}
}

func TestImportedRestore(t *testing.T) {
	ctx := context.Background()
	r := newKVRig(t, service.WithReadyWait(2*time.Second, 10*time.Millisecond))
	run := r.backup()
	users := r.kv.Users()
	calls := len(r.kv.Actions())

	if j := r.restore(run); j.State != "done" {
		t.Fatalf("restore = %s %q", j.State, j.Error)
	}
	if !bytes.Equal(r.env.Docker.Untarred, r.archive) {
		t.Error("the data was not put back")
	}
	if !slices.Equal(r.kv.Users(), users) {
		t.Errorf("logins %v, want %v", r.kv.Users(), users)
	}
	after := r.kv.Actions()[calls:]
	restored, grant := slices.Index(after, "restored"), slices.Index(after, "grant_ensure")
	if restored < 0 || grant < restored || slices.Index(after[restored+1:], "restored") >= 0 {
		t.Errorf("actions %v", after)
	}

	// restored says no: the job fails and names the way back, the loop finishes it
	r.kv.Answer("restored", slices.Repeat([]servicetest.KVAnswer{{Code: 1, Stderr: "broken index"}}, 1000)...)
	j := r.restore(run)
	if j.State != "failed" || !strings.Contains(j.Error, "broken index") || !strings.Contains(j.Error, "restore run ") {
		t.Fatalf("restore = %s %q", j.State, j.Error)
	}
	st, err := r.o.TileStatus(ctx, r.inst.ID)
	r.must(err)
	if st.Word != "starting" || len(r.kv.Users()) != 0 {
		t.Errorf("word %q logins %v", st.Word, r.kv.Users())
	}
	r.kv.Reset()
	r.eventually("the logins did not come back", func() bool { return slices.Equal(r.kv.Users(), users) })
}

// A panel that dies after the untar leaves only the row: what it says is owed
// runs at the next start, restored first.
func TestImportedRestoreOwedSurvives(t *testing.T) {
	ctx := context.Background()
	r := newKVRig(t)
	run := r.backup()
	if j := r.job(r.o.StopTile(ctx, r.inst.ID)); j.State != "done" {
		t.Fatalf("stop = %s %q", j.State, j.Error)
	}
	r.backup() // a stopped instance is backed up and stays stopped
	starts := r.count("Start")
	calls := len(r.kv.Actions())
	if j := r.restore(run); j.State != "done" {
		t.Fatalf("restore = %s %q", j.State, j.Error)
	}
	m, err := r.env.Store.OperatedInstances.Get(ctx, r.m.ID)
	r.must(err)
	if r.count("Start") != starts || m.RestoreOwed != store.RestoreOwed || m.ReplayedStart != "" || slices.Contains(r.kv.Actions()[calls:], "restored") {
		t.Fatalf("starts %d owed %v actions %v", r.count("Start")-starts, m.RestoreOwed, r.kv.Actions()[calls:])
	}
	if j := r.job(r.o.StartTile(ctx, r.inst.ID)); j.State != "done" {
		t.Fatalf("start = %s %q", j.State, j.Error)
	}
	r.eventually("restored never ran", func() bool { return len(r.kv.Users()) == 1 })
	after := r.kv.Actions()[calls:]
	if i := slices.Index(after, "restored"); i < 0 || i > slices.Index(after, "grant_ensure") {
		t.Errorf("actions %v", after)
	}
}

func TestImportedRestoreRefusals(t *testing.T) {
	ctx := context.Background()
	r := newKVRig(t)
	run := r.backup()
	held, err := r.env.Store.OperatedSlots.ListByInstance(ctx, r.m.ID)
	r.must(err)
	extra := store.OperatedSlot{ID: uuid.NewString(), InstanceID: r.m.ID, Slot: 2, DBName: "late", CreatedAt: time.Now()}

	refused := func(what, runID, src, dst string) {
		t.Helper()
		stops, tars, untars := r.count("Stop"), r.count("TarVolume"), r.count("UntarVolume")
		before, err := r.o.BackupRuns(ctx, dst)
		r.must(err)
		if _, err := r.o.RestoreBackup(ctx, nil, runID, src, dst); err == nil {
			t.Errorf("%s: restore queued", what)
		}
		after, err := r.o.BackupRuns(ctx, dst)
		r.must(err)
		if r.count("Stop") != stops || r.count("TarVolume") != tars || r.count("UntarVolume") != untars || len(after) != len(before) {
			t.Errorf("%s: something was touched", what)
		}
	}

	r.must(r.env.Store.OperatedSlots.Create(ctx, extra))
	refused("a later slice", run.ID, r.vol.ID, r.vol.ID)
	r.must(r.env.Store.OperatedSlots.DeleteByName(ctx, r.m.ID, "late"))
	r.must(r.env.Store.OperatedSlots.DeleteByName(ctx, r.m.ID, held[0].DBName))
	refused("a free slot", run.ID, r.vol.ID, r.vol.ID)
	other := held[0]
	other.ID = uuid.NewString()
	r.must(r.env.Store.OperatedSlots.Create(ctx, other))
	refused("another slice in the slot", run.ID, r.vol.ID, r.vol.ID)
	r.must(r.env.Store.OperatedSlots.DeleteByName(ctx, r.m.ID, held[0].DBName))
	r.must(r.env.Store.OperatedSlots.Create(ctx, held[0]))

	plain := r.env.Volume(t, "env", r.inst.EnvironmentID, "plain")
	refused("onto a plain volume", run.ID, r.vol.ID, plain)
	bare := run
	bare.SlotMap = ""
	r.must(r.env.Store.BackupRuns.Update(ctx, bare))
	refused("no slot map", run.ID, r.vol.ID, r.vol.ID)
	bare.SlotMap = strings.Replace(run.SlotMap, `"tinykv"`, `"other"`, 1)
	r.must(r.env.Store.BackupRuns.Update(ctx, bare))
	refused("another operator", run.ID, r.vol.ID, r.vol.ID)
	r.must(r.env.Store.BackupRuns.Update(ctx, run))

	// a slice that arrives while the archive downloads is caught after the
	// backup before, with nothing wiped and the engine running
	r.env.Docker.OnTar = func(string) { r.must(r.env.Store.OperatedSlots.Create(ctx, extra)) }
	stops, starts := r.count("Stop"), r.count("Start")
	j := r.restore(run)
	if j.State != "failed" || !strings.Contains(j.Error, "late was made after this backup") {
		t.Fatalf("restore = %s %q", j.State, j.Error)
	}
	// one stop and one start: the backup before
	if r.count("UntarVolume") != 0 || r.count("Stop") != stops+1 || r.count("Start") != starts+1 {
		t.Errorf("untar %d stops %d", r.count("UntarVolume"), r.count("Stop")-stops)
	}
	// a swap that fails leaves the row as it was
	if m, err := r.env.Store.OperatedInstances.Get(ctx, r.m.ID); err != nil || m.RestoreOwed != store.RestoreNone {
		t.Errorf("owed %v after a failed swap, err %v", m.RestoreOwed, err)
	}
}

func TestImportedDropBackup(t *testing.T) {
	ctx := context.Background()
	r := newKVRig(t)
	ps, err := r.env.Store.Provisions.ListByInstance(ctx, r.m.ID)
	r.must(err)
	r.env.Docker.Err = map[string]error{"TarVolume": errors.New("disk full")}
	if err := r.o.DumpBeforeDrop(ctx, ps[0]); err == nil {
		t.Fatal("a failed backup did not stop the drop")
	}
	r.env.Docker.Err = nil
	stops := r.count("Stop")
	// the backup's stop takes the logins with it
	r.env.Docker.OnTar = func(string) {
		r.kv.Restart()
		r.env.Docker.Locked(func() {
			d := r.env.Docker.Details[r.container]
			d.Started = "again"
			r.env.Docker.Details[r.container] = d
		})
	}
	r.must(r.o.DumpBeforeDrop(ctx, ps[0]))
	if r.count("Stop") != stops+1 || len(r.kv.Users()) != 1 {
		t.Errorf("stops %d logins %v", r.count("Stop")-stops, r.kv.Users())
	}
}

// The panel died with the data written and the engine still stopped: boot
// starts it, unless the user had it stopped or a volume is half written.
func TestImportedRestoreStartsAtBoot(t *testing.T) {
	ctx := context.Background()
	r := newKVRig(t)
	cs := r.env.Docker
	r.must(cs.Stop(ctx, r.container))
	r.kv.Restart()
	owed := func(n int) { r.must(r.env.Store.OperatedInstances.SetRestoreOwed(ctx, r.m.ID, n)) }
	// a start is a job, queued before StartOwedRestores returns
	jobs := func() int {
		js, err := r.o.TileJobs(ctx, []string{r.inst.ID}, 100)
		r.must(err)
		return len(js)
	}
	queued := jobs()
	calls := len(r.kv.Actions())

	owed(store.RestoreOwed)
	r.o.StartOwedRestores(ctx)
	half, now := uuid.NewString(), time.Now()
	r.must(r.env.Store.Jobs.Create(ctx, store.Job{
		ID: half, Kind: "restore", State: "failed", LockSet: store.StringList{"volume:" + r.vol.ID},
		Payload: `{"half_written":true}`, CreatedAt: now, FinishedAt: &now,
	}))
	owed(store.RestoreOwedStart)
	r.o.StartOwedRestores(ctx)
	if jobs() != queued {
		t.Fatal("started one the user had stopped, or a half written one")
	}
	r.must(r.env.Store.Jobs.Delete(ctx, half))

	r.o.StartOwedRestores(ctx)
	r.eventually("the logins did not come back", func() bool { return len(r.kv.Users()) == 1 })
	after := r.kv.Actions()[calls:]
	if i := slices.Index(after, "restored"); i < 0 || i > slices.Index(after, "grant_ensure") {
		t.Errorf("actions %v", after)
	}
}

// The panel dies in the middle of an archive: boot starts the engine again,
// without "restored", unless a person stopped it since.
func TestImportedBackupCrashStartsAtBoot(t *testing.T) {
	ctx := context.Background()
	r := newKVRig(t)
	owed := func() int {
		m, err := r.env.Store.OperatedInstances.Get(ctx, r.m.ID)
		r.must(err)
		return m.RestoreOwed
	}
	set := func(n int) { r.must(r.env.Store.OperatedInstances.SetRestoreOwed(ctx, r.m.ID, n)) }
	during := -1
	r.env.Docker.OnTar = func(string) { during = owed() }
	queued := func() int {
		js, err := r.o.TileJobs(ctx, []string{r.inst.ID}, 100)
		r.must(err)
		return len(js)
	}

	// running: marked while stopped, cleared once started
	r.backup()
	if during != store.BackupOwedStart || owed() != store.RestoreNone {
		t.Fatalf("during %d after %d", during, owed())
	}
	// what a panel that died there leaves: the mark and a stopped container
	cs := r.env.Docker
	r.must(cs.Stop(ctx, r.container))
	r.kv.Restart()
	set(during)
	calls, n := len(r.kv.Actions()), queued()
	r.o.StartOwedRestores(ctx)
	if queued() != n+1 {
		t.Fatalf("no start queued")
	}
	r.eventually("the logins did not come back", func() bool { return len(r.kv.Users()) == 1 })
	if slices.Contains(r.kv.Actions()[calls:], "restored") || owed() != store.RestoreNone {
		t.Errorf("actions %v owed %d", r.kv.Actions()[calls:], owed())
	}

	// a half written volume stays stopped
	now := time.Now()
	half := uuid.NewString()
	r.must(r.env.Store.Jobs.Create(ctx, store.Job{
		ID: half, Kind: "restore", State: "failed", LockSet: store.StringList{"volume:" + r.vol.ID},
		Payload: `{"half_written":true}`, CreatedAt: now, FinishedAt: &now,
	}))
	set(store.BackupOwedStart)
	n = queued()
	r.o.StartOwedRestores(ctx)
	if queued() != n {
		t.Error("started a half written one")
	}
	r.must(r.env.Store.Jobs.Delete(ctx, half))

	// a person's stop forgets the mark, and keeps an owed restored
	for was, want := range map[int]int{store.BackupOwedStart: store.RestoreNone, store.RestoreOwedStart: store.RestoreOwed} {
		set(was)
		j, err := r.o.StopTile(ctx, r.inst.ID)
		r.must(err)
		deployed(t, r.o, j)
		if owed() != want {
			t.Errorf("after a stop of %d: %d, want %d", was, owed(), want)
		}
	}
}

// A stopped instance is backed up without a mark, and a stronger intent stays.
func TestImportedBackupMarkKeepsTheStronger(t *testing.T) {
	ctx := context.Background()
	r := newKVRig(t)
	m, err := r.env.Store.OperatedInstances.Get(ctx, r.m.ID)
	r.must(err)
	it, err := r.env.Store.Tiles.Get(ctx, m.TileID)
	r.must(err)
	for was, want := range map[int][2]int{ // during, after
		store.RestoreNone:      {store.BackupOwedStart, store.RestoreNone},
		store.RestoreOwed:      {store.RestoreOwedStart, store.RestoreOwed},
		store.RestoreOwedStart: {store.RestoreOwedStart, store.RestoreOwedStart},
		store.BackupOwedStart:  {store.BackupOwedStart, store.RestoreNone},
	} {
		owed := func() int {
			m, err := r.env.Store.OperatedInstances.Get(ctx, r.m.ID)
			r.must(err)
			return m.RestoreOwed
		}
		r.must(r.env.Store.OperatedInstances.SetRestoreOwed(ctx, r.m.ID, was))
		started, err := r.o.MarkStopping(ctx, r.m.ID, it)
		r.must(err)
		during := owed()
		started()
		if during != want[0] || owed() != want[1] {
			t.Errorf("from %d: during %d after %d, want %v", was, during, owed(), want)
		}
	}

	r.must(r.env.Store.OperatedInstances.SetRestoreOwed(ctx, r.m.ID, store.RestoreNone))
	r.must(r.env.Docker.Stop(ctx, r.container))
	r.env.Docker.Locked(func() {
		for i := range r.env.Docker.Containers {
			r.env.Docker.Containers[i].State = "exited"
		}
	})
	during := -1
	r.env.Docker.OnTar = func(string) {
		m, err := r.env.Store.OperatedInstances.Get(ctx, r.m.ID)
		r.must(err)
		during = m.RestoreOwed
	}
	r.backup()
	if during != store.RestoreNone {
		t.Errorf("a stopped instance was marked %d", during)
	}
}

// A normal shutdown or upgrade cancels the backup job; the engine is started
// again before the panel exits.
func TestImportedBackupShutdownStartsTheEngine(t *testing.T) {
	ctx := context.Background()
	r := newKVRig(t)
	starts := r.count("Start")
	closed := make(chan error, 1)
	r.env.Docker.OnTar = func(string) {
		go func() { closed <- r.o.Close() }()
		time.Sleep(200 * time.Millisecond) // Close shows nothing to wait on
	}
	_, err := r.o.BackupNow(ctx, r.vol.ID, "", "", "")
	r.must(err)
	select {
	case err := <-closed:
		r.must(err)
	case <-time.After(30 * time.Second):
		t.Fatal("close did not end")
	}
	m, err := r.env.Store.OperatedInstances.Get(ctx, r.m.ID)
	r.must(err)
	if r.count("Start") != starts+1 || m.RestoreOwed != store.RestoreNone {
		t.Errorf("starts %d owed %d", r.count("Start")-starts, m.RestoreOwed)
	}
}

// An imported engine with two volumes is stopped once for the drop's backups:
// both archives are taken while it is stopped, and it starts once after them.
func TestImportedDropBackupStopsOnce(t *testing.T) {
	ctx := context.Background()
	r := newKVRig(t)
	ps, err := r.env.Store.Provisions.ListByInstance(ctx, r.m.ID)
	r.must(err)
	r.must(r.env.Store.Volumes.Create(ctx, store.Volume{
		ID: uuid.NewString(), ScopeKind: "env", ScopeID: r.inst.EnvironmentID, InstanceID: &r.m.ID,
		Slug: "data2", Name: "data2", CreatedAt: time.Now(),
	}))
	// the engine and archive calls of one drop backup, in order
	seq := func(from int) []string {
		var out []string
		for _, c := range r.env.Docker.Calls()[from:] {
			if c.Method == "Stop" || c.Method == "Start" || c.Method == "TarVolume" {
				out = append(out, c.Method)
			}
		}
		return out
	}
	want := []string{"Stop", "TarVolume", "TarVolume", "Start"}

	from := len(r.env.Docker.Calls())
	r.must(r.o.DumpBeforeDrop(ctx, ps[0]))
	if got := seq(from); !slices.Equal(got, want) {
		t.Fatalf("calls %v, want %v", got, want)
	}

	// the second archive fails: the engine still starts
	from = len(r.env.Docker.Calls())
	tars := 0
	r.env.Docker.OnTar = func(string) {
		if tars++; tars == 2 {
			r.env.Docker.Locked(func() { r.env.Docker.Err = map[string]error{"TarVolume": errors.New("disk full")} })
		}
	}
	err = r.o.DumpBeforeDrop(ctx, ps[0])
	r.env.Docker.OnTar = nil
	r.env.Docker.Locked(func() { r.env.Docker.Err = nil })
	if err == nil {
		t.Fatal("a failed archive did not stop the drop")
	}
	if got := seq(from); !slices.Equal(got, want) {
		t.Fatalf("calls after a failed archive %v, want %v", got, want)
	}

	// a stopped engine stays stopped: archives only
	r.must(r.env.Docker.Stop(ctx, r.container))
	from = len(r.env.Docker.Calls())
	r.must(r.o.DumpBeforeDrop(ctx, ps[0]))
	if got := seq(from); !slices.Equal(got, []string{"TarVolume", "TarVolume"}) {
		t.Fatalf("calls with the engine stopped %v", got)
	}
}

// The panel dies in a restore just after it stops the engine: the row must
// already say a start is owed, so boot starts it.
func TestImportedRestoreStopKeepsStartOwed(t *testing.T) {
	ctx := context.Background()
	r := newKVRig(t)
	run := r.backup()
	owed := func() int {
		m, err := r.env.Store.OperatedInstances.Get(ctx, r.m.ID)
		r.must(err)
		return m.RestoreOwed
	}
	// the pre-restore backup's archive is the last thing before the restore's stop
	r.env.Docker.OnTar = func(string) {
		r.env.Docker.Locked(func() { r.env.Docker.Err = map[string]error{"Stop": errors.New("daemon busy")} })
	}
	j := r.restore(run)
	r.env.Docker.OnTar = nil
	r.env.Docker.Locked(func() { r.env.Docker.Err = nil })
	if j.State != "failed" || r.count("UntarVolume") != 0 {
		t.Fatalf("restore = %s %q, untar %d", j.State, j.Error, r.count("UntarVolume"))
	}
	if owed() != store.BackupOwedStart {
		t.Fatalf("owed %d, want %d: the engine was stopped and no start is owed", owed(), store.BackupOwedStart)
	}
}

// Boot only queues the start: the mark stays until a start has run, so a start
// that fails leaves it for the next boot; a good start clears it.
func TestImportedStartOwedClearsOnlyAfterStart(t *testing.T) {
	ctx := context.Background()
	r := newKVRig(t)
	owed := func() int {
		m, err := r.env.Store.OperatedInstances.Get(ctx, r.m.ID)
		r.must(err)
		return m.RestoreOwed
	}
	set := func(n int) { r.must(r.env.Store.OperatedInstances.SetRestoreOwed(ctx, r.m.ID, n)) }
	jobs := func() (int, bool) {
		js, err := r.o.TileJobs(ctx, []string{r.inst.ID}, 100)
		r.must(err)
		for _, j := range js {
			if j.FinishedAt == nil {
				return len(js), false
			}
		}
		return len(js), true
	}
	r.must(r.env.Docker.Stop(ctx, r.container))
	set(store.BackupOwedStart)

	// boot queues the start; it fails
	queued, _ := jobs()
	r.env.Docker.Locked(func() { r.env.Docker.Err = map[string]error{"Start": errors.New("daemon down")} })
	r.o.StartOwedRestores(ctx)
	r.eventually("the start job did not finish", func() bool {
		n, done := jobs()
		return n > queued && done
	})
	if owed() != store.BackupOwedStart {
		t.Fatalf("a failed start cleared the mark: %d", owed())
	}

	// a good start clears it
	r.env.Docker.Locked(func() { r.env.Docker.Err = nil })
	if j := r.job(r.o.StartTile(ctx, r.inst.ID)); j.State != "done" {
		t.Fatalf("start = %s %q", j.State, j.Error)
	}
	if owed() != store.RestoreNone {
		t.Fatalf("owed %d after a good start", owed())
	}

	// a restored action still owed stays owed
	j, err := r.o.StopTile(ctx, r.inst.ID)
	r.must(err)
	deployed(t, r.o, j)
	set(store.RestoreOwedStart)
	if j := r.job(r.o.StartTile(ctx, r.inst.ID)); j.State != "done" {
		t.Fatalf("start = %s %q", j.State, j.Error)
	}
	if owed() != store.RestoreOwed {
		t.Fatalf("owed %d after a good start, want %d", owed(), store.RestoreOwed)
	}
}

// A backup of another revision of the operator is refused, even when both slot
// maps are empty: a newer revision may lay the volume out another way.
func TestImportedRestoreRefusesOtherRevision(t *testing.T) {
	ctx := context.Background()
	r := newKVRig(t)
	run := r.backup()
	held, err := r.env.Store.OperatedSlots.ListByInstance(ctx, r.m.ID)
	r.must(err)
	rev := *r.m.OperatorRevisionID
	refusal := func(bad service.BackupRun) string {
		t.Helper()
		r.must(r.env.Store.BackupRuns.Update(ctx, bad))
		untars := r.count("UntarVolume")
		j, err := r.o.RestoreBackup(ctx, nil, bad.ID, r.vol.ID, r.vol.ID)
		if err != nil {
			return err.Error()
		}
		j = r.job(j, nil)
		if r.count("UntarVolume") != untars {
			t.Errorf("the data was written")
		}
		return j.Error
	}

	other := strings.Replace(run.SlotMap, rev, "other-revision", 1)
	bad := run
	bad.SlotMap = other
	if msg := refusal(bad); !strings.Contains(msg, "another revision of tinykv") {
		t.Fatalf("restore = %q", msg)
	}

	// the slots are gone from both: the empty maps match, the revision does not
	r.must(r.env.Store.OperatedSlots.DeleteByName(ctx, r.m.ID, held[0].DBName))
	bad.SlotMap = `{"operator":"tinykv","revision_id":"other-revision","slots":[]}`
	msg := refusal(bad)
	r.must(r.env.Store.OperatedSlots.Create(ctx, held[0]))
	if !strings.Contains(msg, "another revision of tinykv") {
		t.Fatalf("empty slot maps: restore = %q", msg)
	}
	r.must(r.env.Store.BackupRuns.Update(ctx, run))
}
