package service

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/FyrmForge/stackr/internal/mesh"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/deploy"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/extconn"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/hostgrant"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/internal/vip"
	"github.com/FyrmForge/stackr/internal/worker"
)

// rebuildVIPs re-declares the VIP rule table from Docker: at boot, because
// after a panel restart or a host reboot the first deploy would otherwise
// wipe every other tile's jump, and every minute from watchTick, because after
// a host reboot the boot run can precede the containers. Every pause
// container is a routed tile; Route's own reads (pause address, running
// replicas on the env network) run against a collecting VIP, then one Rebuild
// applies the lot. A tile whose row is gone or whose address is not IPv4 is
// logged and skipped. A tile that failed to read for any other reason may
// still have correct kernel rules, so then the others are merged over the
// table and nothing is removed; the next run retries. It runs on its own
// context: a slow Docker never fails boot.
//
// ponytail: re-reads every tile each minute (Docker list plus one inspect per
// replica); fine for tens of tiles, switch to a container-event watch when it
// shows up in the Docker daemon's load. A deploy routing between the reads
// and the Rebuild is overwritten until the next tick.
func (o *Orchestrator) rebuildVIPs(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	go func() { // Close ends a rebuild stuck on a dead node; a nil stopNodes never fires
		select {
		case <-o.stopNodes:
			cancel()
		case <-ctx.Done():
		}
	}()
	// Nodes run side by side: a slow or unreachable one holds up only itself.
	var wg sync.WaitGroup
	var mu sync.Mutex
	var failed []error
	err := o.eachNode(ctx, func(ctx context.Context, n store.Node) error {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := o.rebuildNodeVIPs(ctx, n); err != nil {
				mu.Lock()
				defer mu.Unlock()
				failed = append(failed, fmt.Errorf("node %s: %w", n.Name, err))
			}
		}()
		return nil
	})
	wg.Wait()
	return errors.Join(err, errors.Join(failed...))
}

// vipLock is the lock of the node in ctx. The node's minute tick, its async
// revoke rebuild and a deploy's route share it, and the grants are read
// inside it: a revoke can never be overwritten by a rebuild that read the
// grants before it.
func (o *Orchestrator) vipLock(ctx context.Context) sync.Locker {
	id, _ := docker.NodeFrom(ctx)
	l, _ := o.vipLocks.LoadOrStore(id, &sync.Mutex{})
	return l.(*sync.Mutex)
}

// nodeVIPs is the VIP table of every node: the tile.VIP the tile leaf holds
// sends each call to the table of the node in its ctx. A table is whatever
// the node's iptables are driven through (the local vip.Table on the
// controller; a worker's, step 3).
type nodeVIPs struct {
	mu     sync.RWMutex
	tables map[string]tile.VIP
	// down is the refusal for a node with no table (it is not connected):
	// Orchestrator.nodeDown, which names the node for admins only. Set once
	// at New; nil = a refusal naming no node.
	down func(ctx context.Context, id string) *NodeDownError
}

func newNodeVIPs(tables map[string]tile.VIP) *nodeVIPs {
	return &nodeVIPs{tables: maps.Clone(tables)}
}

// Attach sets or replaces a node's table.
func (n *nodeVIPs) Attach(nodeID string, t tile.VIP) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.tables[nodeID] = t
}

// Detach drops a node's table (the node is offline or gone).
func (n *nodeVIPs) Detach(nodeID string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	delete(n.tables, nodeID)
}

// For is the table of the node in ctx.
func (n *nodeVIPs) For(ctx context.Context) (tile.VIP, error) {
	id, ok := docker.NodeFrom(ctx)
	if !ok {
		return nil, docker.ErrNoNode
	}
	n.mu.RLock()
	t, ok := n.tables[id]
	n.mu.RUnlock()
	switch {
	case ok:
		return t, nil
	case n.down != nil:
		return nil, n.down(ctx, id)
	}
	return nil, fmt.Errorf("%w: the node has no VIP table", errs.ErrBusy)
}

func (n *nodeVIPs) Set(ctx context.Context, v string, replicas, lan []string) error {
	t, err := n.For(ctx)
	if err != nil {
		return err
	}
	return t.Set(ctx, v, replicas, lan)
}

func (n *nodeVIPs) Remove(ctx context.Context, v string) error {
	t, err := n.For(ctx)
	if err != nil {
		return err
	}
	return t.Remove(ctx, v)
}

// vipFor is the VIP table of the node in ctx. A single table (a test stub,
// or a build without nodeVIPs) serves every node.
func (o *Orchestrator) vipFor(ctx context.Context) (tile.VIP, error) {
	if nv, ok := o.vip.(*nodeVIPs); ok {
		return nv.For(ctx)
	}
	return o.vip, nil
}

