package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/installspec"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/dockerfake"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/promote"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/backup"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/release"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

const failedSince = "A restore left the data of a incomplete after this was queued. Check it, then start again."

const halfWritten = `{"half_written":true}`

// restored writes a restore row of v that ran and ended in state at at, with
// the volume left half written; a done one got its data in place.
func (w *world) restored(t *testing.T, v store.Volume, state string, at time.Time) {
	t.Helper()
	mark := halfWritten
	if state == job.Done {
		mark = `{"half_written":false}`
	}
	must(t, w.st.Jobs.Create(context.Background(), store.Job{
		ID: uuid.NewString(), Kind: string(kindRestore), State: state, Payload: mark,
		LockSet: store.StringList{"volume:" + v.ID}, CreatedAt: at, StartedAt: &at, FinishedAt: &at,
	}))
}

// A deploy queued while the unpack runs must not start the app on what the
// failed unpack left. A deploy pressed afterwards runs.
func TestDeployQueuedBehindAFailedRestoreStartsNothing(t *testing.T) {
	t.Parallel()
	w, api, a, _, run := restoreWorld(t)
	ctx := context.Background()
	in, gate := make(chan struct{}), make(chan struct{})
	w.fake.OnUntar = func(string) {
		close(in)
		<-gate
	}
	w.fake.Edit(func() { w.fake.Err = map[string]error{"UntarVolume": errors.New("short archive")} })
	w.fake.RunDetail = &docker.Detail{Running: true, Health: "healthy", Networks: map[string]string{"n": "10.0.0.7"}}
	first, err := w.orch.RestoreBackup(ctx, nil, run.ID, a.ID, a.ID)
	must(t, err)
	<-in
	d, err := w.orch.deployNoted(ctx, api.ID, "")
	must(t, err)
	close(gate)
	if got := w.wait(t, first.ID); got.State != job.Failed {
		t.Fatalf("restore = %s %s, want failed", got.State, got.Error)
	}
	if got := w.wait(t, d.ID); got.State != job.Failed || got.Error != failedSince {
		t.Errorf("queued deploy = %s %q", got.State, got.Error)
	}
	if n := w.calls("Create"); n != 0 {
		t.Errorf("containers created = %d, want none", n)
	}
	again, err := w.orch.Deploy(WithActor(ctx, "u1", ""), api.ID)
	must(t, err)
	if got := w.wait(t, again.ID); got.State != job.Done || w.calls("Create") == 0 {
		t.Errorf("deploy by hand = %s %s, %d creates", got.State, got.Error, w.calls("Create"))
	}
}

// Every job that starts containers, queued before the failure, is refused.
func TestJobsQueuedBeforeAFailedRestoreAreRefused(t *testing.T) {
	t.Parallel()
	w, api, a, _, _ := restoreWorld(t)
	ctx := context.Background()
	queued := time.Now().Add(-time.Hour)
	w.restored(t, a, job.Cancelled, queued.Add(time.Minute))
	// one cancelled in the queue never ran: it hides nothing
	must(t, w.st.Jobs.Create(ctx, store.Job{
		ID: uuid.NewString(), Kind: string(kindRestore), State: job.Cancelled, Payload: "{}",
		LockSet: store.StringList{"volume:" + a.ID}, CreatedAt: queued.Add(2 * time.Minute),
	}))
	refused := func(kind jobs.Kind, p any, at time.Time) bool {
		t.Helper()
		b, err := json.Marshal(p)
		must(t, err)
		err = w.orch.handlers()[kind](ctx, &jobs.Run{Job: store.Job{Payload: string(b), CreatedAt: at}, Log: io.Discard})
		return err != nil && strings.Contains(err.Error(), failedSince)
	}
	for kind, p := range map[jobs.Kind]any{
		kindStart:   tileJob{TileID: api.ID},
		kindRestart: tileJob{TileID: api.ID},
		kindRun:     runJob{TileID: api.ID},
		kindPromote: promoteJob{EnvID: w.env},
		kindEnvSync: envSyncJob{EnvID: w.env},
	} {
		if !refused(kind, p, queued) {
			t.Errorf("%s queued before the failure ran", kind)
		}
	}
	if refused(kindStart, tileJob{TileID: api.ID}, time.Now()) {
		t.Error("a start queued after the failure was refused")
	}
	w.restored(t, a, job.Done, queued.Add(3*time.Minute))
	if refused(kindStart, tileJob{TileID: api.ID}, queued) {
		t.Error("refused after a restore that ended done")
	}
}

