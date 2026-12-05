package service_test

import (
	"context"
	"slices"
	"testing"

	"github.com/FyrmForge/stackr/internal/service"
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
	if err := env.Orch.SetSetting(ctx, "trusted_proxies", "203.0.113.5/32"); err != nil {
		t.Fatal(err)
	}
	if err := env.Orch.SetSetting(ctx, "sites_through", "proxy"); err != nil {
		t.Fatal(err)
	}
	if _, err := env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: "www.shop.io", TileIngress: "proxy"}); err != nil {
		t.Fatal(err)
	}
	g := guardRanges(t, proxyJSON(t, env))
	if want := []string{"203.0.113.5/32"}; !slices.Equal(g["www.shop.io"], want) {
		t.Errorf("through guard of a locked site on an ingress = %v, want %v", g["www.shop.io"], want)
	}
}
