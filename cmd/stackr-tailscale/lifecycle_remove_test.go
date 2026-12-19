package main

import (
	"encoding/json"
	"testing"
)

func TestLifecycleCleanupLeavesForeignAndDriftedDNS(t *testing.T) {
	ctx := t.Context()
	r, provider, s, _ := tsRuntime(t)
	owned, edited, foreign := "owned.example.com", "edited.example.com", "foreign.example.com"
	provider.split[owned] = []string{"100.64.0.1"}
	provider.split[edited] = []string{"100.64.0.9"}
	provider.split[foreign] = []string{"100.64.0.1"}
	box := ledger(r.St, s.OAuthClientID)
	must(t, saveJSON(ctx, box, keyWritten, map[string][]string{
		owned: {"100.64.0.1"}, edited: {"100.64.0.1"},
	}))
	raw, _ := json.Marshal(map[string]any{"settings": s})
	accounts := []removalAccount{{ID: "reviewed", Settings: raw}}
	if code := r.removeLifecycle(ctx, removeDNS, accounts); code != 0 {
		t.Fatalf("DNS cleanup exit = %d", code)
	}
	if _, exists := provider.split[owned]; exists || len(provider.split[edited]) == 0 || len(provider.split[foreign]) == 0 {
		t.Fatalf("cleanup wrote outside its ledger: %v", provider.split)
	}
}

func TestLifecycleCleanupRequiresEvidenceForPendingDNS(t *testing.T) {
	ctx := t.Context()
	r, provider, s, _ := tsRuntime(t)
	provider.split["pending.example.com"] = []string{"100.64.0.1"}
	must(t, saveJSON(ctx, ledger(r.St, s.OAuthClientID), keyPending, Pending{Set: map[string][]string{
		"pending.example.com": {"100.64.0.1"},
	}}))
	raw, _ := json.Marshal(map[string]any{"settings": s})
	if code := r.removeLifecycle(ctx, removeDNS, []removalAccount{{ID: "reviewed", Settings: raw}}); code != removeUnverified {
		t.Fatalf("unverified pending DNS exit = %d", code)
	}
	if len(provider.split["pending.example.com"]) != 1 {
		t.Fatal("a pending intent deleted a live record")
	}
}

func TestLifecycleRetiresOnlyRecordedDeviceInItsOwnTailnet(t *testing.T) {
	ctx := t.Context()
	fake := newSwitchTS(t, map[string]string{"admin": "own"}, map[string]map[string][]string{"own": {}})
	fake.devs["owned"], fake.devs["shared"] = "own", "own"
	fake.ext["shared"] = true
	r := NewRuntime(&delStack{memBox: newMemBox()}, NewTSAPI(), quietLog)
	r.API.Base = fake.url
	s := Settings{Mode: modeTailscale, OAuthClientID: "admin", OAuthSecret: "secret"}
	raw, _ := json.Marshal(map[string]any{"settings": s})
	accounts := []removalAccount{{ID: "reviewed", Settings: raw}}
	r.saveDevice(ctx, keyDevCurrent, s, "owned", "owned")
	r.saveDevice(ctx, keyDevPending, s, "shared", "shared")
	if code := r.removeLifecycle(ctx, removeDevice, accounts); code != removeManual {
		t.Fatalf("shared device exit = %d", code)
	}
	if !fake.hasDev("owned") || !fake.hasDev("shared") {
		t.Fatal("retirement started before verifying every device")
	}
	must(t, r.St.Delete(ctx, keyDevPending))
	if code := r.removeLifecycle(ctx, removeDevice, accounts); code != 0 {
		t.Fatalf("owned device exit = %d", code)
	}
	if fake.hasDev("owned") || !fake.hasDev("shared") {
		t.Fatal("retirement removed the wrong device")
	}
}
