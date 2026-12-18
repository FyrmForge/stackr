package service

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/authz"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/move"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/volume"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/worker"
)

func testAdmin() *Principal {
	return &Principal{User: User{ID: "u-admin"}, Access: authz.User{ID: "u-admin", Active: true, Admin: true}}
}

func TestPmDowntimeCountsTheBytes(t *testing.T) {
	t.Parallel()
	const mb = 1 << 20
	for _, c := range []struct {
		tiles int
		bytes int64
		want  string
	}{
		{3, 0, "about 20 s"},
		{3, 100 * mb, "about 21 s"},
		{3, 1000 * mb, "about 30 s"},
		{2, 225 * 100 * mb, "about 4 min"},
		{3, -1, "at least 20 s"},
	} {
		if got := pmDowntimeBytes(c.tiles, c.bytes); got != c.want {
			t.Errorf("pmDowntimeBytes(%d, %d) = %q, want %q", c.tiles, c.bytes, got, c.want)
		}
	}
	if got := pmDowntime(3); got != "about 20 s" {
		t.Errorf("pmDowntime(3) = %q", got)
	}
}

func TestMoveLocksTakeBothNodes(t *testing.T) {
	t.Parallel()
	for _, live := range []bool{true, false} {
		got := moveLocks(EnvMove{EnvID: "e1", FromNode: "n1", ToNode: "n2", Live: live}, nil)
		for _, want := range []string{"env:e1", "rsync-target:n1", "rsync-target:n2"} {
			if !contains(got, want) {
				t.Errorf("live=%t locks %v miss %s", live, got, want)
			}
		}
	}
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func TestHostMountsAreWarnedAboutNotChecked(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newTwoNodes(t)
	tl := n.devT
	tl.Volumes = "host:/srv/media:/media\ndata:/data\nhost:/srv/media:/again:ro\nhost:/srv/other:/other"
	must(t, n.st.Tiles.Update(ctx, tl))
	got, err := n.orch.pmHostWarnings(ctx, []string{n.dev.ID}, "eu-prod")
	must(t, err)
	want := []string{"/srv/media is not copied. eu-prod must already have it.", "/srv/other is not copied. eu-prod must already have it."}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("warnings = %q, want %q", got, want)
	}
}

// A kept volume stays on the node it was on when the env moved: its final
// backup and its removal go there, a take-back by name from the new node is
// refused (the data is elsewhere), and a take-back where it is clears the stamp.
func TestKeptVolumeStaysOnTheOldNodeAfterAMove(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newTwoNodes(t)
	v, _, err := n.orch.volumes.Declare(ctx, volume.Scope{Kind: "env", ID: n.dev.ID}, "data", nil)
	must(t, err)
	_, err = n.orch.volumes.Orphan(ctx, v)
	must(t, err)
	n.ctlFake.Volumes = []docker.VolumeInfo{{Name: v.Name, SizeBytes: 10}}

	n.ctlFake.Containers = append(n.ctlFake.Containers, docker.Container{
		ID: "old", Name: "old", State: "running", Image: "nginx:1",
		Labels: map[string]string{tile.LabelTile: n.devT.ID, tile.LabelRole: "replica"},
	})
	n.ctlFake.Details = map[string]docker.Detail{"old": {Running: true}}
	n.wFake.RunID = "new"
	n.wFake.Details = map[string]docker.Detail{"new": {Running: true, Networks: map[string]string{n.dev.Network: "10.209.0.2"}}}
	j, err := n.startMove(testAdmin(), n.dev.ID, "w1", false)
	must(t, err)
	if j = n.wait(t, j); j.State != job.Done {
		t.Fatalf("move = %s %q", j.State, j.Error)
	}

	got, err := n.orch.volumes.Get(ctx, v.ID)
	must(t, err)
	if got.NodeID != n.ctl.ID {
		t.Fatalf("kept volume on %q, want the old node %q", got.NodeID, n.ctl.ID)
	}

	// Re-adoption by name from the new node must not make an empty volume.
	_, _, err = n.orch.volumes.Declare(ctx, volume.Scope{Kind: "env", ID: n.dev.ID}, "data", nil)
	if _, ok := errs.IsConflict(err); !ok || !strings.Contains(err.Error(), "kept volume data") {
		t.Fatalf("Declare = %v, want a refusal naming the kept volume", err)
	}
	if still, _ := n.orch.volumes.Get(ctx, v.ID); still.OrphanedAt == nil {
		t.Fatal("the refused take-back still adopted it")
	}
	if _, err := n.orch.volumes.Restore(ctx, got); err == nil {
		t.Fatal("restore from the new node was accepted")
	}

	// The final backup and the removal go to the old node.
	local, err := n.orch.localDest(ctx)
	must(t, err)
	var log strings.Builder
	must(t, n.orch.backup.Orphans(ctx, 0, local, &log))
	if !sawCall(n.ctlFake, "TarVolume("+v.Name+")") || !sawCall(n.ctlFake, "RemoveVolume("+v.Name+")") {
		t.Errorf("old node: backup then remove expected: %v", callNames(n.ctlFake))
	}
	if sawCall(n.wFake, "TarVolume("+v.Name+")") || sawCall(n.wFake, "RemoveVolume("+v.Name+")") {
		t.Errorf("new node touched the kept volume: %v", callNames(n.wFake))
	}
	if _, err := n.orch.volumes.Get(ctx, v.ID); err == nil {
		t.Error("the orphan row is still there")
	}
}

