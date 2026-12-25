package service

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/backup"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// ended waits until the job is neither queued nor running (w.wait does not
// count superseded as an end).
func (w *world) ended(t *testing.T, id string) Job {
	t.Helper()
	for range 3000 {
		j, err := w.orch.GetJob(context.Background(), id)
		must(t, err)
		if j.State != job.Queued && j.State != job.Running {
			return j
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("job %s never ended", id)
	return Job{}
}

// ahead is a live backup of v that holds the queue until release is called.
func (w *world) ahead(t *testing.T, v store.Volume) (release func()) {
	t.Helper()
	gate := make(chan struct{})
	var once sync.Once
	w.fake.OnTar = func(string) { once.Do(func() { <-gate }) }
	j, err := w.orch.BackupNow(context.Background(), v.ID, "", "", backup.Live)
	must(t, err)
	return func() {
		close(gate)
		w.ended(t, j.ID)
	}
}

func (w *world) calls(method string) int {
	n := 0
	for _, c := range w.fake.Calls() {
		if c.Method == method {
			n++
		}
	}
	return n
}

func TestRestoreRequeueDoesNotReplaceANewerRestore(t *testing.T) {
	t.Parallel()
	w, _, a, _, run := restoreWorld(t)
	ctx := context.Background()
	gone := w.tile(t, "gone", false)
	w.mounted(t, gone, a)
	release := w.ahead(t, a)
	older, err := w.orch.RestoreBackup(ctx, nil, run.ID, a.ID, a.ID)
	must(t, err)
	w.mounted(t, gone)
	worker := w.tile(t, "worker", true)
	w.mounted(t, worker, a)
	w.fake.Locked(func() { w.fake.StopExits["c-worker"] = true })
	newer, err := w.orch.RestoreBackup(ctx, nil, run.ID, a.ID, a.ID)
	must(t, err)
	release()
	if got := w.ended(t, newer.ID); got.State != job.Done {
		t.Errorf("newer restore = %s %s, want done", got.State, got.Error)
	}
	if got := w.ended(t, older.ID); got.State != job.Superseded {
		t.Errorf("older restore = %s %s, want superseded", got.State, got.Error)
	}
	if n := len(w.restoreJobs(t)); n != 2 {
		t.Errorf("restore jobs = %d, want 2", n)
	}
}

// A tile that gets the volume while the restore unpacks must not start.
func TestDeployRefusedWhileItsVolumeIsRestored(t *testing.T) {
	t.Parallel()
	w, _, a, _, run := restoreWorld(t)
	ctx := context.Background()
	in, gate := make(chan struct{}), make(chan struct{})
	w.fake.OnUntar = func(string) {
		close(in)
		<-gate
	}
	first, err := w.orch.RestoreBackup(ctx, nil, run.ID, a.ID, a.ID)
	must(t, err)
	<-in
	late := w.tile(t, "late", false)
	w.mounted(t, late, a)
	d, err := w.orch.deployNoted(ctx, late.ID, "")
	must(t, err)
	got := w.ended(t, d.ID)
	close(gate)
	w.ended(t, first.ID)
	if got.State != job.Failed || got.Error != "a is being restored. Deploy again when it is done." {
		t.Errorf("deploy = %s %q", got.State, got.Error)
	}
}

// runContainer is a run of tl's that outlived the panel and mounts v.
func (w *world) runContainer(tl Tile, v store.Volume) {
	w.fake.Locked(func() {
		w.fake.Containers = append(w.fake.Containers, docker.Container{
			ID: "c-run", State: "running",
			Labels: map[string]string{tile.LabelTile: tl.ID, tile.LabelRole: "run"},
		})
		w.fake.Details["c-run"] = docker.Detail{Mounts: []string{v.Name + " -> /data"}}
	})
}

func TestRestoreRefusesALeftOverRun(t *testing.T) {
	t.Parallel()
	for name, mounts := range map[string]bool{"of a mounter": true, "of a tile that dropped the mount": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w, api, a, _, run := restoreWorld(t)
			app := api
			if !mounts {
				app = w.tile(t, "cron", false)
			}
			w.runContainer(app, a)
			first, err := w.orch.RestoreBackup(context.Background(), nil, run.ID, a.ID, a.ID)
			must(t, err)
			got := w.ended(t, first.ID)
			if got.State == job.Superseded {
				js := w.restoreJobs(t)
				got = w.ended(t, js[len(js)-1].ID)
			}
			want := "A run of " + app.Slug + " still uses a. Stop it, then restore again."
			if got.State != job.Failed || got.Error != want {
				t.Errorf("restore = %s %q, want failed %q", got.State, got.Error, want)
			}
			if w.calls("Stop") != 0 || w.calls("UntarVolume") != 0 {
				t.Errorf("touched: %d stops, %d unpacks", w.calls("Stop"), w.calls("UntarVolume"))
			}
		})
	}
}

