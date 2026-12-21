package domain_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

var update = flag.Bool("update", false, "rewrite testdata/*.json")

var install = domain.Install{AdminListen: "0.0.0.0:2019", ACMEEmail: "ops@stackr.io"}

func row(host string, e domain.Extras) store.Domain {
	b, _ := json.Marshal(e)
	return store.Domain{
		Host:          host,
		ContainerPort: 8080,
		HTTPS:         true,
		ForceHTTPS:    true,
		ProxyJSON:     string(b),
	}
}

func one(d store.Domain) []domain.TileRoute {
	return []domain.TileRoute{withFwd(domain.TileRoute{TileID: "t1", Upstreams: []string{"web-r2", "web-r1"}, Domains: []store.Domain{d}})}
}

// withFwd fills the tile's Fwd map the way a caller with working DNS would: an
// IP literal is itself, every name is public 93.184.216.34.
func withFwd(t domain.TileRoute) domain.TileRoute {
	t.Fwd = map[string]domain.FwdTarget{}
	for _, d := range t.Domains {
		e, _ := domain.ExtrasOf(d)
		if e.ForwardAuth == nil {
			continue
		}
		host, _, _ := domain.FwdHost(e.ForwardAuth.URL)
		ip, err := netip.ParseAddr(host)
		if err != nil {
			ip = netip.MustParseAddr("93.184.216.34")
		}
		t.Fwd[e.ForwardAuth.URL] = domain.FwdTarget{IP: ip}
	}
	return t
}

func expand(s string) (string, error) {
	if !strings.Contains(s, "${{") { // like params.Expand
		return s, nil
	}
	if s == "${{ secrets.web.pw }}" {
		return "s3cret", nil
	}
	if s == "${{ params.net.office }}" {
		return "203.0.113.0/24, 198.51.100.7", nil
	}
	return "", errors.New("unset")
}

type golden struct {
	name  string
	in    domain.Install
	tiles []domain.TileRoute
}

