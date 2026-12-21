package service

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
)

func TestPanelIngressRejectsDirectPublicIPAndStaleProxy(t *testing.T) {
	w := newTSWorld(t)
	must(t, w.orch.store.Settings.Set(t.Context(), "panel_tailscale", "true"))
	e := echo.New()
	e.Pre(w.orch.PanelIngressMiddleware())
	e.GET("/login", func(c *echo.Context) error {
		if c.Request().Header.Get(domain.PanelIngressHeader) != "" {
			t.Error("ingress token reached a panel handler")
		}
		return c.NoContent(http.StatusNoContent)
	})
	ask := func(host, token string) int {
		req := httptest.NewRequest("GET", "http://203.0.113.4/login", nil)
		req.Host = host
		if token != "" {
			req.Header.Set(domain.PanelIngressHeader, token)
		}
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec.Code
	}
	for _, host := range []string{"203.0.113.4", "panel.example.com", "panel.example.com."} {
		for _, token := range []string{"", "stale-or-injected-token"} {
			if code := ask(host, token); code != http.StatusNotFound {
				t.Errorf("%s returned %d to a public request", host, code)
			}
		}
	}
	token := w.orch.panelIngressToken
	if code := ask("panel.example.com", token); code != http.StatusNoContent {
		t.Errorf("private proxy returned %d", code)
	}
	must(t, w.orch.store.Settings.Set(t.Context(), "panel_tailscale", "false"))
	if code := ask("panel.example.com", token); code != http.StatusNotFound {
		t.Errorf("stale private proxy returned %d after selecting public access", code)
	}
	if code := ask("panel.example.com", ""); code != http.StatusNoContent {
		t.Errorf("public proxy returned %d after selecting public access", code)
	}
}
