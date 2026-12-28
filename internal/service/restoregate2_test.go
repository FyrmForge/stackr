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
	"sync/atomic"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/installspec"
	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/dockerfake"
	fbackup "github.com/FyrmForge/stackr/internal/service/internal/flow/backup"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/backup"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/volume"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

const autoRefused = "The data of a is incomplete, so nothing starts it on its own. Restore it again, or deploy it yourself."

// A newer deploy takes the place of the waiting one, and keeps the restores it
// waited on: the app is not started on the empty volume.
func TestReplacedDeployKeepsItsRestores(t *testing.T) {
	t.Parallel()
	w, api, a, _, _ := restoreWorld(t)
	ctx := context.Background()
	at := time.Now()
	rid := uuid.NewString()
	// failed before it wrote anything: no half written mark holds the gate
	must(t, w.st.Jobs.Create(ctx, store.Job{
		ID: rid, Kind: string(kindRestore), State: job.Failed,
		Payload: `{"target_volume_id":"` + a.ID + `"}`, LockSet: store.StringList{"volume:" + a.ID},
		CreatedAt: at, StartedAt: &at, FinishedAt: &at,
	}))
	w.orch.SetUpgradeHeld(true) // the queue stands still
	_, err := w.orch.deployAfter(ctx, api.ID, "", []string{rid})
	must(t, err)
	_, err = w.orch.Deploy(ctx, api.ID)
	must(t, err)
	last, err := w.orch.Deploy(WithActor(ctx, "u1", ""), api.ID) // a chain keeps them too
	must(t, err)
	w.orch.SetUpgradeHeld(false)
	got := w.wait(t, last.ID)
	if got.State != job.Failed || !strings.Contains(got.Error, "api was not started. The restore of a failed.") {
		t.Errorf("replacing deploy = %s %q", got.State, got.Error)
	}
	if n := w.calls("Create"); n != 0 {
		t.Errorf("containers created = %d, want none", n)
	}
}

// While a volume is half written only a person's job queued after the failure
// starts on it.
func TestOnlyAPersonStartsOnAHalfWrittenVolume(t *testing.T) {
	t.Parallel()
	w, api, a, _, _ := restoreWorld(t)
	ctx := context.Background()
	w.restored(t, a, job.Failed, time.Now().Add(-time.Hour))
	ran := func(kind jobs.Kind, p any, actor string) error {
		t.Helper()
		b, err := json.Marshal(p)
		must(t, err)
		j := store.Job{Payload: string(b), CreatedAt: time.Now(), ActorID: actor}
		return w.orch.handlers()[kind](ctx, &jobs.Run{Job: j, Log: io.Discard})
	}
	said := func(err error) bool { return err != nil && strings.Contains(err.Error(), autoRefused) }
	for kind, p := range map[jobs.Kind]any{
		kindDeploy:  tileJob{TileID: api.ID},
		kindStart:   tileJob{TileID: api.ID},
		kindRestart: tileJob{TileID: api.ID},
		kindRun:     runJob{TileID: api.ID},
		kindPromote: promoteJob{EnvID: w.env},
		kindEnvSync: envSyncJob{EnvID: w.env},
	} {
		if err := ran(kind, p, ""); !said(err) {
			t.Errorf("%s by nobody = %v", kind, err)
		}
		if err := ran(kind, p, "u1"); err != nil && strings.Contains(err.Error(), "data of a") {
			t.Errorf("%s by a person was refused: %v", kind, err)
		}
	}
	// a person caused it, but did not ask for this app
	if err := ran(kindDeploy, tileJob{TileID: api.ID, Cascade: true}, "u1"); !said(err) {
		t.Errorf("cascade = %v", err)
	}
}

// refusedStart wants run refused by the gate with no container made.
func refusedStart(t *testing.T, n *pmFix, run func(ctx context.Context, r *jobs.Run) error) {
	t.Helper()
	ctx, err := n.orch.withTileNode(context.Background(), n.edgeT.ID)
	must(t, err)
	err = run(ctx, &jobs.Run{Log: io.Discard})
	if !errors.Is(err, errs.ErrRefused) {
		t.Errorf("err = %v, want the refusal", err)
	}
	if c := gateCreates(n); c != 0 {
		t.Errorf("containers created: %d", c)
	}
}

