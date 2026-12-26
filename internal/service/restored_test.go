package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/installspec"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/move"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/backup"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// The panel-backup job and run that wrote the restored archive finish done
// with a note on the first boot after a restore; other running jobs are
// left for the runner, and with no marker nothing is touched.
func TestSettleRestoredPanelBackup(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	running := func(kind jobs.Kind) store.Job {
		j := store.Job{ID: uuid.NewString(), Kind: string(kind), State: job.Running, LockSet: store.StringList{"panel"}, Payload: "{}", CreatedAt: time.Now()}
		must(t, w.st.Jobs.Create(ctx, j))
		return j
	}
	local, err := w.orch.localDest(ctx)
	must(t, err)
	pb, other := running(kindPanelBackup), running(kindDeploy)
	run, err := w.orch.backups.Start(ctx, backup.KindPanel, nil, nil, local.ID, "manual")
	must(t, err)

	w.orch.settleRestored(ctx) // no marker
	if _, ok, _ := w.st.Settings.Get(ctx, keyPruneHold); ok {
		t.Fatal("no marker: prune hold set")
	}
	if j, _ := w.st.Jobs.Get(ctx, pb.ID); j.State != job.Running {
		t.Fatalf("no marker: panel backup job is %s", j.State)
	}
	must(t, os.WriteFile(filepath.Join(w.orch.cfg.DataDir, installspec.RestoredMarker), []byte("4096\nstackr/_panel/i1/manual/a.age\n"), 0o600))
	w.orch.settleRestored(ctx)
	if _, ok, _ := w.st.Settings.Get(ctx, keyPruneHold); !ok {
		t.Error("restore did not hold pruning")
	}
	if j, _ := w.st.Jobs.Get(ctx, pb.ID); j.State != job.Done || j.Error != restoredNote {
		t.Errorf("panel backup job = %s %q", j.State, j.Error)
	}
	if j, _ := w.st.Jobs.Get(ctx, other.ID); j.State != job.Running {
		t.Errorf("deploy job = %s, want it left running for the runner", j.State)
	}
	if r, _ := w.orch.backups.GetRun(ctx, run.ID); r.Status != backup.Done || r.Error != restoredNote ||
		r.SizeBytes != 4096 || r.ObjectKey != "stackr/_panel/i1/manual/a.age" {
		t.Errorf("panel run = %s %q %d %q", r.Status, r.Error, r.SizeBytes, r.ObjectKey)
	}
}

// A backup run a restart left running fails at boot; a finished one stays.
func TestBackupRunsInterrupted(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	local, err := w.orch.localDest(ctx)
	must(t, err)
	open, err := w.orch.backups.Start(ctx, backup.KindPanel, nil, nil, local.ID, "manual")
	must(t, err)
	shut, err := w.orch.backups.Start(ctx, backup.KindPanel, nil, nil, local.ID, "manual")
	must(t, err)
	_, err = w.orch.backups.Finish(ctx, shut, "k", 1, nil)
	must(t, err)
	_, err = w.orch.backups.Interrupted(ctx)
	must(t, err)
	if r, _ := w.orch.backups.GetRun(ctx, open.ID); r.Status != backup.Failed || r.FinishedAt == nil {
		t.Errorf("left-running run = %s", r.Status)
	}
	if r, _ := w.orch.backups.GetRun(ctx, shut.ID); r.Status != backup.Done {
		t.Errorf("finished run = %s", r.Status)
	}
}

