package admin_test

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/web/webtest"
)

// Turning the node shell on from the Nodes form asks for the admin's password
// in a dialog. Nothing is stored until the password is right.
func TestNodeShellSwitchAsksPassword(t *testing.T) {
	s := webtest.New(t)
	_, session := shellAdminUser(t, s)
	stored := func() string {
		t.Helper()
		ss, err := s.Orch.ServerSettings(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range ss {
			if x.Key == "node_shell" {
				return x.Value
			}
		}
		t.Fatal("no node_shell setting")
		return ""
	}
	rows := func(action string) int {
		t.Helper()
		es, err := s.Orch.SecurityLog(t.Context(), service.SecurityFilter{Action: action})
		if err != nil {
			t.Fatal(err)
		}
		return len(es)
	}
	const dialog = `<confirm-dialog open>`

	// apply with no password: the dialog opens with no error, the switch shows off
	rec := s.As(t, session, "POST", "/-/admin/settings/nodes", url.Values{"node_shell": {"true"}})
	body := rec.Body.String()
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(body, dialog) ||
		!strings.Contains(body, "Turn on node shells?") || !strings.Contains(body, `hx-swap-oob="true"`) ||
		strings.Contains(body, "error-node-shell-switch-password") {
		t.Fatalf("first ask = %d, want the open dialog with no error\n%s", rec.Code, body)
	}
	if v := stored(); v != "false" {
		t.Fatalf("node_shell = %q after the first ask, want false", v)
	}

	// a wrong password: the refusal shows under the field, nothing is stored
	rec = s.As(t, session, "POST", "/-/admin/settings/nodes?node_shell=true", url.Values{"password": {"nope"}})
	body = rec.Body.String()
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(body, "the password is wrong") ||
		!strings.Contains(body, "error-node-shell-switch-password") {
		t.Fatalf("wrong password = %d, want the refusal under the field\n%s", rec.Code, body)
	}
	if v := stored(); v != "false" || rows("password.refused") != 1 {
		t.Fatalf("after a wrong password node_shell = %q, password rows = %d; want false and one row", v, rows("password.refused"))
	}

	// the right password: stored on, one row, the dialog is gone
	rec = s.As(t, session, "POST", "/-/admin/settings/nodes?node_shell=true", url.Values{"password": {shellPW}})
	body = rec.Body.String()
	if rec.Code != http.StatusOK || strings.Contains(body, dialog) || !strings.Contains(body, `id="node-shell-ask" hx-swap-oob="true"></div>`) {
		t.Fatalf("right password = %d, want the form and an empty ask slot\n%s", rec.Code, body)
	}
	if v := stored(); v != "true" {
		t.Errorf("node_shell = %q, want true", v)
	}
	es, err := s.Orch.SecurityLog(t.Context(), service.SecurityFilter{Action: "node.shell_setting"})
	if err != nil {
		t.Fatal(err)
	}
	if len(es) != 1 || es[0].Detail != "on, panel" {
		t.Errorf("setting rows = %+v, want one on, panel", es)
	}
}

// Cancel must not drop the answer of a request already sent: the dialog stays
// abortless, so a save that lands after Cancel still shows its result.
func TestNodeShellAskHasNoAbort(t *testing.T) {
	s := webtest.New(t)
	_, session := shellAdminUser(t, s)
	rec := s.As(t, session, "POST", "/-/admin/settings/nodes", url.Values{"node_shell": {"true"}})
	body := rec.Body.String()
	if !strings.Contains(body, `<confirm-dialog open>`) || strings.Contains(body, "data-abort") {
		t.Fatalf("ask = %d, want an open dialog with no data-abort\n%s", rec.Code, body)
	}
}

// A save answers the node rows too, on and off, so the Shell buttons follow the switch.
func TestNodeShellSaveAnswerBringsRows(t *testing.T) {
	s := webtest.New(t)
	_, session := shellAdminUser(t, s)
	rec := s.As(t, session, "POST", "/-/admin/settings/nodes?node_shell=true", url.Values{"password": {shellPW}, "node_shell": {"true"}})
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, `id="node-rows"`) || !strings.Contains(body, `hx-swap-oob="true"`) || !strings.Contains(body, `aria-label="Shell on `) {
		t.Fatalf("turn on = %d, want the rows out of band with Shell buttons\n%s", rec.Code, body)
	}
	rec = s.As(t, session, "POST", "/-/admin/settings/nodes", url.Values{"node_shell": {"false"}})
	body = rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, `id="node-rows"`) || strings.Contains(body, `aria-label="Shell on `) {
		t.Fatalf("turn off = %d, want the rows out of band with no Shell buttons\n%s", rec.Code, body)
	}
}
