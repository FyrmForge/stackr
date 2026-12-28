package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/authz"
	"github.com/FyrmForge/stackr/internal/mesh"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/dockerfake"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/worker"
)

const (
	ipX = "203.0.113.10"
	ipY = "203.0.113.20"
	ipZ = "203.0.113.30"
)

// addrRig is a panel whose controller sits behind a router (private
// interface only), with workers w1..w3, and a world the test scripts: what
// the mesh sees per node, what the outside lookup answers per node.
type addrRig struct {
	o       *Orchestrator
	dir     string
	mu      sync.Mutex
	view    map[string]string   // node id to the address its tunnel is seen from
	by      map[string][]string // node id to who sees it
	look    map[string]string   // node id to the lookup's answer; "" = silent
	lookups int
	asked   map[string]int // node id to the questions the watch asked about it (view and lookup)
	now     time.Time
	admin   *Principal

	probeWho   string // what the probe's answering Caddy says; "" = nobody
	probeAsked bool   // the vantage could be asked
	probes     []string
	hostName   string // the name to ask for; "" = none
	probeHook  func() // runs inside a probe, before it answers
	holdDNS    bool   // the next boot starts with records syncs held
}

func (r *addrRig) probeFn(_ context.Context, vantage, url, addr string) (string, bool) {
	if h := r.probeHook; h != nil {
		h()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.probes = append(r.probes, vantage+" "+url+" "+addr)
	return r.probeWho, r.probeAsked
}

func (r *addrRig) hostFn(context.Context, []string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.hostName
}

// seams are the scripted world: the mesh view, the lookup, the clock and the
// outside test of a new address.
func (r *addrRig) seams() Option {
	return func(o *options) {
		r.viewSeams()(o)
		o.dnsHold = r.holdDNS
		WithAddressProbe(r.probeFn, r.hostFn)(o)
	}
}

func (r *addrRig) viewSeams() Option {
	return WithAddressSeams(
		func(_ context.Context, id string) (string, []string) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.asked[id]++
			return r.view[id], r.by[id]
		},
		func(_ context.Context, id string) (string, error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.lookups++
			r.asked[id]++
			if r.look[id] == "" {
				return "", errors.New("silent")
			}
			return r.look[id], nil
		},
		func() time.Time { r.mu.Lock(); defer r.mu.Unlock(); return r.now },
	)
}

func (r *addrRig) boot(t *testing.T, ifaces ...worker.Iface) {
	t.Helper()
	if len(ifaces) == 0 {
		ifaces = []worker.Iface{{Name: "eth0", Prefixes: []string{"192.168.1.5/24"}}}
	}
	o, err := New(Config{DataDir: r.dir, SecretsKey: testKey, Conntrack: r.dir + "/nf_conntrack"},
		WithDocker(dockerfake.New()), WithVIP(vipStub{}), WithProxy(func(context.Context, json.RawMessage) error { return nil }),
		WithHostInterfaces(func() []worker.Iface { return ifaces }), r.seams())
	must(t, err)
	t.Cleanup(func() { _ = o.Close() })
	o.trustAsync.Wait()
	r.o = o
}

func newAddrRig(t *testing.T, ifaces ...worker.Iface) *addrRig {
	t.Helper()
	r := &addrRig{dir: t.TempDir(), view: map[string]string{}, by: map[string][]string{}, look: map[string]string{}, asked: map[string]int{},
		now:        time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC),
		probeAsked: true, hostName: "home.test",
		admin: &Principal{User: User{ID: "u-admin"}, Access: authz.User{ID: "u-admin", Active: true, Admin: true}}}
	r.boot(t, ifaces...)
	for i, id := range []string{"w1", "w2", "w3"} {
		must(t, r.o.store.Nodes.Create(context.Background(), store.Node{
			ID: id, Name: id, Slug: id, Role: node.Worker, Tags: "[]", RangeCIDR: fmt.Sprintf("10.%d.0.0/16", 209+i),
			Status: node.StatusOnline, CreatedAt: time.Now(),
		}))
	}
	return r
}

