package service

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/libdns/libdns"

	"github.com/FyrmForge/stackr/internal/authz"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/dnscap"
	"github.com/FyrmForge/stackr/internal/worker"
)

// The first move away from an address stackr did not find itself (a typed
// one, or what the records held before Automatic) waits for the outside test
// or Move now, whoever saw the new address.

// memoOf is the address node id's memo holds ("" = none).
func (r *addrRig) memoOf(t *testing.T, id string) string {
	t.Helper()
	return r.row(t).Typed[id]
}

// typedSwitch makes w1 typed at X and then Automatic with nothing found.
func (r *addrRig) typedSwitch(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	_, err := r.o.SetNodePublicIP(ctx, r.admin, "w1", ipX)
	must(t, err)
	_, err = r.o.SetNodePublicIP(ctx, r.admin, "w1", "")
	must(t, err)
	r.o.trustAsync.Wait()
}

// pending is the nodes whose records are held.
func (r *addrRig) pending(t *testing.T) map[string]bool {
	t.Helper()
	p, err := r.o.pendingAddress(context.Background())
	must(t, err)
	return p
}

func TestFirstAutomaticSavedTwiceKeepsTheMemo(t *testing.T) {
	t.Parallel()
	saves := map[string]func(r *addrRig, id string) error{
		"api": func(r *addrRig, id string) error {
			_, err := r.o.SetNodeAddress(context.Background(), r.admin, id, AddressAutomatic, "")
			return err
		},
		"public ip": func(r *addrRig, id string) error {
			_, err := r.o.SetNodePublicIP(context.Background(), r.admin, id, "")
			return err
		},
		"save": func(r *addrRig, id string) error {
			_, err := r.o.SaveNodeAddress(context.Background(), r.admin, id, AddressAutomatic, "", true)
			return err
		},
	}
	for name, save := range saves {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newAddrRig(t)
			ctl := r.holdOff(t)
			_, err := r.o.SetNodeAddress(context.Background(), r.admin, ctl, AddressAutomatic, "") // an Off node needs the mode
			must(t, err)
			r.o.trustAsync.Wait()
			must(t, save(r, ctl)) // twice before a find
			r.o.trustAsync.Wait()
			if got := r.memoOf(t, ctl); got != ipX {
				t.Fatalf("memo after two saves = %q", got)
			}
			r.ask(ctl, ipY) // the new address does not answer: the change waits
			r.passes(2)
			c := r.only(t)
			if c.Old != ipX || c.New != ipY || !c.Unsaved || !c.First || r.found(t, ctl) != "" {
				t.Fatalf("change %+v found %q", c, r.found(t, ctl))
			}
			must(t, save(r, ctl)) // while the change waits
			r.o.trustAsync.Wait()
			if got := r.memoOf(t, ctl); got != ipX || r.only(t).ID != c.ID {
				t.Fatalf("memo %q changes %+v", got, r.changes(t))
			}
		})
	}
}

func TestFirstFindWithHeldRowsAndNoMemo(t *testing.T) {
	t.Parallel()
	t.Run("a find is a tested change", func(t *testing.T) {
		t.Parallel()
		r := newAddrRig(t)
		ctl := r.holdOff(t)
		must(t, r.o.store.Nodes.SetAddressOff(context.Background(), ctl, false)) // Automatic with no memo
		r.ask(ctl, ipY)
		r.passes(2)
		c := r.only(t)
		if c.Old != ipX || c.New != ipY || !c.Unsaved || !c.First || r.found(t, ctl) != "" {
			t.Fatalf("change %+v found %q", c, r.found(t, ctl))
		}
	})
	t.Run("the held address itself saves at once", func(t *testing.T) {
		t.Parallel()
		r := newAddrRig(t)
		ctl := r.holdOff(t)
		must(t, r.o.store.Nodes.SetAddressOff(context.Background(), ctl, false))
		r.ask(ctl, ipX)
		r.passes(2)
		if r.found(t, ctl) != ipX || len(r.changes(t)) != 0 {
			t.Fatalf("found %q changes %+v", r.found(t, ctl), r.changes(t))
		}
	})
	t.Run("another node's address is no held address", func(t *testing.T) {
		t.Parallel()
		r := newAddrRig(t)
		ctl := r.holdOff(t)
		must(t, r.o.store.Nodes.SetAddressOff(context.Background(), ctl, false))
		r.seed(t, "w1", ipX) // an ingress that just moved here: the rows still hold w1's
		r.ask(ctl, ipY)
		r.passes(2)
		if r.found(t, ctl) != ipY || len(r.changes(t)) != 0 {
			t.Fatalf("found %q changes %+v", r.found(t, ctl), r.changes(t))
		}
	})
	t.Run("nothing held saves at once", func(t *testing.T) {
		t.Parallel()
		r := newAddrRig(t)
		r.zone(t)
		r.see("w1", ipY, "w2", "w3")
		r.passes(2)
		if r.found(t, "w1") != ipY || len(r.changes(t)) != 0 {
			t.Fatalf("found %q changes %+v", r.found(t, "w1"), r.changes(t))
		}
	})
}

