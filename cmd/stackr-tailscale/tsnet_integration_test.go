//go:build tsintegration

package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"tailscale.com/net/netns"
	"tailscale.com/tailcfg"
	"tailscale.com/tstest/integration"
	"tailscale.com/tstest/integration/testcontrol"
	"tailscale.com/types/logger"
)

func startControl(t *testing.T) string {
	netns.SetEnabled(false)
	t.Cleanup(func() { netns.SetEnabled(true) })
	c := &testcontrol.Server{
		DERPMap:        integration.RunDERPAndSTUN(t, logger.Discard, "127.0.0.1"),
		DNSConfig:      &tailcfg.DNSConfig{Proxied: true},
		MagicDNSDomain: "tail-scale.ts.net",
	}
	c.HTTPTestServer = httptest.NewUnstartedServer(c)
	c.HTTPTestServer.Start()
	t.Cleanup(c.HTTPTestServer.Close)
	return c.HTTPTestServer.URL
}

// Join, adopt into the sealed box, restart from the box alone (same identity),
// and join again with a new key over the same state (reauth).
func TestTsnetJoinRestartReauth(t *testing.T) {
	ctx := context.Background()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	s := Settings{Mode: modeHeadscale, Tag: "tag:stackr", DeviceName: "stackr-it", ControlURL: startControl(t)}
	box := newMemBox()
	up := func(n *Node) {
		c, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		if err := n.Up(c); err != nil {
			t.Fatal(err)
		}
	}

	store := NewSealedStore(box, 100*time.Millisecond)
	n1 := newNode(s, store, "tskey-auth-one", t.TempDir(), log)
	up(n1)
	ip := n1.IP4
	if err := store.Adopt(ctx, testKey, aadFor(s)); err != nil {
		t.Fatal(err)
	}
	if err := n1.Serve(); err != nil {
		t.Fatal(err)
	}
	n1.Close()
	if len(box.m) == 0 {
		t.Fatal("nothing sealed in the box")
	}

	// restart: no auth key, state from the box only
	store2 := NewSealedStore(box, 100*time.Millisecond)
	if n, err := store2.Load(ctx, testKey, aadFor(s)); err != nil || n == 0 {
		t.Fatalf("load: %d %v", n, err)
	}
	n2 := newNode(s, store2, "", t.TempDir(), log)
	up(n2)
	if n2.IP4 != ip {
		t.Fatalf("identity changed on restart: %v vs %v", n2.IP4, ip)
	}
	n2.Close()

	// reauth: new key, same state
	store3 := NewSealedStore(box, 100*time.Millisecond)
	if _, err := store3.Load(ctx, testKey, aadFor(s)); err != nil {
		t.Fatal(err)
	}
	n3 := newNode(s, store3, "tskey-auth-two", t.TempDir(), log)
	up(n3)
	if n3.IP4 != ip {
		t.Fatalf("identity changed on reauth: %v vs %v", n3.IP4, ip)
	}
	n3.Close()
}

// fakeStackr is stackr's side: box, handoff, inventory, status and warnings.
type fakeStackr struct {
	*memBox
	mu       sync.Mutex
	handoff  *Handoff
	inv      Inventory
	statuses []Status
	warns    map[string]string
}

func (f *fakeStackr) Addresses(context.Context) (Inventory, error) { return f.inv, nil }
func (f *fakeStackr) Handoff(context.Context) (*Handoff, error)    { return f.handoff, nil }
func (f *fakeStackr) PostStatus(_ context.Context, s Status) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statuses = append(f.statuses, s)
	return nil
}
func (f *fakeStackr) SetWarning(_ context.Context, n, m string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.warns[n] = m
	return nil
}
func (f *fakeStackr) ClearWarning(_ context.Context, n string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.warns, n)
	return nil
}

// Setup joins pending, the first handoff adopts it, split DNS is written, cleanup removes it.
func TestRuntimeTickLifecycle(t *testing.T) {
	ctx := context.Background()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ts := newFakeTS(t)
	api := NewTSAPI()
	api.Base = ts.URL
	s := Settings{Mode: modeTailscale, OAuthClientID: "id", OAuthSecret: "s3cret", Tag: "tag:stackr", DeviceName: "stackr-rt", ControlURL: startControl(t)}
	raw, _ := json.Marshal(s)
	fs := &fakeStackr{memBox: newMemBox(), warns: map[string]string{}}
	fs.handoff = &Handoff{State: "run", ConnectionID: "reviewed", Settings: raw, Listener: "127.0.0.1:1", StateKey: base64.StdEncoding.EncodeToString(testKey)}
	fs.inv = Inventory{Generation: "g1", Complete: true, Addresses: []Address{{Host: "wiki.example.com", PrivateDNS: true}}}
	rt := NewRuntime(fs, api, log)
	rt.Joiner = func(c context.Context, s Settings, k string) (*Node, error) {
		n := newNode(s, NewSealedStore(fs, 100*time.Millisecond), k, t.TempDir(), log)
		c, cancel := context.WithTimeout(c, 60*time.Second)
		defer cancel()
		return n, n.Up(c)
	}
	rt.NewNode = func(s Settings, st *SealedStore) *Node { return newNode(s, st, "", t.TempDir(), log) }
	if err := rt.Enrol(ctx, s, "tskey-auth-one"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rt.shutdown)
	rt.Tick(ctx)
	last := fs.statuses[len(fs.statuses)-1]
	if last.Phase != "joined" || last.TailnetIP == "" || last.DNSGeneration != "g1" {
		t.Fatalf("status: %+v warns=%v", last, fs.warns)
	}
	if last.ProbedGeneration != "g1" || last.Probed == nil {
		t.Fatalf("probe fields: %+v", last)
	}
	if got := ts.split["wiki.example.com"]; len(got) != 1 || got[0] != last.TailnetIP {
		t.Fatalf("split dns: %v", ts.split)
	}
	if len(fs.m) == 0 {
		t.Fatal("state not sealed into the box")
	}
	// Removal runs in a separate lifecycle process with the saved ledger.
	rt.shutdown()
	saved, err := json.Marshal(map[string]any{"settings": s})
	if err != nil {
		t.Fatal(err)
	}
	cleanup := NewRuntime(fs, api, log)
	accounts := []removalAccount{{ID: "reviewed", Settings: saved}}
	if code := cleanup.removeLifecycle(ctx, removeDNS, accounts); code != 0 || len(ts.split) != 0 {
		t.Fatalf("DNS cleanup exit %d, split rules %v", code, ts.split)
	}
}
