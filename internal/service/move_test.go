package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/authz"
	"github.com/FyrmForge/stackr/internal/mesh"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/move"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// A move row queued before the upgrade is closed by its job, not run: the env
// stays on its node, no container is touched, and the row keeps its phase.
func TestMoveEnvQueuedAsOldRowIsClosed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newTwoNodes(t)
	admin := &Principal{User: User{ID: "u-admin"}, Access: authz.User{ID: "u-admin", Active: true, Admin: true}}

	n.ctlFake.Containers = append(n.ctlFake.Containers, docker.Container{
		ID: "old", Name: "old", State: "running", Image: "nginx:1",
		Labels: map[string]string{tile.LabelTile: n.devT.ID, tile.LabelRole: "replica"},
	})
	n.ctlFake.Details = map[string]docker.Detail{"old": {Running: true}}
	n.wFake.RunID = "new"
	n.wFake.Details = map[string]docker.Detail{"new": {Running: true, Networks: map[string]string{n.dev.Network: "10.209.0.2"}}}

	j, err := n.startMove(admin, n.dev.ID, "w1", false)
	must(t, err)
	if j = n.wait(t, j); j.State != job.Done {
		t.Fatalf("move job = %s %q\nw: %v\nctl: %v", j.State, j.Error, callNames(n.wFake), callNames(n.ctlFake))
	}

	e, err := n.orch.envs.Get(ctx, n.dev.ID)
	must(t, err)
	if e.NodeID != n.ctl.ID {
		t.Errorf("env on %q, want it to stay on the controller", e.NodeID)
	}
	if sawCall(n.ctlFake, "Stop(old)") || sawCall(n.ctlFake, "StopRemove(old)") || sawCall(n.wFake, "Run(") {
		t.Errorf("an old move touched containers: ctl %v, w %v", callNames(n.ctlFake), callNames(n.wFake))
	}
	row := n.moveRow(t, m0ID(t, n))
	if row.Phase != move.Queued || row.FinishedAt == nil || row.Error != fmt.Sprintf(legacyText, move.Queued) {
		t.Errorf("row = phase %q finished %v error %q", row.Phase, row.FinishedAt, row.Error)
	}
	if evs, err := n.orch.SecurityLog(ctx, SecurityFilter{Action: securitylog.MoveStart}); err != nil || len(evs) != 0 {
		t.Errorf("an old move wrote start events: %+v, %v", evs, err)
	}
}

// m0ID is the only move row of the dev env.
func m0ID(t *testing.T, n *twoNodes) string {
	t.Helper()
	ms, err := n.st.Moves.ListByEnv(context.Background(), n.dev.ID)
	must(t, err)
	if len(ms) != 1 {
		t.Fatalf("moves = %d, want 1", len(ms))
	}
	return ms[0].ID
}

// startMove is the move core every move path ends in: begin, then queue.
func (n *twoNodes) startMove(by *Principal, envID, to string, live bool) (Job, error) {
	ctx := context.Background()
	m, err := n.orch.moveFlow().Begin(ctx, move.Request{EnvID: envID, From: n.ctl.ID, To: to, Live: live})
	if err != nil {
		return Job{}, err
	}
	return n.orch.enqueueMove(ctx, m, by.User.ID, by.KeyID)
}

// legacyRow seeds an unfinished format 1 move of the dev env at phase.
func (n *twoNodes) legacyRow(t *testing.T, id, phase string) store.EnvMove {
	t.Helper()
	m := store.EnvMove{ID: id, EnvID: n.dev.ID, FromNode: n.ctl.ID, ToNode: "w1", Phase: phase,
		StartedAt: time.Now().UTC(), Format: store.EnvMoveLegacy}
	must(t, n.st.Moves.Create(context.Background(), m))
	return m
}

// moveJobs counts the move-env jobs queued for one move row.
func (n *twoNodes) moveJobs(t *testing.T, id string) int {
	t.Helper()
	js, err := n.st.Jobs.ListTouching(context.Background(), []string{n.devT.ID}, string(kindMoveEnv), 10)
	must(t, err)
	var got int
	for _, j := range js {
		if strings.Contains(j.Payload, id) {
			got++
		}
	}
	return got
}

// legacyProblem is the open legacymove problem of one row, if any.
func (n *twoNodes) legacyProblem(t *testing.T, id string) (Problem, bool) {
	t.Helper()
	ps, err := n.orch.Problems(context.Background())
	must(t, err)
	for _, p := range ps {
		if p.Key == "legacymove."+id {
			return p, true
		}
	}
	return Problem{}, false
}

