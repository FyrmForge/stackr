package service

import (
	"context"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/authz"
	"github.com/FyrmForge/stackr/internal/service/internal/catalog"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connectorlifecycle"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// The hash must equal the connector's RecordsHash (connectors/tailscale in FyrmForge/stackr-connectors):
// sha256 of the sorted lines "<host> A <ip>\n".
func TestRecordsTextPinsHash(t *testing.T) {
	t.Parallel()
	ip := netip.MustParseAddr("100.64.0.1")
	file, hash := RecordsText([]string{"b.example", "a.example", "a.example"}, ip)
	if want := "5de845bea7facad2667ecd149d0c017cef0ef5c258bc31893bc4c72af91e043d"; hash != want {
		t.Fatalf("hash = %s, want %s", hash, want)
	}
	if !strings.Contains(file, `"name": "a.example"`) || !strings.Contains(file, `"type": "A"`) || !strings.Contains(file, `"value": "100.64.0.1"`) {
		t.Fatalf("file = %s", file)
	}
}

func TestTailscaleSnippet(t *testing.T) {
	t.Parallel()
	s := TailscaleSnippet("tag:x", false)
	for _, want := range []string{`"tag:x": ["autogroup:admin"]`, `"grants"`, `"dst": ["tag:x"]`, `"tcp:80", "tcp:443", "udp:53", "tcp:53"`} {
		if !strings.Contains(s, want) {
			t.Errorf("snippet lacks %q: %s", want, s)
		}
	}
	if strings.Contains(s, "acls") {
		t.Error("tailscale snippet still uses acls")
	}
	if !strings.Contains(TailscaleSnippet("", true), "group:admin") {
		t.Error("headscale snippet")
	}
}

func TestApplyHeadscaleRecords(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t, withSetup(func(o *Orchestrator) {
		o.ts.hosts = func(context.Context) ([]string, bool, error) { return []string{"app.example.com"}, true, nil }
	}))
	ctx := context.Background()
	w.connect(t)
	must(t, w.orch.store.Connectors.SetSettings(ctx, w.cn, `{"name":"Tailscale","settings":{"mode":"headscale","tag":"tag:stackr"}}`))

	if err := w.orch.ApplyHeadscaleRecords(ctx, adminP(), "x"); !isConflict(err) {
		t.Fatalf("before the join: %v", err)
	}
	w.status(t, `{"phase":"joined","tailnet_ip":"100.64.0.7","listener_ok":true}`)
	v, err := w.orch.TailscaleStatus(ctx, adminP())
	must(t, err)
	if v.Headscale == nil || v.Headscale.Applied {
		t.Fatalf("view = %+v", v)
	}
	// the status is a read: the run loop opens the warning
	if w.orch.hasProblem(ctx, warnKey(w.in.ID, "headscale_dns")) {
		t.Fatal("a read wrote the problem")
	}
	w.orch.reconcileConnectors(ctx)
	if !w.orch.hasProblem(ctx, warnKey(w.in.ID, "headscale_dns")) {
		t.Fatal("the run loop did not open the warning")
	}
	if err := w.orch.ApplyHeadscaleRecords(ctx, adminP(), "stale"); !isConflict(err) {
		t.Fatalf("stale hash: %v", err)
	}
	must(t, w.orch.ApplyHeadscaleRecords(ctx, adminP(), v.Headscale.Hash))
	v, err = w.orch.TailscaleStatus(ctx, adminP())
	must(t, err)
	if !v.Headscale.Applied || w.orch.hasProblem(ctx, warnKey(w.in.ID, "headscale_dns")) {
		t.Fatalf("after apply: %+v", v.Headscale)
	}
	b, _, _ := w.orch.tsBindingOf(ctx)
	if b.HeadscaleApplied != v.Headscale.Hash {
		t.Fatal("not stored in the binding")
	}
	// the connector gets it in the handoff
	if r := w.call("GET", "/v1/handoff", ""); !strings.Contains(r.Body.String(), v.Headscale.Hash) {
		t.Fatalf("handoff: %s", r.Body)
	}
}

