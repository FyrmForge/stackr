package domain_test

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// req is one request as the evaluator sees it.
type req struct{ host, path, method string }

// answer walks routes in order, the way Caddy does, and says what answers
// req: "503", "403", "404", "abort", "app:<first dial>", "login>app:<dial>"
// (a route with an auth handler before its proxy), "308"; "none" when no
// route ends the request. It knows the matchers the builder emits.
func answer(t *testing.T, routes []json.RawMessage, r req) string {
	t.Helper()
	return resolve(t, routes, r).what
}

// result is what answers a request and the gates it passed on the way: the
// guards whose host and path matched but whose range let the visitor
// through, and the logins before the app.
type result struct {
	what  string
	gates []string
}

func (r result) app() bool { return strings.Contains(r.what, "app:") }
func (r result) deny() bool {
	switch r.what {
	case "403", "405", "503", "abort":
		return true
	}
	return false
}

func resolve(t *testing.T, routes []json.RawMessage, r req) result {
	t.Helper()
	ip := netip.MustParseAddr("100.64.0.1")
	var set func(m map[string]any) bool
	set = func(m map[string]any) bool {
		for k, v := range m {
			ok := false
			switch k {
			case "host":
				for _, p := range v.([]any) {
					p := strings.ToLower(p.(string))
					if p == strings.ToLower(r.host) {
						ok = true
					}
					if rest, w := strings.CutPrefix(p, "*."); w {
						if h, found := strings.CutSuffix(strings.ToLower(r.host), "."+rest); found && h != "" && !strings.Contains(h, ".") {
							ok = true
						}
					}
				}
			case "path":
				for _, p := range v.([]any) {
					ok = ok || caddyPathMatch(p.(string), r.path)
				}
			case "path_regexp":
				d, err := url.PathUnescape(r.path)
				if err != nil {
					d = r.path
				}
				ok = regexp.MustCompile(v.(map[string]any)["pattern"].(string)).MatchString(d)
			case "method":
				ok = slices.Contains(toStrings(v), r.method)
			case "remote_ip", "client_ip":
				for _, c := range toStrings(v.(map[string]any)["ranges"]) {
					p, err := netip.ParsePrefix(c)
					if err != nil {
						a, _ := netip.ParseAddr(c)
						p = netip.PrefixFrom(a, a.BitLen())
					}
					ok = ok || p.Contains(ip)
				}
			case "not":
				ok = true
				for _, s := range v.([]any) {
					if set(s.(map[string]any)) {
						ok = false
					}
				}
			default:
				t.Fatalf("evaluator does not know matcher %q", k)
			}
			if !ok {
				return false
			}
		}
		return true
	}
	var gates []string
	for _, raw := range routes {
		var rt map[string]any
		must(t, json.Unmarshal(raw, &rt))
		hs, _ := rt["handle"].([]any)
		if ms, has := rt["match"].([]any); has {
			hit := false
			for _, m := range ms {
				hit = hit || set(m.(map[string]any))
			}
			if !hit {
				// A guard this visitor passed: it matches but for its "not".
				for _, m := range ms {
					mm := m.(map[string]any)
					nots, isGuard := mm["not"].([]any)
					if !isGuard || len(hs) == 0 || hs[0].(map[string]any)["handler"] != "log_append" {
						continue
					}
					rest := map[string]any{}
					for k, v := range mm {
						if k != "not" {
							rest[k] = v
						}
					}
					if set(rest) {
						b, _ := json.Marshal(nots)
						gates = append(gates, hs[0].(map[string]any)["value"].(string)+":"+string(b))
					}
				}
				continue
			}
		}
		if len(hs) == 0 {
			continue
		}
		last := hs[len(hs)-1].(map[string]any)
		switch last["handler"] {
		case "static_response":
			if last["abort"] == true {
				return result{"abort", gates}
			}
			if c, ok := last["status_code"].(float64); ok {
				return result{fmt.Sprint(int(c)), gates}
			}
			return result{"200", gates}
		case "reverse_proxy":
			dial := last["upstreams"].([]any)[0].(map[string]any)["dial"].(string)
			for _, h := range hs[:len(hs)-1] {
				h := h.(map[string]any)
				switch h["handler"] {
				case "authentication":
					b, _ := json.Marshal(h["providers"])
					gates = append(gates, "basic:"+string(b))
				case "reverse_proxy":
					b, _ := json.Marshal([]any{h["upstreams"], h["rewrite"]})
					gates = append(gates, "fwd:"+string(b))
				}
			}
			if len(hs) > 1 {
				return result{"login>app:" + dial, gates}
			}
			return result{"app:" + dial, gates}
		}
	}
	return result{"none", gates}
}

