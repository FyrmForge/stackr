package service_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

// Under the server lock (sites_through: proxy) an org that puts its address
// on its own connector's ingress does not widen the lock: the through guard
// stays the admin's list.
func TestIngressDoesNotOpenTheServerLock(t *testing.T) {
	t.Parallel()
	env, acme, _, tl := recordsRig(t)
	ctx := context.Background()
	env.DNS.OfferProxy()
	env.DNS.SetTrusted(edge, nil)
	own, err := env.Orch.AddConnector(ctx, service.ConnectorAdd{OrgID: &acme, Kind: "namecheap", Values: account()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.Orch.ManageDNSDomain(ctx, &acme, own.Connector.ID, "shop.io", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: "www.shop.io", TileIngress: "proxy"}); err != nil {
		t.Fatal(err)
	}
	if err := env.Orch.SetSetting(ctx, "trusted_proxies", "203.0.113.5/32"); err != nil {
		t.Fatal(err)
	}
	if err := env.Orch.SetSetting(ctx, "sites_through", "proxy"); err != nil {
		t.Fatal(err)
	}
	g := guardRanges(t, proxyJSON(t, env))
	if want := []string{"203.0.113.5/32"}; !slices.Equal(g["www.shop.io"], want) {
		t.Errorf("through guard of a locked site on an ingress = %v, want %v", g["www.shop.io"], want)
	}
}

const lockRefusal = "The server sends sites through its own proxy. A server admin has to trust this connector's addresses first."

func lockRig(t *testing.T, trusted string) (*servicetest.Env, servicetest.Tile, string) {
	t.Helper()
	env, tl, conn, _ := ingressRig(t)
	env.DNS.SetTrusted(edge, nil)
	ctx := context.Background()
	if err := env.Orch.SetSetting(ctx, "trusted_proxies", trusted); err != nil {
		t.Fatal(err)
	}
	if err := env.Orch.SetSetting(ctx, "sites_through", "proxy"); err != nil {
		t.Fatal(err)
	}
	return env, tl, conn
}

// Under the server lock a connector ingress is refused where it is set while
// the admin's list does not cover the connector's ranges, by panel, API and
// file alike (they share these setters).
func TestServerLockRefusesAnIngressItCannotOpen(t *testing.T) {
	t.Parallel()
	env, tl, conn := lockRig(t, "203.0.113.5/32")
	ctx := context.Background()
	if _, err := env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: "shop.acme.dev", TileIngress: "proxy"}); err == nil || !strings.Contains(err.Error(), lockRefusal) {
		t.Errorf("attach with proxy: %v", err)
	}
	if _, err := env.Orch.SetDNSDomainTileIngress(ctx, nil, conn, "acme.dev", "proxy"); err == nil || !strings.Contains(err.Error(), lockRefusal) {
		t.Errorf("domain default proxy: %v", err)
	}
	d, err := env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: "plain.acme.dev"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.Orch.SetDomainTileIngress(ctx, d.ID, "proxy"); err == nil || !strings.Contains(err.Error(), lockRefusal) {
		t.Errorf("set on a row: %v", err)
	}
	if _, err := env.Orch.SetDomainTileIngress(ctx, d.ID, "direct"); err != nil {
		t.Errorf("direct is always allowed: %v", err)
	}
}

// With the connector's ranges inside the admin's list (as they are, or inside
// a wider range) the ingress may be set.
func TestServerLockAllowsAnIngressTheAdminTrusts(t *testing.T) {
	t.Parallel()
	for _, trusted := range []string{"192.0.2.0/24,2001:db8::/32", "192.0.0.0/16 2001::/16"} {
		env, tl, conn := lockRig(t, trusted)
		ctx := context.Background()
		if _, err := env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: "shop.acme.dev", TileIngress: "proxy"}); err != nil {
			t.Errorf("trusted %q: attach: %v", trusted, err)
		}
		if _, err := env.Orch.SetDNSDomainTileIngress(ctx, nil, conn, "acme.dev", "proxy"); err != nil {
			t.Errorf("trusted %q: default: %v", trusted, err)
		}
	}
}
