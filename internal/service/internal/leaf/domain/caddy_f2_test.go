package domain_test

import (
	"encoding/json"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// The private server only completes a handshake for the names it serves.
func TestPrivateServerSNIPolicy(t *testing.T) {
	in := privInstall()
	tile := domain.TileRoute{TileID: "t1", Upstreams: []string{"web-r1"}, Domains: []store.Domain{row("wiki.example.com", domain.Extras{})}}
	all, err := domain.BuildAll(in, []domain.TileRoute{tile}, nil, nil)
	must(t, err)
	var c struct {
		Apps struct {
			HTTP struct {
				Servers map[string]struct {
					Policies []struct {
						Match struct {
							SNI []string `json:"sni"`
						} `json:"match"`
					} `json:"tls_connection_policies"`
				} `json:"servers"`
			} `json:"http"`
		} `json:"apps"`
	}
	must(t, json.Unmarshal(all["ctl"], &c))
	p := c.Apps.HTTP.Servers["private"].Policies
	if len(p) != 1 || !slices.Equal(p[0].Match.SNI, []string{"wiki.example.com"}) {
		t.Fatalf("private tls policies = %+v", p)
	}
	if len(c.Apps.HTTP.Servers["https"].Policies) != 0 {
		t.Errorf("the public server got a connection policy")
	}
	// The panel host joins the names when it is served privately.
	in.PanelHost, in.PanelUpstream, in.PanelPrivate = "panel.example.com", "stackr:8080", true
	all, err = domain.BuildAll(in, []domain.TileRoute{tile}, nil, nil)
	must(t, err)
	must(t, json.Unmarshal(all["ctl"], &c))
	if got := c.Apps.HTTP.Servers["private"].Policies[0].Match.SNI; !slices.Equal(got, []string{"wiki.example.com", "panel.example.com"}) {
		t.Errorf("names with the panel = %v", got)
	}
}

// A request whose connector-network source reaches a public listener is cut
// first, before the 403 and every row; nothing is added without connector nets.
func TestPublicListenersAbortConnectorNets(t *testing.T) {
	in := privInstall()
	tile := domain.TileRoute{TileID: "t1", Upstreams: []string{"web-r1"}, Domains: []store.Domain{row("app.example.com", domain.Extras{})}}
	without, err := domain.Build(in, []domain.TileRoute{tile}, nil, nil)
	must(t, err)
	for _, name := range []string{"http", "https"} {
		for _, r := range parse(t, without).Apps.HTTP.Servers[name].Routes {
			if strings.Contains(string(r), `"remote_ip"`) {
				t.Fatalf("%s: a remote_ip route without connector networks", name)
			}
		}
	}
	in.ConnectorNets = []netip.Prefix{netip.MustParsePrefix("10.200.0.0/24")}
	raw, err := domain.Build(in, []domain.TileRoute{tile}, nil, nil)
	must(t, err)
	c := parse(t, raw)
	for _, name := range []string{"http", "https"} {
		first := string(c.Apps.HTTP.Servers[name].Routes[0])
		if !strings.Contains(first, `"remote_ip":{"ranges":["10.200.0.0/24"]}`) || !strings.Contains(first, `"abort":true`) {
			t.Errorf("%s: first route is not the connector abort: %s", name, first)
		}
	}
	if n := strings.Count(string(raw), `"ranges":["10.200.0.0/24"]`); n != 2 {
		t.Errorf("the abort is on %d servers, want the two public ones", n)
	}
}

// A host whose rows are not the ones the plan was resolved from, or that the
// plan did not know, is closed at build time; matching hosts are untouched.
func TestCloseUnsealed(t *testing.T) {
	a, b := row("a.example.com", domain.Extras{}), row("b.example.com", domain.Extras{})
	a.ID, b.ID = "1", "2"
	tiles := []domain.TileRoute{{TileID: "t", Domains: []store.Domain{a, b}}}
	in := domain.Install{}
	if got := domain.CloseUnsealed(in, tiles); len(got.ClosedHosts) != 0 {
		t.Fatalf("no seals must change nothing: %v", got.ClosedHosts)
	}
	in.RowSeals = domain.HostSeals([]store.Domain{a, b})
	if got := domain.CloseUnsealed(in, tiles); len(got.ClosedHosts) != 0 {
		t.Fatalf("matching rows closed: %v", got.ClosedHosts)
	}
	b2 := b
	b2.TileIngress = "tailscale" // saved after the plan was read
	c := row("c.example.com", domain.Extras{})
	c.ID = "3" // a row the plan never saw
	tiles = []domain.TileRoute{{TileID: "t", Domains: []store.Domain{a, b2, c}}}
	got := domain.CloseUnsealed(in, tiles).ClosedHosts
	slices.Sort(got)
	if !slices.Equal(got, []string{"b.example.com", "c.example.com"}) {
		t.Fatalf("closed = %v, want b and c", got)
	}
}