// A function run inline by a dependent asks its own gate.
func TestRunFirstAsksTheFunctionsGate(t *testing.T) {
	t.Parallel()
	w, _, a, _, _ := restoreWorld(t)
	ctx := context.Background()
	fn, err := w.orch.CreateTile(ctx, Tile{
		StackID: w.stack, EnvironmentID: w.env, Name: "migrate",
		Kind: tile.Function, ImageRef: "busybox:1",
	})
	must(t, err)
	w.mounted(t, fn, a)
	queued := time.Now().Add(-time.Hour)
	w.restored(t, a, job.Failed, queued.Add(time.Minute))
	err = w.orch.runFirst(withRanFirst(ctx, queued), fn.ID, io.Discard)
	if err == nil || err.Error() != failedSince {
		t.Errorf("runFirst = %v", err)
	}
}

// startPromote queues a promote of a stack file whose base holds tiles (yaml).
func (w *world) startPromote(t *testing.T, tiles string) Job {
	t.Helper()
	w.fake.Digests = map[string]string{"busybox:1": "sha256:b1"}
	ctx := context.Background()
	st, err := w.st.Stacks.Get(ctx, w.stack)
	must(t, err)
	st.ConfigRepo, st.ConfigBranch = "https://github.com/acme/shop", "main"
	must(t, w.st.Stacks.Update(ctx, st))
	w.setPromoteConfig(func(context.Context, store.Stack, string, io.Writer) ([]byte, promote.Fetcher, error) {
		return []byte("version: 1\nstack: shop\nladder: [dev]\nhead: main\nvolumes:\n  c: {}\nbase:\n  tiles:\n" + tiles), nil, nil
	})
	rel, err := w.orch.releases.Create(ctx, w.stack, "test",
		[]release.Pin{{Slug: release.ConfigSlug, Repo: st.ConfigRepo, CommitSHA: "c1"}})
	must(t, err)
	j, err := w.orch.Promote(ctx, nil, w.env, rel.ID)
	must(t, err)
	return j
}

// A restore of a volume nothing mounts yet locks the volume only. A promote
// that adds the mount waits behind it, and the gate before the first container
// reads the rows the promote wrote.
func TestPromoteThatMountsAFailedRestoreStartsNothing(t *testing.T) {
	t.Parallel()
	w, _, _, _, _ := restoreWorld(t)
	ctx := context.Background()
	c := w.plain(t, "c")
	run := w.archived(t, c)
	in, gate := make(chan struct{}), make(chan struct{})
	w.fake.OnUntar = func(string) {
		close(in)
		<-gate
	}
	w.fake.Edit(func() { w.fake.Err = map[string]error{"UntarVolume": errors.New("short archive")} })
	first, err := w.orch.RestoreBackup(ctx, nil, run.ID, c.ID, c.ID)
	must(t, err)
	<-in
	j := w.startPromote(t, "    web:\n      image: busybox:1\n      volumes:\n        - c:/c\n")
	close(gate)
	w.ended(t, first.ID)
	got := w.ended(t, j.ID)
	want := "A restore left the data of c incomplete after this was queued. Check it, then start again."
	if got.State != job.Failed || !strings.Contains(got.Error, want) {
		t.Errorf("promote = %s %q", got.State, got.Error)
	}
	if n := w.calls("Create"); n != 0 {
		t.Errorf("containers created = %d, want none", n)
	}
}

