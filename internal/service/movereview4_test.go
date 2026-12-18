package service

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/dockerfake"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/move"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/release"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/planfile"
	"github.com/FyrmForge/stackr/internal/service/internal/startguard"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/worker"
)

func (n *pmFix) newTile(t *testing.T, slug string) store.Tile {
	t.Helper()
	tl := store.Tile{
		ID: "t-" + slug, UpdatePolicy: "manual", StackID: n.stack, EnvironmentID: n.dev.ID, Name: slug, Slug: slug,
		Kind: tile.Image, ImageRef: "nginx:1", ContainerPort: 80,
	}
	must(t, n.st.Tiles.Create(context.Background(), tl))
	return tl
}

// F1a: a tile and a volume made after the move was queued are locked when it runs.
func TestMoveTakesTheLocksOfTilesMadeAfterTheEnqueue(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	n.orch.upgrading.Store(true)
	j, err := n.startMove(n.admin, n.dev.ID, "w1", true)
	must(t, err)
	t3 := n.newTile(t, "late")
	v, _, err := n.orch.volumes.Declare(ctx, VolumeScope{Kind: "env", ID: n.dev.ID}, "late", nil) // as a job does: the panel refuses it now
	must(t, err)
	n.orch.upgrading.Store(false)
	n.wait(t, j)
	row, err := n.st.Jobs.Get(ctx, j.ID)
	must(t, err)
	if !slices.Contains(row.LockSet, t3.ID) || !slices.Contains(row.LockSet, "volume:"+v.ID) {
		t.Fatalf("lock set %v misses the tile %s or its volume", row.LockSet, t3.ID)
	}
}

// F1a: a backup of a volume made after the enqueue, already running, is waited for.
func TestMoveWaitsForABackupOfAVolumeMadeAfterTheEnqueue(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	n.orch.upgrading.Store(true)
	mj, err := n.startMove(n.admin, n.dev.ID, "w1", true)
	must(t, err)
	v, _, err := n.orch.volumes.Declare(ctx, VolumeScope{Kind: "env", ID: n.dev.ID}, "late", nil) // as a job does: the panel refuses it now
	must(t, err)
	started, release := make(chan struct{}), make(chan struct{})
	n.ctlFake.OnTar = func(string) {
		select {
		case <-started:
		default:
			close(started)
		}
		<-release
	}
	n.orch.upgrading.Store(false) // the backup is queued after, but runs first: nothing of its set is held
	bj, err := n.orch.BackupNow(ctx, v.ID, "", "volume", "live")
	must(t, err)
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("the backup never ran")
	}
	time.Sleep(400 * time.Millisecond)
	if m, _ := n.st.Moves.Get(ctx, mustMoveOf(t, n)); m.Phase != move.Queued {
		t.Fatalf("the move went on beside the backup: %+v", m)
	}
	close(release)
	n.wait(t, bj)
	n.wait(t, mj)
}

func mustMoveOf(t *testing.T, n *pmFix) string {
	t.Helper()
	ms, err := n.st.Moves.ListByEnv(context.Background(), n.dev.ID)
	must(t, err)
	return ms[0].ID
}

// F1b: no tile is made from outside while a move of the env is live.
func TestNoTileIsMadeWhileTheEnvMoves(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	n.orch.upgrading.Store(true)
	j, err := n.startMove(n.admin, n.dev.ID, "w1", true)
	must(t, err)
	mk := func(slug string) error {
		_, err := n.orch.CreateTile(ctx, Tile{StackID: n.stack, EnvironmentID: n.dev.ID, Name: slug, Slug: slug, Kind: tile.Image, ImageRef: "nginx:1", ContainerPort: 80})
		return err
	}
	if _, ok := errs.IsConflict(mk("one")); !ok {
		t.Fatal("a tile was made while the env moved")
	}
	if _, err := n.orch.CreateOperatedTile(ctx, Tile{StackID: n.stack, EnvironmentID: n.dev.ID, Name: "db", Slug: "db"}, "postgres", 0); !isConflict(err) {
		t.Fatalf("operated tile while moving: %v", err)
	}
	if _, err := n.orch.CreateSliceTile(ctx, n.dev.ID, "sl", "", "", nil); !isConflict(err) {
		t.Fatalf("slice tile while moving: %v", err)
	}
	if _, err := n.orch.DeclareVolume(ctx, VolumeScope{Kind: "env", ID: n.dev.ID}, "late"); !isConflict(err) {
		t.Fatalf("volume while moving: %v", err)
	}
	if _, _, err := n.orch.DeclareEnvVolume(ctx, n.dev.ID, "late"); !isConflict(err) {
		t.Fatalf("env volume while moving: %v", err)
	}
	n.orch.upgrading.Store(false)
	n.wait(t, j)
	must(t, mk("two"))
}

