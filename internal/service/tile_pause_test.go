package service

import (
	"context"
	"errors"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/environment"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
)

func TestCreateTileRespectsEnvironmentPause(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newWorld(t)
	o := w.orch
	other, err := o.CreateEnv(ctx, w.stack, "other", EnvSpec{Type: environment.Static, FromKind: environment.FromBranch})
	must(t, err)
	step, err := o.jobs.EnqueueStep(ctx, jobs.Step{
		OperationID: "move-dev", Phase: "move", Resources: []string{"env:" + w.env}, Kind: "tile-pause-test", Payload: "{}",
	})
	must(t, err)

	image := Tile{StackID: w.stack, EnvironmentID: w.env, Name: "web", Kind: tile.Image, ImageRef: "nginx:1"}
	if _, err := o.CreateTile(ctx, image); !errors.Is(err, jobs.ErrPaused) {
		t.Errorf("create image tile during pause = %v", err)
	}
	if _, err := o.CreateOperatedTile(ctx, Tile{EnvironmentID: w.env, Name: "pg"}, "postgres", 0); !errors.Is(err, jobs.ErrPaused) {
		t.Errorf("create operated tile during pause = %v", err)
	}
	if _, err := o.CreateSliceTile(ctx, w.env, "db", "shop:dev:pg", "", nil); !errors.Is(err, jobs.ErrPaused) {
		t.Errorf("create slice tile during pause = %v", err)
	}
	if rows, err := o.tiles.List(ctx, w.env); err != nil || len(rows) > 0 {
		t.Fatalf("tiles in paused environment = %+v, error = %v", rows, err)
	}
	otherImage := image
	otherImage.EnvironmentID = other.ID
	_, err = o.CreateTile(ctx, otherImage)
	must(t, err)

	w.wait(t, step.ID)
	must(t, o.jobs.Resolve(ctx, step.OperationID, step.ID))
	_, err = o.CreateTile(ctx, image)
	must(t, err)
}
