package service

import (
	"net/netip"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/worker"
)

func TestServerCard(t *testing.T) {
	n := store.Node{Name: "home"}
	lan := worker.Facts{Interfaces: []worker.Iface{{Name: "eth0", Prefixes: []string{"192.168.1.14/24"}}, {Name: "docker0", Prefixes: []string{"172.17.0.1/16"}}}}
	pub := worker.Facts{Interfaces: []worker.Iface{{Name: "eth0", Public: true, Prefixes: []string{"2001:db8::5/64", "203.0.113.9/24"}}}}
	v6 := worker.Facts{Interfaces: []worker.Iface{{Name: "eth0", Public: true, Prefixes: []string{"2001:db8::5/64"}}}}
	over := netip.MustParseAddr("203.0.113.7")
	for name, c := range map[string]struct {
		f                 *worker.Facts
		over              netip.Addr
		addr, chip, aside string
	}{
		"public":               {&pub, netip.Addr{}, "203.0.113.9", "public", ""},
		"public v6":            {&v6, netip.Addr{}, "2001:db8::5", "public", ""},
		"nat override":         {&lan, over, "192.168.1.14", "NAT", "public 203.0.113.7"},
		"nat private override": {&lan, netip.MustParseAddr("10.1.2.3"), "192.168.1.14", "NAT", "LAN only"},
		"nat cgnat override":   {&lan, netip.MustParseAddr("100.64.1.2"), "192.168.1.14", "NAT", "LAN only"},
		"lan only":             {&lan, netip.Addr{}, "192.168.1.14", "NAT", "LAN only"},
		"unknown":              {nil, over, "host ports", "", ""},
	} {
		s := serverCard(n, c.f, c.over)
		if s.Name != "home" || s.Addr != c.addr || s.Chip != c.chip || s.Aside != c.aside || s.Status != "running" {
			t.Errorf("%s = %+v", name, s)
		}
	}
}