func (n *twoNodes) moveRow(t *testing.T, id string) store.EnvMove {
	t.Helper()
	m, err := n.st.Moves.Get(context.Background(), id)
	must(t, err)
	return m
}

func strPtr(s string) *string { return &s }

const legacyText = "Left unfinished by an older version at phase %s. Not resumed."

// An old unfinished move is never resumed: no job is queued at boot, and the
// row is closed with its phase kept and a problem that names the phase.
func TestMoveLegacyBootPassClosesWithoutResuming(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newTwoNodes(t)
	m := n.legacyRow(t, "legacy-boot", move.Queued)
	must(t, n.orch.resumeMoves(ctx))
	if got := n.moveJobs(t, m.ID); got != 0 {
		t.Fatalf("boot queued %d jobs for an old move", got)
	}
	row := n.moveRow(t, m.ID)
	if row.Phase != move.Queued || row.FinishedAt == nil || row.Error != fmt.Sprintf(legacyText, move.Queued) {
		t.Fatalf("row = phase %q finished %v error %q", row.Phase, row.FinishedAt, row.Error)
	}
	p, ok := n.legacyProblem(t, m.ID)
	if !ok {
		t.Fatal("no problem for the old move")
	}
	if !strings.Contains(p.Message, "queued") || strings.Contains(p.Message, "was stopped by the move") {
		t.Errorf("problem for a queued move = %q", p.Message)
	}
}

// The problem names the env, the server and the phase. It says the app was
// stopped only where the phase shows it, and asks for a check where the stop
// state is open.
func TestMoveLegacyProblemNamesEnvServerAndStop(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newTwoNodes(t)
	const stopped = "The app was stopped by the move. Start it from its page."
	const check = "Check that the app is running."
	cases := []struct{ id, phase, want, notWant string }{
		{"legacy-copying", move.Copying, stopped, check},
		{"legacy-stopping", move.Stopping, check, stopped},
		{"legacy-starting", move.Starting, check, stopped},
	}
	for _, c := range cases {
		n.legacyRow(t, c.id, c.phase)
	}
	must(t, n.orch.resumeMoves(ctx))
	for _, c := range cases {
		p, ok := n.legacyProblem(t, c.id)
		if !ok {
			t.Fatalf("%s: no problem for the old move", c.phase)
		}
		for _, want := range []string{n.orch.scopePath(ctx, ScopeEnv, n.dev.ID), n.orch.nodeName(ctx, n.ctl.ID), c.phase, c.want} {
			if !strings.Contains(p.Message, want) {
				t.Errorf("%s: problem %q lacks %q", c.phase, p.Message, want)
			}
		}
		if strings.Contains(p.Message, c.notWant) {
			t.Errorf("%s: problem %q says %q", c.phase, p.Message, c.notWant)
		}
	}
}

// runMoveFlow begins a move row and runs its flow in the test. The job no
// longer runs old rows, so a test that needs the move itself drives it here.
func runMoveFlow(ctx context.Context, o *Orchestrator, envID, from, to string) (EnvMove, error) {
	m, err := o.moveFlow().Begin(ctx, move.Request{EnvID: envID, From: from, To: to})
	if err != nil {
		return m, err
	}
	ctx, err = o.withController(ctx)
	if err != nil {
		return m, err
	}
	m, err = o.moveFlow().Run(ctx, m.ID, io.Discard)
	if err == nil && m.Phase == move.Done {
		err = o.relinkMoved(ctx, envID, from, to)
	}
	return m, err
}

// A second boot finds nothing new: the row, the problem row and the jobs stay as they were.
func TestMoveLegacySecondBootAddsNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newTwoNodes(t)
	m := n.legacyRow(t, "legacy-twice", move.Starting)
	must(t, n.orch.resumeMoves(ctx))
	first := n.moveRow(t, m.ID)
	if first.FinishedAt == nil {
		t.Fatal("the first boot did not close the row")
	}
	before, _, err := n.st.Settings.Get(ctx, "problem.legacymove."+m.ID)
	must(t, err)
	must(t, n.orch.resumeMoves(ctx))
	again := n.moveRow(t, m.ID)
	after, _, err := n.st.Settings.Get(ctx, "problem.legacymove."+m.ID)
	must(t, err)
	if !again.FinishedAt.Equal(*first.FinishedAt) || again.Error != first.Error || before != after {
		t.Errorf("second boot changed the row or the problem:\n%+v\n%+v", first, again)
	}
	if got := n.moveJobs(t, m.ID); got != 0 {
		t.Errorf("jobs = %d", got)
	}
}

