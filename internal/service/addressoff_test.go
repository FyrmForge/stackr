package service

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/worker"
)

// Nodes that exist at the upgrade have address_off set: they keep what the
// last release did until an admin picks Automatic on them.

// offAll puts every node of the rig Off, the way the migration leaves them.
func (r *addrRig) offAll(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	ns, err := r.o.store.Nodes.List(ctx)
	must(t, err)
	for _, n := range ns {
		must(t, r.o.store.Nodes.SetAddressOff(ctx, n.ID, true))
	}
}

func (r *addrRig) askedAbout(id string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.asked[id]
}

func (r *addrRig) addrProblems(t *testing.T) []string {
	t.Helper()
	ps, err := r.o.Problems(context.Background())
	must(t, err)
	var out []string
	for _, p := range ps {
		if len(p.Key) >= 8 && p.Key[:8] == "address." {
			out = append(out, p.Key+": "+p.Message)
		}
	}
	return out
}

func TestAddressOffNodesCauseNothing(t *testing.T) {
	t.Parallel()
	pub := []worker.Iface{{Name: "eth0", Public: true, Prefixes: []string{ipX + "/24"}}}
	r := newAddrRig(t, pub...)
	ctx := context.Background()
	r.zone(t)
	// w2 is a typed node from before the upgrade; w1 and w3 have nothing typed
	_, err := r.o.SetNodePublicIP(ctx, r.admin, "w2", ipZ)
	must(t, err)
	r.offAll(t)
	// a stale found address on an off node must not move its records either
	r.seed(t, "w3", ipY)
	r.see("w1", ipY, "w2", "w3")
	r.see("w2", ipY, "w1", "w3")
	r.ask("w1", ipY)
	r.ask("w2", ipY)
	r.ask("w3", ipY)
	r.passes(5)
	r.o.trustAsync.Wait()

	ctl, _ := r.o.controllerID(ctx)
	for _, id := range []string{ctl, "w1", "w2", "w3"} {
		if got := r.askedAbout(id); got != 0 {
			t.Errorf("%s was asked about %d times", id, got)
		}
	}
	if r.lookups != 0 {
		t.Errorf("%d lookups", r.lookups)
	}
	if got := r.found(t, "w1"); got != "" {
		t.Errorf("w1 found %q", got)
	}
	if cs := r.changes(t); len(cs) != 0 {
		t.Errorf("changes %+v", cs)
	}
	if ps := r.addrProblems(t); len(ps) != 0 {
		t.Errorf("problems %v", ps)
	}
	if n, ok, _ := r.o.store.Settings.Get(ctx, addressNotesKey); ok && n != "" && n != "{}" {
		t.Errorf("notes row %q: a mail or a kept address", n)
	}
	// the records point where c194e8c5's rule put them: the typed address,
	// the node's own public address, or nowhere
	want := map[string]string{ctl: ipX, "w2": ipZ, "w1": "", "w3": ""}
	for id, w := range want {
		v4, _, _, err := r.o.nodeAddrs(ctx, id)
		must(t, err)
		got := ""
		if v4.IsValid() {
			got = v4.String()
		}
		if got != w {
			t.Errorf("%s: records point at %q, want %q", id, got, w)
		}
	}
}

func TestAddressOffSwitchedNodeIsTheOnlyOneAsked(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	r.offAll(t)
	r.see("w1", ipY, "w2", "w3") // the others still observe for w1
	r.see("w2", ipY, "w1", "w3")
	r.see("w3", ipY, "w1", "w2")
	out, err := r.o.SetNodeAddress(ctx, r.admin, "w1", AddressAutomatic, "")
	must(t, err)
	if out.AddressMode != AddressAutomatic || !out.AddressWatched {
		t.Fatalf("out = %q watched %v", out.AddressMode, out.AddressWatched)
	}
	r.o.trustAsync.Wait() // the pass started by the switch: the first of two
	if got := r.found(t, "w1"); got != "" {
		t.Fatalf("found after one pass: %q (two passes in a row are needed)", got)
	}
	r.passes(1)
	if got := r.found(t, "w1"); got != ipY {
		t.Fatalf("w1 found %q", got)
	}
	ctl, _ := r.o.controllerID(ctx)
	for _, id := range []string{ctl, "w2", "w3"} {
		if got := r.askedAbout(id); got != 0 {
			t.Errorf("%s was asked about %d times", id, got)
		}
		if got := r.found(t, id); got != "" {
			t.Errorf("%s found %q", id, got)
		}
	}
}