func toStrings(v any) []string {
	var out []string
	for _, x := range v.([]any) {
		out = append(out, x.(string))
	}
	return out
}

func routesOf(t *testing.T, raw []byte, server string) []json.RawMessage {
	t.Helper()
	s, ok := parse(t, raw).Apps.HTTP.Servers[server]
	if !ok {
		t.Fatalf("no %s server", server)
	}
	return s.Routes
}

// heldID marks the row a cause makes fail.
const heldID = "held"

// cause makes the rows marked heldID fail in one way.
type cause struct {
	name string
	fwd  error // the tile's forward auth target error
	none bool  // the forward auth url is not resolved at all
	row  func(*store.Domain)
}

var causes = []cause{
	{name: "approval", fwd: &domain.FwdApprovalError{Host: "auth.vulpe.dev", Addr: "192.168.1.103:443"}},
	{name: "lookup", fwd: &domain.FwdLookupError{Host: "auth.vulpe.dev"}},
	{name: "blocked", fwd: &domain.FwdBlockedError{Host: "auth.vulpe.dev", Addr: "127.0.0.1"}},
	{name: "pr", fwd: &domain.FwdPRError{Host: "auth.vulpe.dev"}},
	{name: "unresolved", none: true},
	{name: "bad proxy json", row: func(d *store.Domain) { d.ProxyJSON = "{" }},
	{name: "bad raw caddy", row: func(d *store.Domain) { d.ProxyJSON, d.RawCaddy = "", "{not json" }},
	{name: "through on raw", row: func(d *store.Domain) {
		path := d.Path
		*d = row(d.Host, domain.Extras{Through: domain.ThroughProxy})
		d.Path, d.ID, d.RawCaddy = path, heldID, `{"match":[{"host":["x"]}],"handle":[{"handler":"file_server"}]}`
	}},
	{name: "allow on raw", row: func(d *store.Domain) {
		path := d.Path
		*d = row(d.Host, domain.Extras{Allow: []string{"10.0.0.0/8"}})
		d.Path, d.ID, d.RawCaddy = path, heldID, `{"match":[{"host":["x"]}],"handle":[{"handler":"file_server"}]}`
	}},
}

var ip93 = netip.MustParseAddr("93.184.216.34")

func okRow(host, path string) store.Domain {
	d := row(host, domain.Extras{})
	d.Path, d.ForceHTTPS = path, false
	return d
}

func waitRow(host, path string) store.Domain {
	d := row(host, domain.Extras{ForwardAuth: &domain.ForwardAuth{URL: fwdURL}})
	d.Path, d.ForceHTTPS, d.ID = path, false, heldID
	return d
}

// mkTile builds a tile whose upstream is up and applies c to its held rows.
func mkTile(c cause, id, up string, rows ...store.Domain) domain.TileRoute {
	t := domain.TileRoute{TileID: id, Upstreams: []string{up}, Fwd: map[string]domain.FwdTarget{}}
	if !c.none {
		t.Fwd[fwdURL] = domain.FwdTarget{IP: netip.MustParseAddr("93.184.216.34"), Err: c.fwd}
	}
	for _, d := range rows {
		if d.ID == heldID && c.row != nil {
			c.row(&d)
		}
		t.Domains = append(t.Domains, d)
	}
	return t
}