// A new env with a forced exit whose rules do not land: none of the jobs that
// start a database outside a deploy may start it.
func TestOtherStartsAskTheGate(t *testing.T) {
	t.Parallel()
	for name, run := range map[string]func(n *pmFix) func(context.Context, *jobs.Run) error{
		"seed": func(n *pmFix) func(context.Context, *jobs.Run) error {
			return func(_ context.Context, r *jobs.Run) error {
				return n.orch.runSeed(context.Background(), r, seedJob{
					TileID: n.edgeT.ID, SliceID: n.edgeT.ID,
					Source: seedSource{Kind: "upload", Path: "/nonexistent/dump"},
				})
			}
		},
		"restore to a time": func(n *pmFix) func(context.Context, *jobs.Run) error {
			return func(ctx context.Context, r *jobs.Run) error {
				// a start that is let through waits for a postgres that never comes
				ctx, cancel := context.WithTimeout(ctx, time.Second)
				defer cancel()
				return n.orch.startOnce(ctx, r, n.edgeT, false)
			}
		},
		"upgrade candidate": func(n *pmFix) func(context.Context, *jobs.Run) error {
			return func(ctx context.Context, r *jobs.Run) error {
				return (&pgupRun{o: n.orch, r: r, st: pgUp{Cand: n.edgeT.ID}}).start(ctx)
			}
		},
		"upgrade restart": func(n *pmFix) func(context.Context, *jobs.Run) error {
			return func(ctx context.Context, r *jobs.Run) error {
				return (&pgupRun{o: n.orch, r: r, t: n.edgeT}).restart(ctx)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			n, fakes := gateFix(t)
			must(t, n.st.Environments.SetSubnet(context.Background(), n.edge.ID, ""))
			n.wFake.StrictNets = true
			fakes["w1"].fail = errors.New("wg down")
			refusedStart(t, n, run(n))
		})
	}
}

// The meaning of a forgotten node is said in words, not as a 404.
func TestMeshGateForgottenNodeIsPlain(t *testing.T) {
	t.Parallel()
	n, _ := gateFix(t)
	e, err := n.st.Environments.Get(context.Background(), n.edge.ID)
	must(t, err)
	err = n.orch.meshGate(context.Background(), e, "gone")
	if !errors.Is(err, errs.ErrRefused) || errors.Is(err, errs.ErrNotFound) || strings.Contains(err.Error(), "gone\"") {
		t.Errorf("err = %v", err)
	}
}

// rolledBackRig is an instance that has a version change to roll back.
func rolledBackRig(t *testing.T) (*pgupRig, context.Context) {
	t.Helper()
	r := newPGUpRig(t)
	ctx, err := r.orch.withTileNode(context.Background(), r.pg.ID)
	must(t, err)
	must(t, r.begin(t, 18).run(ctx))
	return r, ctx
}

// promotable is a restored copy whose swap over the instance has committed.
func promotable(t *testing.T) (*restoreRig, promoteRestoreJob) {
	t.Helper()
	r := newRestoreRig(t)
	ctx := context.Background()
	o := r.orch
	src, err := o.pitrSourceOf(ctx, r.pg.ID)
	must(t, err)
	cand, err := o.newCandidate(ctx, src, time.Now(), "latest", false)
	must(t, err)
	cm, err := o.operated.GetByTile(ctx, cand.ID)
	must(t, err)
	cv, _, err := o.volumes.Declare(ctx, volume.Scope{Kind: "env", ID: r.env}, cand.Slug+"-data", &cm.ID)
	must(t, err)
	c, _ := o.candidateOf(ctx, cand.ID)
	c.Vol = cv.Name // as the swap step records it
	must(t, o.setCandidate(ctx, cand.ID, c))
	must(t, o.swapData(ctx, r.data, cv))
	return r, promoteRestoreJob{SourceID: r.pg.ID, CandidateID: cand.ID}
}

// A running restore of the data holds the start back.
func TestRollbackAndPromoteAskTheGate(t *testing.T) {
	t.Parallel()
	running := func(w *world, v store.Volume) {
		must(t, w.st.Jobs.Create(context.Background(), store.Job{
			ID: uuid.NewString(), Kind: string(kindRestore), State: job.Running, Payload: "{}",
			LockSet: store.StringList{"volume:" + v.ID}, CreatedAt: time.Now(),
		}))
	}
	r, ctx := rolledBackRig(t)
	sv, err := r.orch.dataVolume(ctx, r.pg)
	must(t, err)
	running(r.world, sv)
	err = r.orch.runPGRollback(ctx, &jobs.Run{Log: io.Discard}, pgUpgradeJob{TileID: r.pg.ID})
	if err == nil || !strings.Contains(err.Error(), "is being restored") {
		t.Errorf("rollback = %v", err)
	}

	p, pj := promotable(t)
	running(p.world, p.data)
	err = p.orch.runPromoteRestore(context.Background(), &jobs.Run{Log: io.Discard}, pj)
	if err == nil || !strings.Contains(err.Error(), "is being restored") {
		t.Errorf("promote = %v", err)
	}
}

// markedHalf leaves v half written by a failed restore, its problem open.
func (w *world) markedHalf(t *testing.T, v store.Volume) {
	t.Helper()
	w.restored(t, v, job.Failed, time.Now())
	w.orch.restoreProblem(context.Background(), v.ID)
	if restoreProblem(t, w.orch, v) == nil {
		t.Fatal("no problem for the half written volume")
	}
}