func TestAddressOldTypedToAutomaticShowsThePlanFirst(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	r.zone(t)
	_, err := r.o.SetNodePublicIP(ctx, r.admin, "w1", ipX)
	must(t, err)
	r.offAll(t)
	save, err := r.o.SaveNodeAddress(ctx, r.admin, "w1", AddressAutomatic, "", false)
	must(t, err)
	n, _ := r.o.store.Nodes.Get(ctx, "w1")
	if !save.NeedsPlan || n.PublicIP != ipX || !n.AddressOff {
		t.Fatalf("plan first: %+v, node %q off=%v", save, n.PublicIP, n.AddressOff)
	}
	p, err := r.o.PlanAutomaticAddress(ctx, r.admin, "w1")
	must(t, err)
	if p.Typed != ipX || p.Watched || p.Found != "" {
		t.Fatalf("plan = %+v", p)
	}
	_, err = r.o.SaveNodeAddress(ctx, r.admin, "w1", AddressAutomatic, "", true)
	must(t, err)
	r.o.trustAsync.Wait()
	n, _ = r.o.store.Nodes.Get(ctx, "w1")
	if n.PublicIP != "" || n.AddressOff {
		t.Fatalf("after confirm: %q off=%v", n.PublicIP, n.AddressOff)
	}
	// the first found address moves what pointed at the typed one
	r.see("w1", ipY, "w2", "w3")
	r.passes(2)
	cs := r.changes(t)
	if len(cs) != 1 || cs[0].Old != ipX || cs[0].New != ipY {
		t.Fatalf("changes = %+v", cs)
	}
}

func TestAddressOffPlanTellsOffFromAutomatic(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	p, err := r.o.PlanAutomaticAddress(ctx, r.admin, "w1")
	must(t, err)
	if p.Typed != "" || p.Off || !p.Watched {
		t.Fatalf("automatic plan = %+v", p)
	}
	r.offAll(t)
	if p, err = r.o.PlanAutomaticAddress(ctx, r.admin, "w1"); err != nil || p.Typed != "" || !p.Off || p.Watched {
		t.Fatalf("off plan = %+v, %v", p, err)
	}
	// Off with nothing typed switches at once
	save, err := r.o.SaveNodeAddress(ctx, r.admin, "w1", AddressAutomatic, "", false)
	if err != nil || save.NeedsPlan {
		t.Fatalf("off to automatic: %+v, %v", save, err)
	}
	r.o.trustAsync.Wait()
}

