package service

import (
	"context"
	"log/slog"
	"net/netip"
	"slices"
	"strings"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	mflow "github.com/FyrmForge/stackr/internal/service/internal/flow/operated"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/operated"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/opmember"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/internal/vip"
)

// Cross-node links: a consumer on another node than its operated instance
// reaches the instance's VIP over the mesh, by the same alias it would use on
// the instance network (an ExtraHosts line), through one flow per consumer
// env and instance port.

// tileVIP is tile tileID's VIP on node: its pause container's address on the
// env network, as stored (tile_vips). A tile not stored yet (deployed before
// VIPs were) is read from Docker once and stored.
func (o *Orchestrator) tileVIP(ctx context.Context, node, tileID string) (netip.Addr, bool) {
	if p, ok := o.relocated(ctx, tileID); ok && p.NodeID == node {
		return o.relocatedAddr(ctx, p) // a failed-over primary has no pause: its own pinned address
	}
	s, _ := o.store.TileVIPs.Get(ctx, tileID, node)
	if s == "" {
		cs, err := o.docker.List(WithNode(ctx, node), map[string]string{"stackr.tile": tileID, "stackr.role": "pause"})
		if err != nil || len(cs) == 0 || len(cs[0].IPs) == 0 {
			return netip.Addr{}, false
		}
		s = cs[0].IPs[0]
		_ = o.store.TileVIPs.Set(ctx, tileID, node, s)
	}
	v, err := netip.ParseAddr(s)
	return v, err == nil
}

// reconcileVIP stores real, tile t's pause address on node read off the
// rebuild's list, when the stored one differs. A stored one that changed is
// drift (a pause recreated by hand, an old unpinned pause restarted): logged.
func (o *Orchestrator) reconcileVIP(ctx context.Context, node string, t store.Tile, real string) {
	if real == "" {
		return
	}
	stored, err := o.store.TileVIPs.Get(ctx, t.ID, node)
	if err != nil || stored == real {
		return
	}
	if stored != "" {
		slog.Warn("vip: address drift, stored the real one", "tile", t.Slug, "node", node, "stored", stored, "real", real)
	}
	if err := o.store.TileVIPs.Set(ctx, t.ID, node, real); err != nil {
		slog.Warn("vip: store", "tile", t.Slug, "err", err)
	}
}

// pinVIP is tile.Leaf.Pin: the stored VIP when the tile had one (a recreated
// pause keeps its address, and so does a moved one: its env's network moves
// with it), else a stable pick in the env network's lower half, clear of
// every address in use there.
func (o *Orchestrator) pinVIP(ctx context.Context, t store.Tile, network string) string {
	node, err := o.envNode(ctx, t.EnvironmentID)
	if err != nil {
		return ""
	}
	e, err := o.store.Environments.Get(ctx, t.EnvironmentID)
	if err != nil {
		return ""
	}
	sub, err := netip.ParsePrefix(e.Subnet)
	if err != nil {
		return ""
	}
	if v, _ := o.store.TileVIPs.Of(ctx, t.ID); v != "" {
		if a, err := netip.ParseAddr(v); err == nil && sub.Contains(a) {
			return v
		}
	}
	rows, err := o.docker.List(WithNode(ctx, node), map[string]string{docker.LabelManaged: "true"})
	if err != nil {
		return ""
	}
	used := map[netip.Addr]bool{}
	for _, c := range rows {
		if a, err := netip.ParseAddr(c.Nets[network]); err == nil {
			used[a] = true
		}
	}
	return docker.StaticAddr(sub, t.ID, func(a netip.Addr) bool { return used[a] })
}

// linkHost is deploy.Flow.LinkHost: "alias:vip" when the instance runs on
// another node than env e, "" when they share one.
func (o *Orchestrator) linkHost(ctx context.Context, e store.Environment, instanceID string) (string, error) {
	m, err := o.store.OperatedInstances.Get(ctx, instanceID)
	if err != nil {
		return "", err
	}
	cn, err := o.envNode(ctx, e.ID)
	if err != nil {
		return "", err
	}
	return o.hostOn(ctx, cn, m)
}

// hostOn is linkHost for a dialer on node cn: "" when the instance's primary
// is there too.
func (o *Orchestrator) hostOn(ctx context.Context, cn string, m store.OperatedInstance) (string, error) {
	t, err := o.store.Tiles.Get(ctx, m.TileID)
	if err != nil {
		return "", err
	}
	in, err := o.primaryNode(ctx, t)
	if err != nil || in == cn {
		return "", err
	}
	v, ok := o.tileVIP(ctx, in, t.ID)
	if !ok {
		return "", errs.Conflictf("%s runs on another node and has no address there yet: deploy it first", t.Slug)
	}
	return operated.Alias(t.Slug, m.ID) + ":" + v.String(), nil
}

// readTarget is deploy.Flow.ReadTarget. A consumer on another node than the
// instance reads from a standby on its own node when one is in the read pool
// (it joins that node's network of the instance, where the read alias is the
// standby); else the read alias is a hosts line to the primary's VIP. A
// consumer on the primary's node needs neither: the primary answers the read
// alias there.
// ponytail: a standby on a third node is not used; reaching one over the mesh
// needs a flow from the consumer.
func (o *Orchestrator) readTarget(ctx context.Context, e store.Environment, instanceID string) (string, string, error) {
	m, err := o.store.OperatedInstances.Get(ctx, instanceID)
	if err != nil {
		return "", "", err
	}
	cn, err := o.envNode(ctx, e.ID)
	if err != nil {
		return "", "", err
	}
	ms, err := o.members.List(ctx, m.ID)
	if err != nil {
		return "", "", err
	}
	if slices.ContainsFunc(ms, func(x store.OperatedMember) bool { return x.NodeID == cn && opmember.InReadPool(x) }) {
		return "", operated.Network(m.ID), nil
	}
	h, err := o.hostOn(ctx, cn, m)
	if err != nil || h == "" {
		return "", "", err
	}
	a, v, _ := strings.Cut(h, ":")
	return mflow.ReadAlias(a) + ":" + v, "", nil
}

