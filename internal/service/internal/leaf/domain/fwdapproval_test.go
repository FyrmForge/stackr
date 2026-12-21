package domain_test

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

const fwdURL = "https://auth.vulpe.dev/api/authz/forward-auth"

func ips(s ...string) []netip.Addr {
	var out []netip.Addr
	for _, a := range s {
		out = append(out, netip.MustParseAddr(a))
	}
	return out
}

// lookups counts resolver calls and answers from a table, which a test may
// edit between calls; a name missing from it does not resolve.
type lookups struct {
	n   int
	ans map[string][]string
}

func stubDNS(t *testing.T, ans map[string][]string) *lookups {
	t.Helper()
	l := &lookups{ans: ans}
	t.Cleanup(domain.SetLookupAddrs(func(_ context.Context, host string) []netip.Addr {
		l.n++
		return ips(l.ans[host]...)
	}))
	return l
}

func fwdTile(url string, tgt domain.FwdTarget) domain.TileRoute {
	d := row("a.vulpe.dev", domain.Extras{ForwardAuth: &domain.ForwardAuth{URL: url}})
	return domain.TileRoute{TileID: "t1", Upstreams: []string{"a-1"}, Domains: []store.Domain{d}, Fwd: map[string]domain.FwdTarget{url: tgt}}
}

// The build never resolves anything: it dials what the caller resolved.
func TestBuildMakesNoLookups(t *testing.T) {
	dns := stubDNS(t, map[string][]string{"auth.vulpe.dev": {"192.168.1.103"}})
	off := install
	off.TLSOff = true
	tiles := []domain.TileRoute{
		fwdTile(fwdURL, domain.FwdTarget{IP: netip.MustParseAddr("192.168.1.103")}),
		fwdTile("https://other.example.com/v", domain.FwdTarget{}),
		fwdTile("https://third.example.com/v", domain.FwdTarget{Err: domain.ErrFwdPR}),
	}
	tiles[1].TileID, tiles[2].TileID = "t2", "t3"
	raw, err := domain.Build(off, tiles, nil, expand)
	if err == nil {
		t.Error("a tile with a target error is no error without a hook")
	}
	if dns.n != 0 {
		t.Errorf("the build made %d lookups", dns.n)
	}
	got := strings.ReplaceAll(string(raw), ": ", ":")
	for _, w := range []string{`"192.168.1.103:443"`, `"server_name":"auth.vulpe.dev"`} {
		if !strings.Contains(got, w) {
			t.Errorf("approved build lacks %s", w)
		}
	}
}

// An approved IP is kept as it is: no lookup, whatever the name answers now.
func TestResolveFwdKeepsApproved(t *testing.T) {
	for name, ans := range map[string][]string{
		"dns down":         nil,
		"other private ip": {"192.168.1.104"},
		"public ip":        {"93.184.216.34"},
	} {
		dns := stubDNS(t, map[string][]string{"auth.vulpe.dev": ans})
		got := domain.ResolveFwd(ctx, fwdURL, nil, ips("192.168.1.103"))
		if got.Err != nil || got.IP != netip.MustParseAddr("192.168.1.103") || dns.n != 0 {
			t.Errorf("%s: target %+v, %d lookups", name, got, dns.n)
		}
	}
}

