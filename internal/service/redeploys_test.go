package service

import (
	"context"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/opmember"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// A backup that ran after a failed deploy is not what the tile's last deploy
// did: the tile is still redeployed.
func TestBackupAfterAFailedDeployKeepsTheRedeploy(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	api := w.tile(t, "api", false)
	for i, x := range []struct {
		kind  string
		state string
	}{
		{string(kindDeploy), job.Done},
		{string(kindDeploy), job.Failed},
		{string(kindBackup), job.Done},
	} {
		j := job.NewQueued(ctx, x.kind, []string{api.ID}, "{}", nil, t.TempDir())
		j.State, j.CreatedAt = x.state, time.Now().Add(time.Duration(i-10)*time.Minute)
		must(t, w.st.Jobs.Create(ctx, j))
	}
	got, err := w.orch.reachedByRedeploy(ctx, api)
	must(t, err)
	if !got {
		t.Error("the tile with a failed deploy is not redeployed")
	}
}

// putJob writes a job row on the lock set, created ago before now. A finished
// state gets a finish time too.
func putJob(t *testing.T, o *Orchestrator, kind, state string, ago time.Duration, lock ...string) store.Job {
	t.Helper()
	ctx := context.Background()
	j := job.NewQueued(ctx, kind, lock, "{}", nil, t.TempDir())
	at := time.Now().Add(-ago)
	j.State, j.CreatedAt = state, at
	if job.Terminal(state) {
		j.FinishedAt = &at
	}
	must(t, o.store.Jobs.Create(ctx, j))
	return j
}

// A nightly backup stops and starts the app, but the app's last job is the
// deploy before it. A restore changes the app, so it stays the shown job.
func TestShownLastJobSkipsBackups(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	api := w.tile(t, "api", false)
	deploy := putJob(t, w.orch, string(kindDeploy), job.Done, 30*time.Minute, api.ID)
	putJob(t, w.orch, string(kindBackup), job.Done, 10*time.Minute, api.ID)
	got, ok, err := w.orch.jobRows.LastShown(ctx, api.ID)
	must(t, err)
	if !ok || got.ID != deploy.ID {
		t.Fatalf("shown last job = %s %v, want the deploy", got.Kind, ok)
	}
	restore := putJob(t, w.orch, string(kindRestore), job.Done, 5*time.Minute, api.ID)
	got, ok, err = w.orch.jobRows.LastShown(ctx, api.ID)
	must(t, err)
	if !ok || got.ID != restore.ID {
		t.Errorf("shown last job = %s %v, want the restore", got.Kind, ok)
	}
}

// A queued deploy stays the one an upgrade must wait for when a backup or a
// restore is queued behind it.
func TestUpgradeRefusedWhileADeployIsBehindABackup(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{string(kindBackup), string(kindRestore)} {
		t.Run(kind, func(t *testing.T) {
			w := newWorld(t)
			api := w.tile(t, "api", false)
			putJob(t, w.orch, string(kindDeploy), job.Queued, 10*time.Minute, api.ID)
			putJob(t, w.orch, kind, job.Queued, 5*time.Minute, api.ID)
			if err := w.orch.noLiveDeploy(context.Background(), upgradePlan{tiles: []Tile{api}}); err == nil {
				t.Error("upgrade allowed while a queued deploy waits behind a " + kind)
			}
		})
	}
}

// A volume move that failed after its copy is still cut off when a backup or
// a restore ran after it, but a deploy after it hides it, as before.
func TestCutOffMoveSeenPastALaterBackup(t *testing.T) {
	r := newMoveRig(t)
	v := r.v
	v.Name = moveTarget(v.ID)
	ctx := context.Background()
	putJob(t, r.orch, string(kindVolumeToDisk), job.Failed, 10*time.Minute, r.tl.ID)
	for _, kind := range []string{string(kindBackup), string(kindRestore)} {
		putJob(t, r.orch, kind, job.Done, 5*time.Minute, r.tl.ID)
		cut, err := r.orch.cutOffMove(ctx, v)
		must(t, err)
		if !cut {
			t.Errorf("a later %s hides the cut off move", kind)
		}
	}
	putJob(t, r.orch, string(kindDeploy), job.Done, 1*time.Minute, r.tl.ID)
	cut, err := r.orch.cutOffMove(ctx, v)
	must(t, err)
	if cut {
		t.Error("a later deploy does not hide the cut off move")
	}
}

// A stopped tile's last deploy is kept for the rest of the panel, even when a
// backup of the same tile is newer.
func TestPruneKeepsTheDeployUnderALaterBackup(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	api := w.tile(t, "api", false)
	deploy := putJob(t, w.orch, string(kindDeploy), job.Done, 30*time.Minute, api.ID)
	putJob(t, w.orch, string(kindBackup), job.Done, 10*time.Minute, api.ID)
	if !w.orch.jobsToKeep(context.Background())[deploy.ID] {
		t.Error("the tile's last deploy is pruned under a newer backup")
	}
}

// A volume's app with a queued delete and a backup queued after it: the delete
// is the app's last job, so the volume is still detached and may go.
func TestDeleteChecksSeePastALaterBackup(t *testing.T) {
	r := newMoveRig(t)
	ctx := context.Background()
	putJob(t, r.orch, string(kindDelete), job.Queued, 10*time.Minute, r.tl.ID)
	putJob(t, r.orch, string(kindBackup), job.Queued, 5*time.Minute, r.tl.ID)
	if _, _, err := r.orch.deleteChecks(ctx, r.v); err != nil {
		t.Errorf("a later backup hides the queued delete: %v", err)
	}
}

// A primary with a stopped container is not started while a restore of its
// volume runs. A restore that is only queued starts nothing it stopped, so it
// does not hold the start back. A failover job does not block its own switchover.
func TestPrimaryNotStartedDuringARestore(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		state string
		held  bool
	}{{job.Running, true}, {job.Queued, false}} {
		t.Run(c.state, func(t *testing.T) {
			w := newOpWorld(t)
			inst := w.r.inst
			w.r.sims["ctl"].cs = append(w.r.sims["ctl"].cs, simCtr{Container: docker.Container{ID: "c-prim", Name: "prim", State: "exited",
				Labels: map[string]string{tile.LabelTile: inst.TileID, tile.LabelRole: "replica"}}})
			fo := w.member(t, w.rep.ID)
			fo.Role = opmember.Primary
			putJob(t, w.orch, string(kindRestore), c.state, time.Minute, inst.TileID)
			w.r.mu.Lock()
			w.r.events = nil
			w.r.mu.Unlock()
			must(t, w.orch.startMember(ctx, fo))
			if got := w.r.saw("start prim"); got != !c.held {
				t.Errorf("primary started = %v during a %s restore, want %v: %v", got, c.state, !c.held, w.r.events)
			}
		})
	}
	w := newOpWorld(t)
	inst := w.r.inst
	w.r.sims["ctl"].cs = append(w.r.sims["ctl"].cs, simCtr{Container: docker.Container{ID: "c-prim", Name: "prim", State: "running",
		Labels: map[string]string{tile.LabelTile: inst.TileID, tile.LabelRole: "replica"}}})
	fo := w.member(t, w.rep.ID)
	fo.Role = opmember.Primary
	own := putJob(t, w.orch, string(kindFailover), job.Running, time.Minute, inst.TileID)
	tl := w.r.tile()
	if err := w.orch.mayHandOver(ctx, tl, fo, "w1", own.ID); err != nil {
		t.Errorf("a failover job blocks its own switchover: %v", err)
	}
	if err := w.orch.mayHandOver(ctx, tl, fo, "w1", ""); err == nil {
		t.Error("a running failover job does not block another switchover")
	}
}