// F2: a live move job an older build queued gets the full lock set at boot.
func TestBootGivesLiveMoveJobsTheFullLockSet(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	v, err := n.orch.DeclareVolume(ctx, VolumeScope{Kind: "env", ID: n.dev.ID}, "data")
	must(t, err)
	var ids []string
	for i, state := range []string{job.Queued, job.Running} {
		m := n.seedMove(t, "old"+string(rune('a'+i)), n.dev.ID, move.Final, true)
		ids = append(ids, n.seedJob(t, m, state, nil))
	}
	done := n.seedMove(t, "oldz", n.dev.ID, move.Done, true)
	zid := n.seedJob(t, done, job.Done, nil)
	n.orch.relockMoveJobs(ctx)
	for _, id := range ids {
		row, err := n.st.Jobs.Get(ctx, id)
		must(t, err)
		for _, want := range []string{"volume:" + v.ID, "rsync-target:w1", movingKey(n.dev.ID), n.devT.ID} {
			if !slices.Contains(row.LockSet, want) {
				t.Errorf("job %s lock set %v misses %s", row.State, row.LockSet, want)
			}
		}
	}
	if row, _ := n.st.Jobs.Get(ctx, zid); len(row.LockSet) != 1 {
		t.Errorf("a finished job was rewritten: %v", row.LockSet)
	}
}

// F3: an env move that ends without a placement move of its own still
// settles the placement move that waits for the env's placement.
func TestEndedMoveWithNoPlacementMoveSettlesTheRepoint(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, queuedCancel := range []bool{false, true} {
		n := newPMFix(t)
		pm, end, err := n.orch.pmBegin(ctx, n.admin, n.eu, "w1", false)
		must(t, err)
		end()
		must(t, n.st.Environments.SetNode(ctx, n.dev.ID, "w1"))
		if !queuedCancel {
			m := n.seedMove(t, "mx", n.dev.ID, move.Done, true)
			must(t, n.orch.moveTail(ctx, moveJob{MoveID: m.ID, EnvID: n.dev.ID}, m, nil))
		} else {
			m := n.seedMove(t, "my", n.dev.ID, move.Queued, true)
			jid := n.seedJob(t, m, job.Cancelled, nil)
			row, err := n.st.Jobs.Get(ctx, jid)
			must(t, err)
			n.orch.moveJobEnded(row)
		}
		var got store.PlacementMove
		for range 300 {
			if got, _ = n.st.PlacementMoves.Get(ctx, pm.ID); got.State == pmDone {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if got.State != pmDone {
			t.Fatalf("queuedCancel=%t: placement move = %s %q", queuedCancel, got.State, got.Error)
		}
	}
}

// F4: a second run's count survives the first one's end, called twice.
func TestPmQueueingEndsOnce(t *testing.T) {
	t.Parallel()
	first := pmQueueing("pm-x")
	second := pmQueueing("pm-x")
	first()
	first()
	placementMoveMu.Lock()
	c := pmQueued["pm-x"]
	placementMoveMu.Unlock()
	second()
	if c != 1 {
		t.Fatalf("count after the first run ended twice = %d, want 1", c)
	}
}

// F5: the mark an upgrade writes carries the move's start, not the upgrade's.
func TestLostWritesMarkKeepsTheMoveStart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	n.dataTile(t)
	m := n.seedMove(t, "m48", n.dev.ID, move.Starting, true)
	m.StartedAt = time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Second)
	must(t, n.st.Moves.Update(ctx, m))
	must(t, n.st.Environments.SetNode(ctx, n.dev.ID, "w1"))
	must(t, n.orch.markLostWrites(ctx, m))
	v, ok, err := n.st.Settings.Get(ctx, ranKeyPrefix+m.ID)
	must(t, err)
	at, _ := time.Parse(time.RFC3339Nano, v)
	if !ok || !at.Equal(m.StartedAt) {
		t.Fatalf("mark = %q (%t), want %s", v, ok, m.StartedAt)
	}
}

