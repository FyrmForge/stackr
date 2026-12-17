package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/dockerfake"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/move"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/promote"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

func waitMovePhase(t *testing.T, n *pmFix, id, phase string) store.EnvMove {
	t.Helper()
	for range 500 {
		if got, _ := n.st.Moves.Get(context.Background(), id); got.Phase == phase {
			return got
		}
		time.Sleep(10 * time.Millisecond)
	}
	got, _ := n.st.Moves.Get(context.Background(), id)
	t.Fatalf("move %s = %+v, want phase %s", id, got, phase)
	return got
}

func waitingMoveJob(t *testing.T, n *pmFix, m EnvMove) store.Job {
	t.Helper()
	why := "elevated access: web host:/srv/media:/media:ro"
	b, _ := json.Marshal(moveJob{MoveID: m.ID, EnvID: m.EnvID})
	j := store.Job{ID: uuid.NewString(), Kind: string(kindMoveEnv), State: job.Waiting, WaitingParam: &why,
		LockSet: store.StringList{"env:" + m.EnvID}, Payload: string(b), CreatedAt: time.Now().UTC()}
	must(t, n.st.Jobs.Create(context.Background(), j))
	return j
}

// A parked move the user cancels is ended by a normal move job under the
// move's locks, and a Try again right after the cancel never runs it on: the
// env stays on the old node with its data.
func TestCancelOfAParkedMoveThenTryAgainEndsRolledBackOnTheOldNode(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := hostMountRig(t, true)
	m := n.seedMove(t, "mc1", n.dev.ID, move.Syncing, true)
	n.orch.upgrading.Store(true) // hold the queue
	j := waitingMoveJob(t, n, m)
	must(t, n.orch.CancelJob(ctx, j.ID))
	_, _ = n.orch.RetryEnvMove(ctx, n.admin, n.dev.ID) // a conflict when the cancel's own job is queued first
	n.orch.upgrading.Store(false)
	n.orch.resumeMoves(ctx) //nolint:errcheck // queues nothing when a job is live
	got := waitMovePhase(t, n, m.ID, move.RolledBack)
	if got.Error != "the move was cancelled" {
		t.Fatalf("row = %+v", got)
	}
	if e, _ := n.orch.envs.Get(ctx, n.dev.ID); e.NodeID != n.ctl.ID {
		t.Fatalf("env on %q, want the old node", e.NodeID)
	}
	time.Sleep(200 * time.Millisecond)
	if got, _ = n.st.Moves.Get(ctx, m.ID); got.Phase != move.RolledBack {
		t.Fatalf("a second run moved it on: %+v", got)
	}
	if n.orch.moveCancelled(ctx, m.ID) {
		t.Fatal("the cancel mark is still there")
	}
}

// A Try again that slips in before the cancel's own job finds the mark and
// performs the cancel itself, under the move's locks; the mark is gone after.
func TestTryAgainAfterACancelMarkDoesTheCancel(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := hostMountRig(t, true)
	m := n.seedMove(t, "mc2", n.dev.ID, move.Syncing, true)
	n.orch.markCancelled(ctx, m.ID)
	if err := n.orch.runMove(ctx, &jobs.Run{Log: io.Discard}, moveJob{MoveID: m.ID, EnvID: n.dev.ID}); err != nil && !strings.Contains(err.Error(), "cancel") {
		t.Fatalf("err = %v", err)
	}
	got, _ := n.st.Moves.Get(ctx, m.ID)
	if got.Phase != move.RolledBack || n.orch.moveCancelled(ctx, m.ID) {
		t.Fatalf("row = %+v mark = %t", got, n.orch.moveCancelled(ctx, m.ID))
	}
	if e, _ := n.orch.envs.Get(ctx, n.dev.ID); e.NodeID != n.ctl.ID {
		t.Fatalf("env on %q", e.NodeID)
	}
}

