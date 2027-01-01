package service

import (
	"context"
	"io"
	"sync"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// RunSchedule fires a schedule as the cron would.
func (o *Orchestrator) RunSchedule(ctx context.Context, s BackupSchedule) error {
	return o.scheduleBackup(ctx, s)
}

// DumpBeforeDrop is what a removal calls before a slice is dropped.
func (o *Orchestrator) DumpBeforeDrop(ctx context.Context, p Provision) error {
	return o.dumpBeforeDrop(ctx, "", p, io.Discard)
}

// WithReadyWait shortens the wait for an engine.
func WithReadyWait(wait, poll time.Duration) Option {
	return withSetup(func(o *Orchestrator) { o.engines.ReadyWait, o.engines.ReadyPoll = wait, poll })
}

// InstanceLock is the lock every change of an instance's slices holds.
func (o *Orchestrator) InstanceLock(id string) sync.Locker { return o.engines.Lock(id) }

// StartOwedRestores is the boot step.
func (o *Orchestrator) StartOwedRestores(ctx context.Context) { o.startOwedRestores(ctx) }

// MarkStopping is what a backup saves before it stops an instance.
func (o *Orchestrator) MarkStopping(ctx context.Context, instanceID string, it store.Tile) (func(), error) {
	return o.markStopping(ctx, instanceID, it)
}
