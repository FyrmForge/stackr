package service

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/connectors/adapter"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connector"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// joinHold makes the connector's setup call wait (see hold) and, when status
// is set, fail with it; the image ref and a failing connection read are set
// in the same setup, before the Orchestrator runs.
type joinHold struct {
	status       int
	entered, rel chan struct{}
	failRead     atomic.Bool
}

func (h *joinHold) opt() Option {
	return withSetup(func(o *Orchestrator) {
		o.cfg.TailscaleImage = "ghcr.io/acme/ts:1@" + dg("a")
		o.conns = connector.NewWith(failGet{o.store.Connectors, &h.failRead}, o.kinds)
		orig := o.xconn.dial
		o.xconn.dial = func(ctx context.Context, ip string, port int, method, path string, body []byte) (int, string, []byte, error) {
			if path == adapter.PathSetup && h.entered != nil {
				close(h.entered)
				<-h.rel
				if h.status != 0 {
					return h.status, "", []byte(`{"error":"no"}`), nil
				}
			}
			return orig(ctx, ip, port, method, path, body)
		}
	})
}

// hold arms the next setup call to wait until release closes.
func (h *joinHold) hold(status int) (entered, release chan struct{}) {
	h.status, h.entered, h.rel = status, make(chan struct{}), make(chan struct{})
	return h.entered, h.rel
}

func (w *tsWorld) add(ctx context.Context, mem int, cpu float64) (ConnectorAdded, error) {
	return w.orch.AddConnector(ctx, ConnectorAdd{Kind: connectorKindPrefix + w.in.ID, MemoryMB: mem, CPU: cpu,
		Values: map[string]string{"token": "t", "account": "a"}})
}

// While the device joins the server holds it: every read says Joining, a second
// Connect is refused, and the end clears it. A failed join keeps its words.
func TestTailscaleJoinHeld(t *testing.T) {
	t.Parallel()
	h := &joinHold{}
	w := newTSWorld(t, h.opt())
	ctx := context.Background()
	entered, release := h.hold(0)
	done := make(chan error, 1)
	go func() { _, err := w.add(ctx, 0, 0); done <- err }()
	<-entered
	v, err := w.orch.TailscaleStatus(ctx, adminP())
	must(t, err)
	if !v.Joining || v.Connected || v.JoinError != "" {
		t.Fatalf("view while joining = %+v", v)
	}
	if r, ok, _ := w.orch.TailscaleSetupRow(ctx, adminP()); !ok || !r.Joining {
		t.Fatalf("row while joining = %+v %v", r, ok)
	}
	if _, err := w.add(ctx, 0, 0); !isConflict(err) {
		t.Fatalf("second connect while joining: %v", err)
	}
	close(release)
	must(t, <-done)
	if v, _ = w.orch.TailscaleStatus(ctx, adminP()); v.Joining || !v.Connected {
		t.Fatalf("view after = %+v", v)
	}
}

func TestTailscaleJoinFailureKept(t *testing.T) {
	t.Parallel()
	h := &joinHold{}
	w := newTSWorld(t, h.opt())
	ctx := context.Background()
	entered, release := h.hold(400)
	done := make(chan error, 1)
	go func() { _, err := w.add(ctx, 0, 0); done <- err }()
	<-entered
	close(release)
	if err := <-done; err == nil {
		t.Fatal("the join passed")
	}
	r, ok, err := w.orch.TailscaleSetupRow(ctx, adminP())
	must(t, err)
	if !ok || r.Joining || r.Error == "" {
		t.Fatalf("row after a failed join = %+v %v", r, ok)
	}
}

// The limits typed on the form apply before the join and stay when it works;
// a join that fails puts the install's own back.
func TestTailscaleAddLimits(t *testing.T) {
	t.Parallel()
	h := &joinHold{}
	w := newTSWorld(t, h.opt())
	ctx := context.Background()
	own, _ := w.orch.extconn.Get(ctx, w.in.ID)
	entered, release := h.hold(400)
	done := make(chan error, 1)
	go func() { _, err := w.add(ctx, own.MemoryMB+32, own.CPULimit); done <- err }()
	<-entered
	if cur, _ := w.orch.extconn.Get(ctx, w.in.ID); cur.MemoryMB != own.MemoryMB+32 {
		t.Fatalf("limits not applied before the join: %d", cur.MemoryMB)
	}
	close(release)
	if err := <-done; err == nil {
		t.Fatal("the join passed")
	}
	if cur, _ := w.orch.extconn.Get(ctx, w.in.ID); cur.MemoryMB != own.MemoryMB || cur.CPULimit != own.CPULimit {
		t.Fatalf("a refused add left the limits at %d MB %g", cur.MemoryMB, cur.CPULimit)
	}
}

func TestTailscaleAddLimitsKept(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	ctx := context.Background()
	own, _ := w.orch.extconn.Get(ctx, w.in.ID)
	if _, err := w.add(ctx, own.MemoryMB+32, 0); err != nil {
		t.Fatal(err)
	}
	if cur, _ := w.orch.extconn.Get(ctx, w.in.ID); cur.MemoryMB != own.MemoryMB+32 || cur.CPULimit != own.CPULimit {
		t.Fatalf("limits = %d MB %g", cur.MemoryMB, cur.CPULimit)
	}
}

type failGet struct {
	store.ConnectorStore
	on *atomic.Bool
}

func (f failGet) Get(ctx context.Context, id string) (store.Connector, error) {
	if f.on.Load() {
		return store.Connector{}, errors.New("disk on fire")
	}
	return f.ConnectorStore.Get(ctx, id)
}

