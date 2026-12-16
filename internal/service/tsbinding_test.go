package service

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// ingressOnlyManifest is a connector with the tile_ingress job and no dns job
// offering one ingress. private adds public_records: false and the
// stackr_proxy ask.
func ingressOnlyManifest(name, ingress string, private bool) []byte {
	ing, net := "", "  - out: api.example.com\n    reason: To call the provider API.\n"
	if private {
		ing = "    public_records: false\n"
		net = "  - stackr_proxy: true\n    reason: To hand visitors to the private listener.\n" + net
	}
	return []byte("contract: 1\nname: " + name + "\nlabel: " + strings.ToUpper(name) + "\nversion: 1.0.0\n" +
		"setup:\n  - title: Connect\n    fields:\n      - name: token\n        label: Token\n        type: secret\n" +
		"jobs:\n  - tile_ingress\n" +
		"tile_ingress:\n  - name: " + ingress + "\n    label: " + strings.ToUpper(ingress) + "\n" + ing +
		"permissions:\n  - name: addresses.read\n    reason: To know the addresses.\n" +
		"network:\n" + net +
		"run:\n  port: 8080\n  memory_mb: 64\n  cpu: 0.25\n")
}

func TestTailscaleInstallBindsOnce(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	x := xsetup(t, w)
	ctx := context.Background()
	x.release("ghcr.io/acme/ts:1", dg("a"), ingressOnlyManifest("tailscale", "tailscale", true))
	x.release("ghcr.io/acme/ts:2", dg("b"), ingressOnlyManifest("tailscale2", "tailscale", true))

	plan, err := w.orch.PlanConnectorInstall(ctx, adminP(), ConnectorPlanIn{Image: "ghcr.io/acme/ts:1"})
	must(t, err)
	if !plan.StackrProxy || len(plan.Hosts) != 1 || plan.Hosts[0].Host != "api.example.com" {
		t.Fatalf("plan = %+v", plan)
	}
	in := installIn(nil, "ghcr.io/acme/ts:1", dg("a"))
	in.Approved = []string{"addresses.read"}
	v, err := w.orch.InstallConnector(ctx, adminP(), in)
	must(t, err)
	b, ok, err := w.orch.tsBindingOf(ctx)
	if err != nil || !ok || b.InstallID != v.ID || b.State != tsActive || b.ConnectorID != "" {
		t.Fatalf("binding = %+v %v %v", b, ok, err)
	}
	// the kind is ingress only: no dns, so it is an offer on every zone
	offers, err := w.orch.serverOffers(ctx, ingressMemo{})
	if err != nil || len(offers) != 1 || offers[0].install.ID != v.ID || offers[0].conn.ID != "" {
		t.Fatalf("offers = %+v %v", offers, err)
	}
	// a second one is refused, at the plan and at the install
	for _, call := range []func() error{
		func() error {
			_, err := w.orch.PlanConnectorInstall(ctx, adminP(), ConnectorPlanIn{Image: "ghcr.io/acme/ts:2"})
			return err
		},
		func() error {
			second := installIn(nil, "ghcr.io/acme/ts:2", dg("b"))
			second.Approved = []string{"addresses.read"}
			_, err := w.orch.InstallConnector(ctx, adminP(), second)
			return err
		},
	} {
		if _, ok := errs.IsConflict(call()); !ok {
			t.Error("a second Tailscale install was accepted")
		}
	}
	if b2, _, _ := w.orch.tsBindingOf(ctx); b2.InstallID != v.ID {
		t.Fatalf("binding moved: %+v", b2)
	}
	// one connection per install
	kind := connectorKindPrefix + v.ID
	must(t, w.orch.tsGuardAdd(ctx, kind))
	must(t, w.orch.store.Connectors.Create(ctx, store.Connector{ID: "c1", Kind: kind, Name: "t", Host: kind, Settings: "{}", CreatedAt: time.Now()}))
	must(t, w.orch.tsBindAdded(ctx, kind, "c1"))
	if _, ok := errs.IsConflict(w.orch.tsGuardAdd(ctx, kind)); !ok {
		t.Error("a second connection was accepted")
	}
	must(t, w.orch.tsGuardAdd(ctx, "x-other"))
	if b3, _, _ := w.orch.tsBindingOf(ctx); b3.ConnectorID != "c1" {
		t.Fatalf("binding = %+v", b3)
	}
	// removing the install (its connection first) frees the server for another
	must(t, w.orch.store.Connectors.Delete(ctx, "c1"))
	must(t, w.orch.RemoveConnectorInstall(ctx, adminP(), nil, v.ID))
	if _, ok, _ := w.orch.tsBindingOf(ctx); ok {
		t.Error("the binding outlived its install")
	}
}

