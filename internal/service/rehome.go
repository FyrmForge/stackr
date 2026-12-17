package service

import (
	"context"
	"errors"
	"log/slog"
	"slices"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/promote"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/planfile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// An env with nothing on it takes a pin with no question and no move: the
// promote that carries the pin re-homes it first, so it is deployed on the
// pinned node and never on the old one.

// envEmpty says nothing runs on the env and no data is on it. Not empty when
// ANY of these holds: a volume row of the env (orphaned ones too), an
// operated instance row, a tile with a host: mount, a container of any of
// its tiles (stopped ones too), or a read or Docker call that failed. An env
// that never had a node is empty. Cannot tell: not empty.
// pmIdle is not this: it ignores orphaned volumes.
func (o *Orchestrator) envEmpty(ctx context.Context, envID string) bool {
	e, err := o.store.Environments.Get(ctx, envID)
	if err != nil {
		return false
	}
	vs, err := o.store.Volumes.ListByScope(ctx, "env", envID)
	if err != nil {
		return false
	}
	if e.NodeID == "" { // nothing ever ran: its volumes are rows with no data yet
		return !slices.ContainsFunc(vs, func(v store.Volume) bool { return v.NodeID != "" })
	}
	if len(vs) > 0 {
		return false
	}
	ts, err := o.store.Tiles.ListByEnv(ctx, envID)
	if err != nil {
		return false
	}
	for _, t := range ts {
		if _, err := o.store.OperatedInstances.GetByTile(ctx, t.ID); !errors.Is(err, errs.ErrNotFound) {
			return false // an instance row, or a read that failed
		}
		for _, l := range tile.Lines(t.Volumes) {
			if m, err := tile.ParseMount(l); err == nil && m.Kind == tile.MountHost {
				return false
			}
		}
	}
	nctx := docker.WithNode(ctx, e.NodeID)
	for _, t := range ts {
		if cs, err := o.docker.List(nctx, map[string]string{tile.LabelTile: t.ID}); err != nil || len(cs) > 0 {
			return false
		}
	}
	return true
}

// emptyMoveFact is the plan's fact for an empty env pinned to target: only
// the target's checks (an offline old node never blocks it), no downtime.
func (o *Orchestrator) emptyMoveFact(ctx context.Context, e store.Environment, target store.Placement) (planfile.MoveFact, error) {
	from := "the current placement"
	if e.PlacementID != "" {
		if cur, err := o.store.Placements.Get(ctx, e.PlacementID); err == nil {
			from = cur.Name
		}
	}
	nm := pmPlacementNames("", from, target.NodeID, target.Name)
	cs, err := o.pmChecks(ctx, []string{e.ID}, "", target.NodeID, Needs{}, nm, nil)
	return planfile.MoveFact{From: from, To: target.Name, Checks: cs, Empty: true, Env: e.ID}, err
}

// rehomeEnv is PlacementLive.Rehome: it makes the env's pin, placement and
// node the target's in one transaction and returns ctx bound to the new
// node, so the rest of the promote deploys there. Nothing is moved: the env
// is empty (checked again here) and the target's gates must pass.
func (o *Orchestrator) rehomeEnv(ctx context.Context, envID string, w promote.PlacementWrite) (context.Context, error) {
	return o.rehomeEnvBy(ctx, &Principal{User: User{ID: "configfile"}}, envID, w)
}

// rehomeEnvBy is rehomeEnv with who asked for it, for the audit.
func (o *Orchestrator) rehomeEnvBy(ctx context.Context, by *Principal, envID string, w promote.PlacementWrite) (context.Context, error) {
	e, err := o.store.Environments.Get(ctx, envID)
	if err != nil {
		return ctx, err
	}
	st, err := o.store.Stacks.Get(ctx, e.StackID)
	if err != nil {
		return ctx, err
	}
	p, err := o.store.Placements.GetByName(ctx, w.Refs[0])
	if err != nil {
		return ctx, err
	}
	path := envPath(st, e)
	if p.NodeID == "" {
		return ctx, errs.Conflictf("%s has no node yet; %s would have nowhere to run.", p.Name, path)
	}
	if e.NodeID == p.NodeID && e.PlacementID == p.ID {
		return docker.WithNode(ctx, p.NodeID), nil
	}
	if !o.envEmpty(ctx, e.ID) {
		return ctx, errs.Conflictf("%s has something on it now, so the pin needs a move. Confirm the move, then promote again.", path)
	}
	// A first deploy that is still pulling has nothing on the node yet, so the
	// env reads empty: the node must not switch under it.
	if err := o.jobsTouching(ctx, e.ID, path); err != nil {
		return ctx, err
	}
	nm := pmPlacementNames("", "", p.NodeID, p.Name)
	cs, err := o.pmChecks(ctx, []string{e.ID}, "", p.NodeID, Needs{}, nm, nil)
	if err != nil {
		return ctx, err
	}
	if !pmOK(cs) {
		return ctx, errs.Conflictf("%s cannot move to %s: %s", path, p.Name, pmFailedChecks(cs))
	}
	if err := o.erroringDiskGate(ctx, p.NodeID); err != nil {
		return ctx, err
	}
	if _, err := o.diskCheck(ctx, p.NodeID); err != nil {
		return ctx, err
	}
	err = o.store.Tx(ctx, func(tx store.Tx) error {
		if w.Scope == ScopeEnv {
			if err := o.setEnvPin(ctx, tx, e.ID, &p.ID); err != nil {
				return err
			}
		}
		if err := tx.Environments.SetPlacement(ctx, e.ID, p.ID); err != nil {
			return err
		}
		if err := tx.Environments.SetNode(ctx, e.ID, p.NodeID); err != nil {
			return err
		}
		return o.auditPlacement(ctx, tx, by, "placement.pin", ScopeEnv, e.ID, "placement "+p.Name)
	})
	if err != nil {
		return ctx, err
	}
	if e.NodeID != "" && e.NodeID != p.NodeID && e.Network != "" {
		if err := o.docker.RemoveNetwork(docker.WithNode(ctx, e.NodeID), e.Network); err != nil {
			slog.Warn("rehome: old network kept", "env", e.Slug, "node", e.NodeID, "err", err)
		}
	}
	nctx := docker.WithNode(ctx, p.NodeID)
	o.ensureMesh(nctx)
	o.kickMesh()
	// Managed DNS follows the ingress node, which an env with no pick takes
	// from its own node: the records are looked at again at once. A move's
	// "keep DNS" is no part of a re-home, nothing ran there.
	o.dnsKick.Kick()
	return nctx, nil
}

// jobsTouching refuses while a job other than the caller's own runs on the env
// or its tiles. One that only waits or is queued finds the env's node when it
// starts.
func (o *Orchestrator) jobsTouching(ctx context.Context, envID, path string) error {
	ts, err := o.store.Tiles.ListByEnv(ctx, envID)
	if err != nil {
		return err
	}
	ids := []string{"env:" + envID}
	for _, t := range ts {
		ids = append(ids, t.ID)
	}
	js, err := o.store.Jobs.ListTouching(ctx, ids, "", 50)
	if err != nil {
		return err
	}
	self := jobs.IDOf(ctx)
	if slices.ContainsFunc(js, func(j store.Job) bool { return j.ID != self && j.State == job.Running }) {
		return errs.Conflictf("Something is still running on %s. Wait for it, then try again.", path)
	}
	return nil
}