// A typed address that equals what the watch found has nothing to test.
func TestFirstTypedEqualToFoundKeepsIt(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	r.zone(t)
	r.seed(t, "w1", ipX)
	r.typedSwitch(t)
	if r.found(t, "w1") != ipX || r.memoOf(t, "w1") != "" || r.pending(t)["w1"] {
		t.Fatalf("found %q memo %q pending %v", r.found(t, "w1"), r.memoOf(t, "w1"), r.pending(t))
	}
}

// Both nodes behind one router leave the same typed address: one change, one
// test.
func TestFirstTwoNodesBehindOneRouter(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	r.zone(t)
	for _, id := range []string{"w1", "w2"} {
		_, err := r.o.SetNodePublicIP(ctx, r.admin, id, ipX)
		must(t, err)
		_, err = r.o.SetNodePublicIP(ctx, r.admin, id, "")
		must(t, err)
	}
	r.o.trustAsync.Wait()
	r.see("w1", ipY, "w3")
	r.see("w2", ipY, "w3")
	r.passes(2)
	c := r.only(t)
	if !slices.Equal(c.Nodes, []string{"w1", "w2"}) || !c.Unsaved || !c.First {
		t.Fatalf("change %+v", c)
	}
	r.probeWho = "w2"
	r.passes(1)
	c = r.only(t)
	if c.Unsaved || c.Hold != "" || r.found(t, "w1") != ipY || r.found(t, "w2") != ipY || len(r.row(t).Typed) != 0 {
		t.Fatalf("change %+v row %+v", c, r.row(t))
	}
}

// Dismiss leaves the memo and the records; Fixed or Off clears the memo and
// the unsaved change.
func TestFirstDismissKeepsTheMemoAndFixedOrOffClearsIt(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{AddressFixed, AddressOff} {
		r := newAddrRig(t)
		ctx := context.Background()
		r.zone(t)
		r.typedSwitch(t)
		r.see("w1", ipY, "w2", "w3")
		r.passes(2)
		c := r.only(t)
		must(t, r.o.DismissAddressChange(ctx, r.admin, c.ID))
		if r.memoOf(t, "w1") != ipX || !r.pending(t)["w1"] || r.row(t).Refused["w1"] != ipY || r.found(t, "w1") != "" {
			t.Fatalf("%s: after dismiss: row %+v", mode, r.row(t))
		}
		r.passes(2) // the same address is not raised again
		if cs := r.changes(t); len(cs) != 1 || !cs[0].Dismissed {
			t.Fatalf("%s: raised again: %+v", mode, cs)
		}
		ip := ""
		if mode == AddressFixed {
			ip = ipZ
		}
		_, err := r.o.SetNodeAddress(ctx, r.admin, "w1", mode, ip)
		must(t, err)
		if row := r.row(t); len(row.Typed) != 0 || len(row.Refused) != 0 || r.pending(t)["w1"] {
			t.Fatalf("%s: memo kept: %+v", mode, row)
		}
	}
	// an open unsaved change goes with it
	r := newAddrRig(t)
	r.zone(t)
	r.typedSwitch(t)
	r.see("w1", ipY, "w2", "w3")
	r.passes(2)
	_, err := r.o.SetNodeAddress(context.Background(), r.admin, "w1", AddressOff, "")
	must(t, err)
	for _, c := range r.changes(t) {
		if c.open() {
			t.Fatalf("an open change is left: %+v", c)
		}
	}
}

