package service

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
)

// lanes is a worker ingress (h4) whose pushes the test holds, fails or
// lets through; the controller's push always passes.
type lanes struct {
	n    *twoNodes
	hold atomic.Bool
	fail atomic.Bool
	gate chan struct{}
}

func newLanes(t *testing.T, more ...Option) *lanes {
	t.Helper()
	l := &lanes{gate: make(chan struct{})}
	l.n = newTwoNodes(t, append(more, withSetup(func(o *Orchestrator) {
		o.sync.PushNode = func(ctx context.Context, node string, _ json.RawMessage) error {
			if ctl, _ := o.controllerID(ctx); node == ctl {
				return nil
			}
			if l.hold.Load() {
				select {
				case <-l.gate:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			if l.fail.Load() {
				return errors.New("caddy unreachable")
			}
			return nil
		}
	}))...)
	ingressNode(t, l.n, "h4", "")
	p := addPlacement(t, l.n, "h4", "h4", true)
	must(t, l.n.st.IngressPicks.Set(context.Background(), ScopeTile, l.n.devT.ID, p.ID))
	return l
}

func (l *lanes) open() {
	l.hold.Store(false)
	close(l.gate)
}

// applied waits until h4 applied a run newer than gen.
func (l *lanes) applied(t *testing.T, gen uint64) {
	t.Helper()
	for range 500 {
		for _, s := range l.n.orch.sync.Nodes() {
			if s.Node == "h4" && s.Applied > gen {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("h4 never applied a run newer than %d: %+v", gen, l.n.orch.sync.Nodes())
}

// A domain on a worker ingress reads applying until that worker lands a
// config built after the save, however fast the controller is.
func TestDomainApplyingUntilServingWorkerLands(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	l := newLanes(t)
	o := l.n.orch
	l.hold.Store(true)
	gen := o.sync.Runs()
	d, err := o.AttachDomain(ctx, l.n.devT.ID, DomainSpec{Host: "shop.example.org"})
	must(t, err)
	o.WaitDomainApply() // the run is over; the worker's lane is still held
	if applying, failed := o.DomainApply(ctx, d.ID); !applying || failed != "" {
		t.Fatalf("worker not landed: applying=%v failed=%q", applying, failed)
	}
	l.open()
	l.applied(t, gen)
	if applying, failed := o.DomainApply(ctx, d.ID); applying || failed != "" {
		t.Fatalf("worker landed: applying=%v failed=%q", applying, failed)
	}
	o.domApply.pruneDone(ctx, o)
	if len(o.domApply.state) != 0 {
		t.Errorf("a done row stayed: %v", o.domApply.state)
	}
}

// A failure keeps its reason until every serving node applied a newer run.
func TestDomainFailureClearsAfterServingNodesApplyNewer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	l := newLanes(t)
	o := l.n.orch
	must(t, o.SyncProxy(ctx))
	l.applied(t, 0)
	d, err := o.AttachDomain(ctx, l.n.devT.ID, DomainSpec{Host: "shop.example.org"})
	must(t, err)
	o.WaitDomainApply()
	l.hold.Store(true)
	gen := o.sync.Runs()
	o.domApply.set(d.ID, applyState{why: "Update failed.", gen: gen, tile: l.n.devT.ID, fin: true})
	must(t, o.SyncProxy(ctx)) // the controller takes it at once, h4 is held
	if _, failed := o.DomainApply(ctx, d.ID); failed == "" {
		t.Fatal("the failure ended before the serving worker applied a newer run")
	}
	l.open()
	l.applied(t, gen)
	if applying, failed := o.DomainApply(ctx, d.ID); applying || failed != "" {
		t.Fatalf("after the worker applied: applying=%v failed=%q", applying, failed)
	}
}

// Moving the tile's ingress while its old node is stuck cannot leave the row
// applying: the row follows whoever serves it now.
func TestDomainApplyFollowsIngressPick(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	l := newLanes(t)
	o := l.n.orch
	l.hold.Store(true)
	d, err := o.AttachDomain(ctx, l.n.devT.ID, DomainSpec{Host: "shop.example.org"})
	must(t, err)
	o.WaitDomainApply()
	if applying, _ := o.DomainApply(ctx, d.ID); !applying {
		t.Fatal("expected applying while h4 is held")
	}
	must(t, l.n.st.IngressPicks.Set(ctx, ScopeTile, l.n.devT.ID, ""))
	must(t, o.SyncProxy(ctx))
	if applying, failed := o.DomainApply(ctx, d.ID); applying || failed != "" {
		t.Fatalf("served by the controller now: applying=%v failed=%q", applying, failed)
	}
}

// A node behind two minutes opens a problem naming it; a clean push clears it.
func TestProxyProblemOpensAtTwoMinutesAndClears(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	l := newLanes(t)
	o := l.n.orch
	l.fail.Store(true)
	must(t, o.SyncProxy(ctx))
	has := func() bool {
		ps, err := o.Problems(ctx)
		must(t, err)
		for _, p := range ps {
			if p.Key == "proxy.h4" {
				return true
			}
		}
		return false
	}
	o.proxyWatch(ctx, time.Now().Add(time.Minute))
	if has() {
		t.Fatal("problem opened before two minutes")
	}
	o.proxyWatch(ctx, time.Now().Add(3*time.Minute))
	if !has() {
		t.Fatal("no problem after three minutes behind")
	}
	if p := o.nodeProxy("h4"); p == nil || p.State != ProxyApplying {
		t.Fatalf("proxy view = %+v", p)
	}
	l.fail.Store(false)
	must(t, o.SyncProxy(ctx))
	l.applied(t, 0)
	o.proxyWatch(ctx, time.Now().Add(3*time.Minute))
	if has() {
		t.Fatal("problem stayed after a clean push")
	}
}

// A DNS failure is not ended by a proxy push landing; a push failure is.
func TestDomainDNSFailureSurvivesPush(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	l := newLanes(t)
	o := l.n.orch
	must(t, o.SyncProxy(ctx))
	l.applied(t, 0)
	d, err := o.AttachDomain(ctx, l.n.devT.ID, DomainSpec{Host: "shop.example.org"})
	must(t, err)
	o.WaitDomainApply()
	gen := o.sync.Runs()
	o.domApply.set(d.ID, applyState{why: "no public IP", gen: gen, tile: l.n.devT.ID, fin: true, dns: true})
	must(t, o.SyncProxy(ctx))
	l.applied(t, gen)
	if _, failed := o.DomainApply(ctx, d.ID); failed == "" {
		t.Fatal("a proxy push ended a DNS failure")
	}
	o.domApply.set(d.ID, applyState{why: "Update failed.", gen: gen, tile: l.n.devT.ID, fin: true})
	if _, failed := o.DomainApply(ctx, d.ID); failed != "" {
		t.Fatalf("a push failure stayed after the push landed: %q", failed)
	}
}

// A row the build stopped holding stays closed, "applying", until the serving
// worker has taken that config; the route problem ends with it. No screen says
// recovered while the worker still answers 503.
func TestHeldRowFreedStaysClosedUntilServingWorkerLands(t *testing.T) {
	t.Parallel()
	dns := &fwdDNS{}
	dns.set("auth.lan", "192.168.1.103")
	l := newLanes(t, withSetup(func(o *Orchestrator) { o.deploy.FwdLookup = dns.lookup }))
	o := l.n.orch
	ctx := domain.WithFwdLookup(context.Background(), dns.lookup)
	must(t, o.SyncProxy(ctx))
	l.applied(t, 0)
	d, err := o.AttachDomain(ctx, l.n.devT.ID, DomainSpec{Host: "mon.example.org", Extras: DomainExtras{ForwardAuth: &ForwardAuth{URL: "http://auth.lan:9091/verify"}}})
	must(t, err)
	o.WaitDomainApply()
	if n := o.HeldCount(l.n.devT.ID); n != 1 || !o.hasProblem(ctx, routeAlertKey(l.n.devT.ID)) {
		t.Fatalf("held %d, problem %v: want the row closed with its problem", n, o.hasProblem(ctx, routeAlertKey(l.n.devT.ID)))
	}
	l.hold.Store(true)
	gen := o.sync.Runs()
	must(t, o.DetachDomain(ctx, d.ID)) // the build holds nothing now, the worker is still on the old config
	o.WaitDomainApply()
	hs, err := o.HeldAddresses(ctx, l.n.devT)
	must(t, err)
	if len(hs) != 1 || !hs[0].Applying || hs[0].NeedsApproval || hs[0].Offer != "" {
		t.Fatalf("worker not landed: held = %+v, want the row closed and applying", hs)
	}
	o.settleFreed(ctx)
	if !o.hasProblem(ctx, routeAlertKey(l.n.devT.ID)) {
		t.Fatal("the problem ended before the worker applied")
	}
	l.open()
	l.applied(t, gen)
	if n := o.HeldCount(l.n.devT.ID); n != 0 {
		t.Fatalf("worker landed: %d held", n)
	}
	o.settleFreed(ctx)
	// The lane settles too: it may have taken the row and not ended the problem yet.
	for i := 0; o.hasProblem(ctx, routeAlertKey(l.n.devT.ID)); i++ {
		if i == 500 {
			t.Fatal("the problem stayed after the worker applied")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
