package service

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/move"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/hostgrant"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// hostMountRig is dev with a host: mount, something on it, a user to approve,
// and a placement pw on w1.
func hostMountRig(t *testing.T, data bool) *pmFix {
	t.Helper()
	ctx := context.Background()
	n := newPMFix(t)
	n.placement(t, "pw", "w1")
	now := time.Now()
	must(t, n.st.Users.Create(ctx, store.User{ID: "u-admin", Email: "a@b.c", Name: "A", Role: "admin", Active: true, CreatedAt: now, UpdatedAt: now}))
	_, _, err := n.orch.UpdateTile(ctx, n.devT.ID, func(t *Tile) error {
		t.Volumes = "host:/srv/media:/media:ro"
		return nil
	})
	must(t, err)
	n.fill(t, n.dev)
	if data {
		n.fillVolume(t, n.dev)
	}
	return n
}

// noteThenRevoke is what a move with approved access leaves behind when the
// grant goes after its env stopped.
func (n *pmFix) noteThenRevoke(t *testing.T, moveID string) {
	t.Helper()
	ctx := context.Background()
	want, err := n.orch.moveWanted(ctx, n.dev.ID)
	must(t, err)
	_, err = n.orch.hostgrant.Approve(ctx, n.stack, "u-admin", want)
	must(t, err)
	must(t, n.orch.recordAccess(ctx, moveID, n.dev.ID))
	must(t, n.orch.hostgrant.Revoke(ctx, n.stack, ""))
}

func (n *pmFix) pendingGrant(t *testing.T) []string {
	t.Helper()
	for range 300 {
		if g, err := n.orch.HostGrant(context.Background(), n.stack); err == nil && len(g.Pending) > 0 {
			return g.Pending
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("nothing waits for approval")
	return nil
}

// A move of an env whose tiles lack a grant refuses before anything stops: no
// move row, no move job, the env untouched, and an ask a server admin can
// approve, after which the same move works.
func TestMoveRefusesAMissingGrantBeforeAnythingStopsAndAdminCanApprove(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := hostMountRig(t, false)
	stops := func() int { return strings.Count(strings.Join(callNames(n.ctlFake), " "), "Stop(") }
	before := stops()
	_, err := n.orch.MoveEnvToPlacement(ctx, n.admin, n.dev.ID, "pw", "dev")
	if _, ok := errs.IsConflict(err); !ok || !strings.Contains(err.Error(), "server admin") || strings.Contains(err.Error(), "(none)") || strings.Contains(err.Error(), "waiting:") {
		t.Fatalf("refusal = %v", err)
	}
	if ms, _ := n.st.Moves.ListByEnv(ctx, n.dev.ID); len(ms) != 0 || moveJobs(t, n.twoNodes) != 0 || stops() != before {
		t.Fatalf("something started: moves %v jobs %d stops %d", ms, moveJobs(t, n.twoNodes), stops()-before)
	}
	if e, _ := n.orch.envs.Get(ctx, n.dev.ID); e.NodeID != n.ctl.ID || e.PlacementID != n.eu.ID {
		t.Fatalf("env = node %s placement %s", e.NodeID, e.PlacementID)
	}
	pending := n.pendingGrant(t)
	_, err = n.orch.ApproveHostGrant(ctx, n.stack, "u-admin", pending, nil)
	must(t, err)
	j, err := n.orch.MoveEnvToPlacement(ctx, n.admin, n.dev.ID, "pw", "dev")
	must(t, err)
	if j = n.wait(t, j); j.State != job.Done {
		t.Fatalf("move after the approval = %s %q", j.State, j.Error)
	}
	if e, _ := n.orch.envs.Get(ctx, n.dev.ID); e.NodeID != "w1" {
		t.Fatalf("env on %q", e.NodeID)
	}
}

// The grant goes between the check and the job's turn: the job ends the move
// rolled back with the reason, never waiting, the env never stopped.
func TestRevokedBeforeTheJobRunsEndsTheMoveFailed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := hostMountRig(t, false)
	n.orch.upgrading.Store(true) // hold the queue
	must(t, n.orch.grantLines(ctx, n.stack, "u-admin", mustMissing(t, n)))
	j, err := n.orch.MoveEnvToPlacement(ctx, n.admin, n.dev.ID, "pw", "dev")
	must(t, err)
	must(t, n.orch.RevokeHostGrant(ctx, n.stack, "", "u-admin"))
	n.orch.upgrading.Store(false)
	j = n.wait(t, j)
	if j.State != job.Failed || !strings.Contains(j.Error, "server admin") {
		t.Fatalf("job = %s %q", j.State, j.Error)
	}
	ms, _ := n.st.Moves.ListByEnv(ctx, n.dev.ID)
	if len(ms) != 1 || ms[0].Phase != move.RolledBack {
		t.Fatalf("rows = %+v", ms)
	}
	if e, _ := n.orch.envs.Get(ctx, n.dev.ID); e.NodeID != n.ctl.ID || e.PlacementID != n.eu.ID {
		t.Fatalf("env = node %s placement %s", e.NodeID, e.PlacementID)
	}
}

// The grant goes after the env stopped: the new node refuses to start it, and
// the rollback starts the old copy again (not new access), says so, and the
// move ends failed instead of waiting.
func TestRevokedAfterTheEnvStoppedTheOldCopyStartsAgain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := hostMountRig(t, true)
	n.wFake.RunDetail = nil
	m := n.seedMove(t, "m1", n.dev.ID, move.Starting, true)
	n.noteThenRevoke(t, m.ID)                               // noted while the env still runs on the old node
	must(t, n.st.Environments.SetNode(ctx, n.dev.ID, "w1")) // Start puts the env on the target before it deploys
	err := n.orch.runMove(ctx, &jobs.Run{Log: io.Discard}, moveJob{MoveID: m.ID, EnvID: n.dev.ID})
	if _, ok := errs.IsNeedsApproval(err); ok || err == nil {
		t.Fatalf("err = %v, want a plain failure", err)
	}
	got, _ := n.st.Moves.Get(ctx, m.ID)
	if got.Phase != move.RolledBack {
		t.Fatalf("row = %+v", got)
	}
	if !strings.Contains(strings.Join(callNames(n.ctlFake), " "), "Run(") {
		t.Fatalf("the old copy was not started again: %v", callNames(n.ctlFake))
	}
	evs, _ := n.orch.SecurityLog(ctx, SecurityFilter{Action: "move.restart-without-grant"})
	if len(evs) != 1 {
		t.Fatalf("restart audit rows = %d", len(evs))
	}
}

