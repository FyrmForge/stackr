package service_test

import (
	"context"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service"
)

// A server file cannot switch the node shell on, whoever approves it: the plan
// is blocked at the plan, so the approve refuses it and the switch stays off.
func TestServerFileCannotSwitchNodeShellOn(t *testing.T) {
	ctx := context.Background()
	r := newFileRig(t)
	uid := r.env.User(t, "adm@x.test", true)
	p, err := r.env.Orch.KeyPrincipal(ctx, r.env.APIKey(t, uid, ""))
	if err != nil {
		t.Fatal(err)
	}
	pl, err := r.env.Orch.PlanServerFile(ctx, []byte("version: 1\nsettings:\n  node_shell: true\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.env.Orch.ApproveServerPlan(ctx, pl.ID, service.ApproveOpts{Confirm: true, ApproverID: uid, ApproverKeyID: p.KeyID}); err == nil ||
		!strings.Contains(err.Error(), "A server file cannot switch node shells on. Do it in the panel.") {
		t.Fatalf("approve = %v, want the node shell refusal", err)
	}
	if v, _, _ := r.env.Store.Settings.Get(ctx, "node_shell"); v == "true" {
		t.Errorf("node_shell = %q after a refused file, want off", v)
	}
}

// A file may switch the node shell off, and a file that says true while it is
// on plans no change to it.
func TestServerFileSwitchesNodeShellOff(t *testing.T) {
	ctx := context.Background()
	r := newFileRig(t)
	if err := r.env.Store.Settings.Set(ctx, "node_shell", "true"); err != nil {
		t.Fatal(err)
	}
	keep, err := r.env.Orch.PlanServerFile(ctx, []byte("version: 1\nsettings:\n  node_shell: true\n"))
	if err != nil {
		t.Fatal(err)
	}
	if keep.Status == "error" || strings.Contains(keep.Plan, "node_shell") {
		t.Errorf("true while on: status %s, plan %s; want no change", keep.Status, keep.Plan)
	}
	pl, err := r.env.Orch.PlanServerFile(ctx, []byte("version: 1\nsettings:\n  node_shell: false\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.env.Orch.ApproveServerPlan(ctx, pl.ID, service.ApproveOpts{Confirm: true}); err != nil {
		t.Fatal(err)
	}
	r.applied(t, pl.ID)
	if v, _, _ := r.env.Store.Settings.Get(ctx, "node_shell"); v != "false" {
		t.Errorf("node_shell = %q, want false", v)
	}
}

// A server file value the switch would read as off is refused at the plan.
func TestServerFileNodeShellTakesTrueOrFalseOnly(t *testing.T) {
	r := newFileRig(t)
	for _, v := range []string{`"TRUE"`, `1`, `"t"`} {
		pl, err := r.env.Orch.PlanServerFile(context.Background(), []byte("version: 1\nsettings:\n  node_shell: "+v+"\n"))
		if err == nil && pl.Status != "error" {
			t.Errorf("node_shell: %s planned: %s %s", v, pl.Status, pl.Plan)
		}
	}
}

// A null value resets the switch, and the same file then has nothing to change.
func TestServerFileNodeShellNullConverges(t *testing.T) {
	ctx := context.Background()
	r := newFileRig(t)
	if err := r.env.Store.Settings.Set(ctx, "node_shell", "true"); err != nil {
		t.Fatal(err)
	}
	file := []byte("version: 1\nsettings:\n  node_shell:\n")
	pl, err := r.env.Orch.PlanServerFile(ctx, file)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.env.Orch.ApproveServerPlan(ctx, pl.ID, service.ApproveOpts{Confirm: true}); err != nil {
		t.Fatal(err)
	}
	r.applied(t, pl.ID)
	again, err := r.env.Orch.PlanServerFile(ctx, file)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(again.Plan, "node_shell") {
		t.Errorf("the file never converges: %s %s", again.Status, again.Plan)
	}
}