func TestKeptVolumeTakenBackWhereItIsClearsItsStamp(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newTwoNodes(t)
	v, _, err := n.orch.volumes.Declare(ctx, volume.Scope{Kind: "env", ID: n.dev.ID}, "data", nil)
	must(t, err)
	v, err = n.orch.volumes.Orphan(ctx, v)
	must(t, err)
	must(t, n.orch.volumes.StampKept(ctx, n.dev.ID, n.ctl.ID))
	got, adopted, err := n.orch.volumes.Declare(ctx, volume.Scope{Kind: "env", ID: n.dev.ID}, "data", nil)
	must(t, err)
	if !adopted || got.ID != v.ID || got.NodeID != "" || got.OrphanedAt != nil {
		t.Fatalf("adopted = %t volume = %+v", adopted, got)
	}
}

// A volume with a node of its own keeps it; one with none is stamped once.
func TestStampKeptOnlyTouchesOrphansWithNoNode(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newTwoNodes(t)
	sc := volume.Scope{Kind: "env", ID: n.dev.ID}
	live, _, err := n.orch.volumes.Declare(ctx, sc, "live", nil)
	must(t, err)
	a, _, err := n.orch.volumes.Declare(ctx, sc, "a", nil)
	must(t, err)
	b, _, err := n.orch.volumes.Declare(ctx, sc, "b", nil)
	must(t, err)
	a, err = n.orch.volumes.Orphan(ctx, a)
	must(t, err)
	b.NodeID = "w1"
	must(t, n.st.Volumes.Update(ctx, b))
	b, err = n.orch.volumes.Orphan(ctx, b)
	must(t, err)
	must(t, n.orch.volumes.StampKept(ctx, n.dev.ID, n.ctl.ID))
	for id, want := range map[string]string{live.ID: "", a.ID: n.ctl.ID, b.ID: "w1"} {
		if got, _ := n.orch.volumes.Get(ctx, id); got.NodeID != want {
			t.Errorf("volume %s on %q, want %q", id, got.NodeID, want)
		}
	}
}

// heldRows makes the state a failed Starting leaves: the original rolled back
// with its cause, the copy back unfinished at phase.
func heldRows(t *testing.T, n *twoNodes, phase string) (orig, back store.EnvMove) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	fin := now
	orig = store.EnvMove{ID: "m1", EnvID: n.dev.ID, FromNode: n.ctl.ID, ToNode: "w1", Live: true, Phase: move.RolledBack,
		StartedAt: now.Add(-time.Minute), FinishedAt: &fin, Error: "tile 3 did not start"}
	back = store.EnvMove{ID: "m1-back", EnvID: n.dev.ID, FromNode: "w1", ToNode: n.ctl.ID, Live: true, Phase: phase,
		StartedAt: now, Error: "node does not answer"}
	must(t, n.st.Moves.Create(ctx, orig))
	must(t, n.st.Moves.Create(ctx, back))
	return orig, back
}

