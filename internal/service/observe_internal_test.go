package service

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/metrics"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// With history on, writes reach both stores, a read past 24 h or from
// before memory began (a restarted panel) goes to VictoriaMetrics and falls
// back to memory when it fails, and the longest
// read is the retention. observe.disk fires once per crossing of twice the
// free-space floor.
func TestObserveRouting(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	var writes atomic.Int32
	var fail atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		switch {
		case fail.Load():
			http.Error(w, "down", http.StatusServiceUnavailable)
		case r.URL.Path == "/api/v1/import":
			writes.Add(1)
		default:
			_, _ = io.WriteString(w, `{"data":{"result":[{"metric":{"__name__":"stackr_cpu_pct"},"values":[[1792579060,"7"]]}]}}`)
		}
	}))
	defer srv.Close()
	o := newWorld(t, withSetup(func(o *Orchestrator) {
		o.observe.vmOnce.Do(func() {})
		o.observe.vm = &metrics.Victoria{URL: srv.URL}
	})).orch
	if err := o.SetSettings(ctx, map[string]string{"observe_enabled": "true", "observe_metrics_retention": "7", "observe_min_free": "5"}); err != nil {
		t.Fatal(err)
	}
	if !o.ObserveOn() || o.metricsKeep(ctx) != 7*24*time.Hour {
		t.Fatalf("on %v keep %v", o.ObserveOn(), o.metricsKeep(ctx))
	}
	now := time.Now()
	if err := o.metricsStore().Write(ctx, []metrics.Point{{Key: "node:n1", Name: "cpu_pct", T: now, V: 3}}); err != nil {
		t.Fatal(err)
	}
	if writes.Load() != 1 {
		t.Errorf("victoria writes %d", writes.Load())
	}
	read := func(r time.Duration) float64 {
		s, err := o.metricsStore().Query(ctx, "node:n1", now.Add(-r), now.Add(time.Second), r)
		if err != nil || len(s["cpu_pct"]) != 1 {
			t.Fatalf("read %v: %v %v", r, s, err)
		}
		return s["cpu_pct"][0].V
	}
	if v := read(time.Hour); v != 7 {
		t.Errorf("1h read on a panel up for seconds from %v, want victoria", v)
	}
	o.observe.memFrom.Store(now.Add(-2 * time.Hour).UnixNano())
	if v := read(time.Hour); v != 3 {
		t.Errorf("1h read on a panel up for 2h from %v, want memory", v)
	}
	if v := read(7 * 24 * time.Hour); v != 7 {
		t.Errorf("7d read from %v, want victoria", v)
	}
	fail.Store(true)
	if v := read(7 * 24 * time.Hour); v != 3 {
		t.Errorf("7d read with victoria down from %v, want memory", v)
	}
	if err := o.metricsStore().Write(ctx, []metrics.Point{{Key: "node:n1", Name: "cpu_pct", T: now, V: 3}}); err != nil {
		t.Error("a failed history write fails the round:", err)
	}

	h := newHook(t)
	alertsTo(t, o, h, "")
	n := store.Node{ID: "n1", Name: "n1"}
	const g = 1 << 30
	for i, s := range []struct {
		free  uint64
		fires int
	}{{50 * g, 0}, {9 * g, 1}, {8 * g, 0}, {20 * g, 0}, {9 * g, 1}} {
		o.observeDiskAlert(ctx, n, s.free)
		if got := h.events(t, o); len(got) != s.fires {
			t.Errorf("step %d: %v", i, got)
		}
	}

	if err := o.SetSettings(ctx, map[string]string{"observe_enabled": "false"}); err != nil {
		t.Fatal(err)
	}
	if o.ObserveOn() || o.metricsKeep(ctx) != MetricsKeep {
		t.Errorf("off: on %v keep %v", o.ObserveOn(), o.metricsKeep(ctx))
	}
}

// With metrics history off no logs are kept, but the stored Logs switch
// still reads on, so saving the Observability form keeps it.
func TestObserveLogsSwitchSurvivesMetricsOff(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	o := newWorld(t).orch
	if err := o.SetSettings(ctx, map[string]string{"observe_enabled": "false", "observe_logs_enabled": "true"}); err != nil {
		t.Fatal(err)
	}
	s, err := o.ObserveStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if s.LogsEnabled || !s.LogsSet {
		t.Errorf("logs enabled %v set %v, want false true", s.LogsEnabled, s.LogsSet)
	}
}

// Two writes in a row that cannot reach observe open the banner, the first
// that does clears it, and switching observe off clears it too.
func TestObserveDownProblem(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.ReadAll(r.Body) }))
	defer up.Close()
	var down atomic.Bool // refused while set
	down.Store(true)
	o := newWorld(t, withSetup(func(o *Orchestrator) {
		o.observe.vmOnce.Do(func() {})
		o.observe.vm = &metrics.Victoria{URL: up.URL, Client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if down.Load() {
				return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
			}
			return http.DefaultTransport.RoundTrip(r)
		})}}
	})).orch
	if err := o.SetSettings(ctx, map[string]string{"observe_enabled": "true"}); err != nil {
		t.Fatal(err)
	}
	pts := []metrics.Point{{Key: "node:n1", Name: "cpu_pct", T: time.Now(), V: 1}}
	write := func() {
		reach, _ := o.metricsStore().(tieredStore).write(ctx, pts)
		o.observeReach(ctx, reach)
	}

	write()
	if o.hasProblem(ctx, observeDownKey) {
		t.Fatal("opened on one failed write")
	}
	write()
	raw, ok, _ := o.store.Settings.Get(ctx, problemKey(observeDownKey))
	if !ok || !strings.Contains(raw, "Observe is not running. Logs and metrics history are unavailable; charts show the last 24 hours.") {
		t.Fatalf("down: %v %q", ok, raw)
	}

	down.Store(false)
	write()
	if o.hasProblem(ctx, observeDownKey) {
		t.Fatal("not cleared when writes succeed")
	}

	down.Store(true)
	write()
	write()
	if !o.hasProblem(ctx, observeDownKey) {
		t.Fatal("not reopened")
	}
	if err := o.SetSettings(ctx, map[string]string{"observe_enabled": "false"}); err != nil {
		t.Fatal(err)
	}
	write()
	if o.hasProblem(ctx, observeDownKey) {
		t.Fatal("kept after observe off")
	}
}

// roundTripFunc is an http.RoundTripper made of a function.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