type heldCase struct {
	name  string
	tiles func(c cause) []domain.TileRoute
	asks  []req
	want  []string
	priv  bool // also run on the private listener (every exact host private)
}

const (
	app1 = "app:app1:8080"
	app2 = "app:app2:8080"
)

var heldCases = []heldCase{
	{
		name: "sibling host stays up",
		tiles: func(c cause) []domain.TileRoute {
			return []domain.TileRoute{mkTile(c, "t1", "app1", waitRow("a.example.com", ""), okRow("b.example.com", ""))}
		},
		asks: []req{{"a.example.com", "/", "GET"}, {"b.example.com", "/", "GET"}},
		want: []string{"503", app1},
		priv: true,
	},
	{
		name: "sibling path stays up and the held path never falls to /",
		tiles: func(c cause) []domain.TileRoute {
			return []domain.TileRoute{mkTile(c, "t1", "app1", okRow("h.example.com", ""), waitRow("h.example.com", "/admin"))}
		},
		asks: []req{
			{"h.example.com", "/", "GET"}, {"h.example.com", "/other", "GET"}, {"h.example.com", "/administrator", "GET"},
			{"h.example.com", "/admin", "GET"}, {"h.example.com", "/admin/x", "GET"}, {"h.example.com", "/admin/x/y", "POST"},
			{"h.example.com", "/admin;x=1", "GET"}, {"h.example.com", "/admin%5cx", "GET"}, {"h.example.com", "/;/admin", "GET"}, {"h.example.com", "/administrator;x", "GET"},
		},
		want: []string{app1, app1, app1, "503", "503", "503", "503", "503", "503", app1},
		priv: true,
	},
	{
		name: "a held row that limits methods holds every method",
		tiles: func(c cause) []domain.TileRoute {
			held := waitRow("h.example.com", "/admin")
			held.ProxyJSON = `{"forward_auth":{"url":"` + fwdURL + `"},"methods":["GET"]}`
			return []domain.TileRoute{mkTile(c, "t1", "app1", okRow("h.example.com", ""), held)}
		},
		asks: []req{{"h.example.com", "/admin", "GET"}, {"h.example.com", "/admin", "POST"}, {"h.example.com", "/admin/x", "DELETE"}},
		want: []string{"503", "503", "503"},
		priv: true,
	},
	{
		name: "a held exact host does not fall to a wildcard of its own tile",
		tiles: func(c cause) []domain.TileRoute {
			return []domain.TileRoute{mkTile(c, "t1", "app1", okRow("*.example.com", ""), waitRow("www.example.com", ""))}
		},
		asks: []req{{"www.example.com", "/", "GET"}, {"other.example.com", "/", "GET"}},
		want: []string{"503", app1},
	},
	{
		name: "a held exact host does not fall to another tile's wildcard",
		tiles: func(c cause) []domain.TileRoute {
			return []domain.TileRoute{
				mkTile(c, "t1", "app1", waitRow("www.example.com", "")),
				mkTile(c, "t2", "app2", okRow("*.example.com", "")),
			}
		},
		asks: []req{{"www.example.com", "/", "GET"}, {"other.example.com", "/", "GET"}},
		want: []string{"503", app2},
	},
	{
		name: "a held wildcard holds its names, an exact sibling stays up",
		tiles: func(c cause) []domain.TileRoute {
			return []domain.TileRoute{mkTile(c, "t1", "app1", waitRow("*.example.com", ""), okRow("a.example.com", ""))}
		},
		asks: []req{{"a.example.com", "/", "GET"}, {"b.example.com", "/", "GET"}},
		want: []string{app1, "503"},
	},
	{
		name: "another tile's / on the same host stays up",
		tiles: func(c cause) []domain.TileRoute {
			return []domain.TileRoute{
				mkTile(c, "t1", "app1", waitRow("h.example.com", "/admin")),
				mkTile(c, "t2", "app2", okRow("h.example.com", "")),
			}
		},
		asks: []req{{"h.example.com", "/admin", "GET"}, {"h.example.com", "/admin/x", "GET"}, {"h.example.com", "/", "GET"}},
		want: []string{"503", "503", app2},
		priv: true,
	},
}