// A start reuses the container, with the mount the tile's row has dropped; a
// deploy makes a new one from the row and is the way out.
func TestStartOfAContainerStillMountingAFailedRestoreIsRefused(t *testing.T) {
	t.Parallel()
	w, _, a, _, _ := restoreWorld(t)
	ctx := context.Background()
	old, other := w.tile(t, "old", true), w.tile(t, "other", true)
	w.fake.Locked(func() {
		w.fake.Containers[len(w.fake.Containers)-2].State = "exited" // the restore stopped it
		w.fake.Details["c-old"] = docker.Detail{Mounts: []string{a.Name + " -> /data"}}
	})
	queued := time.Now().Add(-time.Hour)
	w.restored(t, a, job.Failed, queued.Add(time.Minute))
	ran := func(kind jobs.Kind, id string) error {
		t.Helper()
		b, err := json.Marshal(tileJob{TileID: id})
		must(t, err)
		return w.orch.handlers()[kind](ctx, &jobs.Run{Job: store.Job{Payload: string(b), CreatedAt: queued}, Log: io.Discard})
	}
	for _, kind := range []jobs.Kind{kindStart, kindRestart} {
		if err := ran(kind, old.ID); err == nil || err.Error() != failedSince {
			t.Errorf("%s = %v, want the refusal", kind, err)
		}
	}
	if err := ran(kindDeploy, old.ID); err != nil && err.Error() == failedSince {
		t.Error("the deploy that drops the mount was refused")
	}
	// an unreadable server blocks no tile its row does not name
	w.fake.Edit(func() { w.fake.Err = map[string]error{"Inspect": errors.New("daemon down")} })
	if err := ran(kindStart, other.ID); err != nil && err.Error() == failedSince {
		t.Error("a tile without the volume was refused")
	}
}

// The row is marked while the unpack runs: that is what a panel that dies
// there leaves behind for the boot to fail.
func TestRestoreRowIsMarkedOnlyWhileTheVolumeIsHalfWritten(t *testing.T) {
	t.Parallel()
	w, _, a, _, run := restoreWorld(t)
	ctx := context.Background()
	var during string
	w.fake.OnUntar = func(string) {
		js, err := w.st.Jobs.ListByState(ctx, job.Running)
		if err == nil && len(js) == 1 {
			during = js[0].Payload
		}
	}
	first, err := w.orch.RestoreBackup(ctx, nil, run.ID, a.ID, a.ID)
	must(t, err)
	got := w.wait(t, first.ID)
	if !strings.Contains(during, `"half_written":true`) {
		t.Errorf("payload during the unpack = %s", during)
	}
	if got.State != job.Done || strings.Contains(got.Payload, `"half_written":true`) {
		t.Errorf("after = %s %s", got.State, got.Payload)
	}
}

// Data restored but the app did not come back: what was queued to fix it runs,
// and a cascade reaches it.
func TestRestoredDataWithAnAppDownRefusesNothing(t *testing.T) {
	t.Parallel()
	w, api, a, _, run := restoreWorld(t)
	ctx := context.Background()
	queued := time.Now().Add(-time.Hour)
	w.fake.Edit(func() { w.fake.Err = map[string]error{"Start": errors.New("daemon down")} })
	first, err := w.orch.RestoreBackup(ctx, nil, run.ID, a.ID, a.ID)
	must(t, err)
	if got := w.wait(t, first.ID); got.State != job.Failed || !strings.Contains(got.Error, "the data is restored") {
		t.Fatalf("restore = %s %s", got.State, got.Error)
	}
	if err := w.orch.runGateTile(withRanFirst(ctx, queued), api.ID); err != nil {
		t.Errorf("gate = %v", err)
	}
	ok, err := w.orch.reachedByRedeploy(ctx, api)
	must(t, err)
	if !ok {
		t.Error("the app is left out of a redeploy")
	}
}

// A restore that failed before it wrote anything blocks no rebuild.
func TestFailedPreBackupBlocksNoRebuild(t *testing.T) {
	t.Parallel()
	w, api, a, b, run := restoreWorld(t)
	ctx := context.Background()
	w.fake.Volumes = append(w.fake.Volumes,
		docker.VolumeInfo{Name: a.Name, SizeBytes: 10}, docker.VolumeInfo{Name: b.Name, SizeBytes: 10})
	w.fake.Edit(func() { w.fake.Err = map[string]error{"TarVolume": errors.New("daemon down")} })
	first, err := w.orch.RestoreBackup(ctx, nil, run.ID, a.ID, a.ID)
	must(t, err)
	if got := w.wait(t, first.ID); got.State != job.Failed || !strings.Contains(got.Error, "nothing was touched") {
		t.Fatalf("restore = %s %s", got.State, got.Error)
	}
	// one half written before stays so: an untouched failure clears nothing
	_, _, err = w.orch.restoreThenDeploy(ctx, w.env, []Tile{api})
	must(t, err)
	if ds := queuedOf(t, w, kindDeploy, api.ID); len(ds) != 1 {
		t.Errorf("deploys queued: %d", len(ds))
	}
}