func goldens() []golden {
	path := row("app.example.com", domain.Extras{StripPrefix: true})
	path.Path = "/api"
	noForce := row("app.example.com", domain.Extras{})
	noForce.ForceHTTPS = false
	redirect := row(
		"old.example.com",
		domain.Extras{
			SecHeaders: true,
			BasicAuth:  &domain.BasicAuth{User: "u", Password: "p"},
		},
	)
	redirect.RedirectTo = "app.example.com"
	raw := row("app.example.com", domain.Extras{})
	raw.RawCaddy = `{"match":[{"host":["app.example.com"]}],"handle":[{"handler":"file_server","browse":{}}]}`
	protect := one(row("app.example.com", domain.Extras{}))
	protect[0].Protect = &domain.BasicAuth{User: "team", Password: "${{ secrets.web.pw }}"}
	health := one(row("app.example.com", domain.Extras{}))
	health[0].HealthPath = "/healthz"
	tuned := one(row("app.example.com", domain.Extras{}))
	tuned[0].HealthPath = "/ready"
	tuned[0].HealthStatus, tuned[0].HealthIntervalS, tuned[0].HealthTimeoutS, tuned[0].HealthRetries = 2, 10, 4, 3
	down := one(row("app.example.com", domain.Extras{}))
	down[0].Upstreams = nil
	off := install
	off.TLSOff = true
	panel := install
	panel.PanelHost, panel.PanelUpstream, panel.TrustedProxies = "panel.example.com", "stackrd:8080", []string{
		"10.0.0.0/8",
		"10.0.0.0/8",
		"2001:db8::/32",
	}
	wild := install
	wild.Managed = []string{"example.com"}
	wild.Accounts = []domain.Account{
		{Host: "example.com", Email: "a@example.com"},
		{Host: "shop.example.com", Email: "shop@example.com"},
	}
	many := []domain.TileRoute{{
		TileID:    "t1",
		Upstreams: []string{"web-r1"},
		Domains: []store.Domain{
			row("example.com", domain.Extras{}),
			row("a.shop.example.com", domain.Extras{}),
			row("*.example.com", domain.Extras{}),
			row("other.io", domain.Extras{}),
		},
	}}

	managed := install
	managed.Managed = []string{"other.io", "example.com"}

	logged := install
	logged.AccessLog, logged.AccessIP = true, true
	everything := logged
	everything.AccessQuery, everything.AccessHeaders = true, true

	behind := install
	behind.TrustedProxies = []string{"192.168.1.100/32", "cloudflare"}
	proxied := behind
	proxied.SitesThrough = "proxy"
	api := row("app.example.com", domain.Extras{Through: "proxy"})
	api.Path = "/api"
	apiPrivate := row("app.example.com", domain.Extras{})
	apiPrivate.Path = "/api/private"
	redirectGuarded := row("old.example.com", domain.Extras{Through: "proxy", Allow: []string{"10.0.0.0/8"}})
	redirectGuarded.RedirectTo = "app.example.com"

	fa := &domain.ForwardAuth{URL: "https://auth.example.com/api/verify"}
	return []golden{
		{"forward_auth", install, one(row("app.example.com", domain.Extras{ForwardAuth: fa}))},
		{"forward_auth_basic", install, one(row("app.example.com", domain.Extras{
			ForwardAuth: &domain.ForwardAuth{URL: "http://authelia:9091", CopyHeaders: []string{"X-User"}},
			BasicAuth:   &domain.BasicAuth{User: "u", Password: "${{ secrets.web.pw }}"},
		}))},
		{"access_log", logged, one(row("app.example.com", domain.Extras{}))},
		{"access_log_all", everything, one(row("app.example.com", domain.Extras{}))},
		{"plain", install, one(row("app.example.com", domain.Extras{}))},
		{"basic_auth", install, one(row("app.example.com", domain.Extras{
			BasicAuth: &domain.BasicAuth{User: "u", Password: "${{ secrets.web.pw }}"},
		}))},
		{"basic_auth_locked", install, one(row("app.example.com", domain.Extras{
			BasicAuth: &domain.BasicAuth{User: "u", Password: "${{ secrets.gone }}"},
		}))},
		{"protect_cascade", install, protect},
		{"websockets", install, one(row("app.example.com", domain.Extras{Websockets: true}))},
		{"max_body", install, one(row("app.example.com", domain.Extras{MaxBodyMB: 100}))},
		{"timeouts", install, one(row("app.example.com", domain.Extras{
			Timeouts: &domain.Timeouts{Dial: 5, Read: 300, Write: 300},
		}))},
		{"headers", install, one(row("app.example.com", domain.Extras{
			Headers:    map[string]string{"X-Robots-Tag": "noindex"},
			SecHeaders: true,
		}))},
		{"methods", install, one(row("dav.example.com", domain.Extras{Methods: []string{"GET", "PROPFIND", "MKCOL"}}))},
		{"strip_prefix", install, one(path)},
		{"sec_headers", install, one(row("app.example.com", domain.Extras{SecHeaders: true}))},
		{"raw", install, one(raw)},
		{"redirect", install, one(redirect)},
		{"no_force_https", install, one(noForce)},
		{"health", install, health},
		{"health_tuned", install, tuned},
		{"no_replicas", install, down},
		{"tls_off", off, one(row("app.example.com", domain.Extras{}))},
		{"panel_trusted", panel, one(row("app.example.com", domain.Extras{}))},
		{"accounts_wildcard", wild, many},
		{"guard_through", behind, one(row("app.example.com", domain.Extras{Through: "proxy"}))},
		{"guard_visitors", behind, one(row("app.example.com", domain.Extras{Allow: []string{"203.0.113.0/24", "2001:db8::1"}}))},
		{"guard_both", behind, one(row("app.example.com", domain.Extras{Through: "proxy", Allow: []string{"203.0.113.0/24"}}))},
		{"guard_ref", behind, one(row("app.example.com", domain.Extras{Allow: []string{"${{ params.net.office }}", "10.0.0.1"}}))},
		{"guard_ref_unresolved", behind, one(row("app.example.com", domain.Extras{Allow: []string{"${{ params.net.gone }}"}}))},
		{"guard_path", behind, one(api)},
		{"guard_longer_path", behind, []domain.TileRoute{{TileID: "t1", Upstreams: []string{"web-r1"}, Domains: []store.Domain{api, apiPrivate}}}},
		{"guard_redirect", behind, one(redirectGuarded)},
		{"guard_wildcard", behind, []domain.TileRoute{{TileID: "t1", Upstreams: []string{"web-r1"}, Domains: []store.Domain{
			row("*.example.com", domain.Extras{Through: "proxy"}),
			row("app.example.com", domain.Extras{}),
		}}}},
		{"guard_sites_proxy", proxied, []domain.TileRoute{{TileID: "t1", Upstreams: []string{"web-r1"}, Domains: []store.Domain{
			row("app.example.com", domain.Extras{}),
			row("open.example.com", domain.Extras{Through: "direct"}),
			row("same.example.com", domain.Extras{Through: "server"}),
		}}}},
		{"guard_no_proxies", install, one(row("app.example.com", domain.Extras{Through: "proxy"}))},
		{"guard_anyone", behind, one(row("app.example.com", domain.Extras{Allow: []string{"anyone"}}))},
		{"managed_domains", managed, one(row("app.example.com", domain.Extras{}))},
	}
}