// see scripts what the mesh shows for node id.
func (r *addrRig) see(id, ip string, by ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.view[id], r.by[id] = ip, by
}

func (r *addrRig) ask(id, ip string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.look[id] = ip
}

func (r *addrRig) passes(n int) {
	r.o.trustAsync.Wait() // a pass a switch to Automatic started in the background
	for range n {
		r.o.CheckAddresses(context.Background())
		r.o.trustAsync.Wait() // its notice pass
	}
}

func (r *addrRig) found(t *testing.T, id string) string {
	t.Helper()
	n, err := r.o.store.Nodes.Get(context.Background(), id)
	must(t, err)
	return n.FoundIP
}

// seed gives a node a found address as if the watch had saved it.
func (r *addrRig) seed(t *testing.T, id, ip string) {
	t.Helper()
	must(t, r.o.store.Nodes.SetFound(context.Background(), id, ip, time.Now()))
}

func (r *addrRig) changes(t *testing.T) []AddressChange {
	t.Helper()
	cs, err := r.o.AddressChanges(context.Background())
	must(t, err)
	return cs
}

// A zone to move: without one a released change is finished at once.
func (r *addrRig) zone(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	must(t, r.o.store.Connectors.Create(ctx, store.Connector{ID: "c-dns", Kind: "x-none", Name: "DNS", Host: "x", Settings: "{}", Capabilities: store.StringList{"dns"}, ShareAll: true, CreatedAt: time.Now()}))
	must(t, r.o.store.DNSDomains.Create(ctx, store.DNSDomain{ID: "z-1", ConnectorID: "c-dns", Name: "home.dev", ShareAll: true, CreatedAt: time.Now()}))
}

func TestAddressFirstFindNeedsTwoPassesAndIsNoChange(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	r.see("w1", ipX, "w2", "w3")
	r.passes(1)
	if got := r.found(t, "w1"); got != "" {
		t.Fatalf("saved after one pass: %q", got)
	}
	r.passes(1)
	if got := r.found(t, "w1"); got != ipX {
		t.Fatalf("found = %q, want %s", got, ipX)
	}
	if cs := r.changes(t); len(cs) != 0 {
		t.Fatalf("first address raised %v", cs)
	}
}

func TestAddressSingleDisagreeingPassDoesNothing(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	r.zone(t)
	r.seed(t, "w1", ipX)
	r.see("w1", ipY, "w2", "w3")
	r.passes(1)
	r.see("w1", ipX, "w2", "w3") // back before the second look
	r.passes(2)
	if got := r.found(t, "w1"); got != ipX || len(r.changes(t)) != 0 {
		t.Fatalf("a blip moved something: %q %v", got, r.changes(t))
	}
}

func TestAddressMeshAndLookupDisagreeIsAProblem(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	r.seed(t, "w1", ipX)
	r.see("w1", ipY, "w2", "w3")
	r.ask("w1", ipZ)
	r.passes(3)
	if got := r.found(t, "w1"); got != ipX || len(r.changes(t)) != 0 {
		t.Fatalf("disagreement moved: %q %v", got, r.changes(t))
	}
	if !r.o.hasProblem(context.Background(), addrDisagreeAlert("w1")) {
		t.Fatal("no disagree problem")
	}
	r.ask("w1", ipY) // they agree now
	r.passes(2)
	if r.o.hasProblem(context.Background(), addrDisagreeAlert("w1")) || r.found(t, "w1") != ipY {
		t.Fatalf("agreement did not clear and move: %q", r.found(t, "w1"))
	}
}

