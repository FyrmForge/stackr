package service_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

var edge = []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("2001:db8::/32")}

// useProxy puts shop.acme.dev behind the fake proxy ingress.
func useProxy(t *testing.T) (*servicetest.Env, string) {
	t.Helper()
	env, tl, conn, _ := ingressRig(t)
	ctx := context.Background()
	env.DNS.SetTrusted(edge, nil)
	if _, err := env.Orch.SetDNSDomainTileIngress(ctx, nil, conn, "acme.dev", "proxy"); err != nil {
		t.Fatal(err)
	}
	if _, err := env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: "shop.acme.dev"}); err != nil {
		t.Fatal(err)
	}
	return env, conn
}

func proxyJSON(t *testing.T, env *servicetest.Env) string {
	t.Helper()
	cfgs, err := env.Orch.ProxyConfigsForTest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var sb strings.Builder
	for _, c := range cfgs {
		sb.Write(c)
	}
	return sb.String()
}

func front(t *testing.T, env *servicetest.Env) []string {
	t.Helper()
	ns, err := env.Store.Nodes.List(context.Background())
	if err != nil || len(ns) == 0 {
		t.Fatalf("nodes %v %v", ns, err)
	}
	return env.Orch.FrontForTest(context.Background(), ns[0])
}

// An address on a connector ingress makes its ranges trusted in the Caddy
// config and, IPv4 only, in the firewall front list.
func TestIngressRangesAreTrusted(t *testing.T) {
	t.Parallel()
	env, _ := useProxy(t)
	if j := proxyJSON(t, env); !strings.Contains(j, "192.0.2.0/24") || !strings.Contains(j, "2001:db8::/32") {
		t.Errorf("caddy config lacks the ranges: %s", j)
	}
	if f := front(t, env); !slices.Equal(f, []string{"192.0.2.0/24"}) {
		t.Errorf("front = %v, want the IPv4 range only", f)
	}
}

// With no address on a connector ingress the connector's ranges are not
// trusted, whatever it answers.
func TestNoIngressInUseTrustsNothingExtra(t *testing.T) {
	t.Parallel()
	env, tl, _, _ := ingressRig(t)
	env.DNS.SetTrusted(edge, nil)
	if _, err := env.Orch.AttachDomain(context.Background(), tl.ID, service.DomainSpec{Host: "shop.acme.dev"}); err != nil {
		t.Fatal(err)
	}
	if j := proxyJSON(t, env); strings.Contains(j, "192.0.2.0/24") || strings.Contains(j, "2001:db8::/32") {
		t.Errorf("caddy config trusts unused ranges: %s", j)
	}
	if f := front(t, env); len(f) != 0 {
		t.Errorf("front = %v, want none", f)
	}
}

// Ranges that come with an error are used, and the failure is a warning on
// the connection until a clean answer clears it.
func TestIngressRangesWithErrorWarn(t *testing.T) {
	t.Parallel()
	env, conn := useProxy(t)
	ctx := context.Background()
	key := "alert.conn." + conn + ".ranges"
	env.DNS.SetTrusted(edge[:1], errors.New("fetch failed"))
	env.Orch.TrustedWatchForTest(ctx)
	if !env.Orch.ProblemOpenForTest(ctx, key) {
		t.Error("a failed range fetch opened no warning")
	}
	if j := proxyJSON(t, env); !strings.Contains(j, "192.0.2.0/24") {
		t.Errorf("usable ranges dropped: %s", j)
	}
	env.DNS.SetTrusted(edge, nil)
	env.Orch.TrustedWatchForTest(ctx)
	if env.Orch.ProblemOpenForTest(ctx, key) {
		t.Error("a clean answer left the warning open")
	}
}

