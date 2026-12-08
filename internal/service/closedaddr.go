package service

import (
	"context"
	"net/netip"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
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
	for _, ent := range o.earlyIPs {
		if ent.node == node {
			add(ent.ip)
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
