package service

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// ManualCutoversForTest stops the background passes: a test drives them.
func (o *Orchestrator) ManualCutoversForTest() {
	st := &o.domApply.cut
	st.mu.Lock()
	st.manual = true
	st.mu.Unlock()
}

// CutoverPassForTest is one pass; waiting says a cutover is left.
func (o *Orchestrator) CutoverPassForTest(ctx context.Context) (bool, error) {
	st := &o.domApply.cut
	st.run.Lock()
	defer st.run.Unlock()
	return o.cutoverPass(withCutoverPass(ctx))
}

// RestartCutoverForTest forgets the in memory part of the driver, as a panel restart does.
func (o *Orchestrator) RestartCutoverForTest() {
	st := &o.domApply.cut
	st.mu.Lock()
	st.base, st.pushed = nil, nil
	st.mu.Unlock()
}

// CutoverPauseOverForTest lets the next look of every wait push again.
func (o *Orchestrator) CutoverPauseOverForTest() {
	st := &o.domApply.cut
	st.mu.Lock()
	st.pushed = nil
	st.mu.Unlock()
}

// SetTSRunForTest is a status post of the connector of install id.
// It is a connector whose probe passed for every host (and the panel), against
// the plan as it stands, when the listener answers.
func (o *Orchestrator) SetTSRunForTest(id, phase string, listenerOK bool, dnsGen string) {
	ctx := context.Background()
	s := tsRun{Phase: phase, TailnetIP: "100.64.0.9", ListenerOK: listenerOK, DNSGen: dnsGen, Cleanup: "none", At: time.Now()}
	if listenerOK {
		s.Probed, s.ProbedAt = map[string]bool{}, s.At
		if ds, err := o.domains.List(ctx); err == nil {
			for _, d := range ds {
				s.Probed[canonHost(d.Host)] = true
			}
		}
		if h, _ := o.settings.Get(ctx, "panel_domain"); h != "" {
			s.Probed[canonHost(h)] = true
		}
	}
	o.ts.set(id, s)
	if p, err := o.ingressPlan(ctx); err == nil { // the probe moves the panel's flags: stamp the plan it ran against
		s.ProbedGen = p.Generation
		o.ts.set(id, s)
	}
}

// SetTSProbeForTest is a status post of install id with its own probe result.
func (o *Orchestrator) SetTSProbeForTest(id string, hosts []string, gen string, at time.Time) {
	s, _ := o.ts.get(id)
	s.Probed, s.ProbedGen, s.ProbedAt = map[string]bool{}, gen, at
	for _, h := range hosts {
		s.Probed[canonHost(h)] = true
	}
	o.ts.set(id, s)
}

func (o *Orchestrator) CutoverRowsForTest(ctx context.Context) ([]store.IngressCutover, error) {
	return o.cutovers.List(ctx)
}

func (o *Orchestrator) PrivateLiveForTest(ctx context.Context) (map[string]bool, error) {
	return o.livePrivate(ctx)
}

// WithProxyPushGateForTest makes the proxy push fail while gate is on.
func WithProxyPushGateForTest(gate *atomic.Bool) Option {
	return withSetup(func(o *Orchestrator) {
		next := o.sync.PushNode
		o.sync.PushNode = func(ctx context.Context, node string, cfg json.RawMessage) error {
			if gate.Load() {
				return errors.New("push refused")
			}
			return next(ctx, node, cfg)
		}
	})
}

func (o *Orchestrator) ReconcileDNSForTest(ctx context.Context) error {
	return o.reconcileDNS(ctx, nil)
}

func (o *Orchestrator) ConnectorAddressesForTest(ctx context.Context) (ConnectorInventory, error) {
	return o.connectorAddresses(ctx, nil)
}

// SetTSProbeFailedForTest is a status post of install id whose probe of host failed with why, against gen.
func (o *Orchestrator) SetTSProbeFailedForTest(id, host, gen, why string) {
	s, _ := o.ts.get(id)
	s.Probed, s.ProbedGen, s.ProbedAt = map[string]bool{}, gen, time.Now()
	s.ProbeFailed = map[string]string{canonHost(host): why}
	o.ts.set(id, s)
}

// SyncRunsForTest is how many proxy builds ran.
func (o *Orchestrator) SyncRunsForTest() uint64 { return o.sync.Runs() }

// SetCutoverPushedForTest says the wait of key (host/step) last pushed ago ago.
func (o *Orchestrator) SetCutoverPushedForTest(key string, ago time.Duration) {
	st := &o.domApply.cut
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.pushed == nil {
		st.pushed = map[string]time.Time{}
	}
	st.pushed[key] = time.Now().Add(-ago)
}