func TestAddressModeTransitions(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	// Automatic to Off: found goes, the waiting change and its memos go
	r.seed(t, "w1", ipX)
	must(t, r.o.editAddressRow(ctx, func(row *addressRow) error {
		row.Changes = append(row.Changes, AddressChange{ID: "c1", Old: ipX, New: ipY, Nodes: []string{"w1"}, Unsaved: true, Hold: HoldUnverified, At: r.now})
		row.Refused = map[string]string{"w1": ipY}
		row.Typed = map[string]string{"w1": ipZ}
		return nil
	}))
	out, err := r.o.SetNodeAddress(ctx, r.admin, "w1", AddressOff, "")
	must(t, err)
	n, _ := r.o.store.Nodes.Get(ctx, "w1")
	row, err := r.o.loadAddressRowLocked(ctx)
	must(t, err)
	if out.AddressMode != AddressOff || out.AddressWatched || !n.AddressOff || n.FoundIP != "" || n.FoundAt != nil {
		t.Fatalf("off: out %+v node %+v", out.AddressMode, n)
	}
	if len(row.Changes) != 0 || len(row.Refused) != 0 || len(row.Typed) != 0 {
		t.Fatalf("row after off: %+v", row)
	}
	if es := auditActions(t, r.o, auditNodeIP); len(es) == 0 || es[len(es)-1].Detail != AddressOff {
		t.Fatalf("audit = %+v", es)
	}
	// Fixed (old, off) cleared with "" is off; Fixed (new) cleared with "" is automatic
	_, err = r.o.SetNodePublicIP(ctx, r.admin, "w1", ipX)
	must(t, err)
	if n, _ = r.o.store.Nodes.Get(ctx, "w1"); n.PublicIP != ipX || !n.AddressOff {
		t.Fatalf("fixed keeps the flag: %q off=%v", n.PublicIP, n.AddressOff)
	}
	out, err = r.o.SetNodePublicIP(ctx, r.admin, "w1", "")
	must(t, err)
	if n, _ = r.o.store.Nodes.Get(ctx, "w1"); n.PublicIP != "" || !n.AddressOff || out.AddressMode != AddressOff {
		t.Fatalf("old fixed cleared: %q off=%v mode %q", n.PublicIP, n.AddressOff, out.AddressMode)
	}
	_, err = r.o.SetNodePublicIP(ctx, r.admin, "w2", ipX)
	must(t, err)
	out, err = r.o.SetNodePublicIP(ctx, r.admin, "w2", "")
	must(t, err)
	r.o.trustAsync.Wait()
	if n, _ = r.o.store.Nodes.Get(ctx, "w2"); n.PublicIP != "" || n.AddressOff || out.AddressMode != AddressAutomatic {
		t.Fatalf("new fixed cleared: %q off=%v mode %q", n.PublicIP, n.AddressOff, out.AddressMode)
	}
	// bad input
	for name, c := range map[string][3]string{
		"unknown mode":      {"sometimes", "", "address_mode"},
		"address+automatic": {AddressAutomatic, ipX, "address_mode"},
		"address+off":       {AddressOff, ipX, "address_mode"},
		"fixed no address":  {AddressFixed, "", "public_ip"},
		"bad address":       {AddressFixed, "10.0.0.1", "public_ip"},
	} {
		_, err := r.o.SetNodeAddress(ctx, r.admin, "w3", c[0], c[1])
		if bad, ok := errs.IsInvalid(err); !ok || bad.Field != c[2] {
			t.Errorf("%s: err = %v, want invalid on %s", name, err, c[2])
		}
	}
	// fixed leaves the flag, off clears the typed address
	_, err = r.o.SetNodeAddress(ctx, r.admin, "w3", AddressFixed, ipZ)
	must(t, err)
	_, err = r.o.SetNodeAddress(ctx, r.admin, "w3", AddressOff, "")
	must(t, err)
	if n, _ = r.o.store.Nodes.Get(ctx, "w3"); n.PublicIP != "" || !n.AddressOff {
		t.Fatalf("fixed then off: %q off=%v", n.PublicIP, n.AddressOff)
	}
}

func TestAddressOffNodeRefusesKeepAndRaisesNoNotice(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	_, err := r.o.SetNodePublicIP(ctx, r.admin, "w1", ipX)
	must(t, err)
	r.o.noticesForTest(ctx)
	if !r.o.hasProblem(ctx, addrTypedAlert("w1")) {
		t.Fatal("a watched typed node gets its hint (the control of this test)")
	}
	must(t, r.o.store.Nodes.SetAddressOff(ctx, "w1", true))
	r.o.noticesForTest(ctx)
	if r.o.hasProblem(ctx, addrTypedAlert("w1")) {
		t.Fatal("the hint stays on an off node")
	}
	if err := r.o.KeepTypedAddress(ctx, r.admin, "w1"); !errors.As(err, new(errs.Conflict)) {
		t.Fatalf("keep on an off node: %v", err)
	}
}

func TestAddressNewNodesAreAutomatic(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	c, err := r.o.store.Nodes.GetByRole(ctx, node.Controller)
	must(t, err)
	j, err := r.o.nodeLeaf().CreatePending(ctx, "joiner", []string{"ingress"}, "wgkey")
	must(t, err)
	j, err = r.o.store.Nodes.Get(ctx, j.ID)
	must(t, err)
	if c.AddressOff || j.AddressOff {
		t.Fatalf("controller off=%v, joined off=%v", c.AddressOff, j.AddressOff)
	}
	if mode, _, _, _ := r.o.addressFields(ctx, c); mode != AddressAutomatic {
		t.Fatalf("controller mode %q", mode)
	}
}

