package domain_test

import (
	"encoding/json"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"slices"
	"strings"
	"testing"
)

// The panel on the private server: its exact host only (no registry. host),
// and its certificate stays a plain name, never a wildcard.
func TestPanelOnPrivateServer(t *testing.T) {
	for _, on := range []bool{true, false} {
		in := privInstall()
		in.PanelHost, in.PanelUpstream = "panel.example.com", "stackrd:8080"
		in.PanelPrivate = on
		in.PrivateHosts, in.ClosedHosts = nil, nil
		all, err := domainBuildAll(in)
		must(t, err)
		c := parse(t, all["ctl"])
		p := c.Apps.HTTP.Servers["private"]
		var hosts []string
		for _, r := range p.Routes {
			hosts = append(hosts, hostsOf(t, r)...)
		}
		if on != slices.Equal(hosts, []string{"panel.example.com"}) && on || !on && len(hosts) != 0 {
			t.Errorf("on=%v private hosts %v", on, hosts)
		}
		if on && !strings.Contains(string(p.Routes[1]), `"X-Forwarded-For"`) {
			t.Errorf("no client address from the PROXY header: %s", p.Routes[1])
		}
		if last := string(p.Routes[len(p.Routes)-1]); !strings.Contains(last, `"abort":true`) {
			t.Errorf("last private route is not an abort: %s", last)
		}
		if got := c.Apps.TLS.Certificates.Automate; slices.Contains(got, "*.panel.example.com") {
			t.Errorf("panel in wildcards %v", got)
		}
		pub := string(c.Apps.HTTP.Servers["https"].Routes[0])
		if !strings.Contains(pub, "registry.panel.example.com") {
			t.Errorf("public panel route changed: %s", pub)
		}
	}
}

func domainBuildAll(in domain.Install) (map[string]json.RawMessage, error) {
	return domain.BuildAll(in, nil, nil, nil)
}

// Both public protocols on every node reject the panel host before an
// app, wildcard or custom route can answer it.
func TestTailnetOnlyPanelPublicProxyDenial(t *testing.T) {
	const panel = "panel.example.com"
	in := privInstall()
	in.PanelHost, in.PanelUpstream = panel, "stackrd:8080"
	in.PanelTailnetOnly, in.PanelPrivate = true, true
	in.ClosedHosts = []string{panel}
	in.IngressNodes = []string{"worker"}
	in.Custom = `[{"handle":[{"handler":"static_response","status_code":200,"body":"custom"}]}]`
	tiles := []domain.TileRoute{{IngressNode: "worker", TileID: "site", Upstreams: []string{"web-r1"}, Domains: []store.Domain{
		row("*.example.com", domain.Extras{}),
	}}}
	cfgs, err := domain.BuildAll(in, tiles, nil, nil)
	must(t, err)
	for _, node := range []string{in.DefaultIngress, "worker"} {
		for _, listener := range []string{"http", "https"} {
			routes := routesOf(t, cfgs[node], listener)
			for _, host := range []string{panel, "PANEL.example.com", panel + "."} {
				for _, path := range []string{"/", "/login", "/api/v1/me"} {
					if got := answer(t, routes, req{host, path, "GET"}); got != "404" {
						t.Errorf("%s %s %s%s = %s, want 404", node, listener, host, path, got)
					}
				}
			}
		}
	}
	if got := answer(t, routesOf(t, cfgs[in.DefaultIngress], "https"), req{"registry." + panel, "/v2/", "GET"}); got == "404" {
		t.Fatal("the public registry route was closed")
	}
}

func TestPublicPanelPreparesOnlyPrivateHTTPSCheck(t *testing.T) {
	const host, path = "panel.example.com", "/.well-known/stackr-panel-preflight/check"
	in := privInstall()
	in.PanelHost, in.PanelUpstream, in.PanelPreflightPath = host, "stackrd:8080", path
	in.PrivateHosts, in.ClosedHosts = nil, nil
	cfg, err := domainBuildAll(in)
	must(t, err)
	proxy := parse(t, cfg[in.DefaultIngress])
	private := proxy.Apps.HTTP.Servers["private"]
	var matched bool
	for _, raw := range private.Routes {
		route := string(raw)
		if strings.Contains(route, "reverse_proxy") {
			t.Fatalf("preflight enabled a private upstream: %s", route)
		}
		if strings.Contains(route, path) {
			matched = strings.Contains(route, `"method":["HEAD"]`) && strings.Contains(route, `"host":["panel.example.com"]`) && strings.Contains(route, `"status_code":204`)
		}
	}
	if !matched {
		t.Fatalf("private listener did not get the scoped readiness response: %+v", private)
	}
	for _, listener := range []string{"http", "https"} {
		for _, raw := range proxy.Apps.HTTP.Servers[listener].Routes {
			if strings.Contains(string(raw), path) {
				t.Errorf("the %s listener serves the private check", listener)
			}
		}
	}
}
