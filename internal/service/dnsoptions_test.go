package service_test

import (
	"context"
	"testing"

	"github.com/FyrmForge/stackr/internal/service"
)

// A zone with a proxied record is not read at the provider by a sync that
// has nothing to change; the slow check reads it and sets a flag changed at
// the provider again.
func TestIdleSyncDoesNotReadProxiedZone(t *testing.T) {
	t.Parallel()
	env, tl, conn, _ := ingressRig(t)
	ctx := context.Background()
	if _, err := env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: "plain.acme.dev"}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.Orch.SetDNSDomainTileIngress(ctx, nil, conn, "acme.dev", "proxy"); err != nil {
		t.Fatal(err)
	}
	env.Orch.WaitDNS()
	calls := env.DNS.Calls
	for range 3 {
		if err := env.Orch.SyncProxy(ctx); err != nil {
			t.Fatal(err)
		}
		env.Orch.WaitDNS()
	}
	if n := env.DNS.Calls - calls; n != 0 {
		t.Errorf("3 idle syncs made %d provider calls, want 0", n)
	}
	env.DNS.SetOptions("acme.dev", "plain", "A", "198.51.100.1", nil)
	if err := env.Orch.CheckRecordOptionsForTest(ctx); err != nil {
		t.Fatal(err)
	}
	if got := env.DNS.OptionsOf("acme.dev", "plain", "A", "198.51.100.1"); got["proxied"] != "true" {
		t.Errorf("options = %v, want proxied put back by the slow check", got)
	}
}
