package service

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/worker"
)

func (r *addrRig) ctl(t *testing.T) string {
	t.Helper()
	id, err := r.o.controllerID(context.Background())
	must(t, err)
	return id
}

// publicWorker makes node id a vantage: a public address of its own and an
// agent that can connect a probe to a given address.
func (r *addrRig) publicWorker(id string, probeAt bool) {
	r.o.mesh.Report(context.Background(), id, worker.Facts{ProbeAt: probeAt,
		Interfaces: []worker.Iface{{Name: "eth0", Public: true, Prefixes: []string{"198.51.100.9/24"}}}})
}

func (r *addrRig) only(t *testing.T) AddressChange {
	t.Helper()
	cs := r.changes(t)
	if len(cs) != 1 {
		t.Fatalf("changes = %+v", cs)
	}
	return cs[0]
}

// seedLookup is a node whose saved address is X and whose only evidence of Y
// is its own lookup.
func (r *addrRig) lookupMove(t *testing.T, id string) {
	t.Helper()
	r.zone(t)
	r.seed(t, id, ipX)
	r.ask(id, ipY)
}

func TestProbeControllerAnswersAndMoves(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctl := r.ctl(t)
	r.lookupMove(t, ctl)
	r.probeWho = ctl
	r.passes(2)
	c := r.only(t)
	if c.Hold != "" || c.Unsaved || !c.Trust.Probed || r.found(t, ctl) != ipY || !c.Runnable() {
		t.Fatalf("change = %+v found %q", c, r.found(t, ctl))
	}
	if len(r.probes) == 0 || !strings.HasSuffix(r.probes[0], " "+ipY) || !strings.Contains(r.probes[0], "https://home.test/") {
		t.Fatalf("probe asked %v", r.probes)
	}
}

func TestProbeNoAnswerFromOutsideHoldsAndSavesNothing(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctl := r.ctl(t)
	r.lookupMove(t, ctl)
	r.publicWorker("w2", true)
	r.passes(2)
	c := r.only(t)
	if c.Hold != HoldUnverified || c.Reason != ReasonNoAnswer || c.Inside || !c.Unsaved || len(c.Zones) != 0 {
		t.Fatalf("change = %+v", c)
	}
	if r.found(t, ctl) != ipX {
		t.Fatalf("found address saved: %q", r.found(t, ctl))
	}
	n, _ := r.o.store.Nodes.Get(context.Background(), ctl)
	if a := r.o.nodeAddress(context.Background(), n); a.V4.String() != ipX {
		t.Fatalf("own records would follow %v", a)
	}
	if !strings.HasPrefix(r.probes[0], "w2 ") {
		t.Fatalf("vantage = %q, want the public worker", r.probes[0])
	}
	if got := c.ProbeText(); got != "The new address "+ipY+" did not answer. Nothing moves until it answers or you press Move now." {
		t.Fatalf("text = %q", got)
	}
}

func TestProbeAnotherServerAnswers(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctl := r.ctl(t)
	r.lookupMove(t, ctl)
	r.publicWorker("w2", true)
	r.probeWho = "some-other-node"
	r.passes(2)
	c := r.only(t)
	if c.Hold != HoldUnverified || c.Reason != ReasonOtherAnswer || r.found(t, ctl) != ipX {
		t.Fatalf("change = %+v", c)
	}
	if got := c.ProbeText(); got != "Another server answers at "+ipY+". Nothing moves until you press Move now." {
		t.Fatalf("text = %q", got)
	}
}

func TestProbeFromInsideCannotTest(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctl := r.ctl(t)
	r.lookupMove(t, ctl) // no public worker: the controller asks itself
	r.passes(2)
	c := r.only(t)
	if c.Hold != HoldUnverified || c.Reason != ReasonCannotTest || !c.Inside || r.found(t, ctl) != ipX {
		t.Fatalf("change = %+v", c)
	}
	if !strings.Contains(c.ProbeText(), "Your router may not allow it.") {
		t.Fatalf("text = %q", c.ProbeText())
	}
	if !strings.HasPrefix(r.probes[0], " ") {
		t.Fatalf("vantage = %q, want the controller", r.probes[0])
	}
}