// Everything else leaves the route out; a private answer asks, never serves.
func TestResolveFwdRefusals(t *testing.T) {
	for _, c := range []struct {
		name     string
		url      string
		ans      []string
		approved []netip.Addr
		want     string // type of the error, "" = served
	}{
		{"unapproved private", fwdURL, []string{"192.168.1.103"}, nil, "approval"},
		{"approved loopback is ignored", fwdURL, []string{"192.168.1.103"}, ips("127.0.0.1"), "approval"},
		{"lookup fails", fwdURL, nil, nil, "lookup"},
		{"loopback", fwdURL, []string{"127.0.0.1"}, nil, "blocked"},
		{"metadata", fwdURL, []string{"169.254.169.254"}, nil, "blocked"},
		{"one bad answer among public", fwdURL, []string{"93.184.216.34", "127.0.0.1"}, nil, "blocked"},
		{"one private among public", fwdURL, []string{"93.184.216.34", "192.168.1.1"}, nil, "approval"},
		{"loopback literal", "http://127.0.0.1:2019/", nil, nil, "blocked"},
		{"grammar", "http://a b/", nil, nil, "grammar"},
		{"public", fwdURL, []string{"93.184.216.35", "93.184.216.34"}, nil, ""},
	} {
		stubDNS(t, map[string][]string{"auth.vulpe.dev": c.ans})
		got := domain.ResolveFwd(ctx, c.url, nil, c.approved)
		var ap *domain.FwdApprovalError
		var lk *domain.FwdLookupError
		var bl *domain.FwdBlockedError
		_, inv := errs.IsInvalid(got.Err)
		kind := ""
		switch {
		case got.Err == nil:
		case errors.As(got.Err, &ap):
			kind = "approval"
		case errors.As(got.Err, &lk):
			kind = "lookup"
		case errors.As(got.Err, &bl):
			kind = "blocked"
		case inv:
			kind = "grammar"
		default:
			kind = got.Err.Error()
		}
		if kind != c.want {
			t.Errorf("%s: %q (%v), want %q", c.name, kind, got.Err, c.want)
		}
		if c.want == "" && got.IP != netip.MustParseAddr("93.184.216.34") {
			t.Errorf("%s: dials %v, want the first sorted public answer", c.name, got.IP)
		}
		if c.want == "approval" && !strings.Contains(got.Err.Error(), "192.168.1.") {
			t.Errorf("%s: text %q names no address", c.name, got.Err)
		}
	}
	// A name of the org is dialled by name, no lookup.
	dns := stubDNS(t, nil)
	if got := domain.ResolveFwd(ctx, "http://stackr-auth-1:9091/", []string{"stackr-auth-1"}, nil); got != (domain.FwdTarget{}) || dns.n != 0 {
		t.Errorf("same-org: %+v, %d lookups", got, dns.n)
	}
}

// The rule the proxy lives by: a host in the config always comes with its
// forward auth, whatever the target says or lacks.
func TestRouteImpliesForwardAuth(t *testing.T) {
	off := install
	off.TLSOff = true
	for _, c := range []struct {
		name string
		tgt  *domain.FwdTarget // nil = no map entry
		want bool              // served
	}{
		{"public ip", &domain.FwdTarget{IP: netip.MustParseAddr("93.184.216.34")}, true},
		{"same-org name", &domain.FwdTarget{}, true},
		{"error", &domain.FwdTarget{Err: &domain.FwdLookupError{Host: "x"}}, false},
		{"pr", &domain.FwdTarget{Err: domain.ErrFwdPR}, false},
		{"missing entry", nil, false},
	} {
		tile := fwdTile(fwdURL, domain.FwdTarget{})
		if c.tgt == nil {
			tile.Fwd = nil
		} else {
			tile.Fwd[fwdURL] = *c.tgt
		}
		raw, err := domain.Build(off, []domain.TileRoute{tile}, nil, expand)
		// Served is the real route with its login; otherwise the host answers 503, never the app.
		got := answer(t, routesOf(t, raw, "http"), req{"a.vulpe.dev", "/", "GET"})
		if c.want && !strings.HasPrefix(got, "login>") || !c.want && got != "503" {
			t.Errorf("%s: answers %s, want served %v", c.name, got, c.want)
		}
		if (err == nil) == !c.want {
			t.Errorf("%s: err = %v", c.name, err)
		}
	}
}