// The boundary: the first move waits whoever saw the new address; the one
// after goes by the normal evidence rules.
func TestFirstMoveBoundary(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"move now", "test passed"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			r := newAddrRig(t) // no zone: a released change is done at once
			ctx := context.Background()
			r.typedSwitch(t)
			r.see("w1", ipY, "w2", "w3") // two observers
			if how == "test passed" {
				r.probeWho = "w1"
			}
			r.passes(2)
			c := r.only(t)
			if how == "move now" {
				if !c.Unsaved || c.Hold != HoldUnverified || !c.First || r.found(t, "w1") != "" || len(r.probes) == 0 {
					t.Fatalf("two observers moved a first move: %+v found %q probes %v", c, r.found(t, "w1"), r.probes)
				}
				r.passes(2) // later evidence changes nothing
				if c = r.only(t); c.Hold != HoldUnverified {
					t.Fatalf("released on later evidence: %+v", c)
				}
				must(t, r.o.MoveAddressNow(ctx, r.admin, c.ID))
			}
			if c = r.only(t); c.Hold != "" || c.DoneAt == nil || !c.First || r.found(t, "w1") != ipY {
				t.Fatalf("after %s: %+v found %q", how, c, r.found(t, "w1"))
			}
			// the memo, the hold, the unsaved change and the refusal are gone
			row := r.row(t)
			if len(row.Typed) != 0 || len(row.Refused) != 0 || len(r.pending(t)) != 0 {
				t.Fatalf("a first move left %+v pending %v", row, r.pending(t))
			}
			// also after a restart
			must(t, r.o.Close())
			r.boot(t)
			if row := r.row(t); len(row.Typed) != 0 || len(r.pending(t)) != 0 {
				t.Fatalf("after the restart %+v pending %v", row, r.pending(t))
			}
			// now Y to Z goes by two observers alone: no test, no click
			r.mu.Lock()
			r.probes = nil
			r.mu.Unlock()
			r.see("w1", ipZ, "w2", "w3")
			r.passes(2)
			cs := r.changes(t)
			last := cs[len(cs)-1]
			if last.Old != ipY || last.New != ipZ || last.First || last.Hold != "" || last.DoneAt == nil || r.found(t, "w1") != ipZ || len(r.probes) != 0 {
				t.Fatalf("Y to Z: %+v found %q probes %v", last, r.found(t, "w1"), r.probes)
			}
		})
	}
}

// A restart while Y still waits: it still waits, with observers arriving
// after the restart.
func TestFirstMoveStillWaitsAfterARestart(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	r.zone(t)
	r.typedSwitch(t)
	r.see("w1", ipY, "w2")
	r.passes(2)
	before := r.only(t)
	must(t, r.o.Close())
	r.boot(t)
	r.see("w1", ipY, "w2", "w3") // more observers now
	r.passes(2)
	after := r.only(t)
	if after.ID != before.ID || after.Hold != HoldUnverified || !after.First || r.found(t, "w1") != "" || r.memoOf(t, "w1") != ipX {
		t.Fatalf("after the restart: %+v", after)
	}
}

// A node that was Automatic before, with a found address and no memo, goes by
// the normal evidence rules.
func TestFirstOldAutomaticNodeGoesByTheNormalRules(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	r.zone(t)
	r.seed(t, "w1", ipX)
	r.see("w1", ipY, "w2", "w3")
	r.passes(2)
	c := r.only(t)
	if c.First || c.Hold != "" || r.found(t, "w1") != ipY || len(r.probes) != 0 {
		t.Fatalf("change %+v probes %v", c, r.probes)
	}
}