func TestHeldCopyBackRefusesEveryStartPath(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newTwoNodes(t)
	_, back := heldRows(t, n, move.Final)

	for name, err := range map[string]error{
		"runGateEnv":  n.orch.runGateEnv(ctx, n.dev.ID),
		"runGateTile": n.orch.runGateTile(ctx, n.devT.ID),
		"gateEnv":     n.orch.gateEnv(ctx, n.dev.ID, false),
		"gateTile":    n.orch.gateTile(ctx, n.devT.ID, false),
		"copyBack":    n.orch.copyBackGate(ctx, n.dev.ID),
	} {
		if !errors.Is(err, errs.ErrRefused) {
			t.Errorf("%s = %v, want a refusal", name, err)
		}
	}
	// a verb that queues a start is refused up front
	if _, err := n.orch.enqueuePromote(ctx, n.dev.ID, "r1", false, false); !errors.Is(err, errs.ErrRefused) {
		t.Errorf("promote = %v, want a refusal", err)
	}
	// the other envs are not held
	if err := n.orch.runGateEnv(ctx, n.edge.ID); err != nil {
		t.Errorf("edge env = %v", err)
	}

	s, err := n.orch.EnvCopyBack(ctx, n.dev.ID)
	must(t, err)
	if s == nil || s.MoveID != back.ID || s.Reason != "tile 3 did not start" || s.Problem != "node does not answer" || !s.Partial || s.Running {
		t.Fatalf("status = %+v", s)
	}
	if !s.Since.Before(back.StartedAt) {
		t.Errorf("since %v is not before the copy back began %v", s.Since, back.StartedAt)
	}

	// past starting the old side may start
	back.Phase = move.Starting
	must(t, n.st.Moves.Update(ctx, back))
	if err := n.orch.runGateEnv(ctx, n.dev.ID); err != nil {
		t.Errorf("gate after starting = %v", err)
	}
	if s, err := n.orch.EnvCopyBack(ctx, n.dev.ID); err != nil || s != nil {
		t.Errorf("status after starting = %+v %v", s, err)
	}
}

func TestStartOldCopyNeedsTheSlugAndAHeldCopyBack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newTwoNodes(t)
	if _, err := n.orch.StartOldCopy(ctx, testAdmin(), n.dev.ID, n.dev.Slug, "x"); !isConflict(err) {
		t.Fatalf("no copy back: %v", err)
	}
	_, back := heldRows(t, n, move.Stopping)
	if _, err := n.orch.StartOldCopy(ctx, nil, n.dev.ID, n.dev.Slug, back.ID); !errors.Is(err, errs.ErrRefused) {
		t.Fatalf("no principal: %v", err)
	}
	if _, err := n.orch.StartOldCopy(ctx, testAdmin(), n.dev.ID, "nope", back.ID); err == nil {
		t.Fatal("a wrong confirm was accepted")
	}
	if got, _ := n.st.Moves.Get(ctx, back.ID); got.Phase != move.Stopping {
		t.Fatalf("phase moved without a confirm: %s", got.Phase)
	}
	// a confirm of another copy back (an older screen) changes nothing
	for id, want := range map[string]string{
		"":           "Update stkr: this panel needs the newer stkr to start the old copy.",
		"other-back": "This is not the copy back you saw. Look again.",
	} {
		_, err := n.orch.StartOldCopy(ctx, testAdmin(), n.dev.ID, n.dev.Slug, id)
		if !isConflict(err) || !strings.Contains(err.Error(), want) {
			t.Fatalf("back id %q: %v", id, err)
		}
	}
	if got, _ := n.st.Moves.Get(ctx, back.ID); got.Phase != move.Stopping {
		t.Fatalf("phase moved for another copy back: %s", got.Phase)
	}
	n.ctlFake.Details = map[string]docker.Detail{}
	j, err := n.orch.StartOldCopy(ctx, testAdmin(), n.dev.ID, n.dev.Slug, back.ID)
	must(t, err)
	if !strings.Contains(j.Payload, back.ID) {
		t.Fatalf("job payload %q does not name the copy back row", j.Payload)
	}
	n.wait(t, j) // the job runs the same row; how far it gets with these fakes is not the point
	got, err := n.st.Moves.Get(ctx, back.ID)
	must(t, err)
	if got.Phase == move.Stopping || got.Phase == move.Final {
		t.Fatalf("phase = %s, want past the copy", got.Phase)
	}
	evs, err := n.orch.SecurityLog(ctx, SecurityFilter{Action: auditStartOldCopy})
	if err != nil || len(evs) != 1 || evs[0].TargetID != n.dev.ID || evs[0].ActorID != "u-admin" {
		t.Fatalf("audit = %+v %v", evs, err)
	}
}

