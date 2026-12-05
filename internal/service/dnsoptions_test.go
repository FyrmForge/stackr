package service_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/libdns/libdns"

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

func dropRec(recs map[string][]libdns.RR, zone, name, typ string) {
	recs[zone] = slices.DeleteFunc(recs[zone], func(r libdns.RR) bool { return r.Name == name && r.Type == typ })
}

// A proxied record deleted at the provider on purpose stays gone, like a
// plain one.
func TestOptionsCheckLeavesADeletedRecordGone(t *testing.T) {
	t.Parallel()
	env, tl, conn, _ := ingressRig(t)
	ctx := context.Background()
	if _, err := env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: "plain.acme.dev", TileIngress: "direct"}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.Orch.SetDNSDomainTileIngress(ctx, nil, conn, "acme.dev", "proxy"); err != nil {
		t.Fatal(err)
	}
	if _, err := env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: "shop.acme.dev"}); err != nil {
		t.Fatal(err)
	}
	env.Orch.WaitDNS()
	dropRec(env.DNS.Records, "acme.dev", "shop", "A")
	dropRec(env.DNS.Records, "acme.dev", "plain", "A")
	_ = env.Orch.CheckRecordOptionsForTest(ctx)
	z := env.DNS.Zone("acme.dev")
	if has(z, "shop", "A", "198.51.100.1") || has(z, "plain", "A", "198.51.100.1") {
		t.Errorf("a record deleted at the provider was put back: %v", z)
	}
}

// The options check writes no A next to a CNAME the user put at that name.
func TestOptionsCheckWritesNothingNextToACNAME(t *testing.T) {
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
	dropRec(env.DNS.Records, "acme.dev", "shop", "A")
	env.DNS.Put("acme.dev", libdns.RR{Name: "shop", Type: "CNAME", Data: "elsewhere.example.net."})
	_ = env.Orch.CheckRecordOptionsForTest(ctx)
	if z := env.DNS.Zone("acme.dev"); has(z, "shop", "A", "198.51.100.1") {
		t.Errorf("an A record was written at a name that holds a CNAME: %v", z)
	}
}

// The daily chores set a flag; the next records sync reads the proxied zones
// back, sets a flag changed at the provider again, and clears the flag.
func TestDailyFlagRunsTheOptionsCheck(t *testing.T) {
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
	if err := env.Orch.SyncProxy(ctx); err != nil {
		t.Fatal(err)
	}
	env.Orch.WaitDNS()
	if got := env.DNS.OptionsOf("acme.dev", "shop", "A", "198.51.100.1"); got["proxied"] == "true" {
		t.Fatalf("an idle sync repaired the flag: %v", got)
	}
	env.Orch.SetOptionsDueForTest(true)
	if err := env.Orch.SyncProxy(ctx); err != nil {
		t.Fatal(err)
	}
	env.Orch.WaitDNS()
	if got := env.DNS.OptionsOf("acme.dev", "shop", "A", "198.51.100.1"); got["proxied"] != "true" {
		t.Errorf("options = %v, want proxied set again by the flagged sync", got)
	}
	if env.Orch.OptionsDueForTest() {
		t.Error("the flag stayed set after the sync that used it")
	}
}

// A standing error that is no failed write (a name someone else holds) does
// not bring back the read of the proxied zones on every sync.
func TestStandingErrorDoesNotRaiseTheOptionsFlag(t *testing.T) {
	t.Parallel()
	env, tl, conn, _ := ingressRig(t)
	ctx := context.Background()
	if _, err := env.Orch.SetDNSDomainTileIngress(ctx, nil, conn, "acme.dev", "proxy"); err != nil {
		t.Fatal(err)
	}
	if _, err := env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: "shop.acme.dev"}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: "held.acme.dev"}); err != nil {
		t.Fatal(err)
	}
	env.Orch.WaitDNS()
	// someone else's record takes the name, then the node's address moves
	dropRec(env.DNS.Records, "acme.dev", "held", "A")
	env.DNS.Put("acme.dev", libdns.RR{Name: "held", Type: "A", Data: "203.0.113.9"})
	setIP(t, env, "198.51.100.2")
	for range 2 {
		_ = env.Orch.SyncProxy(ctx)
		env.Orch.WaitDNS()
	}
	if env.Orch.DNSSyncError() == "" {
		t.Fatal("the taken name gave no sync error")
	}
	for range 3 {
		_ = env.Orch.SyncProxy(ctx)
		env.Orch.WaitDNS()
		if env.Orch.OptionsDueForTest() {
			t.Fatal("a standing error that is no failed write raised the options flag")
		}
	}
}

// A provider write that fails in a zone with proxied records raises the flag.
func TestFailedWriteRaisesTheOptionsFlag(t *testing.T) {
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
	env.DNS.Fail(errors.New("provider down"))
	_, _ = env.Orch.AttachDomain(ctx, tl.ID, service.DomainSpec{Host: "new.acme.dev"}) // its records sync fails
	env.Orch.WaitDNS()
	if env.Orch.DNSSyncError() == "" || !env.Orch.OptionsDueForTest() {
		t.Errorf("sync error %q, flag %v: want a failed sync that raised the flag", env.Orch.DNSSyncError(), env.Orch.OptionsDueForTest())
	}
}
