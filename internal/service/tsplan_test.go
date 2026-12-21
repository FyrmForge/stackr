package service_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors/adapter"
	"github.com/FyrmForge/stackr/internal/service/internal/extmanifest"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/promote"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// tsRig is a planRig with a bound Tailscale install and connection, seeded
// the way an install and a connection leave the store.
type tsRig struct {
	planRig
	install, conn string
}

func tsManifest() *extmanifest.Manifest {
	no := false
	return &extmanifest.Manifest{
		Contract: 1, Name: "tailscale", Label: "Tailscale", Jobs: []string{"tile_ingress"},
		TileIngress: []extmanifest.TileIngress{{Name: "tailscale", Label: "Tailscale", PublicRecords: &no}},
		Network:     []extmanifest.NetworkAsk{{StackrProxy: true, Reason: "Private listener."}},
	}
}

func newTSRig(t *testing.T, opts ...service.Option) tsRig {
	t.Helper()
	r := tsRig{planRig: newPlanRig(t, opts...), install: uuid.NewString(), conn: uuid.NewString()}
	ctx := context.Background()
	ns, err := r.env.Store.Nodes.List(ctx)
	if err != nil || len(ns) == 0 {
		t.Fatalf("nodes %v %v", ns, err)
	}
	must(t, r.env.Store.ConnectorInstalls.Create(ctx, store.ConnectorInstall{
		ID: r.install, Name: "tailscale", Label: "Tailscale", Image: "localhost:5000/x/tailscale:1", Digest: "sha256:aa",
		Manifest: "{}", NodeID: ns[0].ID, Port: 8080, MemoryMB: 256, CPULimit: 0.25, CreatedAt: time.Now(),
	}))
	k := adapter.NewKind(r.install, tsManifest(), nil)
	must(t, r.env.Orch.AddConnectorKind(k, connectors.Owner{Scope: connectors.ServerScope}))
	must(t, r.env.Store.Connectors.Create(ctx, store.Connector{
		ID: r.conn, Kind: k.Name(), Name: "Tailscale", Host: k.Name(), Settings: `{"name":"tailnet","settings":{}}`,
		Capabilities: store.StringList{"tile_ingress"}, CreatedAt: time.Now(),
	}))
	r.binding(t, "active", r.conn)
	return r
}

func (r tsRig) binding(t *testing.T, state, conn string) {
	t.Helper()
	b, _ := json.Marshal(map[string]string{"install_id": r.install, "connector_id": conn, "state": state})
	must(t, r.env.Store.Settings.Set(context.Background(), "tailscale.binding", string(b)))
}

// settle runs the cutovers to their end with a connector that is joined,
// answers on its listener and applies every DNS generation at once.
func (r tsRig) settle(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	r.env.Orch.ManualCutoversForTest()
	for range 12 {
		p, err := r.env.Orch.IngressPlanForTest(ctx)
		must(t, err)
		r.env.Orch.SetTSRunForTest(r.install, "joined", true, p.Generation)
		waiting, err := r.env.Orch.CutoverPassForTest(ctx)
		must(t, err)
		if !waiting {
			return
		}
	}
	t.Fatal("cutovers did not settle")
}

// closed asserts a host is private and not served: no public route or record,
// no private route, no split DNS entry.
func closed(t *testing.T, h service.HostPolicy, why string) {
	t.Helper()
	if !h.Private || !strings.Contains(h.Blocked, why) || h.PublicRoute || h.PublicRecords || h.PrivateRoute || h.SplitDNS {
		t.Errorf("host %s should be closed for %q: %+v", h.Host, why, h)
	}
}

func (r tsRig) seed(t *testing.T, host string) {
	t.Helper()
	must(t, r.env.Store.Domains.Create(context.Background(), store.Domain{ID: host + r.dev.ID, TileID: r.dev.ID, Host: host, Path: "/", HTTPS: true, ProxyJSON: "{}", TileIngress: "tailscale", CreatedAt: time.Now()}))
}