func TestAddressSingleSourceHoldsUntilMoveNow(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	r.zone(t)
	must(t, r.o.SetSetting(ctx, "address_lookup", "false"))
	r.seed(t, "w1", ipX)
	r.see("w1", ipY, "w2") // one tunnel, no lookup
	r.passes(2)
	cs := r.changes(t)
	if len(cs) != 1 || cs[0].Hold != HoldOneSource || cs[0].Old != ipX || cs[0].New != ipY || len(cs[0].Zones) != 0 {
		t.Fatalf("changes = %+v", cs)
	}
	if r.found(t, "w1") != ipX {
		t.Fatal("one observer changed the DNS target")
	}
	if r.lookups != 0 {
		t.Fatalf("lookup asked %d times with the setting off", r.lookups)
	}
	member := &Principal{User: User{ID: "u-m"}, Access: authz.User{ID: "u-m", Active: true}}
	if err := r.o.MoveAddressNow(ctx, member, cs[0].ID); !errors.Is(err, errs.ErrRefused) {
		t.Fatalf("a non admin: %v", err)
	}
	must(t, r.o.MoveAddressNow(ctx, r.admin, cs[0].ID))
	cs = r.changes(t)
	if cs[0].Hold != "" || !slices.Equal(cs[0].Zones, []string{"home.dev"}) {
		t.Fatalf("after Move now: %+v", cs[0])
	}
	if len(auditActions(t, r.o, auditAddrMove)) != 1 {
		t.Fatal("no audit entry")
	}
	if err := r.o.MoveAddressNow(ctx, r.admin, cs[0].ID); !errors.As(err, new(errs.Conflict)) {
		t.Fatalf("second Move now: %v", err)
	}
}

func TestAddressOneObserverPlusLookupIsTrusted(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	r.zone(t)
	r.seed(t, "w1", ipX)
	r.see("w1", ipY, "w2")
	r.ask("w1", ipY)
	r.passes(2)
	if cs := r.changes(t); len(cs) != 1 || cs[0].Hold != "" {
		t.Fatalf("changes = %+v", cs)
	}
}

func TestAddressTwoNodesBehindOneRouterAreOneChange(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	r.zone(t)
	for _, id := range []string{"w1", "w2"} {
		r.seed(t, id, ipX)
		r.see(id, ipY, "w3", "ctl")
	}
	r.passes(2)
	cs := r.changes(t)
	if len(cs) != 1 || len(cs[0].Nodes) != 2 || cs[0].Hold != "" {
		t.Fatalf("changes = %+v", cs)
	}
}

func TestAddressSharedHoldReleasedWhenTheLastNodeFollows(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	r.zone(t)
	for _, id := range []string{"w1", "w2"} {
		r.seed(t, id, ipX)
	}
	r.see("w1", ipY, "w3", "ctl")
	r.see("w2", ipX, "w3", "ctl") // w2 has not noticed yet
	r.passes(2)
	cs := r.changes(t)
	if len(cs) != 1 || cs[0].Hold != HoldShared || cs[0].HoldNode != "w2" || len(cs[0].Zones) != 0 {
		t.Fatalf("changes = %+v", cs)
	}
	r.see("w2", ipY, "w3", "ctl")
	r.passes(2)
	cs = r.changes(t)
	if len(cs) != 1 || cs[0].Hold != "" || len(cs[0].Nodes) != 2 || len(cs[0].Zones) != 1 {
		t.Fatalf("after w2 followed: %+v", cs)
	}
}

func TestAddressNewAddressOfAnotherNodeIsHeld(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	r.zone(t)
	r.seed(t, "w1", ipX)
	r.seed(t, "w2", ipY) // Y is w2's
	r.see("w1", ipY, "w3", "ctl")
	r.see("w2", ipY, "w3", "ctl")
	r.passes(2)
	cs := r.changes(t)
	if len(cs) != 1 || cs[0].Hold != HoldShared || cs[0].HoldNode != "w2" {
		t.Fatalf("changes = %+v", cs)
	}
}