// An untouched failure or a cancel in the queue clears no half written volume;
// a restore that ends done does.
func TestOnlyADoneRestoreClearsAHalfWrittenVolume(t *testing.T) {
	t.Parallel()
	w, api, a, _, _ := restoreWorld(t)
	ctx := context.Background()
	queued := time.Now().Add(-time.Hour)
	w.restored(t, a, job.Failed, queued.Add(time.Minute))
	at := queued.Add(2 * time.Minute)
	must(t, w.st.Jobs.Create(ctx, store.Job{
		ID: uuid.NewString(), Kind: string(kindRestore), State: job.Failed, Payload: "{}",
		LockSet: store.StringList{"volume:" + a.ID}, CreatedAt: at, StartedAt: &at, FinishedAt: &at,
	}))
	if err := w.orch.runGateTile(withRanFirst(ctx, queued), api.ID); err == nil {
		t.Error("a later untouched failure cleared the half written volume")
	}
	w.restored(t, a, job.Done, queued.Add(3*time.Minute))
	if err := w.orch.runGateTile(withRanFirst(ctx, queued), api.ID); err != nil {
		t.Errorf("after a done restore: %v", err)
	}
}

// failFirstLoad fails the first dump load once armed.
type failFirstLoad struct {
	*dockerfake.Fake
	left *atomic.Int32 // loads still to fail
}

func (f failFirstLoad) ExecStream(ctx context.Context, id string, cmd []string, stdin io.Reader) (io.Reader, func() error, error) {
	if stdin != nil && f.left.Add(-1) >= 0 {
		_, _ = io.Copy(io.Discard, stdin)
		return nil, nil, errors.New("bad dump")
	}
	return f.Fake.ExecStream(ctx, id, cmd, stdin)
}

func TestRolledBackDumpRefusesNothing(t *testing.T) {
	t.Parallel()
	d := failFirstLoad{Fake: dockerfake.New(), left: &atomic.Int32{}}
	d.Details = map[string]docker.Detail{installspec.ProxyName: {}}
	w := newWorld(t, WithDocker(d))
	w.fake = d.Fake
	ctx := context.Background()
	pg, _, v := w.pg(t, "pg")
	run := w.dumpOf(t, v)
	queued := time.Now().Add(-time.Hour)
	d.left.Store(1)
	first, err := w.orch.RestoreBackup(ctx, nil, run.ID, v.ID, v.ID)
	must(t, err)
	if got := w.wait(t, first.ID); got.State != job.Failed || !strings.Contains(got.Error, "rolled back") {
		t.Fatalf("restore = %s %s", got.State, got.Error)
	}
	if err := w.orch.runGateTile(withRanFirst(ctx, queued), pg.ID); err != nil {
		t.Errorf("gate = %v", err)
	}
}

// An app bound to a database does not mount its volume, and still must not
// start on a half loaded one.
func TestConsumersOfAHalfWrittenDatabaseAreRefused(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	_, m, v := w.pg(t, "pg")
	slice, api := w.tile(t, "ordersdb", false), w.tile(t, "api", true)
	p := store.Provision{
		ID: uuid.NewString(), TileID: slice.ID, InstanceID: m.ID,
		DBName: "shop_dev_orders", DBUser: "shop_dev_orders", CreatedAt: time.Now(),
	}
	must(t, w.st.Provisions.Create(ctx, p))
	must(t, w.st.Bindings.Create(ctx, store.Binding{
		ID: uuid.NewString(), ProvisionID: p.ID, ConsumerTileID: api.ID, Access: "write",
		DBUser: "shop_dev_orders_api", Outputs: "{}", CreatedAt: time.Now(),
	}))
	queued := time.Now().Add(-time.Hour)
	w.restored(t, v, job.Failed, queued.Add(time.Minute))
	if err := w.orch.runGateTile(withRanFirst(ctx, queued), api.ID); err == nil {
		t.Error("the consumer passed the gate")
	}
}

