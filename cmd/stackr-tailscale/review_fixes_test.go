package main

import (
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

	"tailscale.com/tsnet"
)

var quietLog = slog.New(slog.NewTextHandler(io.Discard, nil))

// A node that is not Running (logged out, deleted) is failed, stops serving and says why; it recovers when Running returns.
func TestRuntimeNotRunningFailsAndRecovers(t *testing.T) {
	key := base64.StdEncoding.EncodeToString(testKey)
	r, _, raw := headscaleTagRuntime(t, "NeedsLogin", nil)
	rec := &statusRec{}
	r.St, r.Warn = rec, newWarner(rec)
	r.node.served = true
	h := &Handoff{State: "run", Settings: raw, StateKey: key}
	r.run(context.Background(), h)
	if rec.last.Phase != "failed" || r.node.served || !strings.Contains(rec.set[wJoin], "logged out or deleted in Headscale") {
		t.Fatalf("status=%+v served=%v warn=%q", rec.last, r.node.served, rec.set[wJoin])
	}
	r.node.poll = func(context.Context) (string, []netip.Addr) { return "Running", nil }
	r.node.tagsFn = func(context.Context) []string { return []string{"tag:stackr"} }
	r.run(context.Background(), h)
	if _, has := rec.set[wJoin]; has || rec.last.Error == "not running" {
		t.Fatalf("not recovered: warn=%v status=%+v", rec.set, rec.last)
	}
}

type clearRec struct {
	Stackr
	cleared []string
}

func (c *clearRec) SetWarning(context.Context, string, string) error { return nil }
func (c *clearRec) ClearWarning(_ context.Context, n string) error {
	c.cleared = append(c.cleared, n)
	return nil
}

// A warning left by an older process is cleared on the first apply, once.
func TestWarnerFirstApplyClearsStaleWarnings(t *testing.T) {
	c := &clearRec{}
	w := newWarner(c)
	w.apply(context.Background(), map[string]string{wOAuth: "x"})
	if len(c.cleared) != len(allWarnings)-1 {
		t.Fatalf("cleared %v", c.cleared)
	}
	c.cleared = nil
	w.apply(context.Background(), map[string]string{wOAuth: "x"})
	if len(c.cleared) != 0 {
		t.Fatalf("cleared again: %v", c.cleared)
	}
}

func tsRuntime(t *testing.T) (*Runtime, *fakeTS, Settings, []byte) {
	ts := newFakeTS(t)
	s := Settings{Mode: modeTailscale, Tag: "tag:stackr", DeviceName: "d", OAuthClientID: "id", OAuthSecret: "s3cret"}
	raw, _ := json.Marshal(s)
	r := &Runtime{St: &delStack{memBox: newMemBox()}, Log: quietLog, API: NewTSAPI()}
	r.API.Base = ts.URL
	return r, ts, s, raw
}

func stubNode(s Settings, id string, logouts *int) *Node {
	n := &Node{S: s, Store: NewSealedStore(newMemBox(), time.Hour), srv: &tsnet.Server{}, Fwd: NewForwarder()}
	n.logoutFn = func(context.Context) error { *logouts++; return nil }
	n.selfFn = func(context.Context) (string, string) { return id, "d" }
	return n
}

// Joining again replaces the node: the old device is only logged out and deleted once retire runs, and the removal facts start clean.
func TestRuntimeAdoptRetiresOldDevice(t *testing.T) {
	r, ts, s, _ := tsRuntime(t)
	logouts := 0
	old := stubNode(s, "nOLD", &logouts)
	pend := stubNode(s, "nNEW", new(int))
	r.node, r.pending = old, pend
	r.loggedOut, r.devDeleted, r.devID, r.devName = true, true, "nOLD", "d"
	if err := r.adopt(context.Background(), testKey, s); err != nil {
		t.Fatal(err)
	}
	if logouts != 0 || len(ts.delPaths) != 0 || r.retiring != old || r.node != pend {
		t.Fatalf("old touched too early: logouts=%d del=%v", logouts, ts.delPaths)
	}
	if r.loggedOut || r.devDeleted || r.devID != "" || r.devName != "" {
		t.Fatal("removal facts of the old node were kept")
	}
	r.retire(context.Background())
	if logouts != 1 || len(ts.delPaths) != 1 || ts.delPaths[0] != "DELETE /api/v2/device/nOLD Bearer tok" || r.retiring != nil {
		t.Fatalf("logouts=%d del=%v", logouts, ts.delPaths)
	}
}