// startsOnItsOwn says a job nobody asked for passes the gate of tile id, and
// v has no restore problem.
func (w *world) startsOnItsOwn(t *testing.T, id string, v store.Volume) {
	t.Helper()
	if err := w.orch.runGateTile(withRanFirst(context.Background(), time.Now()), id); err != nil {
		t.Errorf("gate = %v", err)
	}
	if p := restoreProblem(t, w.orch, v); p != nil {
		t.Errorf("problem still open: %s", p.Message)
	}
}

// Putting good data over a half written volume is the way out: it starts, and
// the volume is no longer half written.
func TestRollbackAndPromoteStartOverAHalfWrittenVolume(t *testing.T) {
	t.Parallel()
	person := store.Job{ActorID: "u1", CreatedAt: time.Now().Add(time.Hour)}
	r, ctx := rolledBackRig(t)
	sv, err := r.orch.dataVolume(ctx, r.pg)
	must(t, err)
	r.markedHalf(t, sv) // a restore over the new data
	must(t, r.orch.runPGRollback(ctx, &jobs.Run{Job: person, Log: io.Discard}, pgUpgradeJob{TileID: r.pg.ID}))
	r.startsOnItsOwn(t, r.pg.ID, sv)

	p, pj := promotable(t)
	p.markedHalf(t, p.data)
	err = p.orch.runPromoteRestore(context.Background(), &jobs.Run{Job: person, Log: io.Discard}, pj)
	// the fake keeps no timeline history: that step comes after the start
	if err != nil && !strings.Contains(err.Error(), "timeline history") {
		t.Errorf("promote = %v", err)
	}
	p.startsOnItsOwn(t, p.pg.ID, p.data)
}

// The old data was already half written when the version changed: rolling
// back to it keeps the mark.
func TestRollbackToHalfWrittenDataKeepsTheMark(t *testing.T) {
	t.Parallel()
	r := newPGUpRig(t)
	ctx, err := r.orch.withTileNode(context.Background(), r.pg.ID)
	must(t, err)
	u := r.begin(t, 18)
	must(t, u.run(ctx))
	r.restored(t, u.sv, job.Failed, time.Now().Add(-time.Hour)) // before the change, which refuses such data now
	r.orch.restoreProblem(ctx, u.sv.ID)
	if restoreProblem(t, r.orch, u.sv) == nil {
		t.Fatal("no problem before the rollback")
	}
	must(t, r.orch.runPGRollback(ctx, &jobs.Run{Log: io.Discard}, pgUpgradeJob{TileID: r.pg.ID}))
	if err := r.orch.runGateTile(withRanFirst(ctx, time.Now()), r.pg.ID); err == nil {
		t.Error("the mark was cleared")
	}
	if restoreProblem(t, r.orch, u.sv) == nil {
		t.Error("the problem was cleared")
	}
}

// An upgrade cut off by a panel restart is queued again by nobody: its own
// restart is not refused.
func TestResumedUpgradeStartsOnAHalfWrittenVolume(t *testing.T) {
	t.Parallel()
	r := newPGUpRig(t)
	ctx := context.Background()
	u := r.begin(t, 18)
	nctx, err := r.orch.withTileNode(ctx, r.pg.ID)
	must(t, err)
	u.after = func(step string) error {
		if step == "swap in the new data" {
			return errors.New("the panel stops here")
		}
		return nil
	}
	if err := u.run(nctx); err == nil {
		t.Fatal("the upgrade was not cut off")
	}
	r.markedHalf(t, u.sv)
	j := store.Job{CreatedAt: time.Now().Add(time.Hour)}
	must(t, r.orch.runPGUpgrade(ctx, &jobs.Run{Job: j, Log: io.Discard}, pgUpgradeJob{TileID: r.pg.ID, To: 18}))
}

func TestResumedExtensionChangeStartsOnAHalfWrittenVolume(t *testing.T) {
	t.Parallel()
	r := newPGExtRig(t)
	nw := pgExtVals{Image: pgStock, Extensions: []string{"vector"}}
	r.queue(t, nw)
	v, _, err := r.orch.volumes.Declare(r.ctx, volume.Scope{Kind: "env", ID: r.pg.EnvironmentID}, r.pg.Slug+"-data", &r.inst.ID)
	must(t, err)
	r.markedHalf(t, v)
	j := store.Job{CreatedAt: time.Now().Add(time.Hour)}
	must(t, r.orch.runPGExt(context.Background(), &jobs.Run{Job: j, Log: io.Discard}, pgExtJob{TileID: r.pg.ID}))
	if got := r.rows(t); !got.equal(nw) {
		t.Errorf("rows = %+v, want %+v", got, nw)
	}
}

