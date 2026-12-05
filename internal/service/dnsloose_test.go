package service_test

import (
	"context"
	"testing"

	"github.com/FyrmForge/stackr/internal/service"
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