// An off node is still one of the nodes that see a tunnel: the watch of
// another node counts it as an observer.
func TestAddressOffNodeStillObserves(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	r.zone(t)
	r.seed(t, "w1", ipX)
	must(t, r.o.store.Nodes.SetAddressOff(ctx, "w2", true))
	must(t, r.o.store.Nodes.SetAddressOff(ctx, "w3", true))
	r.see("w1", ipY, "w2", "w3")
	r.passes(2)
	cs := r.changes(t)
	if len(cs) != 1 || !slices.Equal(cs[0].Trust.Observers, []string{"w2", "w3"}) || cs[0].Hold != "" {
		t.Fatalf("changes = %+v", cs)
	}
}

// holdOff makes the rig's controller an Off node with a record of its own
// held at X: the panel name's A record, made while it had an address.
func (r *addrRig) holdOff(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	r.zone(t)
	must(t, r.o.store.Settings.Set(ctx, "panel_domain", "panel.home.dev"))
	must(t, r.o.store.DNSRecords.Create(ctx, store.DNSRecord{ID: "rec-1", Zone: "home.dev", Name: "panel", Type: "A", Value: ipX, TTL: 300, Kind: store.RecordName, CreatedAt: time.Now()}))
	ctl, err := r.o.controllerID(ctx)
	must(t, err)
	must(t, r.o.store.Nodes.SetAddressOff(ctx, ctl, true))
	r.probeWho = ""
	return ctl
}

func TestAddressOffHeldRecordsAreNotRewrittenOnTheFirstFind(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t, pubIface("2a01:4f8::7/64")) // an IPv6 of its own, no IPv4
	ctx := context.Background()
	ctl := r.holdOff(t)
	if got, _ := r.o.leavingAddress(ctx, offNodeRow(t, r, ctl)); got != ipX {
		t.Fatalf("leaving = %q", got)
	}
	// the plan comes first, from the held address
	save, err := r.o.SaveNodeAddress(ctx, r.admin, ctl, AddressAutomatic, "", false)
	must(t, err)
	p, err := r.o.PlanAutomaticAddress(ctx, r.admin, ctl)
	must(t, err)
	if !save.NeedsPlan || p.Typed != ipX || p.Watched {
		t.Fatalf("save %+v plan %+v", save, p)
	}
	// the API has no confirm step: the memo carries the same safety
	_, err = r.o.SetNodeAddress(ctx, r.admin, ctl, AddressAutomatic, "")
	must(t, err)
	r.o.trustAsync.Wait()
	if d, err := r.o.NodeDetail(ctx, ctl); err != nil || !d.AddressNoIPv4 {
		t.Fatalf("before anything is found: no IPv4 %v, %v", d.AddressNoIPv4, err)
	}
	r.ask(ctl, ipY) // the node's own lookup alone, and the new address does not answer
	r.passes(2)
	if got := r.found(t, ctl); got != "" {
		t.Fatalf("found saved untested: %q", got)
	}
	cs := r.changes(t)
	if len(cs) != 1 || cs[0].Old != ipX || cs[0].New != ipY || !cs[0].Unsaved || cs[0].Hold != HoldUnverified {
		t.Fatalf("changes = %+v", cs)
	}
	// waiting for the admin is no failure, another reason still is
	resume := pauseDNS(r.o)
	looking := errors.Join(r.o.noPublicIP(ctx, ctl, "controller"), r.o.noPublicIP(ctx, "w1", "w1"))
	bad := errors.Join(looking, errors.New("Namecheap said no"))
	for _, c := range []struct {
		err  error
		want string
		rec  string
	}{{looking, "", RecordsWaiting}, {bad, bad.Error(), RecordsFailed}} {
		r.o.dnsSync.mu.Lock()
		r.o.dnsSync.failed, r.o.dnsSync.err = map[string]string{ctl: c.err.Error()}, c.err
		r.o.dnsSync.mu.Unlock()
		if d, err := r.o.NodeDetail(ctx, ctl); err != nil || d.AddressFailed != c.want || d.AddressNoIPv4 {
			t.Fatalf("%v: failed %q, no IPv4 %v, %v", c.err, d.AddressFailed, d.AddressNoIPv4, err)
		}
		if out, err := r.o.GetNode(ctx, ctl); err != nil || out.AddressRecords != c.rec || out.AddressFailed != c.want || out.AddressWaiting != cs[0].New || out.AddressNoIPv4 {
			t.Fatalf("%v: api records %q failed %q, %v", c.err, out.AddressRecords, out.AddressFailed, err)
		}
	}
	// the API has no such block: it says the records are not written
	if out, err := r.o.GetNode(ctx, ctl); err != nil || out.AddressRecords != RecordsFailed {
		t.Fatalf("api = %+v, %v", out, err)
	}
	resume()
	must(t, r.o.MoveAddressNow(ctx, r.admin, cs[0].ID))
	cs = r.changes(t)
	if got := r.found(t, ctl); got != ipY || len(cs) != 1 || cs[0].Hold != "" || !slices.Equal(cs[0].Zones, []string{"home.dev"}) {
		t.Fatalf("after Move now: found %q changes %+v", got, cs)
	}
}