// The first boot after a restore deploys the controller's tiles that ran and
// lost their containers, once: a running one, a stopped one, a never
// deployed one and a worker's are left alone.
func TestRedeployAfterRestore(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	done := func(tl Tile, kind jobs.Kind, at time.Time) {
		t.Helper()
		must(t, w.st.Jobs.Create(ctx, store.Job{
			ID: uuid.NewString(), Kind: string(kind), State: job.Done, LockSet: store.StringList{tl.ID},
			Payload: "{}", CreatedAt: at,
		}))
	}
	old := time.Now().Add(-time.Hour)
	lost := w.tile(t, "lost", false)
	done(lost, kindDeploy, old)
	stopped := w.tile(t, "stopped", false)
	done(stopped, kindDeploy, old)
	done(stopped, kindStop, old.Add(time.Minute))
	never := w.tile(t, "never", false)
	up := w.tile(t, "up", true)
	done(up, kindDeploy, old)

	must(t, w.st.Nodes.Create(ctx, store.Node{
		ID: "w1", Name: "w1", Slug: "w1", Role: node.Worker, Tags: "[]", RangeCIDR: "10.230.0.0/16",
		Status: node.StatusOnline, CreatedAt: time.Now(),
	}))
	far := uuid.NewString()
	must(t, w.st.Environments.Create(ctx, store.Environment{
		NodeID: "w1", ID: far, StackID: w.stack, Name: "far", Slug: "far", Type: "static",
		Settings: "{}", Network: "f", FromKind: "branch", FromBranch: "main", CreatedAt: time.Now(),
	}))
	remote, err := w.orch.CreateTile(ctx, Tile{
		StackID: w.stack, EnvironmentID: far, Name: "remote", Kind: "image", ImageRef: "nginx:1", ContainerPort: 80,
	})
	must(t, err)
	done(remote, kindDeploy, old)

	marker := filepath.Join(w.orch.cfg.DataDir, installspec.RestoredMarker)
	must(t, os.WriteFile(marker, nil, 0o600))
	w.orch.redeployRestored(ctx)
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("marker still there: %v", err)
	}
	deploys := func(tl Tile) int {
		js, err := w.orch.TileJobs(ctx, []string{tl.ID}, 10)
		must(t, err)
		n := 0
		for _, j := range js {
			if j.Kind == string(kindDeploy) && j.CreatedAt.After(old.Add(time.Minute)) {
				n++
			}
		}
		return n
	}
	if n := deploys(lost); n != 1 {
		t.Errorf("lost tile: %d new deploys, want 1", n)
	}
	for _, tl := range []Tile{stopped, never, up, remote} {
		if n := deploys(tl); n != 0 {
			t.Errorf("%s: %d new deploys, want 0", tl.Slug, n)
		}
	}
	w.orch.redeployRestored(ctx) // no marker: nothing more
	if n := deploys(lost); n != 1 {
		t.Errorf("second boot: %d deploys of the lost tile, want 1", n)
	}
}