// A dismissed problem stays dismissed, also when a boot finds the row still
// open (a crash after the problem was written, before the row was closed).
func TestMoveLegacyDismissedProblemStaysDismissed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newTwoNodes(t)
	m := n.legacyRow(t, "legacy-dismiss", move.Starting)
	n.orch.updateProblem(ctx, "legacymove."+m.ID, SevWarning, "old move", func(r *problemRow) {
		r.Dismissed, r.DismissedAt = true, time.Now()
	})
	must(t, n.orch.resumeMoves(ctx))
	raw, _, err := n.st.Settings.Get(ctx, "problem.legacymove."+m.ID)
	must(t, err)
	var r problemRow
	must(t, json.Unmarshal([]byte(raw), &r))
	if !r.Dismissed {
		t.Errorf("dismissed problem came back: %s", raw)
	}
	if row := n.moveRow(t, m.ID); row.FinishedAt == nil {
		t.Error("the row was not closed on this boot")
	}
}

// The queued move-env job of an old row, before or after the boot pass, ends
// in the same state, and it does not run the move.
func TestMoveLegacyJobAndBootEndTheSame(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, jobFirst := range []bool{true, false} {
		n := newTwoNodes(t)
		m := n.legacyRow(t, "legacy-order", move.Copying)
		before := len(callNames(n.ctlFake)) + len(callNames(n.wFake))
		var j Job
		var err error
		if jobFirst {
			j, err = n.orch.enqueueMove(ctx, m, "u-admin", "")
			must(t, err)
			must(t, n.orch.resumeMoves(ctx))
		} else {
			must(t, n.orch.resumeMoves(ctx))
			j, err = n.orch.enqueueMove(ctx, m, "u-admin", "")
			must(t, err)
		}
		if j = n.wait(t, j); j.State != job.Done {
			t.Fatalf("jobFirst=%v: job = %s %q", jobFirst, j.State, j.Error)
		}
		if got := len(callNames(n.ctlFake)) + len(callNames(n.wFake)); got != before {
			t.Errorf("jobFirst=%v: the old move ran docker calls: %v", jobFirst, callNames(n.ctlFake))
		}
		row := n.moveRow(t, m.ID)
		if row.Phase != move.Copying || row.FinishedAt == nil || row.Error != fmt.Sprintf(legacyText, move.Copying) {
			t.Errorf("jobFirst=%v: row = phase %q finished %v error %q", jobFirst, row.Phase, row.FinishedAt, row.Error)
		}
		if _, ok := n.legacyProblem(t, m.ID); !ok {
			t.Errorf("jobFirst=%v: no problem", jobFirst)
		}
	}
}

// A finished old row is left alone: no change, no problem, no job.
func TestMoveLegacyFinishedRowUntouched(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newTwoNodes(t)
	m := n.legacyRow(t, "legacy-done", move.Done)
	fin := time.Now().UTC().Truncate(time.Second)
	m.FinishedAt = &fin
	must(t, n.st.Moves.Update(ctx, m))
	must(t, n.orch.resumeMoves(ctx))
	row := n.moveRow(t, m.ID)
	if row.Phase != move.Done || row.Error != "" || !row.FinishedAt.Equal(fin) || n.moveJobs(t, m.ID) != 0 {
		t.Errorf("finished row changed: %+v", row)
	}
	if _, ok := n.legacyProblem(t, m.ID); ok {
		t.Error("a finished move raised a problem")
	}
}

// A parent placement move is failed when the old row's env is still on its
// source, so Retry can run. The stored row keeps its phase.
func TestMoveLegacyParentFailsWhenEnvStaysOnSource(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newTwoNodes(t)
	n.legacyParent(t, "pm-stay")
	m := n.legacyRow(t, "legacy-parent", move.Copying)
	m.PlacementMoveID = strPtr("pm-stay")
	must(t, n.st.Moves.Update(ctx, m))
	must(t, n.orch.resumeMoves(ctx))
	pm, err := n.st.PlacementMoves.Get(ctx, "pm-stay")
	must(t, err)
	if pm.State != pmFailed || pm.Error != fmt.Sprintf(legacyText, move.Copying) {
		t.Errorf("parent = %s %q", pm.State, pm.Error)
	}
	if row := n.moveRow(t, m.ID); row.Phase != move.Copying {
		t.Errorf("stored phase changed to %q", row.Phase)
	}
}