func TestAddressChainsCollapse(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	r.zone(t)
	r.seed(t, "w1", ipX)
	r.see("w1", ipY, "w2", "w3")
	r.passes(2)
	r.see("w1", ipZ, "w2", "w3")
	r.passes(2)
	cs := r.changes(t)
	if len(cs) != 2 {
		t.Fatalf("changes = %+v", cs)
	}
	got := map[string]string{}
	for _, c := range cs {
		got[c.Old] = c.New
	}
	if got[ipX] != ipZ || got[ipY] != ipZ {
		t.Fatalf("chain = %v, want X to Z and Y to Z", got)
	}
}

// X to Y that never left its hold, then back to X: nothing moved, nothing to do.
func TestAddressThereAndBackBeforeReleaseLeavesNothing(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	r.zone(t)
	must(t, r.o.SetSetting(context.Background(), "address_lookup", "false"))
	r.seed(t, "w1", ipX)
	r.see("w1", ipY, "w2")
	r.passes(2)
	if cs := r.changes(t); len(cs) != 1 || cs[0].Hold != HoldOneSource {
		t.Fatalf("setup: %+v", cs)
	}
	r.see("w1", ipX, "w2")
	r.passes(2)
	if cs := r.changes(t); len(cs) != 0 {
		t.Fatalf("X to Y to X left %+v", cs)
	}
	if r.found(t, "w1") != ipX {
		t.Fatal("found address not back")
	}
}

// Once X to Y was released, a zone write may have landed: Y to X stays.
func TestAddressThereAndBackAfterReleaseKeepsTheReverse(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	r.zone(t)
	r.seed(t, "w1", ipX)
	r.see("w1", ipY, "w2", "w3")
	r.passes(2)
	r.see("w1", ipX, "w2", "w3")
	r.passes(2)
	cs := r.changes(t)
	if len(cs) != 1 || cs[0].Old != ipY || cs[0].New != ipX {
		t.Fatalf("changes = %+v", cs)
	}
}

// A retarget carries the new change's evidence, never the old one's.
func TestAddressRetargetDropsTheOldTrust(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	r.zone(t)
	must(t, r.o.SetSetting(ctx, "address_lookup", "false"))
	r.seed(t, "w1", ipX)
	r.see("w1", ipY, "w2")
	r.passes(2)
	cs := r.changes(t)
	must(t, r.o.MoveAddressNow(ctx, r.admin, cs[0].ID)) // admin approves X to Y
	r.see("w1", ipZ, "w2")
	r.passes(2)
	cs = r.changes(t)
	if len(cs) != 2 || cs[1].New != ipZ || !cs[1].Unsaved || cs[1].Approved || cs[1].Hold != HoldOneSource || r.found(t, "w1") != ipY {
		t.Fatalf("approval for Y leaked to Z: %+v", cs)
	}
	r.see("w1", ipZ, "w2", "w3")
	r.passes(2)
	var xz *AddressChange
	for _, c := range r.changes(t) {
		if c.Old == ipX {
			xz = &c
		}
	}
	if xz == nil || xz.New != ipZ || xz.Approved || xz.Hold != "" || !trustedChange(xz.Trust) || len(xz.Zones) != 1 {
		t.Fatalf("X to Z = %+v", xz)
	}
}

func TestAddressRetargetUnionsNodes(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	r.zone(t)
	r.seed(t, "w1", ipX)
	r.seed(t, "w2", ipY)
	r.see("w1", ipY, "w3", "ctl")
	r.see("w2", ipY, "w3", "ctl")
	r.passes(2) // X to Y for w1, held shared by w2 (Y is its)
	r.see("w2", ipZ, "w3", "ctl")
	r.passes(2) // Y to Z for w2: X to Y becomes X to Z
	seen := false
	defer func() {
		if !seen {
			t.Error("no X to Z change")
		}
	}()
	for _, c := range r.changes(t) {
		seen = seen || c.Old == ipX
		if c.Old == ipX && (c.New != ipZ || !slices.Contains(c.Nodes, "w1") || !slices.Contains(c.Nodes, "w2")) {
			t.Fatalf("X to Z = %+v", c)
		}
	}
}

