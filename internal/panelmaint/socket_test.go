//go:build unix

package panelmaint

import (
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMaintenanceHealthAndStaleSocket(t *testing.T) {
	dir, err := os.MkdirTemp("", "stackr-pm-")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	path := SocketPath(dir)
	if err := os.Mkdir(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	// A crashed controller can leave this socket behind.
	stale, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	stale.SetUnlinkOnClose(false)
	if err := stale.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}

	legacy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != healthPath || r.Header.Get("Authorization") != "" {
			t.Errorf("legacy health requested %s", r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer legacy.Close()
	address := strings.TrimPrefix(legacy.URL, "http://")
	if !Healthy(t.Context(), dir, address) {
		t.Fatal("old public panel failed health fallback")
	}

	ready := make(chan struct{})
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !Local(r.Context()) {
			t.Error("missing local listener marker")
		}
		if r.URL.Query().Has("redirect") {
			http.Redirect(w, r, legacy.URL+healthPath, http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	srv, err := Listen(dir, ready, api)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Close() }()
	if other, err := Listen(dir, ready, api); err == nil {
		_ = other.Close()
		t.Fatal("second listener replaced the active socket")
	}
	if Healthy(t.Context(), dir, address) {
		t.Fatal("health fell back to TCP while the new listener was starting")
	}
	close(ready)
	if !Healthy(t.Context(), dir, "127.0.0.1:1") {
		t.Fatal("ready local health failed with inaccessible TCP")
	}
	client := Client(path, time.Second)
	defer client.CloseIdleConnections()
	for _, tc := range []struct {
		path string
		want int
	}{
		{healthPath + "?redirect", 302},
		{"/api/v1/admin/jobs/not-a-job/events", 404},
		{"/api/v1/admin/jobs/00000000-0000-0000-0000-000000000000/../events", 404},
		{"/api/%68ealth", 404},
	} {
		res, err := client.Get(Origin + tc.path)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != tc.want {
			t.Errorf("%s = %d, want %d", tc.path, res.StatusCode, tc.want)
		}
	}
	if err := os.Chmod(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if Healthy(t.Context(), dir, address) {
		t.Fatal("insecure socket directory used or fell back to TCP")
	}
}

func TestMaintenanceRefusesSymlinkAndNonSocket(t *testing.T) {
	ready := make(chan struct{})
	api := http.NotFoundHandler()
	for _, link := range []bool{false, true} {
		dir, err := os.MkdirTemp("", "stackr-pm-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		path := SocketPath(dir)
		if link {
			err = os.Symlink(t.TempDir(), filepath.Dir(path))
		} else {
			err = os.Mkdir(filepath.Dir(path), 0700)
			if err == nil {
				err = os.WriteFile(path, []byte("preserve"), 0600)
			}
		}
		if err != nil {
			t.Fatal(err)
		}
		if srv, err := Listen(dir, ready, api); err == nil {
			_ = srv.Close()
			t.Fatalf("listener accepted unsafe path %s", path)
		}
		if !link {
			if got, err := os.ReadFile(path); err != nil || string(got) != "preserve" {
				t.Fatalf("unexpected replacement of %s: %q, %v", path, got, err)
			}
		}
	}
}
