package service

import (
	"context"
	"io"

	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
)

// RunDeleteForTest runs a delete job for tileID queued under onRemove, the
// way the runner would when the job starts.
func (o *Orchestrator) RunDeleteForTest(ctx context.Context, tileID, onRemove string) error {
	return o.runDelete(ctx, &jobs.Run{Log: io.Discard}, tileJob{TileID: tileID, OnRemove: onRemove})
}