// A move job waiting for ever (an old stuck row) is cancelled to a sane state,
// and the box says why it waits.
func TestWaitingMoveJobCancelsAndRunsOnSaysWhy(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := hostMountRig(t, true)
	m := n.seedMove(t, "m2", n.dev.ID, move.Syncing, true)
	why := "elevated access: web host:/srv/media:/media:ro"
	b, _ := json.Marshal(moveJob{MoveID: m.ID, EnvID: m.EnvID})
	j := store.Job{ID: uuid.NewString(), Kind: string(kindMoveEnv), State: job.Waiting, WaitingParam: &why,
		LockSet: store.StringList{"env:" + m.EnvID}, Payload: string(b), CreatedAt: time.Now().UTC()}
	must(t, n.st.Jobs.Create(ctx, j))
	v, err := n.orch.RunsOn(ctx, ScopeEnv, n.dev.ID)
	must(t, err)
	if !strings.Contains(v.Waiting, "media") {
		t.Fatalf("Runs on = %+v, want the wait reason", v)
	}
	must(t, n.orch.CancelJob(ctx, j.ID))
	for range 300 {
		if got, _ := n.st.Moves.Get(ctx, m.ID); got.Phase == move.RolledBack {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	got, _ := n.st.Moves.Get(ctx, m.ID)
	t.Fatalf("row after the cancel = %+v", got)
}

func mustMissing(t *testing.T, n *pmFix) hostgrant.Set {
	t.Helper()
	_, miss, err := n.orch.moveMissing(context.Background(), n.dev.ID)
	must(t, err)
	return hostgrant.Set{Lines: miss}
}

// restartRefused runs a move that stopped the env and cannot start on the new
// node, with change applied to the tile after the gate noted its access: the
// old copy must not start, and the job ends failed with the reason.
func restartRefused(t *testing.T, record bool, change func(*Tile)) {
	t.Helper()
	ctx := context.Background()
	n := hostMountRig(t, true)
	n.wFake.RunDetail = nil
	m := n.seedMove(t, "m1", n.dev.ID, move.Starting, true)
	if record {
		n.noteThenRevoke(t, m.ID)
	}
	must(t, n.st.Environments.SetNode(ctx, n.dev.ID, "w1")) // Start puts the env on the target before it deploys
	if change != nil {
		_, _, err := n.orch.UpdateTile(ctx, n.devT.ID, func(x *Tile) error { change(x); return nil })
		must(t, err)
	}
	runs := strings.Count(strings.Join(callNames(n.ctlFake), " "), "Run(")
	err := n.orch.runMove(ctx, &jobs.Run{Log: io.Discard}, moveJob{MoveID: m.ID, EnvID: n.dev.ID})
	if _, ok := errs.IsNeedsApproval(err); ok || err == nil || !strings.Contains(err.Error(), "elevated access") {
		t.Fatalf("err = %v, want a plain failure with the reason", err)
	}
	if got := strings.Count(strings.Join(callNames(n.ctlFake), " "), "Run("); got != runs {
		t.Fatalf("the old copy started with access nobody approved")
	}
	if evs, _ := n.orch.SecurityLog(ctx, SecurityFilter{Action: "move.restart-without-grant"}); len(evs) != 0 {
		t.Fatalf("the log says the refused old copy started")
	}
	n.pendingGrant(t) // something for an admin to approve
}

func TestRestartRefusesAMountAddedDuringTheMove(t *testing.T) {
	t.Parallel()
	restartRefused(t, true, func(x *Tile) { x.Volumes += "\nhost:/:/x" })
}

func TestRestartRefusesAnImageSwappedDuringTheMove(t *testing.T) {
	t.Parallel()
	restartRefused(t, true, func(x *Tile) { x.ImageRef = "evil:1" })
}

func TestRestartWithNoRecordHasNoBypass(t *testing.T) {
	t.Parallel()
	restartRefused(t, false, nil)
}

// A mount nobody approved never enters the note, even when it is added right
// after the gate passed.
func TestUnapprovedAccessIsNeverNoted(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := hostMountRig(t, false)
	if err := n.orch.recordAccess(ctx, "m1", n.dev.ID); err == nil {
		t.Fatal("an unapproved mount was noted")
	}
	if got := n.orch.recordedAccess(ctx, "m1"); len(got.Lines) != 0 {
		t.Fatalf("noted %v", got.Lines)
	}
}

// The access is noted once, while the env runs: a move that resumes after the
// env stopped never notes more.
func TestAccessIsNotNotedAfterTheEnvStopped(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := hostMountRig(t, true)
	m := n.seedMove(t, "m1", n.dev.ID, move.Starting, true)
	must(t, n.st.Environments.SetNode(ctx, n.dev.ID, "w1")) // Start puts the env on the target before it deploys
	_ = n.orch.runMove(ctx, &jobs.Run{Log: io.Discard}, moveJob{MoveID: m.ID, EnvID: n.dev.ID})
	if got := n.orch.recordedAccess(ctx, m.ID); len(got.Lines) != 0 {
		t.Fatalf("noted %v", got.Lines)
	}
}

// A restart in the middle of a cancel finishes the cancel: the forward move
// the user cancelled is never run on.
func TestRestartAfterACancelEndsItNotRunsTheMove(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := hostMountRig(t, true)
	m := n.seedMove(t, "m3", n.dev.ID, move.Syncing, true)
	n.orch.markCancelled(ctx, m.ID)
	must(t, n.orch.resumeMoves(ctx))
	for range 300 {
		if got, _ := n.st.Moves.Get(ctx, m.ID); got.Phase == move.RolledBack {
			for range 300 {
				if !n.orch.moveCancelled(ctx, m.ID) {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			if n.orch.moveCancelled(ctx, m.ID) {
				t.Fatal("the cancel mark is still there")
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	got, _ := n.st.Moves.Get(ctx, m.ID)
	t.Fatalf("row = %+v", got)
}
