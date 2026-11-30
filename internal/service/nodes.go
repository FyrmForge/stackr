package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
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

// pauseLedger keeps a backup's pauses in the settings table, one key per
// container: "backup.paused.<node>.<container id>", the time as the value. A
// panel that dies mid-backup finds them at the next boot.
type pauseLedger struct{ s pauseSettings }

type pauseSettings interface {
	Get(ctx context.Context, key string) (string, bool, error)
	Set(ctx context.Context, key, value string) error
	Delete(ctx context.Context, key string) error
	ListPrefix(ctx context.Context, prefix string) (map[string]string, error)
}

const pausePrefix = "backup.paused."

func (p pauseLedger) Mark(ctx context.Context, node, id string) (bool, error) {
	key := pausePrefix + node + "." + id
	_, existed, err := p.s.Get(ctx, key)
	if err != nil {
		return false, err
	}
	return existed, p.s.Set(ctx, key, time.Now().UTC().Format(time.RFC3339))
}

func (p pauseLedger) Unmark(ctx context.Context, node, id string) error {
	return p.s.Delete(ctx, pausePrefix+node+"."+id)
}

// Drop deletes every record of node (it was removed or forgotten).
func (p pauseLedger) Drop(ctx context.Context, node string) error {
	m, err := p.s.ListPrefix(ctx, pausePrefix+node+".")
	for k := range m {
		err = errors.Join(err, p.s.Delete(ctx, k))
	}
	return err
}

func (p pauseLedger) Marked(ctx context.Context, node string) ([]string, error) {
	m, err := p.s.ListPrefix(ctx, pausePrefix+node+".")
	var ids []string
	for k := range m {
		ids = append(ids, strings.TrimPrefix(k, pausePrefix+node+"."))
	}
	return ids, err
}

// unpauseLeftovers lifts the pauses a backup left behind when the panel died
// (the ones the tile leaf recorded), on every node. Called before the job
// runner starts, when no backup can hold one. Errors are logged; a node that
// does not answer is skipped. The boot does not move on while a call is in
// flight: when the 5s budget ends the context is cancelled and the calls get
// 2s more to return, so at most 7s are spent here.
func (o *Orchestrator) unpauseLeftovers(ctx context.Context) {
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
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
		return
	case <-ctx.Done(): // the leaf checks ctx before each container: nothing new starts
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second): // a call that ignores cancellation
		mu.Lock()
		defer mu.Unlock()
		for name := range pending {
			slog.Warn("boot: a node did not answer in time, its leftover pauses stay until the next start", "node", name)
		}
	}
}
