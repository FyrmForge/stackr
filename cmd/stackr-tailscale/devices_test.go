package main

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"
)

func devSettings(client string) Settings {
	return Settings{Mode: modeTailscale, Tag: "tag:stackr", DeviceName: "d", OAuthClientID: client, OAuthSecret: "s3cret"}
}

func devRec(t *testing.T, r *Runtime, key string) (deviceRec, bool) {
	t.Helper()
	rec, ok, err := loadJSON[deviceRec](context.Background(), r.St, key)
	must(t, err)
	return rec, ok
}

// Adoption keeps the device identity even if a later local status read fails.
func TestEnrolWritesThePendingDevice(t *testing.T) {
	r, _, s, _ := tsRuntime(t)
	ctx := context.Background()
	r.Joiner = func(context.Context, Settings, string) (*Node, error) { return stubNode(t, s, "nP", new(int)), nil }
	must(t, r.Enrol(ctx, s, "k"))
	rec, ok := devRec(t, r, keyDevPending)
	if !ok || rec.ID != "nP" || rec.Client != ledgerID(s.OAuthClientID) || rec.Name != "d" {
		t.Fatalf("record = %+v %v", rec, ok)
	}
	r.pending.selfFn = func(context.Context) (string, string) { return "", "" }
	must(t, r.adopt(ctx, testKey, s))
	if _, ok := devRec(t, r, keyDevPending); ok {
		t.Fatal("the pending record outlived adoption")
	}
	adopted, err := r.St.Keys(ctx, keyDevAdopted)
	must(t, err)
	if len(adopted) != 1 {
		t.Fatalf("adopted records = %v", adopted)
	}
	if rec, ok := devRec(t, r, adopted[0]); !ok || rec.ID != "nP" {
		t.Fatalf("adopted record = %+v", rec)
	}
	r.reapDevices(ctx, s, "nP", "d", false)
	if _, ok := devRec(t, r, adopted[0]); ok {
		t.Fatal("the adopted record outlived the confirmed current record")
	}
	if rec, ok := devRec(t, r, keyDevCurrent); !ok || rec.ID != "nP" {
		t.Fatalf("current record = %+v", rec)
	}
}

// Restart before adoption: the unadopted device is deleted when the settings at hand are its client's.
func TestRestartBeforeAdoptionDeletesTheDeviceOfTheSameClient(t *testing.T) {
	r, ts, s, _ := tsRuntime(t)
	ctx := context.Background()
	must(t, saveJSON(ctx, r.St, keyDevPending, deviceRec{Mode: modeTailscale, Client: ledgerID(s.OAuthClientID), ID: "nLOST", Name: "d-1"}))
	r.reapDevices(ctx, s, "nLIVE", "d", false)
	if len(ts.delPaths) != 1 || !strings.Contains(ts.delPaths[0], "/device/nLOST") || r.retired.note != "" {
		t.Fatalf("del=%v note=%q", ts.delPaths, r.retired.note)
	}
	if _, ok := devRec(t, r, keyDevPending); ok {
		t.Fatal("record kept after the delete")
	}
	if cur, ok := devRec(t, r, keyDevCurrent); !ok || cur.ID != "nLIVE" {
		t.Fatalf("current = %+v %v", cur, ok)
	}
}