// The payload of a retried copy back names "<id>-back": cancelling it, while it
// ran or while it was queued, writes the stop mark, and a restart queues
// nothing for it.
func TestCancelOfARetriedCopyBackStopsItForGood(t *testing.T) {
	t.Parallel()
	for _, running := range []bool{true, false} {
		ctx := context.Background()
		n, _, back := heldBackRig(t, move.Final)
		if running {
			// what runMove does once a cancelled run returned, for the payload "<id>-back"
			sentinel := context.Canceled
			if _, err := n.orch.cancelMove(ctx, n.orch.moveFlow(), back.ID, io.Discard, EnvMove{}, sentinel); err != sentinel {
				t.Fatalf("the job's own error was replaced: %v", err) // else the job ends done, not cancelled
			}
		} else {
			n.orch.upgrading.Store(true)
			j, err := n.orch.enqueueMoveWas(ctx, back, "", "", nil)
			must(t, err)
			must(t, n.orch.CancelJob(ctx, j.ID))
		}
		if !n.orch.moveStopped(ctx, back.ID) {
			t.Fatalf("running=%t: no stop mark", running)
		}
		n.orch.upgrading.Store(false)
		before := moveJobs(t, n)
		must(t, n.orch.resumeMoves(ctx))
		if after := moveJobs(t, n); after != before {
			t.Fatalf("running=%t: a restart queued %d job(s)", running, after-before)
		}
	}
}

// A stack pin whose sibling env is left unfinished by a move (its placement
// already names the target, it still sits on the old node) must not be
// committed by a bare promote of another env.
func TestStackPinWithAnUnfinishedSiblingMoveRefusesABarePromote(t *testing.T) {
	t.Parallel()
	r := newRehomeRig(t, "pin: w1pl\n", "")
	ctx := context.Background()
	r.tile(t, r.prod)
	r.volume(t, r.prod, false)
	prod := r.env(t, r.prod.ID)
	must(t, r.st.Environments.SetPlacement(ctx, prod.ID, r.w1pl.ID)) // a failed move left it so; it runs on the old node
	must(t, r.st.Moves.Create(ctx, EnvMove{ID: "mr4", EnvID: prod.ID, FromNode: prod.NodeID, ToNode: "w1", Live: true, Phase: move.Starting, StartedAt: time.Now().UTC()}))
	j, err := r.orch.Promote(ctx, adminP(), r.dev.ID, r.rel)
	t.Logf("promote err: %v", err)
	if err == nil {
		j = r.wait(t, j)
		t.Logf("job %s %q", j.State, j.Error)
		if j.State == job.Done {
			t.Fatalf("a bare promote committed the pin: %s", j.State)
		}
	}
	st, err := r.st.Stacks.Get(ctx, r.stack)
	must(t, err)
	if st.PlacementID != nil {
		t.Fatalf("the stack pin was written: %v", *st.PlacementID)
	}
}

// A review of an old Move and promote says what its own move did, not what a
// later move of the env is doing; a sibling env that is gone is skipped.
func TestPromoteMoveStatusUsesItsOwnMoveRowAndSkipsAGoneRow(t *testing.T) {
	t.Parallel()
	r, _ := queuedPromoteMove(t)
	ctx := context.Background()
	ms, err := r.st.Moves.ListByEnv(ctx, r.prod.ID)
	must(t, err)
	old := ms[0]
	now := time.Now().UTC()
	old.Phase, old.FinishedAt, old.Error = move.RolledBack, &now, "the first problem"
	must(t, r.st.Moves.Update(ctx, old))
	must(t, r.st.Moves.Create(ctx, EnvMove{ID: "later", EnvID: r.prod.ID, FromNode: old.FromNode, ToNode: old.ToNode, Live: true, Phase: move.Syncing, StartedAt: now.Add(time.Minute)}))
	st, err := r.orch.PromoteMoveStatus(ctx, r.prod.ID, r.rel)
	must(t, err)
	if st == nil || len(st.Envs) != 1 || st.Envs[0].State != RunsOnFailed || !strings.Contains(st.Envs[0].Reason, "first problem") {
		t.Fatalf("status = %+v", st)
	}
	_, err = r.st.DB().Exec(`PRAGMA foreign_keys=OFF`)
	must(t, err)
	_, err = r.st.DB().Exec(`DELETE FROM env_moves WHERE id = ?`, old.ID)
	must(t, err)
	if _, err := r.orch.PromoteMoveStatus(ctx, r.prod.ID, r.rel); err != nil {
		t.Fatalf("a missing row broke the status: %v", err)
	}
}