// link is one binding seen across nodes.
type link struct {
	consNode, instNode string
	src                netip.Prefix // the consumer env's subnet
	vip                netip.Addr
	port               int
}

func (o *Orchestrator) linkOf(ctx context.Context, b store.Binding) (link, bool) {
	var l link
	p, err := o.store.Provisions.Get(ctx, b.ProvisionID)
	if err != nil {
		return l, false
	}
	m, err := o.store.OperatedInstances.Get(ctx, p.InstanceID)
	if err != nil {
		return l, false
	}
	eng, err := mflow.EngineOf(m)
	if err != nil {
		return l, false
	}
	it, err := o.store.Tiles.Get(ctx, m.TileID)
	if err != nil {
		return l, false
	}
	ct, err := o.store.Tiles.Get(ctx, b.ConsumerTileID)
	if err != nil {
		return l, false
	}
	ce, err := o.store.Environments.Get(ctx, ct.EnvironmentID)
	if err != nil {
		return l, false
	}
	if l.src, err = netip.ParsePrefix(ce.Subnet); err != nil {
		return l, false
	}
	if l.instNode, err = o.primaryNode(ctx, it); err != nil {
		return l, false
	}
	if l.consNode, err = o.envNode(ctx, ce.ID); err != nil || l.consNode == l.instNode {
		return l, false
	}
	var ok bool
	if l.vip, ok = o.tileVIP(ctx, l.instNode, it.ID); !ok {
		return l, false
	}
	l.port = eng.Definition().Port
	return l, true
}

// linkFlows are node n's flows for cross-node links: Out for its consumers of
// instances elsewhere, an accept for consumers elsewhere of its instances.
func (o *Orchestrator) linkFlows(ctx context.Context, n store.Node) []vip.Flow {
	envs, err := o.store.Environments.ListByNode(ctx, n.ID)
	if err != nil {
		return nil
	}
	seen := map[vip.Flow]bool{}
	var out []vip.Flow
	add := func(b store.Binding, outward bool) {
		l, ok := o.linkOf(ctx, b)
		if !ok || outward != (l.consNode == n.ID) {
			return
		}
		f := vip.Flow{Src: l.src, VIP: l.vip, Port: l.port, Out: outward}
		if !seen[f] {
			seen[f] = true
			out = append(out, f)
		}
	}
	for _, e := range envs {
		ts, err := o.store.Tiles.ListByEnv(ctx, e.ID)
		if err != nil {
			continue
		}
		for _, t := range ts {
			bs, _ := o.store.Bindings.ListByConsumer(ctx, t.ID)
			for _, b := range bs {
				add(b, true)
			}
			for _, b := range o.instanceBindings(ctx, t.ID) {
				add(b, false)
			}
		}
	}
	// a primary failed over onto n: its tile's env is on another node, so the
	// loop above never reaches its consumers
	if all, err := o.members.All(ctx); err == nil {
		for _, m := range all {
			if m.Role != opmember.Primary || m.NodeID != n.ID {
				continue
			}
			if inst, err := o.operated.Get(ctx, m.InstanceID); err == nil {
				for _, b := range o.instanceBindings(ctx, inst.TileID) {
					add(b, false)
				}
			}
		}
	}
	for _, f := range o.memberFlows(ctx, n) {
		if !seen[f] {
			seen[f] = true
			out = append(out, f)
		}
	}
	return out
}

// instanceBindings are every binding on the slices of the instance tile
// tileID; none when it is not an operated instance.
func (o *Orchestrator) instanceBindings(ctx context.Context, tileID string) []store.Binding {
	m, err := o.store.OperatedInstances.GetByTile(ctx, tileID)
	if err != nil {
		return nil
	}
	ps, err := o.store.Provisions.ListByInstance(ctx, m.ID)
	if err != nil {
		return nil
	}
	var out []store.Binding
	for _, p := range ps {
		bs, _ := o.store.Bindings.ListByProvision(ctx, p.ID)
		out = append(out, bs...)
	}
	return out
}

// relinkMoved redeploys the running consumers outside env envID of the
// instances it holds whose link changed kind: the move from node from to node
// to put the instance on or off the consumer's node (a network join one way,
// a hosts line to the VIP the other). The VIP itself never changes, the env's
// network moves with it, so a consumer on a third node keeps running.
// Consumers inside the env moved with it.
func (o *Orchestrator) relinkMoved(ctx context.Context, envID, from, to string) error {
	ts, err := o.store.Tiles.ListByEnv(ctx, envID)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	var cons []Tile
	for _, t := range ts {
		for _, b := range o.instanceBindings(ctx, t.ID) {
			if seen[b.ConsumerTileID] {
				continue
			}
			seen[b.ConsumerTileID] = true
			ct, err := o.store.Tiles.Get(ctx, b.ConsumerTileID)
			if err != nil || ct.EnvironmentID == envID {
				continue
			}
			if cn, err := o.envNode(ctx, ct.EnvironmentID); err == nil && (cn == from || cn == to) {
				cons = append(cons, ct)
			}
		}
	}
	return o.redeployRunning(ctx, cons)
}