func TestProbeNoHostOrNoVantageCannotTest(t *testing.T) {
	t.Parallel()
	for name, set := range map[string]func(*addrRig){
		"no host":         func(r *addrRig) { r.hostName = "" },
		"vantage not met": func(r *addrRig) { r.probeAsked = false },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newAddrRig(t)
			ctl := r.ctl(t)
			r.lookupMove(t, ctl)
			r.publicWorker("w2", true)
			set(r)
			r.passes(2)
			c := r.only(t)
			if c.Hold != HoldUnverified || c.Reason != ReasonCannotTest || c.Inside || r.found(t, ctl) != ipX {
				t.Fatalf("change = %+v", c)
			}
			if strings.Contains(c.ProbeText(), "router") {
				t.Fatalf("text = %q", c.ProbeText())
			}
		})
	}
}

func TestProbeOldAgentIsNotAVantage(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctl := r.ctl(t)
	r.lookupMove(t, ctl)
	r.publicWorker("w2", false) // would ask the old address
	r.passes(2)
	if c := r.only(t); !c.Inside || !strings.HasPrefix(r.probes[0], " ") {
		t.Fatalf("change = %+v probes %v", c, r.probes)
	}
}

func TestProbeWorkerLookupAloneNeedsTheProbeToo(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctl := r.ctl(t)
	r.lookupMove(t, "w1")
	r.publicWorker("w2", true)
	r.passes(2) // w1 serves no name of its own here: nothing to ask for
	r.mu.Lock()
	r.hostName = "w1.test"
	r.mu.Unlock()
	r.passes(1)
	c := r.only(t)
	if c.Hold != HoldUnverified || c.Reason != ReasonNoAnswer || r.found(t, "w1") != ipX || !slices.Equal(c.Nodes, []string{"w1"}) {
		t.Fatalf("worker change = %+v", c)
	}
	r.mu.Lock()
	r.probeWho = "w1"
	r.mu.Unlock()
	r.passes(1)
	c = r.only(t)
	if c.Hold != "" || c.Unsaved || r.found(t, "w1") != ipY || !c.Runnable() {
		t.Fatalf("after it answers: %+v found %q", c, r.found(t, "w1"))
	}
	_ = ctl
}

func TestProbeHeldThenAnswersReleasesByItself(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctl := r.ctl(t)
	r.lookupMove(t, ctl)
	r.publicWorker("w2", true)
	r.passes(2)
	if r.only(t).Hold != HoldUnverified {
		t.Fatal("not held")
	}
	r.mu.Lock()
	r.probeWho = ctl
	r.mu.Unlock()
	r.passes(1)
	c := r.only(t)
	if c.Hold != "" || c.Unsaved || r.found(t, ctl) != ipY {
		t.Fatalf("change = %+v", c)
	}
}

func TestProbeMoveNowSavesTheAddressAndReleases(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctl := r.ctl(t)
	r.lookupMove(t, ctl)
	r.publicWorker("w2", true)
	r.passes(2)
	c := r.only(t)
	must(t, r.o.MoveAddressNow(context.Background(), r.admin, c.ID))
	c = r.only(t)
	if c.Hold != "" || c.Unsaved || !c.Runnable() || r.found(t, ctl) != ipY {
		t.Fatalf("change = %+v found %q", c, r.found(t, ctl))
	}
	r.passes(3) // still the same address: no second change, still released
	if c2 := r.only(t); c2.ID != c.ID || c2.Hold != "" {
		t.Fatalf("after passes: %+v", c2)
	}
}

func TestProbeBackToOldAddressDropsTheChange(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctl := r.ctl(t)
	r.lookupMove(t, ctl)
	r.publicWorker("w2", true)
	r.passes(2)
	r.only(t)
	r.ask(ctl, ipX)
	r.passes(1)
	if cs := r.changes(t); len(cs) != 0 {
		t.Fatalf("changes = %+v", cs)
	}
}

func TestProbeThirdAddressReplacesTheHeldChange(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctl := r.ctl(t)
	r.lookupMove(t, ctl)
	r.publicWorker("w2", true)
	r.passes(2)
	r.ask(ctl, ipZ)
	r.passes(2)
	c := r.only(t)
	if c.New != ipZ || c.Old != ipX || c.Hold != HoldUnverified {
		t.Fatalf("change = %+v", c)
	}
}