func heldBuild(t *testing.T, listener string, tiles []domain.TileRoute) ([]byte, error) {
	t.Helper()
	in := install
	in.DefaultIngress = "ctl"
	if listener == "private" {
		in = privInstall()
		in.PrivateHosts, in.ClosedHosts = nil, nil
		for _, tl := range tiles {
			for _, d := range tl.Domains {
				if !strings.Contains(d.Host, "*") {
					in.PrivateHosts = append(in.PrivateHosts, d.Host)
					in.ClosedHosts = append(in.ClosedHosts, d.Host)
				}
			}
		}
	}
	all, err := domain.BuildAll(in, tiles, nil, expand)
	return all["ctl"], err
}

func TestHeldRowKeepsTheRest(t *testing.T) {
	for _, hc := range heldCases {
		for _, l := range []string{"http", "https", "private"} {
			if l == "private" && !hc.priv {
				continue
			}
			t.Run(hc.name+"/"+l, func(t *testing.T) {
				cfg, err := heldBuild(t, l, hc.tiles(causes[0]))
				if err == nil {
					t.Error("no error for a held row")
				}
				rs := routesOf(t, cfg, l)
				for i, r := range hc.asks {
					if got := answer(t, rs, r); got != hc.want[i] {
						t.Errorf("%s %s %s: %s, want %s", r.method, r.host, r.path, got, hc.want[i])
					}
				}
			})
		}
	}
}

// Every reason holds only its own address, on every listener.
func TestHeldRowEveryCause(t *testing.T) {
	for _, c := range causes {
		for _, l := range []string{"http", "https", "private"} {
			t.Run(c.name+"/"+l, func(t *testing.T) {
				tiles := []domain.TileRoute{mkTile(c, "t1", "app1",
					okRow("h.example.com", ""), waitRow("h.example.com", "/admin"), okRow("b.example.com", ""))}
				cfg, err := heldBuild(t, l, tiles)
				held := domain.HeldRows(err)
				if len(held) != 1 || held[0].Addr != "h.example.com/admin" || held[0].Why == "" || held[0].Err == nil {
					t.Fatalf("held rows = %+v (err %v)", held, err)
				}
				rs := routesOf(t, cfg, l)
				for r, want := range map[req]string{
					{"h.example.com", "/admin", "GET"}:   "503",
					{"h.example.com", "/admin/x", "PUT"}: "503",
					{"h.example.com", "/", "GET"}:        app1,
					{"b.example.com", "/", "GET"}:        app1,
				} {
					if got := answer(t, rs, r); got != want {
						t.Errorf("%s %s %s: %s, want %s", r.method, r.host, r.path, got, want)
					}
				}
				if strings.Contains(string(cfg), "auth.vulpe.dev") && !strings.Contains(string(cfg), "login") && c.fwd != nil {
					t.Error("the cause leaks into the config")
				}
			})
		}
	}
}

// A held row that is http-only still answers on :443, so a wildcard cannot.
func TestHeldHTTPOnlyRowOnHTTPS(t *testing.T) {
	c := causes[0]
	w := waitRow("www.example.com", "")
	w.HTTPS = false
	tiles := []domain.TileRoute{mkTile(c, "t1", "app1", okRow("*.example.com", ""), w)}
	cfg, _ := heldBuild(t, "http", tiles)
	for _, l := range []string{"http", "https"} {
		rs := routesOf(t, cfg, l)
		if got := answer(t, rs, req{"www.example.com", "/", "GET"}); got != "503" {
			t.Errorf("%s: %s", l, got)
		}
		if got := answer(t, rs, req{"x.example.com", "/", "GET"}); got != app1 {
			t.Errorf("%s sibling: %s", l, got)
		}
	}
}

