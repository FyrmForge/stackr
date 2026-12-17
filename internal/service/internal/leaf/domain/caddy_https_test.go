package domain_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// loginKind is one way a row asks before it answers.
type loginKind struct {
	name string
	want string // what the row answers when the guard or login applies
	row  func() store.Domain
	tile func(*domain.TileRoute)
	in   func(*domain.Install)
}

func httpOnly(d store.Domain) store.Domain { d.HTTPS, d.ForceHTTPS = false, false; return d }

func loginKinds(host, path string) []loginKind {
	fa := waitRow(host, path)
	fa.ID = ""
	basic := row(host, domain.Extras{BasicAuth: &domain.BasicAuth{User: "u", Password: "pw"}})
	basic.Path, basic.ForceHTTPS = path, false
	plain := okRow(host, path)
	allow := row(host, domain.Extras{Allow: []string{"10.0.0.0/8"}})
	allow.Path, allow.ForceHTTPS = path, false
	through := row(host, domain.Extras{Through: domain.ThroughProxy})
	through.Path, through.ForceHTTPS = path, false
	return []loginKind{
		{name: "forward auth", want: "login>" + app1, row: func() store.Domain { return fa }},
		{name: "basic auth", want: "login>" + app1, row: func() store.Domain { return basic }},
		{name: "tile protect", want: "login>" + app1, row: func() store.Domain { return plain },
			tile: func(t *domain.TileRoute) { t.Protect = &domain.BasicAuth{User: "u", Password: "pw"} }},
		{name: "allow list", want: "403", row: func() store.Domain { return allow }},
		{name: "through", want: "403", row: func() store.Domain { return through },
			in: func(in *domain.Install) { in.TrustedProxies = []string{"10.9.9.9"} }},
	}
}

// The beside cases: what else is on the host that must not answer /admin.
var besides = []struct {
	name   string
	build  func(admin domain.TileRoute) []domain.TileRoute
	routes []domain.Route
	custom string
	other  string // what / answers
	noProt bool   // the neighbour shares the admin's tile, so a tile-wide login would cover it too
}{
	{name: "sibling /", noProt: true, other: app1, build: func(a domain.TileRoute) []domain.TileRoute {
		a.Domains = append(a.Domains, okRow("h.example.com", ""))
		return []domain.TileRoute{a}
	}},
	{name: "wildcard of the same tile", noProt: true, other: app1, build: func(a domain.TileRoute) []domain.TileRoute {
		a.Domains = append(a.Domains, okRow("*.example.com", ""))
		return []domain.TileRoute{a}
	}},
	{name: "another tile", other: app2, build: func(a domain.TileRoute) []domain.TileRoute {
		return []domain.TileRoute{a, mkTile(cause{name: "ok"}, "t2", "app2", okRow("h.example.com", ""))}
	}},
	{name: "wildcard of another tile", other: app2, build: func(a domain.TileRoute) []domain.TileRoute {
		return []domain.TileRoute{a, mkTile(cause{name: "ok"}, "t2", "app2", okRow("*.example.com", ""))}
	}},
	{name: "external route", other: "app:10.0.0.1:80", routes: []domain.Route{{Host: "h.example.com", Mode: "http", Target: "10.0.0.1:80"}},
		build: func(a domain.TileRoute) []domain.TileRoute { return []domain.TileRoute{a} }},
	{name: "custom catch-all", other: "200", custom: `[{"handle":[{"handler":"static_response","status_code":200}]}]`,
		build: func(a domain.TileRoute) []domain.TileRoute { return []domain.TileRoute{a} }},
}