// A wildcard under a managed domain asks stackrd for its DNS-01 records; no
// config ever carries a provider key or an env placeholder for one.
func TestDNSChallengeHasNoToken(t *testing.T) {
	for _, g := range goldens() {
		cfg, err := domain.Build(g.in, g.tiles, nil, expand)
		must(t, err)
		s := string(cfg)
		if strings.Contains(s, "{env.") || strings.Contains(s, "token") || strings.Contains(s, "cloudflare") {
			t.Errorf("%s: a provider secret in the config: %s", g.name, s)
		}
		if n := strings.Count(s, `"dns":`); n != strings.Count(s, `"dns":{"provider":{"name":"stackr"}}`) {
			t.Errorf("%s: a DNS challenge not through stackr: %s", g.name, s)
		}
		if len(g.in.Managed) > 0 && !strings.Contains(s, `"provider":{"name":"stackr"}`) {
			t.Errorf("%s: managed domains but no stackr DNS challenge", g.name)
		}
	}
}

// A wildcard under no managed domain stays on the catch-all: nothing could
// answer its DNS-01 challenge.
func TestUnmanagedWildcardNoDNS(t *testing.T) {
	in := install
	in.Managed = []string{"example.com"}
	cfg, err := domain.Build(in, one(row("*.other.io", domain.Extras{})), nil, nil)
	must(t, err)
	var c struct {
		Apps struct {
			TLS struct {
				Automation struct {
					Policies []struct {
						Subjects []string `json:"subjects"`
					} `json:"policies"`
				} `json:"automation"`
				Certificates struct {
					Automate []string `json:"automate"`
				} `json:"certificates"`
			} `json:"tls"`
		} `json:"apps"`
	}
	must(t, json.Unmarshal(cfg, &c))
	ps := c.Apps.TLS.Automation.Policies
	if len(ps) != 1 || len(ps[0].Subjects) != 0 {
		t.Errorf("policies = %+v", ps)
	}
	if got := strings.Join(c.Apps.TLS.Certificates.Automate, ","); got != "" {
		t.Errorf("automate = %q", got)
	}
}

var bcryptRe = regexp.MustCompile(`\$2a\$05\$[./A-Za-z0-9]{53}`)

