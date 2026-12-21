package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"
)

type transientInventoryBox struct {
	Stackr
	fail        bool
	landed      bool
	readFailure string
	offline     bool
}

func (b *transientInventoryBox) Put(ctx context.Context, k string, v []byte) error {
	if b.fail && k == keyDNSInventory {
		b.fail = false
		if b.landed {
			if err := b.Stackr.Put(ctx, k, v); err != nil {
				return err
			}
		}
		return errors.New("temporary storage error")
	}
	return b.Stackr.Put(ctx, k, v)
}

func TestPrivateInventoryRetriesFailedSave(t *testing.T) {
	ctx := t.Context()
	b := &transientInventoryBox{Stackr: &delStack{memBox: newMemBox()}}
	r := &Runtime{St: b, Log: quietLog}
	inv := Inventory{Complete: true, PrivateRecordsGeneration: "one", PrivateRecords: []PrivateRecord{{"wiki.example.com", "wiki.example.com", "TXT", "old"}}}
	r.updatePrivateInventory(ctx, inv)
	b.fail = true
	inv.PrivateRecords = []PrivateRecord{{"wiki.example.com", "wiki.example.com", "TXT", "new"}}
	r.updatePrivateInventory(ctx, inv)
	r.updatePrivateInventory(ctx, inv)
	restarted := &Runtime{St: b, Log: quietLog}
	if got := restarted.privateInventory(ctx).Records; len(got) != 1 || got[0].Value != "new" {
		t.Fatalf("restart restored %v despite a second successful inventory fetch", got)
	}
}

func (b *transientInventoryBox) Get(ctx context.Context, k string) ([]byte, error) {
	if k == b.readFailure {
		return nil, errors.New("read unavailable")
	}
	return b.Stackr.Get(ctx, k)
}

func (b *transientInventoryBox) Addresses(ctx context.Context) (Inventory, error) {
	if b.offline {
		return Inventory{}, errors.New("inventory offline")
	}
	return b.Stackr.Addresses(ctx)
}

func cachedSite(host, txt string) Inventory {
	return Inventory{Complete: true, Addresses: []Address{priv(host)}, PrivateRecordsGeneration: "g", PrivateRecords: []PrivateRecord{{host, host, "TXT", txt}}}
}

func TestDNSInventoryRetryAndOfflineRestart(t *testing.T) {
	p := newPartialRig(t)
	b := &transientInventoryBox{Stackr: p.box}
	start := func() *Runtime {
		r := p.start()
		r.St, r.Warn = b, newWarner(b)
		return r
	}
	r := start()
	const old = "old.example.com"
	const host = "wiki.example.com"
	p.pass(r, cachedSite(old, "before"))
	b.fail = true
	inv := cachedSite(host, "after")
	p.pass(r, inv)
	if p.box.set[wDNSCache] == "" || !p.served(r, host) || p.served(r, old) {
		t.Fatal("failed save must warn and serve the latest hosts")
	}
	r.run(t.Context(), &Handoff{State: "run", Settings: p.raw, StateKey: "invalid"})
	if p.box.set[wDNSCache] == "" || p.box.set[wState] == "" {
		t.Fatalf("early return lost warnings: %v", p.box.set)
	}
	b.offline = true
	p.pass(r, Inventory{})
	if p.box.set[wDNSCache] == "" || !p.served(r, host) || p.served(r, old) {
		t.Fatal("offline fallback discarded unsaved changes")
	}
	// A restart that can read only the older snapshot has no evidence
	// that the unsaved changes landed. Keep the previous process's warning.
	offline := start()
	p.pass(offline, Inventory{})
	if p.box.set[wDNSCache] == "" || !p.served(offline, old) || p.served(offline, host) {
		t.Fatal("offline restart must keep the warning and use the last committed hosts")
	}
	b.offline = false
	p.pass(r, inv)
	if p.box.set[wDNSCache] != "" {
		t.Fatalf("warning after successful retry: %v", p.box.set)
	}
	writes := p.box.puts[keyDNSInventory]
	p.pass(r, inv)
	if writes != 2 || p.box.puts[keyDNSInventory] != writes {
		t.Fatalf("expected only initial save and retry, got %v", p.box.puts)
	}
	b.offline = true
	restarted := start()
	p.pass(restarted, Inventory{})
	if !p.served(restarted, host) || p.served(restarted, old) {
		t.Fatal("stale hosts after offline restart")
	}
	addr := startDNS(t, restarted.node.DNS)
	for _, typ := range []uint16{dns.TypeA, dns.TypeTXT} {
		result, _, err := (&dns.Client{Timeout: time.Second}).Exchange(new(dns.Msg).SetQuestion(dns.Fqdn(host), typ), addr)
		must(t, err)
		if len(result.Answer) != 1 {
			t.Fatalf("missing answer for %d: %v", typ, result)
		}
		if typ == dns.TypeTXT && !slices.Equal(result.Answer[0].(*dns.TXT).Txt, []string{"after"}) {
			t.Fatalf("stale record: %v", result)
		}
		if typ == dns.TypeA && result.Answer[0].(*dns.A).A.String() != swIP {
			t.Fatalf("wrong address: %v", result)
		}
	}
}

