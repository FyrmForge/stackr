package docker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
)

// logDaemon answers every log read with what write frames, and keeps the tail
// it was asked for.
func logDaemon(t *testing.T, tail *string, write func(out, errw http.ResponseWriter)) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/logs") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		*tail = r.URL.Query().Get("tail")
		write(w, w)
	}))
	t.Cleanup(srv.Close)
	c, err := client.NewClientWithOpts(client.WithHost("tcp://"+srv.Listener.Addr().String()), client.WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatal(err)
	}
	return &Client{cli: c}
}

// A line past the limit is cut, and both streams go on after it.
func TestStreamLogsLongLine(t *testing.T) {
	var tail string
	d := logDaemon(t, &tail, func(out, errw http.ResponseWriter) {
		o, e := stdcopy.NewStdWriter(out, stdcopy.Stdout), stdcopy.NewStdWriter(errw, stdcopy.Stderr)
		_, _ = o.Write([]byte(strings.Repeat("a", 2<<20) + "\n"))
		_, _ = e.Write([]byte("warn\r\n\n"))
		_, _ = o.Write([]byte("after\nno newline"))
	})
	lines, stop, err := d.StreamLogs(context.Background(), "c1", 10)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	var out, errs []string
	deadline := time.After(10 * time.Second)
	for {
		select {
		case l, ok := <-lines:
			if !ok {
				if len(out) != 3 || len(out[0]) != len("O ")+1<<20 || !slices.Equal(out[1:], []string{"O after", "O no newline"}) {
					t.Errorf("stdout: %d lines, last %.40q", len(out), out[max(0, len(out)-1):])
				}
				if !slices.Equal(errs, []string{"E warn", "E "}) {
					t.Errorf("stderr %q", errs)
				}
				return
			}
			if strings.HasPrefix(l, "E ") {
				errs = append(errs, l)
			} else {
				out = append(out, l)
			}
		case <-deadline:
			t.Fatalf("the streams froze after %d and %d lines", len(out), len(errs))
		}
	}
}

// A resume keeps its tail, so a viewer's old time cannot replay a whole log;
// a negative tail takes everything from the time.
func TestStreamLogsTailWithSince(t *testing.T) {
	var tail string
	d := logDaemon(t, &tail, func(http.ResponseWriter, http.ResponseWriter) {})
	since := WithLogsSince(context.Background(), time.Unix(1, 0))
	for n, want := range map[int]string{5000: "5000", 0: "0", -1: "all"} {
		lines, stop, err := d.StreamLogs(since, "c1", n)
		if err != nil {
			t.Fatal(err)
		}
		for range lines {
		}
		stop()
		if tail != want {
			t.Errorf("tail %d asked the daemon %q, want %q", n, tail, want)
		}
	}
}
