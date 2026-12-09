package service

import (
	"context"
	"net/netip"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
)

func TestPickAddrTakesTheHighestFreeOne(t *testing.T) {
	t.Parallel()
	sub := netip.MustParsePrefix("10.0.0.0/24")
	used := map[netip.Addr]bool{netip.MustParseAddr("10.0.0.254"): true}
	if ip, ok := pickAddr(sub, used); !ok || ip.String() != "10.0.0.253" {
		t.Fatalf("pick = %v %v", ip, ok)
	}
	r := newBootRig(t)
	node := ctlNode(t, r.orch).ID
	if _, err := r.orch.usedAddrs(docker.WithNode(context.Background(), node), node); err != nil {
		t.Fatal(err)
	}
}
