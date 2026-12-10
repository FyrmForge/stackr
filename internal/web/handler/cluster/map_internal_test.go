package cluster

import (
	"testing"

	"github.com/FyrmForge/stackr/internal/service"
)

// A node whose proxy config is behind carries a proxy warning; a current
// one and a node without a proxy lane do not.
func TestMapMapProxyBadge(t *testing.T) {
	m := mapMap(service.ClusterMap{Nodes: []service.ClusterNode{
		{ID: "a", Proxy: &service.NodeProxy{State: service.ProxyApplying, Reason: "sending"}},
		{ID: "b", Proxy: &service.NodeProxy{State: service.ProxyOK}},
		{ID: "c"},
	}})
	if w := m.Nodes[0].Warnings; len(w) != 1 || w[0].Kind != "proxy" || w[0].Label != "Proxy applying" || w[0].Detail != "sending" {
		t.Errorf("applying node warnings: %+v", w)
	}
	if len(m.Nodes[1].Warnings)+len(m.Nodes[2].Warnings) != 0 {
		t.Error("a current or lane-less node got a proxy warning")
	}
}