// An http-only /admin with a login (or a guard) asks for it on :443 as well,
// whatever else answers the host there.
func TestHTTPOnlyRowKeepsItsLoginOnHTTPS(t *testing.T) {
	for _, b := range besides {
		for i := range loginKinds("h.example.com", "/admin") {
			k := loginKinds("h.example.com", "/admin")[i]
			if b.noProt && k.name == "tile protect" {
				continue
			}
			t.Run(b.name+"/"+k.name, func(t *testing.T) {
				admin := mkTile(cause{name: "ok"}, "t1", "app1", httpOnly(k.row()))
				admin.Fwd[fwdURL] = domain.FwdTarget{IP: ip93}
				if k.tile != nil {
					k.tile(&admin)
				}
				in := install
				in.Custom = b.custom
				if k.in != nil {
					k.in(&in)
				}
				cfg, err := domain.Build(in, b.build(admin), b.routes, expand)
				must(t, err)
				for _, l := range []string{"http", "https"} {
					rs := routesOf(t, cfg, l)
					for _, p := range []string{"/admin", "/admin/x"} {
						if got := answer(t, rs, req{"h.example.com", p, "GET"}); got != k.want {
							t.Errorf("%s %s: %s, want %s", l, p, got, k.want)
						}
					}
					if got := answer(t, rs, req{"h.example.com", "/", "GET"}); (b.custom == "" || l == "https") && b.name != "wildcard of the same tile" && b.name != "wildcard of another tile" && !strings.HasPrefix(got, b.other) && !strings.Contains(got, "308") {
						t.Errorf("%s /: %s, want %s", l, got, b.other)
					}
				}
			})
		}
	}
}

// A raw row that is http-only is held on :443 (its JSON can match any host,
// so it never rides the secure server); :80 keeps the raw route.
func TestHTTPOnlyRawRowHeldOnHTTPS(t *testing.T) {
	raw := httpOnly(okRow("h.example.com", "/admin"))
	raw.RawCaddy = `{"handle":[{"handler":"static_response","status_code":200,"body":"raw"}]}`
	tl := mkTile(cause{name: "ok"}, "t1", "app1", raw, okRow("other.example.com", ""))
	cfg, err := domain.Build(install, []domain.TileRoute{tl}, nil, expand)
	must(t, err)
	if got := answer(t, routesOf(t, cfg, "http"), req{"h.example.com", "/admin", "GET"}); got != "200" {
		t.Errorf("http raw: %s", got)
	}
	rs := routesOf(t, cfg, "https")
	if got := answer(t, rs, req{"h.example.com", "/admin", "GET"}); got != "503" {
		t.Errorf("https raw: %s", got)
	}
	if got := answer(t, rs, req{"other.example.com", "/", "GET"}); got != app1 {
		t.Errorf("https other host: %s (a raw route with no matcher answered it)", got)
	}
	if strings.Contains(string(cfg[strings.Index(string(cfg), `"https"`):]), `"raw"`) {
		t.Error("the raw body rides the https server")
	}
}

// A redirect row that is http-only stays off :443: with a login saved on it
// the 301 would answer without asking, and carry the query.
func TestHTTPOnlyRedirectRowStaysOffHTTPS(t *testing.T) {
	r := httpOnly(row("h.example.com", domain.Extras{BasicAuth: &domain.BasicAuth{User: "u", Password: "pw"}}))
	r.Path, r.RedirectTo = "/old", "new.example.com"
	tl := mkTile(cause{name: "ok"}, "t1", "app1", r, okRow("h.example.com", ""))
	cfg, err := domain.Build(install, []domain.TileRoute{tl}, nil, expand)
	must(t, err)
	if got := answer(t, routesOf(t, cfg, "http"), req{"h.example.com", "/old", "GET"}); got != "301" {
		t.Errorf("http /old: %s", got)
	}
	if got := answer(t, routesOf(t, cfg, "https"), req{"h.example.com", "/old", "GET"}); got != app1 {
		t.Errorf("https /old: %s, want the sibling /", got)
	}
}

// An open http-only row on one host is not copied to :443, where it would
// beat the login of a wildcard row for the same path.
func TestOpenHTTPOnlyRowDoesNotBeatAWildcardLogin(t *testing.T) {
	admin := row("*.example.com", domain.Extras{BasicAuth: &domain.BasicAuth{User: "u", Password: "pw"}})
	admin.Path = "/admin"
	tiles := []domain.TileRoute{
		mkTile(cause{name: "ok"}, "t1", "app1", admin),
		mkTile(cause{name: "ok"}, "t2", "app2", httpOnly(okRow("wiki.example.com", ""))),
	}
	cfg, err := domain.Build(install, tiles, nil, expand)
	must(t, err)
	if got := answer(t, routesOf(t, cfg, "https"), req{"wiki.example.com", "/admin", "GET"}); got != "login>"+app1 {
		t.Errorf("https /admin: %s", got)
	}
	if got := answer(t, routesOf(t, cfg, "http"), req{"wiki.example.com", "/admin", "GET"}); got != app2 {
		t.Errorf("http /admin: %s (the http-only row answers on :80)", got)
	}
}

