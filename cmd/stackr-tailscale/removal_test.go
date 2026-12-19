package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync/atomic"
	"testing"
)

// Removal keeps answering DNS until our split DNS entries are gone: a failed removal leaves the node serving
// (the panel's name returns an empty answer), a finished one stops it.
func TestCleanupServesUntilEntriesAreGone(t *testing.T) {
	r, ts, s, raw := tsRuntime(t)
	ctx := context.Background()
	must(t, saveJSON(ctx, ledger(r.St, s.OAuthClientID), keyWritten, map[string][]string{swPanel: {swIP}}))
	ts.split[swPanel] = []string{swIP}
	n := stubNode(t, s, "n1", new(int))
	n.served = true
	n.DNS = NewDNSHandler(netip.MustParseAddr(swIP), netip.Addr{})
	n.DNS.SetPanel(swPanel, true)
	r.node = n
	h := &Handoff{State: "cleanup", Settings: raw, StateKey: ""}

	ts.patchCode = 403
	r.cleanup(ctx, h)
	if got := r.St.(*delStack).last; got.Cleanup != "failed" || !n.served {
		t.Fatalf("a failed removal stopped the node: served=%v status=%+v", n.served, got)
	}
	if n.DNS.state.Load().ready {
		t.Fatal("the panel's name is still answered with the private address")
	}
	ts.patchCode = 0
	r.cleanup(ctx, h)
	if got := r.St.(*delStack).last; got.Cleanup != "done" || n.served {
		t.Fatalf("after the entries were removed: served=%v status=%+v", n.served, got)
	}
	if _, ok := ts.split[swPanel]; ok {
		t.Fatal("entry left")
	}
}

// A call to the Tailscale API opens its own connection: one that went stale (container paused, NAT forgot it) can never hang the next.
func TestAPIKeepsNoConnections(t *testing.T) {
	var conns atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{}`)) }))
	srv.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		if st == http.StateNew {
			conns.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()
	a := NewTSAPI()
	a.Base = srv.URL
	for range 3 {
		if _, err := a.GetSplit(context.Background(), "t"); err != nil {
			t.Fatal(err)
		}
	}
	if conns.Load() != 3 {
		t.Fatalf("%d connections for 3 calls", conns.Load())
	}
}
