// Package jobpause owns the durable pauses used by the job queue.
package jobpause

import (
	"context"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

type Leaf struct{ pauses store.JobPauseStore }

func New(pauses store.JobPauseStore) *Leaf {
	return &Leaf{pauses: pauses}
}

func (l *Leaf) Acquire(ctx context.Context, pauses []store.JobPause) error {
	err := l.pauses.Acquire(ctx, pauses)
	if _, conflict := errs.IsConflict(err); conflict {
		return errs.Conflictf("A resource is already paused.")
	}
	return err
}

func (l *Leaf) List(ctx context.Context) ([]store.JobPause, error) {
	return l.pauses.List(ctx)
}

func (l *Leaf) Update(ctx context.Context, p store.JobPause, previousJobID string) (bool, error) {
	return l.pauses.Update(ctx, p, previousJobID)
}

func (l *Leaf) Release(ctx context.Context, resource, operationID string) (bool, error) {
	return l.pauses.Release(ctx, resource, operationID)
}
