package service_test

import (
	"context"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service"
)

// An org's slow connector on its own managed zone does not stall another
// owner's DNS write past that write's own deadline.
func TestOwnSlowZoneDoesNotStallEveryonesSync(t *testing.T) {
	t.Parallel()
	env, _, acme, id := proofRig(t)
	ctx := context.Background()
	if _, err := env.Orch.ManageDNSDomain(ctx, &acme, id, "acme.dev", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := env.Orch.AddDNSDomainRecord(ctx, &acme, id, "acme.dev", service.CustomRecordIn{Name: "_dmarc", Type: "TXT", Value: "x"}); err != nil {
		t.Fatal(err)
	}
	srv, err := env.Orch.AddConnector(ctx, service.ConnectorAdd{OrgID: nil, Kind: "namecheap", Values: account()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.Orch.ManageDNSDomain(ctx, nil, srv.Connector.ID, "shop.io", nil); err != nil {
		t.Fatal(err)
	}
	held, release := make(chan struct{}), make(chan struct{})
	env.DNS.AfterNextGet(func() {
		close(held)
		<-release
	})
	planned := make(chan error, 1)
	go func() {
		_, err := env.Orch.PlanManageDNSDomain(ctx, &acme, id, "acme.dev", "", nil)
		planned <- err
	}()
	<-held
	done := make(chan error, 1)
	go func() {
		c, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		_, err := env.Orch.AddDNSDomainRecord(c, nil, srv.Connector.ID, "shop.io", service.CustomRecordIn{Name: "_dmarc", Type: "TXT", Value: "y"})
		done <- err
	}()
	select {
	case err := <-done:
		t.Logf("the server's write = %v", err)
		done = nil
	case <-time.After(3 * time.Second):
		t.Error("the server's write waited on the org's slow call for 3 s, past its own 1 s deadline")
	}
	close(release)
	if err := <-planned; err != nil {
		t.Errorf("plan = %v", err)
	}
	if done != nil {
		if err := <-done; err != nil {
			t.Logf("the server's write = %v", err)
		}
	}
}