// An http-only row whose login is weaker than the one of the row it would
// sit before is not copied to :443 either.
func TestHTTPOnlyRowDoesNotShadowAStrongerLogin(t *testing.T) {
	strong := row("*.example.com", domain.Extras{ForwardAuth: &domain.ForwardAuth{URL: fwdURL}, Allow: []string{"100.64.0.0/10"}})
	strong.Path, strong.ForceHTTPS = "/admin", false
	weak := httpOnly(row("wiki.example.com", domain.Extras{BasicAuth: &domain.BasicAuth{User: "u", Password: "pw"}}))
	a := mkTile(cause{name: "ok"}, "t1", "app1", strong)
	a.Fwd[fwdURL] = domain.FwdTarget{IP: ip93}
	cfg, err := domain.Build(install, []domain.TileRoute{a, mkTile(cause{name: "ok"}, "t2", "app2", weak)}, nil, expand)
	must(t, err)
	if got := answer(t, routesOf(t, cfg, "https"), req{"wiki.example.com", "/admin", "GET"}); got != "login>"+app1 {
		t.Errorf("https /admin: %s, want the wildcard's login", got)
	}
	if got := answer(t, routesOf(t, cfg, "https"), req{"wiki.example.com", "/", "GET"}); got != "none" && got != "404" {
		t.Errorf("https /: %s", got)
	}
}

// A row limited to some methods that has a login answers 405 to the others
// (never a sibling /), on every listener it is on.
func TestMethodLimitedLoginRowRefusesOtherMethods(t *testing.T) {
	for _, only := range []bool{false, true} {
		for _, k := range loginKinds("h.example.com", "/admin") {
			if k.want != "login>"+app1 {
				continue
			}
			for _, l := range []string{"http", "https", "private"} {
				t.Run(k.name+"/"+l, func(t *testing.T) {
					d := k.row()
					if only && l != "private" {
						d = httpOnly(d)
					}
					e := d.ProxyJSON
					if e == "" || e == "{}" || e == "null" {
						e = "{}"
					}
					var m map[string]any
					must(t, json.Unmarshal([]byte(e), &m))
					m["methods"] = []string{"GET"}
					b, _ := json.Marshal(m)
					d.ProxyJSON = string(b)
					admin := mkTile(cause{name: "ok"}, "t1", "app1", d)
					admin.Fwd[fwdURL] = domain.FwdTarget{IP: ip93}
					if k.tile != nil {
						k.tile(&admin)
					}
					tiles := []domain.TileRoute{admin, mkTile(cause{name: "ok"}, "t2", "app2", okRow("h.example.com", ""))}
					cfg, _ := heldBuild(t, l, tiles)
					rs := routesOf(t, cfg, l)
					for r, want := range map[req]string{
						{"h.example.com", "/admin", "GET"}:          k.want,
						{"h.example.com", "/admin", "POST"}:         "405",
						{"h.example.com", "/admin/x", "PUT"}:        "405",
						{"h.example.com", "/", "POST"}:              app2,
						{"h.example.com", "/administrator", "POST"}: app2,
					} {
						if got := answer(t, rs, r); got != want {
							t.Errorf("%s %s: %s, want %s", r.method, r.path, got, want)
						}
					}
				})
			}
		}
	}
}

// managed is what Caddy would request certificates for on the 443 server: its
// host matchers (lower case) less skip_certificates.
func managed(t *testing.T, cfg []byte, server string) []string {
	t.Helper()
	var c struct {
		Apps struct {
			HTTP struct {
				Servers map[string]struct {
					Routes []struct {
						Match []struct {
							Host []string `json:"host"`
						} `json:"match"`
					} `json:"routes"`
					AutoHTTPS struct {
						Skip []string `json:"skip_certificates"`
					} `json:"automatic_https"`
				} `json:"servers"`
			} `json:"http"`
		} `json:"apps"`
	}
	must(t, json.Unmarshal(cfg, &c))
	s := c.Apps.HTTP.Servers[server]
	var out []string
	for _, r := range s.Routes {
		for _, m := range r.Match {
			for _, h := range m.Host {
				if h = strings.ToLower(h); !slices.Contains(s.AutoHTTPS.Skip, h) && !slices.Contains(out, h) {
					out = append(out, h)
				}
			}
		}
	}
	slices.Sort(out)
	return out
}