func TestProbeDismissIsRememberedAfterTheCleanup(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctl := r.ctl(t)
	r.lookupMove(t, ctl)
	r.publicWorker("w2", true)
	r.passes(2)
	must(t, r.o.DismissAddressChange(context.Background(), r.admin, r.only(t).ID))
	r.passes(3)
	if cs := r.changes(t); len(cs) != 1 || !cs[0].Dismissed {
		t.Fatalf("raised again: %+v", cs)
	}
	r.mu.Lock()
	r.now = r.now.Add(8 * 24 * time.Hour)
	r.mu.Unlock()
	r.passes(3) // the dismissed one is cleaned up, and does not come back
	if cs := r.changes(t); len(cs) != 0 {
		t.Fatalf("after the cleanup: %+v", cs)
	}
	r.ask(ctl, ipZ) // another address is news again
	r.passes(2)
	if c := r.only(t); c.New != ipZ {
		t.Fatalf("change = %+v", c)
	}
}

func TestProbeHeldChangeSurvivesARestart(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctl := r.ctl(t)
	r.lookupMove(t, ctl)
	r.publicWorker("w2", true)
	r.passes(2)
	before := r.only(t)
	must(t, r.o.Close())
	r.boot(t)
	r.publicWorker("w2", true)
	r.passes(2)
	after := r.only(t)
	if after.ID != before.ID || after.Hold != HoldUnverified || r.found(t, ctl) != ipX {
		t.Fatalf("after the restart: %+v", after)
	}
}

func TestProbeGainsAnObserverAndIsReleasedTheNormalWay(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctl := r.ctl(t)
	r.lookupMove(t, ctl)
	r.publicWorker("w2", true)
	r.passes(2)
	r.see(ctl, ipY, "w2", "w3") // two tunnels see it now
	r.passes(1)
	c := r.only(t)
	if c.Hold != "" || c.Unsaved || r.found(t, ctl) != ipY {
		t.Fatalf("change = %+v", c)
	}
}

// The very first address is saved with no probe: no record points anywhere.
func TestProbeFirstFoundNeedsNoProbe(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctl := r.ctl(t)
	r.ask(ctl, ipY)
	r.passes(2)
	if r.found(t, ctl) != ipY || len(r.probes) != 0 || len(r.changes(t)) != 0 {
		t.Fatalf("found %q probes %v changes %v", r.found(t, ctl), r.probes, r.changes(t))
	}
}

// A typed address left behind follows the probe rule: held when it fails,
// and the first found address is not saved then.
func TestProbeTypedLeftoverFollowsTheRule(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	r.zone(t)
	_, err := r.o.SetNodePublicIP(ctx, r.admin, "w1", ipX)
	must(t, err)
	_, err = r.o.SetNodePublicIP(ctx, r.admin, "w1", "")
	must(t, err)
	r.ask("w1", ipY)
	r.passes(2)
	c := r.only(t)
	if c.Hold != HoldUnverified || c.Old != ipX || c.Approved || r.found(t, "w1") != "" {
		t.Fatalf("held: %+v found %q", c, r.found(t, "w1"))
	}
	r.mu.Lock()
	r.probeWho = "w1"
	r.hostName = "w1.test"
	r.mu.Unlock()
	r.passes(1)
	c = r.only(t)
	if c.Hold != "" || r.found(t, "w1") != ipY || c.Approved {
		t.Fatalf("released: %+v found %q", c, r.found(t, "w1"))
	}
}

// Offline for more than 24 hours stops a node holding a shared address.
func TestAddressSharedHoldLetsGoOfANodeOfflineOverADay(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	r.zone(t)
	for _, id := range []string{"w1", "w2"} {
		r.seed(t, id, ipX)
	}
	r.see("w1", ipY, "w3", "ctl")
	r.see("w2", ipX, "w3", "ctl")
	r.passes(2)
	if c := r.only(t); c.Hold != HoldShared || c.HoldNode != "w2" {
		t.Fatalf("change = %+v", c)
	}
	setStatus := func(st string) {
		n, _ := r.o.store.Nodes.Get(ctx, "w2")
		n.Status = st
		must(t, r.o.store.Nodes.Update(ctx, n))
	}
	advance := func(d time.Duration) {
		r.mu.Lock()
		r.now = r.now.Add(d)
		r.mu.Unlock()
	}
	setStatus("offline")
	advance(23 * time.Hour)
	r.passes(1)
	if c := r.only(t); c.Hold != HoldShared {
		t.Fatalf("offline 23 h: %+v", c)
	}
	advance(2 * time.Hour)
	r.passes(1)
	if c := r.only(t); c.Hold != "" || !c.Runnable() {
		t.Fatalf("offline 25 h: %+v", c)
	}
	setStatus("online")
	r.passes(1)
	if c := r.only(t); c.Hold != HoldShared {
		t.Fatalf("back online: %+v", c)
	}
}

