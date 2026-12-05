package domain_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
)

// kinds lists one word per route of a server, in order: the matched host, then
// gate (the non terminal route that drops forwarded headers and pins the
// visitor address to the connecting one), deny (a 403), serve (a proxy) or
// other.
func kinds(t *testing.T, cfg, server string) (hosts []string, kind []string, routes []map[string]any) {
	t.Helper()
	var c struct {
		Apps struct {
			HTTP struct {
				Servers map[string]struct {
					Routes []map[string]any `json:"routes"`
				} `json:"servers"`
			} `json:"http"`
		} `json:"apps"`
	}
	if err := json.Unmarshal([]byte(cfg), &c); err != nil {
		t.Fatal(err)
	}
	for _, r := range c.Apps.HTTP.Servers[server].Routes {
		host := ""
		if ms, _ := r["match"].([]any); len(ms) == 1 {
			if hs, _ := ms[0].(map[string]any)["host"].([]any); len(hs) > 0 {
				host = hs[0].(string)
			}
		}
		k := "other"
		for _, h := range r["handle"].([]any) {
			switch h.(map[string]any)["handler"] {
			case "vars":
				k = "gate"
			case "static_response":
				if h.(map[string]any)["status_code"] == float64(403) {
					k = "deny"
				}
			case "reverse_proxy":
				k = "serve"
			}
		}
		hosts, kind, routes = append(hosts, host), append(kind, k), append(routes, r)
	}
	return
}

// A connector's ranges are trusted server wide for X-Forwarded-For, so the
// panel and every host not on that ingress drop what arrives from them and
// judge the connecting address instead; none of them refuses on that alone.
// The gate sits before its row's guards and serve route.
func TestIngressRangesGuardOtherHosts(t *testing.T) {
	in := install
	in.PanelHost, in.PanelUpstream = "panel.example.com", "stackrd:8080"
	in.TrustedProxies = []string{"203.0.113.5/32", "192.0.2.0/24"}
	in.AdminProxies = []string{"203.0.113.5/32"}
	in.HostRanges = map[string][]string{"www.shop.io": {"192.0.2.0/24"}}
	tiles := one(row("intra.example.org", domain.Extras{Allow: []string{"203.0.113.77"}}))
	tiles[0].Domains = append(tiles[0].Domains, row("open.example.org", domain.Extras{}), row("www.shop.io", domain.Extras{}))
	cfg, err := domain.Build(in, tiles, []domain.Route{{Host: "ext.example.org", Mode: "http", Target: "10.0.0.5:80"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, srv := range []string{"https"} {
		hosts, kind, routes := kinds(t, string(cfg), srv)
		at := func(host, k string, from int) int {
			for i := from; i < len(hosts); i++ {
				if hosts[i] == host && kind[i] == k {
					return i
				}
			}
			return -1
		}
		serving := map[string][]string{
			"panel.example.com": {"gate", "serve"},
			"intra.example.org": {"gate", "deny", "serve"},
			"open.example.org":  {"gate", "serve"},
			"ext.example.org":   {"gate", "serve"},
		}
		for host, want := range serving {
			prev := -1
			for _, k := range want {
				n := at(host, k, prev+1)
				if n < 0 {
					t.Fatalf("%s: %s has no %s after route %d: %v", srv, host, k, prev, kind)
				}
				prev = n
			}
			if g := at(host, "gate", 0); routes[g]["terminal"] == true {
				t.Errorf("%s: the gate of %s ends the request", srv, host)
			}
		}
		if at("panel.example.com", "deny", 0) >= 0 {
			t.Errorf("the panel refuses a request from connector ranges")
		}
		if g := at("open.example.org", "gate", 0); g >= 0 {
			b, _ := json.Marshal(routes[g])
			for _, w := range []string{
				`"remote_ip":{"ranges":["192.0.2.0/24"]}`,
				`"not":[{"remote_ip":{"ranges":["203.0.113.5/32"]}}]`,
				`"delete":["X-Forwarded-For","X-Real-IP","Forwarded","X-Forwarded-Host","X-Forwarded-Proto"]`,
				`"client_ip":"{http.request.remote.host}"`,
			} {
				if !strings.Contains(string(b), w) {
					t.Errorf("%s: gate lacks %s: %s", srv, w, b)
				}
			}
		}
		if at("www.shop.io", "gate", 0) >= 0 {
			t.Errorf("%s: the ingress host got a gate against its own ranges", srv)
		}
	}
}

// With TLS off the panel is served on the one http server: still gated, still
// never refused.
func TestIngressRangesGatePanelWithTLSOff(t *testing.T) {
	in := install
	in.TLSOff = true
	in.PanelHost, in.PanelUpstream = "panel.example.com", "stackrd:8080"
	in.TrustedProxies = []string{"192.0.2.0/24"}
	in.HostRanges = map[string][]string{"www.shop.io": {"192.0.2.0/24"}}
	cfg, err := domain.Build(in, one(row("www.shop.io", domain.Extras{})), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	hosts, kind, _ := kinds(t, string(cfg), "http")
	if len(hosts) < 2 || hosts[0] != "panel.example.com" || kind[0] != "gate" || kind[1] != "serve" {
		t.Errorf("panel routes = %v %v", hosts, kind)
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
