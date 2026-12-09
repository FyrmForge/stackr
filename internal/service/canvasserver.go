package service

import (
	"context"
	"net/netip"

	"github.com/FyrmForge/stackr/internal/service/internal/flow/graph"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/worker"
)

// canvasServer is the env canvas's server card: the node the env runs on and
// the address its published ports open on. It reads facts already held (the
// controller's cache, what the mesh last read), never asks the node.
func (o *Orchestrator) canvasServer(ctx context.Context, envID string) (graph.Server, bool) {
	n, err := o.nodeOfEnvID(ctx, envID)
	if err != nil {
		return graph.Server{}, false
	}
	var f *worker.Facts
	if n.Role == node.Controller {
		f = o.controllerFacts(ctx, n)
	} else if o.mesh != nil {
		if mf, ok := o.mesh.factsOf(n.ID); ok {
			f = &mf
		}
	}
	// the override or reported public address, shown when the node itself has none
	v4, v6, _, _ := o.nodeAddrs(ctx, n.ID)
	over := v4
	if !over.IsValid() {
		over = v6
	}
	s := serverCard(n, f, over)
	if n.Role == node.Worker && n.Status != node.StatusOnline {
		s.Status = NodeUnreachable
		if o.HostAlive(n.ID) {
			s.Status = NodeTunnelDown
		}
	}
	return s, true
}

// serverCard decides the card: a node with a public address on its own
// interfaces is public, one with only a LAN address is behind a NAT and
// names its public address (over) when one is known.
func serverCard(n store.Node, f *worker.Facts, over netip.Addr) graph.Server {
	s := graph.Server{Name: n.Name, Addr: "host ports", Status: "running"}
	if f == nil {
		return s
	}
	if pub := publicAddrs(*f); len(pub) > 0 {
		a := pub[0]
		for _, p := range pub {
			if p.Is4() {
				a = p
				break
			}
		}
		s.Addr, s.Chip = a.String(), "public"
	} else if lan, ok := lanPrefix(*f); ok {
		s.Addr, s.Chip, s.Aside = lan.Addr().String(), "NAT", "LAN only"
		if isPublicAddr(over) { // an override may be a LAN or CGNAT address
			s.Aside = "public " + over.String()
		}
	}
	return s
}