// A ranges warning goes when its connection's ingress is no longer in use;
// a domain fact warning next to it stays.
func TestRangesWarningSweptWhenUnused(t *testing.T) {
	t.Parallel()
	env, conn := useProxy(t)
	ctx := context.Background()
	rk, fk := "alert.conn."+conn+".ranges", "alert.conn."+conn+".acme.dev"
	env.DNS.SetTrusted(edge[:1], errors.New("fetch failed"))
	env.Orch.TrustedWatchForTest(ctx)
	env.Orch.OpenProblemForTest(ctx, fk)
	if !env.Orch.ProblemOpenForTest(ctx, rk) {
		t.Fatal("no ranges warning")
	}
	if _, err := env.Orch.SetDNSDomainTileIngress(ctx, nil, conn, "acme.dev", "direct"); err != nil {
		t.Fatal(err)
	}
	env.Orch.TrustedWatchForTest(ctx)
	if env.Orch.ProblemOpenForTest(ctx, rk) {
		t.Error("the ranges warning outlived its ingress")
	}
	if !env.Orch.ProblemOpenForTest(ctx, fk) {
		t.Error("the sweep removed a domain fact warning")
	}
}

// guardRanges reads, per host, the remote_ip ranges of the "through" guards
// in the config.
func guardRanges(t *testing.T, j string) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			if ms, ok := x["match"].([]any); ok {
				for _, m := range ms {
					mm, _ := m.(map[string]any)
					hs, _ := mm["host"].([]any)
					nots, _ := mm["not"].([]any)
					for _, n := range nots {
						ri, _ := n.(map[string]any)["remote_ip"].(map[string]any)
						rs, _ := ri["ranges"].([]any)
						for _, r := range rs {
							if h := hs[0].(string); !slices.Contains(out[h], r.(string)) {
								out[h] = append(out[h], r.(string))
							}
						}
					}
				}
			}
			for _, c := range x {
				walk(c)
			}
		case []any:
			for _, c := range x {
				walk(c)
			}
		}
	}
	for _, part := range strings.SplitAfter(j, "}\n") {
		var v any
		if json.Unmarshal([]byte(part), &v) == nil {
			walk(v)
		}
	}
	return out
}

// A connector's ranges open the through guard of the sites on its ingress
// only; a direct site keeps the admin list, and the server wide trusted list
// holds both.
func TestIngressRangesOnlyInTheirHostsGuard(t *testing.T) {
	t.Parallel()
	env, tl, conn, _ := ingressRig(t)
	ctx := context.Background()
	env.DNS.SetTrusted(edge, nil)
	if _, err := env.Orch.SetDNSDomainTileIngress(ctx, nil, conn, "acme.dev", "proxy"); err != nil {
		t.Fatal(err)
	}
	if err := env.Orch.SetSetting(ctx, "trusted_proxies", "203.0.113.5/32"); err != nil {
		t.Fatal(err)
	}
	through := service.DomainExtras{Through: "proxy"}
	if _, err := env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: "shop.acme.dev", Extras: through}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: "plain.acme.dev", TileIngress: "direct", Extras: through}); err != nil {
		t.Fatal(err)
	}
	j := proxyJSON(t, env)
	g := guardRanges(t, j)
	if want := []string{"203.0.113.5/32"}; !slices.Equal(g["plain.acme.dev"], want) {
		t.Errorf("direct site guard = %v, want %v", g["plain.acme.dev"], want)
	}
	for _, w := range []string{"203.0.113.5/32", "192.0.2.0/24", "2001:db8::/32"} {
		if !slices.Contains(g["shop.acme.dev"], w) {
			t.Errorf("ingress site guard %v lacks %s", g["shop.acme.dev"], w)
		}
	}
	if !strings.Contains(j, `"trusted_proxies"`) || !strings.Contains(j, "192.0.2.0/24") {
		t.Errorf("server wide trusted list lacks the ranges")
	}
}

