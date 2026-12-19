package service_test

import (
	"context"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/flow/promote"
)

// A panel restart (no probe status yet) keeps the last split DNS decision.
func TestPanelSplitSurvivesRestart(t *testing.T) {
	t.Parallel()
	r := newTSRig(t)
	ctx := context.Background()
	must(t, r.env.Orch.SetSetting(ctx, "panel_domain", "panel.acme.dev"))
	must(t, r.env.Store.Settings.Set(ctx, "panel_tailscale", "true"))
	r.env.Orch.SetTSRunForTest(r.install, "joined", true, "")
	p, err := r.env.Orch.IngressPlanForTest(ctx)
	must(t, err)
	if p.Panel == nil || !p.Panel.SplitDNS {
		t.Fatalf("panel once probed = %+v", p.Panel)
	}
	r.env.Orch.ForgetTSRunsForTest()
	p, err = r.env.Orch.IngressPlanForTest(ctx)
	must(t, err)
	if p.Panel == nil || !p.Panel.SplitDNS {
		t.Fatalf("panel after a restart = %+v", p.Panel)
	}
}

// A stack file that clears a shared host's pick is refused by the plan check,
// not only at apply: the stored pick no longer quiets it.
func TestCheckHostRowSeesClearedPick(t *testing.T) {
	t.Parallel()
	r := newPlanRig(t)
	ctx := context.Background()
	d := r.env.Domain(t, r.dev.ID, "own.acme.dev")
	r.twin(t, r.prod.ID, "own.acme.dev")
	row, _ := r.env.Store.Domains.Get(ctx, d)
	row.TileIngress = "direct"
	must(t, r.env.Store.Domains.Update(ctx, row))
	r.tierDefault(t, "dev", "proxy")
	r.tierDefault(t, "prod", "")
	if err := r.env.Orch.CheckHostRow(ctx, r.org, "own.acme.dev", "", "dev", false); err != nil {
		t.Errorf("pick still stored: %v", err)
	}
	if err := r.env.Orch.CheckHostRow(ctx, r.org, "own.acme.dev", promote.ClearsPick, "dev", false); err == nil {
		t.Error("cleared pick over disagreeing tiers passed")
	}
}