// Last skips a restore, done or running: the tile's own last job is the deploy
// under them. History still lists them.
func TestLastSkipsRestores(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	api := w.tile(t, "api", false)
	deploy := putJob(t, w.orch, string(kindDeploy), job.Done, 30*time.Minute, api.ID)
	putJob(t, w.orch, string(kindRestore), job.Done, 10*time.Minute, api.ID)
	putJob(t, w.orch, string(kindRestore), job.Running, 5*time.Minute, api.ID)
	got, ok, err := w.orch.jobRows.Last(ctx, api.ID)
	must(t, err)
	if !ok || got.ID != deploy.ID {
		t.Errorf("Last = %s %v, want the deploy under the restores", got.Kind, ok)
	}
	hist, err := w.orch.jobRows.History(ctx, []string{api.ID}, 10)
	must(t, err)
	if len(hist) != 3 {
		t.Errorf("History lists %d jobs, want the deploy and both restores", len(hist))
	}
}

// A deploy whose dependency is parked on a param waits, even when a backup of
// that dependency was queued after the park.
func TestDeployWaitsForAParkedDependencyUnderABackup(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	db := w.tile(t, "db", false)
	api, err := w.orch.CreateTile(ctx, Tile{StackID: w.stack, EnvironmentID: w.env, Name: "api",
		Kind: tile.Image, ImageRef: "nginx:1", ContainerPort: 80, DependsOn: "db"})
	must(t, err)
	parked := job.NewQueued(ctx, string(kindDeploy), []string{db.ID}, "{}", nil, t.TempDir())
	param := "DB_URL"
	parked.State, parked.WaitingParam = job.Waiting, &param
	parked.CreatedAt = time.Now().Add(-10 * time.Minute)
	must(t, w.orch.store.Jobs.Create(ctx, parked))
	putJob(t, w.orch, string(kindBackup), job.Done, 5*time.Minute, db.ID)
	j, err := w.orch.Deploy(ctx, api.ID)
	must(t, err)
	if got := w.waiting(t, j.ID); got.State != job.Waiting {
		t.Errorf("deploy = %s %q, want waiting on the dependency's param", got.State, got.Error)
	}
}
