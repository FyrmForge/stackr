package service

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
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
	if _, err := w.orch.removeConnectorInstall(ctx, nil, nil, w.in.ID, false, true); err == nil || !strings.Contains(err.Error(), "disk on fire") {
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

// A removal asked through RemoveConnectorNote ends as the Remove button does.
func TestRemoveConnectorNoteRemovesInstall(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	ctx := context.Background()
	w.connect(t)
	if _, err := w.orch.RemoveConnectorNote(ctx, nil, w.cn, true); err != nil {
		t.Fatal(err)
	}
	if _, err := w.orch.extconn.Get(ctx, w.in.ID); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("the install stayed: %v", err)
	}
	if _, bound, _ := w.orch.tsBindingOf(ctx); bound {
		t.Fatal("the binding stayed")
	}
}

// The admin's retry of a failed cleanup is held on the server while it waits
// for the connector, and a "done" ends it like the Remove button: install gone,
// the note written.
func TestRetryTailscaleCleanup(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	ctx := context.Background()
	w.connect(t)
	w.status(t, `{"phase":"joined","cleanup":"failed","error":"boom"}`)
	if _, err := w.disconnect(ctx, false); err == nil {
		t.Fatal("the first try passed")
	}
	if r := w.orch.TailscaleRemovalOf(ctx, w.cn); !r.Removing || r.Error == "" || r.Working {
		t.Fatalf("removal = %+v", r)
	}
	// the connector answers nothing new: the retry fails again, held meanwhile
	done := make(chan error, 1)
	go func() { _, err := w.orch.RetryTailscaleCleanup(ctx, adminP()); done <- err }()
	deadline := time.Now().Add(5 * time.Second)
	for !w.orch.TailscaleRemovalOf(ctx, w.cn).Working {
		if time.Now().After(deadline) {
			t.Fatal("the retry never showed as working")
		}
		time.Sleep(time.Millisecond)
	}
	if v, _ := w.orch.TailscaleStatus(ctx, adminP()); !v.Working {
		t.Fatalf("view = %+v", v)
	}
	if _, err := w.orch.RetryTailscaleCleanup(ctx, adminP()); !isConflict(err) {
		t.Fatalf("second retry: %v", err)
	}
	if err := <-done; !isConflict(err) {
		t.Fatalf("retry without an answer: %v", err)
	}
	if r := w.orch.TailscaleRemovalOf(ctx, w.cn); r.Working || r.Error == "" {
		t.Fatalf("removal after a failed retry = %+v", r)
	}
	// and one the connector answers
	go func() {
		time.Sleep(40 * time.Millisecond)
		w.status(t, `{"phase":"joined","cleanup":"done"}`)
	}()
	note, err := w.orch.RetryTailscaleCleanup(ctx, adminP())
	if err != nil || note == "" {
		t.Fatalf("retry: %q %v", note, err)
	}
	if _, err := w.orch.extconn.Get(ctx, w.in.ID); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("the install stayed: %v", err)
	}
}

// The pick is the install with its defaults; an install with no connection
// comes back as it is, and the remove of nothing is not found.
func TestInstallAndRemoveTailscaleWords(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t, (&joinHold{}).opt())
	ctx := context.Background()
	id, fresh, err := w.orch.InstallTailscale(ctx, adminP())
	if err != nil || fresh || id != w.in.ID {
		t.Fatalf("existing install: %q %v %v", id, fresh, err)
	}
	w.connect(t)
	if _, _, err := w.orch.InstallTailscale(ctx, adminP()); err == nil {
		t.Fatal("a second install passed")
	}
	c, err := w.orch.ConnectorAt(ctx, nil, w.cn)
	must(t, err)
	if title, warn := w.orch.ConnectorRemoveWords(ctx, c); title != "Remove Tailscale?" || !strings.Contains(warn, "logs the device out") {
		t.Fatalf("words = %q %q", title, warn)
	}
	c.ID, c.Name = "other", "Acme"
	if title, _ := w.orch.ConnectorRemoveWords(ctx, c); title != "Remove Acme?" {
		t.Fatalf("title = %q", title)
	}
	if _, err := w.orch.RemoveTailscale(ctx, adminP(), true); err != nil {
		t.Fatal(err)
	}
	if _, err := w.orch.RemoveTailscale(ctx, adminP(), true); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("nothing installed: %v", err)
	}
}

// A failure the connector reports ends the wait at once: the retry loop finishes the removal when it lands,
// and waiting out the minute only hides the failure.
func TestRemovalShowsAFailedCleanupAtOnce(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t, withSetup(func(o *Orchestrator) { o.ts.wait = time.Minute }))
	ctx := context.Background()
	w.connect(t)
	done := make(chan error, 1)
	go func() { _, err := w.disconnect(ctx, false); done <- err }()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) { // the removal is under way once the proxy is detached
		if b, _, _ := w.orch.tsBindingOf(ctx); b.Detached {
			break
		} else if time.Now().After(deadline) {
			t.Fatal("the removal never started")
		}
	}
	w.status(t, `{"phase":"joined","cleanup":"failed","error":"Tailscale could not be reached"}`)
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("the removal passed")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the removal still waits for the full minute")
	}
}

// One split DNS name that is someone else's blocks that host only: the others are confirmed, and going public
// has nothing of ours to remove for it.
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