// Two public IPv4 on one interface: a reorder is no move.
func TestAddressInterfaceReorderIsNoMove(t *testing.T) {
	t.Parallel()
	iface := []worker.Iface{{Name: "eth0", Public: true, Prefixes: []string{ipX + "/24", ipY + "/24"}}}
	r := newAddrRig(t, iface...)
	ctx := context.Background()
	ctl, _ := r.o.controllerID(ctx)
	r.seed(t, ctl, ipY)
	r.zone(t)
	r.passes(3)
	if r.found(t, ctl) != ipY || len(r.changes(t)) != 0 {
		t.Fatalf("found %q changes %+v", r.found(t, ctl), r.changes(t))
	}
}

func TestAddressTypedDiffers(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t, worker.Iface{Name: "eth0", Public: true, Prefixes: []string{ipX + "/24"}})
	ctx := context.Background()
	ctl, _ := r.o.controllerID(ctx)
	r.seed(t, ctl, ipX)
	n, _ := r.o.store.Nodes.Get(ctx, ctl)
	n.PublicIP, n.FoundIP = ipZ, ipY // a floating IP on a node with its own public address
	if _, differs, behind := r.o.typedDiffers(ctx, n); differs || behind {
		t.Fatalf("own public IPv4: differs %v behind %v", differs, behind)
	}
}

func TestAddressRunnable(t *testing.T) {
	t.Parallel()
	done := time.Now()
	for name, c := range map[string]AddressChange{
		"held":      {Hold: HoldShared, Zones: []string{"a"}},
		"no zones":  {},
		"finished":  {Zones: []string{"a"}, DoneAt: &done},
		"dismissed": {Zones: []string{"a"}, Dismissed: true},
	} {
		if c.Runnable() {
			t.Errorf("%s is runnable", name)
		}
	}
	if !(AddressChange{Zones: []string{"a"}}).Runnable() {
		t.Error("open, free, with zones is not runnable")
	}
}

func TestAddressRowSurvivesARestart(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	r.zone(t)
	r.seed(t, "w1", ipX)
	r.see("w1", ipY, "w2", "w3")
	r.passes(2)
	before := r.changes(t)
	must(t, r.o.Close())
	r.boot(t)
	after := r.changes(t)
	if len(before) != 1 || len(after) != 1 || after[0].ID != before[0].ID || after[0].New != ipY {
		t.Fatalf("before %+v after %+v", before, after)
	}
}

func TestAddressTypedNodeIsIgnored(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	_, err := r.o.SetNodePublicIP(ctx, r.admin, "w1", ipZ)
	must(t, err)
	r.see("w1", ipY, "w2", "w3")
	r.ask("w1", ipY)
	r.passes(3)
	if r.found(t, "w1") != ipY {
		t.Fatalf("typed node's found address = %q, want it saved for the comparison", r.found(t, "w1"))
	}
	n, _ := r.o.store.Nodes.Get(ctx, "w1")
	if a := r.o.nodeAddress(ctx, n); a.From != addrFixed || a.V4.String() != ipZ {
		t.Fatalf("address = %+v", a)
	}
	if f, differs, behind := r.o.typedDiffers(ctx, n); f != ipY || !differs || !behind {
		t.Fatalf("typedDiffers = %q %v %v", f, differs, behind)
	}
	// it moves on, and the typed node still raises nothing, not even a disagreement
	r.see("w1", ipX, "w2", "w3")
	r.ask("w1", ipZ)
	r.passes(3)
	if cs := r.changes(t); len(cs) != 0 || r.o.hasProblem(ctx, addrDisagreeAlert("w1")) {
		t.Fatalf("typed node raised %+v", cs)
	}
}