func TestTailscaleStatusUnbound(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	v, err := w.orch.TailscaleStatus(context.Background(), adminP())
	must(t, err)
	if v.Installed || !v.Installable {
		t.Fatalf("view = %+v", v)
	}
	// no override: the built-in list is where the image comes from
	_, err = w.orch.EnableCatalogList(context.Background(), adminP(), "default", false)
	must(t, err)
	if v, err = w.orch.TailscaleStatus(context.Background(), adminP()); err != nil || v.Installable {
		t.Fatalf("built-in list off: %+v %v", v, err)
	}
	if _, _, err := w.orch.catalogImage(context.Background(), "tailscale", ""); !isInvalidOn(err, "image") {
		t.Fatalf("alias without an image: %v", err)
	}
	if got, _, _ := w.orch.catalogImage(context.Background(), "x/y@sha256:1", ""); got != "x/y@sha256:1" {
		t.Fatalf("plain ref changed: %s", got)
	}
}

// updateTS is the reviewed update of the bound install to the bundled ref.
func updateTS(w *tsWorld) error {
	ref := w.orch.cfg.TailscaleImage
	_, err := w.orch.UpdateConnectorInstall(context.Background(), adminP(), nil, w.in.ID, ConnectorUpdateIn{
		Image: ref, Digest: catalog.Digest(ref), Approved: []string{"addresses.read"}, SupportsLifecycle: true,
	})
	return err
}

func TestTailscaleRowSub(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	ctx := context.Background()
	w.connect(t)
	if got := w.orch.TailscaleRowSub(ctx, "other"); got != "" {
		t.Fatalf("other connector: %q", got)
	}
	if got := w.orch.TailscaleRowSub(ctx, w.cn); got != "Waiting for the connector's report" {
		t.Fatalf("no report since the panel started: %q", got)
	}
	if m, err := w.orch.TailscaleModal(ctx, w.cn); err != nil || m.Device != "Waiting for the connector's report" {
		t.Fatalf("modal with no report: %q %v", m.Device, err)
	}
	w.status(t, `{"phase":"joining"}`)
	if got := w.orch.TailscaleRowSub(ctx, w.cn); got != "Joining the tailnet" {
		t.Fatalf("before join: %q", got)
	}
	if m, _ := w.orch.TailscaleModal(ctx, w.cn); m.Device != "Joining the tailnet" {
		t.Fatalf("modal before join: %q", m.Device)
	}
	w.status(t, `{"phase":"joined","tailnet_ip":"100.101.102.103","listener_ok":true}`)
	if got := w.orch.TailscaleRowSub(ctx, w.cn); got != "stackr, 100.101.102.103" {
		t.Fatalf("default name: %q", got)
	}
	must(t, w.orch.store.Connectors.SetSettings(ctx, w.cn, `{"name":"Tailscale","settings":{"mode":"tailscale","tag":"tag:stackr","device_name":"stackr-test"}}`))
	if got := w.orch.TailscaleRowSub(ctx, w.cn); got != "stackr-test, 100.101.102.103" {
		t.Fatalf("named: %q", got)
	}
	w.status(t, `{"phase":"joined","tailnet_ip":"100.101.102.103","listener_ok":true,"device_name":"stackr-test-1"}`)
	if got := w.orch.TailscaleRowSub(ctx, w.cn); got != "stackr-test-1, 100.101.102.103" {
		t.Fatalf("real name: %q", got)
	}
}

// tsImage is the bundled connector ref the server was built with.
func tsImage(ref string) Option {
	return withSetup(func(o *Orchestrator) { o.cfg.TailscaleImage = ref })
}