// A tile with no volume that depends on one that holds data (an on_deploy
// function that writes) counts as data holding: its start is marked.
func TestMarkDataStartCountsTilesWhoseDependencyHoldsData(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	init := n.newTile(t, "init")
	init.Volumes = "state:/state"
	must(t, n.st.Tiles.Update(ctx, init))
	web := n.devT
	web.DependsOn = "init:completed"
	must(t, n.st.Tiles.Update(ctx, web))
	mctx := move.WithMove(ctx, "m-dep")
	tctx, err := n.orch.markDataStart(mctx, web)
	must(t, err)
	must(t, startguard.Check(tctx))
	if _, ok, _ := n.st.Settings.Get(ctx, ranKeyPrefix+"m-dep"); !ok {
		t.Fatal("a start that runs a data tile inline was not marked")
	}
	web.DependsOn = ""
	must(t, n.st.Tiles.Update(ctx, web))
	tctx, err = n.orch.markDataStart(move.WithMove(ctx, "m-none"), web)
	must(t, err)
	must(t, startguard.Check(tctx))
	if _, ok, _ := n.st.Settings.Get(ctx, ranKeyPrefix+"m-none"); ok {
		t.Fatal("a tile with no data and no data dependency was marked")
	}
}

// Wrote counts the run containers of a data tile too (a function run).
func TestWroteCountsRunContainersOfADataTile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	n.dataTile(t)
	n.ctlFake.Containers = []docker.Container{{
		ID: "r1", Name: "r1", State: "exited", Image: "nginx:1",
		Labels: map[string]string{tile.LabelTile: n.devT.ID, tile.LabelRole: "run"},
	}}
	n.ctlFake.Details = map[string]docker.Detail{"r1": {Started: "2026-12-01T10:00:00Z"}}
	must(t, n.st.Environments.SetNode(ctx, n.dev.ID, n.ctl.ID))
	if ran, _, err := (moveEnv{n.orch}).Wrote(ctx, n.dev.ID, n.ctl.ID); err != nil || !ran {
		t.Fatalf("a run container that exited: ran=%t err=%v", ran, err)
	}
}

// The restart bypass covers only tiles that had a container when the access
// was recorded: a tile that never ran gets no free pass, and the move's Start
// does not deploy it.
func TestRestartBypassAndStartSkipATileThatNeverRan(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := hostMountRig(t, true)
	n.ctlFake.Containers = []docker.Container{{
		ID: "c1", Name: "c1", State: "running", Image: "nginx:1",
		Labels: map[string]string{tile.LabelTile: n.devT.ID, tile.LabelRole: "replica"},
	}}
	maint := n.newTile(t, "maint")
	maint.Volumes = "host:/srv/maint:/maint"
	must(t, n.st.Tiles.Update(ctx, maint))
	want, err := n.orch.moveWanted(ctx, n.dev.ID)
	must(t, err)
	_, err = n.orch.hostgrant.Approve(ctx, n.stack, "u-admin", want)
	must(t, err)
	must(t, n.orch.recordAccess(ctx, "m-ran", n.dev.ID))
	for _, l := range n.orch.recordedAccess(ctx, "m-ran").Lines {
		if strings.Contains(l, "maint") {
			t.Fatalf("the note covers a tile that never ran: %v", n.orch.recordedAccess(ctx, "m-ran").Lines)
		}
	}
	if len(n.orch.recordedAccess(ctx, "m-ran").Lines) == 0 {
		t.Fatal("the note lost the tile that ran")
	}
	n.wFake.RunDetail = nil
	must(t, moveEnv{n.orch}.Start(move.WithMove(ctx, "m-ran"), n.dev.ID, "w1"))
	for _, c := range callNames(n.wFake) {
		if strings.HasPrefix(c, "Run(") && strings.Contains(c, "maint") {
			t.Fatalf("Start deployed a tile that never ran: %s", c)
		}
	}
	if !sawCall(n.wFake, "Run(") {
		t.Fatalf("Start deployed nothing: %v", callNames(n.wFake))
	}
}

