package main

import (
	"context"
	"encoding/base64"
	"net/netip"
	"slices"
	"testing"

	"github.com/miekg/dns"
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

func TestFailedWithdrawalKeepsAnswerUntilRuleIsGone(t *testing.T) {
	p := newPartialRig(t)
	r := p.start()
	const host = "wiki.example.com"
	p.pass(r, Inventory{Complete: true, Generation: "g1", Addresses: []Address{priv(host)}})
	if len(p.ts.split[host]) == 0 || !p.served(r, host) {
		t.Fatal("setup")
	}
	p.ts.patchCode = 503
	p.pass(r, Inventory{Complete: true, Generation: "g2", Addresses: []Address{{Host: host}}})
	addr := startDNS(t, r.node.DNS)
	result, _, err := (&dns.Client{}).Exchange(new(dns.Msg).SetQuestion(dns.Fqdn(host), dns.TypeA), addr)
	must(t, err)
	if len(p.ts.split[host]) == 0 || len(result.Answer) == 0 {
		t.Fatalf("provider still points to %v, local response %s", p.ts.split[host], dns.RcodeToString[result.Rcode])
	}

	p.ts.patchCode = 0
	r = p.start() // recovery must also work after a restart
	p.pass(r, Inventory{Complete: true, Generation: "g2", Addresses: []Address{{Host: host}}})
	if !p.served(r, host) || !slices.Equal(p.box.last.DNSWithdrawals, []string{host}) {
		t.Fatal("ambiguous withdrawal lost its answer or warning")
	}
	delete(p.ts.split, host)
	p.pass(r, Inventory{Complete: true, Generation: "g2", Addresses: []Address{{Host: host}}})
	if p.served(r, host) || len(p.box.last.DNSWithdrawals) > 0 {
		t.Fatal("confirmed withdrawal still held")
	}
}

func TestPartialInventoryConfirmsOnlyNamedHosts(t *testing.T) {
	p := newPartialRig(t)
	r := p.start()
	const host = "missing.example.com"
	p.pass(r, Inventory{Complete: true, Generation: "g1", Addresses: []Address{priv(host)}})
	p.pass(r, Inventory{Complete: false, Generation: "g2", Addresses: []Address{priv("other.example.com")}})
	if p.box.last.DNSGeneration != "" || p.box.last.DNSPartialGeneration != "g2" || !slices.Equal(p.box.last.DNSChecked, []string{"other.example.com"}) || len(p.ts.split[host]) == 0 {
		t.Fatalf("generation %v, omitted hostname still live: %v", p.box.last.DNSGeneration, p.ts.split)
	}
}

func TestMixedWithdrawalKeepsServingWithoutClaimingRule(t *testing.T) {
	p := newPartialRig(t)
	const host = "wiki.example.com"
	p.pass(p.start(), cachedSite(host, "before"))
	mixed := []string{swIP, "100.64.0.99"}
	p.ts.split[host] = slices.Clone(mixed)
	p.ts.split["unrelated.example.com"] = []string{swIP}
	inv := Inventory{Complete: true, Generation: "g2", Addresses: []Address{{Host: host}, priv("other.example.com")}}
	for range 2 {
		r := p.start()
		p.pass(r, inv)
		st := p.box.last
		if !slices.Equal(p.ts.split[host], mixed) || !slices.Equal(st.DNSWithdrawals, []string{host}) || !p.served(r, host) || st.DNSGeneration != "g2" || !p.served(r, "other.example.com") || p.served(r, "unrelated.example.com") {
			t.Fatalf("withdrawals=%v DNS=%v served=%v", st.DNSWithdrawals, p.ts.split, r.inventory.current.Hosts)
		}
	}
	r := p.start()
	p.ts.split[host] = []string{"100.64.0.99"}
	p.pass(r, inv)
	if p.served(r, host) || len(p.box.last.DNSWithdrawals) != 0 || len(p.ts.split[host]) != 1 {
		t.Fatal("foreign rule still held after our resolver left")
	}
}

func TestPartialInventoryPreservesDNSWarnings(t *testing.T) {
	p := newPartialRig(t)
	r := p.start()
	const foreign = "foreign.example.com"
	const leaving = "leaving.example.com"
	p.ts.split[foreign] = []string{"100.64.0.99"}
	p.pass(r, cachedSite(leaving, "before"))
	p.ts.patchCode = 503
	inv := Inventory{Complete: true, Addresses: []Address{priv(foreign), {Host: leaving}}}
	p.pass(r, inv)
	p.ts.patchCode = 0
	p.pass(r, inv)
	for _, pass := range []Inventory{{Addresses: []Address{priv("other.example.com")}}, {}} {
		p.pass(p.start(), pass)
		if p.box.set[wForeign] == "" || p.box.set[wWithdrawal] == "" {
			t.Fatalf("partial pass cleared unresolved warnings: %v", p.box.set)
		}
	}
	delete(p.ts.split, foreign)
	delete(p.ts.split, leaving)
	p.pass(p.start(), inv)
	if p.box.set[wForeign] != "" || p.box.set[wWithdrawal] != "" {
		t.Fatalf("resolved warnings remain: %v", p.box.set)
	}
}

func TestWithdrawalCannotPublishUnknownName(t *testing.T) {
	p := newPartialRig(t)
	r := p.start()
	const removed = "former-panel.example.com"
	const public = "public.example.com"
	p.ts.split[removed] = []string{swIP}
	p.ts.split[public] = []string{swIP}
	box := ledger(p.box, r.node.S.OAuthClientID)
	must(t, saveJSON(t.Context(), box, keyWritten, map[string][]string{removed: {swIP}}))
	must(t, saveJSON(t.Context(), box, keyPending, Pending{Del: []string{removed}}))
	p.pass(r, Inventory{Complete: true, Generation: "g", Addresses: []Address{{Host: public}}})
	if p.served(r, removed) || p.served(r, public) {
		t.Fatalf("withdrawal published new answers: %v", r.inventory.current.Hosts)
	}
	if len(p.ts.split) != 2 {
		t.Fatal("foreign or uncertain rule modified")
	}
}
