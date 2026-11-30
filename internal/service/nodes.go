package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/environment"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// This file is how a verb says which node a Docker call is for (the
// DockerRouter fails a call that does not). Four kinds of caller:
//
//   - env-bound work runs on the env's node: withEnvNode, withEnvIDNode,
//     withTileNode;
//   - controller-only work (proxy, panel backup, builds) runs on the
//     controller: withController;
//   - multi-env jobs decide per env, inside the loop;
//   - per-node work (VIP rebuild, prune) loops over the nodes: eachNode.
//
// "The controller" is the controller row, never "this process".

// nodeLeaf is a handle on the nodes table. It holds no state worth sharing:
// subnet reservations go through the one leaf service.New wires into the
// allocators.
func (o *Orchestrator) nodeLeaf() *node.Leaf { return node.New(o.store.Nodes) }

// controllerID is the controller row's id, made first when the boot path has
// not (a database nobody bootstrapped, as in a test).
func (o *Orchestrator) controllerID(ctx context.Context) (string, error) {
	n, err := o.nodeLeaf().Controller(ctx)
	return n.ID, err
}

// isWorker reports a node that is not the controller (unknown = worker).
func (o *Orchestrator) isWorker(nodeID string) bool {
	ctl, err := o.controllerID(context.Background())
	return err != nil || nodeID != ctl
}

// envRemote reports an env that runs on a worker, not the controller.
func (o *Orchestrator) envRemote(ctx context.Context, envID string) bool {
	e, err := o.envs.Get(ctx, envID)
	if err != nil || e.NodeID == "" {
		return false
	}
	ctl, err := o.controllerID(ctx)
	return err == nil && e.NodeID != ctl
}

// withController is ctx for controller-only work.
func (o *Orchestrator) withController(ctx context.Context) (context.Context, error) {
	id, err := o.controllerID(ctx)
	if err != nil {
		return ctx, err
	}
	return docker.WithNode(ctx, id), nil
}

// unplaced is the node of an env row that has none. An env whose placement has
// no node yet waits for one (D6): that is a *PlacementNoNodeError. Otherwise
// it is a row from before nodes or a bare fixture. Routed, that is an error,
// a call without a node fails loudly instead of guessing; until the
// DockerRouter is wired nothing routes, and such an env runs on the
// controller, where every env ran before nodes.
func (o *Orchestrator) unplaced(ctx context.Context, e store.Environment) (string, error) {
	if e.PlacementID != "" {
		if down, _ := ctx.Value(tearDownKey{}).(bool); down {
			return o.controllerID(ctx)
		}
		return "", o.noNode(ctx, e)
	}
	if _, routed := o.docker.(*DockerRouter); routed {
		return "", fmt.Errorf("environment %s has no node: %w", e.Slug, docker.ErrNoNode)
	}
	return o.controllerID(ctx)
}

// withEnvNode is ctx for work on one env: its node.
func (o *Orchestrator) withEnvNode(ctx context.Context, e store.Environment) (context.Context, error) {
	id := e.NodeID
	if id == "" {
		var err error
		if id, err = o.unplaced(ctx, e); err != nil {
			return ctx, err
		}
	}
	return docker.WithNode(ctx, id), nil
}

type tearDownKey struct{}

// tearingDown marks ctx as a delete. An env still waiting for its placement's
// node (D6) never ran anywhere, so under it the env resolves to the
// controller, where every removal finds nothing and passes.
func tearingDown(ctx context.Context) context.Context {
	return context.WithValue(ctx, tearDownKey{}, true)
}

// withEnvIDNode is withEnvNode for an env id.
func (o *Orchestrator) withEnvIDNode(ctx context.Context, envID string) (context.Context, error) {
	e, err := o.store.Environments.Get(ctx, envID)
	if err != nil {
		return ctx, err
	}
	return o.withEnvNode(ctx, e)
}

// withTileNode is ctx for work on one tile: its env's node.
func (o *Orchestrator) withTileNode(ctx context.Context, tileID string) (context.Context, error) {
	t, err := o.store.Tiles.Get(ctx, tileID)
	if err != nil {
		return ctx, err
	}
	return o.withEnvIDNode(ctx, t.EnvironmentID)
}

