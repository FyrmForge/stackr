package service

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/move"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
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