// A plain promote of an env whose move has a job queues behind it; one whose
// move has none (stuck) is refused.
func TestPlainPromoteQueuesBehindALiveMoveAndRefusesAStuckOne(t *testing.T) {
	t.Parallel()
	r, _ := queuedPromoteMove(t)
	ctx := context.Background()
	if _, err := r.orch.Promote(ctx, adminP(), r.prod.ID, r.rel); err != nil {
		t.Fatalf("a plain promote behind a live move: %v", err)
	}
	js, err := r.st.Jobs.ListByState(ctx, "queued", "waiting")
	must(t, err)
	for _, j := range js {
		if j.Kind == string(kindMoveEnv) {
			must(t, r.orch.jobRows.Finish(ctx, j, job.Failed, "gone")) // the move has no job any more
		}
	}
	if _, err := r.orch.Promote(ctx, adminP(), r.prod.ID, r.rel); err == nil {
		t.Fatal("a plain promote of an env with a stuck move was queued")
	}
}

// An env that reads empty while a first deploy is still pulling keeps its
// node: the pin waits for the live job.
func TestEmptyEnvWithALiveJobIsNotRehomed(t *testing.T) {
	t.Parallel()
	r := newPinMoveRig(t, "", "")
	ctx := context.Background()
	r.tile(t, r.prod)
	b, _ := json.Marshal(tileJob{})
	j := store.Job{ID: uuid.NewString(), Kind: string(kindDeploy), State: job.Running, LockSet: store.StringList{"env:" + r.prod.ID}, Payload: string(b), CreatedAt: time.Now().UTC()}
	must(t, r.st.Jobs.Create(ctx, j))
	_, err := r.orch.MoveEnvToPlacement(ctx, testAdmin(), r.prod.ID, r.w1pl.Name, "")
	if _, ok := errs.IsConflict(err); !ok || r.env(t, r.prod.ID).NodeID == "w1" {
		t.Fatalf("err = %v, node %q: the env was moved under a live job", err, r.env(t, r.prod.ID).NodeID)
	}
	must(t, r.orch.jobRows.Finish(ctx, j, job.Done, ""))
	if _, err = r.orch.MoveEnvToPlacement(ctx, testAdmin(), r.prod.ID, r.w1pl.Name, ""); err != nil {
		t.Fatal(err)
	}
	if r.env(t, r.prod.ID).NodeID != "w1" {
		t.Fatalf("node %q after the job ended", r.env(t, r.prod.ID).NodeID)
	}
}

// The promote's pin write takes only envs with nothing on them: a sibling
// that filled up between the plan and the write is refused, not moved.
func TestPromotePinWriteNeverMovesAFilledSibling(t *testing.T) {
	t.Parallel()
	n := newPMFix(t)
	ctx := context.Background()
	n.fill(t, n.dev)
	n.placement(t, "pw", "w1")
	err := n.orch.setPlacing(ctx, promote.PlacementWrite{Scope: ScopeStack, ScopeID: n.stack, Field: "pin", Refs: []string{"pw"}})
	if err == nil {
		t.Fatal("a filled env was moved by a promote's pin write")
	}
	if js, _ := n.st.Jobs.ListTouching(ctx, []string{n.devT.ID}, string(kindMoveEnv), 10); len(js) != 0 {
		t.Fatalf("%d move jobs queued", len(js))
	}
}