// envNode is the node id an env runs on ("" = the controller's): the leaves
// that hold containers (tile, volume) are given it to send each Docker call
// to the right node without their callers naming one.
func (o *Orchestrator) envNode(ctx context.Context, envID string) (string, error) {
	if envID != "" {
		e, err := o.store.Environments.Get(ctx, envID)
		if err != nil {
			return "", err
		}
		if e.NodeID == "" {
			return o.unplaced(ctx, e)
		}
		return e.NodeID, nil
	}
	return o.controllerID(ctx)
}

// scopeNode is the node a volume scope lives on: an env's own; a stack's, an
// org's or a share's ("" kind) is the controller's.
func (o *Orchestrator) scopeNode(ctx context.Context, kind, id string) (string, error) {
	if kind == "env" {
		return o.envNode(ctx, id)
	}
	return o.controllerID(ctx)
}

// nodeOfEnvID is the node row an env runs on; an env with none runs on the
// controller (see withEnvNode).
func (o *Orchestrator) nodeOfEnvID(ctx context.Context, envID string) (store.Node, error) {
	e, err := o.store.Environments.Get(ctx, envID)
	if err != nil {
		return store.Node{}, err
	}
	if e.NodeID == "" {
		id, err := o.unplaced(ctx, e)
		if err != nil {
			return store.Node{}, err
		}
		return o.nodeLeaf().Get(ctx, id)
	}
	return o.nodeLeaf().Get(ctx, e.NodeID)
}

// eachNode runs f once per node with that node in ctx and joins the failures,
// so one node being down does not stop the others.
func (o *Orchestrator) eachNode(ctx context.Context, f func(ctx context.Context, n store.Node) error) error {
	if _, err := o.controllerID(ctx); err != nil { // the boot path's row, if nobody made it
		return err
	}
	ns, err := o.nodeLeaf().List(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, n := range ns {
		if n.Status == node.StatusPending || n.Status == node.StatusJoined { // never reachable yet
			continue
		}
		if err := f(docker.WithNode(ctx, n.ID), n); err != nil {
			errs = append(errs, fmt.Errorf("node %s: %w", n.Name, err))
		}
	}
	return errors.Join(errs...)
}

// envPins is environment.Leaf's WithPlacement: the placement pins of a new
// env's stack and org, the default placement, and how to find the node a
// placement stands on.
func (o *Orchestrator) envPins(ctx context.Context, stackID string) (environment.Pins, error) {
	var p environment.Pins
	st, err := o.store.Stacks.Get(ctx, stackID)
	if err != nil {
		return p, err
	}
	org, err := o.store.Orgs.Get(ctx, st.OrgID)
	if err != nil {
		return p, err
	}
	def, err := o.store.Placements.GetByName(ctx, DefaultPlacement)
	if err != nil {
		return p, err
	}
	p.Stack, p.Org, p.Default = st.PlacementID, org.PlacementID, def.ID
	p.NodeOf = func(ctx context.Context, id string) (string, error) {
		pl, err := o.store.Placements.Get(ctx, id)
		return pl.NodeID, err
	}
	return p, nil
}

// unpauseLeftovers lifts the Docker pause of every tile replica on every node.
// Backups hold their pauses in memory, so a pause left by a panel that died
// mid-backup would stay forever. Called before the job runner starts, when no
// backup can hold one; errors are logged, an unreachable node is skipped.
func (o *Orchestrator) unpauseLeftovers(ctx context.Context) {
	// Cancelled when the budget ends or the boot moves on: a slow node's call
	// that answers later unpauses nothing (the leaf checks ctx before each).
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	var mu sync.Mutex
	pending := map[string]bool{}
	_ = o.eachNode(ctx, func(ctx context.Context, n store.Node) error {
		mu.Lock()
		pending[n.Name] = true
		mu.Unlock()
		wg.Go(func() {
			if err := o.tiles.Unpause(ctx); err != nil {
				slog.Warn("boot: unpausing leftover replicas", "node", n.Name, "err", err)
			}
			mu.Lock()
			delete(pending, n.Name)
			mu.Unlock()
		})
		return nil
	})
	// A hung node may ignore ctx: wait for the budget, not for it.
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		mu.Lock()
		defer mu.Unlock()
		for name := range pending {
			slog.Warn("boot: leftover replicas on a slow node stay as they are until the next start", "node", name)
		}
	}
}
