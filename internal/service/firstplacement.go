package service

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// firstPlacementEmpty is conservative about data and unreadable inventories.
// A stopped replica, orphan volume, or operated instance can still hold data.
func (o *Orchestrator) firstPlacementEmpty(ctx context.Context, e store.Environment) bool {
	if e.ReleaseID != nil || e.NodeID == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if _, err := o.store.Nodes.Get(ctx, e.NodeID); err != nil {
		return false
	}
	volumes, err := o.store.Volumes.ListByScope(ctx, "env", e.ID)
	if err != nil || len(volumes) != 0 {
		return false
	}
	tiles, err := o.store.Tiles.ListByEnv(ctx, e.ID)
	if err != nil {
		return false
	}
	ids := []string{"env:" + e.ID}
	for _, t := range tiles {
		ids = append(ids, t.ID)
		if _, err := o.store.OperatedInstances.GetByTile(ctx, t.ID); !errors.Is(err, errs.ErrNotFound) {
			return false
		}
		for _, line := range tile.Lines(t.Volumes) {
			m, err := tile.ParseMount(line)
			if err != nil || m.Kind != tile.MountVolume {
				return false
			}
		}
	}
	deploys, err := o.store.Jobs.ListTouching(ctx, ids, string(kindDeploy), -1)
	if err != nil || slices.ContainsFunc(deploys, func(j store.Job) bool { return j.State == job.Done }) {
		return false
	}
	containers, err := o.docker.List(docker.WithNode(ctx, e.NodeID), nil)
	return err == nil && !slices.ContainsFunc(containers, func(c docker.Container) bool {
		return c.Nets[e.Network] != "" || slices.Contains(c.NetworkNames, e.Network) ||
			slices.Contains(ids, c.Labels[tile.LabelTile])
	})
}

func (o *Orchestrator) writeFirstPlacements(ctx context.Context, envs []store.Environment, p store.Placement, write func(store.Tx) error) error {
	moves := make([]envMove, 0, len(envs))
	for _, e := range envs {
		moves = append(moves, envMove{Env: e, New: p})
	}
	return o.writeFirstPlacementMoves(ctx, moves, write)
}

func (o *Orchestrator) writeFirstPlacementMoves(ctx context.Context, moves []envMove, write func(store.Tx) error) error {
	if len(moves) == 0 {
		return o.store.Tx(ctx, write)
	}
	var claims []string
	for _, move := range moves {
		e := move.Env
		st, err := o.store.Stacks.Get(ctx, e.StackID)
		if err != nil {
			return err
		}
		claims = append(claims, job.ClaimSet(job.Environment(st.OrgID, st.ID, e.ID), job.Node(e.NodeID), job.Node(move.New.NodeID))...)
	}
	return o.jobs.WithIdleResources(ctx, claims, func() error {
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		checked := map[string]bool{}
		for _, move := range moves {
			e, p := move.Env, move.New
			current, err := o.store.Environments.Get(ctx, e.ID)
			if err != nil {
				return err
			}
			if current.NodeID != e.NodeID || current.PlacementID != e.PlacementID || !o.firstPlacementEmpty(ctx, current) {
				return errs.Conflictf("The environment changed while checking its first placement. Review the pin again.")
			}
			if checked[p.NodeID] {
				continue
			}
			if err := o.nodeUp(ctx, p.NodeID); err != nil {
				return errs.Conflictf("Placement %s is offline.", p.Name)
			}
			if err := o.erroringDiskGate(ctx, p.NodeID); err != nil {
				return errs.Refusedf("Check the data disk at placement %s before pinning the environment.", p.Name)
			}
			if _, err := o.diskCheck(ctx, p.NodeID); err != nil {
				return errs.Refusedf("Check the available disk space at placement %s before pinning the environment.", p.Name)
			}
			checked[p.NodeID] = true
		}
		return o.store.Tx(ctx, func(tx store.Tx) error {
			for _, move := range moves {
				e, p := move.Env, move.New
				target, err := tx.Placements.Get(ctx, p.ID)
				if err != nil {
					return err
				}
				if target.NodeID != p.NodeID {
					return errs.Conflictf("Placement %s changed. Review the pin again.", p.Name)
				}
				if err := tx.Environments.SetPlacement(ctx, e.ID, p.ID); err != nil {
					return err
				}
				if err := tx.Environments.SetNode(ctx, e.ID, p.NodeID); err != nil {
					return err
				}
			}
			return write(tx)
		})
	})
}
