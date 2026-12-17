package domain_test

import (
	"crypto/tls"
	"encoding/json"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/caddyserver/caddy/v2"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

type cfgT struct {
	Apps struct {
		HTTP struct {
			Servers map[string]struct {
				Listen         []string          `json:"listen"`
				Routes         []json.RawMessage `json:"routes"`
				Wrappers       []map[string]any  `json:"listener_wrappers"`
				StrictSNI      bool              `json:"strict_sni_host"`
				TrustedProxies any               `json:"trusted_proxies"`
				AutomaticHTTPS map[string]any    `json:"automatic_https"`
			} `json:"servers"`
		} `json:"http"`
		TLS struct {
			Certificates struct {
				Automate []string `json:"automate"`
			} `json:"certificates"`
		} `json:"tls"`
	} `json:"apps"`
}

func parse(t *testing.T, raw []byte) cfgT {
	t.Helper()
	var c cfgT
	must(t, json.Unmarshal(raw, &c))
	return c
}

// hostsOf is the exact hosts a route matches, "" for no host matcher.
func hostsOf(t *testing.T, r json.RawMessage) []string {
	t.Helper()
	var m struct {
		Match []struct {
			Host []string `json:"host"`
		} `json:"match"`
	}
	must(t, json.Unmarshal(r, &m))
	var out []string
	for _, x := range m.Match {
		out = append(out, x.Host...)
	}
	return out
}

func privInstall() domain.Install {
	in := install
	in.Managed = []string{"example.com"}
	in.DefaultIngress = "ctl"
	in.Private = &domain.PrivateServer{Listen: netip.MustParseAddrPort("10.200.0.254:8443"), Allow: netip.MustParsePrefix("10.200.0.0/24")}
	in.PrivateHosts = []string{"wiki.example.com"}
	in.ClosedHosts = []string{"wiki.example.com", "blocked.example.com"}
	return in
}

// A tile with one private and one public row splits per row; the private row
// is on the private listener only, behind the PROXY allow list and strict SNI.
func TestPrivateServerShape(t *testing.T) {
	in := privInstall()
	tile := domain.TileRoute{TileID: "t1", Upstreams: []string{"web-r1"}, Domains: []store.Domain{
		row("wiki.example.com", domain.Extras{Allow: []string{"203.0.113.7"}, Through: "proxy"}),
		row("app.example.com", domain.Extras{}),
	}}
	all, err := domain.BuildAll(in, []domain.TileRoute{tile}, nil, nil)
	must(t, err)
	c := parse(t, all["ctl"])
	p, ok := c.Apps.HTTP.Servers["private"]
	if !ok {
		t.Fatal("no private server on the default ingress node")
	}
	if !slices.Equal(p.Listen, []string{"tcp/10.200.0.254:8443"}) {
		t.Errorf("listen %v", p.Listen)
	}
	if len(p.Wrappers) != 2 || p.Wrappers[0]["wrapper"] != "proxy_protocol" || p.Wrappers[1]["wrapper"] != "tls" {
		t.Fatalf("wrappers %v", p.Wrappers)
	}
	// only the connector's range may speak PROXY; any other source is refused by Caddy itself
	if al, _ := p.Wrappers[0]["allow"].([]any); len(al) != 1 || al[0] != "10.200.0.0/24" || p.Wrappers[0]["fallback_policy"] != "reject" {
		t.Errorf("proxy_protocol %v", p.Wrappers[0])
	}
	if !p.StrictSNI || p.TrustedProxies != nil {
		t.Errorf("strict_sni_host %v trusted_proxies %v", p.StrictSNI, p.TrustedProxies)
	}
	raw := string(all["ctl"])
	// The private server: the wiki row behind its visitors guard, then the
	// terminal abort. The public row and the through guard are not there.
	var priv []string
	for _, r := range p.Routes {
		priv = append(priv, string(r))
	}
	joined := strings.Join(priv, "\n")
	if strings.Contains(joined, "app.example.com") || strings.Contains(joined, `"through"`) || strings.Contains(joined, "403") == false {
		t.Errorf("private routes: %s", joined)
	}
	if last := priv[len(priv)-1]; !strings.Contains(last, `"abort":true`) || !strings.Contains(last, `"terminal":true`) {
		t.Errorf("last private route is not a terminal abort: %s", last)
	}
	// Public servers: the wiki host is a 404 first, the app row stays.
	for _, name := range []string{"http", "https"} {
		s := c.Apps.HTTP.Servers[name]
		if h := hostsOf(t, s.Routes[0]); !slices.Equal(h, []string{"blocked.example.com", "wiki.example.com", "blocked.example.com.", "wiki.example.com."}) || !strings.Contains(string(s.Routes[0]), `"status_code":404`) || !strings.Contains(string(s.Routes[0]), `"blocked_by"`) {
			t.Errorf("%s: first route is not the closed host answer: %s", name, s.Routes[0])
		}
		var all string
		for _, r := range s.Routes[1:] {
			all += string(r)
		}
		if strings.Contains(all, "wiki.example.com") && name == "https" {
			t.Errorf("%s: the private row is on a public listener: %s", name, all)
		}
		if !strings.Contains(all, "app.example.com") {
			t.Errorf("%s: the public row of the same tile went away", name)
		}
	}
	// The private host rides the wildcard certificate list, the panel does not.
	if got := c.Apps.TLS.Certificates.Automate; !slices.Contains(got, "*.example.com") {
		t.Errorf("wildcards %v", got)
	}
	_ = raw
}

// Another node's config has the closed route but never the private listener, and no
// config carries it when the address is not there.
func TestPrivateServerOnlyOnDefaultIngress(t *testing.T) {
	in := privInstall()
	in.IngressNodes = []string{"edge"}
	tile := domain.TileRoute{TileID: "t1", Upstreams: []string{"web-r1"}, Domains: []store.Domain{row("wiki.example.com", domain.Extras{})}}
	tile.IngressNode, tile.Node, tile.VIP, tile.PrivateVIP = "edge", "w1", "10.9.0.7", "10.9.0.8"
	all, err := domain.BuildAll(in, []domain.TileRoute{tile}, nil, nil)
	must(t, err)
	edge, ctl := parse(t, all["edge"]), parse(t, all["ctl"])
	if _, ok := edge.Apps.HTTP.Servers["private"]; ok {
		t.Error("a private server on a node that is not the default ingress")
	}
	if strings.Contains(string(all["edge"]), "10.9.0.7") || strings.Contains(string(all["edge"]), "10.9.0.8") {
		t.Error("the private row is routed on the edge node")
	}
	if got := string(edge.Apps.HTTP.Servers["https"].Routes[0]); !strings.Contains(got, `"blocked_by"`) {
		t.Errorf("edge does not close the host: %s", got)
	}
	// The tile is on another node and edge is its public ingress: the
	// default ingress dials the private VIP.
	if !strings.Contains(string(all["ctl"]), `"10.9.0.8:8080"`) || strings.Contains(string(all["ctl"]), `"10.9.0.7:8080"`) {
		t.Errorf("private upstream is not the private VIP: %s", all["ctl"])
	}
	_ = ctl
	in.Private = nil
	all, err = domain.BuildAll(in, []domain.TileRoute{tile}, nil, nil)
	must(t, err)
	if _, ok := parse(t, all["ctl"]).Apps.HTTP.Servers["private"]; ok {
		t.Error("a private server without an address")
	}
	if !strings.Contains(string(all["ctl"]), `"blocked_by"`) || strings.Contains(string(all["ctl"]), "web-r1") {
		t.Errorf("without the address the host must stay closed and unserved: %s", all["ctl"])
	}
}

// The closed-host answer beats a wildcard row, a custom route and an external route of the
// same host, on both public listeners.
func TestClosedHostBeatsWildcardAndCustom(t *testing.T) {
	in := privInstall()
	in.Private = nil
	in.Custom = `[{"match":[{"host":["wiki.example.com"]}],"handle":[{"handler":"static_response","status_code":200,"body":"custom"}]}]`
	tile := domain.TileRoute{TileID: "t1", Upstreams: []string{"web-r1"}, Domains: []store.Domain{
		row("*.example.com", domain.Extras{}),
		row("wiki.example.com", domain.Extras{}),
	}}
	ext := []domain.Route{{Host: "wiki.example.com", Mode: "http", Target: "10.0.0.5:80"}}
	raw, err := domain.Build(in, []domain.TileRoute{tile}, ext, nil)
	must(t, err)
	c := parse(t, raw)
	for name, s := range c.Apps.HTTP.Servers {
		first := string(s.Routes[0])
		if !strings.Contains(first, "wiki.example.com") || !strings.Contains(first, `"status_code":404`) {
			t.Errorf("%s: first route %s", name, first)
		}
		for _, r := range s.Routes[1:] {
			if strings.Contains(string(r), `"wiki.example.com"`) && strings.Contains(string(r), "10.0.0.5") {
				// reachable only after the closed route; Caddy takes the first match
				continue
			}
		}
	}
}

// A raw Caddy row cannot be private: left out, named in the error.
func TestPrivateRawRowLeftOut(t *testing.T) {
	in := privInstall()
	raw := row("wiki.example.com", domain.Extras{})
	raw.RawCaddy = `{"match":[{"host":["wiki.example.com"]}],"handle":[{"handler":"file_server"}]}`
	tile := domain.TileRoute{TileID: "t1", Upstreams: []string{"web-r1"}, Domains: []store.Domain{raw}}
	out, err := domain.BuildAll(in, []domain.TileRoute{tile}, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "wiki.example.com") {
		t.Fatalf("error %v", err)
	}
	if strings.Contains(string(out["ctl"]), "file_server") {
		t.Error("the raw row is served")
	}
}

// A pass-through route over a closed host is left out: layer4 answers before
// the closed-host answer could.
func TestClosedHostDropsPassthrough(t *testing.T) {
	in := privInstall()
	for _, host := range []string{"wiki.example.com", "*.example.com"} {
		out, err := domain.Build(in, nil, []domain.Route{{Host: host, Mode: "passthrough", Target: "10.0.0.5:443"}, {Host: "keep.other.io", Mode: "passthrough", Target: "10.0.0.6:443"}}, nil)
		if err == nil || !strings.Contains(err.Error(), "route left out") {
			t.Errorf("%s: error %v", host, err)
		}
		if strings.Contains(string(out), "10.0.0.5:443") || !strings.Contains(string(out), "10.0.0.6:443") {
			t.Errorf("%s: wrong routes kept: %s", host, out)
		}
	}
}

// A config with the private listener loads in real Caddy. Only a source in
// the connector's range may speak PROXY: from another one a connection is
// dropped before TLS even with a forged header; from inside it, one with the
// header reaches TLS.
func TestPrivateServerLoadsInRealCaddy(t *testing.T) {
	for _, c := range []struct {
		name, allow string
		served      bool // a connection with a PROXY header reaches TLS
	}{
		{"source outside the range", "10.200.0.0/24", false},
		{"source inside the range", "127.0.0.0/8", true},
	} {
		t.Run(c.name, func(t *testing.T) { privateInRealCaddy(t, c.allow, c.served) })
	}
}

func privateInRealCaddy(t *testing.T, allow string, served bool) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	addr := l.Addr().(*net.TCPAddr)
	must(t, l.Close())
	in := privInstall()
	in.Private = &domain.PrivateServer{Listen: netip.MustParseAddrPort(addr.String()), Allow: netip.MustParsePrefix(allow)}
	tile := domain.TileRoute{TileID: "t1", Upstreams: []string{"127.0.0.1"}, Domains: []store.Domain{row("wiki.example.com", domain.Extras{})}}
	raw, err := domain.Build(in, []domain.TileRoute{tile}, nil, nil)
	must(t, err)
	var cfg map[string]any
	must(t, json.Unmarshal(raw, &cfg))
	cfg["admin"] = map[string]any{"disabled": true}
	apps := cfg["apps"].(map[string]any)
	delete(apps, "tls")
	servers := apps["http"].(map[string]any)["servers"].(map[string]any)
	delete(servers, "http")
	delete(servers, "https")
	servers["private"].(map[string]any)["automatic_https"] = map[string]any{"disable": true}
	b, err := json.Marshal(cfg)
	must(t, err)
	must(t, caddy.Load(b, true))
	t.Cleanup(func() { _ = caddy.Stop() })

	// handshake sends a TLS hello after an optional prefix. This config has no
	// certificate, so a connection the server accepts is answered with an alert
	// or a plain reply; a refused one is closed without any reply.
	handshake := func(prefix string) error {
		conn, err := net.Dial("tcp", addr.String())
		must(t, err)
		defer func() { _ = conn.Close() }()
		must(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
		_, err = conn.Write([]byte(prefix))
		must(t, err)
		return tls.Client(conn, &tls.Config{ServerName: "wiki.example.com", InsecureSkipVerify: true}).Handshake()
	}
	answered := func(err error) bool {
		return err != nil && (strings.Contains(err.Error(), "remote error") || strings.Contains(err.Error(), "does not look like a TLS"))
	}
	if err := handshake("PROXY TCP4 100.64.0.9 10.200.0.254 40000 8443\r\n"); answered(err) != served {
		t.Errorf("a connection with a PROXY header: %v, want served = %v", err, served)
	}
}

// The private server cuts a visitor outside the tailnet ranges first, and a
// served host with no matching route (a path-only row) answers 404, not a cut.
func TestPrivateServerTailnetFirstAnd404(t *testing.T) {
	in := privInstall()
	d := row("wiki.example.com", domain.Extras{})
	d.Path = "/docs"
	tile := domain.TileRoute{TileID: "t1", Upstreams: []string{"web-r1"}, Domains: []store.Domain{d}}
	all, err := domain.BuildAll(in, []domain.TileRoute{tile}, nil, nil)
	must(t, err)
	rs := parse(t, all["ctl"]).Apps.HTTP.Servers["private"].Routes
	first := string(rs[0])
	if !strings.Contains(first, `"not"`) || !strings.Contains(first, `100.64.0.0/10`) || !strings.Contains(first, `fd7a:115c:a1e0::/48`) || !strings.Contains(first, `"abort":true`) {
		t.Errorf("first private route is not the tailnet guard: %s", first)
	}
	if last := string(rs[len(rs)-1]); !strings.Contains(last, `"abort":true`) {
		t.Errorf("last private route is not an abort: %s", last)
	}
	if nf := string(rs[len(rs)-2]); !strings.Contains(nf, `"status_code":404`) || !strings.Contains(nf, `wiki.example.com`) {
		t.Errorf("no 404 for the served host: %s", nf)
	}
}

// A private row that cannot be served is held: its host is on the private
// listener (SNI and 404 fallback) so the visitor sees the 503, and the raw
// route itself never runs.
func TestPrivateHostWithOnlyHeldRowAnswers503(t *testing.T) {
	in := privInstall()
	raw := row("wiki.example.com", domain.Extras{})
	raw.RawCaddy = `{"match":[{"host":["wiki.example.com"]}],"handle":[{"handler":"file_server"}]}`
	tile := domain.TileRoute{TileID: "t1", Upstreams: []string{"web-r1"}, Domains: []store.Domain{raw}}
	out, _ := domain.BuildAll(in, []domain.TileRoute{tile}, nil, nil)
	if strings.Contains(string(out["ctl"]), "file_server") {
		t.Error("the raw row is served")
	}
	c := parse(t, out["ctl"])
	if got := answer(t, c.Apps.HTTP.Servers["private"].Routes, req{"wiki.example.com", "/", "GET"}); got != "503" {
		t.Errorf("private answer %s", got)
	}
	if !strings.Contains(string(out["ctl"]), `"sni":["wiki.example.com"]`) {
		t.Error("held host is not in the SNI list")
	}
}