// A host that names tailscale, or whose tier does, is private and served on
// the private listener: no public route, no public record.
func TestTailscalePlanResolvesPrivate(t *testing.T) {
	t.Parallel()
	r := newTSRig(t)
	ctx := context.Background()
	d, err := r.env.Orch.AttachDomain(ctx, r.dev.ID, service.DomainSpec{Host: "shop.acme.dev", TileIngress: "tailscale"})
	must(t, err)
	r.settle(t)
	h := r.want(t, "shop.acme.dev")
	if h.Want != "tailscale" || !h.Private || h.Blocked != "" || h.PublicRoute || h.PublicRecords || !h.PrivateRoute || !h.SplitDNS || h.ConnectorID != r.conn || h.Source != "host" {
		t.Errorf("explicit: %+v", h)
	}
	v := viewOf(t, r.env, r.dev, d)
	if v.Picked != "tailscale" || !v.Private || v.Blocked != "" || v.ConnectorID != r.conn {
		t.Errorf("view = %+v", v)
	}
	if !hasChoice(v.Choices, "tailscale") || !hasChoice(v.Choices, "proxy") || !hasChoice(v.Choices, "direct") {
		t.Errorf("choices = %+v", v.Choices)
	}
	// a tier default does the same for a row that names nothing
	r.tierDefault(t, "prod", "tailscale")
	if _, err := r.env.Orch.AttachDomain(ctx, r.prod.ID, service.DomainSpec{Host: "www.acme.dev"}); err != nil {
		t.Fatal(err)
	}
	r.settle(t)
	if h := r.want(t, "www.acme.dev"); h.Want != "tailscale" || h.Source != "tier" || !h.PrivateRoute || h.PublicRoute {
		t.Errorf("tier default: %+v", h)
	}
	if got, err := r.env.Orch.EffectiveIngress(ctx, r.org, "www.acme.dev", ""); err != nil || got != "tailscale" {
		t.Errorf("effective = %q %v", got, err)
	}
}

func hasChoice(cs []service.TileIngressChoice, name string) bool {
	for _, c := range cs {
		if c.Name == name {
			return true
		}
	}
	return false
}

// Every reason a private host cannot be served leaves it closed: never
// direct, no records, a 403 on the public listeners.
func TestTailscaleBlockedHostsStayClosed(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, host, why string
		break_          func(t *testing.T, r tsRig)
	}{
		{"no binding", "shop.acme.dev", "not set up", func(t *testing.T, r tsRig) {
			must(t, r.env.Store.Settings.Delete(context.Background(), "tailscale.binding"))
		}},
		{"being removed", "shop.acme.dev", "being removed", func(t *testing.T, r tsRig) { r.binding(t, "removing", r.conn) }},
		{"manifest gone", "shop.acme.dev", "not available", func(t *testing.T, r tsRig) { r.env.Orch.RemoveConnectorKind("x-" + r.install) }},
		{"no connection", "shop.acme.dev", "not connected", func(t *testing.T, r tsRig) { r.binding(t, "active", "") }},
		{"settings unreadable", "shop.acme.dev", "cannot be opened", func(t *testing.T, r tsRig) {
			c, err := r.env.Store.Connectors.Get(context.Background(), r.conn)
			must(t, err)
			c.Settings = "not json"
			must(t, r.env.Store.Connectors.Update(context.Background(), c))
		}},
		{"apex", "acme.dev", "no wildcard certificate", func(*testing.T, tsRig) {}},
		{"wildcard", "*.acme.dev", "wildcard", func(*testing.T, tsRig) {}},
		{"unmanaged", "shop.elsewhere.org", "domain stackr manages", func(*testing.T, tsRig) {}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newTSRig(t)
			r.seed(t, c.host)
			c.break_(t, r)
			closed(t, r.want(t, c.host), c.why)
		})
	}
}

// The name is refused where it is set, with the reason.
func TestTailscaleNameNotEligible(t *testing.T) {
	t.Parallel()
	r := newTSRig(t)
	ctx := context.Background()
	for host, why := range map[string]string{
		"acme.dev":           "no wildcard certificate",
		"*.acme.dev":         "wildcard",
		"shop.elsewhere.org": "domain stackr manages",
	} {
		err := r.env.Orch.CheckTileIngress(ctx, r.org, host, "tailscale")
		if _, ok := errs.IsInvalid(err); !ok || !strings.Contains(err.Error(), why) {
			t.Errorf("%s: err = %v, want %q", host, err, why)
		}
	}
	if err := r.env.Orch.CheckTileIngress(ctx, r.org, "a.b.acme.dev", "tailscale"); err != nil {
		t.Errorf("a deep name under a managed domain: %v", err)
	}
	// without a bound install the name is not on offer at all
	must(t, r.env.Store.Settings.Delete(ctx, "tailscale.binding"))
	if err := r.env.Orch.CheckTileIngress(ctx, r.org, "shop.acme.dev", "tailscale"); err == nil {
		t.Error("tailscale accepted with no binding")
	}
}