// After a restart nothing is known of when the node went offline: it counts
// from the restart, so the hold lasts longer rather than shorter.
func TestAddressSharedHoldCountsFromTheRestart(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	r.zone(t)
	for _, id := range []string{"w1", "w2"} {
		r.seed(t, id, ipX)
	}
	n, _ := r.o.store.Nodes.Get(ctx, "w2")
	n.Status = "offline"
	must(t, r.o.store.Nodes.Update(ctx, n))
	r.see("w1", ipY, "w3", "ctl")
	r.see("w2", ipX, "w3", "ctl")
	r.passes(2)
	r.mu.Lock()
	r.now = r.now.Add(30 * time.Hour) // long ago for the node, but this panel only just looked
	r.mu.Unlock()
	if c := r.only(t); c.Hold != HoldShared {
		t.Fatalf("change = %+v", c)
	}
	r.passes(1)
	if c := r.only(t); c.Hold != "" {
		t.Fatalf("30 h after the first look: %+v", c)
	}
}

func TestAddressMoveNowOnASharedHold(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	r.zone(t)
	for _, id := range []string{"w1", "w2"} {
		r.seed(t, id, ipX)
	}
	r.see("w1", ipY, "w3", "ctl")
	r.see("w2", ipX, "w3", "ctl")
	r.passes(2)
	c := r.only(t)
	if c.Hold != HoldShared {
		t.Fatalf("change = %+v", c)
	}
	must(t, r.o.MoveAddressNow(ctx, r.admin, c.ID))
	c = r.only(t)
	if c.Hold != "" || !c.Forced || !c.Runnable() {
		t.Fatalf("after Move now: %+v", c)
	}
	r.passes(3)
	if c = r.only(t); c.Hold != "" || !c.Runnable() {
		t.Fatalf("after passes: %+v", c)
	}
}

// A passed first move is not the admin's word over another node.
func TestAddressTypedFirstMoveDoesNotOverrideASharedHold(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	r.zone(t)
	r.seed(t, "w2", ipX) // w2 still uses X
	_, err := r.o.SetNodePublicIP(ctx, r.admin, "w1", ipX)
	must(t, err)
	_, err = r.o.SetNodePublicIP(ctx, r.admin, "w1", "")
	must(t, err)
	r.probeWho = "w1"
	r.see("w1", ipY, "w3")
	r.passes(2)
	if c := r.only(t); c.Hold != HoldShared || c.HoldNode != "w2" || c.Approved || c.Forced {
		t.Fatalf("change = %+v", c)
	}
}

// failing makes every write of the address.moves row fail until healed.
func failRow(t *testing.T, o *Orchestrator) (heal func()) {
	t.Helper()
	_, err := o.db.ExecContext(context.Background(), `CREATE TRIGGER fail_moves BEFORE UPDATE ON settings WHEN NEW.key = 'address.moves' BEGIN SELECT RAISE(ABORT, 'boom'); END`)
	must(t, err)
	_, err = o.db.ExecContext(context.Background(), `CREATE TRIGGER fail_moves_in BEFORE INSERT ON settings WHEN NEW.key = 'address.moves' BEGIN SELECT RAISE(ABORT, 'boom'); END`)
	must(t, err)
	return func() {
		_, err := o.db.ExecContext(context.Background(), `DROP TRIGGER fail_moves`)
		must(t, err)
		_, err = o.db.ExecContext(context.Background(), `DROP TRIGGER fail_moves_in`)
		must(t, err)
	}
}

