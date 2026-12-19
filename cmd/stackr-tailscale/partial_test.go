package main

import (
	"context"
	"encoding/base64"
	"net/netip"
	"testing"
)

// partialRig runs Tailscale-mode passes against one box and one fake tailnet; start gives a fresh process.
type partialRig struct {
	t   *testing.T
	ts  *fakeTS
	box *invStack
	raw []byte
	key string
}

func newPartialRig(t *testing.T) *partialRig {
	_, ts, _, raw := tsRuntime(t)
	return &partialRig{t: t, ts: ts, box: &invStack{delStack: &delStack{memBox: newMemBox()}}, raw: raw, key: base64.StdEncoding.EncodeToString(testKey)}
}

func (p *partialRig) start() *Runtime {
	r, _, s, _ := tsRuntime(p.t)
	r.API.Base = p.ts.URL
	r.St, r.Warn = p.box, newWarner(p.box)
	r.started = r.started.Add(-listenerGrace * 2)
	n := stubNode(p.t, s, "n1", new(int))
	n.IP4, n.served = netip.MustParseAddr(swIP), true
	n.DNS = NewDNSHandler(n.IP4, netip.Addr{})
	n.probeFn = func(context.Context, string) error { return nil }
	n.poll = func(context.Context) (string, []netip.Addr) { return "Running", nil }
	n.tagsFn = func(context.Context) []string { return []string{"tag:stackr"} }
	r.node = n
	return r
}

func (p *partialRig) pass(r *Runtime, inv Inventory) {
	p.t.Helper()
	p.box.inv = inv
	r.run(context.Background(), &Handoff{State: "run", Settings: p.raw, StateKey: p.key})
}

func (p *partialRig) served(r *Runtime, h string) bool { return r.node.DNS.state.Load().hosts[h] }

func priv(h string) Address { return Address{Host: h, Private: true, PrivateDNS: true} }

// One broken org makes the list incomplete. The rule: a host the list names is decided by it, a host it does not
// name keeps its last state, a name never served stays refused, and a complete list cleans up as before.
func TestIncompleteListServesAndKeeps(t *testing.T) {
	p := newPartialRig(t)
	r := p.start()
	p.pass(r, Inventory{Generation: "g1", Complete: true, Addresses: []Address{priv("old.example.com"), priv("leaving.example.com")}})
	if !p.served(r, "old.example.com") || len(p.ts.split) != 2 {
		t.Fatalf("setup: %v %v", r.node.DNS.state.Load().hosts, p.ts.split)
	}
	// the other org breaks: old.example.com is missing, leaving.example.com is now public, new.example.com is a new private site
	inc := Inventory{Generation: "g2", Complete: false, Addresses: []Address{{Host: "leaving.example.com"}, priv("new.example.com")}}
	p.pass(r, inc)
	if !p.served(r, "new.example.com") || len(p.ts.split["new.example.com"]) == 0 {
		t.Fatalf("a healthy org's new private site waits for the broken org: %v %v", r.node.DNS.state.Load().hosts, p.ts.split)
	}
	if !p.served(r, "old.example.com") || len(p.ts.split["old.example.com"]) == 0 {
		t.Fatalf("a missing host lost its state: %v %v", r.node.DNS.state.Load().hosts, p.ts.split)
	}
	if p.served(r, "leaving.example.com") || len(p.ts.split["leaving.example.com"]) != 0 {
		t.Fatalf("a host that went public stays private: %v %v", r.node.DNS.state.Load().hosts, p.ts.split)
	}
	if p.served(r, "never.example.com") {
		t.Fatal("a name never served is answered")
	}
	// a restart in the middle of it: nothing in memory, the missing host is still served and its entry untouched
	r2 := p.start()
	p.pass(r2, inc)
	if !p.served(r2, "old.example.com") || len(p.ts.split["old.example.com"]) == 0 || p.served(r2, "never.example.com") {
		t.Fatalf("after a restart: %v %v", r2.node.DNS.state.Load().hosts, p.ts.split)
	}
	// healing: the complete list no longer has old.example.com, so it goes
	p.pass(r2, Inventory{Generation: "g3", Complete: true, Addresses: []Address{priv("new.example.com")}})
	if p.served(r2, "old.example.com") || len(p.ts.split["old.example.com"]) != 0 || !p.served(r2, "new.example.com") {
		t.Fatalf("healing: %v %v", r2.node.DNS.state.Load().hosts, p.ts.split)
	}
}