// Wrote: only a container that holds data and has run on the node the env was
// moved to counts.
func TestWroteCountsOnlyDataTilesThatRanOnTheTarget(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newTwoNodes(t)
	e := moveEnv{n.orch}
	box := func(state string) {
		n.ctlFake.Containers = []docker.Container{{
			ID: "c1", Name: "c1", State: state, Image: "nginx:1",
			Labels: map[string]string{tile.LabelTile: n.devT.ID, tile.LabelRole: "replica"},
		}}
		n.ctlFake.Details = map[string]docker.Detail{"c1": {Running: state == "running", Started: "2026-12-01T10:00:00Z"}}
	}
	setVolumes := func(v string) {
		tl := n.devT
		tl.Volumes = v
		must(t, n.st.Tiles.Update(ctx, tl))
	}

	box("running")
	setVolumes("")
	if ran, _, err := e.Wrote(ctx, n.dev.ID, n.ctl.ID); err != nil || ran {
		t.Fatalf("a tile with no volume: ran=%t err=%v", ran, err)
	}
	setVolumes("host:/srv/m:/m")
	if ran, _, _ := e.Wrote(ctx, n.dev.ID, n.ctl.ID); ran {
		t.Fatal("a host mount is not a volume")
	}
	setVolumes("data:/data")
	ran, since, err := e.Wrote(ctx, n.dev.ID, n.ctl.ID)
	if err != nil || !ran || since.Format(time.RFC3339) != "2026-12-01T10:00:00Z" {
		t.Fatalf("a volume tile that ran: ran=%t since=%v err=%v", ran, since, err)
	}
	box("exited")
	if ran, _, _ := e.Wrote(ctx, n.dev.ID, n.ctl.ID); !ran {
		t.Fatal("a stopped container has run")
	}
	box("created")
	if ran, _, _ := e.Wrote(ctx, n.dev.ID, n.ctl.ID); ran {
		t.Fatal("a container that never started did not write")
	}
	box("running")
	if ran, _, _ := e.Wrote(ctx, n.dev.ID, "w1"); ran {
		t.Fatal("the env is not on w1: nothing of it ran there")
	}
}

// A move that refuses because the source volume is missing makes nothing on
// the source, so the next try meets the same refusal and the target's data stays.
func TestMoveRefusesAMissingSourceVolumeWithoutMakingIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newTwoNodes(t, withSetup(func(o *Orchestrator) { o.cfg.Version = "v1.0.0" }))
	n.orch.mesh.Report(ctx, "w1", worker.Facts{Version: "v1.0.0"}) // a job copying data asks the worker's build
	v, _, err := n.orch.volumes.Declare(ctx, volume.Scope{Kind: "env", ID: n.dev.ID}, "data", nil)
	must(t, err)
	n.wFake.Volumes = []docker.VolumeInfo{{Name: v.Name, SizeBytes: 10}} // an older copy on the target
	for try := 1; try <= 2; try++ {
		j, err := n.startMove(testAdmin(), n.dev.ID, "w1", false)
		must(t, err)
		if j = n.wait(t, j); j.State != job.Failed || !strings.Contains(j.Error, "is missing on the node it is copied from") {
			t.Fatalf("try %d: move = %s %q", try, j.State, j.Error)
		}
		if sawCall(n.ctlFake, "CreateVolume("+v.Name+")") {
			t.Fatalf("try %d: an empty source volume was made: %v", try, callNames(n.ctlFake))
		}
		if sawCall(n.wFake, "UntarVolume("+v.Name+")") {
			t.Fatalf("try %d: the target's data was overwritten", try)
		}
	}
}

