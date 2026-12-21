package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestLifecycleDNSFailureBlocksDeviceRetirement(t *testing.T) {
	r, ts, s, _ := tsRuntime(t)
	ctx := t.Context()
	raw, err := json.Marshal(map[string]any{"settings": s})
	must(t, err)
	accounts := []removalAccount{{ID: "reviewed", Settings: raw}}
	box := ledger(r.St, s.OAuthClientID)
	ts.split[swPanel] = []string{swIP}
	must(t, box.Put(ctx, keyWritten, []byte("{")))
	if code := r.removeLifecycle(ctx, removeDNS, accounts); code != removeUnverified {
		t.Fatalf("unreadable ledger exit = %d", code)
	}
	must(t, saveJSON(ctx, box, keyWritten, map[string][]string{swPanel: {swIP}}))
	ts.patchCode = 403
	if code := r.removeLifecycle(ctx, removeDNS, accounts); code != removeFailed {
		t.Fatalf("denied cleanup exit = %d", code)
	}
	if code := r.removeLifecycle(ctx, removeDevice, accounts); code != removeUnverified || len(ts.split[swPanel]) != 1 {
		t.Fatalf("device exit = %d, DNS = %v", code, ts.split)
	}
	ts.patchCode = 0
	if code := r.removeLifecycle(ctx, removeDNS, accounts); code != 0 || len(ts.split[swPanel]) != 0 {
		t.Fatalf("retry exit = %d, DNS = %v", code, ts.split)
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

func TestLegacyCleanupHandoffOnlyStopsServing(t *testing.T) {
	r, ts, s, raw := tsRuntime(t)
	r.St = &postRec{delStack: delStack{memBox: newMemBox()}, h: &Handoff{State: "cleanup", Settings: raw}}
	var logouts int
	n := stubNode(t, s, "current", &logouts)
	r.node = n
	ts.split[swPanel] = []string{swIP}
	must(t, saveJSON(t.Context(), ledger(r.St, s.OAuthClientID), keyWritten, map[string][]string{swPanel: {swIP}}))
	r.Tick(t.Context())
	if r.node != nil || !n.closed || logouts != 0 || len(ts.delPaths) != 0 || len(ts.split[swPanel]) != 1 {
		t.Fatal("legacy cleanup must stop the node and leave provider changes to the removal job")
	}
}