// After a restore the lost volumes come back before their apps start: the
// tar restore is queued first and holds the tiles, the operated instance
// deploys before its dump is loaded, and the app's deploy waits behind both.
// A volume with no backup starts empty and says so; one that kept its data
// is left alone.
func TestRestoreVolumesBeforeDeploy(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	old := time.Now().Add(-time.Hour)
	ran := func(tl Tile) {
		t.Helper()
		must(t, w.st.Jobs.Create(ctx, store.Job{
			ID: uuid.NewString(), Kind: string(kindDeploy), State: job.Done, LockSet: store.StringList{tl.ID},
			Payload: "{}", CreatedAt: old,
		}))
	}
	app := w.tile(t, "app", false)
	ran(app)
	pg := store.Tile{
		ID: uuid.NewString(), StackID: w.stack, EnvironmentID: w.env, Name: "pg", Slug: "pg", Kind: tile.Operated,
		EnvJSON: "{}", BuildArgs: "{}", Replicas: 1, UpdatePolicy: "manual", CreatedAt: old, UpdatedAt: old,
	}
	must(t, w.st.Tiles.Create(ctx, pg))
	ran(pg)
	must(t, w.st.OperatedInstances.Create(ctx, store.OperatedInstance{ID: "mi", TileID: pg.ID, Engine: "postgres", CreatedAt: old}))
	must(t, w.st.BackupDests.Create(ctx, store.BackupDest{ID: "d", Kind: "s3", Name: "d", Endpoint: "e", Bucket: "b", AccessKey: "a", SecretKey: "s", CreatedAt: old}))
	mi := "mi"
	vol := func(slug string, inst *string, key string) store.Volume {
		t.Helper()
		v := store.Volume{ID: "v-" + slug, ScopeKind: "env", ScopeID: w.env, InstanceID: inst, Slug: slug, Name: "stackr-vol-" + slug, CreatedAt: old}
		must(t, w.st.Volumes.Create(ctx, v))
		if key != "" {
			must(t, w.st.BackupRuns.Create(ctx, store.BackupRun{ID: "r-" + slug, Kind: "volume", VolumeID: &v.ID, DestID: "d", Status: backup.Done, ObjectKey: key, CreatedAt: old}))
		}
		return v
	}
	vol("data", nil, "data.tar.gz.age")
	// a later pre-restore run is the empty volume a restore took: never picked
	vd := "v-data"
	must(t, w.st.BackupRuns.Create(ctx, store.BackupRun{ID: "r-pre", Kind: "volume", VolumeID: &vd, DestID: "d", Status: backup.Done, Trigger: backup.PreRestore, ObjectKey: "pre.tar.gz.age", CreatedAt: old.Add(time.Minute)}))
	vol("db", &mi, "db.sql.gz.age")
	vol("cache", nil, "")
	vol("kept", nil, "kept.tar.gz.age")
	w.fake.Volumes = append(w.fake.Volumes, docker.VolumeInfo{Name: "stackr-vol-kept", SizeBytes: 10})

	marker := filepath.Join(w.orch.cfg.DataDir, installspec.RestoredMarker)
	must(t, os.WriteFile(marker, nil, 0o600))
	w.orch.redeployRestored(ctx)

	js, err := w.st.Jobs.ListByState(ctx)
	must(t, err)
	slices.Reverse(js) // oldest first
	at := func(kind jobs.Kind, payload string) int {
		return slices.IndexFunc(js, func(j store.Job) bool {
			return j.Kind == string(kind) && j.CreatedAt.After(old) && strings.Contains(j.Payload, payload)
		})
	}
	data, db, kept := at(kindRestore, "v-data"), at(kindRestore, "v-db"), at(kindRestore, "v-kept")
	dpg, dapp := at(kindDeploy, pg.ID), at(kindDeploy, app.ID)
	switch {
	case data < 0 || db < 0 || dpg < 0 || dapp < 0:
		t.Fatalf("restore data %d, restore db %d, deploy pg %d, deploy app %d among %d jobs", data, db, dpg, dapp, len(js))
	case kept >= 0:
		t.Errorf("the volume that kept its data was restored")
	case at(kindRestore, "v-cache") >= 0:
		t.Errorf("a volume with no backup was restored")
	case data > dpg || dpg > db || db > dapp:
		t.Errorf("order: restore data %d, deploy pg %d, restore db %d, deploy app %d", data, dpg, db, dapp)
	case !strings.Contains(js[data].Payload, `"r-data"`):
		t.Errorf("data restores %s, want run r-data", js[data].Payload)
	case !slices.Contains(js[data].LockSet, app.ID) || !slices.Contains(js[db].LockSet, app.ID):
		t.Errorf("restores lock %v and %v, not the app %s", js[data].LockSet, js[db].LockSet, app.ID)
	}
	var p tileJob
	must(t, json.Unmarshal([]byte(js[dapp].Payload), &p))
	if !strings.Contains(p.Note, "no backup for cache; it starts empty") || !strings.Contains(p.Note, "kept holds data") {
		t.Errorf("deploy note = %q", p.Note)
	}
	evs, err := w.orch.SecurityLog(ctx, SecurityFilter{Action: auditEnvRestore, TargetID: w.env})
	must(t, err)
	if len(evs) != 1 || !strings.Contains(evs[0].Detail, "no backup for cache; it starts empty") {
		t.Errorf("security log = %+v", evs)
	}
}

// lostVolume is an env volume with one finished backup and no Docker volume.
func lostVolume(t *testing.T, w *world) store.Volume {
	t.Helper()
	ctx := context.Background()
	old := time.Now().Add(-time.Hour)
	v := store.Volume{ID: "v-data", ScopeKind: "env", ScopeID: w.env, Slug: "data", Name: "stackr-vol-data", CreatedAt: old}
	must(t, w.st.Volumes.Create(ctx, v))
	must(t, w.st.BackupDests.Create(ctx, store.BackupDest{ID: "d", Kind: "s3", Name: "d", Endpoint: "e", Bucket: "b", AccessKey: "a", SecretKey: "s", CreatedAt: old}))
	must(t, w.st.BackupRuns.Create(ctx, store.BackupRun{ID: "r-data", Kind: "volume", VolumeID: &v.ID, DestID: "d", Status: backup.Done, ObjectKey: "data.tar.gz.age", CreatedAt: old}))
	return v
}

// queuedOf lists the jobs of kind whose payload names id.
func queuedOf(t *testing.T, w *world, kind jobs.Kind, id string) []store.Job {
	t.Helper()
	js, err := w.st.Jobs.ListByState(context.Background())
	must(t, err)
	var out []store.Job
	for _, j := range js {
		if j.Kind == string(kind) && strings.Contains(j.Payload, id) {
			out = append(out, j)
		}
	}
	return out
}