// An ingress that needs a public address stays direct while the node's
// address is not one: no options on the record, no ranges trusted, and the
// view says why. A public address turns it on.
func TestNeedsPublicIngressStaysDirectOnPrivateAddress(t *testing.T) {
	t.Parallel()
	env, tl, _, _ := ingressRig(t)
	ctx := context.Background()
	env.DNS.OfferIngress(connectors.Ingress{Name: "edge", Label: "Edge", NeedsPublicIP: true, MaxDepth: 1}, map[string]string{"proxied": "true"})
	env.DNS.SetTrusted(edge, nil)
	setIP(t, env, "10.0.0.5")
	d, err := env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: "shop.acme.dev", TileIngress: "edge"})
	if err != nil {
		t.Fatal(err)
	}
	env.Orch.WaitDNS()
	if got := env.DNS.OptionsOf("acme.dev", "shop", "A", "10.0.0.5"); len(got) != 0 {
		t.Errorf("record options = %v, want none", got)
	}
	if v := viewOf(t, env, tl, d); v.Picked != "direct" || v.Why != "Needs a public address." {
		t.Errorf("view = %+v", v)
	}
	if j := proxyJSON(t, env); strings.Contains(j, "192.0.2.0/24") {
		t.Errorf("ranges trusted for a direct address: %s", j)
	}
	setIP(t, env, "198.51.100.1")
	if _, err := env.Orch.SetDomainTileIngress(ctx, d.ID, "edge"); err != nil {
		t.Fatal(err)
	}
	env.Orch.WaitDNS()
	if v := viewOf(t, env, tl, d); v.Picked != "edge" {
		t.Errorf("view = %+v", v)
	}
	if j := proxyJSON(t, env); !strings.Contains(j, "192.0.2.0/24") {
		t.Errorf("ranges missing for a proxied address: %s", j)
	}
}

// A connection whose ingress use cannot be read does not stop the proxy
// push: the config is built from the trusted proxies setting only, so a site
// locked to the connector ingress refuses visitors instead of opening up.
func TestIngressesInUseFailureKeepsPushing(t *testing.T) {
	t.Parallel()
	env, tl, conn, _ := ingressRig(t)
	ctx := context.Background()
	env.DNS.SetTrusted(edge, nil)
	if _, err := env.Orch.SetDNSDomainTileIngress(ctx, nil, conn, "acme.dev", "proxy"); err != nil {
		t.Fatal(err)
	}
	if err := env.Orch.SetSetting(ctx, "trusted_proxies", "203.0.113.5/32"); err != nil {
		t.Fatal(err)
	}
	if _, err := env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: "shop.acme.dev", Extras: service.DomainExtras{Through: "proxy"}}); err != nil {
		t.Fatal(err)
	}
	env.Orch.FailIngressesInUseForTest(errors.New("settings unreadable"))
	j := proxyJSON(t, env)
	if strings.Contains(j, "192.0.2.0/24") {
		t.Errorf("ranges used although the read failed: %s", j)
	}
	if g := guardRanges(t, j)["shop.acme.dev"]; !slices.Equal(g, []string{"203.0.113.5/32"}) {
		t.Errorf("guard = %v, want the admin setting only", g)
	}
}

// A failed proxy build does not count as seen: the daily watch still finds
// the list changed and pushes.
func TestFailedBuildLeavesTrustedUnseen(t *testing.T) {
	t.Parallel()
	env, _ := useProxy(t)
	proxyJSON(t, env)
	seen := env.Orch.TrustedSeenForTest()
	if !strings.Contains(seen, "192.0.2.0/24") {
		t.Fatalf("seen = %q", seen)
	}
	env.DNS.SetTrusted(edge[:1], nil)
	env.Orch.FailProxyBuildForTest(errors.New("build failed"))
	if _, err := env.Orch.ProxyConfigsForTest(context.Background()); err == nil {
		t.Fatal("build did not fail")
	}
	if got := env.Orch.TrustedSeenForTest(); got != seen {
		t.Errorf("seen after a failed build = %q, want %q", got, seen)
	}
	env.Orch.FailProxyBuildForTest(nil)
	proxyJSON(t, env)
	if got := env.Orch.TrustedSeenForTest(); got == seen || strings.Contains(got, "2001:db8::/32") {
		t.Errorf("seen after a good build = %q", got)
	}
}

