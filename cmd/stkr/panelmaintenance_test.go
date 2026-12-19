//go:build unix

package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/panelmaint"
)

func TestInstallerCLIFollowsMaintenanceJobsOverSocket(t *testing.T) {
	network := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("installer credentials reached TCP endpoint %s", r.URL.Path)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer network.Close()
	useServer(t, network.URL)
	t.Setenv("STACKR_SERVER", network.URL)

	const id = "3667db6c-d814-4d21-beba-684b9a9e7d74"
	dir, err := os.MkdirTemp("", "stackr-pm-")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	ready := make(chan struct{})
	close(ready)
	server, err := panelmaint.Listen(dir, ready, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer k" {
			t.Errorf("missing CLI profile key")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "POST /api/v1/admin/panel-backups":
			_, _ = fmt.Fprintf(w, `{"id":%q}`, id)
		case "POST /api/v1/admin/upgrade/workers":
			w.Header().Set("Location", "/api/v1/admin/jobs/"+id)
			w.WriteHeader(http.StatusConflict)
		case "GET /api/v1/admin/jobs/" + id + "/events":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprintf(w, "event: end\ndata: {\"job\":{\"id\":%q,\"state\":\"done\"}}\n\n", id)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = server.Close() }()
	t.Setenv(panelmaint.SocketEnv, panelmaint.SocketPath(dir))
	for _, args := range [][]string{{"admin", "panel-backup", "--dest", "local"}, {"admin", "upgrade-workers"}} {
		if code, out, stderr := cli(t, args...); code != 0 || !strings.Contains(out, ": done") {
			t.Fatalf("%v exit %d stdout %q stderr %q", args, code, out, stderr)
		}
	}
	if code, _, stderr := cli(t, "admin", "version"); code == 0 || !strings.Contains(stderr, "maintenance socket supports only") {
		t.Fatalf("other command exit %d stderr %q", code, stderr)
	}
}