// A parent placement move is done when every env already sits on its target.
func TestMoveLegacyParentDoneWhenEnvsOnTarget(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newTwoNodes(t)
	n.legacyParent(t, "pm-done")
	must(t, n.st.Environments.SetNode(ctx, n.dev.ID, "w1"))
	m := n.legacyRow(t, "legacy-parent-done", move.Starting)
	m.PlacementMoveID = strPtr("pm-done")
	must(t, n.st.Moves.Update(ctx, m))
	must(t, n.orch.resumeMoves(ctx))
	pm, err := n.st.PlacementMoves.Get(ctx, "pm-done")
	must(t, err)
	if pm.State != pmDone {
		t.Errorf("parent = %s %q, want done", pm.State, pm.Error)
	}
}

// legacyParent seeds a running parent placement move of the dev env, to node
// to (its target), with the dev env's placement set to it.
func (n *twoNodes) legacyParent(t *testing.T, pmID string) {
	t.Helper()
	ctx := context.Background()
	must(t, n.st.Placements.Create(ctx, store.Placement{ID: "pl-" + pmID, Name: "pl-" + pmID, CreatedAt: time.Now()}))
	must(t, n.st.Environments.SetPlacement(ctx, n.dev.ID, "pl-"+pmID))
	must(t, n.st.PlacementMoves.Create(ctx, store.PlacementMove{ID: pmID, PlacementID: "pl-" + pmID,
		FromNode: n.ctl.ID, ToNode: "w1", State: pmRunning, By: "u-admin", StartedAt: time.Now().UTC()}))
}

// One row whose close fails does not stop the others or the boot.
func TestMoveLegacyOneFailedRowDoesNotStopOthers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newTwoNodes(t)
	bad := n.legacyRow(t, "legacy-bad", move.Copying)
	bad.PlacementMoveID = strPtr("no-such-parent") // settling it fails
	must(t, n.st.Moves.Update(ctx, bad))
	good := n.legacyRow(t, "legacy-good", move.Starting)
	_ = n.orch.resumeMoves(ctx)
	if row := n.moveRow(t, good.ID); row.FinishedAt == nil {
		t.Fatal("a failing row stopped the other row from closing")
	}
	if row := n.moveRow(t, bad.ID); row.FinishedAt != nil {
		t.Error("a row whose parent failed to settle was closed")
	}
}

func TestDeployOrderPutsDependenciesFirst(t *testing.T) {
	t.Parallel()
	ts := []Tile{
		{Slug: "web", Kind: tile.Image, DependsOn: "api"},
		{Slug: "api", Kind: tile.Image, DependsOn: "db:healthy"},
		{Slug: "db", Kind: tile.Image},
		{Slug: "pg", Kind: tile.Operated},
	}
	var got []string
	for _, x := range deployOrder(ts) {
		got = append(got, x.Slug)
	}
	if strings.Join(got, " ") != "pg db api web" {
		t.Errorf("order = %v", got)
	}
}

// A controller row from before transit addresses were stored holds none: a
// move to it takes the controller's fixed transit address.
func TestMoveAddrOfController(t *testing.T) {
	t.Parallel()
	n := newTwoNodes(t)
	ctl := n.ctl
	ctl.WGAddress = ""
	must(t, n.st.Nodes.Update(context.Background(), ctl))
	got, err := moveNodes{n.orch}.Addr(context.Background(), n.ctl.ID)
	must(t, err)
	if got != mesh.ControllerTransit.String() {
		t.Fatalf("controller addr = %q, want %s", got, mesh.ControllerTransit)
	}
}

// Two live moves onto one node share a lock: their rsync helpers bind the
// same host ports there (the rig's second env failed on 8873 otherwise).
func TestMoveLocksSerialiseLiveMovesOntoOneNode(t *testing.T) {
	t.Parallel()
	a := moveLocks(EnvMove{EnvID: "e1", ToNode: "n2", Live: true}, nil)
	b := moveLocks(EnvMove{EnvID: "e2", ToNode: "n2", Live: true}, nil)
	if !slices.ContainsFunc(a, func(l string) bool { return slices.Contains(b, l) }) {
		t.Errorf("live moves onto one node share no lock: %v %v", a, b)
	}
	c := moveLocks(EnvMove{EnvID: "e3", ToNode: "n3", Live: true}, nil)
	if slices.ContainsFunc(a, func(l string) bool { return slices.Contains(c, l) }) {
		t.Errorf("moves onto different nodes share a lock: %v %v", a, c)
	}
}