func TestAddressOffHeldRecordsMoveWhenTheNewAddressAnswers(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	ctl := r.holdOff(t)
	r.probeWho = ctl
	_, err := r.o.SetNodeAddress(ctx, r.admin, ctl, AddressAutomatic, "")
	must(t, err)
	r.o.trustAsync.Wait()
	r.ask(ctl, ipY)
	r.passes(2)
	cs := r.changes(t)
	if got := r.found(t, ctl); got != ipY || len(cs) != 1 || cs[0].Old != ipX || cs[0].New != ipY || cs[0].Hold != "" {
		t.Fatalf("found %q changes %+v", got, cs)
	}
}

func TestAddressOffHeldRecordsFoundAgainIsNoChange(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	ctl := r.holdOff(t)
	_, err := r.o.SetNodeAddress(ctx, r.admin, ctl, AddressAutomatic, "")
	must(t, err)
	r.o.trustAsync.Wait()
	r.ask(ctl, ipX)
	r.passes(2)
	if got := r.found(t, ctl); got != ipX || len(r.changes(t)) != 0 || len(r.addrProblems(t)) != 0 {
		t.Fatalf("found %q changes %+v problems %v", got, r.changes(t), r.addrProblems(t))
	}
}

func TestAddressOffBackToOffDropsTheMemo(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	ctl := r.holdOff(t)
	_, err := r.o.SetNodeAddress(ctx, r.admin, ctl, AddressAutomatic, "")
	must(t, err)
	r.o.trustAsync.Wait()
	if row, _ := r.o.loadAddressRowLocked(ctx); row.Typed[ctl] != ipX {
		t.Fatalf("memo = %v", row.Typed)
	}
	_, err = r.o.SetNodeAddress(ctx, r.admin, ctl, AddressOff, "")
	must(t, err)
	if row, _ := r.o.loadAddressRowLocked(ctx); len(row.Typed) != 0 {
		t.Fatalf("memo kept: %v", row.Typed)
	}
}

func TestAddressOffWithNothingHeldHasNoPlan(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	r.zone(t)
	must(t, r.o.store.Nodes.SetAddressOff(ctx, "w1", true))
	save, err := r.o.SaveNodeAddress(ctx, r.admin, "w1", AddressAutomatic, "", false)
	must(t, err)
	r.o.trustAsync.Wait()
	if save.NeedsPlan {
		t.Fatal("a plan for nothing")
	}
	r.see("w1", ipY, "w2", "w3")
	r.passes(2)
	if got := r.found(t, "w1"); got != ipY || len(r.changes(t)) != 0 {
		t.Fatalf("first find: %q %+v", got, r.changes(t))
	}
}

func TestAddressOffWithOwnPublicIPv4HasNoPlan(t *testing.T) {
	t.Parallel()
	pub := []worker.Iface{{Name: "eth0", Public: true, Prefixes: []string{ipX + "/24"}}}
	r := newAddrRig(t, pub...)
	ctx := context.Background()
	ctl := r.holdOff(t) // a record at X, but the node has its own public IPv4
	if got, _ := r.o.leavingAddress(ctx, offNodeRow(t, r, ctl)); got != "" {
		t.Fatalf("leaving = %q", got)
	}
	save, err := r.o.SaveNodeAddress(ctx, r.admin, ctl, AddressAutomatic, "", false)
	must(t, err)
	r.o.trustAsync.Wait()
	r.passes(2)
	if save.NeedsPlan || len(r.changes(t)) != 0 {
		t.Fatalf("save %+v changes %+v", save, r.changes(t))
	}
}

