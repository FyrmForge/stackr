package service

import (
	"context"

	"github.com/FyrmForge/stackr/internal/service/internal/planfile"
)

type HostChange = hostChange
type HostRow = hostRow

func (o *Orchestrator) IngressPlanForTest(ctx context.Context) (HostPlan, error) {
	return o.ingressPlan(ctx)
}

func (o *Orchestrator) CheckHostConflictsForTest(ctx context.Context, c HostChange) error {
	return o.checkHostConflicts(ctx, c)
}

func (o *Orchestrator) PlanFlipsForTest(ctx context.Context, c HostChange) ([]IngressFlip, error) {
	return o.planFlips(ctx, c)
}

// HostWantForTest is the Want of host under c ("" when it is left out).
func (o *Orchestrator) HostWantForTest(ctx context.Context, c HostChange, host string) (string, error) {
	wants, _, err := o.hostWants(ctx, c)
	return wants[host].Want, err
}

// ForgetTSRunsForTest drops the connector statuses, as a restart does.
func (o *Orchestrator) ForgetTSRunsForTest() {
	o.ts.forgetAll()
}

func (r *tsRuntime) forgetAll() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.by = nil
}

// AfterGuardForTest sets f to run each time a guard lets a change through.
func (o *Orchestrator) AfterGuardForTest(f func()) { o.afterGuard.Store(&f) }

// AfterCompareForTest sets f to run after a file apply compared its plan.
func (o *Orchestrator) AfterCompareForTest(f func()) { o.afterCompare.Store(&f) }

// GuardTrustedForTest runs the guard for c as a step of an apply of plan p.
func (o *Orchestrator) GuardTrustedForTest(ctx context.Context, p planfile.Plan, c HostChange) error {
	_, err := o.guard(trustedApply(ctx, p), c, pinChange{}, "")
	return err
}

// SimulateRowsForTest is the picks of every stored row after the guard lays c
// over them, by row id.
func (o *Orchestrator) SimulateRowsForTest(ctx context.Context, c HostChange) (map[string]string, error) {
	ds, err := o.domains.List(ctx)
	if err != nil {
		return nil, err
	}
	out, err := o.simulateRows(ctx, ds, c, map[string]rowFacts{})
	if err != nil {
		return nil, err
	}
	picks := map[string]string{}
	for _, d := range out {
		picks[d.ID] = d.TileIngress
	}
	return picks, nil
}