// The ranges of a kind an org installed go into its hosts' guard and nowhere
// server wide: not the trusted proxies, not the firewall front list. A server
// level install's ranges go where a built in kind's do.
func TestOrgKindRangesStayInHostGuard(t *testing.T) {
	t.Parallel()
	for scope, wide := range map[connectors.Scope]bool{connectors.OrgScope: false, connectors.ServerScope: true} {
		env, tl, conn, _ := ingressRig(t)
		ctx := context.Background()
		env.DNS.SetTrusted(edge, nil)
		if _, err := env.Orch.SetDNSDomainTileIngress(ctx, nil, conn, "acme.dev", "proxy"); err != nil {
			t.Fatal(err)
		}
		if _, err := env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: "shop.acme.dev", Extras: service.DomainExtras{Through: "proxy"}}); err != nil {
			t.Fatal(err)
		}
		if err := env.Orch.RekindForTest(ctx, conn, "x-ranges", scope); err != nil {
			t.Fatal(err)
		}
		j := proxyJSON(t, env)
		if !slices.Contains(guardRanges(t, j)["shop.acme.dev"], "192.0.2.0/24") {
			t.Errorf("%s: the host guard lacks the range", scope)
		}
		if got := strings.Contains(j, `"trusted_proxies":`) && strings.Contains(trustedBlock(j), "192.0.2.0/24"); got != wide {
			t.Errorf("%s: server wide trusted proxies hold the range = %v, want %v", scope, got, wide)
		}
		if f := front(t, env); wide != slices.Contains(f, "192.0.2.0/24") {
			t.Errorf("%s: front = %v", scope, f)
		}
	}
}

// trustedBlock is the rendered ranges list of every server wide trusted_proxies.
func trustedBlock(j string) string {
	var out strings.Builder
	for rest := j; ; {
		i := strings.Index(rest, `"trusted_proxies":`)
		if i < 0 {
			return out.String()
		}
		rest = rest[i:]
		out.WriteString(rest[:strings.Index(rest, "]")+1])
		rest = rest[1:]
	}
}

