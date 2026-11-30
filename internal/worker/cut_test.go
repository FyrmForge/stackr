package worker

import (
	"net/netip"
	"testing"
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