// Another client's unadopted device cannot be deleted with these settings: it is named in a note, which is
// repeated until it landed, then the record goes. A device that is already gone counts as deleted.
func TestRestartWithAnotherClientNamesTheDevice(t *testing.T) {
	r, ts, _, _ := tsRuntime(t)
	ctx := context.Background()
	other := devSettings("OTHER")
	ts.delCode = 404 // the device is not in this client's tailnet: no proof
	must(t, saveJSON(ctx, r.St, keyDevPending, deviceRec{Mode: modeTailscale, Client: ledgerID("B"), ID: "nB", Name: "d-b"}))
	r.reapDevices(ctx, other, "nLIVE", "d", false)
	if len(deletes(ts)) != 0 || !strings.Contains(r.retired.note, "d-b") || !strings.Contains(r.retired.note, "Machines") {
		t.Fatalf("del=%v note=%q", ts.delPaths, r.retired.note)
	}
	r.post(ctx, Status{Phase: "joined"})
	if _, ok := devRec(t, r, keyDevPending); ok || r.retired.note != "" {
		t.Fatal("record or note kept after the note landed")
	}
	// gone already
	ts.delCode = 404
	must(t, saveJSON(ctx, r.St, keyDevPending, deviceRec{Mode: modeTailscale, Client: ledgerID(other.OAuthClientID), ID: "nGONE", Name: "x"}))
	r.reapDevices(ctx, other, "nLIVE", "d", false)
	if r.retired.note != "" {
		t.Fatalf("a device that is gone raised a note: %q", r.retired.note)
	}
}

// Restart in the middle of a switch, after the new device was adopted and before the old one was retired:
// the old device is in a note (its client is not the one at hand), or deleted when the client is the same.
func TestRestartAfterAdoptionBeforeRetire(t *testing.T) {
	for name, c := range map[string]struct {
		cur     string
		deleted bool
	}{"another client": {"B", false}, "the same client": {"A", true}} {
		t.Run(name, func(t *testing.T) {
			r, ts, _, _ := tsRuntime(t)
			ctx := context.Background()
			if !c.deleted {
				ts.delCode = 404 // not in this client's tailnet
			}
			must(t, saveJSON(ctx, r.St, keyDevCurrent, deviceRec{Mode: modeTailscale, Client: ledgerID("A"), ID: "nA", Name: "d-a"}))
			r.reapDevices(ctx, devSettings(c.cur), "nB", "d-b", false)
			if (len(deletes(ts)) == 1) != c.deleted || (r.retired.note == "") != c.deleted {
				t.Fatalf("del=%v note=%q", ts.delPaths, r.retired.note)
			}
			if cur, _ := devRec(t, r, keyDevCurrent); cur.ID != "nB" {
				t.Fatalf("current = %+v", cur)
			}
		})
	}
}

// Headscale devices cannot be deleted by stackr: always a note.
func TestStrandedHeadscaleNodeIsANote(t *testing.T) {
	r, _, _, _ := tsRuntime(t)
	ctx := context.Background()
	must(t, saveJSON(ctx, r.St, keyDevPending, deviceRec{Mode: modeHeadscale, ID: "7", Name: "hs-node"}))
	r.reapDevices(ctx, swSettings(modeHeadscale, ""), "9", "d", false)
	if !strings.Contains(r.retired.note, "hs-node") || !strings.Contains(r.retired.note, "headscale nodes delete") {
		t.Fatalf("note = %q", r.retired.note)
	}
}

// A new enrolment on a fresh process first deletes the device an earlier process left unadopted.
func TestEnrolReapsAnEarlierUnadoptedDevice(t *testing.T) {
	r, ts, s, _ := tsRuntime(t)
	ctx := context.Background()
	must(t, saveJSON(ctx, r.St, keyDevPending, deviceRec{Mode: modeTailscale, Client: ledgerID(s.OAuthClientID), ID: "nOLDPEND", Name: "d-old"}))
	r.Joiner = func(context.Context, Settings, string) (*Node, error) {
		return stubNode(t, s, "nNEWPEND", new(int)), nil
	}
	must(t, r.Enrol(ctx, s, "k"))
	if len(ts.delPaths) != 1 || !strings.Contains(ts.delPaths[0], "nOLDPEND") {
		t.Fatalf("del=%v", ts.delPaths)
	}
	if rec, _ := devRec(t, r, keyDevPending); rec.ID != "nNEWPEND" {
		t.Fatalf("record = %+v", rec)
	}
}