// Taking an env's tiles down also clears the other node an unfinished move row
// of the env names: the delete would drop the row that remembers the leftovers.
func TestRemoveTilesClearsTheNodeAnUnfinishedMoveNames(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	back := n.seedMove(t, "m1-back", n.dev.ID, move.Cleaning, true)
	back.FromNode, back.ToNode = "w1", n.ctl.ID // the old side runs on the controller again
	must(t, n.st.Moves.Update(ctx, back))
	n.wFake.Containers = []docker.Container{{
		ID: "left1", Name: "left1", State: "running", Image: "nginx:1",
		Labels: map[string]string{tile.LabelTile: n.devT.ID, tile.LabelRole: "replica"},
	}}
	e, err := n.orch.envs.Get(ctx, n.dev.ID)
	must(t, err)
	ts, err := n.orch.tiles.List(ctx, n.dev.ID)
	must(t, err)
	must(t, n.orch.removeTiles(ctx, e, ts, io.Discard))
	if !sawCall(n.wFake, "StopRemove(left1)") && !sawCall(n.wFake, "Stop(left1)") {
		t.Fatalf("the leftover on the other node was not removed: %v", callNames(n.wFake))
	}
}

// A removed volume is not restored while its env moves, as a new one is not
// declared: the move's locks were taken without it.
func TestRestoreVolumeRefusedWhileTheEnvMoves(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	v, _, err := n.orch.volumes.Declare(ctx, VolumeScope{Kind: "env", ID: n.dev.ID}, "data", nil)
	must(t, err)
	v, err = n.orch.volumes.Orphan(ctx, v)
	must(t, err)
	m := n.seedMove(t, "m-live", n.dev.ID, move.Syncing, true)
	n.seedJob(t, m, job.Running, nil)
	err = n.orch.RestoreVolume(ctx, v.ID)
	if _, ok := errs.IsConflict(err); !ok || !strings.Contains(err.Error(), "moving") {
		t.Fatalf("restore while moving = %v", err)
	}
}

// A node on an older stackr than the panel refuses the move: its firewall
// rules are ordered the old way, and the copy can be blocked.
func TestMoveChecksRefuseANodeOnAnOlderBuild(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newTwoNodes(t, withSetup(func(o *Orchestrator) { o.cfg.Version = "v9.9.9" }))
	check := func() planfile.Check {
		cs, err := n.orch.moveChecks(ctx, []string{n.dev.ID}, n.ctl.ID, "w1")
		must(t, err)
		for _, c := range cs {
			if c.Name == "version" {
				return c
			}
		}
		return planfile.Check{OK: true} // listed only when it fails
	}
	n.orch.mesh.Report(ctx, "w1", worker.Facts{Arch: "arm64", Version: "v9.8.0"})
	if c := check(); !c.OK {
		t.Fatalf("an env with nothing to copy was refused: %+v", c)
	}
	n.fillVolume(t, n.dev)
	if c := check(); c.OK || !strings.Contains(c.Detail, "runs stackr v9.8.0, the panel runs v9.9.9. Put both on the same version first.") {
		t.Fatalf("older worker = %+v", c)
	}
	n.orch.mesh.Report(ctx, "w1", worker.Facts{Arch: "arm64", Version: "v9.8.0"})
	cs, err := n.orch.moveChecks(ctx, []string{n.dev.ID}, "", "w1") // a restore: no source to copy from
	must(t, err)
	if slices.ContainsFunc(cs, func(c planfile.Check) bool { return c.Name == "version" }) {
		t.Fatal("a restore from backups was held by the version check")
	}
	n.orch.mesh.Report(ctx, "w1", worker.Facts{Arch: "arm64", Version: "v10.0.0"})
	if c := check(); c.OK || !strings.Contains(c.Detail, "runs stackr v10.0.0, the panel runs v9.9.9. Put both on the same version first.") {
		t.Fatalf("newer worker = %+v", c)
	}
	n.orch.mesh.Report(ctx, "w1", worker.Facts{Arch: "arm64", Version: "v9.9.9"})
	if c := check(); !c.OK {
		t.Fatalf("same build = %+v", c)
	}
}