// Only a connection that is gone may drop the binding: a read that fails
// returns its error and leaves the binding and the panel switch alone.
func TestRemoveInstallKeepsBindingOnReadError(t *testing.T) {
	t.Parallel()
	h := &joinHold{}
	w := newTSWorld(t, h.opt())
	ctx := context.Background()
	w.connect(t)
	must(t, w.orch.store.Settings.Set(ctx, "panel_tailscale", "true"))
	h.failRead.Store(true)
	if _, err := w.orch.removeConnectorInstall(ctx, nil, nil, w.in.ID, false, true); !isConflict(err) {
		t.Fatalf("err = %v", err)
	}
	if b, bound, _ := w.orch.tsBindingOf(ctx); !bound || b.ConnectorID != w.cn {
		t.Fatalf("binding = %+v %v", b, bound)
	}
	if v, _, _ := w.orch.store.Settings.Get(ctx, "panel_tailscale"); v != "true" {
		t.Fatalf("panel_tailscale = %q", v)
	}
	if _, err := w.orch.extconn.Get(ctx, w.in.ID); err != nil {
		t.Fatalf("install: %v", err)
	}
}

func TestLegacyTailscaleForceAndRetryKeepTheInstallation(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	ctx := t.Context()
	w.connect(t)
	if _, err := w.orch.RemoveConnectorNote(ctx, nil, w.cn, true); !isConflict(err) {
		t.Fatalf("legacy force = %v", err)
	}
	if _, err := w.orch.RetryTailscaleCleanup(ctx, adminP()); !isConflict(err) {
		t.Fatalf("legacy retry = %v", err)
	}
	_, err := w.orch.extconn.Get(ctx, w.in.ID)
	must(t, err)
	b, bound, err := w.orch.tsBindingOf(ctx)
	must(t, err)
	if !bound || b.ConnectorID != w.cn || b.State != tsActive {
		t.Fatalf("legacy route changed the binding: %+v", b)
	}
}

// Split DNS records owned by others block only their own cutover.
func TestSplitAppliedIsPerName(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	ctx := context.Background()
	w.connect(t)
	w.orch.ts.set(w.in.ID, tsRun{Phase: "joined", DNSGen: "g1", DNSForeign: map[string]bool{"wiki.example.com": true}, At: time.Now()})
	if ok, why := w.orch.cutoverSplitApplied(ctx, "g1", "wiki.example.com", true); ok || !strings.Contains(why, "wiki.example.com") || !strings.Contains(why, "did not write") {
		t.Fatalf("foreign host going private: %v %q", ok, why)
	}
	if ok, why := w.orch.cutoverSplitApplied(ctx, "g1", "app.example.com", true); !ok {
		t.Fatalf("another host: %q", why)
	}
	if ok, why := w.orch.cutoverSplitApplied(ctx, "g1", "wiki.example.com", false); !ok {
		t.Fatalf("foreign host going public: %q", why)
	}
	if ok, _ := w.orch.cutoverSplitApplied(ctx, "g2", "app.example.com", true); ok {
		t.Fatal("another generation counted")
	}
}

// The status body carries the foreign names.
func TestStatusCarriesForeignNames(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	w.connect(t)
	w.status(t, `{"phase":"joined","dns_generation":"g1","dns_foreign":["Wiki.example.com."]}`)
	s, _ := w.orch.tsRuntimeOf(w.in.ID)
	if s.DNSGen != "g1" || !s.DNSForeign["wiki.example.com"] {
		t.Fatalf("run = %+v", s)
	}
}

// A report without foreign names clears an earlier one: the owner removed the foreign entry, the host is free again.
func TestStatusWithoutForeignNamesClearsThem(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	ctx := context.Background()
	w.connect(t)
	w.status(t, `{"phase":"joined","dns_generation":"g1","dns_foreign":["wiki.example.com"]}`)
	if ok, _ := w.orch.cutoverSplitApplied(ctx, "g1", "wiki.example.com", true); ok {
		t.Fatal("a foreign name was confirmed")
	}
	w.status(t, `{"phase":"joined","dns_generation":"g1"}`)
	s, _ := w.orch.tsRuntimeOf(w.in.ID)
	if len(s.DNSForeign) != 0 {
		t.Fatalf("foreign names kept: %v", s.DNSForeign)
	}
	if ok, why := w.orch.cutoverSplitApplied(ctx, "g1", "wiki.example.com", true); !ok {
		t.Fatalf("the host stays blocked: %q", why)
	}
}

// A late failed-cleanup report must not write the binding back once a force uninstall freed it.
func TestLateCleanupReportDoesNotBringTheBindingBack(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	ctx := context.Background()
	w.connect(t)
	b, _, _ := w.orch.tsBindingOf(ctx)
	b.State = tsRemoving
	must(t, w.orch.saveTSBinding(ctx, b))
	ok, err := w.orch.updateRemovingTSBinding(ctx, b.InstallID, b.ConnectorID, func(cur *tsBinding) { cur.CleanupError = "x" })
	if cur, _, _ := w.orch.tsBindingOf(ctx); !ok || err != nil || cur.CleanupError != "x" {
		t.Fatalf("update: %v %v %+v", ok, err, cur)
	}
	must(t, w.orch.tsFinishRemoval(ctx, nil, b, "")) // the force uninstall: connection gone, binding free
	ok, err = w.orch.updateRemovingTSBinding(ctx, b.InstallID, b.ConnectorID, func(cur *tsBinding) { cur.CleanupError = "late" })
	if cur, _, _ := w.orch.tsBindingOf(ctx); ok || err != nil || cur.ConnectorID != "" || cur.State != tsActive || cur.CleanupError != "" {
		t.Fatalf("the late report changed the binding: %v %v %+v", ok, err, cur)
	}
}