// A restart while a Move and promote's move runs: the runner puts the move job
// back to queued in its old place, so the promote that waits for it does not
// run first and fail. The move ends done, then the promote runs once.
func TestRestartDuringMoveAndPromoteResumesTheMoveAheadOfThePromote(t *testing.T) {
	t.Parallel()
	r, pj := queuedPromoteMove(t)
	ctx := context.Background()
	r.orch.jobs.Close() // the process dies
	js, err := r.st.Jobs.ListByState(ctx, "queued", "waiting")
	must(t, err)
	var mj store.Job
	for _, j := range js {
		if j.Kind == string(kindMoveEnv) {
			mj = j
		}
	}
	if mj.ID == "" {
		t.Fatal("no move job")
	}
	mj.State = job.Running
	must(t, r.st.Jobs.Update(ctx, mj)) // it was running when the panel died
	r.orch.upgrading.Store(false)
	rn := jobs.New(r.orch.jobRows, r.orch.handlers(), t.TempDir(), jobs.Options{
		Unpooled: map[jobs.Kind]bool{kindPromote: true, kindDeploy: true},
		Uncapped: map[jobs.Kind]bool{kindMoveEnv: true},
		Resume:   r.orch.moveJobResumes,
		Ended:    r.orch.jobEnded,
	})
	must(t, rn.Start(ctx))
	t.Cleanup(rn.Close)
	if got, _ := r.orch.GetJob(ctx, mj.ID); got.State == job.Failed {
		t.Fatalf("the move job was failed by the restart: %q", got.Error)
	}
	must(t, r.orch.resumeMoves(ctx))
	if p := r.wait(t, pj); p.State != job.Done {
		t.Fatalf("promote = %s %q", p.State, p.Error)
	}
	ms, _ := r.st.Moves.ListByEnv(ctx, r.prod.ID)
	if len(ms) != 1 || ms[0].Phase != move.Done {
		t.Fatalf("moves = %+v", ms)
	}
	if n := moveJobs(t, r.twoNodes); n != 1 {
		t.Fatalf("move jobs = %d, want the one that was resumed", n)
	}
}

// An env left with an unfinished move takes no pin change at any scope: the
// placement would be written with no move, and the move's finish would undo it.
func TestPinChangeRefusedWhileAMoveIsUnfinished(t *testing.T) {
	t.Parallel()
	r := newRehomeRig(t, "", "")
	ctx := context.Background()
	r.tile(t, r.prod)
	r.volume(t, r.prod, false)
	prod := r.env(t, r.prod.ID)
	must(t, r.st.Environments.SetPlacement(ctx, prod.ID, r.w1pl.ID)) // the failed move set it; the env runs on the old node
	must(t, r.st.Moves.Create(ctx, EnvMove{ID: "mr1", EnvID: prod.ID, FromNode: prod.NodeID, ToNode: "w1", Live: true, Phase: move.Starting, StartedAt: time.Now().UTC()}))
	if err := r.orch.SetPin(ctx, adminP(), ScopeEnv, prod.ID, ""); err == nil {
		t.Fatal("an env pin was cleared beside an unfinished move")
	}
	if err := r.orch.SetPin(ctx, adminP(), ScopeEnv, prod.ID, "w1pl"); err == nil {
		t.Fatal("an env pin was set beside an unfinished move")
	}
	st, _ := r.st.Stacks.Get(ctx, r.stack)
	if got := r.env(t, prod.ID); got.PlacementID != r.w1pl.ID {
		t.Fatalf("after the env pins: placement %s", got.PlacementID)
	}
	if got := r.env(t, prod.ID); got.PlacementID != r.w1pl.ID || got.NodeID != prod.NodeID {
		t.Fatalf("env = placement %s node %s", got.PlacementID, got.NodeID)
	}
	err := r.orch.SetPin(ctx, adminP(), ScopeStack, st.ID, r.w1pl.Name)
	if err == nil || !strings.Contains(err.Error(), "has not finished") {
		t.Fatalf("stack pin beside an unfinished move = %v", err)
	}
}

