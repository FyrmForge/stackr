package canvas

import (
	"context"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service"
)

func TestMoveLineSaysEverythingNotApps(t *testing.T) {
	l := moveLine(service.PlanMove{Path: "shop/prod", From: "default", To: "eu-prod", Tiles: 3, Downtime: "about 20 s"})
	if l != "shop/prod moves from default to eu-prod. Everything in it stops for about 20 s." || strings.Contains(l, "apps") {
		t.Errorf("line = %q", l)
	}
	if l := moveLine(service.PlanMove{Path: "shop/prod", From: "a", To: "b", Downtime: "about 5 s"}); strings.Contains(l, "stops") {
		t.Errorf("an env with no tiles stops nothing: %q", l)
	}
}

// A group move that half finished says which env did not move and which
// already did; a cut-off promote says the env moved; a resumed move keeps the
// button off.
func TestRunViewFailedStates(t *testing.T) {
	h := &handler{}
	e := service.Environment{Name: "dev"}
	envs := []service.PromoteMoveEnv{
		{Path: "shop/dev", Target: "eu-prod", State: "done"},
		{Path: "shop/prod", Target: "eu-prod", State: "failed", Reason: "The disk is full.", Still: "default"},
	}
	r := h.runView(context.Background(), &service.PromoteMoveStatus{State: service.PromoteFailed, Failed: "shop/prod", Number: 7, Envs: envs}, e, "r", "/a/b/c", nil)
	want := "shop/prod did not move to eu-prod, so nothing was promoted. The disk is full. It still runs on default. shop/dev already moved and runs on eu-prod."
	if r.Failed != want || r.Held {
		t.Errorf("failed = %q held %v", r.Failed, r.Held)
	}
	cut := []service.PromoteMoveEnv{{Path: "shop/dev", Target: "eu-prod", State: "done"}}
	r = h.runView(context.Background(), &service.PromoteMoveStatus{State: service.PromoteFailed, MovesStopped: true, Number: 7, Envs: cut}, e, "r", "/a/b/c", nil)
	if !strings.Contains(r.Failed, "was not promoted") || !strings.Contains(r.Failed, "shop/dev already moved and runs on eu-prod.") || r.Held {
		t.Errorf("cut off = %q", r.Failed)
	}
	live := []service.PromoteMoveEnv{{Path: "shop/dev", Target: "eu-prod", State: "moving", Step: 2, Steps: 5}}
	r = h.runView(context.Background(), &service.PromoteMoveStatus{State: service.PromoteFailed, MovesStopped: true, Number: 7, Envs: live}, e, "r", "/a/b/c", nil)
	if !r.Held || !strings.Contains(r.Failed, "still moving to eu-prod") {
		t.Errorf("resumed = %q held %v", r.Failed, r.Held)
	}
}
