package service

import (
	"net/netip"
	"testing"
)

func TestIsPublicAddr(t *testing.T) {
	for _, c := range []struct {
		addr string
		want bool
	}{
		{"198.51.100.1", true},
		{"8.8.8.8", true},
		{"2606:4700::1", true},
		{"10.0.0.5", false},
		{"172.16.3.4", false},
		{"192.168.1.9", false},
		{"127.0.0.1", false},
		{"169.254.1.1", false},
		{"100.64.0.1", false},
		{"::1", false},
		{"fe80::1", false},
		{"fd00::1", false},
		{"0.0.0.0", false},
	} {
		if got := isPublicAddr(netip.MustParseAddr(c.addr)); got != c.want {
			t.Errorf("isPublicAddr(%s) = %v, want %v", c.addr, got, c.want)
		}
	}
}