// One golden file per extra; bcrypt hashes are masked and checked apart.
func TestGolden(t *testing.T) {
	for _, g := range goldens() {
		t.Run(g.name, func(t *testing.T) {
			cfg, err := domain.Build(g.in, g.tiles, nil, expand)
			if err != nil {
				t.Fatal(err)
			}
			var parsed struct {
				Admin struct{ Listen string } `json:"admin"`
			}
			if json.Unmarshal(cfg, &parsed) != nil || parsed.Admin.Listen != g.in.AdminListen {
				t.Errorf("admin listener missing: %s", cfg)
			}
			var buf bytes.Buffer
			must(t, json.Indent(&buf, cfg, "", "  "))
			got := bcryptRe.ReplaceAll(buf.Bytes(), []byte("<bcrypt>"))
			file := filepath.Join("testdata", g.name+".json")
			if *update {
				must(t, os.WriteFile(file, append(got, '\n'), 0o644))
			}
			want, err := os.ReadFile(file)
			must(t, err)
			if string(want) != string(got)+"\n" {
				t.Errorf("%s differs:\n%s", file, got)
			}
		})
	}
}

func hashIn(t *testing.T, cfg []byte) (user, hash string) {
	t.Helper()
	m := regexp.MustCompile(`"password":"([^"]+)","username":"([^"]+)"`).FindSubmatch(cfg)
	if m == nil {
		t.Fatalf("no account in %s", cfg)
	}
	return string(m[2]), string(m[1])
}

// Basic auth fails closed: a ref that will not resolve, an empty password or
// one over bcrypt's 72 bytes all lock the route with a real hash.
func TestBasicAuthFailsClosed(t *testing.T) {
	build := func(pw string) []byte {
		cfg, err := domain.Build(
			install,
			one(row("a.io", domain.Extras{BasicAuth: &domain.BasicAuth{User: "u", Password: pw}})),
			nil,
			expand,
		)
		must(t, err)
		return cfg
	}
	user, hash := hashIn(t, build("${{ secrets.web.pw }}"))
	if user != "u" || bcrypt.CompareHashAndPassword([]byte(hash), []byte("s3cret")) != nil {
		t.Errorf("real hash: %s %s", user, hash)
	}
	for _, pw := range []string{"${{ secrets.gone }}", "", strings.Repeat("x", 73)} {
		user, hash := hashIn(t, build(pw))
		if user != "locked" || !strings.HasPrefix(hash, "$2a$05$") {
			t.Errorf("%q: %s %s, want the lock", pw, user, hash)
		}
	}
	if !bytes.Equal(build("plain"), build("plain")) {
		t.Error("a rebuild changed the bytes")
	}
}

// Gate user and password both resolve, and a literal pair (the Protect
// setting's) still works.
func TestGateLogin(t *testing.T) {
	ex := func(s string) (string, error) {
		return strings.NewReplacer("${{ u }}", "alice", "${{ p }}", "pw").Replace(s), nil
	}
	for _, a := range []domain.BasicAuth{{User: "${{ u }}", Password: "${{ p }}"}, {User: "alice", Password: "pw"}} {
		if u, pw, why := domain.GateLogin(a, ex); u != "alice" || pw != "pw" || why != "" {
			t.Errorf("%+v: %s %s %q", a, u, pw, why)
		}
	}
	bad := func(string) (string, error) { return "", errors.New("gate.password is not set") }
	if _, _, why := domain.GateLogin(domain.BasicAuth{User: "a", Password: "${{ p }}"}, bad); !strings.Contains(why, "not set") {
		t.Errorf("reason = %q", why)
	}
}

// auto only marks a generated host; the route is the same.
func TestAutoRendersSame(t *testing.T) {
	a, b := row("a.io", domain.Extras{SecHeaders: true}), row("a.io", domain.Extras{SecHeaders: true})
	b.Auto = true
	ca, _ := domain.Build(install, one(a), nil, expand)
	cb, _ := domain.Build(install, one(b), nil, expand)
	if !bytes.Equal(ca, cb) {
		t.Errorf("auto changed the render:\n%s\n%s", ca, cb)
	}
}

