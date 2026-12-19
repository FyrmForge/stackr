package service

import (
	"context"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// The pick's install is held by the server while it runs (the list draws it
// from that), and gone when it ends.
func TestTailscaleInstallHeld(t *testing.T) {
	t.Parallel()
	const ref = "ghcr.io/acme/ts:1"
	w := newConnWorld(t, tsImage(ref+"@"+dg("a")))
	x := xsetup(t, w)
	x.release(ref, dg("a"), ingressOnlyManifest("tailscale", "tailscale", true))
	if w.orch.TailscaleInstalling() {
		t.Fatal("installing before")
	}
	seen := make(chan bool, 1)
	x.onCopy = func() { seen <- w.orch.TailscaleInstalling() }
	if _, fresh, err := w.orch.InstallTailscale(context.Background(), adminP()); err != nil || !fresh {
		t.Fatalf("install: fresh %v err %v", fresh, err)
	}
	if !<-seen || w.orch.TailscaleInstalling() {
		t.Fatal("the install was not held while it ran, or stayed held after")
	}
}

// A join with new credentials is held from the save until the connector
// reports another device; the old device line is not shown as the answer.
func TestTailscaleRejoinHeldUntilNewDevice(t *testing.T) {
	t.Parallel()
	h := &joinHold{}
	w := newTSWorld(t, h.opt())
	ctx := context.Background()
	a, err := w.add(ctx, 0, 0)
	must(t, err)
	id := a.Connector.ID
	w.status(t, `{"phase":"joined","tailnet_ip":"100.64.0.7","listener_ok":true,"device_id":"d1","device_name":"old"}`)

	entered, release := h.hold(0)
	done := make(chan error, 1)
	go func() {
		_, err := w.orch.UpdateConnector(ctx, nil, id, map[string]string{"token": "t2", "account": "a", "reenrol": "true"})
		done <- err
	}()
	<-entered
	if !w.orch.TailscaleJoiningAgain(ctx, id) {
		t.Fatal("not joining again while the connector joins")
	}
	close(release)
	must(t, <-done)
	m, err := w.orch.TailscaleModal(ctx, id)
	must(t, err)
	if !m.Joining || m.Saved {
		t.Fatalf("after the save the device is not up yet: %+v", m)
	}
	w.status(t, `{"phase":"joined","tailnet_ip":"100.64.0.7","listener_ok":true,"device_id":"d1","device_name":"old"}`)
	if !w.orch.TailscaleJoiningAgain(ctx, id) {
		t.Fatal("the old device's report ended the join")
	}
	w.status(t, `{"phase":"joined","tailnet_ip":"100.64.0.8","listener_ok":true,"device_id":"d2","device_name":"new"}`)
	m, err = w.orch.TailscaleModal(ctx, id)
	must(t, err)
	if m.Joining || !m.Saved || !strings.HasPrefix(m.Device, "new, ") {
		t.Fatalf("after the new device reports: %+v", m)
	}
	w.orch.TailscaleSeen(ctx, id)
	if m, _ = w.orch.TailscaleModal(ctx, id); m.Saved {
		t.Fatal("Saved stays after the dialog was opened")
	}
}

// A replaced device the connector could not delete leaves the note, under its
// OLD name; one it deleted leaves none.
func TestTailscaleRetiredDeviceNote(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	ctx := context.Background()
	w.connect(t)
	w.status(t, `{"phase":"joined","tailnet_ip":"100.64.0.8","listener_ok":true,"device_id":"d2","device_name":"new","retired_name":"old-box","retired_mode":"headscale","retired_logged_out":true,"retired_deleted":true}`)
	if n := w.orch.TailscaleLeftovers(ctx); len(n) != 0 {
		t.Fatalf("a deleted device left a note: %q", n)
	}
	w.status(t, `{"phase":"joined","tailnet_ip":"100.64.0.8","listener_ok":true,"device_id":"d2","device_name":"new","retired_name":"old-box","retired_mode":"headscale","retired_logged_out":true}`)
	if n := w.orch.TailscaleLeftovers(ctx); !slices.Equal(n, []string{"Logged out. Delete node old-box in Headscale (headscale nodes delete)."}) {
		t.Fatalf("note = %q", n)
	}
	// a second one keeps the first, and each is dismissed on its own
	w.status(t, `{"phase":"joined","tailnet_ip":"100.64.0.8","listener_ok":true,"device_id":"d3","retired_name":"stackr","retired_mode":"headscale","retired_logged_out":true}`)
	n := w.orch.TailscaleLeftovers(ctx)
	if len(n) != 2 {
		t.Fatalf("notes = %q", n)
	}
	must(t, w.orch.DismissTailscaleLeftover(ctx, adminP(), n[0]))
	if got := w.orch.TailscaleLeftovers(ctx); !slices.Equal(got, n[1:]) {
		t.Fatalf("after dismissing the first: %q", got)
	}
}

// The Headscale records and their Applied state are in the connection's dialog
// view, and the open warning is a Waiting item the badge counts.
func TestHeadscaleRecordsInModalAndWaiting(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t, withSetup(func(o *Orchestrator) {
		o.ts.hosts = func(context.Context) ([]string, bool, error) { return []string{"app.example.com"}, true, nil }
	}))
	ctx := context.Background()
	w.connect(t)
	must(t, w.orch.store.Connectors.SetSettings(ctx, w.cn, `{"name":"Home Headscale","settings":{"mode":"headscale","tag":"tag:stackr"}}`))
	w.status(t, `{"phase":"joined","tailnet_ip":"100.64.0.7","listener_ok":true}`)
	w.orch.reconcileConnectors(ctx)
	m, err := w.orch.TailscaleModal(ctx, w.cn)
	must(t, err)
	if !m.Headscale || m.Hash == "" || m.Records == "" || m.Applied || m.Name != "t" {
		t.Fatalf("modal = %+v", m)
	}
	wt, err := w.orch.WaitingOnYou(ctx, adminP())
	must(t, err)
	var found *WaitItem
	for _, g := range wt.Groups {
		for i := range g.Items {
			if g.Items[i].Title == "Headscale DNS records to apply" {
				found = &g.Items[i]
			}
		}
	}
	if found == nil || found.Href != "/-/admin/connectors?settings="+w.cn || wt.Count() != w.orch.WaitingCount(ctx, adminP()) {
		t.Fatalf("waiting = %+v, count %d vs %d", found, wt.Count(), w.orch.WaitingCount(ctx, adminP()))
	}
	if href, _, ok := w.orch.problemLink(ctx, "xconn."+w.in.ID+".headscale_dns", nil); !ok || href != found.Href {
		t.Fatalf("problem link = %q %v", href, ok)
	}
	must(t, w.orch.ApplyHeadscaleRecords(ctx, adminP(), m.Hash))
	if m, _ = w.orch.TailscaleModal(ctx, w.cn); !m.Applied {
		t.Fatal("Applied not in the modal view")
	}
	if wt, _ = w.orch.WaitingOnYou(ctx, adminP()); wt.Count() != 0 {
		t.Fatalf("still waiting after Applied: %+v", wt)
	}
}

