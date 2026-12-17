package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/netip"
	"strings"
	"testing"
)

// A connector that restarted before the old client's entries were cleaned tells of them in Tailscale mode too.
func TestOrphanLedgerIsToldInTailscaleMode(t *testing.T) {
	ctx := context.Background()
	box := &delStack{memBox: newMemBox()}
	must(t, saveJSON(ctx, ledger(box, "A"), keyWritten, ours()))
	must(t, saveJSON(ctx, ledger(box, "B"), keyWritten, map[string][]string{"mine.example.com": {swIP}}))
	r := &Runtime{St: box, Log: quietLog, API: NewTSAPI()}
	r.orphanSplit(ctx, swSettings(modeTailscale, "B"))
	n := r.retired.note
	if !strings.Contains(n, swPanel) || !strings.Contains(n, swSite) || strings.Contains(n, "mine.example.com") || !strings.Contains(n, "may be left") {
		t.Fatalf("note = %q", n)
	}
	if len(r.retired.dropLedgers) != 1 {
		t.Fatalf("drop = %v", r.retired.dropLedgers)
	}
}

// A device that joined and was replaced before stackr adopted it is logged out and deleted, not left in the tailnet.
func TestReplacedPendingEnrolmentIsDeleted(t *testing.T) {
	r, ts, s, _ := tsRuntime(t)
	logouts, n := 0, 0
	r.Joiner = func(context.Context, Settings, string) (*Node, error) {
		n++
		return stubNode(t, s, "nP"+string(rune('0'+n)), &logouts), nil
	}
	ctx := context.Background()
	must(t, r.Enrol(ctx, s, "k1"))
	must(t, r.Enrol(ctx, s, "k2"))
	if logouts != 1 || len(ts.delPaths) != 1 || ts.delPaths[0] != "DELETE /api/v2/device/nP1 Bearer tok" {
		t.Fatalf("logouts=%d del=%v", logouts, ts.delPaths)
	}
}

// A rotated secret of the same client is the one every later cleanup uses.
func TestRotatedSecretReachesTheNode(t *testing.T) {
	r, _, s, _ := tsRuntime(t)
	rec := &addrRec{}
	r.St, r.Warn = rec, newWarner(rec)
	r.node = stubNode(t, s, "n1", new(int))
	s2 := s
	s2.OAuthSecret = "rotated"
	raw, _ := json.Marshal(s2)
	r.run(context.Background(), &Handoff{State: "run", Settings: raw, StateKey: base64.StdEncoding.EncodeToString(testKey)})
	if r.node.S.OAuthSecret != "rotated" {
		t.Fatalf("node still holds %q", r.node.S.OAuthSecret)
	}
}

// A refused write (4xx) did not land: its pending names are not ours, an equal entry that shows up later is foreign.
func TestRefusedWriteIsNotOwnership(t *testing.T) {
	ctx := context.Background()
	box, api := newMemBox(), &fakeSplit{dns: map[string][]string{}}
	api.patchFn = func() error { return &APIError{Status: 403, Msg: "no"} }
	want := map[string][]string{"a.example.com": {"100.1.1.1"}}
	if _, err := SyncSplit(ctx, api, "t", box, want, nil); err == nil {
		t.Fatal("want the refusal")
	}
	if box.m[keyPending] != nil {
		t.Fatal("pending kept after a refusal")
	}
	api.patchFn = nil
	api.dns["a.example.com"] = []string{"100.1.1.1"} // an administrator adds the same value
	res, err := SyncSplit(ctx, api, "t", box, want, nil)
	if err != nil || len(res.Foreign) != 1 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	// a lost reply (no HTTP answer) keeps pending: the entry may be ours
	box2, api2 := newMemBox(), &fakeSplit{dns: map[string][]string{}}
	api2.patchFn = func() error { return errors.New("Tailscale could not be reached") }
	_, _ = SyncSplit(ctx, api2, "t", box2, want, nil)
	if box2.m[keyPending] == nil {
		t.Fatal("pending lost with the reply")
	}
}

// The panel reads the same keys (internal/service tsLedgerKey): this value is pinned in both places.
func TestLedgerKeyIsPinned(t *testing.T) {
	if got := ledgerID("client-1"); got != "5704de18fc6045e4" {
		t.Fatalf("ledgerID = %s", got)
	}
}