// A backup helper mounts the volume too and has no tile: it does not count.
func TestRestoreIgnoresABackupHelper(t *testing.T) {
	t.Parallel()
	w, _, a, _, run := restoreWorld(t)
	w.fake.Containers = append(w.fake.Containers, docker.Container{
		ID: "c-helper", State: "running", Labels: map[string]string{"stackr.system": "volume-tool"},
	})
	w.fake.Details["c-helper"] = docker.Detail{Mounts: []string{a.Name + " -> /data"}}
	first, err := w.orch.RestoreBackup(context.Background(), nil, run.ID, a.ID, a.ID)
	must(t, err)
	if got := w.ended(t, first.ID); got.State != job.Done {
		t.Errorf("restore = %s %s", got.State, got.Error)
	}
}

const unlockedStop = "The apps or backup mode of a changed while this waited, so nothing was touched. Run it again."

func TestLiveScheduleTurnedToStopWhileQueuedStopsNothing(t *testing.T) {
	t.Parallel()
	w, _, a, _, run := restoreWorld(t)
	ctx := context.Background()
	s := store.BackupSchedule{
		ID: uuid.NewString(), VolumeID: a.ID, DestID: &run.DestID,
		Cron: "0 3 * * *", Mode: backup.Live, Keep: 1, CreatedAt: time.Now(),
	}
	must(t, w.st.BackupSchedules.Create(ctx, s))
	release := w.ahead(t, a)
	must(t, w.orch.queueScheduled(ctx, s, true))
	js, err := w.orch.jobRows.List(ctx)
	must(t, err)
	i := slices.IndexFunc(js, func(j store.Job) bool { return strings.Contains(j.Payload, s.ID) })
	if i < 0 {
		t.Fatalf("no scheduled job in %+v", js)
	}
	s.Mode = backup.Stop
	must(t, w.st.BackupSchedules.Update(ctx, s))
	release()
	if got := w.ended(t, js[i].ID); got.State != job.Failed || got.Error != unlockedStop {
		t.Errorf("backup = %s %q", got.State, got.Error)
	}
	if n := w.calls("Stop"); n != 0 {
		t.Errorf("stops = %d, want none", n)
	}
}

func TestStopBackupWithAMounterAddedWhileQueuedStopsNothing(t *testing.T) {
	t.Parallel()
	w, _, a, _, _ := restoreWorld(t)
	release := w.ahead(t, a)
	j, err := w.orch.BackupNow(context.Background(), a.ID, "", "", backup.Stop)
	must(t, err)
	worker := w.tile(t, "worker", true)
	w.mounted(t, worker, a)
	w.fake.Locked(func() { w.fake.StopExits["c-worker"] = true })
	release()
	if got := w.ended(t, j.ID); got.State != job.Failed || got.Error != unlockedStop {
		t.Errorf("backup = %s %q", got.State, got.Error)
	}
	if n := w.calls("Stop"); n != 0 {
		t.Errorf("stops = %d, want none", n)
	}
}

// A dump restore that cannot be queued stops the deploys that follow it.
func TestDumpRestoreNotQueuedQueuesNoLaterDeploy(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	pg, _, v := w.pg(t, "pg")
	w.dumpOf(t, v)
	app := w.tile(t, "app", false)
	_, err := w.st.DB().ExecContext(ctx, `CREATE TRIGGER no_restore BEFORE INSERT ON jobs WHEN NEW.kind = 'restore' BEGIN SELECT RAISE(ABORT, 'no'); END`)
	must(t, err)
	_, notes, err := w.orch.restoreThenDeploy(ctx, w.env, []Tile{app, pg})
	if err == nil {
		t.Error("a restore that was not queued passed silently")
	}
	if ds := queuedOf(t, w, kindDeploy, pg.ID); len(ds) != 1 {
		t.Errorf("instance deploys = %d, want 1 (the dump follows it)", len(ds))
	}
	if ds := queuedOf(t, w, kindDeploy, app.ID); len(ds) != 0 {
		t.Errorf("deploys queued after a failed restore: %d", len(ds))
	}
	if slices.ContainsFunc(notes, func(n string) bool { return strings.Contains(n, "is not deployed") }) {
		t.Errorf("notes = %v", notes)
	}
	ps, err := w.orch.Problems(ctx)
	must(t, err)
	if !slices.ContainsFunc(ps, func(p Problem) bool {
		return p.Key == "rebuildfailed."+w.env && strings.Contains(p.Message, "Not started in "+w.orch.scopePath(ctx, ScopeEnv, w.env)+": app.")
	}) {
		t.Errorf("problems = %+v", ps)
	}
}
