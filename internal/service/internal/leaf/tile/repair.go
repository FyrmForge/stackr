package tile

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

type repairStarter interface {
	StartWithoutRemoval(context.Context, string) error
	UpdateRestart(context.Context, string, string) error
}

// StartRepairReplica creates and records the container before starting it.
// Both an uncertain launch and an unhealthy replica retain their container
// and volumes. Only the identified new replica can be stopped on failure.
func (l *Leaf) StartRepairReplica(ctx context.Context, t store.Tile, spec docker.ContainerSpec, log io.Writer, record func(string) error) error {
	starter, ok := l.docker.(repairStarter)
	if !ok {
		return errs.Refusedf("The executor cannot safely retain a repair replica.")
	}
	ctx, err := l.at(ctx, t.EnvironmentID)
	if err != nil {
		return err
	}
	if err := l.rules(ctx, t); err != nil {
		return err
	}
	restart := spec.Restart
	spec.Restart = "no"
	id, err := l.docker.Create(ctx, replica(t, spec))
	if err != nil {
		return err
	}
	if err := record(id); err != nil {
		return err
	}
	if err := starter.StartWithoutRemoval(ctx, id); err != nil {
		return l.stopUnverifiedRepairReplica(ctx, id, err)
	}
	if err := l.early(ctx, t, id, true); err != nil {
		return l.stopUnverifiedRepairReplica(ctx, id, fmt.Errorf("apply replica firewall rules: %w", err))
	}
	if err := l.gate(ctx, id, time.Duration(t.HealthExecStartPeriodS)*time.Second); err != nil {
		if ctx.Err() == nil {
			err = l.lastWords(ctx, id, err, log)
		}
		return l.stopUnverifiedRepairReplica(ctx, id, err)
	}
	return starter.UpdateRestart(ctx, id, restart)
}

func (l *Leaf) stopUnverifiedRepairReplica(ctx context.Context, id string, cause error) error {
	stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	if err := l.docker.Stop(stopCtx, id); err != nil {
		return errors.Join(cause, fmt.Errorf("could not confirm the unverified replica stopped: %w", err))
	}
	return cause
}