// rebuildNodeVIPs is rebuildVIPs for one node (ctx names it), under its vipLock.
func (o *Orchestrator) rebuildNodeVIPs(ctx context.Context, n store.Node) error {
	l := o.vipLock(ctx)
	l.Lock()
	defer l.Unlock()
	t, err := o.vipFor(ctx)
	if err != nil {
		return err
	}
	r, ok := t.(interface {
		Rebuild(context.Context, map[string]vip.Entry, vip.Base) error
		Merge(context.Context, map[string]vip.Entry, []string, vip.Base) error
	})
	if !ok {
		return nil // a test stub: nothing to declare
	}
	o.adoptEarly(ctx, n.ID)
	o.sweepEarly(ctx, n.ID)
	// One list for the whole node: routes and VIPs come off its rows, so the
	// rebuild costs one Docker call per node, not three per tile.
	rows, err := o.docker.List(ctx, nil)
	if err != nil {
		return err
	}
	all := collectVIP{}
	grants := map[string]hostgrant.Set{} // one read per stack
	leaf := tile.New(o.store.Tiles, o.docker, all)
	var failed, drop []string
	skip := func(slug string, err error) {
		slog.Warn("vip: rebuild skips tile", "tile", slug, "err", err)
		if !errors.Is(err, errs.ErrNotFound) && !errors.Is(err, errBadVIPAddr) {
			failed = append(failed, slug)
		}
	}
	type paused struct {
		t store.Tile
		e store.Environment
	}
	var todo []paused
	for _, p := range rows {
		if p.Labels[tile.LabelRole] != "pause" {
			continue
		}
		id := p.Labels[tile.LabelTile]
		t, err := o.store.Tiles.Get(ctx, id)
		if err != nil {
			skip(id, err)
			if errors.Is(err, errs.ErrNotFound) { // an orphan pause: its VIP is stale
				drop = append(drop, slices.Collect(maps.Values(p.Nets))...)
			}
			continue
		}
		e, err := o.store.Environments.Get(ctx, t.EnvironmentID)
		if err != nil {
			skip(t.Slug, err)
			continue
		}
		obsolete, err := o.obsoleteBackupMovePause(ctx, n.ID, e, p, rows)
		if err != nil {
			skip(t.Slug, err)
			continue
		}
		if obsolete {
			continue
		}
		o.reconcileVIP(ctx, n.ID, t, p.Nets[e.Network])
		todo = append(todo, paused{t, e})
	}
	// After the reconcile: the flows read the stored VIPs.
	if rows == nil {
		rows = []docker.Container{} // read, just empty: vipBase must not list again
	}
	base, err := o.vipBase(ctx, n, rows)
	if err != nil {
		return err // keep the rules in place: a partial set would loosen them
	}
	o.stopOpenStrays(ctx, rows, base.Closed)
	for _, pt := range todo {
		t, e := pt.t, pt.e
		g, ok := grants[t.StackID]
		if !ok {
			if g, err = o.hostgrant.Of(ctx, t.StackID); err != nil {
				skip(t.Slug, err)
				continue
			}
			grants[t.StackID] = g
		}
		if err := leaf.RouteFrom(ctx, t, e.Network, deploy.LanLines(g, t), rows); err != nil {
			skip(t.Slug, err)
		}
	}
	// A tile with no replicas called Remove: partial or not, its VIP goes.
	for v, e := range all {
		if len(e.Replicas) == 0 {
			drop = append(drop, v)
			delete(all, v)
		}
	}
	if len(failed) > 0 {
		// A fresh table has nothing to keep for the unread tiles, and a
		// Merge would overwrite the DROPs the boot unit restored: apply
		// nothing, the next tick retries (the adopted entries stay declared).
		if b, ok := t.(interface{ Built() bool }); ok && !b.Built() {
			slog.Warn("vip: first rebuild skipped, tiles unreadable; the boot rules stay", "node", n.Name, "tiles", failed)
			return fmt.Errorf("vip: first rebuild of %s not applied: could not read %v", n.Name, failed)
		}
		if err := r.Merge(ctx, all, drop, base); err != nil {
			return err
		}
		o.closedApplied.Store(n.ID, base.Closed)
		o.dropRouted(n.ID, all, t)
		return fmt.Errorf("vip: rebuild kept the old rules of %v: could not read them", failed)
	}
	if err := r.Rebuild(ctx, all, base); err != nil {
		return err
	}
	o.closedApplied.Store(n.ID, base.Closed)
	o.dropRouted(n.ID, all, t)
	return nil
}