func TestFwdHostGrammar(t *testing.T) {
	for _, c := range []struct {
		url, host, port string
		ok              bool
	}{
		{"https://Auth.Vulpe.dev/x", "auth.vulpe.dev", "443", true},
		{"http://auth.vulpe.dev/x", "auth.vulpe.dev", "80", true},
		{"http://auth:9091", "auth", "9091", true},
		{"http://stackr-auth-1:9091/", "stackr-auth-1", "9091", true},
		{"http://stackr_auth_1:9091/", "stackr_auth_1", "9091", true},
		{"http://10.0.0.5:8080/", "10.0.0.5", "8080", true},
		{"https://[2606:2800:220:1::1]:8443/v", "2606:2800:220:1::1", "8443", true},
		{"https://[fe80::1%25eth0]/", "", "", false},
		{"https://[fe80::1%eth0]/", "", "", false},
		{"https://[fe80::1 %25a, b]/", "", "", false},
		{"https://a.example.com, b.example.com/", "", "", false},
		{"https://a b.example.com/", "", "", false},
		{"https://a,b/", "", "", false},
		{"https://auth.example.com:0443/", "auth.example.com", "443", true}, // one approval for ":443" and ":0443"
		{"https://auth.example.com:0/", "", "", false},
		{"https://auth.example.com:65536/", "", "", false},
		{"https://auth.example.com:80a/", "", "", false},
		{"https://user:pw@auth.example.com/", "auth.example.com", "443", true}, // ignored, as before
		{"https://auth.example.com./", "auth.example.com.", "443", true},       // as before
		{"https://{env.X}.example.com/", "", "", false},
		{"https://auth.example.com/{file.x}", "", "", false},
		{"https://-bad.example.com/x", "", "", false},
		{"https://a..b/", "", "", false},
		{"ftp://auth.example.com/", "", "", false},
		{"auth.example.com/check", "", "", false},
		{"https:///check", "", "", false},
	} {
		host, port, err := domain.FwdHost(c.url)
		if c.ok != (err == nil) {
			t.Errorf("%q: err = %v", c.url, err)
			continue
		}
		if err != nil {
			if inv, ok := errs.IsInvalid(err); !ok || inv.Field != "proxy.forward_auth.url" {
				t.Errorf("%q: %v is no refusal of the URL field", c.url, err)
			}
			continue
		}
		if host != c.host || port != c.port {
			t.Errorf("%q: %s:%s, want %s:%s", c.url, host, port, c.host, c.port)
		}
	}
}

// A name with several addresses asks for one, and never again because of order.
func TestFwdAsk(t *testing.T) {
	dns := stubDNS(t, map[string][]string{"auth.vulpe.dev": {"192.168.1.103", "192.168.1.104"}})
	if got := domain.FwdAsk(ctx, fwdURL, nil, nil); got != "auth.vulpe.dev@192.168.1.103:443" || dns.n != 1 {
		t.Errorf("first ask %q after %d lookups", got, dns.n)
	}
	// The second address was approved: it is asked for again, not the first.
	if got := domain.FwdAsk(ctx, fwdURL, nil, ips("192.168.1.104")); got != "auth.vulpe.dev@192.168.1.104:443" {
		t.Errorf("approved second address: %q", got)
	}
	dns.ans["auth.vulpe.dev"] = []string{"192.168.1.104", "192.168.1.103"}
	if got := domain.FwdAsk(ctx, fwdURL, nil, ips("192.168.1.104")); got != "auth.vulpe.dev@192.168.1.104:443" {
		t.Errorf("order changed the ask: %q", got)
	}
	// The approved address left the answers: the new one is asked for.
	dns.ans["auth.vulpe.dev"] = []string{"192.168.1.200"}
	if got := domain.FwdAsk(ctx, fwdURL, nil, ips("192.168.1.104")); got != "auth.vulpe.dev@192.168.1.200:443" {
		t.Errorf("moved name: %q", got)
	}
	for name, c := range map[string]struct {
		url string
		ans []string
	}{
		"public":      {fwdURL, []string{"93.184.216.34"}},
		"loopback":    {fwdURL, []string{"127.0.0.1"}},
		"no answer":   {fwdURL, nil},
		"bad grammar": {"http://a b/", []string{"192.168.1.1"}},
	} {
		dns.ans["auth.vulpe.dev"] = c.ans
		if got := domain.FwdAsk(ctx, c.url, nil, nil); got != "" {
			t.Errorf("%s: asked %q", name, got)
		}
	}
	if got := domain.FwdAsk(ctx, "http://stackr-auth-1:9091/", []string{"stackr-auth-1"}, nil); got != "" {
		t.Errorf("same-org asked %q", got)
	}
	if got := domain.FwdAsk(ctx, "http://192.168.1.9:8080/", nil, nil); got != "192.168.1.9@192.168.1.9:8080" {
		t.Errorf("private literal: %q", got)
	}
}