// A database rebuilt on a new server has an empty volume: the old mark is not
// on it, so it deploys and then loads its dump.
func TestRebuiltEmptyDatabaseDeploysThenLoadsItsDump(t *testing.T) {
	t.Parallel()
	r := newBranchRig(t)
	w, pg := r.world, r.pg
	ctx := context.Background()
	_, err := w.orch.engines.Container(r.node(t, ctx), pg) // declares the data volume
	must(t, err)
	v, err := w.orch.dataVolume(ctx, pg)
	must(t, err)
	w.dumpOf(t, v)
	w.markedHalf(t, v)
	before := time.Now()
	first, _, err := w.orch.restoreThenDeploy(ctx, w.env, []Tile{pg})
	must(t, err)
	if got := w.wait(t, first.ID); got.State != job.Done {
		t.Fatalf("deploy = %s %s", got.State, got.Error)
	}
	var dumps []store.Job
	for _, j := range queuedOf(t, w, kindRestore, v.ID) {
		if j.CreatedAt.After(before) {
			dumps = append(dumps, j)
		}
	}
	if len(dumps) != 1 {
		t.Fatalf("dump restores = %d", len(dumps))
	}
	if got := w.wait(t, dumps[0].ID); got.State != job.Done {
		t.Errorf("dump restore = %s %s", got.State, got.Error)
	}
}

// emptyRestore is a restore of v that failed before it wrote anything: no half
// written mark. It returns its job id.
func (w *world) emptyRestore(t *testing.T, v store.Volume) string {
	t.Helper()
	id, at := uuid.NewString(), time.Now()
	must(t, w.st.Jobs.Create(context.Background(), store.Job{
		ID: id, Kind: string(kindRestore), State: job.Failed,
		Payload: `{"target_volume_id":"` + v.ID + `"}`, LockSet: store.StringList{"volume:" + v.ID},
		CreatedAt: at, StartedAt: &at, FinishedAt: &at,
	}))
	return id
}

const notStartedSaid = "api was not started. The restore of a failed. Restore it again, or deploy it yourself."

// A promote and an env sync queued behind the deploy that was refused start
// nothing on the empty volume.
func TestPromoteBehindARefusedDeployStartsNothing(t *testing.T) {
	t.Parallel()
	w, api, a, _, _ := restoreWorld(t)
	ctx := context.Background()
	w.orch.SetUpgradeHeld(true)
	queued := time.Now()
	d, err := w.orch.deployAfter(ctx, api.ID, "", []string{w.emptyRestore(t, a)})
	must(t, err)
	p := w.startPromote(t, "    api:\n      image: busybox:1\n")
	w.orch.SetUpgradeHeld(false)
	w.ended(t, d.ID)
	if got := w.ended(t, p.ID); got.State != job.Failed || !strings.Contains(got.Error, notStartedSaid) {
		t.Errorf("promote = %s %q", got.State, got.Error)
	}
	if n := w.calls("Create"); n != 0 {
		t.Errorf("containers created = %d, want none", n)
	}
	b, err := json.Marshal(envSyncJob{EnvID: w.env})
	must(t, err)
	for actor, at := range map[string]time.Time{"": time.Now(), "u1": queued} {
		j := store.Job{Payload: string(b), CreatedAt: at, ActorID: actor}
		err := w.orch.handlers()[kindEnvSync](ctx, &jobs.Run{Job: j, Log: io.Discard})
		if err == nil || err.Error() != notStartedSaid {
			t.Errorf("env sync by %q = %v", actor, err)
		}
	}
}

// After a refused (or cancelled) deploy nobody starts the app but a person,
// and once it is started nothing holds it back.
func TestOnlyAPersonStartsAfterARefusedDeploy(t *testing.T) {
	t.Parallel()
	for _, state := range []string{job.Failed, job.Cancelled} {
		t.Run(state, func(t *testing.T) {
			t.Parallel()
			w, api, a, _, _ := restoreWorld(t)
			ctx := context.Background()
			at := time.Now().Add(-time.Minute)
			must(t, w.st.Jobs.Create(ctx, store.Job{
				ID: uuid.NewString(), Kind: string(kindDeploy), State: state,
				Payload: `{"tile_id":"` + api.ID + `","restores":["` + w.emptyRestore(t, a) + `"]}`,
				LockSet: store.StringList{api.ID}, CreatedAt: at, FinishedAt: &at,
			}))
			deploy := func(ctx context.Context) Job {
				t.Helper()
				j, err := w.orch.Deploy(ctx, api.ID)
				must(t, err)
				return w.ended(t, j.ID)
			}
			if got := deploy(ctx); got.State != job.Failed || got.Error != notStartedSaid {
				t.Errorf("deploy by nobody = %s %q", got.State, got.Error)
			}
			// a start of what is there runs on what it has
			b, err := json.Marshal(tileJob{TileID: api.ID})
			must(t, err)
			err = w.orch.handlers()[kindStart](ctx, &jobs.Run{Job: store.Job{Payload: string(b), CreatedAt: time.Now()}, Log: io.Discard})
			if err != nil && strings.Contains(err.Error(), "was not started") {
				t.Errorf("start = %v", err)
			}
			w.fake.RunDetail = &docker.Detail{Running: true, Health: "healthy", Networks: map[string]string{"n": "10.0.0.7"}}
			if got := deploy(WithActor(ctx, "u1", "")); got.State != job.Done {
				t.Fatalf("deploy by a person = %s %q", got.State, got.Error)
			}
			if got := deploy(ctx); got.State != job.Done {
				t.Errorf("deploy by nobody after it = %s %q", got.State, got.Error)
			}
		})
	}
}

