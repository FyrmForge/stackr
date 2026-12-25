package service_test

import (
	"context"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service"
)

// An approved server file switches the node shell on in the approver's name,
// key included, and the row says it came from the file.
func TestServerFileSwitchesNodeShellAsTheApprover(t *testing.T) {
	ctx := context.Background()
	r := newFileRig(t)
	uid := r.env.User(t, "adm@x.test", true)
	p, err := r.env.Orch.KeyPrincipal(ctx, r.env.APIKey(t, uid, ""))
	if err != nil {
		t.Fatal(err)
	}
	key := p.KeyID
	pl, err := r.env.Orch.PlanServerFile(ctx, []byte("version: 1\nsettings:\n  node_shell: true\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.env.Orch.ApproveServerPlan(ctx, pl.ID, service.ApproveOpts{Confirm: true, ApproverID: uid, ApproverKeyID: key}); err != nil {
		t.Fatal(err)
	}
	r.applied(t, pl.ID)
	es, err := r.env.Orch.SecurityLog(ctx, service.SecurityFilter{Action: "node.shell_setting"})
	if err != nil {
		t.Fatal(err)
	}
	if len(es) != 1 || es[0].Detail != "on, server file" || es[0].ActorID != uid || es[0].KeyID != key {
		t.Errorf("rows = %+v, want on, server file by %s with key %s", es, uid, key)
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
