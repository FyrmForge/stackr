package service

import "context"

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