func tlsApp(t *testing.T, cfg []byte) string {
	t.Helper()
	var c struct {
		Apps struct {
			TLS json.RawMessage `json:"tls"`
		} `json:"apps"`
	}
	must(t, json.Unmarshal(cfg, &c))
	return string(c.Apps.TLS)
}

// An http-only row (served, held, raw, under a managed wildcard, in any
// case) adds no certificate: same policies, same automate list, same set of
// names Caddy would manage as without the row.
func TestHTTPOnlyRowAddsNoCertificate(t *testing.T) {
	good := cause{name: "ok"}
	base := func() domain.TileRoute { return mkTile(good, "t1", "app1", okRow("a.example.com", "")) }
	managedIn := install
	managedIn.Managed = []string{"example.com"}
	managedIn.Accounts = []domain.Account{{Host: "example.com", Email: "dns@example.com"}}
	raw := httpOnly(okRow("x.example.com", ""))
	raw.RawCaddy = `{"match":[{"host":["x.example.com"]}],"handle":[{"handler":"static_response"}]}`
	redir := httpOnly(okRow("r.example.com", ""))
	redir.RedirectTo = "a.example.com"
	for _, c := range []struct {
		name string
		in   domain.Install
		add  []store.Domain
		tile func(*domain.TileRoute)
	}{
		{"served", install, []store.Domain{httpOnly(okRow("x.example.com", ""))}, nil},
		{"served with a path", install, []store.Domain{httpOnly(okRow("x.example.com", "/admin"))}, nil},
		{"mixed case", install, []store.Domain{httpOnly(okRow("X.Example.COM", ""))}, nil},
		{"wildcard", install, []store.Domain{httpOnly(okRow("*.x.example.com", ""))}, nil},
		{"under a managed wildcard", managedIn, []store.Domain{httpOnly(okRow("x.example.com", ""))}, nil},
		{"raw", install, []store.Domain{raw}, nil},
		{"redirect", install, []store.Domain{redir}, nil},
		{"held", install, []store.Domain{httpOnly(waitRow("x.example.com", ""))}, nil},
		{"held https", install, []store.Domain{waitRow("x.example.com", "")}, nil},
		{"held under a managed wildcard", managedIn, []store.Domain{httpOnly(waitRow("x.example.com", ""))}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			without, _ := domain.Build(c.in, []domain.TileRoute{base()}, nil, expand)
			with := base()
			with.Fwd = mkTile(causes[0], "", "").Fwd
			with.Domains = append(with.Domains, c.add...)
			got, _ := domain.Build(c.in, []domain.TileRoute{with}, nil, expand)
			held := c.name == "held https"
			if !held {
				if a, b := tlsApp(t, without), tlsApp(t, got); a != b {
					t.Errorf("tls app changed:\n%s\n%s", a, b)
				}
			}
			a, b := managed(t, without, "https"), managed(t, got, "https")
			if !held && !slices.Equal(a, b) {
				t.Errorf("managed names changed: %v -> %v", a, b)
			}
			if held {
				// a held https host is managed (its certificate is the point), its dot form never
				for _, h := range b {
					if strings.HasSuffix(h, ".") {
						t.Errorf("dot form managed: %s", h)
					}
				}
			}
		})
	}
}

// A host another row serves with HTTPS on is never skipped.
func TestHTTPOnlyHostWithAnHTTPSRowStaysManaged(t *testing.T) {
	tl := mkTile(cause{name: "ok"}, "t1", "app1", okRow("h.example.com", ""), httpOnly(okRow("h.example.com", "/admin")))
	cfg, _ := domain.Build(install, []domain.TileRoute{tl}, nil, expand)
	if got := managed(t, cfg, "https"); !slices.Contains(got, "h.example.com") {
		t.Errorf("managed = %v", got)
	}
}

// The private server's held route has a dot form too: no certificate for it.
func TestPrivateHeldRouteDotFormNoCertificate(t *testing.T) {
	tl := mkTile(causes[0], "t1", "app1", waitRow("wiki.example.com", ""), okRow("b.example.com", ""))
	cfg, _ := heldBuild(t, "private", []domain.TileRoute{tl})
	got := managed(t, cfg, "private")
	if slices.Contains(got, "wiki.example.com.") || !slices.Contains(got, "wiki.example.com") {
		t.Errorf("private managed = %v", got)
	}
}