// brokenZone adds a managed zone whose connection's kind is not loaded (an
// install whose manifest no longer parses), with a host in it.
func brokenZone(t *testing.T, env *servicetest.Env, tl servicetest.Tile) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	if err := env.Store.Connectors.Create(ctx, store.Connector{
		ID: "c-gone", Kind: "x-gone", Name: "Gone", Host: "x", Settings: "{}", Capabilities: store.StringList{"dns"}, ShareAll: true, CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := env.Store.DNSDomains.Create(ctx, store.DNSDomain{
		ID: "z-gone", ConnectorID: "c-gone", Name: "gone.dev", ShareAll: true, CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
}

// One connection whose kind is not loaded never blocks a proxy build: the
// other hosts keep their ranges and the server wide list keeps its own.
func TestProxyBuildSurvivesAConnectionWithNoKind(t *testing.T) {
	t.Parallel()
	env, tl, conn, _ := ingressRig(t)
	ctx := context.Background()
	env.DNS.SetTrusted(edge, nil)
	if _, err := env.Orch.SetDNSDomainTileIngress(ctx, nil, conn, "acme.dev", "proxy"); err != nil {
		t.Fatal(err)
	}
	through := service.DomainExtras{Through: "proxy"}
	if _, err := env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: "shop.acme.dev", Extras: through}); err != nil {
		t.Fatal(err)
	}
	gone := env.Domain(t, tl.ID, "shop.gone.dev")
	d, err := env.Store.Domains.Get(ctx, gone)
	if err != nil {
		t.Fatal(err)
	}
	d.ProxyJSON = `{"through":"proxy"}` // locked to the proxy, like the healthy host
	if err := env.Store.Domains.Update(ctx, d); err != nil {
		t.Fatal(err)
	}
	brokenZone(t, env, tl)
	j := proxyJSON(t, env)
	g := guardRanges(t, j)
	if !slices.Contains(g["shop.acme.dev"], "192.0.2.0/24") {
		t.Errorf("a healthy host lost its ranges: %v", g)
	}
	if slices.Contains(g["shop.gone.dev"], "192.0.2.0/24") {
		t.Errorf("the host of the broken connection got the connector's ranges: %v", g)
	}
	if !strings.Contains(j, `"value":"through"},{"handler":"static_response","status_code":403}],"match":[{"host":["shop.gone.dev","shop.gone.dev."]}]`) {
		t.Errorf("the locked host of the broken connection is not closed")
	}
	if !strings.Contains(j, "192.0.2.0/24") {
		t.Errorf("the server wide list lost the healthy ranges")
	}
}

// A DNS sync with one zone on a connection whose kind is not loaded keeps
// that zone as it is, says so for that zone only, and still applies the
// other zone.
func TestDNSSyncSurvivesAConnectionWithNoKind(t *testing.T) {
	t.Parallel()
	env, tl, _, _ := ingressRig(t)
	ctx := context.Background()
	if _, err := env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: "shop.acme.dev"}); err != nil {
		t.Fatal(err)
	}
	env.Orch.WaitDNS()
	gone := env.Domain(t, tl.ID, "shop.gone.dev")
	brokenZone(t, env, tl)
	// the broken zone already has a record of stackr's to move: its sync has work to fail on
	zoneID := "z-gone"
	if err := env.Store.DNSRecords.Create(ctx, store.DNSRecord{
		ID: "r-gone", DNSDomainID: &zoneID, Zone: "gone.dev", Name: "shop", Type: "A", Value: "198.51.100.9", TTL: 300,
		DomainID: &gone, Kind: store.RecordApp, CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	setIP(t, env, "198.51.100.2")
	err := env.Orch.SyncProxy(ctx)
	env.Orch.WaitDNS()
	if rows, _ := env.Store.DNSRecords.List(ctx); !slices.ContainsFunc(rows, func(r store.DNSRecord) bool { return r.ID == "r-gone" && r.Value == "198.51.100.9" }) {
		t.Errorf("the broken zone's record row was changed without its provider: %+v", rows)
	}
	if z := env.DNS.Zone("acme.dev"); !has(z, "shop", "A", "198.51.100.2") {
		t.Fatalf("the healthy zone was not applied: %v (sync err %v)", z, err)
	}
	if z := env.DNS.Zone("gone.dev"); len(z) != 0 {
		t.Errorf("the broken zone was written: %v", z)
	}
	if msg := env.Orch.DNSSyncError(); !strings.Contains(msg, "gone.dev") || strings.Contains(msg, "acme.dev") {
		t.Errorf("sync error %q should name only gone.dev", msg)
	}
}

// An org level connector's ranges are not trusted server wide, so they are no
// reason to refuse or strip anyone elsewhere: no ingress guard and no header
// dropping on the panel or on another org's hosts. A server level install's
// ranges are, and do guard them.
func TestOrgKindRangesGuardNoOtherHost(t *testing.T) {
	t.Parallel()
	for scope, wide := range map[connectors.Scope]bool{connectors.OrgScope: false, connectors.ServerScope: true} {
		env, tl, conn, _ := ingressRig(t)
		ctx := context.Background()
		env.DNS.SetTrusted(edge, nil)
		if _, err := env.Orch.SetDNSDomainTileIngress(ctx, nil, conn, "acme.dev", "proxy"); err != nil {
			t.Fatal(err)
		}
		if _, err := env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: "shop.acme.dev"}); err != nil {
			t.Fatal(err)
		}
		if err := env.Orch.SetSetting(ctx, "panel_domain", "panel.example.org"); err != nil {
			t.Fatal(err)
		}
		tg := env.Tile(t, env.Org(t, "globex"))
		if _, err := env.Orch.AttachDomain(ctx, tg.ID, service.DomainSpec{Host: "intra.globex.dev", Extras: service.DomainExtras{Allow: []string{"203.0.113.77"}}}); err != nil {
			t.Fatal(err)
		}
		if _, err := env.Orch.AttachDomain(ctx, tg.ID, service.DomainSpec{Host: "open.globex.dev"}); err != nil {
			t.Fatal(err)
		}
		if _, err := env.Orch.CreateExternalRoute(ctx, service.ExternalRouteSpec{Host: "ext.globex.dev", Mode: "http", Target: "192.0.2.50:8080"}); err != nil {
			t.Fatal(err)
		}
		if err := env.Orch.RekindForTest(ctx, conn, "x-ranges", scope); err != nil {
			t.Fatal(err)
		}
		j := proxyJSON(t, env)
		// the gate that drops forwarded headers and judges the connecting address
		if got := strings.Contains(j, `"X-Real-IP"`) || strings.Contains(j, `{http.request.remote.host}`); got != wide {
			t.Errorf("%s: ingress gate present = %v, want %v", scope, got, wide)
		}
		if got := guardRanges(t, j); !wide && (len(got["panel.example.org"]) > 0 || len(got["intra.globex.dev"]) > 0 || len(got["open.globex.dev"]) > 0 || len(got["ext.globex.dev"]) > 0) {
			t.Errorf("%s: guards on other hosts: %v", scope, got)
		}
	}
}