// One foreign split DNS name is reported by name; the generation still counts as applied for the others.
func TestForeignNameDoesNotWithholdTheGeneration(t *testing.T) {
	r, ts, s, _ := tsRuntime(t)
	ts.split["wiki.example.com"] = []string{"9.9.9.9"}
	nd := stubNode(t, s, "n1", new(int))
	nd.IP4 = netip.MustParseAddr(swIP)
	st := Status{}
	warn := map[string]string{}
	inv := Inventory{Generation: "g1", Complete: true}
	r.syncSplit(context.Background(), s, nd, map[string][]string{"wiki.example.com": {swIP}, "app.example.com": {swIP}}, nil, inv, warn, &st)
	if st.DNSGeneration != "g1" || len(st.DNSForeign) != 1 || st.DNSForeign[0] != "wiki.example.com" || warn[wForeign] == "" {
		t.Fatalf("status %+v warn %v", st, warn)
	}
	if got := ts.split["app.example.com"]; len(got) != 1 || got[0] != swIP {
		t.Fatalf("the other name was not written: %v", ts.split)
	}
}

type invStack struct {
	*delStack
	inv Inventory
}

func (s *invStack) Addresses(context.Context) (Inventory, error) { return s.inv, nil }

// After a restart with an incomplete inventory the last good list still answers: private names are not refused.
func TestLastGoodHostsSurviveARestart(t *testing.T) {
	ctx := context.Background()
	key := base64.StdEncoding.EncodeToString(testKey)
	box := &invStack{delStack: &delStack{memBox: newMemBox()}}
	start := func() (*Runtime, []byte) {
		r, _, raw := headscaleTagRuntime(t, "Running", []string{"tag:stackr"})
		r.St, r.Warn = box, newWarner(box)
		r.started = r.started.Add(-listenerGrace * 2)
		n := r.node
		n.IP4, n.served = netip.MustParseAddr(swIP), true
		n.DNS = NewDNSHandler(n.IP4, netip.Addr{})
		n.probeFn = func(context.Context, string) error { return nil }
		return r, raw
	}
	r, raw := start()
	box.inv = Inventory{Generation: "g1", Complete: true, Addresses: []Address{{Host: "wiki.example.com", Private: true, PrivateDNS: true}}}
	r.run(ctx, &Handoff{State: "run", Settings: raw, StateKey: key})
	if !r.node.DNS.state.Load().hosts["wiki.example.com"] {
		t.Fatal("the complete list was not served")
	}
	r2, raw2 := start() // a restart: nothing in memory
	box.inv = Inventory{Generation: "g2", Complete: false}
	r2.run(ctx, &Handoff{State: "run", Settings: raw2, StateKey: key})
	if !r2.node.DNS.state.Load().hosts["wiki.example.com"] {
		t.Fatal("a restart with an incomplete inventory refuses the private names")
	}
	// a later complete list replaces it
	box.inv = Inventory{Generation: "g3", Complete: true}
	r2.run(ctx, &Handoff{State: "run", Settings: raw2, StateKey: key})
	if r2.node.DNS.state.Load().hosts["wiki.example.com"] {
		t.Fatal("a complete list did not replace the old one")
	}
}

// Headscale with no host left: a file applied before has to be replaced by the empty one (the owner confirms it); with none ever applied nothing is awaited.
func TestHeadscaleEmptyListConfirmation(t *testing.T) {
	ctx := context.Background()
	key := base64.StdEncoding.EncodeToString(testKey)
	for name, c := range map[string]struct {
		applied string
		want    bool
	}{"never applied": {"", true}, "an old file applied": {"oldhash", false}, "the empty file applied": {RecordsHash(nil, netip.MustParseAddr(swIP)), true}} {
		t.Run(name, func(t *testing.T) {
			box := &invStack{delStack: &delStack{memBox: newMemBox()}, inv: Inventory{Generation: "g1", Complete: true}}
			r, _, raw := headscaleTagRuntime(t, "Running", []string{"tag:stackr"})
			r.St, r.Warn = box, newWarner(box)
			r.started = r.started.Add(-listenerGrace * 2)
			r.node.IP4, r.node.served = netip.MustParseAddr(swIP), true
			r.node.DNS = NewDNSHandler(r.node.IP4, netip.Addr{})
			r.node.probeFn = func(context.Context, string) error { return nil }
			r.run(ctx, &Handoff{State: "run", Settings: raw, StateKey: key, HeadscaleApplied: c.applied})
			if got := box.last.DNSGeneration == "g1"; got != c.want {
				t.Fatalf("confirmed=%v want %v", got, c.want)
			}
		})
	}
}
