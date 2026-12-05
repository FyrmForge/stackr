package domain_test

import (
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
)

// A connector's ranges are trusted server wide for X-Forwarded-For, so the
// panel and every host not on that ingress refuse or drop what arrives from
// them; the host on the ingress is left alone.
func TestIngressRangesGuardOtherHosts(t *testing.T) {
	in := install
	in.PanelHost, in.PanelUpstream = "panel.example.com", "stackrd:8080"
	in.TrustedProxies = []string{"203.0.113.5/32", "192.0.2.0/24"}
	in.AdminProxies = []string{"203.0.113.5/32"}
	in.HostRanges = map[string][]string{"www.shop.io": {"192.0.2.0/24"}}
	tiles := one(row("intra.example.org", domain.Extras{Allow: []string{"203.0.113.77"}}))
	tiles[0].Domains = append(tiles[0].Domains, row("open.example.org", domain.Extras{}), row("www.shop.io", domain.Extras{}))
	got := build2(t, in, tiles)
	for _, w := range []string{
		`{"host":["panel.example.com","registry.panel.example.com"],"not":[{"remote_ip":{"ranges":["203.0.113.5/32"]}}],"remote_ip":{"ranges":["192.0.2.0/24"]}}`,
		`{"host":["intra.example.org"],"not":[{"remote_ip":{"ranges":["203.0.113.5/32"]}}],"remote_ip":{"ranges":["192.0.2.0/24"]}}`,
		`{"host":["open.example.org"],"not":[{"remote_ip":{"ranges":["203.0.113.5/32"]}}],"remote_ip":{"ranges":["192.0.2.0/24"]}}`,
		`"delete":["X-Forwarded-For","X-Real-IP","Forwarded"]`,
		`"value":"ingress"`,
	} {
		if !strings.Contains(got, w) {
			t.Errorf("config lacks %s", w)
		}
	}
	if strings.Contains(got, `{"host":["www.shop.io"],"not":[{"remote_ip":{"ranges":["203.0.113.5/32"]}}],"remote_ip"`) {
		t.Error("the ingress host got a guard against its own ranges")
	}
}

// No connector ranges in use: the output is the one of a server without tile
// ingress, an empty map or none alike.
func TestNoHostRangesNoIngressGuards(t *testing.T) {
	in := install
	in.PanelHost, in.PanelUpstream = "panel.example.com", "stackrd:8080"
	in.TrustedProxies, in.AdminProxies = []string{"203.0.113.5/32"}, []string{"203.0.113.5/32"}
	tiles := one(row("intra.example.org", domain.Extras{Allow: []string{"203.0.113.77"}}))
	base := build2(t, in, tiles)
	in.HostRanges = map[string][]string{}
	if got := build2(t, in, tiles); got != base || strings.Contains(got, "ingress") {
		t.Error("an empty HostRanges changed the config")
	}
	in.PanelHost = ""
	in.HostRanges = map[string][]string{"intra.example.org": {"192.0.2.0/24"}}
	if got := build2(t, in, tiles); strings.Contains(got, "ingress") {
		t.Error("a host alone on its ingress got a guard")
	}
}
