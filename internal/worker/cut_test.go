package worker

import (
	"encoding/json"
	"net"
	"net/netip"
	"testing"

	"github.com/vishvananda/netlink"
)

func TestCutMatch(t *testing.T) {
	a := netip.MustParseAddr
	port := Cut{Proto: "tcp", Port: 5432, Keep: []string{"203.0.113.0/24"}, NotDst: []string{"10.208.0.0/12"}}
	for _, c := range []struct {
		src, dst string
		proto    string
		dport    int
		want     bool
	}{
		{"198.51.100.7", "192.168.1.5", "tcp", 5432, true},
		{"203.0.113.9", "192.168.1.5", "tcp", 5432, false}, // still allowed
		{"198.51.100.7", "10.208.1.5", "tcp", 5432, false}, // internal traffic, not a published flow
		{"198.51.100.7", "192.168.1.5", "udp", 5432, false},
		{"198.51.100.7", "192.168.1.5", "tcp", 80, false},
	} {
		if got := port.Match(a(c.src), a(c.dst), c.proto, c.dport); got != c.want {
			t.Errorf("%+v = %v", c, got)
		}
	}
	none := Cut{Src: "10.208.1.10", Own: []string{"10.208.1.0/24"}}
	if !none.Match(a("10.208.1.10"), a("1.1.1.1"), "tcp", 443) || none.Match(a("10.208.1.10"), a("10.208.1.2"), "tcp", 443) ||
		none.Match(a("10.208.1.11"), a("1.1.1.1"), "tcp", 443) {
		t.Error("none-tile cut matches wrong flows")
	}
}

// A lan grant's cut, as the controller sends it: one source, one range, one port.
func TestCutLanGrant(t *testing.T) {
	var c Cut
	if err := json.Unmarshal([]byte(`{"src":"10.208.2.10","dst":"192.168.1.0/24","dst_port":8123,"own":["10.208.0.0/12"]}`), &c); err != nil {
		t.Fatal(err)
	}
	a := netip.MustParseAddr
	for _, c2 := range []struct {
		src, dst string
		proto    string
		dport    int
		want     bool
	}{
		{"10.208.2.10", "192.168.1.5", "tcp", 8123, true},
		{"10.208.2.10", "192.168.1.5", "udp", 8123, true},
		{"10.208.2.10", "192.168.1.5", "tcp", 80, false},
		{"10.208.2.10", "192.168.1.5", "", 8123, false},
		{"10.208.2.10", "192.168.2.5", "tcp", 8123, false},
		{"10.208.2.11", "192.168.1.5", "tcp", 8123, false},
	} {
		if got := c.Match(a(c2.src), a(c2.dst), c2.proto, c2.dport); got != c2.want {
			t.Errorf("%+v = %v", c2, got)
		}
	}
	// the conntrack call: the flow's tuple decides, through the same filter
	fl := &netlink.ConntrackFlow{Forward: netlink.IPTuple{SrcIP: net.ParseIP("10.208.2.10"), DstIP: net.ParseIP("192.168.1.5"), Protocol: 6, DstPort: 8123}}
	if !(cutFilter{c}).MatchConntrackFlow(fl) {
		t.Error("the tcp flow to the granted port is not cut")
	}
	fl.Forward.DstPort = 22
	if (cutFilter{c}).MatchConntrackFlow(fl) {
		t.Error("a flow to another port is cut")
	}
}