// A good restore of the volume lifts it.
func TestGoodRestoreLiftsARefusedDeploy(t *testing.T) {
	t.Parallel()
	w, api, a, _, _ := restoreWorld(t)
	ctx := context.Background()
	at := time.Now().Add(-time.Minute)
	must(t, w.st.Jobs.Create(ctx, store.Job{
		ID: uuid.NewString(), Kind: string(kindDeploy), State: job.Failed,
		Payload: `{"restores":["` + w.emptyRestore(t, a) + `"]}`,
		LockSet: store.StringList{api.ID}, CreatedAt: at, FinishedAt: &at,
	}))
	for range 25 { // its cron keeps trying
		must(t, w.st.Jobs.Create(ctx, store.Job{
			ID: uuid.NewString(), Kind: string(kindRun), State: job.Failed, Payload: "{}",
			LockSet: store.StringList{api.ID}, CreatedAt: time.Now(), FinishedAt: &at,
		}))
	}
	gate := func() error { return w.orch.runGateEnv(withRanFirst(ctx, time.Now()), w.env) }
	if err := gate(); err == nil {
		t.Fatal("the gate passed")
	}
	w.restored(t, a, job.Done, time.Now())
	if err := gate(); err != nil {
		t.Errorf("after a good restore: %v", err)
	}
}

const staysSaid = "api stays stopped: this backup holds incomplete data. Restore an older backup before you start api."

// restoreSays restores run over v with every container up, and returns how
// many were started and the job log.
func (w *world) restoreSays(t *testing.T, run store.BackupRun, v store.Volume) (int, string) {
	t.Helper()
	w.fake.Locked(func() {
		for i := range w.fake.Containers {
			w.fake.Containers[i].State = "running"
		}
	})
	before := w.calls("Start")
	j := w.restoreFrom(t, run, v, false)
	if j.State != job.Done {
		t.Fatalf("restore = %s %s", j.State, j.Error)
	}
	_, l, err := w.orch.jobRows.Poll(context.Background(), j.ID, 0)
	must(t, err)
	return w.calls("Start") - before, string(l.Chunk)
}

// A backup of half written data restores fine and starts nothing.
func TestRestoreFromABadBackupStartsNoHolder(t *testing.T) {
	t.Parallel()
	w, _, a, _, run := restoreWorld(t)
	if n, _ := w.restoreSays(t, run, a); n == 0 {
		t.Error("a good backup left the app stopped")
	}
	w.restoreFrom(t, run, a, true)
	bad := w.archived(t, a)
	second := w.restoreFrom(t, bad, a, true) // both bad: no run is the way back
	if strings.Contains(second.Error, "from run") || !strings.Contains(second.Error, "Restore an older backup, then start api.") {
		t.Errorf("advice = %s", second.Error)
	}
	n, log := w.restoreSays(t, bad, a)
	if n != 0 || !strings.HasSuffix(log, staysSaid+"\n") {
		t.Errorf("starts = %d, log = %s", n, log)
	}
}

func TestDumpRestoreFromABadBackupStartsNoConsumer(t *testing.T) {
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
	if n, _ := w.restoreSays(t, run, v); n == 0 {
		t.Error("a good backup left the app stopped")
	}
	d.left.Store(2) // the load and the rollback
	j, err := w.orch.RestoreBackup(ctx, nil, run.ID, v.ID, v.ID)
	must(t, err)
	if got := w.settled(t, j.ID); got.State != job.Failed {
		t.Fatalf("restore = %s %s", got.State, got.Error)
	}
	n, log := w.restoreSays(t, w.dumpOf(t, v), v)
	if n != 0 || !strings.HasSuffix(log, staysSaid+"\n") {
		t.Errorf("starts = %d, log = %s", n, log)
	}
}