// A stuck move says where the env is recorded to run and whether it is down,
// and a rollback that failed the same way is said once.
func TestStuckMoveSaysWhereItRunsAndSaysTheCauseOnce(t *testing.T) {
	t.Parallel()
	n := newPMFix(t)
	ctx := context.Background()
	n.fill(t, n.dev)
	m := n.seedMove(t, "mst1", n.dev.ID, move.Starting, true)
	m.Error = "deploy web: Error response from daemon: boom; rollback: deploy web: Error response from daemon: boom"
	if got := n.orch.PlacementWording(ctx, "the copy of pg-data broke off (rsync exit 137)"); got != "the copy of pg-data broke off" {
		t.Fatalf("wording = %q", got)
	}
	must(t, n.st.Moves.Update(ctx, m))
	v, err := n.orch.RunsOn(ctx, ScopeEnv, n.dev.ID)
	must(t, err)
	if v.State != RunsOnStuck || v.Still == "" || strings.Count(v.Reason, "boom") != 1 || strings.Contains(v.Reason, "Error response") {
		t.Fatalf("view = %+v", v)
	}
	// a cron tile has no container between its runs: the env still runs
	for _, f := range []*dockerfake.Fake{n.ctlFake, n.wFake} {
		for i := range f.Containers {
			f.Containers[i].State = "running"
		}
	}
	must(t, n.st.Tiles.Create(ctx, store.Tile{ID: "nightly", StackID: n.stack, EnvironmentID: n.dev.ID, Name: "nightly", Slug: "nightly", Kind: tile.Cron, UpdatePolicy: "manual"}))
	if c, err := n.orch.RunsOn(ctx, ScopeEnv, n.dev.ID); err != nil || c.Still != v.Still || c.Stopped {
		t.Fatalf("with a cron tile beside it: %+v, %v", c, err)
	}
}