// A backup move preserves its source containers for recovery. Once the
// environment belongs to another node, the stopped pause that was recorded
// in the move no longer declares a route here.
func (o *Orchestrator) obsoleteBackupMovePause(ctx context.Context, nodeID string, env store.Environment, pause docker.Container, rows []docker.Container) (bool, error) {
	if env.NodeID == "" || env.NodeID == nodeID || pause.Nets[env.Network] != "" || !moveContainerStopped(pause) {
		return false, nil
	}
	tileID := pause.Labels[tile.LabelTile]
	if slices.ContainsFunc(rows, func(c docker.Container) bool {
		return c.Labels[tile.LabelTile] == tileID && !moveContainerStopped(c)
	}) {
		return false, nil
	}
	moves, err := o.store.Moves.ListByEnv(ctx, env.ID)
	if err != nil {
		return false, err
	}
	for _, m := range moves {
		if m.Format != store.EnvMoveBackup || m.FromNode != nodeID {
			continue
		}
		state, err := decodeBackupMove(m)
		if err != nil {
			return false, err
		}
		if state.SourceTouched && state.TargetMayWrite &&
			slices.Contains(state.Plan.Tiles, tileID) && slices.Contains(state.SourceContainers, pause.ID) {
			return true, nil
		}
	}
	return false, nil
}

// stopOpenStrays removes the running containers of a tile with no internet that
// still hold an open address on a layout 2 network (closed lists those
// networks' closed ranges): the rules cannot drop them, so they must not run.
// The owning flow makes them again through the gate. Failures are logged.
func (o *Orchestrator) stopOpenStrays(ctx context.Context, rows []docker.Container, closed []netip.Prefix) {
	verdict := map[string]bool{}
	for _, c := range rows {
		id := c.Labels[tile.LabelTile]
		if id == "" || c.State != "running" || c.Labels[tile.LabelRole] == "pause" || !holdsOpenAddr(c) {
			continue
		}
		onL2 := false
		for _, ip := range c.Nets {
			if a, err := netip.ParseAddr(ip); err == nil && slices.Contains(closed, docker.ClosedRange(netip.PrefixFrom(a, docker.NetBits))) {
				onL2 = true
			}
		}
		if !onL2 {
			continue
		}
		v, seen := verdict[id]
		if !seen {
			var err error
			if v, err = o.tileClosed(ctx, id); err != nil {
				v = false
			}
			verdict[id] = v
		}
		if !v {
			continue
		}
		slog.Warn("vip: removing a container of a tile with no internet that holds an open address", "container", c.Name)
		if err := o.docker.StopRemove(ctx, c.ID); err != nil {
			slog.Warn("vip: remove failed", "container", c.Name, "err", err)
		}
	}
}

// closedRulesReady is the router's Rules hook: a closed container may only
// land on a network whose closed range the node's applied rules already drop.
// A network made since the last rebuild is not covered, so the rules are built
// now; a failed rebuild refuses the create.
func (o *Orchestrator) closedRulesReady(ctx context.Context, closed []netip.Prefix) error {
	id, ok := docker.NodeFrom(ctx)
	if !ok {
		return nil
	}
	have, _ := o.closedApplied.Load(id)
	got, _ := have.([]netip.Prefix)
	if !slices.ContainsFunc(closed, func(c netip.Prefix) bool { return !slices.Contains(got, c) }) {
		return nil
	}
	return o.filterBuildNode(ctx)
}

// filterBuildNode applies the filter of the node in ctx now: a build's network
// is new, and its RUN steps are a tenant's code.
// ponytail: a full node rebuild per build; skip it when the network was
// already there if builds ever queue up behind it.
func (o *Orchestrator) filterBuildNode(ctx context.Context) error {
	id, ok := docker.NodeFrom(ctx)
	if !ok {
		return nil
	}
	n, err := o.store.Nodes.Get(ctx, id)
	if err != nil {
		return err
	}
	return o.rebuildNodeVIPs(ctx, n)
}

// rerouteVIPs is the minute tick's rebuild: a failure is logged, never fatal.
func (o *Orchestrator) rerouteVIPs(ctx context.Context) {
	if err := o.rebuildVIPs(ctx); err != nil {
		slog.Warn("vip: rebuild failed", "err", err)
	}
}

// rerouteControllerVIPs is rerouteVIPs for the controller alone: a domain add
// on a controller tile must not wait on a worker's Docker.
func (o *Orchestrator) rerouteControllerVIPs(ctx context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	n, err := o.nodeLeaf().Controller(ctx)
	if err == nil {
		err = o.rebuildNodeVIPs(docker.WithNode(ctx, n.ID), n)
	}
	if err != nil {
		slog.Warn("vip: rebuild failed", "err", err)
	}
}