// A boot ends every unfinished forward row nothing runs, whatever its phase,
// on the old node; only cleaning, a copy back and a starting row whose env is
// already on the target run on.
func TestBootEndsOrphanedForwardRowsOnTheOldNode(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	for _, ph := range []string{move.Queued, move.Syncing, move.Stopping, move.Copying, move.Final, move.Starting} {
		m := n.seedMove(t, "m-"+ph, n.dev.ID, ph, true)
		m.Error = "tile 3 did not start; rollback: node w1 gone"
		must(t, n.st.Moves.Update(ctx, m))
		why, ok := n.orch.strandedByOlder(ctx, m)
		if !ok || why != "tile 3 did not start" {
			t.Fatalf("%s: stranded = %q %v", ph, why, ok)
		}
		must(t, n.st.Moves.Delete(ctx, m.ID))
	}
	m := n.seedMove(t, "m-clean", n.dev.ID, move.Cleaning, true)
	if _, ok := n.orch.strandedByOlder(ctx, m); ok {
		t.Fatal("cleaning ended")
	}
	b := n.seedMove(t, "m-clean-back", n.dev.ID, move.Final, true)
	if _, ok := n.orch.strandedByOlder(ctx, b); ok {
		t.Fatal("a copy back ended")
	}
	must(t, n.st.Moves.Delete(ctx, m.ID))
	must(t, n.st.Moves.Delete(ctx, b.ID))
	s := n.seedMove(t, "m-on", n.dev.ID, move.Starting, true)
	must(t, n.st.Environments.SetNode(ctx, n.dev.ID, "w1"))
	if _, ok := n.orch.strandedByOlder(ctx, s); ok {
		t.Fatal("a starting row with the env on the target ended")
	}
}

// A second press queued behind a move that took the env away: its row is
// still queued and names a node the env is no longer on, so it ends rolled
// back before anything stops.
func TestQueuedMoveFromTheWrongNodeEndsBeforeAnythingStops(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	m := n.seedMove(t, "m-late", n.dev.ID, move.Queued, true)
	pw := n.placement(t, "pw", "w1")
	must(t, n.st.Environments.SetNode(ctx, n.dev.ID, "w1"))
	must(t, n.st.Environments.SetPlacement(ctx, n.dev.ID, pw.ID)) // the earlier move put it here
	was := n.eu.ID
	_ = n.orch.runMove(ctx, &jobs.Run{Log: io.Discard}, moveJob{MoveID: m.ID, EnvID: n.dev.ID, Was: &was})
	if e, _ := n.orch.envs.Get(ctx, n.dev.ID); e.PlacementID != pw.ID {
		t.Fatalf("the placement was written back to %q while the env runs on the new node", e.PlacementID)
	}
	got, err := n.st.Moves.Get(ctx, m.ID)
	must(t, err)
	if got.Phase != move.RolledBack || !strings.Contains(got.Error, "no longer on the node this move started from. Try again.") {
		t.Fatalf("row = %s %q", got.Phase, got.Error)
	}
	for _, f := range []*dockerfake.Fake{n.ctlFake, n.wFake} {
		if sawCall(f, "Stop(") {
			t.Fatalf("something stopped: %v", callNames(f))
		}
	}
}

// A copy back left at cleaning whose node (the new side, still holding
// leftovers) is forgotten ends there: the old side runs, the row stops
// blocking, and the tail puts the placement back.
func TestForgettingTheNodeOfAStuckCleaningEndsTheCopyBack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	orig := n.seedMove(t, "m1", n.dev.ID, move.RolledBack, true)
	orig.Error = "tile 3 did not start"
	must(t, n.st.Moves.Update(ctx, orig))
	b := n.seedMove(t, "m1-back", n.dev.ID, move.Cleaning, true)
	b.FromNode, b.ToNode = "w1", n.ctl.ID
	must(t, n.st.Moves.Update(ctx, b))
	w, err := n.st.Nodes.Get(ctx, "w1")
	must(t, err)
	must(t, n.orch.dropNode(ctx, n.admin, w, auditNodeForget, true))
	got, err := n.st.Moves.Get(ctx, b.ID)
	must(t, err)
	if got.Phase != move.Done || got.FinishedAt == nil {
		t.Fatalf("row = %s", got.Phase)
	}
	if ms, _ := n.st.Moves.ListUnfinished(ctx); len(ms) != 0 {
		t.Fatalf("still unfinished: %v", ms)
	}
	// ended as a copy back ends: the tail is the original's, rolled back (a done tail relinks consumers)
	evs, err := n.orch.SecurityLog(ctx, SecurityFilter{Action: "move.finish"})
	must(t, err)
	if len(evs) != 1 || !strings.Contains(evs[0].Detail, "phase=rolled_back") {
		t.Fatalf("move.finish = %+v", evs)
	}
}

