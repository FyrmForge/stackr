package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/netip"
	"strings"
	"testing"
	"time"

	"tailscale.com/ipn"
)

var testKey = bytes.Repeat([]byte{7}, 32)

func TestStoreRoundTripWrongKeyAndControlURL(t *testing.T) {
	ctx := context.Background()
	box := newMemBox()
	a := aadFor(Settings{Mode: modeHeadscale, ControlURL: "https://hs.example.com"})
	s := NewSealedStore(box, time.Hour)
	if _, err := s.Load(ctx, testKey, a); err != nil {
		t.Fatal(err)
	}
	_ = s.WriteState("_machinekey", []byte("secret"))
	if err := s.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if raw := box.m[statePrefix+s.gen+"/_machinekey"]; bytes.Contains(raw, []byte("secret")) {
		t.Fatal("state is not sealed")
	}
	cases := []struct {
		name string
		key  []byte
		aad  string
		ok   bool
	}{
		{"same", testKey, a, true},
		{"wrong key", bytes.Repeat([]byte{8}, 32), a, false},
		{"wrong control url", testKey, aadFor(Settings{Mode: modeHeadscale, ControlURL: "https://other.example.com"}), false},
		{"wrong mode", testKey, aadFor(Settings{Mode: modeTailscale, ControlURL: "https://hs.example.com"}), false},
	}
	for _, c := range cases {
		n, err := NewSealedStore(box, time.Hour).Load(ctx, c.key, c.aad)
		if c.ok && (err != nil || n != 1) {
			t.Errorf("%s: n=%d err=%v", c.name, n, err)
		}
		if !c.ok && !errors.Is(err, ErrState) {
			t.Errorf("%s: want ErrState, got %v", c.name, err)
		}
	}
	r := NewSealedStore(box, time.Hour)
	_, _ = r.Load(ctx, testKey, a)
	if v, err := r.ReadState("_machinekey"); err != nil || string(v) != "secret" {
		t.Fatalf("read back: %q %v", v, err)
	}
	if _, err := r.ReadState("nope"); !errors.Is(err, ipn.ErrStateNotExist) {
		t.Fatalf("missing key: %v", err)
	}
}

