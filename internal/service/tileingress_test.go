package service_test

import (
	"context"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tileingress"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

var proxied = map[string]string{"proxied": "true"}

// ingressRig is recordsRig with a provider that offers "proxy" (one label
// below the zone), and the id of the connector that manages acme.dev.
func ingressRig(t *testing.T, opts ...service.Option) (*servicetest.Env, servicetest.Tile, string, string) {
	t.Helper()
	env, acme, _, tl := recordsRig(t, opts...)
	env.DNS.OfferIngress(connectors.Ingress{Name: "proxy", Label: "Fake proxy", Hint: "Hidden behind the proxy.", MaxDepth: 1}, proxied)
	cs, err := env.Orch.DNSConnectors(context.Background(), nil)
	if err != nil || len(cs) != 1 {
		t.Fatalf("connectors %v %v", cs, err)
	}
	return env, tl, cs[0].ID, acme
}

func viewOf(t *testing.T, env *servicetest.Env, tl servicetest.Tile, d service.Domain) service.TileIngressView {
	t.Helper()
	vs, err := env.Orch.TileIngressOf(context.Background(), tl.Env, []service.Domain{d})
	if err != nil {
		t.Fatal(err)
	}
	return vs[d.ID]
}

// The managed domain's default applies to an address that names none, and
// its record carries the ingress's options.
func TestTileIngressDefaultApplies(t *testing.T) {
	t.Parallel()
	env, tl, conn, _ := ingressRig(t)
	ctx := context.Background()
	if _, err := env.Orch.SetDNSDomainTileIngress(ctx, nil, conn, "acme.dev", "proxy"); err != nil {
		t.Fatal(err)
	}
	d, err := env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: "shop.acme.dev"})
	if err != nil {
		t.Fatal(err)
	}
	env.Orch.WaitDNS()
	if got := env.DNS.OptionsOf("acme.dev", "shop", "A", "198.51.100.1"); got["proxied"] != "true" {
		t.Errorf("record options = %v, want proxied", got)
	}
	v := viewOf(t, env, tl, d)
	if v.Set != "" || v.Picked != "proxy" || v.Label != "Fake proxy" || v.Why != "From acme.dev." || v.Connector == "" || v.ConnectorID != conn {
		t.Errorf("view = %+v", v)
	}
	// Tailscale shows disabled: the built-in connector list offers it
	if len(v.Choices) != 3 || v.Choices[0].Name != tileingress.Direct || v.Choices[1].Hint == "" || !v.Choices[2].Disabled {
		t.Errorf("choices = %+v, want direct, proxy and tailscale off", v.Choices)
	}
	rows, _ := env.Store.DNSRecords.List(ctx)
	if len(rows) != 1 || rows[0].Options["proxied"] != "true" {
		t.Errorf("rows = %+v, want the options kept", rows)
	}
}

// An address that names an ingress beats the domain's default, and naming
// the default back goes through the same path.
func TestTileIngressDomainDefaultDirectStoresEmpty(t *testing.T) {
	t.Parallel()
	env, _, conn, _ := ingressRig(t)
	ctx := context.Background()
	if d, err := env.Orch.SetDNSDomainTileIngress(ctx, nil, conn, "acme.dev", "proxy"); err != nil || d.TileIngress != "proxy" {
		t.Fatalf("set = %+v %v", d, err)
	}
	if d, err := env.Orch.SetDNSDomainTileIngress(ctx, nil, conn, "acme.dev", "direct"); err != nil || d.TileIngress != "" {
		t.Fatalf("direct = %+v %v", d, err)
	}
	ds, err := env.Orch.DNSDomains(ctx, nil, conn)
	if err != nil || len(ds) == 0 || ds[0].TileIngress != "" {
		t.Errorf("stored = %+v %v", ds, err)
	}
}

func TestTileIngressExplicitWins(t *testing.T) {
	t.Parallel()
	env, tl, conn, _ := ingressRig(t)
	ctx := context.Background()
	if _, err := env.Orch.SetDNSDomainTileIngress(ctx, nil, conn, "acme.dev", "proxy"); err != nil {
		t.Fatal(err)
	}
	d, err := env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: "shop.acme.dev"})
	if err != nil {
		t.Fatal(err)
	}
	d, err = env.Orch.SetDomainTileIngress(ctx, d.ID, "direct")
	if err != nil {
		t.Fatal(err)
	}
	env.Orch.WaitDNS()
	if got := env.DNS.OptionsOf("acme.dev", "shop", "A", "198.51.100.1"); len(got) != 0 {
		t.Errorf("record options = %v, want none", got)
	}
	if v := viewOf(t, env, tl, d); v.Set != "direct" || v.Picked != "direct" || v.Why != "" || v.ConnectorID != "" {
		t.Errorf("view = %+v", v)
	}
	if rows, _ := env.Store.DNSRecords.List(ctx); len(rows) != 1 || len(rows[0].Options) != 0 {
		t.Errorf("rows = %+v, want no options", rows)
	}
	d, err = env.Orch.SetDomainTileIngress(ctx, d.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	env.Orch.WaitDNS()
	if got := env.DNS.OptionsOf("acme.dev", "shop", "A", "198.51.100.1"); got["proxied"] != "true" {
		t.Errorf("record options = %v, want the default back", got)
	}
}