// A held https row still gets a certificate, so the visitor sees the 503.
func TestHeldHTTPSRowGetsCertificate(t *testing.T) {
	tiles := []domain.TileRoute{mkTile(causes[0], "t1", "app1", waitRow("www.example.com", ""))}
	in := install
	in.Accounts = []domain.Account{{Host: "www.example.com", Email: "other@example.com"}}
	cfg, _ := domain.Build(in, tiles, nil, expand)
	if !strings.Contains(string(cfg), `"subjects":["www.example.com"]`) {
		t.Errorf("no certificate subject for the held host: %s", cfg)
	}
}

func TestHeldRowWithTLSOff(t *testing.T) {
	in := install
	in.TLSOff = true
	tiles := []domain.TileRoute{mkTile(causes[0], "t1", "app1", okRow("h.example.com", ""), waitRow("h.example.com", "/admin"))}
	cfg, err := domain.Build(in, tiles, nil, expand)
	if len(domain.HeldRows(err)) != 1 {
		t.Fatalf("err %v", err)
	}
	rs := routesOf(t, cfg, "http")
	if got := answer(t, rs, req{"h.example.com", "/admin/x", "GET"}); got != "503" {
		t.Errorf("/admin/x: %s", got)
	}
	if got := answer(t, rs, req{"h.example.com", "/", "GET"}); got != app1 {
		t.Errorf("/: %s", got)
	}
}

// The 503 says nothing of the cause, and the trailing dot form is held too.
func TestHeldRouteBodyAndDot(t *testing.T) {
	tiles := []domain.TileRoute{mkTile(causes[0], "t1", "app1", okRow("*.example.com", ""), waitRow("www.example.com", ""))}
	cfg, _ := heldBuild(t, "http", tiles)
	for _, l := range []string{"http", "https"} {
		rs := routesOf(t, cfg, l)
		if got := answer(t, rs, req{"www.example.com.", "/", "GET"}); got != "503" {
			t.Errorf("%s dot form: %s", l, got)
		}
		for _, r := range rs {
			s := string(r)
			if strings.Contains(s, "not available right now") && (strings.Contains(s, "192.168") || strings.Contains(s, "vulpe") || strings.Contains(s, "approval")) {
				t.Errorf("the held body leaks: %s", s)
			}
		}
	}
	if !strings.Contains(string(cfg), "This address is not available right now.") {
		t.Error("no held body")
	}
}

// Once the cause is gone the real route is back and nothing is held.
func TestHeldRowRecovers(t *testing.T) {
	good := cause{name: "ok"}
	tiles := []domain.TileRoute{mkTile(good, "t1", "app1", okRow("h.example.com", ""), waitRow("h.example.com", "/admin"))}
	cfg, err := heldBuild(t, "http", tiles)
	if err != nil || len(domain.HeldRows(err)) != 0 {
		t.Fatalf("err %v", err)
	}
	for _, l := range []string{"http", "https"} {
		if got := answer(t, routesOf(t, cfg, l), req{"h.example.com", "/admin", "GET"}); got != "login>app:app1:8080" {
			t.Errorf("%s: %s", l, got)
		}
	}
}

// A wildcard private host is reported and stays closed; the tile's other
// private rows stay up.
func TestPrivateWildcardRowDoesNotTakeTheTileDown(t *testing.T) {
	in := privInstall()
	in.PrivateHosts = []string{"wiki.example.com", "*.example.com"}
	tile := mkTile(causes[0], "t1", "app1", okRow("*.example.com", ""), okRow("wiki.example.com", ""))
	all, err := domain.BuildAll(in, []domain.TileRoute{tile}, nil, expand)
	held := domain.HeldRows(err)
	if len(held) != 1 || held[0].Addr != "*.example.com" {
		t.Fatalf("held %+v err %v", held, err)
	}
	rs := routesOf(t, all["ctl"], "private")
	if got := answer(t, rs, req{"wiki.example.com", "/", "GET"}); got != app1 {
		t.Errorf("wiki: %s", got)
	}
	if got := answer(t, rs, req{"other.example.com", "/", "GET"}); got == app1 {
		t.Errorf("the wildcard is served: %s", got)
	}
}