// The found address and the change are one write: a failure between them
// loses neither, and the next pass makes both.
func TestAddressWatchWritesFoundAndChangeTogether(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	r.zone(t)
	r.seed(t, "w1", ipX)
	r.see("w1", ipY, "w2", "w3")
	r.o.SettleForTest() // no background write while the row fails
	heal := failRow(t, r.o)
	r.passes(3)
	if r.found(t, "w1") != ipX || len(r.changes(t)) != 0 {
		t.Fatalf("a half write: found %q changes %v", r.found(t, "w1"), r.changes(t))
	}
	heal()
	r.passes(1) // the count stood: one pass is enough now
	if c := r.only(t); r.found(t, "w1") != ipY || c.Old != ipX || c.New != ipY {
		t.Fatalf("after healing: %+v found %q", c, r.found(t, "w1"))
	}
}

func TestAddressTypedSwitchWritesNodeAndChangeTogether(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	r.zone(t)
	r.seed(t, "w1", ipY)
	_, err := r.o.SetNodePublicIP(ctx, r.admin, "w1", ipX)
	must(t, err)
	r.o.SettleForTest() // the first save's sync and notices must not write while the row fails
	heal := failRow(t, r.o)
	if _, err = r.o.SetNodePublicIP(ctx, r.admin, "w1", ""); err == nil {
		t.Fatal("the failed write said nothing")
	}
	n, _ := r.o.store.Nodes.Get(ctx, "w1")
	if n.PublicIP != ipX || len(r.changes(t)) != 0 {
		t.Fatalf("a half write: %q %v", n.PublicIP, r.changes(t))
	}
	heal()
	_, err = r.o.SetNodePublicIP(ctx, r.admin, "w1", "")
	must(t, err)
	if row := r.row(t); row.Typed["w1"] != ipX || r.found(t, "w1") != "" || len(row.Changes) != 0 {
		t.Fatalf("after healing: %+v found %q", row, r.found(t, "w1"))
	}
}

// Update never writes the found address: a copy read before the watch saved
// it must not undo it.
func TestNodeUpdateKeepsTheFoundAddress(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	old, err := r.o.store.Nodes.Get(ctx, "w1")
	must(t, err)
	must(t, r.o.store.Nodes.SetFound(ctx, "w1", ipY, time.Now()))
	old.Name = "renamed"
	must(t, r.o.store.Nodes.Update(ctx, old))
	n, _ := r.o.store.Nodes.Get(ctx, "w1")
	if n.FoundIP != ipY || n.FoundAt == nil || n.Name != "renamed" {
		t.Fatalf("node = %+v", n)
	}
	var _ store.Node
}

func TestAddressFirstFoundWithTypedLeftoverIsHeldUnverified(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	r.zone(t)
	_, err := r.o.SetNodePublicIP(ctx, r.admin, "w1", ipX)
	must(t, err)
	_, err = r.o.SetNodePublicIP(ctx, r.admin, "w1", "")
	must(t, err)
	r.see("w1", ipY, "w2") // one tunnel, no lookup: not an approval either
	r.passes(2)
	if c := r.only(t); c.Hold != HoldUnverified || c.Approved || r.found(t, "w1") != "" {
		t.Fatalf("change = %+v", c)
	}
}

// busy from the save until the sync that carries it ends; a sync running
// when the save lands does not clear it.
func TestAddressSyncBusyUntilTheCarryingSyncEnds(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	n, _ := r.o.store.Nodes.Get(ctx, "w1")
	d := &r.o.dnsSync
	running := d.begin() // a sync is going
	r.o.addressSaved("w1")
	d.mu.Lock()
	d.finish(running, nil) // it ends: it did not carry the save
	d.mu.Unlock()
	if busy, _ := r.o.addressSync(ctx, n); !busy {
		t.Fatal("the running sync cleared the save")
	}
	next := d.begin()
	d.mu.Lock()
	d.finish(next, context.DeadlineExceeded)
	d.mu.Unlock()
	if busy, failed := r.o.addressSync(ctx, n); busy || failed == "" {
		t.Fatalf("after the carrying sync failed: busy %v failed %q", busy, failed)
	}
	again := d.begin()
	d.mu.Lock()
	d.finish(again, nil)
	d.mu.Unlock()
	if busy, failed := r.o.addressSync(ctx, n); busy || failed != "" {
		t.Fatalf("after a later sync worked: %v %q", busy, failed)
	}
}

