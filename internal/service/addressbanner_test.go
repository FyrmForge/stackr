package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/dnscap"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// While an Automatic node's new address waits for the admin, its records
// are fine: the "stackr is looking for it" sentence must not show.

// bannerRig is a rig where no real records sync runs: the tests set the
// last one's error themselves.
func bannerRig(t *testing.T) *addrRig {
	t.Helper()
	r := newAddrRig(t)
	r.o.dnsKick.Close()
	r.o.trustAsync.Wait()
	return r
}

// syncFailed makes err the last sync's, as if it had just ended.
func (r *addrRig) syncFailed(t *testing.T, err error) {
	t.Helper()
	r.o.dnsSync.mu.Lock()
	r.o.dnsSync.err, r.o.dnsSync.at, r.o.dnsSync.end = err, time.Now(), time.Now()
	r.o.dnsSync.mu.Unlock()
	r.o.refreshDNSProblem(context.Background())
}

func (r *addrRig) holdOne(t *testing.T) {
	t.Helper()
	r.editRow(t, func(row *addressRow) {
		row.Changes = append(row.Changes, AddressChange{ID: "c1", Old: ipX, New: ipY, Nodes: []string{"w1"}, Hold: HoldOneSource, At: time.Now()})
	})
}

func (r *addrRig) aRow(t *testing.T, name string) {
	t.Helper()
	must(t, r.o.store.DNSRecords.Create(context.Background(), store.DNSRecord{ID: "rec-" + name, Zone: "home.dev", Name: name, Type: "A", Value: ipX, TTL: 300, Kind: store.RecordApp, CreatedAt: time.Now()}))
}

func noIP(hosts ...string) *NoPublicIP {
	return &NoPublicIP{NodeID: "w1", Node: "w1", Hosts: hosts, Automatic: true}
}

func (r *addrRig) banner(t *testing.T) (string, bool) {
	t.Helper()
	_, msg, ok := problemText(t, r.o, dnsAlertKey)
	return msg, ok
}

func TestDNSBannerHidesLookingSentenceWhileAChangeWaits(t *testing.T) {
	t.Parallel()
	r := bannerRig(t)
	r.zone(t)
	r.aRow(t, "app")
	r.holdOne(t)
	r.syncFailed(t, noIP("app.home.dev"))
	if msg, ok := r.banner(t); ok {
		t.Fatalf("banner = %q", msg)
	}
	if got := r.o.DNSSyncError(); got != "" {
		t.Fatalf("DNSSyncError = %q", got)
	}
}

func TestDNSBannerKeepsLookingSentence(t *testing.T) {
	t.Parallel()
	t.Run("off node", func(t *testing.T) {
		r := bannerRig(t)
		r.zone(t)
		r.aRow(t, "app")
		must(t, r.o.store.Nodes.SetAddressOff(context.Background(), "w1", true))
		r.syncFailed(t, noIP("app.home.dev"))
		if _, ok := r.banner(t); !ok {
			t.Fatal("banner gone")
		}
	})
	t.Run("no change waits", func(t *testing.T) {
		r := bannerRig(t)
		r.zone(t)
		r.aRow(t, "app")
		r.syncFailed(t, noIP("app.home.dev"))
		if _, ok := r.banner(t); !ok {
			t.Fatal("banner gone")
		}
	})
	t.Run("a host has no row", func(t *testing.T) {
		r := bannerRig(t)
		r.zone(t)
		r.aRow(t, "app")
		r.holdOne(t)
		r.syncFailed(t, noIP("app.home.dev", "new.home.dev"))
		if _, ok := r.banner(t); !ok {
			t.Fatal("banner gone")
		}
	})
}

func TestDNSBannerWaitingKeepsTheProviderFailure(t *testing.T) {
	t.Parallel()
	r := bannerRig(t)
	r.zone(t)
	r.aRow(t, "app")
	r.holdOne(t)
	r.syncFailed(t, errors.Join(noIP("app.home.dev"), &dnscap.ZoneError{Zone: "home.dev", Err: errors.New("provider said no")}))
	msg, ok := r.banner(t)
	if !ok || strings.Contains(msg, "looking") || !strings.Contains(msg, "provider said no") {
		t.Fatalf("banner = %q, %v", msg, ok)
	}
	if got := r.o.DNSSyncError(); strings.Contains(got, "looking") || !strings.Contains(got, "provider said no") {
		t.Fatalf("DNSSyncError = %q", got)
	}
}

func TestDNSBannerFollowsTheChange(t *testing.T) {
	t.Parallel()
	r := bannerRig(t)
	ctx := context.Background()
	r.zone(t)
	r.aRow(t, "app")
	r.syncFailed(t, noIP("app.home.dev")) // the sync ran before the change waited
	if _, ok := r.banner(t); !ok {
		t.Fatal("banner missing")
	}
	r.holdOne(t)
	r.o.addressNotices(ctx)
	if msg, ok := r.banner(t); ok {
		t.Fatalf("banner after the change = %q", msg)
	}
	must(t, r.o.DismissAddressChange(ctx, r.admin, "c1"))
	if _, ok := r.banner(t); !ok {
		t.Fatal("banner not back after dismiss")
	}
}
