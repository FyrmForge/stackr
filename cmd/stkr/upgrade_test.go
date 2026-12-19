package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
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

const testRolloutID = "e241425b-2538-444b-9010-318cf6d29018"

func TestUpgradeWorkersFollowsUntilCompletionOrDurablePause(t *testing.T) {
	for _, tc := range []struct {
		name, wait string
		existing   bool
	}{
		{name: "completed"},
		{name: "pause before log bytes", wait: "The target restore could not be verified"},
		{name: "attach to existing rollout", wait: "Environment move in progress", existing: true},
		{name: "original rollout finished before follow", existing: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			jobPath := "/api/v1/admin/jobs/" + testRolloutID
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "POST /api/v1/admin/upgrade/workers":
					if tc.existing {
						w.Header().Set("Location", jobPath)
						w.WriteHeader(http.StatusConflict)
						_, _ = fmt.Fprint(w, `{"error":"rollout conflict","code":"conflict"}`)
					} else {
						_, _ = fmt.Fprintf(w, `{"id":%q,"state":"queued"}`, testRolloutID)
					}
				case "GET /api/v1/admin/jobs":
					// A replacement is already active. The earlier rollout's
					// identity comes from the 409 and must never be rediscovered.
					t.Error("CLI listed jobs instead of following the conflict's Location")
					_, _ = fmt.Fprint(w, `[{"id":"59e81c87-969d-4eac-940b-8dd80491d8dd","kind":"worker-rollout","state":"queued"}]`)
				case "GET " + jobPath + "/events":
					w.Header().Set("Content-Type", "text/event-stream")
					if tc.wait != "" {
						_, _ = fmt.Fprintf(w, "id: 0\nevent: update\ndata: {\"job\":{\"id\":%q,\"state\":\"queued\"}}\n\n", testRolloutID)
						_, _ = fmt.Fprintf(w, "id: 0\nevent: update\ndata: {\"job\":{\"id\":%q,\"state\":\"queued\",\"waits\":%q}}\n\n", testRolloutID, tc.wait)
						w.(http.Flusher).Flush()
						<-r.Context().Done()
					} else {
						_, _ = fmt.Fprintf(w, "event: end\ndata: {\"job\":{\"id\":%q,\"state\":\"done\"}}\n\n", testRolloutID)
					}
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			useServer(t, srv.URL)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			var out, errw bytes.Buffer
			code := run(ctx, []string{"admin", "upgrade-workers"}, strings.NewReader(""), &out, &errw, false)
			if tc.wait == "" {
				if code != 0 || !strings.Contains(out.String(), "worker upgrade: done") {
					t.Fatalf("code %d out %q err %q", code, &out, &errw)
				}
				return
			}
			errText := errw.String()
			if code == 0 || strings.Contains(out.String(), "done") || !strings.Contains(errText, tc.wait) ||
				!strings.Contains(errText, "stkr job get --admin "+testRolloutID) ||
				!strings.Contains(errText, "stkr job cancel --admin "+testRolloutID) {
				t.Fatalf("code %d out %q err %q", code, &out, &errw)
			}
		})
	}
}

func TestUpgradeWorkersRejectsUnsafeConflictReferences(t *testing.T) {
	local := "/api/v1/admin/jobs/" + testRolloutID
	for _, tc := range []struct {
		name, location string
		noWait         bool
	}{
		{name: "ordinary conflict"},
		{name: "absolute URL", location: "https://elsewhere.invalid" + local},
		{name: "protocol relative", location: "//elsewhere.invalid" + local},
		{name: "additional path segment", location: local + "/events"},
		{name: "escaped slash", location: local + "%2Fevents"},
		{name: "query", location: local + "?x=1"},
		{name: "wrong path", location: "/api/v1/orgs/acme/jobs/" + testRolloutID},
		{name: "invalid UUID", location: "/api/v1/admin/jobs/just-a-slug"},
		{name: "no wait keeps conflict", location: local, noWait: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/api/v1/admin/upgrade/workers" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Location", tc.location)
				w.WriteHeader(http.StatusConflict)
				_, _ = fmt.Fprint(w, `{"error":"rollout conflict","code":"conflict"}`)
			}))
			defer srv.Close()
			useServer(t, srv.URL)
			args := []string{"admin", "upgrade-workers"}
			if tc.noWait {
				args = append(args, "--no-wait")
			}
			code, out, errw := cli(t, args...)
			if code == 0 || out != "" || !strings.Contains(errw, "rollout conflict") {
				t.Fatalf("code %d out %q err %q", code, out, errw)
			}
		})
	}
}

func TestUpgradeWorkersNoWaitPrintsQueuedJob(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/admin/upgrade/workers" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		_, _ = fmt.Fprint(w, `{"id":"rollout-id","kind":"worker-rollout","state":"queued"}`)
	}))
	defer srv.Close()
	useServer(t, srv.URL)
	code, out, errw := cli(t, "admin", "upgrade-workers", "--no-wait")
	if code != 0 || !strings.Contains(out, "rollout-id") || !strings.Contains(out, "queued") {
		t.Fatalf("code %d out %q err %q", code, out, errw)
	}
}