// A switch that runs in one process raises no note of its own devices: the retire settled the old one.
func TestSwitchInOneProcessLeavesNoFalseNote(t *testing.T) {
	r, ts, sA, _ := tsRuntime(t)
	ctx := context.Background()
	sB := devSettings("B")
	logouts := 0
	r.node = stubNode(t, sA, "nA", &logouts)
	r.reapDevices(ctx, sA, "nA", "d", false) // A is live and written down
	r.Joiner = func(context.Context, Settings, string) (*Node, error) { return stubNode(t, sB, "nB", new(int)), nil }
	must(t, r.Enrol(ctx, sB, "k"))
	must(t, r.adopt(ctx, testKey, sB))
	r.retire(ctx)
	r.reapDevices(ctx, sB, "nB", "d", false)
	if r.retired.note != "" && strings.Contains(r.retired.note, "may still be in your tailnet") {
		t.Fatalf("false note: %q", r.retired.note)
	}
	if cur, _ := devRec(t, r, keyDevCurrent); cur.ID != "nB" {
		t.Fatalf("current = %+v", cur)
	}
	_ = ts
}

// deletes are the DELETE calls the fake Tailscale saw.
func deletes(ts *fakeTS) []string {
	var out []string
	for _, p := range ts.delPaths {
		if strings.HasPrefix(p, "DELETE") {
			out = append(out, p)
		}
	}
	return out
}

// A pass whose status read failed has no live device id: nothing is judged stranded, the live device is not deleted.
func TestReapNeedsAKnownLiveDevice(t *testing.T) {
	r, ts, s, _ := tsRuntime(t)
	ctx := context.Background()
	must(t, saveJSON(ctx, r.St, keyDevCurrent, deviceRec{Mode: modeTailscale, Client: ledgerID(s.OAuthClientID), ID: "nLIVE", Name: "d"}))
	r.reapDevices(ctx, s, "", "", false)
	if len(deletes(ts)) != 0 || r.retired.note != "" {
		t.Fatalf("del=%v note=%q", ts.delPaths, r.retired.note)
	}
	if _, ok := devRec(t, r, keyDevCurrent); !ok {
		t.Fatal("the live device's record was dropped")
	}
}

// The note for a stranded old device lands, and the new device's record, written under the same key, survives it.
func TestStrandedNoteDoesNotEraseTheNewDeviceRecord(t *testing.T) {
	r, ts, _, _ := tsRuntime(t)
	ctx := context.Background()
	ts.delCode = 404 // the old device is not in this client's tailnet: only a note
	must(t, saveJSON(ctx, r.St, keyDevCurrent, deviceRec{Mode: modeTailscale, Client: ledgerID("A"), ID: "nA", Name: "d-a"}))
	r.reapDevices(ctx, devSettings("B"), "nB", "d-b", false)
	r.post(ctx, Status{Phase: "joined"})
	if cur, ok := devRec(t, r, keyDevCurrent); !ok || cur.ID != "nB" {
		t.Fatalf("current = %+v %v", cur, ok)
	}
}

// A second switch before the first replaced node was retired: that node is taken off the tailnet, not just closed.
func TestSecondAdoptionRetiresTheWaitingReplacedNode(t *testing.T) {
	r, ts, s, _ := tsRuntime(t)
	ctx := context.Background()
	logouts := 0
	r.retiring = stubNode(t, s, "nA", &logouts)
	r.node = stubNode(t, s, "nB", new(int))
	r.pending = stubNode(t, s, "nC", new(int))
	must(t, r.adopt(ctx, testKey, s))
	if logouts != 1 || len(deletes(ts)) != 1 || !strings.Contains(deletes(ts)[0], "/device/nA") {
		t.Fatalf("logouts=%d del=%v", logouts, ts.delPaths)
	}
	if id, _ := r.retiring.Self(ctx); r.retiring == nil || id != "nB" {
		t.Fatalf("the middle node is not the one retiring now")
	}
}