// A restore that failed keeps its app from starting on the empty volume. The
// problem says so, a deploy by hand still runs, and a run again of the refused
// deploy is refused again.
func TestRestoreFailedKeepsAppStopped(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	app := w.tile(t, "app", false)
	lostVolume(t, w)
	_, _, err := w.orch.restoreThenDeploy(ctx, w.env, []Tile{app})
	must(t, err)
	rs := queuedOf(t, w, kindRestore, "v-data")
	ds := queuedOf(t, w, kindDeploy, app.ID)
	if len(rs) != 1 || len(ds) != 1 {
		t.Fatalf("restores %d, deploys %d; want 1 and 1", len(rs), len(ds))
	}
	// the archive is gone when the restore runs: it fails
	rs[0].State = job.Failed
	must(t, w.st.Jobs.Update(ctx, rs[0]))
	err = w.orch.handlers()[kindDeploy](ctx, &jobs.Run{Job: ds[0], Log: io.Discard})
	if err == nil || !strings.Contains(err.Error(), "data") {
		t.Fatalf("deploy after a failed restore: %v", err)
	}
	for _, c := range w.fake.Calls() {
		if c.Method == "Create" {
			t.Fatalf("a container was created: %+v", c)
		}
	}
	ps, err := w.orch.Problems(ctx)
	must(t, err)
	if !slices.ContainsFunc(ps, func(p Problem) bool {
		return p.Key == "rebuildfailed."+w.env && strings.Contains(p.Message, "app in "+w.orch.scopePath(ctx, ScopeEnv, w.env)+" was not started") && strings.Contains(p.Message, "data")
	}) {
		t.Errorf("problems = %+v", ps)
	}
	evs, err := w.orch.SecurityLog(ctx, SecurityFilter{Action: auditEnvRestoreFailed, TargetID: w.env})
	must(t, err)
	if !slices.ContainsFunc(evs, func(e SecurityEvent) bool { return strings.Contains(e.Detail, "restore failed") }) {
		t.Errorf("security log = %+v", evs)
	}
	if err := w.orch.handlers()[kindDeploy](ctx, &jobs.Run{Job: ds[0], Log: io.Discard}); err == nil {
		t.Error("run again: the refused deploy ran")
	}
	// a dismissed problem does not hide the next failure
	failed := func() bool {
		ps, err := w.orch.Problems(ctx)
		must(t, err)
		return slices.ContainsFunc(ps, func(p Problem) bool { return p.Key == "rebuildfailed."+w.env })
	}
	must(t, w.orch.DismissProblem(ctx, "rebuildfailed."+w.env))
	if failed() {
		t.Fatal("the dismissed problem still shows")
	}
	_ = w.orch.handlers()[kindDeploy](ctx, &jobs.Run{Job: ds[0], Log: io.Discard})
	if !failed() {
		t.Error("the next failure is hidden by the dismiss")
	}
	byHand, err := w.orch.Deploy(WithActor(ctx, "u1", ""), app.ID)
	must(t, err)
	if err := w.orch.handlers()[kindDeploy](ctx, &jobs.Run{Job: byHand, Log: io.Discard}); err != nil && strings.Contains(err.Error(), "restore") {
		t.Errorf("deploy by hand refused: %v", err)
	}
}

// A volume that cannot be read is neither empty nor data: no deploy of its env
// is queued, and the problem names the volume.
func TestUnreadableVolumeQueuesNoDeploy(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	app := w.tile(t, "app", false)
	lostVolume(t, w)
	w.fake.Err = map[string]error{"InspectVolume": errors.New("daemon down")}
	_, _, _ = w.orch.restoreThenDeploy(ctx, w.env, []Tile{app})
	if ds := queuedOf(t, w, kindDeploy, app.ID); len(ds) != 0 {
		t.Errorf("deploys queued for an unreadable volume: %d", len(ds))
	}
	ps, err := w.orch.Problems(ctx)
	must(t, err)
	if !slices.ContainsFunc(ps, func(p Problem) bool {
		return p.Key == "rebuildfailed."+w.env && strings.Contains(p.Message, "data")
	}) {
		t.Errorf("problems = %+v", ps)
	}
}