// A later restore that got the data in place clears an older half written one,
// even if it ends failed because the app did not start.
func TestGoodDataClearsAnOlderHalfWrittenRestore(t *testing.T) {
	t.Parallel()
	w, api, a, _, run := restoreWorld(t)
	ctx := context.Background()
	queued := time.Now().Add(-time.Hour)
	w.restored(t, a, job.Failed, time.Now()) // after the run was taken
	w.fake.Edit(func() { w.fake.Err = map[string]error{"Start": errors.New("daemon down")} })
	first, err := w.orch.RestoreBackup(ctx, nil, run.ID, a.ID, a.ID)
	must(t, err)
	if got := w.wait(t, first.ID); got.State != job.Failed || !strings.Contains(got.Error, "the data is restored") {
		t.Fatalf("restore = %s %s", got.State, got.Error)
	}
	if err := w.orch.runGateTile(withRanFirst(ctx, queued), api.ID); err != nil {
		t.Errorf("gate = %v", err)
	}
}

// A rollback only puts back what was there: half written stays half written.
func TestRolledBackDumpKeepsAnOlderHalfWrittenVerdict(t *testing.T) {
	t.Parallel()
	d := failFirstLoad{Fake: dockerfake.New(), left: &atomic.Int32{}}
	d.Details = map[string]docker.Detail{installspec.ProxyName: {}}
	w := newWorld(t, WithDocker(d))
	w.fake = d.Fake
	ctx := context.Background()
	pg, _, v := w.pg(t, "pg")
	run := w.dumpOf(t, v)
	queued := time.Now().Add(-time.Hour)
	w.restored(t, v, job.Failed, queued.Add(time.Minute))
	d.left.Store(1)
	first, err := w.orch.RestoreBackup(ctx, nil, run.ID, v.ID, v.ID)
	must(t, err)
	if got := w.wait(t, first.ID); got.State != job.Failed || !strings.Contains(got.Error, "rolled back") {
		t.Fatalf("restore = %s %s", got.State, got.Error)
	}
	if err := w.orch.runGateTile(withRanFirst(ctx, queued), pg.ID); err == nil {
		t.Error("the gate passed on a volume still half written")
	}
}

// settled waits for a restore job and for what runs as it ends.
func (w *world) settled(t *testing.T, id string) Job {
	t.Helper()
	j := w.wait(t, id)
	row, err := w.st.Jobs.Get(context.Background(), id)
	must(t, err)
	w.orch.restoreEnded(row) // again, now: the runner's own call may still be running
	return j
}

// restoreProblem is the banner's problem of v's restore, nil when none.
func restoreProblem(t *testing.T, o *Orchestrator, v store.Volume) *Problem {
	t.Helper()
	ps, err := o.Problems(context.Background())
	must(t, err)
	for _, p := range ps {
		if p.Key == "restore."+v.ID {
			return &p
		}
	}
	return nil
}

func (w *world) failUnpack(t *testing.T, run store.BackupRun, v store.Volume, method string) {
	t.Helper()
	w.fake.Edit(func() { w.fake.Err = map[string]error{method: errors.New("short archive")} })
	j, err := w.orch.RestoreBackup(context.Background(), nil, run.ID, v.ID, v.ID)
	must(t, err)
	if got := w.settled(t, j.ID); got.State != job.Failed {
		t.Fatalf("restore = %s %s, want failed", got.State, got.Error)
	}
	w.fake.Edit(func() { w.fake.Err = nil })
}