// OnTile hears of every tile, good and bad; the bad ones are no build error and their rows answer 503.
func TestOnTileJudgesEveryTile(t *testing.T) {
	off := install
	off.TLSOff = true
	good := fwdTile("https://ok.example.com/v", domain.FwdTarget{IP: netip.MustParseAddr("93.184.216.34")})
	bad := fwdTile(fwdURL, domain.FwdTarget{Err: &domain.FwdApprovalError{Host: "auth.vulpe.dev", Addr: "192.168.1.103:443"}})
	bad.TileID, bad.Domains[0].Host = "t2", "bad.vulpe.dev"
	badJSON := domain.TileRoute{TileID: "t3", Domains: []store.Domain{{Host: "c.vulpe.dev", ProxyJSON: "{"}}}
	var seen []string
	var why []string
	off.OnTile = func(id string, err error) {
		seen = append(seen, id)
		if err != nil {
			why = append(why, domain.LeftOutWhy(err))
		}
	}
	raw, err := domain.Build(off, []domain.TileRoute{good, bad, badJSON}, nil, expand)
	if err != nil {
		t.Fatalf("a bad tile fails the build: %v", err)
	}
	if !slices.Equal(seen, []string{"t1", "t2", "t3"}) {
		t.Errorf("tiles judged = %v", seen)
	}
	if len(why) != 2 || why[0] != "forward auth to 192.168.1.103:443 (auth.vulpe.dev) needs a server admin's approval. A deploy asks for it." ||
		why[1] != "the proxy settings of c.vulpe.dev cannot be read" {
		t.Errorf("why = %q", why)
	}
	for _, s := range why {
		if strings.Contains(s, "unexpected end") || strings.Contains(s, "json") {
			t.Errorf("raw parser text in %q", s)
		}
	}
	rs := routesOf(t, raw, "http")
	for h, want := range map[string]string{"bad.vulpe.dev": "503", "c.vulpe.dev": "503", "a.vulpe.dev": "login>app:a-1:8080"} {
		if got := answer(t, rs, req{h, "/", "GET"}); got != want {
			t.Errorf("%s answers %s, want %s", h, got, want)
		}
	}
	// No hook: the build reports the bad tile.
	off.OnTile = nil
	if _, err := domain.Build(off, []domain.TileRoute{bad}, nil, expand); err == nil {
		t.Error("no error for a bad tile without a hook")
	}
}

func TestLeftOutWhy(t *testing.T) {
	for _, c := range []struct {
		err  error
		want string
	}{
		{domain.ErrFwdPR, domain.ErrFwdPR.Error()},
		{&domain.FwdLookupError{Host: "x.lan"}, "forward auth host x.lan does not resolve"},
		{errors.New("docker: boom"), "a domain of this tile cannot be served"},
	} {
		if got := domain.LeftOutWhy(c.err); got != c.want {
			t.Errorf("%v: %q, want %q", c.err, got, c.want)
		}
	}
}