// The access note lists deployed tiles: a cron tile has no container but a
// release that pins it, so a move still starts it; one never deployed is left
// out.
func TestAccessNoteListsDeployedCronTilesWithoutAContainer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := hostMountRig(t, false)
	cron := n.newTile(t, "nightly")
	cron.Kind, cron.Schedule = tile.Cron, "0 3 * * *"
	must(t, n.st.Tiles.Update(ctx, cron))
	idle := n.newTile(t, "idle")
	idle.Kind, idle.Schedule = tile.Cron, "0 4 * * *"
	must(t, n.st.Tiles.Update(ctx, idle))
	r, err := n.orch.releases.Derive(ctx, n.stack, "", "test", release.EnvLine(n.dev.ID), release.Pin{Slug: "nightly", Repo: "nginx", Digest: "sha256:aa"})
	must(t, err)
	_, err = n.orch.envs.SetRelease(ctx, n.dev, r.ID)
	must(t, err)
	ts, err := n.orch.ranTiles(ctx, n.dev.ID)
	must(t, err)
	var got []string
	for _, x := range ts {
		got = append(got, x.Slug)
	}
	if !slices.Contains(got, "nightly") || slices.Contains(got, "idle") {
		t.Fatalf("ran tiles = %v", got)
	}
}

// A plain rollback restarts the old copy: the tile that never ran is skipped
// as the move's own start skips it, so its mount (not in the note) cannot
// fail the rollback.
func TestRollbackStartSkipsATileThatNeverRan(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := hostMountRig(t, true)
	n.ctlFake.Containers = append(n.ctlFake.Containers, docker.Container{
		ID: "c1", Name: "c1", State: "running", Image: "nginx:1",
		Labels: map[string]string{tile.LabelTile: n.devT.ID, tile.LabelRole: "replica"},
	})
	maint := n.newTile(t, "maint")
	maint.Volumes = "host:/srv/maint:/maint"
	must(t, n.st.Tiles.Update(ctx, maint))
	n.noteThenRevoke(t, "m-rb") // the note lists the ran tile only, then the grant goes
	if err := (moveEnv{n.orch}).Start(move.WithRestart(ctx, "m-rb"), n.dev.ID, n.ctl.ID); err != nil && strings.Contains(err.Error(), "maint") {
		t.Fatalf("the rollback start tried the tile that never ran: %v", err)
	}
	for _, c := range callNames(n.ctlFake) {
		if strings.HasPrefix(c, "Run(") && strings.Contains(c, "maint") {
			t.Fatalf("deployed maint: %s", c)
		}
	}
}

// A node forgotten before the old copy was started holds nothing to clean:
// the back row's cleaning ends, and a tile delete is not blocked by it.
func TestAForgottenNodeCountsAsCleaned(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	b := n.seedMove(t, "m1-back", n.dev.ID, move.Cleaning, true)
	b.FromNode, b.ToNode = "w1", n.ctl.ID
	must(t, n.st.Moves.Update(ctx, b))
	must(t, n.st.Nodes.Delete(ctx, "w1")) // gone without endCleaningOn
	n.wFake.Err = map[string]error{"List": errors.New("no such node"), "Remove": errors.New("no such node"), "Stop": errors.New("no such node")}
	if err := (moveEnv{n.orch}).Remove(ctx, n.dev.ID, "w1"); err != nil {
		t.Fatalf("cleaning a forgotten node = %v", err)
	}
	e, err := n.orch.envs.Get(ctx, n.dev.ID)
	must(t, err)
	ts, err := n.orch.tiles.List(ctx, n.dev.ID)
	must(t, err)
	if err := n.orch.removeMoveLeftovers(ctx, e, ts); err != nil {
		t.Fatalf("removeMoveLeftovers = %v", err)
	}
}

// A rollback cut by a restart left its mark: the row, at starting with the
// env named on the target, ends on the old node instead of running forward.
func TestBootEndsACutRollbackOnTheOldNode(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	m := n.seedMove(t, "m-rb", n.dev.ID, move.Starting, true)
	must(t, n.st.Environments.SetNode(ctx, n.dev.ID, "w1"))
	if _, ok := n.orch.strandedByOlder(ctx, m); ok {
		t.Fatal("no mark: a starting row with the env on the target runs on")
	}
	must(t, n.orch.markRolling(ctx, m.ID))
	if _, ok := n.orch.strandedByOlder(ctx, m); !ok {
		t.Fatal("a cut rollback was not ended")
	}
}