// A name deeper than the ingress covers stays direct and says why; naming
// the ingress on it is refused.
func TestTileIngressDeepNameStaysDirect(t *testing.T) {
	t.Parallel()
	env, tl, conn, _ := ingressRig(t)
	ctx := context.Background()
	if _, err := env.Orch.SetDNSDomainTileIngress(ctx, nil, conn, "acme.dev", "proxy"); err != nil {
		t.Fatal(err)
	}
	d, err := env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: "a.b.acme.dev"})
	if err != nil {
		t.Fatal(err)
	}
	env.Orch.WaitDNS()
	if got := env.DNS.OptionsOf("acme.dev", "a.b", "A", "198.51.100.1"); len(got) != 0 {
		t.Errorf("record options = %v, want none", got)
	}
	if v := viewOf(t, env, tl, d); v.Picked != "direct" || v.Why != tileingress.TooDeep {
		t.Errorf("view = %+v", v)
	}
	if _, err := env.Orch.SetDomainTileIngress(ctx, d.ID, "proxy"); err == nil || !strings.Contains(err.Error(), tileingress.TooDeep) {
		t.Errorf("err = %v, want the too deep refusal", err)
	}
}

// A name the connection does not offer is refused with the ones it does,
// for an address and for a domain's default; nothing is saved.
func TestTileIngressUnknownRefused(t *testing.T) {
	t.Parallel()
	env, tl, conn, acme := ingressRig(t)
	ctx := context.Background()
	d, err := env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: "shop.acme.dev"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = env.Orch.SetDomainTileIngress(ctx, d.ID, "nope")
	if inv, ok := errs.IsInvalid(err); !ok || inv.Field != "tile_ingress" || !strings.Contains(inv.Error(), "direct, proxy") {
		t.Errorf("address err = %v, want an Invalid listing direct, proxy", err)
	}
	if _, err = env.Orch.SetDNSDomainTileIngress(ctx, nil, conn, "acme.dev", "nope"); err == nil || !strings.Contains(err.Error(), "direct, proxy") {
		t.Errorf("default err = %v, want the list", err)
	}
	if err := env.Orch.CheckTileIngress(ctx, acme, "shop.acme.dev", "nope"); err == nil {
		t.Error("CheckTileIngress took an unknown name")
	}
	if got, _ := env.Orch.Domains(ctx, tl.ID); len(got) != 1 || got[0].TileIngress != "" {
		t.Errorf("domains = %+v, want nothing saved", got)
	}
	if _, err := env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: "x.acme.dev", TileIngress: "nope"}); err == nil {
		t.Error("attach took an unknown name")
	}
}

// A flag flipped at the provider is put back on the next sync, and a record
// whose ingress no longer applies loses its options at the provider too.
func TestTileIngressDriftPutBack(t *testing.T) {
	t.Parallel()
	env, tl, conn, _ := ingressRig(t)
	ctx := context.Background()
	if _, err := env.Orch.SetDNSDomainTileIngress(ctx, nil, conn, "acme.dev", "proxy"); err != nil {
		t.Fatal(err)
	}
	if _, err := env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: "shop.acme.dev"}); err != nil {
		t.Fatal(err)
	}
	env.Orch.WaitDNS()
	env.DNS.SetOptions("acme.dev", "shop", "A", "198.51.100.1", nil)
	if err := env.Orch.CheckRecordOptionsForTest(ctx); err != nil { // the daily chores' sync
		t.Fatal(err)
	}
	env.Orch.WaitDNS()
	if got := env.DNS.OptionsOf("acme.dev", "shop", "A", "198.51.100.1"); got["proxied"] != "true" {
		t.Errorf("options = %v, want proxied put back", got)
	}
	if z := env.DNS.Zone("acme.dev"); !has(z, "shop", "A", "198.51.100.1") {
		t.Errorf("zone = %v, want the record kept", z)
	}
	calls := env.DNS.Calls
	if err := env.Orch.CheckRecordOptionsForTest(ctx); err != nil {
		t.Fatal(err)
	}
	env.Orch.WaitDNS()
	if env.DNS.Calls != calls+1 { // one zone read, no write
		t.Errorf("a check with nothing to fix made %d provider calls, want the one read", env.DNS.Calls-calls)
	}
	if _, err := env.Orch.SetDNSDomainTileIngress(ctx, nil, conn, "acme.dev", ""); err != nil {
		t.Fatal(err)
	}
	env.Orch.WaitDNS()
	if got := env.DNS.OptionsOf("acme.dev", "shop", "A", "198.51.100.1"); len(got) != 0 {
		t.Errorf("options = %v, want none after the default went back to direct", got)
	}
}

