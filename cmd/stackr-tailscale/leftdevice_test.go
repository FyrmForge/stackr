package main

import (
	"context"
	"strings"
	"testing"
	"time"
)

func cleanupHandoff(raw []byte) *Handoff {
	return &Handoff{State: "cleanup", Settings: raw, StateKey: ""}
}

// After a restart the connector has no node to ask: the device it wrote down when it adopted it is the one
// deleted and named (the real name, not the one in the settings, and not none).
func TestCleanupAfterARestartUsesTheWrittenDevice(t *testing.T) {
	r, ts, s, raw := tsRuntime(t)
	ctx := context.Background()
	must(t, saveJSON(ctx, r.St, keyDevCurrent, deviceRec{Mode: modeTailscale, Client: ledgerID(s.OAuthClientID), ID: "nCUR", Name: "d-1"}))
	r.cleanup(ctx, cleanupHandoff(raw))
	got := r.St.(*delStack).last
	if got.DeviceName != "d-1" || got.DeviceID != "nCUR" || !got.DeviceDeleted || len(deletes(ts)) != 1 || !strings.Contains(deletes(ts)[0], "/device/nCUR") {
		t.Fatalf("status %+v del %v", got, ts.delPaths)
	}
	// the delete is refused: the status names that device, not the settings' name
	r2, ts2, s2, raw2 := tsRuntime(t)
	ts2.delCode = 403
	must(t, saveJSON(ctx, r2.St, keyDevCurrent, deviceRec{Mode: modeTailscale, Client: ledgerID(s2.OAuthClientID), ID: "nCUR", Name: "d-1"}))
	r2.cleanup(ctx, cleanupHandoff(raw2))
	if got := r2.St.(*delStack).last; got.DeviceName != "d-1" || got.DeviceDeleted {
		t.Fatalf("status %+v", got)
	}
}

// A removal while a device joined and waits to be adopted: it is taken off too, and one that stays is named by its own name.
func TestCleanupTakesAnUnadoptedDeviceOffToo(t *testing.T) {
	r, ts, s, raw := tsRuntime(t)
	ctx := context.Background()
	r.node = stubNode(t, s, "nCUR", new(int))
	r.pending = stubNode(t, s, "nPEND", new(int))
	r.pending.selfFn = func(context.Context) (string, string) { return "nPEND", "d-2" }
	r.cleanup(ctx, cleanupHandoff(raw))
	got := r.St.(*delStack).last
	dels := deletes(ts)
	if len(dels) != 2 || got.RetiredNote != "" || r.pending != nil {
		t.Fatalf("del %v status %+v", dels, got)
	}
	// the delete is refused: both are named, the pending one by its name
	r2, ts2, s2, raw2 := tsRuntime(t)
	ts2.delCode = 403
	r2.node = stubNode(t, s2, "nCUR", new(int))
	r2.pending = stubNode(t, s2, "nPEND", new(int))
	r2.pending.selfFn = func(context.Context) (string, string) { return "nPEND", "d-2" }
	r2.cleanup(ctx, cleanupHandoff(raw2))
	got = r2.St.(*delStack).last
	if got.DeviceName != "d" || got.DeviceDeleted || !strings.Contains(got.RetiredNote, "d-2") {
		t.Fatalf("status %+v", got)
	}
}

// A removal while the replaced device is not settled yet: it is taken off first.
func TestCleanupSettlesAReplacedDevice(t *testing.T) {
	r, ts, s, raw := tsRuntime(t)
	ctx := context.Background()
	r.node = stubNode(t, s, "nNEW", new(int))
	r.retiring = stubNode(t, s, "nOLD", new(int))
	r.cleanup(ctx, cleanupHandoff(raw))
	if r.retiring != nil || len(deletes(ts)) != 2 {
		t.Fatalf("retiring %v del %v", r.retiring, ts.delPaths)
	}
}

// A candidate recorded before a restart (nothing in memory) is taken off by an uninstall, or named when it cannot be.
func TestCleanupReadsARecordedPendingDevice(t *testing.T) {
	ctx := context.Background()
	r, ts, s, raw := tsRuntime(t)
	must(t, saveJSON(ctx, r.St, keyDevPending, deviceRec{Mode: modeTailscale, Client: ledgerID(s.OAuthClientID), ID: "nPEND", Name: "d-2"}))
	r.cleanup(ctx, cleanupHandoff(raw))
	if len(deletes(ts)) != 1 || !strings.Contains(deletes(ts)[0], "/device/nPEND") || r.retired.note != "" {
		t.Fatalf("del %v note %q", ts.delPaths, r.retired.note)
	}
	r2, ts2, s2, raw2 := tsRuntime(t)
	ts2.delCode = 403
	must(t, saveJSON(ctx, r2.St, keyDevPending, deviceRec{Mode: modeTailscale, Client: ledgerID(s2.OAuthClientID), ID: "nPEND", Name: "d-2"}))
	r2.cleanup(ctx, cleanupHandoff(raw2))
	if got := r2.St.(*delStack).last; !strings.Contains(got.RetiredNote, "d-2") {
		t.Fatalf("status %+v", got)
	}
}

// An unadopted device that cannot be deleted (expiry, or replaced by a new enrolment) is named, not forgotten.
func TestDiscardedDeviceThatStaysIsNamed(t *testing.T) {
	ctx := context.Background()
	r, ts, s, _ := tsRuntime(t)
	ts.delCode = 403
	old := stubNode(t, s, "nOLD", new(int))
	old.selfFn = func(context.Context) (string, string) { return "nOLD", "d-1" }
	r.pending, r.pendAt = old, time.Now().Add(-time.Hour)
	r.Tick(ctx)
	if !strings.Contains(r.retired.note, "d-1") {
		t.Fatalf("note %q", r.retired.note)
	}
}

// A failed split cleanup with no node (after a restart) reports the phase honestly: nothing answers DNS here.
func TestFailedCleanupWithoutANodeIsNotJoined(t *testing.T) {
	ctx := context.Background()
	r, ts, s, raw := tsRuntime(t)
	must(t, saveJSON(ctx, ledger(r.St, s.OAuthClientID), keyWritten, map[string][]string{swPanel: {swIP}}))
	ts.split[swPanel] = []string{swIP}
	ts.patchCode = 403
	r.cleanup(ctx, cleanupHandoff(raw))
	if got := r.St.(*delStack).last; got.Cleanup != "failed" || got.Phase != "failed" {
		t.Fatalf("status %+v", got)
	}
	// with a live node it keeps answering, so it stays joined
	r.node = stubNode(t, s, "n1", new(int))
	r.cleanup(ctx, cleanupHandoff(raw))
	if got := r.St.(*delStack).last; got.Cleanup != "failed" || got.Phase != "joined" {
		t.Fatalf("status %+v", got)
	}
}