// A server level ingress only install is offered on every managed zone, of
// any org.
func TestServerIngressOnlyIsOfferedOnEveryZone(t *testing.T) {
	t.Parallel()
	r := newTSRig(t)
	ctx := context.Background()
	other := r.env.Org(t, "elsewhere")
	own, err := r.env.Orch.AddConnector(ctx, service.ConnectorAdd{OrgID: &other, Kind: "namecheap", Values: account()})
	must(t, err)
	if _, err := r.env.Orch.ManageDNSDomain(ctx, &other, own.Connector.ID, "shop.io", nil); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ org, host string }{{r.org, "x.acme.dev"}, {other, "x.shop.io"}} {
		if err := r.env.Orch.CheckTileIngress(ctx, c.org, c.host, "tailscale"); err != nil {
			t.Errorf("%s: %v", c.host, err)
		}
	}
}

// Under the server lock a private ingress is stricter than the lock: it needs
// no trusted ranges.
func TestTailscaleIgnoresTheServerLock(t *testing.T) {
	t.Parallel()
	r := newTSRig(t)
	ctx := context.Background()
	r.env.DNS.SetTrusted(edge, nil)
	must(t, r.env.Orch.SetSetting(ctx, "trusted_proxies", "203.0.113.5/32"))
	must(t, r.env.Orch.SetSetting(ctx, "sites_through", "proxy"))
	if err := r.env.Orch.CheckIngressLock(ctx, r.org, "shop.acme.dev", "tailscale"); err != nil {
		t.Errorf("tailscale under the lock: %v", err)
	}
	if err := r.env.Orch.CheckIngressLock(ctx, r.org, "shop.acme.dev", "proxy"); err == nil {
		t.Error("an untrusted proxy passed the lock")
	}
}

// With the panel switched on the plan carries its private side once the
// connector is there, and not before.
func TestTailscalePanelEntry(t *testing.T) {
	t.Parallel()
	r := newTSRig(t)
	ctx := context.Background()
	must(t, r.env.Orch.SetSetting(ctx, "panel_domain", "panel.acme.dev"))
	must(t, r.env.Store.Settings.Set(ctx, "panel_tailscale", "true"))
	p, err := r.env.Orch.IngressPlanForTest(ctx)
	must(t, err)
	if p.Panel == nil || p.Panel.Host != "panel.acme.dev" || !p.Panel.PrivateRoute || p.Panel.SplitDNS || p.Panel.PublicRoute || p.Panel.PublicRecords || p.Panel.Blocked != "" {
		t.Fatalf("panel before the connector reached it = %+v", p.Panel)
	}
	r.env.Orch.SetTSRunForTest(r.install, "joined", true, "")
	p, err = r.env.Orch.IngressPlanForTest(ctx)
	must(t, err)
	if p.Panel == nil || !p.Panel.PrivateRoute || !p.Panel.SplitDNS {
		t.Fatalf("panel once probed = %+v", p.Panel)
	}
	r.binding(t, "removing", r.conn)
	p, err = r.env.Orch.IngressPlanForTest(ctx)
	must(t, err)
	if p.Panel == nil || p.Panel.PrivateRoute || p.Panel.SplitDNS || p.Panel.PublicRoute || p.Panel.Blocked == "" {
		t.Fatalf("panel with the binding removing = %+v", p.Panel)
	}
}

// A host new in a promote target takes the tier default of the target env,
// not of the env that holds the host's first row.
func TestEffectiveIngressTakesTheTargetEnv(t *testing.T) {
	t.Parallel()
	r := newTSRig(t)
	ctx := context.Background()
	r.tierDefault(t, "prod", "proxy")
	if got, err := r.env.Orch.EffectiveIngress(ctx, r.org, "new.acme.dev", ""); err != nil || got != "direct" {
		t.Fatalf("no env: %q %v", got, err)
	}
	pctx := promote.WithIngressEnv(ctx, promote.IngressEnv{Slug: "prod"})
	if got, err := r.env.Orch.EffectiveIngress(pctx, r.org, "new.acme.dev", ""); err != nil || got != "proxy" {
		t.Errorf("target prod: %q %v", got, err)
	}
	pr := promote.WithIngressEnv(ctx, promote.IngressEnv{Slug: "pr-1", PR: true})
	if got, err := r.env.Orch.EffectiveIngress(pr, r.org, "new.acme.dev", ""); err != nil || got != "direct" {
		t.Errorf("target pr: %q %v", got, err)
	}
}