// The deploy that replaces the one waiting on a restore runs after a promote
// queued between them: the promote must not start the app either.
func TestPromoteBeforeTheReplacementDeployStartsNothing(t *testing.T) {
	t.Parallel()
	w, api, a, _, _ := restoreWorld(t)
	ctx := context.Background()
	w.orch.SetUpgradeHeld(true)
	_, err := w.orch.deployAfter(ctx, api.ID, "", []string{w.emptyRestore(t, a)})
	must(t, err)
	p := w.startPromote(t, "    api:\n      image: busybox:1\n")
	d, err := w.orch.Deploy(ctx, api.ID)
	must(t, err)
	w.orch.SetUpgradeHeld(false)
	got := w.ended(t, p.ID)
	w.ended(t, d.ID)
	if got.State != job.Failed || !strings.Contains(got.Error, notStartedSaid) {
		t.Errorf("promote = %s %q", got.State, got.Error)
	}
	if n := w.calls("Create"); n != 0 {
		t.Errorf("containers created = %d, want none", n)
	}
}

// A live deploy is not refused by its own restores once a later good restore
// did their work.
func TestDeployPassesItsOwnRestoreMadeGoodLater(t *testing.T) {
	t.Parallel()
	w, api, a, _, _ := restoreWorld(t)
	ctx := context.Background()
	w.orch.SetUpgradeHeld(true)
	d, err := w.orch.deployAfter(ctx, api.ID, "", []string{w.emptyRestore(t, a)})
	must(t, err)
	w.restored(t, a, job.Done, time.Now())
	w.fake.RunDetail = &docker.Detail{Running: true, Health: "healthy", Networks: map[string]string{"n": "10.0.0.7"}}
	w.orch.SetUpgradeHeld(false)
	if got := w.ended(t, d.ID); got.State != job.Done {
		t.Errorf("deploy = %s %q", got.State, got.Error)
	}
}

// A cron has no container between runs, so a restore gives it no deploy of its
// own: the refused deploy of a tile on the same volume holds it back.
func TestCronWaitsWithTheRefusedDeployOnItsVolume(t *testing.T) {
	t.Parallel()
	for name, lift := range map[string]func(t *testing.T, w *world, r Tile, a store.Volume){
		"a person deploys r": func(t *testing.T, w *world, r Tile, _ store.Volume) {
			w.fake.RunDetail = &docker.Detail{Running: true, Health: "healthy", Networks: map[string]string{"n": "10.0.0.7"}}
			j, err := w.orch.Deploy(WithActor(context.Background(), "u1", ""), r.ID)
			must(t, err)
			if got := w.ended(t, j.ID); got.State != job.Done {
				t.Fatalf("deploy = %s %q", got.State, got.Error)
			}
		},
		"a good restore": func(t *testing.T, w *world, _ Tile, a store.Volume) {
			w.restored(t, a, job.Done, time.Now())
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			ctx := context.Background()
			r := w.tile(t, "r", true)
			a, b := w.plain(t, "a"), w.plain(t, "b")
			w.mounted(t, r, a)
			cron := func(name string, v store.Volume) Tile {
				c, err := w.orch.CreateTile(ctx, Tile{
					StackID: w.stack, EnvironmentID: w.env, Name: name,
					Kind: tile.Cron, Schedule: "* * * * *", ImageRef: "busybox:1",
				})
				must(t, err)
				w.mounted(t, c, v)
				return c
			}
			rc, other := cron("rc", a), cron("other", b)
			refused := func(restores ...string) {
				at := time.Now().Add(-time.Minute)
				p, err := json.Marshal(tileJob{TileID: r.ID, Restores: restores})
				must(t, err)
				must(t, w.st.Jobs.Create(ctx, store.Job{
					ID: uuid.NewString(), Kind: string(kindDeploy), State: job.Failed, Payload: string(p),
					LockSet: store.StringList{r.ID}, CreatedAt: at, FinishedAt: &at,
				}))
			}
			gate := func(c Tile) error { return w.orch.runGateTile(withRanFirst(ctx, time.Now()), c.ID) }
			// only the other volume failed: a deploy carries the whole env's
			refused(w.emptyRestore(t, b))
			if err := gate(rc); err != nil {
				t.Errorf("rc, another volume failed: %v", err)
			}
			refused(w.emptyRestore(t, a))
			if err := gate(rc); err == nil || !strings.Contains(err.Error(), "The restore of a failed.") {
				t.Errorf("rc = %v, want the refusal", err)
			}
			if err := gate(other); err != nil {
				t.Errorf("the cron on another volume: %v", err)
			}
			lift(t, w, r, a)
			if err := gate(rc); err != nil {
				t.Errorf("rc after it: %v", err)
			}
		})
	}
}

// rebuilt restores the env as after a lost server and waits for every deploy
// and restore it queued: all must end done.
func (w *world) rebuilt(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	ts, err := w.orch.tiles.List(ctx, w.env)
	must(t, err)
	before := time.Now()
	_, _, err = w.orch.restoreThenDeploy(ctx, w.env, ts)
	must(t, err)
	js, err := w.st.Jobs.ListByState(ctx)
	must(t, err)
	slices.SortFunc(js, func(a, b store.Job) int { return a.CreatedAt.Compare(b.CreatedAt) })
	for _, j := range js {
		if j.CreatedAt.Before(before) || j.Kind != string(kindDeploy) && j.Kind != string(kindRestore) {
			continue
		}
		if got := w.ended(t, j.ID); got.State != job.Done {
			t.Errorf("%s %s = %s %q", j.Kind, j.Payload, got.State, got.Error)
		}
	}
}

