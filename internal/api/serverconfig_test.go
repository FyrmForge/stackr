package api_test

import (
	"encoding/json"
	"strings"
	"testing"
)

// The server file's routes are the admin's: a plan from a file, the list, the
// approve (which records who approved, so the apply can make them owner of
// the orgs it creates), the reject and the export.
func TestServerConfigAdminFlow(t *testing.T) {
	w := newWorld(t)
	const planFile = `{"file":"version: 1\nroutes: []\n"}`
	if code, _ := w.do(t, w.owner, "POST", "/admin/config/plan-file", planFile); code != 403 {
		t.Errorf("an org owner planning the server file = %d, want 403", code)
	}
	if code, out := w.do(t, w.admin, "POST", "/admin/config/plan-file", `{"file":"version: 9\n"}`); code != 400 {
		t.Errorf("a bad file = %d %s, want 400", code, out)
	}
	code, out := w.do(t, w.admin, "POST", "/admin/config/plan-file", planFile)
	var plan struct {
		ID, Source, Status string
	}
	if err := json.Unmarshal([]byte(out), &plan); code != 200 || err != nil || plan.Source != "local" || plan.Status != "clean" {
		t.Fatalf("plan-file = %d %s (%v); want a clean local plan", code, out, err)
	}
	code, out = w.do(t, w.admin, "GET", "/admin/config/plans", "")
	if code != 200 || !strings.Contains(out, plan.ID) || strings.Contains(out, `"file"`) {
		t.Errorf("plans = %d %s; want the plan and not its file bytes", code, out)
	}

	// a pending plan: approve records the approver on the job
	code, out = w.do(t, w.admin, "POST", "/admin/config/plan-file", `{"file":"version: 1\nroutes:\n  - host: a.example.com\n    mode: https\n    target: b.internal\n"}`)
	if code != 200 {
		t.Fatalf("plan-file = %d %s", code, out)
	}
	if err := json.Unmarshal([]byte(out), &plan); err != nil || plan.Status != "pending" {
		t.Fatalf("plan = %s (%v); want pending", out, err)
	}
	code, out = w.do(t, w.admin, "POST", "/admin/config/plans/"+plan.ID+"/approve", "")
	var job struct {
		Kind    string
		Payload json.RawMessage
	}
	if err := json.Unmarshal([]byte(out), &job); code != 202 || err != nil || job.Kind != "server-apply" {
		t.Fatalf("approve = %d %s (%v)", code, out, err)
	}
	var pl struct {
		PlanID     string `json:"plan_id"`
		ApproverID string `json:"approver_id"`
	}
	_, me := w.do(t, w.admin, "GET", "/me", "")
	if err := json.Unmarshal(job.Payload, &pl); err != nil || pl.PlanID != plan.ID ||
		pl.ApproverID == "" || !strings.Contains(me, pl.ApproverID) {
		t.Errorf("apply payload = %s; want the plan and the approving admin (%s)", job.Payload, me)
	}

	if code, out = w.do(t, w.admin, "POST", "/admin/config/plan-file", planFile); code != 200 {
		t.Fatalf("plan-file = %d %s", code, out)
	}
	if code, out := w.do(t, w.admin, "GET", "/admin/config/export", ""); code != 200 || !strings.Contains(out, "version: 1") {
		t.Errorf("export = %d %s", code, out)
	}
}

// A key that is no setting (internal bookkeeping included) is a 400 naming
// it, never a 500.
func TestSettingUnknownKey(t *testing.T) {
	w := newWorld(t)
	for _, m := range []struct{ method, body string }{{"GET", ""}, {"PUT", `{"value":"x"}`}} {
		code, out := w.do(t, w.admin, m.method, "/admin/settings/controller_logcap_version", m.body)
		if code != 400 || !strings.Contains(out, "unknown setting controller_logcap_version") {
			t.Errorf("%s controller_logcap_version = %d %s, want 400 unknown setting", m.method, code, out)
		}
	}
}

// The generic settings PUT does not write the server file's binding: bind
// checks the connector, this would not.
func TestSettingRefusesServerConfigKnobs(t *testing.T) {
	w := newWorld(t)
	if code, out := w.do(t, w.admin, "PUT", "/admin/settings/server_config_repo", `{"value":"acme/server"}`); code != 400 || !strings.Contains(out, "config-repo") {
		t.Errorf("PUT server_config_repo = %d %s, want 400 pointing at bind", code, out)
	}
	if code, out := w.do(t, w.admin, "PUT", "/admin/settings/cleanup_schedule", `{"value":"0 3 * * *"}`); code != 204 && code != 200 {
		t.Errorf("PUT cleanup_schedule = %d %s", code, out)
	}
}

// An admin key cannot switch the node shell on: the panel's password is the
// step-up, and a key has none. Switching it off is still allowed.
func TestSettingNodeShellOnNeedsThePanel(t *testing.T) {
	w := newWorld(t)
	code, out := w.do(t, w.admin, "PUT", "/admin/settings/node_shell", `{"value":"true"}`)
	if code < 400 || !strings.Contains(out, "Do it in the panel") {
		t.Errorf("PUT node_shell true with a key = %d %s, want a refusal to use the panel", code, out)
	}
	if code, out := w.do(t, w.admin, "PUT", "/admin/settings/node_shell", `{"value":"false"}`); code != 204 && code != 200 {
		t.Errorf("PUT node_shell false with a key = %d %s", code, out)
	}
}

// A server file cannot switch the node shell on, even when an admin key plans
// and approves it: the plan is blocked, the approve refuses it, and the switch
// stays off.
func TestServerFileNodeShellOnRefusedThroughAPI(t *testing.T) {
	w := newWorld(t)
	code, out := w.do(t, w.admin, "POST", "/admin/config/plan-file", `{"file":"version: 1\nsettings:\n  node_shell: true\n"}`)
	var plan struct{ ID string }
	if err := json.Unmarshal([]byte(out), &plan); code != 200 || err != nil || plan.ID == "" {
		t.Fatalf("plan-file = %d %s (%v)", code, out, err)
	}
	code, out = w.do(t, w.admin, "POST", "/admin/config/plans/"+plan.ID+"/approve", "")
	if code < 400 || !strings.Contains(out, "A server file cannot switch node shells on. Do it in the panel.") {
		t.Errorf("approve = %d %s, want the node shell refusal", code, out)
	}
	if _, out := w.do(t, w.admin, "GET", "/admin/settings/node_shell", ""); !strings.Contains(out, `"false"`) {
		t.Errorf("node_shell = %s, want false", out)
	}
}
