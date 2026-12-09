package service

import (
	"context"
	"net/netip"
	"slices"

	"github.com/FyrmForge/stackr/internal/mesh"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// usedAddrs is every address taken on node: the containers' own, the ones
// stopped containers were made with (they keep them), and the early entries.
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
	o.earlyMu.Lock()
	defer o.earlyMu.Unlock()
	for _, ent := range o.earlyIPs {
		if ent.node == node {
			add(ent.ip)
		}
	}
	return used, nil
}

// holdsOpenAddr says whether c has an address of a stackr network outside that
// network's closed range: what a container of a tile with no internet must
// not keep.
func holdsOpenAddr(c docker.Container) bool {
	for _, ip := range c.Nets {
		if a, err := netip.ParseAddr(ip); err == nil && mesh.Supernet.Contains(a) &&
			!docker.ClosedRange(netip.PrefixFrom(a, docker.NetBits)).Contains(a) {
			return true
		}
	}
	return false
}

// staleRange is whether container c sits in the wrong address range for tile
// t's state now: a closed tile whose container holds an open address, or an
// open tile whose container holds a closed address on a layout 2 network. A
// container the owning flow would reuse has to be made again through the gate.
func (o *Orchestrator) staleRange(ctx context.Context, t store.Tile, c docker.Container) bool {
	closed, err := o.tileClosed(ctx, t.ID)
	if err != nil {
		return false
	}
	if closed {
		return holdsOpenAddr(c)
	}
	var l2 []string
	for n, ip := range c.Nets {
		a, err := netip.ParseAddr(ip)
		if err != nil || !mesh.Supernet.Contains(a) || !docker.ClosedRange(netip.PrefixFrom(a, docker.NetBits)).Contains(a) {
			continue
		}
		if l2 == nil {
			if l2, err = o.docker.ListNetworks(ctx, map[string]string{docker.LabelLayout: "2"}); err != nil {
				return false
			}
			l2 = append(l2, "") // listed, maybe none
		}
		if slices.Contains(l2, n) {
			return true
		}
	}
	return false
}

// pickAddr is the highest free address in the closed range of sub, leaving
// the broadcast address alone.
func pickAddr(sub netip.Prefix, used map[netip.Addr]bool) (netip.Addr, bool) {
	if !sub.Addr().Is4() || sub.Bits() > 29 {
		return netip.Addr{}, false
	}
	rng := docker.ClosedRange(sub)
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