// An update is offered only while an install exists and runs another digest
// than the bundled ref; the update then moves it through the ordinary reviewed update.
func TestTailscaleUpdateAvailable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const ref = "ghcr.io/acme/ts:1"

	none := newConnWorld(t, tsImage(ref+"@"+dg("a")))
	if up, err := none.orch.TailscaleUpdate(ctx); err != nil || up {
		t.Fatalf("not installed: %v %v", up, err)
	}

	w := newTSWorld(t, tsImage(ref+"@"+dg("a"))) // installed at dg("a")
	if up, err := w.orch.TailscaleUpdate(ctx); err != nil || up {
		t.Fatalf("same digest: %v %v", up, err)
	}
	if err := updateTS(w); err == nil {
		t.Fatal("update with nothing to update")
	}

	w = newTSWorld(t, tsImage(ref+"@"+dg("b"))) // installed at dg("a"), the bundled ref is dg("b")
	x := xsetup(t, w.connWorld)
	x.release(ref, dg("b"), ingressOnlyManifest("tailscale", "tailscale", true))
	if up, err := w.orch.TailscaleUpdate(ctx); err != nil || !up {
		t.Fatalf("other digest: %v %v", up, err)
	}
	if err := updateTS(w); err != nil {
		t.Fatal(err)
	}
	if up, err := w.orch.TailscaleUpdate(ctx); err != nil || up {
		t.Fatalf("after the update: %v %v", up, err)
	}
}

// Waiting lists the Tailscale update for a server admin only, and only while
// an update is available.
func TestWaitingTailscaleUpdate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const ref = "ghcr.io/acme/ts:1"
	w := newTSWorld(t, tsImage(ref+"@"+dg("a"))) // installed at dg("a")
	has := func(w *tsWorld, p *Principal) bool {
		got, err := w.orch.WaitingOnYou(ctx, p)
		if err != nil {
			t.Fatal(err)
		}
		return slices.ContainsFunc(got.Groups, func(g WaitGroup) bool {
			return slices.ContainsFunc(g.Items, func(i WaitItem) bool { return i.Href == "/-/admin/connectors" })
		})
	}
	if has(w, adminP()) {
		t.Fatal("listed with no update")
	}
	w = newTSWorld(t, tsImage(ref+"@"+dg("b")))
	if !has(w, adminP()) {
		t.Fatal("not listed with an update")
	}
	if has(w, &Principal{User: User{ID: "u-x"}, Access: authz.User{ID: "u-x", Active: true}}) {
		t.Fatal("listed for a non-admin")
	}
}

// The update state is held by the server: running shows Updating (not
// Available again), a failure keeps its words with the update still on offer,
// a start clears them.
func TestTailscaleUpdateStateHeld(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newTSWorld(t, tsImage("ghcr.io/acme/ts:1@"+dg("b"))) // installed at dg("a")
	st := func() TailscaleUpdateState {
		s, err := w.orch.TailscaleUpdateState(ctx)
		must(t, err)
		return s
	}
	if s := st(); !s.Available || s.Updating || s.Err != "" {
		t.Fatalf("idle: %+v", s)
	}
	id := w.in.ID
	w.orch.ts.startUpdate(id)
	if s := st(); !s.Updating {
		t.Fatalf("running: %+v", s)
	}
	if up, _ := w.orch.TailscaleUpdate(ctx); up {
		t.Fatal("offered while running")
	}
	if err := updateTS(w); !isConflict(err) {
		t.Fatal("second update accepted")
	}
	w.orch.ts.endUpdate(id, "boom")
	if s := st(); s.Updating || !s.Available || s.Err != "boom" {
		t.Fatalf("failed: %+v", s)
	}
	if _, ok := w.orch.ts.get(id); ok {
		t.Fatal("unexpected runtime")
	}
}

// While the disconnect runs the connection reads as removing.
func TestTailscaleRemovingHeld(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newTSWorld(t)
	w.connect(t)
	if w.orch.TailscaleRemoving(ctx, w.cn) {
		t.Fatal("removing before")
	}
	b, _, err := w.orch.tsBindingOf(ctx)
	must(t, err)
	b.State = tsRemoving
	must(t, w.orch.saveTSBinding(ctx, b))
	if !w.orch.TailscaleRemoving(ctx, w.cn) || w.orch.TailscaleRemoving(ctx, "other") {
		t.Fatal("removing not held")
	}
}