// Start marks, before it happens, that a tile that holds data starts on the
// target; Wrote answers from the mark even when the container is gone.
func TestStartMarksDataTilesAndWroteReadsTheMark(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, withVolume := range []bool{true, false} {
		n := newTwoNodes(t)
		if withVolume {
			_, _, err := n.orch.volumes.Declare(ctx, volume.Scope{Kind: "env", ID: n.dev.ID}, "data", nil)
			must(t, err)
			tl := n.devT
			tl.Volumes = "data:/data"
			must(t, n.st.Tiles.Update(ctx, tl))
		}
		n.wFake.RunID = "new"
		n.wFake.Details = map[string]docker.Detail{"new": {Running: true, Networks: map[string]string{n.dev.Network: "10.209.0.2"}}}
		mctx := move.WithMove(ctx, "m9")
		must(t, moveEnv{n.orch}.Start(mctx, n.dev.ID, "w1"))
		_, marked, err := n.st.Settings.Get(ctx, ranKeyPrefix+"m9")
		must(t, err)
		if marked != withVolume {
			t.Fatalf("volume=%t: marked = %t", withVolume, marked)
		}
		n.wFake.Containers = nil // the deploy removed what failed its health check
		ran, _, err := moveEnv{n.orch}.Wrote(mctx, n.dev.ID, "w1")
		if err != nil || ran != withVolume {
			t.Fatalf("volume=%t: Wrote = %t %v", withVolume, ran, err)
		}
		if ran, _, _ := (moveEnv{n.orch}).Wrote(move.WithMove(ctx, "other"), n.dev.ID, "w1"); ran && !withVolume {
			t.Fatal("another move's mark counted")
		}
	}
}

// In starting, while the env is still recorded on the new node, the gate holds
// (Start failed before it set the node); once the node is set it does not.
func TestGateHoldsInStartingWhileTheEnvIsOnTheNewNode(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newTwoNodes(t)
	_, back := heldRows(t, n, move.Starting)
	must(t, n.st.Environments.SetNode(ctx, n.dev.ID, "w1"))
	if err := n.orch.runGateEnv(ctx, n.dev.ID); !errors.Is(err, errs.ErrRefused) {
		t.Fatalf("env on the new node, copy back starting: %v", err)
	}
	// the move's own Start is not gated and puts the env on the old node
	n.ctlFake.RunID = "back"
	n.ctlFake.Details = map[string]docker.Detail{"back": {Running: true, Networks: map[string]string{n.dev.Network: "10.208.0.2"}}}
	if err := (moveEnv{n.orch}).Start(move.WithMove(ctx, back.ID), n.dev.ID, n.ctl.ID); errors.Is(err, errs.ErrRefused) {
		t.Fatalf("Start was gated: %v", err)
	}
	if e, _ := n.st.Environments.Get(ctx, n.dev.ID); e.NodeID != n.ctl.ID {
		t.Fatalf("env on %q", e.NodeID)
	}
	if err := n.orch.runGateEnv(ctx, n.dev.ID); err != nil {
		t.Fatalf("env on the old node: %v", err)
	}
}