// OnTile hears each tile once, nil when every row built; the errors are no
// build error and the config keeps the good rows.
func TestHeldRowsThroughOnTile(t *testing.T) {
	in := install
	got := map[string]error{}
	in.OnTile = func(id string, err error) { got[id] = err }
	tiles := []domain.TileRoute{
		mkTile(causes[0], "t1", "app1", waitRow("a.example.com", ""), waitRow("a.example.com", "/x"), okRow("b.example.com", "")),
		mkTile(causes[0], "t2", "app2", okRow("c.example.com", "")),
	}
	cfg, err := domain.Build(in, tiles, nil, expand)
	if err != nil {
		t.Fatal(err)
	}
	if got["t2"] != nil || len(got) != 2 {
		t.Errorf("judged %v", got)
	}
	var addrs []string
	for _, h := range domain.HeldRows(got["t1"]) {
		addrs = append(addrs, h.Addr)
	}
	slices.Sort(addrs)
	if !slices.Equal(addrs, []string{"a.example.com", "a.example.com/x"}) {
		t.Errorf("held %v", addrs)
	}
	if answer(t, routesOf(t, cfg, "https"), req{"b.example.com", "/", "GET"}) != app1 {
		t.Error("b is down")
	}
}

// caddyPathMatch is Caddy's path matcher as the pinned version behaves
// (checked against the real server): without case, the request is cleaned, a pattern with no % is
// compared with the decoded request path and one with a % with the raw one, a
// single trailing * is a prefix, else the glob of path.Match.
func caddyPathMatch(pattern, raw string) bool {
	pat, target := strings.ToLower(pattern), strings.ToLower(raw)
	if !strings.Contains(pat, "%") {
		if d, err := url.PathUnescape(raw); err == nil {
			target = strings.ToLower(d)
		}
	}
	// the request is cleaned first (the real server answers //admin and
	// /a/../admin as /admin), the pattern never is
	if c := path.Clean(target); strings.HasSuffix(target, "/") && c != "/" {
		target = c + "/"
	} else {
		target = c
	}
	if strings.Count(pat, "*") == 1 && strings.HasSuffix(pat, "*") {
		return strings.HasPrefix(target, pat[:len(pat)-1])
	}
	ok, err := path.Match(pat, target)
	return err == nil && ok
}

// A raw Caddy row on an http-only host is held on :443 (it never rides the
// secure server): that hold has its ; and \ copies too, or /admin;x=1 would
// fall to the root row of the host there.
func TestRawRowHeldOnSecureHasItsSyntaxCopies(t *testing.T) {
	raw := okRow("h.example.com", "/admin")
	raw.ProxyJSON, raw.HTTPS = "", false
	raw.RawCaddy = `{"match":[{"host":["h.example.com"],"path":["/admin"]}],"handle":[{"handler":"static_response","body":"raw"}]}`
	top := okRow("h.example.com", "")
	top.HTTPS = true
	tiles := []domain.TileRoute{mkTile(cause{name: "ok"}, "t1", "app1", raw), mkTile(cause{name: "ok"}, "t2", "app2", top)}
	cfg, err := domain.Build(install, tiles, nil, expand)
	must(t, err)
	rs := routesOf(t, cfg, "https")
	for _, p := range []string{"/admin", "/admin;x=1", "/admin%5cx"} {
		if got := answer(t, rs, req{"h.example.com", p, "GET"}); got != "503" {
			t.Errorf("%s on :443 answers %s, want the hold", p, got)
		}
	}
	if got := answer(t, rs, req{"h.example.com", "/other", "GET"}); got != app2 {
		t.Errorf("/other: %s", got)
	}
}
