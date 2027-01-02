package service

import (
	"context"

	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/internal/vip"
	"github.com/libdns/libdns"
)

func (o *Orchestrator) RejoinProxyForTest(ctx context.Context) error { return o.rejoinProxy(ctx) }

func (o *Orchestrator) DetachProxyPrivateForTest(ctx context.Context, installID string) error {
	return o.detachProxyPrivate(ctx, installID)
}

func (o *Orchestrator) PrivateListenersForTest(ctx context.Context, n store.Node) []vip.PrivateListener {
	return o.privateListeners(ctx, n)
}

func (o *Orchestrator) ACMEHostsServedForTest(ctx context.Context, nodeID, zone string, rs []libdns.RR) error {
	return o.acmeHostsServed(ctx, nodeID, zone, rs)
}

// ACMENodeForTest is ctx as the mesh listener marks a call of worker nodeID.
func ACMENodeForTest(ctx context.Context, nodeID string) context.Context {
	return context.WithValue(ctx, acmeNode{}, nodeID)
}