// The database deploys before its dump is loaded, while the app that uses it
// already waits on that dump: the app's waiting deploy must not stop it.
func TestRebuildOfADatabaseAndItsAppRuns(t *testing.T) {
	t.Parallel()
	r := newBranchRig(t)
	ctx := context.Background()
	_, err := r.orch.engines.Container(r.node(t, ctx), r.pg) // declares the data volume
	must(t, err)
	v, err := r.orch.dataVolume(ctx, r.pg)
	must(t, err)
	r.dumpOf(t, v)
	r.rebuilt(t)
}

func TestRebuildOfTwoAppsOnOneVolumeRuns(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	one, two := w.tile(t, "one", false), w.tile(t, "two", false)
	v := w.plain(t, "a")
	w.mounted(t, one, v)
	w.mounted(t, two, v)
	w.archived(t, v)
	w.fake.RunDetail = &docker.Detail{Running: true, Health: "healthy", Networks: map[string]string{"n": "10.0.0.7"}}
	w.rebuilt(t)
}

// Another tile's deploy that is still queued counts once one of its restores
// has failed: a deploy may run past it before it is refused itself.
func TestLiveDeployOfAnotherTileCountsOnceItsRestoreFailed(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		state   string
		refused bool
	}{
		"failed":     {job.Failed, true},
		"cancelled":  {job.Cancelled, true},
		"queued":     {job.Queued, false},
		"running":    {job.Running, false},
		"superseded": {job.Superseded, false}, // the newer one may still be queued
		"row gone":   {"", true},              // the lookup fails
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			ctx := context.Background()
			api, other := w.tile(t, "api", true), w.tile(t, "other", true)
			a := w.plain(t, "a")
			w.mounted(t, api, a)
			w.mounted(t, other, a)
			w.orch.SetUpgradeHeld(true)
			rid, at := uuid.NewString(), time.Now()
			if c.state != "" {
				must(t, w.st.Jobs.Create(ctx, store.Job{
					ID: rid, Kind: string(kindRestore), State: c.state, Payload: `{"target_volume_id":"` + a.ID + `"}`,
					CreatedAt: at,
				}))
			}
			p, err := json.Marshal(tileJob{TileID: other.ID, Restores: []string{rid}})
			must(t, err)
			must(t, w.st.Jobs.Create(ctx, store.Job{
				ID: uuid.NewString(), Kind: string(kindDeploy), State: job.Queued, Payload: string(p),
				LockSet: store.StringList{other.ID}, CreatedAt: at,
			}))
			err = w.orch.runGateTile(withRanFirst(ctx, time.Now()), api.ID)
			if got := err != nil; got != c.refused {
				t.Errorf("api = %v, want refused %v", err, c.refused)
			}
		})
	}
}

// The 30 day sweep keeps restores and refused deploys: a refusal reads them.
func TestPruneKeepsWhatARefusalReads(t *testing.T) {
	t.Parallel()
	for name, mark := range map[string]string{"half written": `,"half_written":true`, "not written": ""} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			ctx := context.Background()
			api := w.tile(t, "api", true)
			a := w.plain(t, "a")
			w.mounted(t, api, a)
			at := time.Now().Add(-40 * 24 * time.Hour)
			rid := w.oldRow(t, kindRestore, job.Failed, `{"target_volume_id":"`+a.ID+`"`+mark+`}`, "volume:"+a.ID, at)
			p, err := json.Marshal(tileJob{TileID: api.ID, Restores: []string{rid}})
			must(t, err)
			w.oldRow(t, kindDeploy, job.Failed, string(p), api.ID, at.Add(time.Second))
			gate := func() error { return w.orch.runGateTile(withRanFirst(ctx, time.Now()), api.ID) }
			before := gate()
			if before == nil {
				t.Fatal("no refusal to start with")
			}
			w.orch.pruneOld(ctx)
			if after := gate(); after == nil || after.Error() != before.Error() {
				t.Errorf("refusal = %v, was %v", after, before)
			}
		})
	}
}

// oldRow is a job that ended at at.
func (w *world) oldRow(t *testing.T, kind jobs.Kind, state, payload, lock string, at time.Time) string {
	t.Helper()
	id := uuid.NewString()
	must(t, w.st.Jobs.Create(context.Background(), store.Job{
		ID: id, Kind: string(kind), State: state, Payload: payload,
		LockSet: store.StringList{lock}, CreatedAt: at, StartedAt: &at, FinishedAt: &at,
	}))
	return id
}