// The private ask and the tailscale name are for a server level install of
// the right shape only.
func TestTailscaleManifestLevelRefusals(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	x := xsetup(t, w)
	ctx := context.Background()
	oa := acmeID(t, w.twoNodes)
	x.release("ghcr.io/acme/ts:1", dg("a"), ingressOnlyManifest("tailscale", "tailscale", true))
	x.release("ghcr.io/acme/ts:2", dg("b"), ingressOnlyManifest("plain", "tailscale", false))
	x.release("ghcr.io/acme/ts:3", dg("c"), ingressOnlyManifest("edge", "edge", false))
	x.release("ghcr.io/acme/ts:4", dg("d"), ingressOnlyManifest("secret", "hidden", true))
	for _, c := range []struct {
		name string
		org  *string
		img  string
		want string
	}{
		{"org level private ask", &oa, "ghcr.io/acme/ts:1", "network[0].stackr_proxy"},
		{"org level ingress only", &oa, "ghcr.io/acme/ts:3", "without managing DNS"},
		{"tailscale name without the ask", nil, "ghcr.io/acme/ts:2", "only a server level install that reaches the private listener"},
		{"private under another name", nil, "ghcr.io/acme/ts:4", "Only \"tailscale\" may be private"},
	} {
		by := adminP()
		if c.org != nil {
			by = ownerP(*c.org)
		}
		_, err := w.orch.PlanConnectorInstall(ctx, by, ConnectorPlanIn{OrgID: c.org, Image: c.img})
		var ref errs.Refused
		if !errors.As(err, &ref) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want a refusal with %q", c.name, err, c.want)
		}
	}
}

// Ingress names are unique across connectors that share a list.
func TestIngressNamesAreUnique(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	x := xsetup(t, w)
	ctx := context.Background()
	x.release("ghcr.io/acme/e:1", dg("a"), ingressOnlyManifest("edge", "edge", false))
	x.release("ghcr.io/acme/e:2", dg("b"), ingressOnlyManifest("edge2", "edge", false))
	x.release("ghcr.io/acme/e:3", dg("c"), ingressOnlyManifest("edge3", "other", false))
	in := installIn(nil, "ghcr.io/acme/e:1", dg("a"))
	in.Approved = []string{"addresses.read"}
	if _, err := w.orch.InstallConnector(ctx, adminP(), in); err != nil {
		t.Fatal(err)
	}
	if _, err := w.orch.PlanConnectorInstall(ctx, adminP(), ConnectorPlanIn{Image: "ghcr.io/acme/e:2"}); err == nil || !strings.Contains(err.Error(), "Ingress names are unique") {
		t.Errorf("duplicate name: %v", err)
	}
	if _, err := w.orch.PlanConnectorInstall(ctx, adminP(), ConnectorPlanIn{Image: "ghcr.io/acme/e:3"}); err != nil {
		t.Errorf("another name: %v", err)
	}
}

func TestPrivateListenAddr(t *testing.T) {
	for _, c := range []struct {
		subnet  string
		hostNet bool
		want    string
	}{
		{"10.77.4.0/24", false, "10.77.4.254:8443"},
		{"10.77.4.0/24", true, "10.77.4.1:8443"},
		{"10.77.4.16/28", false, "10.77.4.30:8443"},
		{"10.77.4.16/28", true, "10.77.4.17:8443"},
		{"", false, ""},
		{"nonsense", true, ""},
	} {
		got := privateListenAddr(store.ConnectorInstall{Subnet: c.subnet}, c.hostNet)
		if c.want == "" {
			if got.IsValid() {
				t.Errorf("%q: got %v, want none", c.subnet, got)
			}
			continue
		}
		if got != netip.MustParseAddrPort(c.want) {
			t.Errorf("%q hostNet=%v: got %v, want %s", c.subnet, c.hostNet, got, c.want)
		}
	}
}