func TestHalfWrittenVolumeIsAProblemUntilAGoodRestore(t *testing.T) {
	t.Parallel()
	w, _, a, _, run := restoreWorld(t)
	during := false
	w.fake.OnUntar = func(string) { during = during || restoreProblem(t, w.orch, a) != nil }
	w.fake.Edit(func() { w.fake.Err = map[string]error{"UntarVolume": errors.New("short archive")} })
	first, err := w.orch.RestoreBackup(context.Background(), nil, run.ID, a.ID, a.ID)
	must(t, err)
	w.wait(t, first.ID)
	for range 100 { // the runner's own call, just after the row
		if restoreProblem(t, w.orch, a) != nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	w.fake.Edit(func() { w.fake.Err = nil })
	if during {
		t.Error("open while the first unpack still ran")
	}
	p := restoreProblem(t, w.orch, a)
	if p == nil {
		t.Fatal("no problem after a failed unpack")
	}
	want := "The restore of a in acme/shop/dev failed part way. Its data is incomplete. Restore it again before you start api."
	link := "/acme/shop/dev?drawer=" + a.ID + "&tab=backups"
	if p.Severity != SevCritical || p.Message != want || p.Link != link || p.LinkText != "Open backups" {
		t.Errorf("problem = %+v", p)
	}
	good, err := w.orch.RestoreBackup(context.Background(), nil, run.ID, a.ID, a.ID)
	must(t, err)
	if got := w.settled(t, good.ID); got.State != job.Done {
		t.Fatalf("restore = %s %s", got.State, got.Error)
	}
	if p := restoreProblem(t, w.orch, a); p != nil {
		t.Errorf("still open after a good restore: %+v", p)
	}
}

func TestRestoreProblemDismissedComesBackAndGoesWithItsVolume(t *testing.T) {
	t.Parallel()
	w, _, a, _, run := restoreWorld(t)
	ctx := context.Background()
	w.failUnpack(t, run, a, "TarVolume") // the pre-restore backup: nothing written
	if p := restoreProblem(t, w.orch, a); p != nil {
		t.Errorf("a failed pre-backup opened %+v", p)
	}
	w.failUnpack(t, run, a, "UntarVolume")
	must(t, w.orch.DismissProblem(ctx, "restore."+a.ID))
	if p := restoreProblem(t, w.orch, a); p != nil {
		t.Fatalf("not dismissed: %+v", p)
	}
	w.failUnpack(t, run, a, "UntarVolume")
	if restoreProblem(t, w.orch, a) == nil {
		t.Error("a second failure did not bring it back")
	}
	must(t, w.st.Volumes.Delete(ctx, a.ID))
	if p := restoreProblem(t, w.orch, a); p != nil {
		t.Errorf("open for a deleted volume: %+v", p)
	}
}

func TestDatabaseRestoreProblemNamesItsApps(t *testing.T) {
	t.Parallel()
	d := failFirstLoad{Fake: dockerfake.New(), left: &atomic.Int32{}}
	d.Details = map[string]docker.Detail{installspec.ProxyName: {}}
	w := newWorld(t, WithDocker(d))
	w.fake = d.Fake
	ctx := context.Background()
	_, m, v := w.pg(t, "pg")
	slice, api := w.tile(t, "ordersdb", false), w.tile(t, "api", true)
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
	d.left.Store(2) // the load and the rollback
	j, err := w.orch.RestoreBackup(ctx, nil, run.ID, v.ID, v.ID)
	must(t, err)
	if got := w.settled(t, j.ID); got.State != job.Failed {
		t.Fatalf("restore = %s %s", got.State, got.Error)
	}
	got := restoreProblem(t, w.orch, v)
	if got == nil || !strings.HasSuffix(got.Message, "before you start pg, api.") {
		t.Errorf("problem = %+v", got)
	}
}

// The panel died mid unpack: the boot fails the job and opens the problem.
func TestRestoreCutOffByARestartIsAProblemAtBoot(t *testing.T) {
	t.Parallel()
	w, _, a, _, _ := restoreWorld(t)
	ctx := context.Background()
	must(t, w.orch.Close())
	now := time.Now()
	must(t, w.st.Jobs.Create(ctx, store.Job{
		ID: uuid.NewString(), Kind: string(kindRestore), State: job.Running,
		Payload: `{"target_volume_id":"` + a.ID + `","half_written":true}`,
		LockSet: store.StringList{"volume:" + a.ID}, CreatedAt: now, StartedAt: &now,
	}))
	dir := w.orch.cfg.DataDir
	o, err := New(Config{DataDir: dir, SecretsKey: testKey, Conntrack: dir + "/nf_conntrack"},
		WithDocker(w.fake), WithVIP(vipStub{}),
		WithProxy(func(context.Context, json.RawMessage) error { return nil }))
	must(t, err)
	t.Cleanup(func() { _ = o.Close() })
	if restoreProblem(t, o, a) == nil {
		t.Error("no problem after the boot")
	}
}

func (w *world) restoreFrom(t *testing.T, run store.BackupRun, v store.Volume, unpackFails bool) Job {
	t.Helper()
	if unpackFails {
		w.fake.Edit(func() { w.fake.Err = map[string]error{"UntarVolume": errors.New("short archive")} })
		defer w.fake.Edit(func() { w.fake.Err = nil })
	}
	j, err := w.orch.RestoreBackup(context.Background(), nil, run.ID, v.ID, v.ID)
	must(t, err)
	return w.settled(t, j.ID)
}

// The run a second restore takes first holds half written data: it is not the
// way back, and restoring it clears nothing.
func TestBackupOfHalfWrittenDataClearsNothing(t *testing.T) {
	t.Parallel()
	w, api, a, _, run := restoreWorld(t)
	ctx := context.Background()
	w.restoreFrom(t, run, a, true)
	manual := w.archived(t, a)
	second := w.restoreFrom(t, run, a, true)
	runs, err := w.st.BackupRuns.ListByVolume(ctx, a.ID)
	must(t, err)
	var pre store.BackupRun
	for _, r := range runs {
		if r.Trigger == backup.PreRestore && r.CreatedAt.After(pre.CreatedAt) {
			pre = r
		}
	}
	if !strings.Contains(second.Error, "run "+run.ID) || strings.Contains(second.Error, pre.ID) {
		t.Errorf("advice = %s; restored %s, pre-restore %s", second.Error, run.ID, pre.ID)
	}
	for name, bad := range map[string]store.BackupRun{"pre-restore": pre, "manual": manual} {
		queued := time.Now()
		if got := w.restoreFrom(t, bad, a, false); got.State != job.Done {
			t.Fatalf("%s: restore = %s %s", name, got.State, got.Error)
		}
		if restoreProblem(t, w.orch, a) == nil {
			t.Errorf("%s: the problem cleared", name)
		}
		if err := w.orch.runGateTile(withRanFirst(ctx, queued), api.ID); err == nil {
			t.Errorf("%s: a job queued before passed the gate", name)
		}
	}
	queued := time.Now()
	w.restoreFrom(t, run, a, false)
	if p := restoreProblem(t, w.orch, a); p != nil {
		t.Errorf("open after a good restore: %+v", p)
	}
	if err := w.orch.runGateTile(withRanFirst(ctx, queued), api.ID); err != nil {
		t.Errorf("gate = %v", err)
	}
	w.restoreFrom(t, w.archived(t, a), a, false)
	if p := restoreProblem(t, w.orch, a); p != nil {
		t.Errorf("a backup of good data left it open: %+v", p)
	}
}

func TestWipeClearsAHalfWrittenVolume(t *testing.T) {
	t.Parallel()
	w, api, a, _, run := restoreWorld(t)
	ctx := context.Background()
	queued := time.Now().Add(-time.Hour)
	w.restoreFrom(t, run, a, true)
	j, err := w.orch.WipeVolume(ctx, a.ID, true, false)
	must(t, err)
	if got := w.wait(t, j.ID); got.State != job.Done {
		t.Fatalf("wipe = %s %s", got.State, got.Error)
	}
	if p := restoreProblem(t, w.orch, a); p != nil {
		t.Errorf("open after a wipe: %+v", p)
	}
	if err := w.orch.runGateTile(withRanFirst(ctx, queued), api.ID); err != nil {
		t.Errorf("gate = %v", err)
	}
}

// Dismissed stays dismissed while nothing new was half written.
func TestUntouchedFailureKeepsTheRestoreProblemDismissed(t *testing.T) {
	t.Parallel()
	w, _, a, _, run := restoreWorld(t)
	w.restoreFrom(t, run, a, true)
	must(t, w.orch.DismissProblem(context.Background(), "restore."+a.ID))
	w.failUnpack(t, run, a, "TarVolume")
	if p := restoreProblem(t, w.orch, a); p != nil {
		t.Errorf("back after a restore that wrote nothing: %+v", p)
	}
}

// The restore a deploy waits for may be replaced by a newer one of the volume.
func TestReplacedRebuildRestoreCountsTheNewerOne(t *testing.T) {
	t.Parallel()
	w, api, a, _, _ := restoreWorld(t)
	ctx := context.Background()
	row := func(state string, ago time.Duration) string {
		at := time.Now().Add(-ago)
		j := store.Job{
			ID: uuid.NewString(), Kind: string(kindRestore), State: state, Payload: `{"target_volume_id":"` + a.ID + `"}`,
			LockSet: store.StringList{"volume:" + a.ID}, CreatedAt: at, StartedAt: &at, FinishedAt: &at,
		}
		must(t, w.st.Jobs.Create(ctx, j))
		return j.ID
	}
	replaced := row(job.Superseded, time.Hour)
	if err := w.orch.restoresRefused(ctx, api.ID, []string{replaced}); err == nil {
		t.Error("passed with no newer restore")
	}
	row(job.Done, time.Minute)
	if err := w.orch.restoresRefused(ctx, api.ID, []string{replaced}); err != nil {
		t.Errorf("refused although the newer restore ended done: %v", err)
	}
}

// What a panel archive left queued must not run on the empty volumes before
// they are restored.
func TestQueuedJobsOfAPanelArchiveDoNotRun(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	old := time.Now().Add(-time.Hour)
	lostVolume(t, w)
	app := w.tile(t, "app", false)
	queued := store.Job{
		ID: uuid.NewString(), Kind: string(kindDeploy), State: job.Queued, LockSet: store.StringList{app.ID},
		Payload: `{"tile_id":"` + app.ID + `"}`, CreatedAt: old,
	}
	must(t, w.st.Jobs.Create(ctx, queued))
	must(t, w.orch.Close())
	dir := w.orch.cfg.DataDir
	must(t, os.WriteFile(filepath.Join(dir, installspec.RestoredMarker), nil, 0o600))
	o, err := New(Config{DataDir: dir, SecretsKey: testKey, Conntrack: dir + "/nf_conntrack"},
		WithDocker(w.fake), WithVIP(vipStub{}),
		WithProxy(func(context.Context, json.RawMessage) error { return nil }))
	must(t, err)
	t.Cleanup(func() { _ = o.Close() })
	got, err := w.st.Jobs.Get(ctx, queued.ID)
	must(t, err)
	if got.State != job.Cancelled || got.StartedAt != nil {
		t.Errorf("archived deploy = %s, started %v", got.State, got.StartedAt)
	}
}

// A wipe leaves no half written data, but a backup taken before it still holds
// some.
func TestWipeKeepsWhatABackupTakenBeforeItHolds(t *testing.T) {
	t.Parallel()
	for name, before := range map[string]bool{"taken before the wipe": true, "taken after the wipe": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w, _, a, _, run := restoreWorld(t)
			w.restoreFrom(t, run, a, true)
			var taken store.BackupRun
			if before {
				taken = w.archived(t, a)
			}
			j, err := w.orch.WipeVolume(context.Background(), a.ID, true, false)
			must(t, err)
			if got := w.wait(t, j.ID); got.State != job.Done {
				t.Fatalf("wipe = %s %s", got.State, got.Error)
			}
			if !before {
				taken = w.archived(t, a)
			}
			if got := w.restoreFrom(t, taken, a, false); got.State != job.Done {
				t.Fatalf("restore = %s %s", got.State, got.Error)
			}
			p := restoreProblem(t, w.orch, a)
			want := "a in acme/shop/dev was restored from a backup of incomplete data. Restore an older backup before you start api."
			switch {
			case !before && p != nil:
				t.Errorf("problem = %+v", p)
			case before && (p == nil || p.Message != want):
				t.Errorf("problem = %+v", p)
			}
		})
	}
}