// rerouteVIPsAsync is rerouteVIPs off the request: a slow Docker must not hold
// the admin's approve or revoke. rebuildVIPs logs its own failures.
func (o *Orchestrator) rerouteVIPsAsync(ctx context.Context) {
	ctx = context.WithoutCancel(ctx)
	o.vipAsync.Add(1)
	go func() {
		defer o.vipAsync.Done()
		ctx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		o.rerouteVIPs(ctx)
	}()
}

// vipBase is what the filter table needs beyond the VIPs: the resolvers of
// the host, Caddy's docker0 address, the front proxy and the panel's listen
// address. rebuildVIPs applies it with the VIPs in one restore, so the nat
// rules are never applied from an empty table.
//
// rows is the node's container list the rebuild already read; nil lists it.
func (o *Orchestrator) vipBase(ctx context.Context, n store.Node, rows []docker.Container) (vip.Base, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cmp.Or(time.Duration(o.vipBudget.Load()), time.Minute))
	defer cancel()
	rng := mesh.Supernet
	ports, err := o.portRules(ctx, n, rows)
	if err != nil {
		return vip.Base{}, err
	}
	own, err := o.ownNets(ctx, n)
	if err != nil {
		return vip.Base{}, err
	}
	closed, err := o.closedNets(ctx, n)
	if err != nil {
		return vip.Base{}, err
	}
	conns, err := o.connectorNetsOf(ctx, n)
	if err != nil {
		return vip.Base{}, err
	}
	if len(conns) != 0 {
		for _, public := range []bool{false, true} {
			gateways, err := o.docker.Gateways(WithNode(ctx, n.ID), map[string]string{
				docker.LabelManaged: "true", connectorBridgeLabel(public): "true",
			})
			if err != nil {
				return vip.Base{}, err
			}
			for i := range conns {
				if slices.Contains(gateways, conns[i].Gateway.String()) {
					if public {
						conns[i].PublicInternet = true
					} else {
						conns[i].StorageOnly = true
					}
				}
			}
		}
	}
	b := vip.Base{Range: rng, Own: own, Closed: closed, Connectors: conns, ConnectorPort: extconn.APIPort, Cluster: mesh.Supernet, PanelBind: o.cfg.PanelBind,
		PanelPort: o.cfg.PanelPort, WGIface: mesh.Iface, WGController: mesh.ControllerTransit,
		Ports: ports, Private: o.privateListeners(ctx, n)}
	if slices.ContainsFunc(conns, func(c vip.ConnNet) bool { return c.PublicInternet }) {
		f, ok, _ := o.clusterFacts(ctx, n)
		if !ok || f == nil {
			return vip.Base{}, errs.Refusedf("Could not verify the node's local networks for connector internet access.")
		}
		b.ConnectorLANs = connectorLANPrefixes(f.Interfaces)
	}
	id, err := o.controllerID(ctx)
	if err == nil && n.ID != id {
		// A worker: its own resolvers; the controller's Caddy, front proxy
		// and LAN are nothing to it.
		b.Resolvers = worker.Resolvers() // until its facts are in
		if f, ok, _ := o.clusterFacts(ctx, n); ok && len(f.Resolvers) > 0 {
			b.Resolvers = f.Resolvers
		}
		b.HostProxy = slices.Contains(node.Tags(n), node.TagIngress)
		b.Flows = append(o.ingressFlows(ctx, n), o.linkFlows(ctx, n)...)
		return b, vipFlowsRead(ctx, n)
	}
	if err == nil {
		b.WGPanelPort = o.cfg.PanelPort
	}
	b.Resolvers = worker.Resolvers()
	if addrs, err := o.domains.ProxyAddrs(ctx); err != nil {
		slog.Warn("vip: proxy address unknown", "err", err)
	} else {
		for _, a := range addrs {
			if ip, err := netip.ParseAddr(a); err == nil && ip.Is4() && !rng.Contains(ip) {
				b.ProxyIP = a
				break
			}
		}
	}
	if raw, err := o.settings.Get(ctx, "trusted_proxies"); err == nil {
		for _, f := range domain.ExpandProxies(splitList(raw), true) {
			// IPv6 ranges are not in this IPv4-only table.
			if p, err := netip.ParsePrefix(f); err == nil && p.Addr().Is4() {
				b.Front = append(b.Front, f)
			} else if a, err := netip.ParseAddr(f); err == nil && a.Is4() {
				b.Front = append(b.Front, f)
			}
		}
	}
	if ranges, _, _, err := o.ingressRanges(ctx); err != nil {
		slog.Warn("vip: ingress ranges unknown", "err", err)
	} else {
		for _, p := range ranges {
			if p.Addr().Is4() && !slices.Contains(b.Front, p.Masked().String()) {
				b.Front = append(b.Front, p.Masked().String())
			}
		}
	}
	b.Flows = append(o.ingressFlows(ctx, n), o.linkFlows(ctx, n)...)
	return b, vipFlowsRead(ctx, n)
}

