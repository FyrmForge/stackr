package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/netip"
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
	must(t, r.saveDevice(ctx, keyDevCurrent, s, "owned", "owned"))
	must(t, r.saveDevice(ctx, keyDevPending, s, "shared", "shared"))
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

func TestLifecycleRetiresAnAdoptedDeviceWaitingForApproval(t *testing.T) {
	ctx := t.Context()
	fake := newSwitchTS(t, map[string]string{"admin": "own"}, map[string]map[string][]string{"own": {}})
	fake.devs["old"], fake.devs["replacement"] = "own", "own"
	box := &delStack{memBox: newMemBox()}
	r := NewRuntime(box, NewTSAPI(), quietLog)
	r.API.Base = fake.url
	s := devSettings("admin")
	must(t, r.saveDevice(ctx, keyDevCurrent, s, "old", "old"))
	r.Joiner = func(context.Context, Settings, string) (*Node, error) {
		n := stubNode(t, s, "replacement", new(int))
		n.Store = NewSealedStore(box, 0)
		n.poll = func(context.Context) (string, []netip.Addr) { return "NeedsMachineAuth", nil }
		n.ctrlFn = func(context.Context) (bool, bool) { return true, true }
		return n, n.Store.WriteState("_machinekey", []byte("test"))
	}
	must(t, r.Enrol(ctx, s, "test"))
	raw, err := json.Marshal(s)
	must(t, err)
	r.run(ctx, &Handoff{State: "run", Settings: raw, StateKey: base64.StdEncoding.EncodeToString(testKey)})
	if r.pending != nil || box.last.Phase != "joining" || box.last.DeviceID != "replacement" {
		t.Fatalf("replacement not waiting for approval after adoption: %+v", box.last)
	}
	if active, err := box.Get(ctx, activeKey); err != nil || len(active) == 0 {
		t.Fatalf("replacement state was not selected: %v", err)
	}

	r = NewRuntime(box, r.API, quietLog)
	raw, err = json.Marshal(map[string]any{"settings": s})
	must(t, err)
	if code := r.removeLifecycle(ctx, removeDevice, []removalAccount{{ID: "reviewed", Settings: raw}}); code != 0 {
		t.Fatalf("retirement exit = %d", code)
	}
	if fake.hasDev("old") || fake.hasDev("replacement") {
		t.Fatal("retirement left a recorded machine in the tailnet")
	}
}

func TestLifecycleRecordedDevicesAfterRestart(t *testing.T) {
	ctx := t.Context()
	fake := newSwitchTS(t, map[string]string{"admin": "own"}, map[string]map[string][]string{"own": {}})
	fake.devs["current"], fake.devs["pending"] = "own", "own"
	r := NewRuntime(&delStack{memBox: newMemBox()}, NewTSAPI(), quietLog)
	r.API.Base = fake.url
	s := devSettings("admin")
	raw, err := json.Marshal(map[string]any{"settings": s})
	must(t, err)
	accounts := []removalAccount{{ID: "reviewed", Settings: raw}}
	must(t, r.St.Put(ctx, statePrefix+"saved", []byte("sealed")))
	if code := r.removeLifecycle(ctx, removeDevice, accounts); code != removeUnverified {
		t.Fatalf("missing identity exit = %d", code)
	}
	must(t, r.saveDevice(ctx, keyDevCurrent, s, "current", "d"))
	must(t, r.saveDevice(ctx, keyDevAdopted+"old", s, "current", "d"))
	must(t, r.saveDevice(ctx, keyDevPending, devSettings("other"), "pending", "d-1"))
	if code := r.removeLifecycle(ctx, removeDevice, accounts); code != removeUnverified || !fake.hasDev("current") {
		t.Fatalf("mixed clients exit = %d", code)
	}
	must(t, r.saveDevice(ctx, keyDevPending, s, "pending", "d-1"))
	if code := r.removeLifecycle(ctx, removeDevice, accounts); code != 0 || fake.hasDev("current") || fake.hasDev("pending") {
		t.Fatalf("retirement exit = %d", code)
	}
}

func TestLifecycleHeadscaleRequiresManualCleanup(t *testing.T) {
	r, _, _, _ := tsRuntime(t)
	s := Settings{Mode: modeHeadscale, Tag: "tag:stackr", DeviceName: "d", ControlURL: "https://hs.example.com"}
	raw, err := json.Marshal(map[string]any{"settings": s})
	must(t, err)
	for _, step := range []string{removeDNS, removeDevice} {
		if code := r.removeLifecycle(t.Context(), step, []removalAccount{{ID: "reviewed", Settings: raw}}); code != removeManual {
			t.Fatalf("%s exit = %d", step, code)
		}
	}
}