// While an update runs the device line says it rejoins, never "Not joined yet"
// beside a connected badge; it is the device again when the update ends.
func TestTailscaleDeviceLineWhileUpdating(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newTSWorld(t)
	w.connect(t)
	w.status(t, `{"phase":"joining"}`)
	if !w.orch.ts.startUpdate(w.in.ID) {
		t.Fatal("update did not start")
	}
	if got := w.orch.TailscaleRowSub(ctx, w.cn); got != tsRejoining {
		t.Fatalf("row sub = %q", got)
	}
	if m, _ := w.orch.TailscaleModal(ctx, w.cn); m.Device != tsRejoining {
		t.Fatalf("modal device = %q", m.Device)
	}
	if got := w.orch.TailscaleBusyChip(ctx, w.cn); got != "Updating" {
		t.Fatalf("chip = %q", got)
	}
	w.orch.ts.endUpdate(w.in.ID, "")
	if got := w.orch.TailscaleRowSub(ctx, w.cn); got != "Joining the tailnet" {
		t.Fatalf("row sub after = %q", got)
	}
	if got := w.orch.TailscaleBusyChip(ctx, w.cn); got != "Joining" {
		t.Fatalf("chip joining = %q", got)
	}
}

// An update that moved the install keeps owning the row until the new device
// reports: Updating and the rejoin line hold, then the report ends them.
func TestTailscaleUpdateOwnsRowUntilNewDeviceReports(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newTSWorld(t)
	w.connect(t)
	w.status(t, `{"phase":"joining"}`)
	if !w.orch.ts.startUpdate(w.in.ID) {
		t.Fatal("update did not start")
	}
	w.orch.ts.endUpdateWell(w.in.ID)
	if got := w.orch.TailscaleBusyChip(ctx, w.cn); got != "Updating" {
		t.Fatalf("chip after the move = %q", got)
	}
	if got := w.orch.TailscaleRowSub(ctx, w.cn); got != tsRejoining {
		t.Fatalf("line after the move = %q", got)
	}
	time.Sleep(2 * time.Millisecond)
	w.status(t, `{"phase":"joined","tailnet_ip":"100.64.0.8","listener_ok":true,"device_id":"d2","device_name":"new"}`)
	if got := w.orch.TailscaleBusyChip(ctx, w.cn); got != "" {
		t.Fatalf("chip after the new device = %q", got)
	}
}

// The setup row of an install with no connection reads Removing from the start
// of its removal job until it ends, with no way back to Finish setup meanwhile.
func TestTailscaleSetupRowRemovingHeld(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newTSWorld(t)
	if r, ok, _ := w.orch.TailscaleSetupRow(ctx, adminP()); !ok || r.Removing {
		t.Fatalf("before = %+v %v", r, ok)
	}
	in := w.in
	_, err := w.orch.connectorLifecycle.Create(ctx, store.ConnectorLifecycleRun{InstallID: in.ID, Stage: connectorlifecycle.Remove, Image: in.Image, ImageDigest: in.Digest, Manifest: in.Manifest})
	must(t, err)
	if r, ok, _ := w.orch.TailscaleSetupRow(ctx, adminP()); !ok || !r.Removing {
		t.Fatalf("while removing = %+v %v", r, ok)
	}
}

// A connection whose device has not reported is busy, never connected, and the
// add dialog does not say Connected for it.
func TestTailscaleBusyChipUntilReport(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newTSWorld(t)
	w.connect(t)
	if got := w.orch.TailscaleBusyChip(ctx, w.cn); got != "Joining" {
		t.Fatalf("no report: %q", got)
	}
	if v, _ := w.orch.TailscaleStatus(ctx, adminP()); !v.Waiting {
		t.Fatal("status not waiting")
	}
	w.status(t, `{"phase":"joined","tailnet_ip":"100.64.0.8","listener_ok":true,"device_id":"d","device_name":"n"}`)
	if got := w.orch.TailscaleBusyChip(ctx, w.cn); got != "" {
		t.Fatalf("up: %q", got)
	}
	if v, _ := w.orch.TailscaleStatus(ctx, adminP()); v.Waiting {
		t.Fatal("status waiting when up")
	}
}