// A saved first move is held again if it is retargeted by observers alone.
// A zone that keeps failing leaves the first move open for good. It was let go
// all the same: the next change of address is not held on it.
func TestFirstMoveLeftOpenByAZoneDoesNotHoldTheNextChange(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	r.zone(t) // the change stays open: no provider
	r.typedSwitch(t)
	r.see("w1", ipY, "w2", "w3")
	r.probeWho = "w1"
	r.passes(2)
	c := r.only(t)
	if c.Hold != "" || !c.First || !c.Trust.Probed {
		t.Fatalf("change %+v", c)
	}
	r.probeWho = "" // the next address does not answer: the observers are enough
	r.see("w1", ipZ, "w2", "w3")
	r.passes(2)
	open := 0
	for _, c := range r.changes(t) {
		if !c.open() {
			continue
		}
		open++
		if c.New != ipZ || c.Hold != "" || c.First {
			t.Errorf("held on the first move: %+v", c)
		}
	}
	if open == 0 {
		t.Fatal("no open change")
	}
}

// A node that waits for its first move keeps its records when a neighbour on
// the same address moves.
func TestFirstWaitingNodesRowsHoldANeighboursChange(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	ctl := r.holdOff(t)
	r.see("w1", ipX, "w2", "w3")
	r.passes(2)
	_, err := r.o.SetNodeAddress(ctx, r.admin, ctl, AddressAutomatic, "")
	must(t, err)
	r.o.trustAsync.Wait()
	if r.memoOf(t, ctl) != ipX || r.found(t, "w1") != ipX {
		t.Fatalf("memo %q found %q", r.memoOf(t, ctl), r.found(t, "w1"))
	}
	r.see("w1", ipY, "w2", "w3")
	r.passes(2)
	c := r.only(t)
	if c.Hold != HoldShared || c.HoldNode != ctl || len(c.Zones) != 0 {
		t.Fatalf("the waiting node's rows do not hold the change: %+v", c)
	}
}

// A node with a shared Off node's rows waits: an Off node's held values count
// as owned by it.
func TestFirstOffNodesHeldRowsHoldAChange(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	ctl := r.holdOff(t) // Off, its rows at X
	r.seed(t, "w1", ipX)
	r.see("w1", ipY, "w2", "w3")
	r.passes(2)
	c := r.only(t)
	if c.Hold != HoldShared || c.HoldNode != ctl {
		t.Fatalf("change %+v", c)
	}
	if st, _, _, canMove, _ := r.o.addressState(ctx, c, "controller", false); st != "waits_node" || !canMove {
		t.Fatalf("state %q canMove %v", st, canMove)
	}
	must(t, r.o.MoveAddressNow(ctx, r.admin, c.ID)) // the admin's word still moves it
	if c = r.only(t); c.Hold != "" || !c.Forced {
		t.Fatalf("after Move now: %+v", c)
	}
}

// Two saves of one node at once: the second is refused, not written over.
func TestSetNodeAddressRefusesAChangeMeanwhile(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	r.o.addr.rowMu.Lock() // the save below waits here, after it read the node
	done := make(chan error, 1)
	go func() {
		_, err := r.o.SetNodeAddress(ctx, r.admin, "w1", AddressFixed, ipX)
		done <- err
	}()
	time.Sleep(300 * time.Millisecond)
	n := offNodeRow(t, r, "w1")
	n.PublicIP = ipZ
	must(t, r.o.store.Nodes.Update(ctx, n))
	r.o.addr.rowMu.Unlock()
	err := <-done
	if c, ok := errs.IsConflict(err); !ok || c.Msg != "The node's address was changed meanwhile. Try again." {
		t.Fatalf("err = %v", err)
	}
	if got := offNodeRow(t, r, "w1").PublicIP; got != ipZ {
		t.Fatalf("overwritten: %q", got)
	}
}

// the records of the panel name: a pending default ingress keeps its A.
func TestFirstPendingPanelNameKeepsItsA(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t, pubIface(ipY+"/24")) // an IPv4 of its own, another than the typed one
	ctx := context.Background()
	ctl := r.holdOff(t) // Off, panel A at X
	must(t, r.o.store.Nodes.SetAddressOff(ctx, ctl, false))
	zs, err := r.o.dns.All(ctx)
	must(t, err)
	ws, err := r.o.nameWants(ctx, zs)
	must(t, err)
	if !slices.ContainsFunc(ws, func(w dnscap.Want) bool { return w.Type == "A" && w.Value == ipY && !w.Hold }) {
		t.Fatalf("not pending: wants %+v", ws) // the control: Y is written at once
	}
	r.editRow(t, func(row *addressRow) { row.Typed = map[string]string{ctl: ipX} })
	ws, err = r.o.nameWants(ctx, zs)
	must(t, err)
	for _, w := range ws {
		if w.Type == "A" && !w.Hold {
			t.Fatalf("an A is written while pending: %+v", ws)
		}
	}
	if !slices.ContainsFunc(ws, func(w dnscap.Want) bool { return w.Hold }) {
		t.Fatalf("the name is not held: %+v", ws)
	}
}