// Under sites_through proxy the server lock is the admin's list: the ranges
// of a connector's ingress, of any kind, are not added to an address's
// through guard.
func TestSitesThroughProxyIgnoresEveryKindsRanges(t *testing.T) {
	t.Parallel()
	for _, scope := range []connectors.Scope{connectors.OrgScope, connectors.ServerScope} {
		env, tl, conn, _ := ingressRig(t)
		ctx := context.Background()
		env.DNS.SetTrusted(edge, nil)
		if _, err := env.Orch.SetDNSDomainTileIngress(ctx, nil, conn, "acme.dev", "proxy"); err != nil {
			t.Fatal(err)
		}
		if err := env.Orch.SetSetting(ctx, "trusted_proxies", "203.0.113.5/32"); err != nil {
			t.Fatal(err)
		}
		if err := env.Orch.SetSetting(ctx, "sites_through", "proxy"); err != nil {
			t.Fatal(err)
		}
		if _, err := env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: "shop.acme.dev"}); err != nil {
			t.Fatal(err)
		}
		if err := env.Orch.RekindForTest(ctx, conn, "x-ranges", scope); err != nil {
			t.Fatal(err)
		}
		if g := guardRanges(t, proxyJSON(t, env))["shop.acme.dev"]; slices.Contains(g, "192.0.2.0/24") {
			t.Errorf("%s: the through guard holds the connector range: %v", scope, g)
		}
	}
}

// Distinct connections are asked at the same moment: one stalled connector
// costs one limit, never one per connection.
func TestIngressRangesAskDistinctConnectionsTogether(t *testing.T) {
	env, tl, conn, _ := ingressRig(t)
	ctx := context.Background()
	other, err := env.Orch.AddConnector(ctx, service.ConnectorAdd{OrgID: nil, Kind: "namecheap", Values: map[string]string{"user": "jo2", "key": sentinelKey, "client_ip": "203.0.113.7"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.Orch.ManageDNSDomain(ctx, nil, other.Connector.ID, "shop.io", nil); err != nil {
		t.Fatal(err)
	}
	env.DNS.SetTrusted(edge, nil)
	for c, z := range map[string]string{conn: "acme.dev", other.Connector.ID: "shop.io"} {
		if _, err := env.Orch.SetDNSDomainTileIngress(ctx, nil, c, z, "proxy"); err != nil {
			t.Fatal(err)
		}
		if _, err := env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: "www." + z}); err != nil {
			t.Fatal(err)
		}
	}
	var mu sync.Mutex
	in, most := 0, 0
	env.DNS.SetTrustedHook(func() {
		mu.Lock()
		in++
		most = max(most, in)
		mu.Unlock()
		time.Sleep(200 * time.Millisecond)
		mu.Lock()
		in--
		mu.Unlock()
	})
	if _, err := env.Orch.ProxyConfigsForTest(ctx); err != nil {
		t.Fatal(err)
	}
	if most < 2 {
		t.Errorf("at most %d Trusted calls at once, want the two connections together", most)
	}
}
