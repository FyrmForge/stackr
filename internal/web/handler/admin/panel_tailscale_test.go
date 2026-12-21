package admin_test

import (
	"github.com/FyrmForge/stackr/internal/web/webtest"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// panel_tailscale is not offered without a Tailscale install, and the
// catalogue still takes it (stkr admin setting panel_tailscale true).
func TestAdminPanelTailscaleHiddenUnbound(t *testing.T) {
	s := webtest.New(t)
	ctx := t.Context()
	root := s.Session(t, s.User(t, "root@x.test", true))
	if b := s.As(t, root, "GET", "/-/admin/domains", nil).Body.String(); strings.Contains(b, `name="panel_tailscale"`) {
		t.Error("panel_tailscale shown with no Tailscale install")
	}
	must(t, s.Store.Settings.Set(ctx, "tailscale.binding", `{"install_id":"i1","connector_id":"c1","state":"active"}`))
	if err := s.Orch.SetSetting(ctx, "panel_tailscale", "true"); err == nil {
		t.Fatal("a saved binding passed the panel preflight")
	}
	must(t, s.Store.Settings.Set(ctx, "panel_tailscale", "true"))
	must(t, s.Store.Settings.Delete(ctx, "tailscale.binding"))
	if v, _ := s.Orch.Setting(ctx, "panel_tailscale"); v != "true" {
		t.Errorf("panel_tailscale = %q", v)
	}
	if b := s.As(t, root, "GET", "/-/admin/domains", nil).Body.String(); !strings.Contains(b, `name="panel_tailscale"`) {
		t.Error("panel_tailscale hidden while on: it could not be turned off")
	}
}

// The one-off upgrade problem is dismissed through the same Dismiss as every
// other problem: admins only, the row stays hidden, the other problem stays.
func TestAdminDismissUpgradeProblem(t *testing.T) {
	s := webtest.New(t)
	ctx := t.Context()
	root := s.Session(t, s.User(t, "root@x.test", true))
	row := `{"severity":"warning","message":"Held sites opened.","since":"2026-12-01T00:00:00Z"}`
	must(t, s.Store.Settings.Set(ctx, "problem.upgrade.direct_open", row))
	must(t, s.Store.Settings.Set(ctx, "problem.mail.failed", strings.Replace(row, "Held sites opened.", "Mail failing.", 1)))
	if b := s.As(t, root, "GET", "/-/admin/overview", nil).Body.String(); strings.Count(b, ">Dismiss<") != 2 || !strings.Contains(b, "Held sites opened.") {
		t.Errorf("overview before: %s", b)
	}
	if rec := s.Do(t, "POST", "/-/admin/problems/dismiss", url.Values{"key": {"upgrade.direct_open"}}); rec.Code != http.StatusForbidden {
		t.Errorf("owner dismiss = %d, want 403", rec.Code)
	}
	rec := s.As(t, root, "POST", "/-/admin/problems/dismiss", url.Values{"key": {"upgrade.direct_open"}})
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "Held sites opened.") || !strings.Contains(rec.Body.String(), "Mail failing.") {
		t.Fatalf("dismiss = %d %s", rec.Code, rec.Body)
	}
}
