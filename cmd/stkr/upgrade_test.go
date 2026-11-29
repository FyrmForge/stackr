package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// admin upgrade returns only once /admin/version reports the new tag; the
// panel is down for a moment while it restarts.
func TestUpgradeWaitsForVersion(t *testing.T) {
	versionPoll, versionPollCap = time.Millisecond, 5*time.Second
	var polls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/events"):
			_, _ = w.Write([]byte("event: end\ndata: {\"job\":{\"id\":\"j1\",\"state\":\"done\"},\"log\":\"\"}\n\n"))
		case strings.HasSuffix(r.URL.Path, "/admin/upgrade"):
			_, _ = w.Write([]byte(`{"id":"j1","state":"done"}`))
		case strings.HasSuffix(r.URL.Path, "/admin/version"):
			switch polls.Add(1) {
			case 1:
				http.Error(w, "restarting", http.StatusBadGateway)
			case 2:
				_, _ = w.Write([]byte(`{"version":"v1.0.0"}`))
			default:
				_, _ = w.Write([]byte(`{"version":"v1.1.0"}`))
			}
		default:
			_, _ = w.Write([]byte(`{"id":"j1","state":"done"}`))
		}
	}))
	t.Cleanup(srv.Close)
	useServer(t, srv.URL)
	code, out, e := cli(t, "admin", "upgrade", "--tag", "v1.1.0", "-y")
	if code != 0 || polls.Load() != 3 || !strings.Contains(out, "stackr is now v1.1.0") {
		t.Errorf("code %d polls %d out %q err %q", code, polls.Load(), out, e)
	}
	polls.Store(0)
	if code, _, e := cli(t, "admin", "upgrade", "--tag", "v1.1.0", "-y", "--no-wait"); code != 0 || polls.Load() != 0 {
		t.Errorf("--no-wait: code %d polls %d %s", code, polls.Load(), e)
	}
}

// A cancelled context ends the version wait at once.
func TestAwaitVersionCancelled(t *testing.T) {
	versionPoll, versionPollCap = time.Hour, time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	a := &app{ctx: ctx}
	if err := a.awaitVersion("v1"); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
}