func TestAddressTypedToAutomaticWaitsForTheOutsideTest(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	r.zone(t)
	r.seed(t, "w1", ipY) // a typed node stores what the watch found
	_, err := r.o.SetNodePublicIP(ctx, r.admin, "w1", ipX)
	must(t, err)
	_, err = r.o.SetNodePublicIP(ctx, r.admin, "w1", "")
	must(t, err)
	// nothing moves at the switch: the found address is forgotten and found
	// again, tested; the typed one stays in the row
	if got := r.found(t, "w1"); got != "" || len(r.changes(t)) != 0 || r.row(t).Typed["w1"] != ipX {
		t.Fatalf("found %q changes %+v typed %v", got, r.changes(t), r.row(t).Typed)
	}
	r.probeWho = "w1"
	r.see("w1", ipY, "w2", "w3")
	r.passes(2)
	r.o.WaitDNS() // the zone's connector kind is not loaded: its move fails, the change stays to do
	cs := r.changes(t)
	if len(cs) != 1 || cs[0].Old != ipX || cs[0].New != ipY || cs[0].Hold != "" || !cs[0].First || !cs[0].Trust.Probed || !cs[0].Runnable() {
		t.Fatalf("changes = %+v", cs)
	}
}

func TestAddressTypedToAutomaticWaitsForTheFirstFind(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	r.zone(t)
	_, err := r.o.SetNodePublicIP(ctx, r.admin, "w1", ipX)
	must(t, err)
	_, err = r.o.SetNodePublicIP(ctx, r.admin, "w1", "")
	must(t, err)
	if len(r.changes(t)) != 0 {
		t.Fatal("a change with nothing found")
	}
	r.see("w1", ipY, "w2") // the new address does not answer: it waits
	r.passes(2)
	cs := r.changes(t)
	if len(cs) != 1 || cs[0].Old != ipX || cs[0].New != ipY || cs[0].Hold != HoldUnverified || !cs[0].Unsaved || !cs[0].First || cs[0].Approved || r.found(t, "w1") != "" {
		t.Fatalf("changes = %+v", cs)
	}
}

func TestAddressWorkerOwnIPWithOneObserver(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	r.zone(t)
	r.seed(t, "w1", ipX)
	n, err := r.o.store.Nodes.Get(t.Context(), "w1")
	must(t, err)
	r.o.applyAddresses(t.Context(), []addrNode{{n: n, cand: ipY, src: "own", trust: AddressTrust{Observers: []string{"w2"}}}}, r.now)
	r.o.judgeAddressChanges(t.Context())
	if c := r.only(t); c.Unsaved || c.Hold != HoldOneSource || r.found(t, "w1") != ipY {
		t.Fatalf("direct worker address: %+v", c)
	}
}

func TestAddressOwnInterfaceChangeRaisesTheSameEvent(t *testing.T) {
	t.Parallel()
	iface := []worker.Iface{{Name: "eth0", Public: true, Prefixes: []string{ipX + "/24"}}}
	r := newAddrRig(t, iface...)
	ctx := context.Background()
	r.zone(t)
	ctl, _ := r.o.controllerID(ctx)
	r.passes(2)
	if r.found(t, ctl) != ipX {
		t.Fatalf("remembered %q", r.found(t, ctl))
	}
	r.o.SettleForTest() // no background pass may read the interfaces while they change
	iface[0].Prefixes = []string{ipY + "/24"}
	r.passes(2)
	cs := r.changes(t)
	if len(cs) != 1 || cs[0].Old != ipX || cs[0].New != ipY || cs[0].Hold != "" {
		t.Fatalf("changes = %+v", cs)
	}
}

// A home node with a global IPv6 has no public IPv4: it still follows its router.
func TestAddressHomeNodeWithGlobalIPv6FollowsItsIPv4(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t, worker.Iface{Name: "eth0", Public: true, Prefixes: []string{"192.168.1.5/24", "2001:db8::5/64"}})
	ctx := context.Background()
	ctl, _ := r.o.controllerID(ctx)
	r.seed(t, ctl, ipX)
	r.see(ctl, ipY, "w1", "w2")
	r.passes(2)
	if r.found(t, ctl) != ipY {
		t.Fatalf("found %q", r.found(t, ctl))
	}
	n, _ := r.o.store.Nodes.Get(ctx, ctl)
	if a := r.o.nodeAddress(ctx, n); a.From != addrFound || a.V4.String() != ipY || !a.V6.IsValid() {
		t.Fatalf("address = %+v", a)
	}
}

