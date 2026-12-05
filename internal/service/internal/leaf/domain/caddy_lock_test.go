package domain_test

import (
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
)

// Under the server lock the through guard is the admin's list, a held row
// included; the ranges of an ingress do not join it.
func TestServerLockIgnoresIngressRanges(t *testing.T) {
	in := install
	in.SitesThrough = domain.ThroughProxy
	in.TrustedProxies = []string{"203.0.113.5/32", "192.0.2.0/24"}
	in.AdminProxies = []string{"203.0.113.5/32"}
	in.HostRanges = map[string][]string{"www.shop.io": {"192.0.2.0/24"}}
	tiles := one(row("www.shop.io", domain.Extras{Through: "direct"}))
	tiles[0].HeldProxy = map[string]bool{tiles[0].Domains[0].ID: true}
	got := build2(t, in, tiles)
	if !strings.Contains(got, `"not":[{"remote_ip":{"ranges":["203.0.113.5/32"]}}]`) || strings.Contains(got, `"ranges":["203.0.113.5/32","192.0.2.0/24"]}}]`) {
		t.Errorf("held row guard is not the admin's list: %s", got)
	}
}

func build2(t *testing.T, in domain.Install, tiles []domain.TileRoute) string {
	t.Helper()
	cfg, err := domain.Build(in, tiles, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return string(cfg)
}