func TestBrokenTileLeftOut(t *testing.T) {
	bad := row("bad.io", domain.Extras{})
	bad.ProxyJSON = "{"
	tiles := append(
		one(row("good.io", domain.Extras{})),
		domain.TileRoute{TileID: "t-bad", Domains: []store.Domain{bad}},
	)
	cfg, err := domain.Build(install, tiles, nil, expand)
	if err == nil || !strings.Contains(err.Error(), "t-bad") {
		t.Errorf("err = %v", err)
	}
	// The bad row is held (503), never served; the good tile stays up.
	rs := routesOf(t, cfg, "https")
	if got := answer(t, rs, req{"bad.io", "/", "GET"}); got != "503" {
		t.Errorf("bad.io answers %s", got)
	}
	if got := answer(t, rs, req{"good.io", "/", "GET"}); got != "app:web-r1:8080" {
		t.Errorf("good.io answers %s", got)
	}
	if _, err := domain.Build(domain.Install{}, nil, nil, nil); err == nil {
		t.Error("a config without the admin listener built")
	}
}

// A raw_caddy row that is not JSON is held; the others stay.
func TestBadRawCaddyLeftOut(t *testing.T) {
	bad := row("bad.io", domain.Extras{})
	bad.RawCaddy = "{not json"
	tiles := append(one(row("good.io", domain.Extras{})), domain.TileRoute{TileID: "t-bad", Domains: []store.Domain{bad}})
	cfg, err := domain.Build(install, tiles, nil, expand)
	rs := routesOf(t, cfg, "https")
	if err == nil || answer(t, rs, req{"good.io", "/", "GET"}) != "app:web-r1:8080" || answer(t, rs, req{"bad.io", "/", "GET"}) != "503" {
		t.Errorf("err = %v cfg = %s", err, cfg)
	}
}

// Access logs are off unless asked for; by default they drop the query
// string, every request header (User-Agent returns as its own field) and
// keep the client address; each flag flips its own part.
func TestAccessLogFilters(t *testing.T) {
	build := func(mod func(*domain.Install)) string {
		in := install
		in.AccessLog, in.AccessIP = true, true
		mod(&in)
		cfg, err := domain.Build(in, one(row("app.example.com", domain.Extras{})), nil, expand)
		must(t, err)
		return strings.ReplaceAll(string(cfg), `\u003e`, ">") // json escapes >
	}
	has := func(t *testing.T, cfg, s string, want bool) {
		t.Helper()
		if strings.Contains(cfg, s) != want {
			t.Errorf("contains %s = %v, want %v", s, !want, want)
		}
	}
	const (
		query   = `{"regexp":"\\?.*$","value":""}`
		token   = `"request>uri":{"filter":"multi_regexp"`
		headers = `"request>headers":{"filter":"delete"}`
		ip      = `"request>client_ip":{"filter":"delete"}`
		ua      = `"key":"user_agent"`
	)
	t.Run("off", func(t *testing.T) {
		cfg, err := domain.Build(install, one(row("app.example.com", domain.Extras{})), nil, expand)
		must(t, err)
		has(t, string(cfg), `"logging"`, true)
		has(t, string(cfg), `"default"`, true)
		off := strings.ReplaceAll(string(cfg), `\u003e`, ">")
		has(t, off, token, true)
		has(t, off, `"access"`, false)
		has(t, off, `"include":["http.log.access"]`, false)
	})
	t.Run("defaults", func(t *testing.T) {
		cfg := build(func(*domain.Install) {})
		has(t, cfg, `"include":["http.log.access"]`, true)
		has(t, cfg, query, true)
		has(t, cfg, token, true)
		has(t, cfg, headers, true)
		has(t, cfg, ua, true)
		has(t, cfg, ip, false)
		has(t, cfg, `"logs":{}`, true)
	})
	t.Run("token mask", func(t *testing.T) {
		cfg := build(func(*domain.Install) {})
		has(t, cfg, `invites?`, true)
	})
	t.Run("query", func(t *testing.T) {
		cfg := build(func(in *domain.Install) { in.AccessQuery = true })
		has(t, cfg, query, false)
		has(t, cfg, token, true) // the token mask stays on
	})
	t.Run("headers", func(t *testing.T) {
		cfg := build(func(in *domain.Install) { in.AccessHeaders = true })
		has(t, cfg, headers, false)
		has(t, cfg, ua, false)
		has(t, cfg, `"request>headers>Hx-Current-Url":{"filter":"multi_regexp"`, true)
		has(t, build(func(*domain.Install) {}), `Hx-Current-Url`, false)
	})
	t.Run("no ip", func(t *testing.T) {
		has(t, build(func(in *domain.Install) { in.AccessIP = false }), ip, true)
	})
}