// The same on a provider with no one-write Replace: the record is deleted
// and written again with its options.
func TestTileIngressDriftPutBackWithoutReplace(t *testing.T) {
	t.Parallel()
	env, tl, conn, _ := ingressRig(t)
	ctx := context.Background()
	env.DNS.NoReplace()
	if _, err := env.Orch.SetDNSDomainTileIngress(ctx, nil, conn, "acme.dev", "proxy"); err != nil {
		t.Fatal(err)
	}
	if _, err := env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: "shop.acme.dev"}); err != nil {
		t.Fatal(err)
	}
	env.Orch.WaitDNS()
	if got := env.DNS.OptionsOf("acme.dev", "shop", "A", "198.51.100.1"); got["proxied"] != "true" {
		t.Fatalf("options = %v, want proxied", got)
	}
	env.DNS.SetOptions("acme.dev", "shop", "A", "198.51.100.1", nil)
	if err := env.Orch.CheckRecordOptionsForTest(ctx); err != nil {
		t.Fatal(err)
	}
	env.Orch.WaitDNS()
	if got := env.DNS.OptionsOf("acme.dev", "shop", "A", "198.51.100.1"); got["proxied"] != "true" {
		t.Errorf("options = %v, want proxied put back", got)
	}
	if z := env.DNS.Zone("acme.dev"); !has(z, "shop", "A", "198.51.100.1") {
		t.Errorf("zone = %v, want the record kept", z)
	}
}

// Two rows of one host share one tile ingress: naming it on either row sets
// the record and shows on both, and naming direct on either flips both back.
func TestTileIngressIsOnePerHost(t *testing.T) {
	t.Parallel()
	for _, first := range []bool{true, false} {
		env, tl, _, _ := ingressRig(t)
		ctx := context.Background()
		a, err := env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: "shop.acme.dev"})
		if err != nil {
			t.Fatal(err)
		}
		b, err := env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: "shop.acme.dev", Path: "/api"})
		if err != nil {
			t.Fatal(err)
		}
		pick, other := b, a
		if first {
			pick, other = a, b
		}
		if _, err := env.Orch.SetDomainTileIngress(ctx, pick.ID, "proxy"); err != nil {
			t.Fatal(err)
		}
		env.Orch.WaitDNS()
		if got := env.DNS.OptionsOf("acme.dev", "shop", "A", "198.51.100.1"); got["proxied"] != "true" {
			t.Errorf("first=%v: record options = %v, want proxied", first, got)
		}
		for _, d := range []service.Domain{a, b} {
			if v := viewOf(t, env, tl, d); v.Set != "proxy" || v.Picked != "proxy" {
				t.Errorf("first=%v: view of %s = %+v", first, d.Path, v)
			}
		}
		if rows, _ := env.Store.Domains.List(ctx); len(rows) != 2 || rows[0].TileIngress != "proxy" || rows[1].TileIngress != "proxy" {
			t.Errorf("first=%v: stored rows = %+v, want both proxy", first, rows)
		}
		if _, err := env.Orch.SetDomainTileIngress(ctx, other.ID, "direct"); err != nil {
			t.Fatal(err)
		}
		env.Orch.WaitDNS()
		if got := env.DNS.OptionsOf("acme.dev", "shop", "A", "198.51.100.1"); len(got) != 0 {
			t.Errorf("first=%v: record options = %v, want none", first, got)
		}
		for _, d := range []service.Domain{a, b} {
			if v := viewOf(t, env, tl, d); v.Picked != "direct" || v.Set != "direct" {
				t.Errorf("first=%v: view of %s after direct = %+v", first, d.Path, v)
			}
		}
		// a new row of the host that names none takes the host's value
		c, err := env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: "shop.acme.dev", Path: "/x"})
		if err != nil {
			t.Fatal(err)
		}
		if c.TileIngress != "direct" {
			t.Errorf("first=%v: new row names %q, want direct", first, c.TileIngress)
		}
	}
}

// A managed host on a connector ingress resolves to the provider's edge, so
// CheckDNS does not compare the public answers: it passes when stackr's own
// record rows hold the wanted node addresses.
func TestCheckDNSOfProxiedHostUsesRecordRows(t *testing.T) {
	t.Parallel()
	env, tl, conn, _ := ingressRig(t)
	ctx := context.Background()
	if _, err := env.Orch.SetDNSDomainTileIngress(ctx, nil, conn, "acme.dev", "proxy"); err != nil {
		t.Fatal(err)
	}
	if _, err := env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: "shop.acme.dev"}); err != nil {
		t.Fatal(err)
	}
	env.Orch.WaitDNS()
	check := func(want, via string) service.DNSHost {
		m := env.Orch.CheckDNS(ctx, service.DNSMove{Managed: []service.DNSHost{{Host: "shop.acme.dev", Want: []string{want}, Via: via}}})
		return m.Managed[0]
	}
	if h := check("198.51.100.1", "Fake proxy"); !h.OK || h.Error != "" {
		t.Errorf("rows hold the address: %+v", h)
	}
	if h := check("198.51.100.2", "Fake proxy"); h.OK {
		t.Errorf("rows hold another address: %+v", h)
	}
}
