package service_test

import (
	"context"
	"errors"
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

// A provider without Replace deletes a record before it writes it again for
// its options. When the write fails the record is written by a later sync.
func TestSetAgainFailureIsHealed(t *testing.T) {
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
	env.DNS.SetOptions("acme.dev", "shop", "A", "198.51.100.1", nil)
	env.DNS.FailAfter(1, errors.New("provider hiccup")) // the delete lands, the put does not
	_ = env.Orch.CheckRecordOptionsForTest(ctx)
	env.DNS.Fail(nil)
	for range 2 {
		_ = env.Orch.CheckRecordOptionsForTest(ctx)
	}
	if !has(env.DNS.Zone("acme.dev"), "shop", "A", "198.51.100.1") {
		t.Errorf("the record is gone for good: %v", env.DNS.Zone("acme.dev"))
	}
}
