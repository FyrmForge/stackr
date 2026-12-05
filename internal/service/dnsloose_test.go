package service_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
)

// A server connection whose stored settings no longer open is still
// another org's to leave alone.
func TestUnmanageOfAnUnsealableRowStillChecksTheOrg(t *testing.T) {
	env, _, other := dnsRig(t)
	env.Proof(t)
	ctx := context.Background()
	setIP(t, env, "198.51.100.1")
	srv, err := env.Orch.AddConnector(ctx, service.ConnectorAdd{OrgID: nil, Kind: "namecheap", Values: account()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.Orch.ManageDNSDomain(ctx, nil, srv.Connector.ID, "shop.io", nil); err != nil {
		t.Fatal(err)
	}
	env.Orch.WaitDNS()
	if _, err := env.Store.DB().ExecContext(ctx, "UPDATE connectors SET settings = 'enc2:AAAA' WHERE id = ?", srv.Connector.ID); err != nil {
		t.Fatal(err)
	}
	if err := env.Orch.UnmanageDNSDomain(ctx, &other, srv.Connector.ID, "shop.io"); err == nil {
		t.Error("another org unmanaged a server connection's domain")
	}
	zs, _ := env.Store.DNSDomains.ListByConnector(ctx, srv.Connector.ID)
	if len(zs) != 1 {
		t.Errorf("domains left = %d, want 1", len(zs))
	}
}

// An unmanage that cannot reach the provider says the records were left.
func TestUnmanageSaysWhenTheProviderRecordsAreLeft(t *testing.T) {
	env, _, _ := dnsRig(t)
	env.Proof(t)
	ctx := context.Background()
	setIP(t, env, "198.51.100.1")
	name := "x-test-left"
	id := rekinded(t, env, nil, name, connectors.ServerScope)
	if _, err := env.Orch.ManageDNSDomain(ctx, nil, id, "shop.io", nil); err != nil {
		t.Fatal(err)
	}
	env.Orch.WaitDNS()
	if !env.Orch.RemoveConnectorKind(name) {
		t.Fatal("setup: the kind was not registered")
	}
	note, err := env.Orch.UnmanageDNSDomainNoted(ctx, nil, id, "shop.io")
	if err != nil || note != service.LeftAtProvider {
		t.Errorf("note %q, err %v", note, err)
	}
}

// A zone error of an org's own connection starts with its org and connector
// on the banner line.
func TestSyncBannerNamesTheOrgOfAZoneError(t *testing.T) {
	env, acme, _ := dnsRig(t)
	env.Proof(t)
	ctx := context.Background()
	setIP(t, env, "198.51.100.1")
	c, err := env.Orch.AddConnector(ctx, service.ConnectorAdd{OrgID: &acme, Kind: "namecheap", Values: account()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.Orch.ManageDNSDomain(ctx, &acme, c.Connector.ID, "acme.dev", nil); err != nil {
		t.Fatal(err)
	}
	tl := env.Tile(t, acme)
	if _, err := env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: "shop.acme.dev"}); err != nil {
		t.Fatal(err)
	}
	env.Orch.WaitDNS()
	setIP(t, env, "198.51.100.2")
	env.DNS.Fail(errors.New("the provider is down"))
	if _, err := env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: "app.example.org"}); err != nil {
		t.Fatal(err)
	}
	env.Orch.WaitDNS()
	ps, err := env.Orch.Problems(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range ps {
		if p.Key == "dns.records" {
			if !strings.Contains(p.Message, "Org acme, connector ") || !strings.Contains(p.Message, "the provider is down") {
				t.Errorf("banner = %q", p.Message)
			}
			return
		}
	}
	t.Errorf("no banner problem for the failed sync: sync error %q, problems %+v", env.Orch.DNSSyncError(), ps)
}