// Saving a row whose forward auth URL did not change never looks the name up,
// so it works while DNS is down; a new URL is looked up once and judged.
func TestSaveResolvesOnlyChangedURL(t *testing.T) {
	dns := stubDNS(t, map[string][]string{"auth.vulpe.dev": {"192.168.1.103"}})
	l, _, web, _ := setup(t)
	spec := domain.Spec{Host: "g.vulpe.dev", Port: 80, Extras: domain.Extras{ForwardAuth: &domain.ForwardAuth{URL: fwdURL}}}
	d, err := l.Attach(ctx, web, spec, false, nil)
	if err != nil || dns.n != 1 {
		t.Fatalf("attach: err=%v lookups=%d", err, dns.n)
	}
	// DNS down: same URL, other settings, still saves.
	dns.ans["auth.vulpe.dev"], dns.n = nil, 0
	spec.Extras.MaxBodyMB = 5
	if d, err = l.Update(ctx, d, spec, false); err != nil || dns.n != 0 {
		t.Fatalf("unchanged URL: err=%v lookups=%d", err, dns.n)
	}
	// A new URL that does not resolve is refused on that field, with a sentence.
	spec.Extras.ForwardAuth = &domain.ForwardAuth{URL: "https://gone.vulpe.dev/v"}
	_, err = l.Update(ctx, d, spec, false)
	inv, ok := errs.IsInvalid(err)
	if !ok || inv.Field != "proxy.forward_auth.url" || !strings.Contains(inv.Msg, "gone.vulpe.dev") || dns.n != 1 {
		t.Fatalf("unresolvable URL: err=%v lookups=%d", err, dns.n)
	}
	// Loopback is refused, a private host is accepted.
	dns.ans["lo.vulpe.dev"] = []string{"127.0.0.1"}
	spec.Extras.ForwardAuth = &domain.ForwardAuth{URL: "https://lo.vulpe.dev/v"}
	if _, err = l.Update(ctx, d, spec, false); err == nil || !strings.Contains(err.Error(), "127.0.0.1") {
		t.Errorf("loopback accepted: %v", err)
	}
	dns.ans["lan.vulpe.dev"] = []string{"10.0.0.7"}
	spec.Extras.ForwardAuth = &domain.ForwardAuth{URL: "https://lan.vulpe.dev/v"}
	if _, err = l.Update(ctx, d, spec, false); err != nil {
		t.Errorf("private host refused: %v", err)
	}
	// The grammar is checked even when the URL did not change.
	spec.Extras.ForwardAuth = &domain.ForwardAuth{URL: "https://a b/"}
	if _, err = l.Update(ctx, d, spec, false); err == nil {
		t.Error("bad grammar saved")
	}
}

// Old data may hold two approved addresses for one host and port: the build
// dials the one the answer names, else the first; one lookup, and none at all
// with a single approval.
func TestResolveFwdSeveralApproved(t *testing.T) {
	two := ips("192.168.1.104", "192.168.1.103") // not in order on purpose
	for name, c := range map[string]struct {
		answer []string
		want   string
	}{
		"answer names the second": {[]string{"192.168.1.104"}, "192.168.1.104"},
		"answer names the first":  {[]string{"192.168.1.103"}, "192.168.1.103"},
		"dns down":                {nil, "192.168.1.103"},
		"a third address":         {[]string{"192.168.1.105"}, "192.168.1.103"},
	} {
		dns := stubDNS(t, map[string][]string{"auth.vulpe.dev": c.answer})
		got := domain.ResolveFwd(ctx, fwdURL, nil, two)
		if got.Err != nil || got.IP != netip.MustParseAddr(c.want) || dns.n != 1 {
			t.Errorf("%s: target %+v after %d lookups, want %s after 1", name, got, dns.n, c.want)
		}
	}
	dns := stubDNS(t, map[string][]string{"auth.vulpe.dev": {"192.168.1.104"}})
	if got := domain.ResolveFwd(ctx, fwdURL, nil, two[1:]); got.IP != netip.MustParseAddr("192.168.1.103") || dns.n != 0 {
		t.Errorf("one approval: %+v after %d lookups", got, dns.n)
	}
}

// A tile whose containers cannot be listed counts by the prefix of its
// replica names: "stackr-<slug>-<8 of the tile id>-" and exactly 6 hex after it.
func TestOrgHas(t *testing.T) {
	names := []string{"stackr-web-1a2b3c4d-abc123", "stackr-auth-9f8e7d6c-"}
	for host, want := range map[string]bool{
		"stackr-web-1a2b3c4d-abc123":       true,
		"stackr-auth-9f8e7d6c-0a1b2c":      true,
		"stackr-auth-9f8e7d6c-0a1b2c3":     false, // not 6 hex
		"stackr-auth-9f8e7d6c-0a1b2z":      false,
		"stackr-auth-9f8e7d6c-x-0a1b2c":    false,
		"stackr-auth-9f8e7d6c-":            false,
		"stackr-auth-aaaaaaaa-0a1b2c":      false, // another tile
		"stackr-web-1a2b3c4d-abc124":       false, // a listed name is exact
		"stackr-auth-9f8e7d6c-0a1b2c.evil": false,
	} {
		if got := domain.OrgHas(names, host); got != want {
			t.Errorf("OrgHas(%q) = %v", host, got)
		}
	}
}