// IPv4Only binds the servers to 0.0.0.0; off, they listen on every address.
func TestBuildListensOnIPv4Only(t *testing.T) {
	for _, only := range []bool{false, true} {
		in := install
		in.IPv4Only = only
		cfg, err := domain.Build(in, one(row("app.example.com", domain.Extras{})), nil, expand)
		if err != nil {
			t.Fatal(err)
		}
		c := string(cfg)
		want, other := `":80"`, `"tcp4/0.0.0.0:80"`
		if only {
			want, other = other, want
		}
		if !strings.Contains(c, want) || strings.Contains(c, other) {
			t.Errorf("IPv4Only=%v: listen not %s: %s", only, want, c)
		}
		if got := strings.Contains(c, `"tcp4/0.0.0.0:443"`); got != only {
			t.Errorf("IPv4Only=%v: 0.0.0.0:443 present = %v", only, got)
		}
	}
}

// dev.env's private CA reaches every acme issuer; unset leaves them as they were.
func TestBuildPrivateACMECA(t *testing.T) {
	build := func(in domain.Install) string {
		cfg, err := domain.Build(in, one(row("app.example.com", domain.Extras{})), nil, expand)
		if err != nil {
			t.Fatal(err)
		}
		return string(cfg)
	}
	in := install
	in.ACMECA, in.ACMECARoot = "https://acme.stackr.test:14000/dir", "/run/stackr-admin/root.pem"
	got := build(in)
	for _, w := range []string{`"ca":"https://acme.stackr.test:14000/dir"`, `"trusted_roots_pem_files":["/run/stackr-admin/root.pem"]`} {
		if !strings.Contains(got, w) {
			t.Errorf("missing %s in %s", w, got)
		}
	}
	if got := build(install); strings.Contains(got, `"ca"`) || strings.Contains(got, "trusted_roots") {
		t.Errorf("default config carries a CA: %s", got)
	}
}

// A raw Caddy row cannot be guarded: through or allow on one leaves its tile
// out instead of serving open.
func TestGuardOnRawRowRefused(t *testing.T) {
	raw := row("app.example.com", domain.Extras{Through: "proxy"})
	raw.RawCaddy = `{"match":[{"host":["app.example.com"]}],"handle":[{"handler":"file_server"}]}`
	cfg, err := domain.Build(install, one(raw), nil, nil)
	if err == nil || !strings.Contains(err.Error(), "raw Caddy") || strings.Contains(string(cfg), "file_server") {
		t.Fatalf("err = %v, cfg = %s", err, cfg)
	}
}

