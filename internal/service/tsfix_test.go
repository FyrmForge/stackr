package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// defaultIngressTo makes node id the default ingress without moving the
// connector ("" = the controller).
func (w *tsWorld) defaultIngressTo(t *testing.T, id string) {
	t.Helper()
	ctx := context.Background()
	if id != "" {
		must(t, w.orch.SetNodeTags(ctx, adminP(), id, []string{"ingress"}))
	}
	must(t, w.st.Settings.Set(ctx, settingDefaultIngress, id))
}

// The provider cleanup is authorized only after private serving is confirmed
// closed: a failed detach keeps the handoff at "run", and the retry loop
// detaches again before it lets the connection go.
func TestTSDisconnectCleanupAfterDetach(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	w.connect(t)
	ctx := context.Background()
	w.status(t, `{"phase":"joined","listener_ok":true}`)
	w.ctlFake.Err = map[string]error{"Disconnect": errors.New("boom")}
	if err := w.orch.RemoveConnector(ctx, nil, w.cn); err == nil {
		t.Fatal("removed with serving still open")
	}
	b, _, _ := w.orch.tsBindingOf(ctx)
	if b.State != tsRemoving || b.Detached {
		t.Fatalf("binding = %+v", b)
	}
	if r := w.call("GET", "/v1/handoff", ""); strings.Contains(r.Body.String(), `"cleanup"`) {
		t.Fatalf("cleanup authorized before the detach: %s", r.Body)
	}
	// the connector says done anyway; the retry must not finish while the detach fails
	w.status(t, `{"phase":"joined","cleanup":"done"}`)
	w.orch.reconcileConnectors(ctx)
	if _, err := w.orch.conns.Of(ctx, nil, w.cn); err != nil {
		t.Fatalf("the connection went with serving open: %v", err)
	}
	w.ctlFake.Err = nil
	w.orch.reconcileConnectors(ctx)
	if _, err := w.orch.conns.Of(ctx, nil, w.cn); !errorsIsNotFound(err) {
		t.Fatalf("the retry did not finish after the detach: %v", err)
	}
}

// A disconnect that waited on another one for the same connection ends
// there: it must not write its stale binding over the freed one.
func TestTSDisconnectStaleBinding(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	w.connect(t)
	ctx := context.Background()
	stale, _, _ := w.orch.tsBindingOf(ctx)
	if _, err := w.disconnect(ctx, true); err != nil {
		t.Fatal(err)
	}
	if _, err := w.orch.tsDisconnect(ctx, nil, stale, false); err != nil {
		t.Fatal(err)
	}
	b, _, _ := w.orch.tsBindingOf(ctx)
	if b.State != tsActive || b.ConnectorID != "" {
		t.Fatalf("stale disconnect rewrote the binding: %+v", b)
	}
}

// A node record that is missing is no proof the connector stopped there: only
// a node that was forgotten counts.
func TestTSFenceMissingNode(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	ctx := context.Background()
	if err := w.orch.fenceConnector(ctx, w.in.ID, "ghost"); !isConflict(err) {
		t.Fatalf("an unknown node passed the fence: %v", err)
	}
	must(t, w.st.ForgottenNodes.Create(ctx, store.ForgottenNode{ID: "ghost", Name: "ghost", ForgottenAt: time.Now().UTC()}))
	if err := w.orch.fenceConnector(ctx, w.in.ID, "ghost"); err != nil {
		t.Fatalf("a forgotten node: %v", err)
	}
}

// A move that fails to get healthy fences the node it is leaving before the
// old node starts again; if that cannot be confirmed the row stays put.
func TestTSMoveRollbackFencesDestination(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	w.connect(t)
	ctx := context.Background()
	w.status(t, `{"phase":"joined","listener_ok":true}`)
	w.defaultIngressTo(t, "w1")
	w.node.st = 500
	w.wFake.Err = map[string]error{"StopRemove": errors.New("stuck")}
	_, err := w.orch.MoveConnector(ctx, adminP(), nil, w.in.ID, "w1")
	if err == nil {
		t.Fatal("the move passed")
	}
	if cur, _ := w.orch.extconn.Get(ctx, w.in.ID); cur.NodeID != "w1" || !strings.Contains(err.Error(), "could not be put back") {
		t.Fatalf("rolled back without fencing: node %s, %v", cur.NodeID, err)
	}
}

// The Tailscale connector runs where the default ingress is, on install and move.
func TestTSOnlyOnDefaultIngress(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	w.connect(t)
	ctx := context.Background()
	_, err := w.orch.MoveConnector(ctx, adminP(), nil, w.in.ID, "w1")
	if _, ok := errs.IsConflict(err); !ok {
		t.Fatalf("move off the default ingress: %v", err)
	}
	if cur, _ := w.orch.extconn.Get(ctx, w.in.ID); cur.NodeID != w.ctl.ID {
		t.Fatalf("node = %s", cur.NodeID)
	}

	w2 := newConnWorld(t)
	x := xsetup(t, w2)
	x.release("ghcr.io/acme/ts:1", dg("a"), ingressOnlyManifest("tailscale", "tailscale", true))
	req := installIn(nil, "ghcr.io/acme/ts:1", dg("a"))
	req.Approved = []string{"addresses.read"}
	req.NodeID = "w1"
	if _, err := w2.orch.InstallConnector(ctx, adminP(), req); err == nil {
		t.Fatal("installed off the default ingress")
	}
}

// The inventory of a plan that has a host the rows lost is incomplete.
func TestAddressesIncompleteWhenHostVanished(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	ctx := context.Background()
	plan := HostPlan{Generation: "g", Complete: true, Hosts: map[string]HostPolicy{"gone.example.com": {}}}
	inv, err := w.orch.addressesOf(ctx, nil, plan, nil)
	must(t, err)
	if inv.Complete {
		t.Fatal("complete with a host missing from the rows")
	}
}
