package servicetest

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/backup"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// RunningMovePromotion records the durable promotion stage and returns a
// function which records successful completion for a presentation test.
func (e *Env) RunningMovePromotion(t *testing.T, envID, releaseID, target string, number int) (string, func()) {
	t.Helper()
	ctx := t.Context()
	env, err := e.Store.Environments.Get(ctx, envID)
	must(t, err)
	m := store.EnvMove{
		ID: uuid.NewString(), EnvID: envID, FromNode: env.NodeID, ToNode: target,
		Phase: "starting", StartedAt: time.Now(), Format: store.EnvMoveBackup,
	}
	promote := map[string]any{"ReleaseID": releaseID, "ReleaseNumber": number, "JobID": "promotion-job"}
	op := map[string]any{
		"Plan": map[string]string{"EnvID": envID, "From": env.NodeID, "To": target, "FromName": "near", "ToName": "far"},
		"Step": "promote-release", "State": "running", "JobID": "promotion-job", "SourceTouched": true, "Promote": promote,
	}
	data, err := json.Marshal(op)
	must(t, err)
	m.Operation = string(data)
	must(t, e.Store.Moves.Create(ctx, m))
	return m.ID, func() {
		t.Helper()
		finished := time.Now()
		m.Phase, m.FinishedAt = "done", &finished
		promote["Applied"] = struct{}{}
		data, err := json.Marshal(op)
		must(t, err)
		m.Operation = string(data)
		must(t, e.Store.Moves.Update(ctx, m))
	}
}

// InterruptedMoveSource seeds a stopped replica with a pinned release. The
// first move fails when disabling its restarts; a recovery check inspects it.
func (e *Env) InterruptedMoveSource(t *testing.T, seeded Tile, beforeInspect func(context.Context) error) service.Docker {
	t.Helper()
	ctx := t.Context()
	release := e.Release(t, seeded.Stack, 1)
	row, err := e.Store.Tiles.Get(ctx, seeded.ID)
	must(t, err)
	must(t, e.Store.ReleaseTiles.Create(ctx, store.ReleaseTile{
		ID: uuid.NewString(), ReleaseID: release, Slug: row.Slug, Repo: row.ImageRef,
		Digest: "sha256:" + strings.Repeat("a", 64),
	}))
	env, err := e.Store.Environments.Get(ctx, seeded.Env)
	must(t, err)
	env.ReleaseID = &release
	must(t, e.Store.Environments.Update(ctx, env))
	const id = "interrupted-move-source"
	e.Docker.Locked(func() {
		e.Docker.Containers = append(e.Docker.Containers, docker.Container{
			ID: id, Name: id, State: "exited", Labels: map[string]string{tile.LabelTile: row.ID, tile.LabelRole: "replica"},
		})
		if e.Docker.Details == nil {
			e.Docker.Details = make(map[string]docker.Detail)
		}
		e.Docker.Details[id] = docker.Detail{ID: id, State: "exited", RestartPolicy: "no"}
	})
	return interruptedMoveSource{Docker: e.Docker, id: id, beforeInspect: beforeInspect}
}

type interruptedMoveSource struct {
	service.Docker
	id            string
	beforeInspect func(context.Context) error
}

func (d interruptedMoveSource) UpdateRestart(ctx context.Context, id, policy string) error {
	if id == d.id {
		return errors.New("restart policy result unknown")
	}
	return d.Docker.UpdateRestart(ctx, id, policy)
}

func (d interruptedMoveSource) Inspect(ctx context.Context, id string) (docker.Detail, error) {
	if id == d.id && d.beforeInspect != nil {
		if err := d.beforeInspect(ctx); err != nil {
			return docker.Detail{}, err
		}
	}
	return d.Docker.Inspect(ctx, id)
}

// StoppedTile leaves a stopped replica in the Docker inventory.
func (e *Env) StoppedTile(id string) {
	e.Docker.Locked(func() {
		e.Docker.Containers = append(e.Docker.Containers, docker.Container{
			ID: id, State: "exited", Labels: map[string]string{tile.LabelTile: id, tile.LabelRole: "replica"},
		})
	})
}

// TileState sets the state of the tile's one replica (added the first time),
// so the tile's status word reads that state.
func (e *Env) TileState(id, state string) {
	e.Docker.Locked(func() {
		for i := range e.Docker.Containers {
			if e.Docker.Containers[i].Labels[tile.LabelTile] == id {
				e.Docker.Containers[i].State = state
				return
			}
		}
		e.Docker.Containers = append(e.Docker.Containers, docker.Container{
			ID: id, State: state, Labels: map[string]string{tile.LabelTile: id, tile.LabelRole: "replica"},
		})
	})
}

// CompletedMoveArchive records a cleaned move and its backup for presentation tests.
func (e *Env) CompletedMoveArchive(t *testing.T, orgID, envID string) (moveID, runID string) {
	t.Helper()
	ctx := t.Context()
	volumeID := e.Volume(t, "env", envID, uuid.NewString())
	dests, err := e.Store.BackupDests.ListByOrg(ctx, nil)
	must(t, err)
	var dest string
	for _, d := range dests {
		if d.Kind == backup.Local {
			dest = d.ID
			break
		}
	}
	if dest == "" {
		t.Fatal("missing local backup destination")
	}
	now := time.Now().UTC()
	moveID, runID = uuid.NewString(), uuid.NewString()
	run := store.BackupRun{ID: runID, VolumeID: &volumeID, DestID: dest, Trigger: backup.MoveTrigger(moveID),
		Kind: backup.KindVolume, Status: backup.Done, CreatedAt: now.Add(-time.Second), FinishedAt: &now,
		ObjectKey: backup.ObjectKey(backup.MovePrefix(orgID, volumeID, moveID), "test-archive-"+runID+".tar.gz.age", now), SizeBytes: 100}
	must(t, e.Store.BackupRuns.Create(ctx, run))
	op := map[string]any{
		"Plan": map[string]any{"EnvID": envID, "OrgID": orgID, "Destination": dest,
			"Volumes": []store.Volume{{ID: volumeID, Slug: "uploads"}}},
		"Step": "clean-source", "State": "succeeded", "JobID": "clean-job", "TargetVerified": "start-job",
		"SourceTouched": true, "TargetMayWrite": true, "Restored": map[string]bool{volumeID: true},
		"Backups": map[string]string{volumeID: runID}, "RestoreStorage": map[string]string{volumeID: "restored"},
		"TargetStorage": map[string]string{volumeID: "verified"},
		"Cleanup":       []map[string]string{{"ID": volumeID, "kind": "volume", "name": "uploads", "status": "removed"}},
	}
	data, err := json.Marshal(op)
	must(t, err)
	must(t, e.Store.Moves.Create(ctx, store.EnvMove{ID: moveID, EnvID: envID, Format: store.EnvMoveBackup,
		Phase: "done", StartedAt: now.Add(-time.Minute), FinishedAt: &now, Operation: string(data)}))
	return moveID, runID
}

// WaitForEnvPin checks the stored override as well as the effective placement.
func (e *Env) WaitForEnvPin(t *testing.T, envID, placement string) {
	t.Helper()
	target, err := e.Store.Placements.GetByName(t.Context(), placement)
	must(t, err)
	deadline := time.Now().Add(5 * time.Second)
	for {
		env, err := e.Store.Environments.Get(t.Context(), envID)
		must(t, err)
		if env.PinPlacementID != nil && *env.PinPlacementID == target.ID && env.PlacementID == target.ID {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("waiting for %s pin on %s: placement=%s pin=%v", placement, envID, env.PlacementID, env.PinPlacementID)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
