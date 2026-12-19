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