// "through" reads the connecting address (remote_ip), never a forwarded one,
// and "visitors" the trusted visitor address (client_ip); the proxy chain is
// parsed strictly so a forged X-Forwarded-For cannot pass either.
func TestGuardMatchers(t *testing.T) {
	in := install
	in.TrustedProxies = []string{"192.168.1.100/32"}
	cfg, err := domain.Build(in, one(row("app.example.com", domain.Extras{Through: "proxy", Allow: []string{"203.0.113.7"}})), nil, nil)
	must(t, err)
	var c struct {
		Apps struct {
			HTTP struct {
				Servers map[string]struct {
					Strict int `json:"trusted_proxies_strict"`
					Routes []struct {
						Match []map[string]json.RawMessage `json:"match"`
					} `json:"routes"`
				} `json:"servers"`
			} `json:"http"`
		} `json:"apps"`
	}
	must(t, json.Unmarshal(cfg, &c))
	for name, srv := range c.Apps.HTTP.Servers {
		if srv.Strict != 1 {
			t.Errorf("%s: trusted_proxies_strict is off", name)
		}
		var got []string
		for _, r := range srv.Routes {
			for _, m := range r.Match {
				if n, ok := m["not"]; ok {
					got = append(got, string(n))
				}
			}
		}
		want := []string{
			`[{"remote_ip":{"ranges":["192.168.1.100/32"]}}]`,
			`[{"client_ip":{"ranges":["203.0.113.7/32"]}}]`,
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: guards %v, want %v", name, got, want)
		}
	}
	if strings.Contains(string(cfg), "forwarded") {
		t.Error("a forwarded matcher would trust a header the caller can set")
	}
}

// Through real Caddy: the test client (127.0.0.1) is the trusted proxy, and
// the address it forwards is judged against the list. A forged header cannot
// pass either guard: strict parsing takes the rightmost untrusted address of
// the chain, and "through" reads the connection, not the header.
func TestGuardsInRealCaddy(t *testing.T) {
	status := func(in domain.Install, e domain.Extras, xff string) int {
		hdr := map[string]string{}
		if xff != "" {
			hdr["X-Forwarded-For"] = xff
		}
		return proxyWith(t, in, e, nil, get("/", hdr)).reply.StatusCode
	}
	in := install
	in.TLSOff = true
	in.TrustedProxies = []string{"127.0.0.1/32"}
	vis := domain.Extras{Allow: []string{"203.0.113.7"}}
	for _, c := range []struct {
		name, xff string
		want      int
	}{
		{"listed visitor", "203.0.113.7", 200},
		{"unlisted visitor", "198.51.100.1", 403},
		{"forged left entry", "203.0.113.7, 198.51.100.1", 403},
	} {
		if got := status(in, vis, c.xff); got != c.want {
			t.Errorf("visitors, %s: %d, want %d", c.name, got, c.want)
		}
	}
	if got := status(in, domain.Extras{Through: "proxy"}, ""); got != 200 {
		t.Errorf("through proxy, via the trusted proxy: %d, want 200", got)
	}
	// The connection is 127.0.0.1, not trusted here; a header naming the
	// trusted proxy changes nothing.
	other := in
	other.TrustedProxies = []string{"10.9.9.9/32"}
	if got := status(other, domain.Extras{Through: "proxy"}, "10.9.9.9"); got != 403 {
		t.Errorf("through proxy, forged X-Forwarded-For: %d, want 403", got)
	}
	// sites_through=proxy is the default of a row that says nothing; direct opts out.
	other.SitesThrough = "proxy"
	if got := status(other, domain.Extras{}, ""); got != 403 {
		t.Errorf("server default proxy: %d, want 403", got)
	}
	if got := status(other, domain.Extras{Through: "direct"}, ""); got != 200 {
		t.Errorf("row direct: %d, want 200", got)
	}
}

func TestIngressCertificateScope(t *testing.T) {
	for _, tc := range []struct {
		node, host    string
		dns, automate bool
	}{
		{"worker", "app.example.com", false, false},
		{"worker", "*.example.com", true, false},
		{"controller", "app.example.com", true, true},
	} {
		in := install
		in.Managed = []string{"example.com"}
		in.ControllerID, in.DefaultIngress = "controller", tc.node
		cfg, err := domain.BuildNode(tc.node, in, one(row(tc.host, domain.Extras{})), nil, nil)
		must(t, err)
		s := string(cfg)
		if !strings.Contains(s, tc.host) || strings.Contains(s, `"dns":`) != tc.dns ||
			strings.Contains(s, `"automate":["*.example.com"]`) != tc.automate {
			t.Errorf("%s %s: unexpected certificate policy: %s", tc.node, tc.host, s)
		}
	}
}