// vipFlowsRead is nil when the flows were read within the budget. The flow
// readers return what they have when a read fails, so a budget that ran out
// meanwhile may have left them short: that table is not applied, the last one
// stays.
func vipFlowsRead(ctx context.Context, n store.Node) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("vip: flows of %s not read in time: %w", n.Name, err)
	}
	return nil
}

// ownNets are node n's stackr networks, the containers its filter is about:
// its envs' and installed connectors' networks (written down before they are made) and every network
// of the cluster pool on its Docker (shared and ingress ones too).
func (o *Orchestrator) ownNets(ctx context.Context, n store.Node) ([]netip.Prefix, error) {
	var out []netip.Prefix
	add := func(p netip.Prefix) {
		p = p.Masked()
		if mesh.Supernet.Contains(p.Addr()) && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	es, err := o.store.Environments.ListByNode(ctx, n.ID)
	if err != nil {
		return nil, err
	}
	for _, e := range es {
		if p, err := netip.ParsePrefix(e.Subnet); err == nil {
			add(p)
		}
	}
	// an installed connector's network, written on its row before it is made
	is, err := o.extconn.ListByNode(ctx, n.ID)
	if err != nil {
		return nil, err
	}
	for _, in := range is {
		if p, err := netip.ParsePrefix(in.Subnet); err == nil {
			add(p)
		}
	}
	used, err := o.docker.UsedSubnets(WithNode(ctx, n.ID))
	if err != nil {
		return nil, fmt.Errorf("vip: node networks of %s unknown: %w", n.Name, err)
	}
	for _, p := range used {
		add(p)
	}
	slices.SortFunc(out, func(a, b netip.Prefix) int { return a.Addr().Compare(b.Addr()) })
	return out, nil
}

// closedNets are the closed ranges of node n's layout 2 networks (label
// stackr.layout=2, a /24 inside the supernet): the ranges the firewall drops
// from. Layout 1 networks have none.
func (o *Orchestrator) closedNets(ctx context.Context, n store.Node) ([]netip.Prefix, error) {
	gws, err := o.docker.Gateways(WithNode(ctx, n.ID), map[string]string{docker.LabelLayout: "2"})
	if err != nil {
		return nil, fmt.Errorf("vip: node networks of %s unknown: %w", n.Name, err)
	}
	var out []netip.Prefix
	for _, g := range gws {
		a, err := netip.ParseAddr(g)
		if err != nil || !a.Is4() || !mesh.Supernet.Contains(a) {
			continue
		}
		if c := docker.ClosedRange(netip.PrefixFrom(a, docker.NetBits)); !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	slices.SortFunc(out, func(a, b netip.Prefix) int { return a.Addr().Compare(b.Addr()) })
	return out, nil
}

// ingressFlows are the accepts a node needs for tiles it runs whose ingress
// node is another node: that node's Caddy dials the tile's VIP over the mesh
// (masqueraded to its transit address).
// ponytail: tcp on the domain's port only.
func (o *Orchestrator) ingressFlows(ctx context.Context, n store.Node) []vip.Flow {
	envs, err := o.store.Environments.ListByNode(ctx, n.ID)
	if err != nil {
		return nil
	}
	// A tile with a private row is also dialed by the default ingress node,
	// whatever ingress its public rows pick.
	_, privateHosts, perr := o.closedAndPrivate(ctx)
	if perr != nil {
		slog.Warn("vip: private hosts not read", "err", perr)
	}
	private := map[string]bool{}
	for _, h := range privateHosts {
		private[h] = true
	}
	def, _ := o.DefaultIngress(ctx)
	var out []vip.Flow
	for _, e := range envs {
		ts, err := o.store.Tiles.ListByEnv(ctx, e.ID)
		if err != nil {
			continue
		}
		for _, t := range ts {
			ds, err := o.domains.ListByTile(ctx, t.ID)
			if err != nil || len(ds) == 0 {
				continue
			}
			ing, err := o.IngressFor(ctx, t.ID)
			if err == nil && ing == "" {
				ing, err = o.DefaultIngress(ctx)
			}
			if err != nil {
				continue
			}
			v, ok := o.tileVIP(ctx, n.ID, t.ID)
			if !ok {
				continue
			}
			// accept: the nodes whose Caddy dials this tile, with the rows
			// they serve (nil = every row).
			accept := map[string][]store.Domain{ing: nil}
			var priv []store.Domain
			for _, d := range ds {
				if private[canonHost(d.Host)] {
					priv = append(priv, d)
				}
			}
			if _, has := accept[def]; len(priv) > 0 && def != "" && !has {
				accept[def] = priv
			}
			for at, rows := range accept {
				if at == "" || at == n.ID {
					continue
				}
				in, err := o.store.Nodes.Get(ctx, at)
				if err != nil {
					continue
				}
				src := transitOf(in)
				if !src.IsValid() {
					continue
				}
				if rows == nil {
					rows = ds
				}
				ports := map[int]bool{}
				for _, d := range rows {
					p := d.ContainerPort
					if p == 0 {
						p = t.ContainerPort
					}
					if p > 0 && !ports[p] {
						ports[p] = true
						out = append(out, vip.Flow{Src: netip.PrefixFrom(src, 32), VIP: v, Port: p})
					}
				}
			}
		}
	}
	return out
}

// earlyLan is tile.Leaf.Early: a starting replica or run container gets its
// tile's lan rules at once, before its health gate (a replica is routed only
// after it), and loses them when it is gone. The address is remembered per
// container: Docker clears it once the container stops, so the way off must
// not inspect. Failures are logged: the tick rebuild still brings the rules a
// minute later and drops the ones whose container is gone (sweepEarly).
//
// Lock order: vipLock -> earlyMu -> Table.mu, never the reverse. Every Allow for
// an early entry runs holding earlyMu and only while the entry is still in
// earlyIPs with that address, so the off path, the on path and sweepEarly
// cannot leave a stale rule behind by interleaving.
func (o *Orchestrator) earlyLan(ctx context.Context, t store.Tile, id string, on bool) (rerr error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	e, err := o.store.Environments.Get(ctx, t.EnvironmentID)
	if err != nil {
		return err
	}
	if on {
		// A tile with nothing to declare never touches Docker or the table:
		// its container may live on any node (a failover starts the pooler and
		// the promoted primary away from the env's node).
		if len(o.earlyNeeds(ctx, t)) == 0 {
			return nil
		}
		// Only a lan grant is at stake: it is the closed direction, the
		// minute rebuild brings the rule.
		defer func() {
			if rerr != nil {
				slog.Warn("vip: early lan rules", "tile", t.Slug, "err", rerr)
				rerr = nil
			}
		}()
	}
	// The rules live on the env's node, whatever node the caller's ctx names.
	if ctx, err = o.withEnvNode(ctx, e); err != nil {
		return err
	}
	node, _ := docker.NodeFrom(ctx)
	key := earlyKey(node, id)
	tbl, err := o.vipFor(ctx)
	if err != nil {
		return err
	}
	a, ok := tbl.(allower)
	if !ok {
		return nil
	}
	if !on {
		o.earlyMu.Lock()
		defer o.earlyMu.Unlock()
		if ent, ok := o.earlyIPs[key]; ok {
			delete(o.earlyIPs, key)
			if err := a.Allow(ctx, ent.ip, nil); err != nil {
				slog.Warn("vip: early lan rules", "tile", t.Slug, "err", err)
			}
		}
		return nil
	}
	d, err := o.docker.Inspect(ctx, id)
	if err != nil {
		return err
	}
	// One lock from reading the grants to writing the entry: the sweep's
	// reconcile of untracked table entries must never see the gap between.
	// The grants are read under it too: a revoke sweep that runs after this
	// read waits for the lock and then sees the entry.
	o.earlyMu.Lock()
	defer o.earlyMu.Unlock()
	if d.Networks[e.Network] == "" {
		return nil
	}
	ip := d.Networks[e.Network]
	// Read under the lock, as the entry is written: a read that fails closes.
	lan := o.earlyNeeds(ctx, t)
	if len(lan) == 0 {
		return nil
	}
	o.earlyIPs[key] = earlyEnt{node: node, id: id, tile: t.ID, ip: ip}
	if err := a.Allow(ctx, ip, lan); err != nil {
		slog.Warn("vip: early lan rules", "tile", t.Slug, "err", err)
		return err
	}
	return nil
}

// earlyNeeds are the lan lines t's containers get. A read that fails closes:
// no lan lines.
func (o *Orchestrator) earlyNeeds(ctx context.Context, t store.Tile) []string {
	g, err := o.hostgrant.Of(ctx, t.StackID)
	if err != nil {
		slog.Warn("vip: early lan rules", "tile", t.Slug, "err", err)
		return nil
	}
	return deploy.LanLines(g, t)
}

// earlyEnt is one container holding early lan rules, on one node.
type earlyEnt struct {
	node, id, tile, ip string
}

type allower interface {
	Allow(context.Context, string, []string) error
}

// noContainer is an Inspect answer for a container that does not exist: the
// daemon's own not-found (docker.ErrNotFound), or a store-style one.
func noContainer(err error) bool {
	return errors.Is(err, docker.ErrNotFound) || errors.Is(err, errs.ErrNotFound)
}

// earlyKey keys earlyIPs by node as well as container: a container id is
// only unique on its own daemon.
func earlyKey(node, id string) string { return node + "/" + id }

// adoptEarly runs once per node per process, in the node's first rebuild,
// before its sweep and reconcile and before the rules are rendered: a panel
// start has empty early maps, so a running container no VIP routes (a run
// container, a replica still at its health gate) would have no lan lines
// until it ends. Each one goes back through earlyLan(on), the same
// decision as at its start; a routed replica's entry is dropped again by
// dropRouted after the rebuild. Failures are logged; a failed list retries
// next tick.
func (o *Orchestrator) adoptEarly(ctx context.Context, node string) {
	if _, done := o.earlyAdopted.Load(node); done {
		return
	}
	rows, err := o.docker.List(docker.WithNode(ctx, node), nil)
	if err != nil {
		slog.Warn("vip: early rules of running containers", "node", node, "err", err)
		return
	}
	o.earlyAdopted.Store(node, true)
	for _, c := range rows {
		role := c.Labels[tile.LabelRole]
		if c.State != "running" || (role != "run" && role != "replica") {
			continue
		}
		t, err := o.store.Tiles.Get(ctx, c.Labels[tile.LabelTile])
		if err == nil {
			err = o.earlyLan(ctx, t, c.ID, true)
		}
		if err != nil && !errors.Is(err, errs.ErrNotFound) {
			slog.Warn("vip: early rules of a running container", "container", c.ID, "err", err)
		}
	}
}

// sweepEarly runs inside rebuildVIPs (under the node's vipLock), for the node in ctx: an
// early entry whose container is no longer running, or whose tile no longer has
// lan lines, is cleared; the others are re-declared from the
// current grants, so a revoke during a running job cuts its rule at once. The
// reads run outside earlyMu; the Allow runs inside it and only if the entry
// is unchanged.
func (o *Orchestrator) sweepEarly(ctx context.Context, node string) {
	ctx = docker.WithNode(ctx, node)
	tbl, err := o.vipFor(ctx)
	if err != nil {
		return
	}
	a, ok := tbl.(allower)
	if !ok {
		return
	}
	o.earlyMu.Lock()
	snap := maps.Clone(o.earlyIPs)
	o.earlyMu.Unlock()
	for key, ent := range snap {
		if ent.node != node {
			continue
		}
		var lan []string
		d, err := o.docker.Inspect(ctx, ent.id)
		gone := noContainer(err) || (err == nil && !d.Running)
		if err != nil && !gone {
			continue // unreadable now: keep, the next tick retries
		}
		if !gone {
			t, err := o.store.Tiles.Get(ctx, ent.tile)
			if err != nil && !errors.Is(err, errs.ErrNotFound) {
				continue
			}
			if err == nil {
				g, gerr := o.hostgrant.Of(ctx, t.StackID)
				if gerr != nil {
					continue
				}
				lan = deploy.LanLines(g, t)
			}
		}
		o.earlyMu.Lock()
		if o.earlyIPs[key] == ent { // the off path or a new owner may have moved on
			if len(lan) == 0 {
				delete(o.earlyIPs, key)
			}
			if err := a.Allow(ctx, ent.ip, lan); err != nil {
				slog.Warn("vip: early lan sweep", "ip", ent.ip, "err", err)
			}
		}
		o.earlyMu.Unlock()
	}
	o.reconcileEarly(ctx, a, node)
}

// reconcileEarly clears the table's early entries no earlyIPs entry of this
// node accounts for. Every table entry is made by an Allow next to an earlyIPs
// write under earlyMu (keyed by ent.ip), so under earlyMu the two agree and a
// difference is an orphan (a rule nothing would ever release). The table
// itself drops routed ips.
func (o *Orchestrator) reconcileEarly(ctx context.Context, a allower, node string) {
	l, ok := a.(interface{ EarlyKeys() []string })
	if !ok {
		return // a test stub
	}
	o.earlyMu.Lock()
	defer o.earlyMu.Unlock()
	tracked := map[string]bool{}
	for _, ent := range o.earlyIPs {
		if ent.node == node {
			tracked[ent.ip] = true
		}
	}
	for _, ip := range l.EarlyKeys() {
		if !tracked[ip] {
			slog.Warn("vip: early rule with no owner cleared", "ip", ip)
			if err := a.Allow(ctx, ip, nil); err != nil {
				slog.Warn("vip: early rule clear", "ip", ip, "err", err)
			}
		}
	}
}

// dropRouted forgets the early entries whose address a VIP now lists: the VIP
// rules (and Table.apply, which drops the early rule) take over, so the entry
// is not re-applied each minute and its address is not cleared later under a
// new owner. An address means something only on its own node.
func (o *Orchestrator) dropRouted(node string, all map[string]vip.Entry, tbl any) {
	// The table decides: an entry stays while the table still holds its address.
	held := map[string]bool{}
	if l, ok := tbl.(interface{ EarlyKeys() []string }); ok {
		for _, ip := range l.EarlyKeys() {
			held[ip] = true
		}
	}
	routed := map[string]bool{}
	for _, e := range all {
		for _, ip := range e.Replicas {
			routed[ip] = true
		}
	}
	o.earlyMu.Lock()
	defer o.earlyMu.Unlock()
	for key, ent := range o.earlyIPs {
		if ent.node == node && routed[ent.ip] && !held[ent.ip] {
			delete(o.earlyIPs, key)
		}
	}
}

// vipLegacy warns at boot, per node, about a legacy iptables backend.
func (o *Orchestrator) vipLegacy(ctx context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	_ = o.eachNode(ctx, func(ctx context.Context, n store.Node) error {
		tbl, err := o.vipFor(ctx)
		if err != nil {
			return nil
		}
		t, ok := tbl.(interface{ Legacy(context.Context) bool })
		if !ok {
			return nil // a test stub
		}
		if t.Legacy(ctx) {
			slog.Warn("iptables: DOCKER-USER is missing, the host looks like the legacy backend; "+
				"tiles stay isolated but a tile cannot reach this server's own 80/443", "node", n.Name)
		}
		return nil
	})
}

var errBadVIPAddr = errors.New("not an IPv4 address")

// collectVIP is a tile.VIP that only records what Route would declare.
type collectVIP map[string]vip.Entry

// Set refuses a tile with a non-IPv4 address so Rebuild never sees one: a
// single bad address would fail the whole table.
func (c collectVIP) Set(_ context.Context, v string, replicas, lan []string) error {
	for _, ip := range append([]string{v}, replicas...) {
		if a, err := netip.ParseAddr(ip); err != nil || !a.Is4() {
			return fmt.Errorf("%q: %w", ip, errBadVIPAddr)
		}
	}
	c[v] = vip.Entry{Replicas: replicas, Lan: lan}
	return nil
}

// Remove records the VIP with no replicas; rebuildVIPs drops it from the table.
func (c collectVIP) Remove(_ context.Context, v string) error {
	c[v] = vip.Entry{}
	return nil
}

// connectorNetsOf are the networks of the installs placed on node n, with the
// gateway address each one's API listens on. An install whose network is not
// made yet has none.
func (o *Orchestrator) connectorNetsOf(ctx context.Context, n store.Node) ([]vip.ConnNet, error) {
	is, err := o.extconn.ListByNode(ctx, n.ID)
	if err != nil {
		return nil, err
	}
	var out []vip.ConnNet
	for _, in := range is {
		p, perr := netip.ParsePrefix(in.Subnet)
		gw, gerr := extconn.Gateway(in.Subnet)
		if perr != nil || gerr != nil || !mesh.Supernet.Contains(p.Addr()) {
			continue
		}
		out = append(out, vip.ConnNet{Subnet: p.Masked(), Gateway: gw})
	}
	return out, nil
}

func connectorLANPrefixes(ifaces []worker.Iface) []netip.Prefix {
	var out []netip.Prefix
	for _, iface := range ifaces {
		for _, raw := range slices.Concat(iface.Prefixes, iface.Routes) {
			if p, err := netip.ParsePrefix(raw); err == nil && p.Addr().Is4() && p.Bits() != 0 {
				out = append(out, p.Masked())
			}
		}
	}
	slices.SortFunc(out, func(a, b netip.Prefix) int {
		return cmp.Or(a.Addr().Compare(b.Addr()), cmp.Compare(a.Bits(), b.Bits()))
	})
	return slices.Compact(out)
}
