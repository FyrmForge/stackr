package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The last check outlives a restart: the Update tab reads it back.
func TestLastUpgradeCheckRemembered(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	gh := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		_, _ = rw.Write([]byte(`{"tag_name":"v0.9.0"}`))
	}))
	defer gh.Close()
	dg := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		_, _ = rw.Write([]byte("sha256:" + strings.Repeat("a", 64)))
	}))
	defer dg.Close()
	w := newWorld(t, withSetup(func(o *Orchestrator) {
		o.upgrade.URL, o.upgrade.Version, o.upgrade.DigestFmt = gh.URL, "v0.8.1", dg.URL+"/%s"
	}))
	// building returns a throwaway panel on the same store, as if that build had booted
	building := func(v string) *Orchestrator {
		f := *w.orch.upgrade
		f.Version = v
		return &Orchestrator{store: w.orch.store, upgrade: &f}
	}

	if _, _, ok := w.orch.LastUpgradeCheck(ctx); ok {
		t.Fatal("a check is remembered before any ran")
	}
	if _, _, err := w.orch.CheckUpgrade(ctx); err != nil {
		t.Fatal(err)
	}
	if latest, newer, ok := w.orch.LastUpgradeCheck(ctx); !ok || latest != "v0.9.0" || !newer {
		t.Fatalf("last check = %q newer=%v ok=%v", latest, newer, ok)
	}
	// Once on that release, the same answer reads as up to date.
	w.orch = building("v0.9.0")
	if _, newer, _ := w.orch.LastUpgradeCheck(ctx); newer {
		t.Error("v0.9.0 is newer than itself")
	}
	// A check from before this build was installed is stale: not shown.
	w.orch = building("v0.9.1")
	if latest, _, ok := w.orch.LastUpgradeCheck(ctx); ok {
		t.Errorf("stale check %q still shown", latest)
	}
	// A build ahead of the latest release (a dev build) that made the check
	// itself is not stale: the card and the "Checked" line agree (item 55).
	w.orch = building("v0.9.2-dev.1")
	if _, _, err := w.orch.CheckUpgrade(ctx); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := w.orch.LastUpgradeCheck(ctx); !ok {
		t.Error("a dev build ahead of the release reads as not checked after its own check")
	}
}