// A real save: busy until the sync ends, also with no zones at all.
func TestAddressSyncEndsWithNoZones(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	release := r.o.HoldDNSKicks()
	_, err := r.o.SetNodePublicIP(ctx, r.admin, "w1", ipX)
	must(t, err)
	n, _ := r.o.store.Nodes.Get(ctx, "w1")
	if busy, _ := r.o.addressSync(ctx, n); !busy {
		t.Fatal("not busy after the save")
	}
	release()
	r.o.WaitDNS()
	if busy, failed := r.o.addressSync(ctx, n); busy || failed != "" {
		t.Fatalf("after the sync: %v %q", busy, failed)
	}
}

func TestAddressSyncBusyAfterARestartWhileAChangeIsRunnable(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	r.zone(t)
	r.seed(t, "w1", ipX)
	r.see("w1", ipY, "w2", "w3")
	r.o.HoldDNSKicks() // never released: the move must still be open at the restart
	r.passes(2)
	must(t, r.o.Close())
	r.holdDNS = true // the boot's own sync must not end before the look
	r.boot(t)
	n, _ := r.o.store.Nodes.Get(ctx, "w1")
	if busy, _ := r.o.addressSync(ctx, n); !busy {
		t.Fatal("a runnable change after a restart is not busy")
	}
	r.o.dnsKick.mu.Lock()
	r.o.dnsKick.busy = false
	r.o.dnsKick.mu.Unlock()
	r.o.dnsKick.Kick()
	r.o.WaitDNS()
	if busy, _ := r.o.addressSync(ctx, n); busy {
		t.Fatal("busy for ever after the first sync")
	}
}

// round 3

func (r *addrRig) editRow(t *testing.T, fn func(*addressRow)) {
	t.Helper()
	must(t, r.o.editAddressRow(context.Background(), func(row *addressRow) error { fn(row); return nil }))
}

func (r *addrRig) row(t *testing.T) addressRow {
	t.Helper()
	row, err := r.o.loadAddressRow(context.Background())
	must(t, err)
	return row
}

func byOld(cs []AddressChange, old string) *AddressChange {
	for i := range cs {
		if cs[i].Old == old {
			return &cs[i]
		}
	}
	return nil
}

// A typed address that is the very address found first: nothing moved.
func TestAddressTypedLeftoverEqualToFoundRecordsNothing(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	r.zone(t)
	_, err := r.o.SetNodePublicIP(ctx, r.admin, "w1", ipX)
	must(t, err)
	_, err = r.o.SetNodePublicIP(ctx, r.admin, "w1", "")
	must(t, err)
	r.see("w1", ipX, "w2", "w3")
	r.passes(2)
	if r.found(t, "w1") != ipX || len(r.changes(t)) != 0 {
		t.Fatalf("found %q changes %+v", r.found(t, "w1"), r.changes(t))
	}
	if _, left := r.row(t).Typed["w1"]; left {
		t.Fatal("the typed entry stayed")
	}
}

// openSaved is a saved, still open X to Y of w1 (held: one tunnel only).
func (r *addrRig) openSaved(t *testing.T) {
	t.Helper()
	r.editRow(t, func(row *addressRow) {
		addChange(row, ipX, ipY, []string{"w1"}, AddressTrust{Observers: []string{"w3"}}, false, false, time.Now().UTC())
	})
	r.seed(t, "w1", ipY)
}

// An unsaved change leaves every other change alone, going on or back.
func TestAddressUnsavedChangeLeavesASavedOneAlone(t *testing.T) {
	t.Parallel()
	for name, to := range map[string]string{"onward": ipZ, "reverse": ipX} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newAddrRig(t)
			r.zone(t)
			r.openSaved(t)
			r.seed(t, "w2", ipY) // w2 is behind the same router, its own lookup says it moved on
			r.ask("w2", to)
			r.passes(2)
			cs := r.changes(t)
			xy, un := byOld(cs, ipX), byOld(cs, ipY)
			if len(cs) != 2 || xy == nil || un == nil || xy.New != ipY || xy.Unsaved || !un.Unsaved || un.New != to {
				t.Fatalf("changes = %+v", cs)
			}
			r.ask("w2", ipY) // back to the saved address: only the unsaved one goes
			r.passes(1)
			cs = r.changes(t)
			if len(cs) != 1 || cs[0].Old != ipX || cs[0].New != ipY {
				t.Fatalf("after going back: %+v", cs)
			}
		})
	}
}