// The good restore that lifted an older bad one outlives the sweep too.
func TestPruneKeepsAGoodRestoreAfterABadOne(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	api := w.tile(t, "api", true)
	a := w.plain(t, "a")
	w.mounted(t, api, a)
	at := time.Now().Add(-40 * 24 * time.Hour)
	bad := w.oldRow(t, kindRestore, job.Failed, halfWritten, "volume:"+a.ID, at)
	good := w.oldRow(t, kindRestore, job.Done, `{"half_written":false}`, "volume:"+a.ID, at.Add(time.Hour))
	w.oldRow(t, kindRestore, job.Done, `{"half_written":false}`, "volume:"+a.ID, at.Add(2*time.Hour))
	w.orch.pruneOld(ctx)
	for _, id := range []string{bad, good} {
		if _, err := w.st.Jobs.Get(ctx, id); err != nil {
			t.Errorf("restore row pruned: %v", err)
		}
	}
	if err := w.orch.runGateTile(withRanFirst(ctx, time.Now()), api.ID); err != nil {
		t.Errorf("api = %v, want it allowed", err)
	}
}

// When the rows to keep cannot be read, the sweep deletes none.
func TestPruneDeletesNoJobsWhenItCannotReadThem(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	old := w.oldRow(t, kindStop, job.Failed, "{}", "x", time.Now().Add(-40*24*time.Hour))
	must(t, w.st.Jobs.Create(ctx, store.Job{ID: "broken", Kind: string(kindStop), State: job.Done, Payload: "{}", CreatedAt: time.Now()}))
	_, err := w.st.DB().ExecContext(ctx, `UPDATE jobs SET created_at = 'x' WHERE id = 'broken'`)
	must(t, err)
	w.orch.pruneOld(ctx)
	if _, err := w.st.Jobs.Get(ctx, old); err != nil {
		t.Errorf("job pruned: %v", err)
	}
}

// Backups of a half restored volume push no good one out.
func TestBackupOfAHalfRestoredVolumePrunesNothing(t *testing.T) {
	t.Parallel()
	w, _, a, _, _ := restoreWorld(t)
	ctx := context.Background()
	local, err := w.orch.localDest(ctx)
	must(t, err)
	prefix := backup.Prefix(w.org, a.ID, "") + "/old"
	old := filepath.Join(local.Endpoint, prefix, "20200101-000000-a.tar.gz.age")
	must(t, os.MkdirAll(filepath.Dir(old), 0o755))
	must(t, os.WriteFile(old, nil, 0o600))
	w.restored(t, a, job.Failed, time.Now())
	sub, err := w.orch.subject(ctx, a, "")
	must(t, err)
	_, err = w.orch.backup.Backup(ctx, sub, fbackup.Spec{Dest: local, Prefix: prefix, Trigger: "manual", Keep: 1}, io.Discard)
	must(t, err)
	if _, err := os.Stat(old); err != nil {
		t.Errorf("the good archive: %v", err)
	}
}

// A rebuild takes the newest backup from before the volume was half restored,
// and with none of those it starts nothing and says why.
func TestRebuildSkipsBackupsOfAHalfRestoredVolume(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		brokenAgo time.Duration // lostVolume's good run is an hour old
		want      string        // the run restored, "" for none
	}{
		"an older good one": {30 * time.Minute, "r-data"},
		"only bad ones":     {2 * time.Hour, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			ctx := context.Background()
			app := w.tile(t, "app", false)
			v := lostVolume(t, w)
			w.restored(t, v, job.Failed, time.Now().Add(-c.brokenAgo))
			must(t, w.st.BackupRuns.Create(ctx, store.BackupRun{
				ID: "r-bad", Kind: "volume", VolumeID: &v.ID, DestID: "d", Status: backup.Done,
				ObjectKey: "bad.tar.gz.age", CreatedAt: time.Now().Add(-10 * time.Minute),
			}))
			w.orch.SetUpgradeHeld(true)
			_, _, err := w.orch.restoreThenDeploy(ctx, w.env, []Tile{app})
			rs := queuedOf(t, w, kindRestore, `"run_id"`)
			deploys := len(queuedOf(t, w, kindDeploy, app.ID))
			if c.want != "" {
				must(t, err)
				if len(rs) != 1 || !strings.Contains(rs[0].Payload, c.want) {
					t.Errorf("restores = %+v, want one of %s", rs, c.want)
				}
				return
			}
			if len(rs) != 0 || deploys != 0 || err == nil {
				t.Errorf("restores %d, deploys %d, err %v; want none and an error", len(rs), deploys, err)
			}
			ps, err := w.orch.Problems(ctx)
			must(t, err)
			if !slices.ContainsFunc(ps, func(p Problem) bool {
				return p.Key == "rebuildfailed."+w.env && strings.Contains(p.Message, "half restored")
			}) {
				t.Errorf("problems = %+v", ps)
			}
		})
	}
}