// A join with new credentials finishes when the client goes away mid-way: the
// request's cancel must not fail the save or drop the held join.
func TestTailscaleRejoinSurvivesClientCancel(t *testing.T) {
	t.Parallel()
	h := &joinHold{}
	w := newTSWorld(t, h.opt())
	bg := context.Background()
	a, err := w.add(bg, 0, 0)
	must(t, err)
	id := a.Connector.ID
	w.status(t, `{"phase":"joined","tailnet_ip":"100.64.0.7","listener_ok":true,"device_id":"d1","device_name":"old"}`)
	ctx, cancel := context.WithCancel(bg)
	entered, release := h.hold(0)
	done := make(chan error, 1)
	go func() {
		_, err := w.orch.UpdateConnector(ctx, nil, id, map[string]string{"token": "t2", "account": "a", "reenrol": "true"})
		done <- err
	}()
	<-entered
	cancel()
	close(release)
	must(t, <-done)
	if !w.orch.TailscaleJoiningAgain(bg, id) {
		t.Fatal("the join was dropped by the client's cancel")
	}
}

// A connector that clears a warning it had open says it is well again: the
// connection's failed check is asked again then, so its row and banner clear
// without waiting for the next pass.
func TestTailscaleWarningClearRechecksFailedConnection(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	ctx := context.Background()
	w.connect(t)
	must(t, w.orch.extconn.SetGrants(ctx, w.in.ID, []store.ConnectorGrant{{Permission: "warnings.write"}}))
	must(t, w.orch.store.Connectors.SetCheck(ctx, w.cn, time.Now().UTC(), "Can't reach Headscale."))
	c, err := w.orch.store.Connectors.Get(ctx, w.cn)
	must(t, err)
	w.orch.connProblem(ctx, c)
	w.orch.openProblem(ctx, warnKey(w.in.ID, "control"), SevWarning, "Can't reach Headscale.")
	if r := w.call("POST", "/v1/warnings/clear", `{"name":"control"}`); r.Code != 200 {
		t.Fatalf("clear: %d %s", r.Code, r.Body)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if c, err = w.orch.store.Connectors.Get(ctx, w.cn); err == nil && c.CheckError != "Can't reach Headscale." { // asked again (the fake connection has no token, so it answers another way)
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the failed check was not asked again: %q", c.CheckError)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// With no host wanting split DNS there is nothing to apply: no warning, and the
// modal says so instead of showing an empty file.
func TestHeadscaleNoRecordsNoWarning(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	ctx := context.Background()
	w.connect(t)
	must(t, w.orch.store.Connectors.SetSettings(ctx, w.cn, `{"name":"H","settings":{"mode":"headscale","tag":"tag:stackr"}}`))
	w.status(t, `{"phase":"joined","tailnet_ip":"100.64.0.7","listener_ok":true}`)
	w.orch.reconcileConnectors(ctx)
	if w.orch.tsRecordsDue(ctx) {
		t.Fatal("a warning for no records")
	}
	m, err := w.orch.TailscaleModal(ctx, w.cn)
	must(t, err)
	if !m.NoRecords {
		t.Fatalf("modal = %+v", m)
	}
}

// A failed check of the Tailscale connection is asked again when its connector
// posts a good status, not sooner than a minute after the last ask.
func TestTailscaleGoodStatusRechecksFailedConnection(t *testing.T) {
	t.Parallel()
	const stale = "Tailscale could not be reached. Try again in a minute."
	for _, tc := range []struct {
		name  string
		age   time.Duration
		asked bool
	}{{"a minute old", 2 * time.Minute, true}, {"just asked", 10 * time.Second, false}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := newTSWorld(t)
			ctx := context.Background()
			w.connect(t)
			must(t, w.orch.store.Connectors.SetCheck(ctx, w.cn, time.Now().Add(-tc.age).UTC(), stale))
			c, err := w.orch.store.Connectors.Get(ctx, w.cn)
			must(t, err)
			w.orch.connProblem(ctx, c)
			w.status(t, `{"phase":"joined","tailnet_ip":"100.64.0.7","listener_ok":true}`)
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				if c, err = w.orch.store.Connectors.Get(ctx, w.cn); err == nil && c.CheckError != stale {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			if asked := c.CheckError != stale; asked != tc.asked {
				t.Fatalf("asked again = %v, want %v (check %q)", asked, tc.asked, c.CheckError)
			}
		})
	}
}

// The last record going leaves an empty file: with one applied before, both screens show it and its Applied
// ack works, so a cutover that waits for it can end. With none ever applied there is nothing to put in place.
func TestHeadscaleEmptyFileIsConfirmable(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	ctx := context.Background()
	w.connect(t)
	must(t, w.orch.store.Connectors.SetSettings(ctx, w.cn, `{"name":"H","settings":{"mode":"headscale","tag":"tag:stackr"}}`))
	w.status(t, `{"phase":"joined","tailnet_ip":"100.64.0.7","listener_ok":true}`)
	b, _, _ := w.orch.tsBindingOf(ctx)
	_, oldHash := RecordsText([]string{"wiki.example.com"}, netip.MustParseAddr("100.64.0.7"))
	b.HeadscaleApplied = oldHash // the file with the site was applied; now the site is gone
	must(t, w.orch.saveTSBinding(ctx, b))
	w.orch.reconcileConnectors(ctx)
	if !w.orch.tsRecordsDue(ctx) {
		t.Fatal("no warning while the old file is still the applied one")
	}
	m, err := w.orch.TailscaleModal(ctx, w.cn)
	must(t, err)
	if m.NoRecords || m.Records != "[]" || m.Applied {
		t.Fatalf("modal = %+v", m)
	}
	st, err := w.orch.TailscaleStatus(ctx, adminP())
	must(t, err)
	if st.Headscale == nil || st.Headscale.None {
		t.Fatalf("the install screen hides the empty file: %+v", st.Headscale)
	}
	must(t, w.orch.ApplyHeadscaleRecords(ctx, adminP(), m.Hash))
	if w.orch.tsRecordsDue(ctx) {
		t.Fatal("still due after Applied")
	}
}
