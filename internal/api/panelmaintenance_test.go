//go:build unix

package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/panelmaint"
)

func TestPrivatePanelMaintenanceKeepsNetworkClosed(t *testing.T) {
	w := newWorld(t)
	orch := w.env.Orch
	e := w.h.(*echo.Echo)
	e.Pre(orch.RegistryMiddleware(), orch.PanelIngressMiddleware())
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	if err := w.env.Store.Settings.Set(ctx, "panel_tailscale", "true"); err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp("", "stackr-pm-")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	ready := make(chan struct{})
	close(ready)
	srv, err := panelmaint.Listen(dir, ready, e)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Close() }()
	client := panelmaint.Client(panelmaint.SocketPath(dir), 30*time.Second)
	defer client.CloseIdleConnections()

	call := func(method, path, key, body string, want int) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, panelmaint.Origin+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		req.RemoteAddr = "127.0.0.1:49999"
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("network %s %s = %d", method, path, rec.Code)
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = res.Body.Close() })
		if res.StatusCode != want {
			t.Fatalf("local %s %s = %d, want %d", method, path, res.StatusCode, want)
		}
		return res
	}

	const backup = "/api/v1/admin/panel-backups"
	const rollout = "/api/v1/admin/upgrade/workers"
	call("GET", "/api/health", "", "", 200)
	call("POST", backup, "", "", 401)
	call("POST", backup, "invalid-key", "", 401)
	call("POST", backup, w.owner, "", 403)
	call("POST", backup, w.admin, `{"dest":"unknown-dest"}`, 400)
	call("POST", rollout, "", "", 401)
	id := w.env.JobWith(t, "worker-rollout", "running", "{}")
	res := call("POST", rollout, w.admin, "", 409)
	if want := "/api/v1/admin/jobs/" + id; res.Header.Get("Location") != want {
		t.Fatalf("rollout conflict location = %q, want %q", res.Header.Get("Location"), want)
	}
	call("GET", "/api/v1/admin/settings", w.admin, "", 404)
	call("GET", "/login", "", "", 404)

	res = call("POST", backup, w.admin, `{"dest":"local"}`, 202)
	var queued struct{ ID string }
	if err := json.NewDecoder(res.Body).Decode(&queued); err != nil || queued.ID == "" {
		t.Fatalf("backup job = %+v (%v)", queued, err)
	}
	res = call("GET", fmt.Sprintf("/api/v1/admin/jobs/%s/events", queued.ID), w.admin, "", 200)
	events, err := io.ReadAll(res.Body)
	if err != nil || !strings.Contains(string(events), "event: end") || !strings.Contains(string(events), `"state":"done"`) {
		t.Fatalf("backup did not finish: %s (%v)", events, err)
	}
}