func TestAddressLookupSilentForAnHourIsAProblem(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	r.passes(1)
	if r.o.hasProblem(ctx, addrLookupAlert) {
		t.Fatal("problem at once")
	}
	r.mu.Lock()
	r.now = r.now.Add(lookupSilent)
	r.mu.Unlock()
	r.passes(1)
	if !r.o.hasProblem(ctx, addrLookupAlert) {
		t.Fatal("no problem after an hour of silence")
	}
	r.ask("w1", ipX)
	r.ask("w2", ipX)
	r.ask("w3", ipX)
	ctl, _ := r.o.controllerID(ctx)
	r.ask(ctl, ipX)
	r.passes(1)
	if r.o.hasProblem(ctx, addrLookupAlert) {
		t.Fatal("problem not cleared by an answer")
	}
}

func TestAddressTypedIPv6AloneBringsNoFoundAddress(t *testing.T) {
	t.Parallel()
	r := newAddrRig(t)
	ctx := context.Background()
	r.seed(t, "w1", ipX)
	_, err := r.o.SetNodePublicIP(ctx, r.admin, "w1", "2001:db8::9")
	must(t, err)
	n, _ := r.o.store.Nodes.Get(ctx, "w1")
	if a := r.o.nodeAddress(ctx, n); a.V4.IsValid() || a.From != addrFixed {
		t.Fatalf("address = %+v", a)
	}
}

func obsOf(node, key string, seen string, hs time.Time, direct bool) meshObs {
	return meshObs{Node: node, Direct: direct, Fresh: true, Key: key, Facts: worker.Facts{
		Seen: map[string]string{key: seen}, Handshake: map[string]int64{key: hs.Unix()},
	}}
}

func TestMeshView(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	fresh := now.Add(-time.Minute)
	cases := []struct {
		name string
		obs  []meshObs
		want string
		by   []string
	}{
		{"one observer", []meshObs{obsOf("a", "k", ipX+":51820", fresh, true)}, ipX, []string{"a"}},
		{"two observers agree", []meshObs{obsOf("a", "k", ipX+":1", fresh, true), obsOf("b", "k", ipX+":2", fresh, true)}, ipX, []string{"a", "b"}},
		{"newest handshake wins", []meshObs{obsOf("a", "k", ipX+":1", fresh.Add(-time.Minute), true), obsOf("b", "k", ipY+":2", fresh, true)}, ipY, []string{"b"}},
		{"stale handshake", []meshObs{obsOf("a", "k", ipX+":1", now.Add(-handshakeFresh-time.Second), true)}, "", nil},
		{"never shook hands", []meshObs{obsOf("a", "k", ipX+":1", time.Unix(0, 0), true)}, "", nil},
		{"routed pair is not direct", []meshObs{obsOf("a", "k", ipX+":1", fresh, false)}, "", nil},
		{"observer down or stale facts", []meshObs{{Node: "a", Direct: true, Fresh: false, Key: "k", Facts: obsOf("a", "k", ipX+":1", fresh, true).Facts}}, "", nil},
		{"a LAN address is no answer", []meshObs{obsOf("a", "k", "192.168.1.9:51820", fresh, true)}, "", nil},
		{"CGNAT is no answer", []meshObs{obsOf("a", "k", "100.64.1.2:51820", fresh, true)}, "", nil},
		{"IPv6 is no answer", []meshObs{obsOf("a", "k", "[2001:db8::1]:51820", fresh, true)}, "", nil},
		{"no key in the spec", []meshObs{obsOf("a", "", ipX+":1", fresh, true)}, "", nil},
		{"mapped IPv4", []meshObs{obsOf("a", "k", "[::ffff:"+ipX+"]:1", fresh, true)}, ipX, []string{"a"}},
	}
	for _, c := range cases {
		s, ok := meshView(c.obs, now)
		if got := s.Addr.String(); (c.want == "") == ok || (ok && got != c.want) || !slices.Equal(s.By, c.by) {
			t.Errorf("%s: got %q %v ok=%v, want %q %v", c.name, got, s.By, ok, c.want, c.by)
		}
	}
}