// After a restart there is no node: cleanup loads the saved state, brings it up and removes the real device.
func TestRuntimeCleanupWithoutNodeLoadsSavedState(t *testing.T) {
	r, ts, s, raw := tsRuntime(t)
	box := newMemBox()
	r.St = &delStack{memBox: box}
	seed := NewSealedStore(box, time.Hour)
	_ = seed.WriteState("a", []byte("one"))
	if err := seed.Adopt(context.Background(), testKey, aadFor(s)); err != nil {
		t.Fatal(err)
	}
	logouts := 0
	built := 0
	r.NewNode = func(s Settings, st *SealedStore) *Node {
		built++
		n := stubNode(s, "nREAL", &logouts)
		n.Store = st
		n.upFn = func(context.Context) error { return nil }
		n.selfFn = func(context.Context) (string, string) { return "nREAL", "d-2" }
		return n
	}
	h := &Handoff{State: "cleanup", Settings: raw, StateKey: base64.StdEncoding.EncodeToString(testKey)}
	r.cleanup(context.Background(), h)
	got := r.St.(*delStack).last
	if built != 1 || logouts != 1 || !got.LoggedOut || !got.DeviceDeleted || got.DeviceName != "d-2" || len(ts.delPaths) != 1 {
		t.Fatalf("built=%d logouts=%d status=%+v del=%v", built, logouts, got, ts.delPaths)
	}
	// a node that cannot come up falls back to "not deleted", tried once
	r2, _, _, _ := tsRuntime(t)
	r2.St = &delStack{memBox: box}
	r2.NewNode = func(s Settings, st *SealedStore) *Node {
		n := stubNode(s, "", new(int))
		n.Store = st
		n.upFn = func(context.Context) error { return errors.New("needs login") }
		return n
	}
	r2.cleanup(context.Background(), h)
	r2.cleanup(context.Background(), h)
	if g := r2.St.(*delStack).last; g.Cleanup != "done" || g.LoggedOut || g.DeviceDeleted {
		t.Fatalf("status=%+v", g)
	}
}

type postRec struct {
	delStack
	posts []Status
	h     *Handoff
	herr  error
}

func (p *postRec) PostStatus(_ context.Context, s Status) error {
	p.posts = append(p.posts, s)
	return nil
}
func (p *postRec) Handoff(context.Context) (*Handoff, error) { return p.h, p.herr }

// The first report goes out before a slow rejoin, and again at once when the panel answers after a gap.
func TestRuntimeReportsFirstAndAfterGap(t *testing.T) {
	s := Settings{Mode: modeHeadscale, Tag: "tag:stackr", DeviceName: "d", ControlURL: "https://hs.example.com"}
	raw, _ := json.Marshal(s)
	p := &postRec{delStack: delStack{memBox: newMemBox()}}
	p.h = &Handoff{State: "run", Settings: raw, StateKey: base64.StdEncoding.EncodeToString(testKey)}
	r := &Runtime{St: p, Warn: newWarner(p), Log: quietLog}
	r.Tick(context.Background())
	if len(p.posts) != 2 || p.posts[0].Phase != "joining" || p.posts[1].Phase != "failed" {
		t.Fatalf("posts %+v", p.posts)
	}
	p.posts = nil
	r.Tick(context.Background())
	if len(p.posts) != 0 {
		t.Fatalf("unchanged status was sent again: %+v", p.posts)
	}
	p.herr = errors.New("down")
	r.Tick(context.Background())
	p.herr = nil
	r.Tick(context.Background())
	if len(p.posts) == 0 {
		t.Fatal("no report after the gap")
	}
}

// Keys never reach a warning, a wire error or a log text: tskey- keys and Headscale's 48 hex pre-auth keys.
func TestSecretsMaskedEverywhere(t *testing.T) {
	hex48 := strings.Repeat("ab12cd", 8)
	for _, raw := range []string{"bad key " + hex48 + " end", "bad tskey-auth-SECRET1 end"} {
		err := errors.New(raw)
		warn := map[string]string{}
		(&Runtime{}).joinWarn(warn, err, "")
		var we error = joinErr(Settings{Mode: modeHeadscale, Tag: "tag:stackr"}, errors.New("x "+raw))
		for _, got := range []string{errText(err), warn[wJoin], we.Error()} {
			if strings.Contains(got, hex48) || strings.Contains(got, "SECRET1") || !strings.Contains(got, "[redacted]") {
				t.Fatalf("leak: %q", got)
			}
		}
	}
}

// A status read that fails ("") is no verdict: the node keeps serving, no warning, no failed phase.
func TestRuntimeUnreadableStateKeepsServing(t *testing.T) {
	key := base64.StdEncoding.EncodeToString(testKey)
	r, _, raw := headscaleTagRuntime(t, "", nil)
	rec := &addrRec{}
	r.St, r.Warn = rec, newWarner(rec)
	r.node.served = true
	r.run(context.Background(), &Handoff{State: "run", Settings: raw, StateKey: key})
	if !r.node.served || rec.last.Phase == "failed" || rec.set[wJoin] != "" {
		t.Fatalf("status=%+v served=%v warn=%q", rec.last, r.node.served, rec.set[wJoin])
	}
}

type addrRec struct{ statusRec }

func (*addrRec) Addresses(context.Context) (Inventory, error) { return Inventory{}, nil }