func offNodeRow(t *testing.T, r *addrRig, id string) store.Node {
	t.Helper()
	n, err := r.o.store.Nodes.Get(context.Background(), id)
	must(t, err)
	return n
}

func TestNoPublicIPTextForAutomatic(t *testing.T) {
	t.Parallel()
	auto := (&NoPublicIP{Node: "h4", Automatic: true}).Error()
	if auto != "Node h4 has no public IP address for DNS records yet. stackr is looking for it." {
		t.Errorf("automatic = %q", auto)
	}
	if got := (&NoPublicIP{Node: "h4"}).Error(); got != "Node h4 has no public IP address for DNS records; set one on the node" {
		t.Errorf("other = %q", got)
	}
}

func TestAddressNoIPv4Yet(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		mode, eff string
		want      bool
	}{
		{AddressAutomatic, "2001:db8::1", true},
		{AddressAutomatic, ipX, false},
		{AddressAutomatic, "", false},
		{AddressFixed, "2001:db8::1", false},
		{AddressOff, "2001:db8::1", false},
	} {
		if got := noIPv4Yet(c.mode, c.eff); got != c.want {
			t.Errorf("%v: %v", c, got)
		}
	}
}

// pauseDNS keeps the background records sync from starting until the
// returned func runs: one of its own accord (the boot's) clears the failure
// a test scripts.
func pauseDNS(o *Orchestrator) (resume func()) {
	k := o.dnsKick
	for {
		k.mu.Lock()
		if !k.busy {
			k.busy = true
			k.mu.Unlock()
			break
		}
		k.mu.Unlock()
		k.Wait()
	}
	return func() {
		k.mu.Lock()
		k.busy, k.again = false, false
		k.mu.Unlock()
	}
}

// A node with a public IPv4 of its own moves there at once: the plan says so.
func TestAddressPlanNamesTheNodesOwnIPv4(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t, pubIface(ipY+"/24"))
	ctx := context.Background()
	ctl, err := r.o.controllerID(ctx)
	must(t, err)
	_, err = r.o.SetNodePublicIP(ctx, r.admin, ctl, ipX)
	must(t, err)
	if p, err := r.o.PlanAutomaticAddress(ctx, r.admin, ctl); err != nil || p.Typed != ipX || p.Found != ipY {
		t.Fatalf("plan = %+v, %v", p, err)
	}
}

// The address block of an Off node leaves the missing address to the DNS
// banner; a provider that fails keeps its red line. The API has no banner.
func TestAddressBlockLeavesTheMissingAddressToTheBanner(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	ctl := r.holdOff(t)
	r.o.trustAsync.Wait()
	defer pauseDNS(r.o)()
	own := r.o.noPublicIP(ctx, ctl, "controller")
	provider := errors.New("Namecheap said no")
	for name, c := range map[string]struct {
		err              error
		screen, api, rec string
	}{
		"own address missing":       {errors.Join(own), "", "", RecordsWaiting}, // nothing failed: the records stay
		"provider failed":           {errors.Join(provider), provider.Error(), provider.Error(), RecordsFailed},
		"both":                      {errors.Join(own, provider), errors.Join(own, provider).Error(), errors.Join(own, provider).Error(), RecordsFailed},
		"another node's is missing": {errors.Join(r.o.noPublicIP(ctx, "w1", "w1")), "", "", ""},
	} {
		r.o.dnsSync.mu.Lock()
		r.o.dnsSync.failed, r.o.dnsSync.err = map[string]string{ctl: c.err.Error()}, c.err
		r.o.dnsSync.mu.Unlock()
		d, err := r.o.NodeDetail(ctx, ctl)
		must(t, err)
		out, err := r.o.GetNode(ctx, ctl)
		must(t, err)
		if d.AddressFailed != c.screen || out.AddressFailed != c.api || out.AddressRecords != c.rec {
			t.Errorf("%s: screen %q, api %q, records %q", name, d.AddressFailed, out.AddressFailed, out.AddressRecords)
		}
	}
}