// recRig is addrRig on a panel with a records provider: the controller typed
// at X serves shop.acme.dev.
type recRig struct {
	*addrRig
	n *twoNodes
	f *zoneFake
}

func newRecRig(t *testing.T, ifaces ...worker.Iface) *recRig {
	t.Helper()
	f := &zoneFake{}
	r := &addrRig{view: map[string]string{}, by: map[string][]string{}, look: map[string]string{}, asked: map[string]int{},
		now:        time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC),
		probeAsked: true, hostName: "home.test", admin: newAddrAdmin()}
	if len(ifaces) == 0 {
		ifaces = []worker.Iface{{Name: "eth0", Prefixes: []string{"192.168.1.5/24"}}}
	}
	n := newTwoNodes(t, WithDNS(func(string, DNSCreds) (DNSProvider, error) { return f, nil }),
		WithHostInterfaces(func() []worker.Iface { return ifaces }), r.seams())
	r.o, r.dir = n.orch, n.dir
	ctx := context.Background()
	c, err := r.o.AddConnector(ctx, ConnectorAdd{OrgID: nil, Kind: "namecheap", Values: map[string]string{"user": "u", "key": "k", "client_ip": "203.0.113.7"}})
	must(t, err)
	_, err = r.o.ManageDNSDomain(ctx, nil, c.Connector.ID, "acme.dev", nil)
	must(t, err)
	return &recRig{addrRig: r, n: n, f: f}
}

// typedShop types the controller at X and serves shop.acme.dev from it.
func (r *recRig) typedShop(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	ctl := r.n.ctl.ID
	_, err := r.o.SetNodePublicIP(ctx, r.admin, ctl, ipX)
	must(t, err)
	_, err = r.o.AttachDomain(ctx, r.n.devT.ID, DomainSpec{Host: "shop.acme.dev"})
	must(t, err)
	r.o.WaitDomainApply()
	r.o.WaitDNS()
	if !r.zoneHas("shop", "A", ipX) {
		t.Fatalf("no A at %s: %v", ipX, r.f.rs)
	}
	return ctl
}

func (r *recRig) zoneHas(name, typ, data string) bool {
	r.f.mu.Lock()
	defer r.f.mu.Unlock()
	return slices.ContainsFunc(r.f.rs, func(x libdns.RR) bool { return x.Name == name && x.Type == typ && x.Data == data })
}

func (r *recRig) zoneType(name, typ string) bool {
	r.f.mu.Lock()
	defer r.f.mu.Unlock()
	return slices.ContainsFunc(r.f.rs, func(x libdns.RR) bool { return x.Name == name && x.Type == typ })
}

// With IPv6 on, a node that has only an IPv6 and nothing typed keeps its live
// A while the AAAA is written; a typed IPv6 drops it.
func TestFirstIPv6OnKeepsTheLiveA(t *testing.T) {
	t.Parallel()
	const v6 = "2a01:4f8::7"
	r := newRecRig(t, pubIface(v6+"/64"))
	ctx := context.Background()
	must(t, r.o.settings.Set(ctx, "ipv6", "true"))
	ctl := r.typedShop(t)
	_, err := r.o.SetNodePublicIP(ctx, r.admin, ctl, "")
	must(t, err)
	r.o.trustAsync.Wait()
	r.o.WaitDNS()
	if !r.zoneHas("shop", "A", ipX) || !r.zoneHas("shop", "AAAA", v6) {
		t.Fatalf("zone %v: want the A kept and an AAAA", r.f.rs)
	}
	out, err := r.o.GetNode(ctx, ctl)
	must(t, err)
	if !slices.Equal(out.RecordsAt, []string{ipX}) || out.AddressMode != AddressAutomatic {
		t.Fatalf("records_at %v mode %s", out.RecordsAt, out.AddressMode)
	}
	if d, err := r.o.NodeDetail(ctx, ctl); err != nil || !d.AddressNoIPv4 {
		t.Fatalf("detail %+v %v", d, err)
	}
	// a typed IPv6 drops the A: the admin named the address
	_, err = r.o.SetNodePublicIP(ctx, r.admin, ctl, "2001:db8::1")
	must(t, err)
	r.o.WaitDNS()
	if r.zoneType("shop", "A") || !r.zoneHas("shop", "AAAA", "2001:db8::1") {
		t.Fatalf("typed IPv6: zone %v", r.f.rs)
	}
}