// A row that names no ingress and would leave its host with two different
// tier defaults is refused before it is saved; an own pick is allowed.
func TestAttachDomainRefusesAHostConflict(t *testing.T) {
	t.Parallel()
	r := newPlanRig(t)
	ctx := context.Background()
	r.tierDefault(t, "prod", "proxy")
	if _, err := r.env.Orch.AttachDomain(ctx, r.dev.ID, service.DomainSpec{Host: "one.acme.dev"}); err != nil {
		t.Fatal(err)
	}
	_, err := r.env.Orch.AttachDomain(ctx, r.prod.ID, service.DomainSpec{Host: "one.acme.dev", Path: "/p"})
	if _, ok := errs.IsConflict(err); !ok || !strings.Contains(err.Error(), "one.acme.dev") {
		t.Fatalf("conflicting row: %v", err)
	}
	if _, err := r.env.Orch.AttachDomain(ctx, r.prod.ID, service.DomainSpec{Host: "one.acme.dev", Path: "/p", TileIngress: "direct"}); err != nil {
		t.Errorf("own pick: %v", err)
	}
}

// A server file may not set a zone default to the private ingress: tier
// defaults and per site picks carry it.
func TestServerFileZoneDefaultRefusesTailscale(t *testing.T) {
	r := newTSRig(t)
	ctx := context.Background()
	out, err := r.env.Orch.ExportServerConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	in := []byte(strings.Replace(string(out), "- host: acme.dev\n", "- host: acme.dev\n    tile_ingress: tailscale\n", 1))
	pv, err := r.env.Orch.PreviewServerConfig(ctx, in)
	if err != nil || len(pv.Blockers) != 1 || !strings.Contains(pv.Blockers[0], "tier default or per site") {
		t.Fatalf("tailscale default: %+v %v", pv, err)
	}
}

// The kept panel split answer is for the install, connection and host it was
// made for: a replacement connector does not inherit it before its own status.
func TestPanelSplitNotInheritedByReplacementConnector(t *testing.T) {
	t.Parallel()
	r := newTSRig(t)
	ctx := context.Background()
	r.env.Orch.ManualCutoversForTest()
	must(t, r.env.Orch.SetSetting(ctx, "panel_domain", "stkr.acme.dev"))
	must(t, r.env.Store.Settings.Set(ctx, "panel_tailscale", "true"))
	r.env.Orch.SetTSRunForTest(r.install, "joined", true, "")
	p, err := r.env.Orch.IngressPlanForTest(ctx)
	must(t, err)
	if p.Panel == nil || !p.Panel.SplitDNS {
		t.Fatalf("panel split not published after a passing probe: %+v", p.Panel)
	}
	r2 := r
	r2.install = uuid.NewString() // a replacement connector, no status yet
	ns, err := r.env.Store.Nodes.List(ctx)
	must(t, err)
	must(t, r.env.Store.ConnectorInstalls.Create(ctx, store.ConnectorInstall{
		ID: r2.install, Name: "tailscale2", Label: "Tailscale", TokenHash: "other-hash", Image: "localhost:5000/x/tailscale:1", Digest: "sha256:aa",
		Manifest: "{}", NodeID: ns[0].ID, Port: 8080, MemoryMB: 256, CPULimit: 0.25, CreatedAt: time.Now(),
	}))
	must(t, r.env.Orch.AddConnectorKind(adapter.NewKind(r2.install, tsManifest(), nil), connectors.Owner{Scope: connectors.ServerScope}))
	r2.binding(t, "active", r.conn)
	p, err = r.env.Orch.IngressPlanForTest(ctx)
	must(t, err)
	if p.Panel != nil && p.Panel.SplitDNS {
		t.Fatal("a replacement connector inherited the panel split")
	}
}

// Tailscale is a tier default or a per site pick, never the default of a
// managed domain.
func TestManagedDomainRefusesTailscaleDefault(t *testing.T) {
	t.Parallel()
	r := newTSRig(t)
	_, err := r.env.Orch.SetDNSDomainTileIngress(context.Background(), nil, r.planRig.conn, "acme.dev", "tailscale")
	if err == nil || !strings.Contains(err.Error(), "tier default or per site") {
		t.Fatalf("err = %v, want the managed domain default refused", err)
	}
}

// The Domains row notes a held-back split entry: on, connected, not probed.
func TestPanelSplitHeldBack(t *testing.T) {
	t.Parallel()
	r := newTSRig(t)
	ctx := context.Background()
	held := func() bool {
		h, err := r.env.Orch.PanelSplitHeldBack(ctx)
		must(t, err)
		return h
	}
	must(t, r.env.Orch.SetSetting(ctx, "panel_domain", "panel.acme.dev"))
	if held() {
		t.Error("held back with the setting off")
	}
	must(t, r.env.Store.Settings.Set(ctx, "panel_tailscale", "true"))
	if !held() {
		t.Error("not held back before the probe")
	}
	r.env.Orch.SetTSRunForTest(r.install, "joined", true, "")
	if held() {
		t.Error("held back once probed")
	}
	r.binding(t, "removing", r.conn)
	if held() {
		t.Error("held back with Tailscale not connected")
	}
}