// Two sites that both use 192.168.1.0/24 are told apart by node: each node
// gets what its own observers see.
func TestMeshViewTwoSitesSameLANPrefix(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	fresh := now.Add(-time.Minute)
	siteA := []meshObs{obsOf("w", "kA", ipX+":1", fresh, true)}
	siteB := []meshObs{obsOf("w", "kB", ipY+":1", fresh, true)}
	a, _ := meshView(siteA, now)
	b, _ := meshView(siteB, now)
	if a.Addr.String() != ipX || b.Addr.String() != ipY {
		t.Fatalf("A %v B %v", a.Addr, b.Addr)
	}
}

// The real mesh view reads the specs and facts the mesh holds.
func TestAddressRealMeshView(t *testing.T) {
	t.Parallel()
	n := newTwoNodes(t, withNoMeshNodes())
	o := n.orch
	ctx := context.Background()
	ctl := n.ctl.ID
	if err := o.store.Nodes.Update(ctx, func() store.Node { c := n.ctl; c.Status = node.StatusOnline; return c }()); err != nil {
		t.Fatal(err)
	}
	o.mesh.Report(ctx, ctl, worker.Facts{
		Seen:      map[string]string{"kw1": ipX + ":51820"},
		Handshake: map[string]int64{"kw1": time.Now().Add(-time.Minute).Unix()},
	})
	m := o.mesh // the mesh's own state, set the way its sync does
	m.mu.Lock()
	m.specs = map[string]worker.MeshSpec{ctl: {Peers: []mesh.Peer{{NodeID: "w1", PublicKey: "kw1"}}}}
	m.up = map[[2]string]bool{mesh.PairKey(ctl, "w1"): true}
	m.mu.Unlock()
	if ip, by := o.meshAddr(ctx, "w1"); ip != ipX || !slices.Equal(by, []string{ctl}) {
		t.Fatalf("view = %q %v", ip, by)
	}
	m.mu.Lock()
	delete(m.up, mesh.PairKey(ctl, "w1")) // routed through another node: not a direct view
	m.mu.Unlock()
	if ip, _ := o.meshAddr(ctx, "w1"); ip != "" {
		t.Fatalf("a Down pair gave %q", ip)
	}
}

// The panel name's hold works on an address the watch found: a name that
// already points elsewhere is never overwritten, one that points nowhere or
// at the found address is written.
func TestAddressPanelNameHoldCoversFoundAddress(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	answer := []string{"198.51.100.77"}
	n := newTwoNodes(t, WithPanelSeams(nil, nil, func(context.Context, string) ([]string, error) {
		mu.Lock()
		defer mu.Unlock()
		return answer, nil
	}))
	o := n.orch
	ctx := context.Background()
	must(t, o.store.Settings.Set(ctx, "panel_domain", "panel.home.dev"))
	must(t, o.store.Nodes.SetFound(ctx, n.ctl.ID, ipX, time.Now()))
	t1, err := o.panelTarget(ctx, n.ctl.ID)
	must(t, err)
	if t1.V4.IsValid() || t1.Saw.String() != ipX || len(t1.HeldAt) != 1 {
		t.Fatalf("name elsewhere: %+v", t1)
	}
	mu.Lock()
	answer = nil
	mu.Unlock()
	t2, err := o.panelTarget(ctx, n.ctl.ID)
	must(t, err)
	if t2.V4.String() != ipX || !t2.Seen {
		t.Fatalf("name nowhere: %+v", t2)
	}
}