func TestDNSInventoryLostReplyThenRevert(t *testing.T) {
	ctx := t.Context()
	box := &delStack{memBox: newMemBox()}
	b := &transientInventoryBox{Stackr: box}
	r := &Runtime{St: b, Log: quietLog}
	const host = "wiki.example.com"
	r.updatePrivateInventory(ctx, cachedSite(host, "original"))
	b.fail, b.landed = true, true
	r.updatePrivateInventory(ctx, cachedSite(host, "changed"))
	b.fail, b.landed = true, false
	r.updatePrivateInventory(ctx, cachedSite(host, "newer"))
	r.updatePrivateInventory(ctx, cachedSite(host, "original"))
	restarted := &Runtime{St: b, Log: quietLog}
	got := restarted.privateInventory(ctx)
	if len(got.Records) != 1 || got.Records[0].Value != "original" || box.puts[keyDNSInventory] != 3 {
		t.Fatalf("lost reply was not repaired: %+v writes %v", got, box.puts)
	}
	r.updatePrivateInventory(ctx, Inventory{Complete: true, Addresses: []Address{priv(host)}, PrivateRecordsGeneration: "empty"})
	r.updatePrivateInventory(ctx, Inventory{Complete: true, Addresses: []Address{priv(host)}, PrivateRecordsGeneration: "empty", PrivateRecords: []PrivateRecord{}})
	if box.puts[keyDNSInventory] != 4 {
		t.Fatalf("empty list rewrote snapshot: %v", box.puts)
	}
}

func TestDNSInventoryLegacyReadsAndMigration(t *testing.T) {
	for _, key := range []string{keyHosts, keyPrivateInventory, keyDNSInventory} {
		t.Run(key, func(t *testing.T) {
			ctx := t.Context()
			box := &delStack{memBox: newMemBox()}
			const old = "old.example.com"
			const fresh = "new.example.com"
			must(t, saveJSON(ctx, box, keyHosts, []string{old}))
			must(t, saveJSON(ctx, box, keyPrivateInventory, privateDNSCache{Held: []string{old}, Records: cachedSite(old, "legacy").PrivateRecords}))
			b := &transientInventoryBox{Stackr: box, readFailure: key}
			r := &Runtime{St: b, Log: quietLog}
			partial := cachedSite(fresh, "current")
			partial.Complete = false
			got := r.updatePrivateInventory(ctx, partial)
			if !slices.Contains(got.Hosts, fresh) || r.inventory.warning == "" || box.puts[keyDNSInventory] != 0 {
				t.Fatalf("unsafe partial save: %+v", got)
			}
			b.readFailure = ""
			got = r.privateInventory(ctx)
			if len(got.Hosts) != 2 || len(got.Held) != 2 || len(got.Records) != 1 || got.Records[0].Value != "current" {
				t.Fatalf("mixed legacy records: %+v", got)
			}
			b.fail = true
			r.updatePrivateInventory(ctx, cachedSite(fresh, "current"))
			if box.puts[keyDNSInventory] != 0 || r.inventory.warning == "" {
				t.Fatal("interrupted migration appeared successful")
			}
			restarted := &Runtime{St: b, Log: quietLog}
			if cached := restarted.privateInventory(ctx); len(cached.Records) != 0 || !slices.Equal(cached.Hosts, []string{old}) {
				t.Fatalf("unsafe legacy restore: %+v", cached)
			}
			restarted.updatePrivateInventory(ctx, cachedSite(fresh, "current"))
			b.readFailure = keyHosts
			migrated := (&Runtime{St: b, Log: quietLog}).privateInventory(ctx)
			if !slices.Equal(migrated.Hosts, []string{fresh}) || len(migrated.Records) != 1 {
				t.Fatalf("bad migration: %+v", migrated)
			}
		})
	}
}