// A restore that cannot be queued queues no deploy of its env.
func TestRestoreNotQueuedQueuesNoDeploy(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	app := w.tile(t, "app", false)
	lostVolume(t, w)
	w.fake.Err = map[string]error{"CreateVolume": errors.New("disk full")}
	if _, _, err := w.orch.restoreThenDeploy(ctx, w.env, []Tile{app}); err == nil {
		t.Error("a restore that was not queued passed silently")
	}
	if ds := queuedOf(t, w, kindDeploy, app.ID); len(ds) != 0 {
		t.Errorf("deploys queued next to a failed restore: %d", len(ds))
	}
}

// A legacy move the upgrade closed in this boot leaves where the env's data
// is uncertain: the automatic pass leaves that env alone. One closed before
// the restore does not count.
func TestRestoreSkipsAnEnvWhoseLegacyMoveThisBootClosed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, closedBefore := range map[string]bool{"closed at this boot": false, "closed long ago": true} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			old := time.Now().Add(-time.Hour)
			app := w.tile(t, "app", false)
			must(t, w.st.Jobs.Create(ctx, store.Job{
				ID: uuid.NewString(), Kind: string(kindDeploy), State: job.Done, LockSet: store.StringList{app.ID},
				Payload: "{}", CreatedAt: old,
			}))
			m := store.EnvMove{ID: "legacy", EnvID: w.env, Phase: move.Copying, StartedAt: old, Format: store.EnvMoveLegacy}
			if closedBefore {
				at := old.UTC()
				m.FinishedAt = &at
			}
			must(t, w.st.Moves.Create(ctx, m))
			must(t, os.WriteFile(filepath.Join(w.orch.cfg.DataDir, installspec.RestoredMarker), nil, 0o600))
			must(t, w.orch.resumeMoves(ctx))
			w.orch.redeployRestored(ctx)
			js, err := w.orch.TileJobs(ctx, []string{app.ID}, 10)
			must(t, err)
			want := 1
			if closedBefore {
				want = 2
			}
			if len(js) != want {
				t.Errorf("%d jobs of the tile, want %d", len(js), want)
			}
		})
	}
}

// What the archive left queued is cancelled when it starts or changes running
// things, or could back up a volume that is not restored yet. Every job kind is
// named here, so a new one has to be decided.
func TestSettleRestoredCancelsOnlyWhatStartsThings(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	cancelled := map[jobs.Kind]bool{}
	for _, k := range []jobs.Kind{
		kindDeploy, kindPromote, kindEnvSync, kindStart, kindRestart, kindPush, kindPR, kindRun, kindSeed,
		kindPGUpgrade, kindPGRollback, kindPGExt, kindUpgrade, kindRestoreInstance, kindPromoteRestore,
		kindFailover, kindImageWatch, kindOrgApply, kindServerApply, kindVolumeToDisk, kindDiskCheck,
		kindObserveMove, kindMovePanelDB, kindWorkerRollout, kindBackup, kindNodeBackup,
		kindVolumeWipe, kindRestore, kindBucketRestore, kindBucketSync, kindDiskAdopt, kindDiskForget,
	} {
		cancelled[k] = true
	}
	kept := map[jobs.Kind]bool{}
	for _, k := range []jobs.Kind{
		kindStop, kindDelete, kindStackTeardown, kindVolumeDelete, kindRemoveNode, kindForgetNode,
		kindOrphans, kindCleanup, kindRegistryClean, kindMoveArchiveExpiry, kindShareReconcile,
		kindDiskAdd, kindDiskAddDevice, kindDiskGrow, kindDiskQuarantine, kindOrgPlan, kindServerPlan,
		kindPanelBackup, kindMoveEnv, kindConnectorRemoval, kindConnectorInstall, kindConnectorUpgrade,
	} {
		kept[k] = true
	}
	w.orch.SetUpgradeHeld(true) // the queue stands still
	queued := map[jobs.Kind]string{}
	for k := range w.orch.handlers() {
		queued[k] = uuid.NewString()
		must(t, w.st.Jobs.Create(ctx, store.Job{ID: queued[k], Kind: string(k), State: job.Queued, Payload: "{}", CreatedAt: time.Now()}))
	}
	must(t, os.WriteFile(filepath.Join(w.orch.cfg.DataDir, installspec.RestoredMarker), nil, 0o600))
	w.orch.settleRestored(ctx)
	for k, id := range queued {
		if cancelled[k] == kept[k] {
			t.Errorf("%s: decide whether the first boot after a restore cancels it, then name it in exactly one list here", k)
		}
		j, err := w.st.Jobs.Get(ctx, id)
		must(t, err)
		if got := j.State == job.Cancelled; got != cancelled[k] {
			t.Errorf("%s is %s, want cancelled %v", k, j.State, cancelled[k])
		}
	}
}