// A join that ran out of time after the device registered: the device is taken off, or named when that fails.
func TestFailedJoinThatRegisteredTheDeviceTakesItOff(t *testing.T) {
	ctx := context.Background()
	for _, refused := range []bool{false, true} {
		r, ts, s, _ := tsRuntime(t)
		if refused {
			ts.delCode = 403
		}
		n := stubNode(t, s, "nJ", new(int))
		n.selfFn = func(context.Context) (string, string) { return "nJ", "d-1" }
		n.poll = func(context.Context) (string, []netip.Addr) { return "NoState", nil }
		n.upFn = func(context.Context) error { return errors.New("timed out") }
		if _, err := r.upNode(ctx, s, n); err == nil {
			t.Fatal("no error")
		}
		if refused {
			if !strings.Contains(r.retired.note, "d-1") {
				t.Fatalf("note %q", r.retired.note)
			}
		} else if len(deletes(ts)) != 1 || r.retired.note != "" {
			t.Fatalf("del %v note %q", ts.delPaths, r.retired.note)
		}
	}
}

// A join that used the caller's whole budget still has its node asked: the device is written down, a Headscale node waiting for approval is kept.
func TestEnrolReadsTheNodeAfterTheBudgetIsGone(t *testing.T) {
	r, _, s, _ := tsRuntime(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	n := stubNode(t, s, "nP", new(int))
	n.selfFn = func(c context.Context) (string, string) {
		if c.Err() != nil {
			return "", ""
		}
		return "nP", "d-1"
	}
	r.Joiner = func(context.Context, Settings, string) (*Node, error) { return n, nil }
	must(t, r.Enrol(ctx, s, "k"))
	if rec, ok := devRec(t, r, keyDevPending); !ok || rec.ID != "nP" {
		t.Fatalf("record %+v %v", rec, ok)
	}
	hs := swSettings(modeHeadscale, "")
	hn := stubNode(t, hs, "h1", new(int))
	hn.poll = func(c context.Context) (string, []netip.Addr) {
		if c.Err() != nil {
			return "", nil
		}
		return "NeedsMachineAuth", nil
	}
	r2, _, _, _ := tsRuntime(t)
	r2.Joiner = func(context.Context, Settings, string) (*Node, error) { return hn, nil }
	if err := r2.Enrol(ctx, hs, "k"); err != nil || r2.pending != hn {
		t.Fatalf("a node waiting for approval was refused: %v", err)
	}
}

// The note about entries left by an earlier client says what makes the removal work next time.
func TestLeftEntriesNoteSaysTheDevicesScope(t *testing.T) {
	for _, n := range []string{splitMaybe(nil), splitMaybe([]string{"a.example.com"})} {
		if !strings.Contains(n, "Devices Core scope") {
			t.Fatalf("note %q", n)
		}
	}
}

// The note a replaced, undeletable pending device leaves is written under the runtime's lock, as a tick reads it.
func TestEnrolNoteIsWrittenUnderTheLock(t *testing.T) {
	r, ts, s, _ := tsRuntime(t)
	ts.delCode = 500
	r.pending = stubNode(t, s, "nOLD", new(int))
	r.Joiner = func(context.Context, Settings, string) (*Node, error) { return stubNode(t, s, "nNEW", new(int)), nil }
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			r.mu.Lock()
			_ = r.retired.note
			r.mu.Unlock()
		}
	}()
	must(t, r.Enrol(context.Background(), s, "k"))
	close(stop)
	<-done
	if !strings.Contains(r.retired.note, "may still be in your tailnet") {
		t.Fatalf("note = %q", r.retired.note)
	}
}

func TestStrandedPendingNotePreservesAReplacementEnrolment(t *testing.T) {
	ctx := t.Context()
	r, _, s, _ := tsRuntime(t)
	must(t, r.saveDevice(ctx, keyDevPending, Settings{Mode: modeHeadscale}, "stranded", "stranded"))
	r.Joiner = func(context.Context, Settings, string) (*Node, error) {
		return stubNode(t, s, "replacement", new(int)), nil
	}
	must(t, r.Enrol(ctx, s, "test"))
	r.post(ctx, Status{Phase: "joining"})
	if rec, found := devRec(t, r, keyDevPending); !found || rec.ID != "replacement" {
		t.Fatalf("pending device after the stranded-device note = %+v", rec)
	}
}