func TestDNSInventoryUnreadableBaseline(t *testing.T) {
	ctx := t.Context()
	for _, invalid := range []string{"{", "null", "{}", `{"version":9}`} {
		box := &delStack{memBox: newMemBox()}
		box.m[keyDNSInventory] = []byte(invalid)
		r := &Runtime{St: box, Log: quietLog}
		partial := cachedSite("wiki.example.com", "new")
		partial.Complete = false
		r.updatePrivateInventory(ctx, partial)
		if string(box.m[keyDNSInventory]) != invalid || r.inventory.warning == "" {
			t.Fatalf("partial replaced %q", invalid)
		}
		r.updatePrivateInventory(ctx, cachedSite("wiki.example.com", "complete"))
		if r.inventory.warning != "" || box.puts[keyDNSInventory] != 1 {
			t.Fatalf("complete inventory could not repair %q", invalid)
		}
	}
}

func TestDNSInventoryWithheldDuringReadOutage(t *testing.T) {
	ctx := t.Context()
	box := &delStack{memBox: newMemBox()}
	const host = "wiki.example.com"
	(&Runtime{St: box, Log: quietLog}).updatePrivateInventory(ctx, cachedSite(host, "previous"))
	b := &transientInventoryBox{Stackr: box, readFailure: keyDNSInventory}
	r := &Runtime{St: b, Log: quietLog}
	r.updatePrivateInventory(ctx, Inventory{})
	b.readFailure = ""
	got := r.privateInventory(ctx)
	if len(got.Records) != 0 || !slices.Contains(got.Held, host) {
		t.Fatalf("withheld data returned: %+v", got)
	}
	r.updatePrivateInventory(ctx, Inventory{PrivateRecordsGeneration: "restored"})
	if got := (&Runtime{St: box, Log: quietLog}).privateInventory(ctx); len(got.Records) != 0 {
		t.Fatalf("old values persisted: %+v", got)
	}
}

func TestDNSInventorySizeLimit(t *testing.T) {
	ctx := t.Context()
	box := &delStack{memBox: newMemBox()}
	r := &Runtime{St: box, Log: quietLog}
	const host = "wiki.example.com"
	inv := cachedSite(host, "")
	template := privateDNSCache{Version: 1, Hosts: inv.Hosts(), Held: inv.ProbeHosts(), Records: inv.PrivateRecords}
	raw, err := json.Marshal(template)
	must(t, err)
	inv.PrivateRecords[0].Value = strings.Repeat("x", maxDNSInventory-len(raw))
	r.updatePrivateInventory(ctx, inv)
	if len(box.m[keyDNSInventory]) != maxDNSInventory {
		t.Fatal("snapshot at limit was not saved")
	}
	inv.PrivateRecords[0].Value += "x"
	r.updatePrivateInventory(ctx, inv)
	if r.inventory.warning == "" || !r.inventory.dirty || box.puts[keyDNSInventory] != 1 {
		t.Fatal("oversize update should retain previous snapshot and warn")
	}
	r.updatePrivateInventory(ctx, cachedSite(host, "small"))
	if r.inventory.warning != "" || box.puts[keyDNSInventory] != 2 {
		t.Fatal("cache failed to recover after shrinking")
	}
}