// A stop still queued in the archive keeps its app down.
func TestStopQueuedInTheArchiveKeepsTheAppDown(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	app := w.tile(t, "app", false)
	old := time.Now().Add(-time.Hour)
	must(t, w.st.Jobs.Create(ctx, store.Job{
		ID: uuid.NewString(), Kind: string(kindDeploy), State: job.Done, LockSet: store.StringList{app.ID},
		Payload: "{}", CreatedAt: old,
	}))
	w.orch.SetUpgradeHeld(true)
	stop, err := w.orch.enqueue(ctx, kindStop, tileJob{TileID: app.ID}, app.ID)
	must(t, err)
	must(t, os.WriteFile(filepath.Join(w.orch.cfg.DataDir, installspec.RestoredMarker), nil, 0o600))
	w.orch.settleRestored(ctx)
	w.orch.redeployRestored(ctx)
	if j, _ := w.st.Jobs.Get(ctx, stop.ID); j.State != job.Queued {
		t.Errorf("stop is %s, want it kept", j.State)
	}
	if n := len(queuedOf(t, w, kindDeploy, app.ID)); n != 0 {
		t.Errorf("%d deploys of a stopped app", n)
	}
}

// A backup still queued in the archive would run ahead of the restores, on the
// lost volume, and the restore would take it as the newest one.
func TestQueuedBackupOfALostVolumeIsNotRestored(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	app := w.tile(t, "app", false)
	v := w.plain(t, "a")
	w.mounted(t, app, v)
	good := w.archived(t, v)
	w.fake.Volumes = nil // the server is gone
	must(t, w.st.Jobs.Create(ctx, store.Job{
		ID: uuid.NewString(), Kind: string(kindDeploy), State: job.Done, LockSet: store.StringList{app.ID},
		Payload: "{}", CreatedAt: time.Now().Add(-time.Hour),
	}))
	w.orch.SetUpgradeHeld(true)
	queued, err := w.orch.BackupNow(ctx, v.ID, "", "", backup.Live)
	must(t, err)
	must(t, os.WriteFile(filepath.Join(w.orch.cfg.DataDir, installspec.RestoredMarker), nil, 0o600))
	w.orch.settleRestored(ctx)
	w.orch.SetUpgradeHeld(false)
	w.orch.jobs.Wake()
	w.ended(t, queued.ID)
	w.orch.SetUpgradeHeld(true)
	w.orch.redeployRestored(ctx)
	rs := queuedOf(t, w, kindRestore, v.ID)
	if len(rs) != 1 || !strings.Contains(rs[0].Payload, good.ID) {
		t.Errorf("restores = %+v, want one of the run %s", rs, good.ID)
	}
}

// A wipe queued in the archive may have run since: running it again would take
// what was written after it.
func TestWipeQueuedInTheArchiveDoesNotRun(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	v := w.dataVol(t)
	w.orch.SetUpgradeHeld(true)
	j, err := w.orch.WipeVolume(ctx, v.ID, false, false)
	must(t, err)
	must(t, os.WriteFile(filepath.Join(w.orch.cfg.DataDir, installspec.RestoredMarker), nil, 0o600))
	w.orch.settleRestored(ctx)
	w.orch.SetUpgradeHeld(false)
	w.orch.jobs.Wake()
	if got := w.ended(t, j.ID); got.State != job.Cancelled || w.calls("UntarVolume") != 0 {
		t.Errorf("wipe = %s, %d writes to the volume", got.State, w.calls("UntarVolume"))
	}
}

// A closed PR only deletes its env, so it stays queued.
func TestClosedPRQueuedInTheArchiveStays(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	w.orch.SetUpgradeHeld(true)
	id := uuid.NewString()
	must(t, w.st.Jobs.Create(ctx, store.Job{ID: id, Kind: string(kindPR), State: job.Queued, Payload: `{"action":"closed"}`, CreatedAt: time.Now()}))
	must(t, os.WriteFile(filepath.Join(w.orch.cfg.DataDir, installspec.RestoredMarker), nil, 0o600))
	w.orch.settleRestored(ctx)
	if j, _ := w.st.Jobs.Get(ctx, id); j.State != job.Queued {
		t.Errorf("closed PR job is %s", j.State)
	}
}