// The cancel of a move takes the cancelled job's place in the queue: with
// several moves queued on the same nodes it runs before them, so its env is
// started again at once and not after the others.
func TestCancelJobKeepsThePlaceOfTheCancelledMove(t *testing.T) {
	t.Parallel()
	r := newPinMoveRig(t, "", "")
	ctx := context.Background()
	envs := []Environment{r.n().dev, r.prod, r.qa}
	for _, e := range envs {
		r.volume(t, e, false)
	}
	r.orch.upgrading.Store(true) // hold the queue
	var js []Job
	for _, e := range envs {
		j, err := r.orch.MoveEnvToPlacement(ctx, testAdmin(), e.ID, r.w1pl.Name, e.Slug)
		must(t, err)
		js = append(js, j)
		time.Sleep(5 * time.Millisecond)
	}
	// the first move took its steps: its env stopped
	var first moveJob
	must(t, json.Unmarshal([]byte(js[0].Payload), &first))
	m, err := r.st.Moves.Get(ctx, first.MoveID)
	must(t, err)
	m.Phase = move.Final
	must(t, r.st.Moves.Update(ctx, m))
	must(t, r.orch.CancelJob(ctx, js[0].ID))
	r.orch.upgrading.Store(false)
	r.orch.jobs.Wake()
	var started []time.Time
	var cancelJob store.Job
	for range 600 {
		all, _ := r.st.Jobs.ListByState(ctx, "queued", "running", "done", "failed", "cancelled")
		started, cancelJob = nil, store.Job{}
		for _, j := range all {
			if j.Kind != string(kindMoveEnv) || j.ID == js[0].ID {
				continue
			}
			var p moveJob
			_ = json.Unmarshal([]byte(j.Payload), &p)
			if p.MoveID == first.MoveID {
				cancelJob = j
			} else if j.StartedAt != nil {
				started = append(started, *j.StartedAt)
			}
		}
		if len(started) == 2 && cancelJob.StartedAt != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if cancelJob.ID == "" || cancelJob.StartedAt == nil || len(started) != 2 {
		t.Fatalf("cancel job %+v, other starts %v", cancelJob, started)
	}
	for _, s := range started {
		if s.Before(*cancelJob.StartedAt) {
			t.Fatalf("a queued move started before the cancel of the running one: %v < %v", s, cancelJob.StartedAt)
		}
	}
}

// A move that ended by itself (rolled back) while its owner pressed cancel is
// still settled: the placement goes back and the finish audit row is written,
// whatever the state of the context moveTail is handed.
func TestMoveTailSettlesAnEndedMoveOnACancelledContext(t *testing.T) {
	t.Parallel()
	r, _ := queuedPromoteMove(t)
	ctx := context.Background()
	js, err := r.st.Jobs.ListByState(ctx, "queued", "waiting")
	must(t, err)
	var p moveJob
	for _, j := range js {
		if j.Kind == string(kindMoveEnv) {
			must(t, json.Unmarshal([]byte(j.Payload), &p))
		}
	}
	m, err := r.st.Moves.Get(ctx, p.MoveID)
	must(t, err)
	now := time.Now().UTC()
	m.Phase, m.FinishedAt = move.RolledBack, &now
	must(t, r.st.Moves.Update(ctx, m))
	if r.env(t, r.prod.ID).PlacementID != r.w1pl.ID {
		t.Fatal("the placement was not on the target before the tail")
	}
	cctx, cancel := context.WithCancelCause(ctx)
	cancel(jobs.ErrCancelled)
	_ = r.orch.moveTail(cctx, p, m, errors.New("the move failed"))
	if r.env(t, r.prod.ID).PlacementID == r.w1pl.ID {
		t.Error("the placement stays on the target")
	}
	if got := finishEvents(t, r.twoNodes); got != 1 {
		t.Errorf("finish audit rows = %d, want 1", got)
	}
}

// A promote queued before a move runs first and is not refused for the move
// that was queued after it.
func TestPromoteQueuedBeforeAMoveRunsBeforeIt(t *testing.T) {
	t.Parallel()
	r := newPinMoveRig(t, "", "")
	ctx := context.Background()
	r.volume(t, r.prod, false)
	r.orch.upgrading.Store(true)
	pj, err := r.orch.Promote(ctx, adminP(), r.prod.ID, r.rel)
	must(t, err)
	mj, err := r.orch.MoveEnvToPlacement(ctx, testAdmin(), r.prod.ID, r.w1pl.Name, r.prod.Slug)
	must(t, err)
	r.orch.upgrading.Store(false)
	r.orch.jobs.Wake()
	if p := r.wait(t, pj); p.State != job.Done {
		t.Fatalf("promote = %s %q", p.State, p.Error)
	}
	if m := r.wait(t, mj); m.State != job.Done {
		t.Fatalf("move = %s %q", m.State, m.Error)
	}
}

// The ask a refused move leaves never approves itself, not even for a server
// admin: the admin approves it on purpose under Host access.
func TestAccessAskOfARefusedMoveStaysWaitingForAnAdmin(t *testing.T) {
	t.Parallel()
	ctx := WithActor(context.Background(), "u-admin", "")
	n := hostMountRig(t, false)
	if _, err := n.orch.MoveEnvToPlacement(ctx, n.admin, n.dev.ID, "pw", "dev"); err == nil {
		t.Fatal("the move was not refused")
	}
	pending := n.pendingGrant(t) // fails when the job approved it by itself
	g, err := n.orch.HostGrant(ctx, n.stack)
	must(t, err)
	if len(g.Lines) != 0 {
		t.Fatalf("the grant changed by itself: %v", g.Lines)
	}
	_, err = n.orch.ApproveHostGrant(ctx, n.stack, "u-admin", pending, nil)
	must(t, err)
	j, err := n.orch.MoveEnvToPlacement(ctx, n.admin, n.dev.ID, "pw", "dev")
	must(t, err)
	if j = n.wait(t, j); j.State != job.Done {
		t.Fatalf("move after the approval = %s %q", j.State, j.Error)
	}
}

// The cancel of a running move is durable before CancelJob answers: a restart
// before the handler returns rolls the move back, never runs it on. The copy
// helper winds down slowly, so the handler's own marks come much later.
func TestCancelOfARunningMoveIsDurableBeforeTheHandlerReturns(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := hostMountRig(t, true)
	n.ctlFake.WaitBlock, n.ctlFake.WaitLinger, n.ctlFake.RunID = true, 3*time.Second, "h1"
	n.wFake.RunID = "h2"
	must(t, n.orch.grantLines(ctx, n.stack, "u-admin", mustMissing(t, n)))
	j, err := n.orch.MoveEnvToPlacement(ctx, n.admin, n.dev.ID, "pw", "dev")
	must(t, err)
	for range 500 {
		if strings.Contains(strings.Join(callNames(n.ctlFake), " "), "Wait(") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(strings.Join(callNames(n.ctlFake), " "), "Wait(") {
		t.Fatal("the move never reached its copy")
	}
	var p moveJob
	must(t, json.Unmarshal([]byte(j.Payload), &p))
	must(t, n.orch.CancelJob(ctx, j.ID))
	if !n.orch.moveCancelled(ctx, p.MoveID) {
		t.Fatal("no cancelled mark when CancelJob answered")
	}
	cur, _ := n.orch.jobRows.Get(ctx, j.ID)
	if n.orch.moveJobResumes(cur) {
		t.Fatal("a restart would resume the cancelled move")
	}
}

// The same for a copy back, whichever row the payload names: its stop mark is
// there when the cancel is accepted, so a restart does not resume it, and the
// mark goes again when the cancel is refused.
func TestCancelOfARunningCopyBackMarksItBeforeTheCancel(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n, m, back := heldBackRig(t, move.Final)
	for _, id := range []string{back.ID, m.ID} {
		jid := (&pmFix{twoNodes: n}).seedJob(t, EnvMove{ID: id, EnvID: m.EnvID}, job.Running, nil)
		undo, err := n.orch.markMoveCancel(ctx, jid)
		must(t, err)
		if !n.orch.moveStopped(ctx, back.ID) {
			t.Fatalf("payload %s: no stop mark", id)
		}
		cur, _ := n.orch.jobRows.Get(ctx, jid)
		if n.orch.moveJobResumes(cur) {
			t.Fatalf("payload %s: a restart would resume the copy back", id)
		}
		undo()
		if n.orch.moveStopped(ctx, back.ID) {
			t.Fatalf("payload %s: the undo left the mark", id)
		}
	}
	// the data is back and the old side is starting: a restart finishes it
	back.Phase = move.Starting
	must(t, n.st.Moves.Update(ctx, back))
	jid := (&pmFix{twoNodes: n}).seedJob(t, EnvMove{ID: back.ID, EnvID: m.EnvID}, job.Running, nil)
	_, err := n.orch.markMoveCancel(ctx, jid)
	must(t, err)
	if n.orch.moveStopped(ctx, back.ID) {
		t.Fatal("a cancel after the data is back would leave the env stopped at a restart")
	}
}

// A cancel the runner refuses leaves no mark, and keeps one that was there.
func TestRefusedCancelLeavesNoMarkAndKeepsAnOld(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := hostMountRig(t, true)
	m := n.seedMove(t, "mk3", n.dev.ID, move.Syncing, true)
	id := n.seedJob(t, m, job.Running, nil) // a row no runner holds: Cancel refuses it
	if err := n.orch.CancelJob(ctx, id); err == nil {
		t.Fatal("the cancel of a job nobody runs was accepted")
	}
	if n.orch.moveCancelled(ctx, m.ID) {
		t.Fatal("a refused cancel left a mark")
	}
	n.orch.markCancelled(ctx, m.ID) // a queued cancel job needs this one
	if err := n.orch.CancelJob(ctx, id); err == nil {
		t.Fatal("the cancel was accepted")
	}
	if !n.orch.moveCancelled(ctx, m.ID) {
		t.Fatal("a refused cancel wiped the mark that was there")
	}
}
