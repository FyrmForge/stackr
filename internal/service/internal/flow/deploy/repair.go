package deploy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/params"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/settings"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/startguard"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// RepairableImage reports whether preparing the tile is safe for add-only
// repair without introducing bindings, mounts, host access or dependency work.
func (f *Flow) RepairableImage(ctx context.Context, t store.Tile, e store.Environment) (bool, error) {
	if t.Kind != tile.Image || t.HostNetwork || t.Privileged || t.Devices != "" || t.PublishedPorts != "" ||
		t.SharedNet != "" || t.Lan != "" || t.Files != "" || t.Volumes != "" || t.DependsOn != "" {
		return false, nil
	}
	rows, err := f.Domains.ListByTile(ctx, t.ID)
	if err != nil || len(rows) != 0 {
		return false, err
	}
	uses, err := f.uses(ctx, t, e)
	return len(uses) == 0, err
}

// WriteRepairInputs feeds the resolver facts and effective runtime settings
// into the caller's keyed digest without preparing or starting a container.
func (f *Flow) WriteRepairInputs(ctx context.Context, t store.Tile, e store.Environment, dst io.Writer) error {
	st, err := f.Stacks.Get(ctx, t.StackID)
	if err != nil {
		return err
	}
	snapshot, err := f.snapshot(ctx, t, e, st)
	if err != nil {
		return err
	}
	defaults, err := f.Settings.Defaults(ctx)
	if err != nil {
		return err
	}
	pids, err := f.Settings.Int(ctx, "pids_limit")
	if err != nil {
		return err
	}
	return encodeRepairInputs(dst, t, e, snapshot, defaults, pids)
}

func encodeRepairInputs(dst io.Writer, t store.Tile, e store.Environment, snapshot params.Snapshot, defaults settings.Settings, pids int) error {
	return json.NewEncoder(dst).Encode([]any{snapshot, defaults, pids, e.Network, t.EnvJSON, t.Command, t.Entrypoint})
}

// ReplicaRepair records the actual preparation inputs in a keyed digest and
// fences the operation and the container IDs before any start.
type ReplicaRepair struct {
	Inputs      io.Writer
	BeforeStart func() error
	CheckInputs func() error
	Created     func(ordinal int, id string) error
}

// AddMissingReplicas starts only the reviewed ordinals, without invoking the
// regular swap, rollout, container pruning, binding pruning or deployment hooks.
func (f *Flow) AddMissingReplicas(ctx context.Context, t store.Tile, ref string, count int, log io.Writer, repair ReplicaRepair) error {
	e, err := f.Envs.Get(ctx, t.EnvironmentID)
	if err != nil {
		return err
	}
	safe, err := f.RepairableImage(ctx, t, e)
	if err != nil {
		return err
	}
	if !safe || count != max(t.Replicas, 1) {
		return errs.Conflictf("The reviewed replica slots are no longer eligible for repair.")
	}
	if f.Preflight != nil {
		if err := f.Preflight(ctx, e, log); err != nil {
			return err
		}
	}
	r, _, _, err := f.prepare(ctx, t, ref, log, repair.Inputs)
	if err != nil {
		return err
	}
	if len(r.binds)+len(r.ports) != 0 || r.hostNet || r.pinRef != ref {
		return errs.Conflictf("The repair could not verify the reviewed image and container settings.")
	}
	if _, err := f.Images.Ensure(ctx, tile.PauseImage, "", log); err != nil {
		return err
	}
	if err := startguard.Check(ctx); err != nil {
		return err
	}
	if err := repair.BeforeStart(); err != nil {
		return err
	}
	for ordinal := 1; ordinal <= count; ordinal++ {
		if err := startguard.Check(ctx); err != nil {
			return err
		}
		if err := repair.CheckInputs(); err != nil {
			return err
		}
		s := spec(t, r)
		s.Name = fmt.Sprintf("%s-%d", r.name, ordinal)
		logf(log, "starting missing replica %s\n", s.Name)
		if err := f.Tiles.StartRepairReplica(ctx, t, s, log, func(id string) error {
			if err := repair.Created(ordinal, id); err != nil {
				return err
			}
			if err := startguard.Check(ctx); err != nil {
				return err
			}
			return repair.CheckInputs()
		}); err != nil {
			return err
		}
	}
	return nil
}

// PublishRepairRoute assigns the tile's DNS alias and VIP to the verified
// replicas. It can be repeated without starting another workload replica.
func (f *Flow) PublishRepairRoute(ctx context.Context, t store.Tile, env store.Environment, replicas []string, log io.Writer) error {
	if _, err := f.Images.Ensure(ctx, tile.PauseImage, "", log); err != nil {
		return err
	}
	if f.VIPLock != nil {
		l := f.VIPLock(ctx)
		l.Lock()
		defer l.Unlock()
	}
	if err := startguard.Check(ctx); err != nil {
		return err
	}
	return f.Tiles.RouteRepair(ctx, t, env.Network, replicas)
}