// Failover, a restore or a wipe into a volume of the env, and a start of an
// operated tile are refused while the copy back holds the env.
func TestHeldCopyBackRefusesFailoverRestoreAndWipe(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newTwoNodes(t)
	heldRows(t, n, move.Final)
	v, _, err := n.orch.volumes.Declare(ctx, volume.Scope{Kind: "env", ID: n.dev.ID}, "data", nil)
	must(t, err)
	other, _, err := n.orch.volumes.Declare(ctx, volume.Scope{Kind: "env", ID: n.edge.ID}, "data", nil)
	must(t, err)
	for name, err := range map[string]error{
		"runFailover": n.orch.runFailover(ctx, n.devT, store.OperatedInstance{}, failover{Kind: foPromoted, Step: stepFence}, io.Discard),
		"restore":     n.orch.runRestore(ctx, nil, restoreJob{TargetVolumeID: v.ID, SourceVolumeID: v.ID, RunID: "r"}),
		"wipe":        n.orch.runVolumeWipe(ctx, nil, volumeDataJob{VolumeID: v.ID}),
		"mayStart":    n.orch.mayStartTile(ctx, n.devT),
		"gate":        n.orch.volumeCopyBackGate(ctx, v),
	} {
		if !errors.Is(err, errs.ErrRefused) {
			t.Errorf("%s = %v, want a refusal", name, err)
		}
	}
	if err := n.orch.volumeCopyBackGate(ctx, other); err != nil {
		t.Errorf("another env's volume = %v", err)
	}
}

func TestCopyBackStatusNamesTheVolumesAlreadyBack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newTwoNodes(t)
	_, back := heldRows(t, n, move.Final)
	must(t, n.orch.keepLanded(ctx, back.ID, "data"))
	must(t, n.orch.keepLanded(ctx, back.ID, "data"))
	s, err := n.orch.EnvCopyBack(ctx, n.dev.ID)
	must(t, err)
	if strings.Join(s.Newer, ",") != "data" {
		t.Fatalf("newer = %v", s.Newer)
	}
}

// A user's cancel ends a move that has not started on the target: the env
// runs on the old node and a new move can begin.
func TestCancelMoveRollsBackAndFreesTheEnv(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newTwoNodes(t)
	f := n.orch.moveFlow()
	m, err := f.Begin(ctx, move.Request{EnvID: n.dev.ID, From: n.ctl.ID, To: "w1", Live: true})
	must(t, err)
	m.Phase = move.Syncing
	must(t, n.st.Moves.Update(ctx, m))
	got, _ := n.orch.cancelMove(ctx, f, m.ID, io.Discard, m, context.Canceled)
	if got.Phase != move.RolledBack {
		t.Fatalf("phase = %s", got.Phase)
	}
	if _, err := f.Begin(ctx, move.Request{EnvID: n.dev.ID, From: n.ctl.ID, To: "w1"}); err != nil {
		t.Fatalf("a new move after the cancel: %v", err)
	}
}

// A cancelled copy back is not resumed by a restart, and a job that takes it
// up again (Try again) lifts the mark.
func TestCancelledCopyBackIsNotResumedByARestart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newTwoNodes(t)
	f := n.orch.moveFlow()
	m, err := f.Begin(ctx, move.Request{EnvID: n.dev.ID, From: n.ctl.ID, To: "w1", Live: true})
	must(t, err)
	now := time.Now()
	m.Phase, m.FinishedAt = move.RolledBack, &now
	must(t, n.st.Moves.Update(ctx, m))
	back := EnvMove{ID: move.BackID(m.ID), EnvID: m.EnvID, FromNode: "w1", ToNode: n.ctl.ID, Live: true,
		Phase: move.Copying, StartedAt: now}
	must(t, n.st.Moves.Create(ctx, back))
	_, _ = n.orch.cancelMove(ctx, f, m.ID, io.Discard, m, context.Canceled)
	if !n.orch.moveStopped(ctx, back.ID) {
		t.Fatal("the cancelled copy back is not marked")
	}
	must(t, n.orch.resumeMoves(ctx))
	js, err := n.st.Jobs.ListTouching(ctx, []string{n.devT.ID}, string(kindMoveEnv), 10)
	must(t, err)
	for _, j := range js {
		if strings.Contains(j.Payload, back.ID) {
			t.Fatalf("a restart resumed the cancelled copy back: %+v", j)
		}
	}
	n.orch.moveRuns(ctx, back.ID)
	if n.orch.moveStopped(ctx, back.ID) {
		t.Fatal("a job taking the copy back up again left the mark")
	}
}