func TestStoreDebounce(t *testing.T) {
	ctx := context.Background()
	box := newMemBox()
	s := NewSealedStore(box, 150*time.Millisecond)
	if _, err := s.Load(ctx, testKey, "a"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ {
		_ = s.WriteState("k", []byte{byte(i)})
	}
	if box.putCount(statePrefix+s.gen+"/k") != 0 {
		t.Fatal("wrote before the debounce")
	}
	time.Sleep(400 * time.Millisecond)
	if n := box.putCount(statePrefix + s.gen + "/k"); n != 1 {
		t.Fatalf("want one write, got %d", n)
	}
}

func TestStoreAdoptReplacesBox(t *testing.T) {
	ctx := context.Background()
	box := newMemBox()
	box.m[statePrefix+"old"] = []byte("junk")
	s := NewSealedStore(box, time.Hour)
	_ = s.WriteState("new", []byte("v"))
	if len(box.m) != 1 {
		t.Fatal("a memory-only store must not write")
	}
	if err := s.Adopt(ctx, testKey, "a"); err != nil {
		t.Fatal(err)
	}
	if _, ok := box.m[statePrefix+"old"]; ok || box.m[statePrefix+s.gen+"/new"] == nil || string(box.m[activeKey]) != s.gen {
		t.Fatalf("box after adopt: %v", box.m)
	}
	r := NewSealedStore(box, time.Hour)
	if n, err := r.Load(ctx, testKey, "a"); err != nil || n != 1 {
		t.Fatalf("load after adopt: %d %v", n, err)
	}
}

// failBox fails every Put once armed after n successful ones.
type failBox struct {
	*memBox
	left int
}

func (b *failBox) Put(ctx context.Context, k string, v []byte) error {
	if b.left == 0 {
		return errors.New("box down")
	}
	if b.left > 0 {
		b.left--
	}
	return b.memBox.Put(ctx, k, v)
}

// A crash part way through an adopt leaves the previous generation live and loadable.
func TestStoreAdoptIsAtomic(t *testing.T) {
	ctx := context.Background()
	mb := newMemBox()
	first := NewSealedStore(mb, time.Hour)
	_ = first.WriteState("a", []byte("one"))
	_ = first.WriteState("b", []byte("two"))
	if err := first.Adopt(ctx, testKey, "x"); err != nil {
		t.Fatal(err)
	}
	second := NewSealedStore(&failBox{memBox: mb, left: 1}, time.Hour)
	_ = second.WriteState("a", []byte("NEW"))
	_ = second.WriteState("b", []byte("NEW"))
	if err := second.Adopt(ctx, testKey, "x"); err == nil {
		t.Fatal("want a failed adopt")
	}
	r := NewSealedStore(mb, time.Hour)
	if n, err := r.Load(ctx, testKey, "x"); err != nil || n != 2 {
		t.Fatalf("load: %d %v", n, err)
	}
	if v, _ := r.ReadState("a"); string(v) != "one" {
		t.Fatalf("old state lost: %q", v)
	}
	if len(mb.m) != 3 {
		t.Fatalf("half-built generation left behind: %v", mb.m)
	}
}

// A flush from a node that was stopped after the switch must not touch the live state.
func TestStoreLateFlushOfOldNodeIsHarmless(t *testing.T) {
	ctx := context.Background()
	box := newMemBox()
	old := NewSealedStore(box, time.Hour)
	_ = old.WriteState("a", []byte("one"))
	_ = old.Adopt(ctx, testKey, "x")
	_ = old.WriteState("a", []byte("late"))
	nw := NewSealedStore(box, time.Hour)
	_ = nw.WriteState("a", []byte("fresh"))
	if err := nw.Adopt(ctx, testKey, "x"); err != nil {
		t.Fatal(err)
	}
	_ = old.Flush(ctx)
	r := NewSealedStore(box, time.Hour)
	if _, err := r.Load(ctx, testKey, "x"); err != nil {
		t.Fatal(err)
	}
	if v, _ := r.ReadState("a"); string(v) != "fresh" {
		t.Fatalf("live state overwritten: %q", v)
	}
}

// seqBox records the order of puts.
type seqBox struct {
	*memBox
	puts []string
}

func (b *seqBox) Put(ctx context.Context, k string, v []byte) error {
	b.puts = append(b.puts, k)
	return b.memBox.Put(ctx, k, v)
}

// The node being replaced is closed (and flushes) before the new state goes live.
func TestRuntimeAdoptStopsOldNodeFirst(t *testing.T) {
	ctx := context.Background()
	box := &seqBox{memBox: newMemBox()}
	s := Settings{Mode: modeHeadscale, Tag: "tag:stackr", DeviceName: "d", ControlURL: "https://hs.example.com"}
	oldStore := NewSealedStore(box, time.Hour)
	_ = oldStore.WriteState("a", []byte("one"))
	_ = oldStore.Adopt(ctx, testKey, aadFor(s))
	_ = oldStore.WriteState("a", []byte("late")) // dirty, flushed by Close
	box.puts = nil

	pend := NewSealedStore(box, time.Hour)
	_ = pend.WriteState("a", []byte("fresh"))
	r := &Runtime{
		St:      &delStack{memBox: box.memBox},
		node:    &Node{S: s, Store: oldStore, srv: deadTsnet(t), Fwd: NewForwarder()},
		pending: &Node{S: s, Store: pend, srv: deadTsnet(t), Fwd: NewForwarder()},
	}
	if err := r.adopt(ctx, testKey, s); err != nil {
		t.Fatal(err)
	}
	oldAt, activeAt := -1, -1
	for i, k := range box.puts {
		if strings.HasPrefix(k, statePrefix+oldStore.gen+"/") {
			oldAt = i
		}
		if k == activeKey {
			activeAt = i
		}
	}
	if oldAt < 0 || activeAt < 0 || oldAt > activeAt || r.node.Store != pend || r.pending != nil {
		t.Fatalf("order: %v old=%d active=%d", box.puts, oldAt, activeAt)
	}
}

// lostReplyBox commits the pointer write but reports a failure.
type lostReplyBox struct{ *memBox }

func (b *lostReplyBox) Put(ctx context.Context, k string, v []byte) error {
	if err := b.memBox.Put(ctx, k, v); err != nil {
		return err
	}
	if k == activeKey {
		return errors.New("timeout")
	}
	return nil
}

func TestStoreAdoptPointerCommittedReplyLost(t *testing.T) {
	ctx := context.Background()
	mb := newMemBox()
	s := NewSealedStore(&lostReplyBox{mb}, time.Hour)
	_ = s.WriteState("a", []byte("one"))
	if err := s.Adopt(ctx, testKey, "x"); err != nil {
		t.Fatal(err)
	}
	r := NewSealedStore(mb, time.Hour)
	if n, err := r.Load(ctx, testKey, "x"); err != nil || n != 1 {
		t.Fatalf("committed generation was dropped: %d %v", n, err)
	}
}

type warnStub struct {
	Stackr
	warned bool
}

func (w *warnStub) SetWarning(context.Context, string, string) error { w.warned = true; return nil }
func (w *warnStub) ClearWarning(context.Context, string) error       { return nil }

// A handoff without a usable state key is a fault: no node is built.
func TestRuntimeRunNeedsStateKey(t *testing.T) {
	s := Settings{Mode: modeHeadscale, Tag: "tag:stackr", DeviceName: "d", ControlURL: "https://hs.example.com"}
	raw, _ := json.Marshal(s)
	for _, k := range []string{"", "not base64!", base64.StdEncoding.EncodeToString([]byte("short"))} {
		st := &warnStub{}
		r := &Runtime{St: st, Warn: newWarner(st), Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
		r.NewNode = func(Settings, *SealedStore) *Node { t.Fatal("node built without a key"); return nil }
		r.run(context.Background(), &Handoff{State: "run", Settings: raw, StateKey: k})
		if !st.warned || r.node != nil {
			t.Fatalf("key %q: warned=%v node=%v", k, st.warned, r.node)
		}
	}
}

func headscaleTagRuntime(t *testing.T, backend string, tags []string) (*Runtime, *recWarn, []byte) {
	s := Settings{Mode: modeHeadscale, Tag: "tag:stackr", DeviceName: "d", ControlURL: "https://hs.example.com"}
	raw, _ := json.Marshal(s)
	st := &recWarn{}
	r := &Runtime{St: st, Warn: newWarner(st), Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	n := &Node{S: s, Store: NewSealedStore(newMemBox(), time.Hour), srv: deadTsnet(t), Fwd: NewForwarder()}
	n.poll = func(context.Context) (string, []netip.Addr) { return backend, nil }
	n.tagsFn = func(context.Context) []string { return tags }
	r.node = n
	return r, st, raw
}

type recWarn struct {
	Stackr
	set map[string]string
}

func (*recWarn) Get(context.Context, string) ([]byte, error)    { return nil, nil }
func (*recWarn) Keys(context.Context, string) ([]string, error) { return nil, nil }
func (*recWarn) Put(context.Context, string, []byte) error      { return nil }
func (*recWarn) Delete(context.Context, string) error           { return nil }

func (w *recWarn) SetWarning(_ context.Context, n, m string) error {
	if w.set == nil {
		w.set = map[string]string{}
	}
	w.set[n] = m
	return nil
}
func (w *recWarn) ClearWarning(_ context.Context, n string) error { delete(w.set, n); return nil }
func (w *recWarn) PostStatus(context.Context, Status) error       { return nil }

// A Headscale node approved without the tag is refused: it never serves, and the warning says what to do.
func TestRuntimeApprovedWithoutTagIsRefused(t *testing.T) {
	key := base64.StdEncoding.EncodeToString(testKey)
	r, st, raw := headscaleTagRuntime(t, "Running", nil)
	r.run(context.Background(), &Handoff{State: "run", Settings: raw, StateKey: key})
	want := "Delete the stackr node in Headscale, make a new key with --tags tag:stackr, then Connect."
	if st.set[wJoin] != want || r.node.served {
		t.Fatalf("warn=%q served=%v", st.set[wJoin], r.node.served)
	}
	// the tag arrives (re-approved with it): the warning is cleared
	r.node.tagsFn = func(context.Context) []string { return []string{"tag:stackr"} }
	r.run(context.Background(), &Handoff{State: "run", Settings: raw, StateKey: key})
	if _, has := st.set[wJoin]; has {
		t.Fatalf("warning kept: %v", st.set)
	}
}

// A pending node approved without the tag before the first handoff is not adopted.
func TestRuntimePendingApprovedWithoutTagNotAdopted(t *testing.T) {
	key := base64.StdEncoding.EncodeToString(testKey)
	r, st, raw := headscaleTagRuntime(t, "Running", nil)
	r.pending, r.node = r.node, nil
	r.run(context.Background(), &Handoff{State: "run", Settings: raw, StateKey: key})
	if r.pending == nil || r.node != nil || !strings.Contains(st.set[wJoin], "make a new key with --tags tag:stackr") || r.pending.served {
		t.Fatalf("pending=%v node=%v warn=%q", r.pending, r.node, st.set[wJoin])
	}
}

type statusRec struct {
	recWarn
	last Status
}

func (s *statusRec) PostStatus(_ context.Context, st Status) error { s.last = st; return nil }

// Cleanup logs the device out; a failed logout still ends the cleanup, with the reason.
func TestRuntimeCleanupLogsOut(t *testing.T) {
	r, _, raw := headscaleTagRuntime(t, "Running", nil)
	rec := &statusRec{}
	r.St = rec
	calls := 0
	r.node.logoutFn = func(context.Context) error { calls++; return errors.New("boom") }
	h := &Handoff{State: "cleanup", Settings: raw}
	r.cleanup(context.Background(), h)
	if calls != 1 || rec.last.Cleanup != "done" || rec.last.LoggedOut || !strings.Contains(rec.last.Error, "boom") {
		t.Fatalf("calls=%d status=%+v", calls, rec.last)
	}
	r.node.logoutFn = func(context.Context) error { calls++; return nil }
	r.cleanup(context.Background(), h)
	if calls != 2 || !rec.last.LoggedOut || rec.last.Error != "" {
		t.Fatalf("calls=%d status=%+v", calls, rec.last)
	}
}

type delStack struct {
	*memBox
	statusRec
}

func (d *delStack) Handoff(context.Context) (*Handoff, error) { return nil, nil }

// Tailscale cleanup deletes the machine by its stable ID and reports the name the tailnet gave.
func TestRuntimeCleanupDeletesDevice(t *testing.T) {
	for _, c := range []struct {
		code    int
		deleted bool
	}{{0, true}, {403, false}, {404, false}} {
		ts := newFakeTS(t)
		ts.delCode = c.code
		r, _, _ := headscaleTagRuntime(t, "Running", nil)
		rec := &delStack{memBox: newMemBox()}
		r.St = rec
		r.API = NewTSAPI()
		r.API.Base = ts.URL
		s := Settings{Mode: modeTailscale, Tag: "tag:stackr", DeviceName: "d", OAuthClientID: "id", OAuthSecret: "s3cret"}
		raw, _ := json.Marshal(s)
		r.node.S = s
		r.node.logoutFn = func(context.Context) error { return nil }
		r.node.selfFn = func(context.Context) (string, string) { return "nSTABLE1", "d-1" }
		r.cleanup(context.Background(), &Handoff{State: "cleanup", Settings: raw})
		got := rec.last
		if got.Cleanup != "done" || !got.LoggedOut || got.DeviceDeleted != c.deleted || got.DeviceName != "d-1" || got.Error != "" {
			t.Fatalf("%d: status %+v", c.code, got)
		}
		if len(ts.delPaths) != 1 || ts.delPaths[0] != "DELETE /api/v2/device/nSTABLE1 Bearer tok" {
			t.Fatalf("%d: delete calls %v", c.code, ts.delPaths)
		}
	}
}

// State sealed for one OAuth client never opens under another client's settings (a restart in the middle of a tailnet switch),
// while a rotated secret of the same client still does.
func TestStateIsBoundToTheOAuthClient(t *testing.T) {
	ctx := context.Background()
	box := newMemBox()
	mk := func(client, secret string) string {
		return aadFor(Settings{Mode: modeTailscale, OAuthClientID: client, OAuthSecret: secret})
	}
	s := NewSealedStore(box, time.Hour)
	if _, err := s.Load(ctx, testKey, mk("A", "one")); err != nil {
		t.Fatal(err)
	}
	_ = s.WriteState("_machinekey", []byte("x"))
	if err := s.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := NewSealedStore(box, time.Hour).Load(ctx, testKey, mk("B", "one")); !errors.Is(err, ErrState) {
		t.Fatalf("another client opened it: %v", err)
	}
	if n, err := NewSealedStore(box, time.Hour).Load(ctx, testKey, mk("A", "two")); err != nil || n != 1 {
		t.Fatalf("rotated secret: n=%d err=%v", n, err)
	}
}