// A job whose move is rolling back is not resumed after a crash: boot fails
// it, and the boot rule ends the row on the old node.
func TestRollingBackMoveJobIsNotResumed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	m := n.seedMove(t, "m-roll", n.dev.ID, move.Starting, true)
	j, err := n.st.Jobs.Get(ctx, n.seedJob(t, m, job.Running, nil))
	must(t, err)
	if !n.orch.moveJobResumes(j) {
		t.Fatal("a running move job is not resumed")
	}
	must(t, n.orch.markRolling(ctx, m.ID))
	if n.orch.moveJobResumes(j) {
		t.Fatal("a job cut mid rollback was resumed")
	}
	must(t, n.st.Environments.SetNode(ctx, n.dev.ID, "w1"))
	if _, ok := n.orch.strandedByOlder(ctx, m); !ok {
		t.Fatal("the boot rule did not end the cut rollback")
	}
}

// A deploy queued before a move row (or before a boot's rollback) refuses at
// its turn instead of starting containers on the node the move is leaving.
func TestRunGatesRefuseWhileAMoveRowIsUnfinished(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	if err := n.orch.runGateEnv(ctx, n.dev.ID); err != nil {
		t.Fatalf("no move: %v", err)
	}
	m := n.seedMove(t, "m-run", n.dev.ID, move.Queued, true)
	if err := n.orch.runGateEnv(ctx, n.dev.ID); err != nil {
		t.Fatalf("a move that has not stopped the env holds a deploy: %v", err)
	}
	m.Phase = move.Final
	must(t, n.st.Moves.Update(ctx, m))
	for name, err := range map[string]error{"env": n.orch.runGateEnv(ctx, n.dev.ID), "tile": n.orch.runGateTile(ctx, n.devT.ID)} {
		if _, ok := errs.IsConflict(err); !ok || !strings.Contains(err.Error(), "This environment is moving. Try again when the move is done.") {
			t.Fatalf("%s gate = %v", name, err)
		}
	}
	m.Phase = move.Cleaning // leftovers only
	must(t, n.st.Moves.Update(ctx, m))
	if err := n.orch.runGateEnv(ctx, n.dev.ID); err != nil {
		t.Fatalf("cleaning: %v", err)
	}
}

// The version check is asked again where the copy runs: a move that was
// planned on one build and resumed on another, and a worker that reports no
// version at all, end rolled back with the plan's sentence; a copy back stays.
func TestMoveJobRepeatsTheVersionCheck(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newTwoNodes(t, withSetup(func(o *Orchestrator) { o.cfg.Version = "v9.9.9" }))
	n.fillVolume(t, n.dev)
	n.orch.mesh.Report(ctx, "w1", worker.Facts{Arch: "arm64", Version: "v9.8.0"})
	m := EnvMove{ID: "m-v", EnvID: n.dev.ID, FromNode: n.ctl.ID, ToNode: "w1", Live: true, Phase: move.Syncing, StartedAt: time.Now().UTC()}
	must(t, n.st.Moves.Create(ctx, m))
	err := n.orch.runMove(ctx, &jobs.Run{Log: io.Discard}, moveJob{MoveID: m.ID, EnvID: n.dev.ID})
	got, _ := n.st.Moves.Get(ctx, m.ID)
	if got.Phase != move.RolledBack || !strings.Contains(got.Error, "runs stackr v9.8.0, the panel runs v9.9.9. Put both on the same version first.") {
		t.Fatalf("row = %s %q (err %v)", got.Phase, got.Error, err)
	}
	b := EnvMove{ID: "m-v-back", EnvID: n.dev.ID, FromNode: "w1", ToNode: n.ctl.ID, Live: true, Phase: move.Copying, StartedAt: time.Now().UTC()}
	must(t, n.st.Moves.Create(ctx, b))
	n.orch.mesh.Report(ctx, "w1", worker.Facts{Arch: "arm64"}) // no version at all
	err = n.orch.runMove(ctx, &jobs.Run{Log: io.Discard}, moveJob{MoveID: b.ID, EnvID: n.dev.ID})
	gb, _ := n.st.Moves.Get(ctx, b.ID)
	if err == nil || !strings.Contains(err.Error(), "Put both on the same version first.") || gb.Phase != move.Copying {
		t.Fatalf("copy back: err %v phase %s", err, gb.Phase)
	}
}