// Released (by a passed probe, or Move now) the change retargets and merges
// as a saved one does, and keeps its id.
func TestAddressReleasedUnsavedChangeRetargetsOthers(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"probe", "move now"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			r := newAddrRig(t)
			r.zone(t)
			r.openSaved(t)
			r.seed(t, "w2", ipY)
			r.ask("w2", ipZ)
			r.passes(2)
			un := byOld(r.changes(t), ipY)
			if un == nil || !un.Unsaved {
				t.Fatalf("changes = %+v", r.changes(t))
			}
			if xy := byOld(r.changes(t), ipX); xy == nil || xy.New != ipY || xy.Unsaved {
				t.Fatalf("the saved change was touched before the release: %+v", r.changes(t))
			}
			id := un.ID
			if how == "probe" {
				r.mu.Lock()
				r.probeWho, r.hostName = "w2", "w2.test"
				r.mu.Unlock()
				r.passes(1)
			} else {
				must(t, r.o.MoveAddressNow(context.Background(), r.admin, id))
			}
			cs := r.changes(t)
			xz, yz := byOld(cs, ipX), byOld(cs, ipY)
			if len(cs) != 2 || xz == nil || yz == nil || xz.New != ipZ || yz.New != ipZ || yz.Unsaved || yz.ID != id || r.found(t, "w2") != ipZ {
				t.Fatalf("changes = %+v found %q", cs, r.found(t, "w2"))
			}
		})
	}
}

// What the pass read before its probes may be old by the time it writes.
func TestAddressPassSkipsNodesThatChangedDuringTheProbe(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, mutate := range map[string]func(*addrRig){
		"made fixed": func(r *addrRig) {
			n, _ := r.o.store.Nodes.Get(ctx, "w1")
			n.PublicIP = ipZ
			must(t, r.o.store.Nodes.Update(ctx, n))
		},
		"found elsewhere": func(r *addrRig) { must(t, r.o.store.Nodes.SetFound(ctx, "w1", ipZ, time.Now())) },
		"dismissed": func(r *addrRig) {
			r.editRow(t, func(row *addressRow) { row.Refused = map[string]string{"w1": ipY} })
		},
		"removed": func(r *addrRig) { must(t, r.o.store.Nodes.Delete(ctx, "w1")) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newAddrRig(t)
			r.zone(t)
			r.seed(t, "w1", ipX)
			r.ask("w1", ipY)
			r.probeWho, r.hostName = "w1", "w1.test"
			var once sync.Once
			r.probeHook = func() { once.Do(func() { mutate(r) }) }
			r.passes(2)
			n, err := r.o.store.Nodes.Get(ctx, "w1")
			if err == nil && n.FoundIP == ipY || len(r.changes(t)) != 0 {
				t.Fatalf("the stale pass wrote: %+v %v", n, r.changes(t))
			}
		})
	}
}

// Switching to Fixed takes the node out of its unsaved change.
func TestAddressFixedSwitchDropsTheUnsavedChange(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	r.zone(t)
	r.seed(t, "w1", ipX)
	r.ask("w1", ipY)
	r.passes(2)
	if c := r.only(t); !c.Unsaved {
		t.Fatalf("change = %+v", c)
	}
	_, err := r.o.SetNodePublicIP(context.Background(), r.admin, "w1", ipZ)
	must(t, err)
	if cs := r.changes(t); len(cs) != 0 {
		t.Fatalf("changes = %+v", cs)
	}
}

// The controller on the new address too: both sit behind the router that moved.
func TestProbeControllerOnTheNewAddressIsInside(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctl := r.ctl(t)
	r.zone(t)
	r.seed(t, ctl, ipY)
	r.seed(t, "w1", ipX)
	r.ask("w1", ipY)
	r.hostName = "w1.test"
	r.passes(2)
	c := r.only(t)
	if c.Reason != ReasonCannotTest || !c.Inside {
		t.Fatalf("change = %+v", c)
	}
}