// Fixed to Automatic on a node with an IPv4 of its own that is not the typed
// one: the records stay until the new address answers, or Move now.
func TestFirstPendingNodeKeepsItsRowsUntilTested(t *testing.T) {
	for _, how := range []string{"test passed", "move now"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			r := newRecRig(t, pubIface(ipY+"/24"))
			ctx := context.Background()
			ctl := r.typedShop(t)
			r.passes(2) // a typed node stores what the watch found
			if r.found(t, ctl) != ipY {
				t.Fatalf("found %q", r.found(t, ctl))
			}
			_, err := r.o.SetNodePublicIP(ctx, r.admin, ctl, "")
			must(t, err)
			r.o.trustAsync.Wait()
			r.o.WaitDNS()
			if r.found(t, ctl) != "" || r.memoOf(t, ctl) != ipX {
				t.Fatalf("found %q memo %q", r.found(t, ctl), r.memoOf(t, ctl))
			}
			if !r.zoneHas("shop", "A", ipX) || r.zoneHas("shop", "A", ipY) {
				t.Fatalf("records moved at the switch: %v", r.f.rs)
			}
			if how == "test passed" {
				r.passes(2) // the new address does not answer
				if c := r.only(t); !c.Unsaved || !c.First || r.found(t, ctl) != "" {
					t.Fatalf("change %+v", c)
				}
				r.o.WaitDNS()
				if !r.zoneHas("shop", "A", ipX) || r.zoneHas("shop", "A", ipY) {
					t.Fatalf("records moved untested: %v", r.f.rs)
				}
				r.probeWho = ctl
				r.passes(1)
			} else {
				r.passes(2)
				must(t, r.o.MoveAddressNow(ctx, r.admin, r.only(t).ID))
			}
			r.o.WaitDNS()
			if !r.zoneHas("shop", "A", ipY) || r.zoneHas("shop", "A", ipX) {
				t.Fatalf("after %s: %v", how, r.f.rs)
			}
			if len(r.row(t).Typed) != 0 || len(r.pending(t)) != 0 {
				t.Fatalf("still pending: %+v", r.row(t))
			}
		})
	}
}

// Off covers the sites' records only: the panel's own name still follows the
// address the mesh sees, with no hold, and the node's hosts stay held.
func TestOffNodePanelNameStillFollowsTheMeshView(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	ctl := r.holdOff(t) // Off, the panel name's A row at X
	r.o.SetPanelSeams(func(context.Context, string) (string, string) { return ipY, "" }, nil, func(context.Context, string) ([]string, error) { return nil, nil })
	zs, err := r.o.dns.All(ctx)
	must(t, err)
	ws, err := r.o.nameWants(ctx, zs)
	must(t, err)
	if len(ws) != 1 || ws[0].Hold || ws[0].Type != "A" || ws[0].Value != ipY || ws[0].Name != "panel" {
		t.Fatalf("panel wants = %+v", ws)
	}
	tg, err := r.o.nodeTarget(ctx, ctl)
	must(t, err)
	if tg.V4.IsValid() {
		t.Fatalf("the node's hosts moved to %s", tg.V4)
	}
}

func newAddrAdmin() *Principal {
	return &Principal{User: User{ID: "u-admin"}, Access: authz.User{ID: "u-admin", Active: true, Admin: true}}
}