// Only a copy back row without the partial folder mark is an older build's.
func TestLegacyCopyBackIsOneWithoutThePartialMark(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	if !n.orch.legacyBack(ctx, "old-back") {
		t.Fatal("a row with no mark is an older build's")
	}
	must(t, n.orch.rememberSince(ctx, "new-back", time.Now()))
	if n.orch.legacyBack(ctx, "new-back") {
		t.Fatal("a row this build made is not legacy")
	}
}

// A delete does not fail on a leftover on a node that does not answer: it is
// noted, and the node's return removes it.
func TestDeleteKeepsAnOfflineLeftoverForTheNodeReturn(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	n.seedMove(t, "m1-back", n.dev.ID, move.Cleaning, true)
	back, _ := n.st.Moves.Get(ctx, "m1-back")
	back.FromNode, back.ToNode = "w1", n.ctl.ID
	must(t, n.st.Moves.Update(ctx, back))
	n.wFake.Containers = []docker.Container{{
		ID: "left1", Name: "left1", State: "running", Image: "nginx:1",
		Labels: map[string]string{tile.LabelTile: n.devT.ID, tile.LabelRole: "replica"},
	}}
	n.wFake.Err = map[string]error{"List": errors.New("node down")}
	e, err := n.orch.envs.Get(ctx, n.dev.ID)
	must(t, err)
	ts, err := n.orch.tiles.List(ctx, n.dev.ID)
	must(t, err)
	if err := n.orch.removeMoveLeftovers(ctx, e, ts); err != nil {
		t.Fatalf("a delete failed on an offline leftover: %v", err)
	}
	rows, _ := n.st.Settings.ListPrefix(ctx, cleanupKeyPrefix+"w1.")
	if len(rows) != 1 {
		t.Fatalf("pending cleanups = %v", rows)
	}
	n.wFake.Err = nil // the node is back
	n.orch.runPendingCleanups(ctx, "w1")
	if rows, _ = n.st.Settings.ListPrefix(ctx, cleanupKeyPrefix+"w1."); len(rows) != 0 {
		t.Fatalf("pending cleanups after the return = %v", rows)
	}
	if !sawCall(n.wFake, "StopRemove(left1)") && !sawCall(n.wFake, "Stop(left1)") {
		t.Fatalf("the leftover was not removed: %v", callNames(n.wFake))
	}
}

// A copy back stuck at cleaning (the old side runs) does not hold the tail:
// the env's placement goes back and the row stays for its leftovers.
func TestCleaningCopyBackDoesNotHoldTheTail(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	pw := n.placement(t, "pw", "w1")
	must(t, n.st.Environments.SetPlacement(ctx, n.dev.ID, pw.ID)) // the move put it here
	orig := n.seedMove(t, "m1", n.dev.ID, move.RolledBack, true)
	orig.Error = "tile 3 did not start"
	must(t, n.st.Moves.Update(ctx, orig))
	b := n.seedMove(t, "m1-back", n.dev.ID, move.Cleaning, true)
	b.FromNode, b.ToNode = "w1", n.ctl.ID
	must(t, n.st.Moves.Update(ctx, b))
	was := n.eu.ID
	_ = n.orch.moveTail(ctx, moveJob{MoveID: "m1", EnvID: n.dev.ID, Was: &was}, b, errors.New("node w1 does not answer"))
	if e, _ := n.orch.envs.Get(ctx, n.dev.ID); e.PlacementID != n.eu.ID {
		t.Fatalf("placement = %q, want it put back", e.PlacementID)
	}
	if got, _ := n.st.Moves.Get(ctx, b.ID); got.Phase != move.Cleaning {
		t.Fatalf("the back row ended: %s", got.Phase)
	}
}

// The note a Start the old copy leaves goes with the other per-move notes.
func TestForgetBackDropsTheOldCopyNote(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	must(t, n.st.Settings.Set(ctx, oldCopyKeyPrefix+"m9-back", "1"))
	n.orch.forgetBack(ctx, "m9")
	if _, ok, _ := n.st.Settings.Get(ctx, oldCopyKeyPrefix+"m9-back"); ok {
		t.Fatal("the oldcopy note stayed")
	}
}
