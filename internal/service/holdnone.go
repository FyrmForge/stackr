package service

import (
	"context"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/deploy"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// holdTTL is how long a hold (the drop of a container that is not up yet)
// outlives its container's creation before sweepEarly may clear it: a rolling
// deploy creates every replica first and starts them one by one.
const holdTTL = 10 * time.Minute

// ingressGrace is how long an ingress hold (made for a container that exists)
// is left alone while its container is still there: the address is not on the
// container until docker.Connect returns. A container that is gone ends it at once.
const ingressGrace = 30 * time.Second

type allower interface {
	Allow(context.Context, string, []string, []string) error
}

// holdNone is tile.Leaf.Hold: a tile with no internet gets an address it
// chose itself on every network of the container, and the drop for those
// addresses, before the container is created. The rule then holds from the
// container's first instruction. The pick is in the upper half of the
// network (Docker's dynamic range; the lower half is the VIPs'), from the top
// down, clear of every address any container on the node has or was made
// with, and of every other hold; it runs under earlyMu, so two deploys never
// pick the same address. Docker's own dynamic allocation can still take it
// first: the start then fails "address already in use" and the leaf asks again.
// The entry is the early entry of the container's env address, keyed by the
// container's name; earlyLan takes it over once the container is up.
// ponytail: earlyMu is one lock for every node, and Allow runs inside it: for a
// worker that is a remote push (30 s timeout), so one slow worker stalls
// earlyLan for every tile on every node; picks also serialize (a docker list
// each). Upgrade: a lock per node.
func (o *Orchestrator) holdNone(ctx context.Context, t store.Tile, name string, nets []docker.NetAttach) ([]docker.NetAttach, error) {
	return o.hold(ctx, t, name, "", nets)
}

// holdIngress is the hold of the address a running replica takes on its
// tile's ingress network (domain.Leaf.Hold). It has its own entry, keyed by
// name and network, so the replica's create-time hold stays tracked and
// earlyLan hands over only that one; it declares the drop and nothing else
// (the lan lines belong to the container's own address).
func (o *Orchestrator) holdIngress(ctx context.Context, t store.Tile, name string, nets []docker.NetAttach) ([]docker.NetAttach, error) {
	if len(nets) != 1 {
		return nets, nil
	}
	return o.hold(ctx, t, name, nets[0].Name, nets)
}

// holdKey is the earlyIPs key of a hold: the container's name for its
// create-time hold, name@net for one on a network joined while running.
func holdKey(node, name, net string) string {
	if net != "" {
		name += "@" + net
	}
	return earlyKey(node, name)
}

func (o *Orchestrator) hold(ctx context.Context, t store.Tile, name, net string, nets []docker.NetAttach) ([]docker.NetAttach, error) {
	if len(nets) == 0 || !InternetNoneEnabled() { // nothing is held while none is off: no Docker, no table
		return nets, nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	e, err := o.store.Environments.Get(ctx, t.EnvironmentID)
	if err != nil {
		return nil, err
	}
	if ctx, err = o.withEnvNode(ctx, e); err != nil {
		return nil, err
	}
	node, _ := docker.NodeFrom(ctx)
	tbl, err := o.vipFor(ctx)
	if err != nil {
		return nil, err
	}
	a, ok := tbl.(allower)
	if !ok {
		return nets, nil
	}
	// As earlyLan: a grant read that fails closes the tile.
	var lan []string
	none := InternetNoneEnabled() // a read error closes the tile only while none is on
	if g, gerr := o.hostgrant.Of(ctx, t.StackID); gerr != nil {
		slog.Warn("vip: hold rules", "tile", t.Slug, "err", gerr)
	} else {
		lan = deploy.LanLines(g, t)
		if none, err = o.tileNoInternet(ctx, t, e, g); err != nil {
			slog.Warn("vip: hold rules", "tile", t.Slug, "err", err)
			none = InternetNoneEnabled()
		}
	}
	if !none {
		return nets, nil
	}
	// An unbuilt table only declares an Allow: nothing would be on the node
	// when the container starts or joins, so the hold fails closed.
	if b, ok := tbl.(interface{ Built() bool }); ok && !b.Built() {
		return nil, fmt.Errorf("%w: the node's firewall rules are not built yet", errs.ErrBusy)
	}
	if net != "" {
		lan = nil
	}
	o.earlyMu.Lock()
	defer o.earlyMu.Unlock()
	used, err := o.usedAddrs(ctx, node)
	if err != nil {
		return nil, err
	}
	out := slices.Clone(nets)
	for i := range out {
		if out[i].IPv4 == "" {
			_, cidr, err := o.docker.MemberAddr(ctx, out[i].Name, "-") // no such member: the subnet only
			if err != nil {
				return nil, err
			}
			sub, err := netip.ParsePrefix(cidr)
			if err != nil {
				return nil, fmt.Errorf("network %s: no subnet to pick an address in", out[i].Name)
			}
			ip, ok := pickAddr(sub, used)
			if !ok {
				return nil, fmt.Errorf("network %s: no free address for a container with no internet", out[i].Name)
			}
			out[i].IPv4 = ip.String()
			used[ip] = true
		}
	}
	env := out[0].IPv4
	var closed []string
	for _, n := range out {
		if n.Name == e.Network {
			env = n.IPv4
		}
		closed = append(closed, n.IPv4)
	}
	slices.Sort(closed)
	if err := a.Allow(ctx, env, lan, closed); err != nil {
		return nil, err
	}
	ent := earlyEnt{node: node, id: name, tile: t.ID, ip: env, all: strings.Join(closed, ","), pre: time.Now(), net: net}
	if net != "" { // the container exists: its id lets the off path match without an Inspect
		if d, err := o.docker.Inspect(ctx, name); err == nil {
			ent.cid = d.ID
		}
	}
	// A replaced entry (the same name again) takes its table entry with it.
	if old, ok := o.earlyIPs[holdKey(node, name, net)]; ok && old.ip != env {
		if err := a.Allow(ctx, old.ip, nil, nil); err != nil {
			slog.Warn("vip: replaced hold", "tile", t.Slug, "err", err)
		}
	}
	o.earlyIPs[holdKey(node, name, net)] = ent
	return out, nil
}

// unholdNone is tile.Leaf.Unhold: the container named name did not come up.
func (o *Orchestrator) unholdNone(ctx context.Context, t store.Tile, name string) {
	o.unhold(ctx, t, name, "")
}

// unhold takes away the hold of name on net ("" = the create-time hold).
func (o *Orchestrator) unhold(ctx context.Context, t store.Tile, name, net string) {
	e, err := o.store.Environments.Get(ctx, t.EnvironmentID)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if ctx, err = o.withEnvNode(ctx, e); err != nil {
		return
	}
	node, _ := docker.NodeFrom(ctx)
	tbl, err := o.vipFor(ctx)
	if err != nil {
		return
	}
	a, ok := tbl.(allower)
	if !ok {
		return
	}
	o.earlyMu.Lock()
	defer o.earlyMu.Unlock()
	key := holdKey(node, name, net)
	if ent, ok := o.earlyIPs[key]; ok && !ent.pre.IsZero() {
		delete(o.earlyIPs, key)
		if err := a.Allow(ctx, ent.ip, nil, nil); err != nil {
			slog.Warn("vip: hold release", "tile", t.Slug, "err", err)
		}
	}
}

// releaseHold clears a hold that earlyLan took out of the map and does not
// replace with an entry of the container (its tile is no longer closed).
func (o *Orchestrator) releaseHold(ctx context.Context, a allower, h earlyEnt, held bool) {
	if held {
		if err := a.Allow(ctx, h.ip, nil, nil); err != nil {
			slog.Warn("vip: hold release", "ip", h.ip, "err", err)
		}
	}
}

// usedAddrs is every address taken on node: the containers' own, the ones
// stopped containers were made with (they keep them), and the holds.
// ponytail: inspects each stopped container; fine for hundreds, a label if it hurts.
func (o *Orchestrator) usedAddrs(ctx context.Context, node string) (map[netip.Addr]bool, error) {
	used := map[netip.Addr]bool{}
	add := func(s string) {
		if a, err := netip.ParseAddr(s); err == nil {
			used[a] = true
		}
	}
	cs, err := o.docker.List(ctx, nil)
	if err != nil {
		return nil, err
	}
	for _, c := range cs {
		for _, ip := range c.IPs {
			add(ip)
		}
		for _, ip := range c.Nets {
			add(ip)
		}
		if c.State == "running" {
			continue
		}
		d, err := o.docker.Inspect(ctx, c.ID)
		if noContainer(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, ip := range d.Pinned {
			add(ip)
		}
	}
	for _, ent := range o.earlyIPs {
		if ent.node == node {
			add(ent.ip)
			for _, ip := range strings.Split(ent.all, ",") {
				add(ip)
			}
		}
	}
	return used, nil
}

// pickAddr is the highest free address in the dynamic upper half of sub,
// leaving the broadcast address alone.
func pickAddr(sub netip.Prefix, used map[netip.Addr]bool) (netip.Addr, bool) {
	if !sub.Addr().Is4() || sub.Bits() > 29 {
		return netip.Addr{}, false
	}
	rng := docker.DynamicRange(sub)
	last := lastAddr(rng).Prev() // not the broadcast
	for a := last; rng.Contains(a); a = a.Prev() {
		if !used[a] {
			return a, true
		}
	}
	return netip.Addr{}, false
}

func lastAddr(p netip.Prefix) netip.Addr {
	a := p.Masked().Addr().As4()
	for bit := p.Bits(); bit < 32; bit++ {
		a[bit/8] |= 0x80 >> (bit % 8)
	}
	return netip.AddrFrom4(a)
}
