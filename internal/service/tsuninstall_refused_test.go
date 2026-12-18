package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// An uninstall refused with "Remove its connections first" (a connection of the kind at another level) must leave no intent:
// the beat would remove the install the person kept, once the other connection goes.
func TestTSRefusedUninstallAfterBindingDropLeavesNoIntent(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	w.connect(t)
	ctx := context.Background()
	kind := connectorKindPrefix + w.in.ID
	must(t, w.orch.store.Connectors.Delete(ctx, w.cn)) // the bound connection is gone
	must(t, w.orch.store.Connectors.Create(ctx, store.Connector{ID: "other", Kind: kind, Name: "o", Host: kind, Settings: `{}`, CreatedAt: time.Now()}))
	if _, err := w.orch.removeConnectorInstall(ctx, nil, nil, w.in.ID, false, true); err == nil {
		t.Fatal("uninstall went through with a connection left")
	}
	if b, bound, _ := w.orch.tsBindingOf(ctx); bound && b.Uninstalling {
		t.Errorf("a refused uninstall left its intent: %+v", b)
	}
	// the connection goes; the beat must not remove the install nobody finished asking to remove
	must(t, w.orch.store.Connectors.Delete(ctx, "other"))
	w.orch.reconcileConnectors(ctx)
	if _, err := w.orch.extconn.Get(ctx, w.in.ID); err != nil {
		t.Fatalf("the beat removed an install whose uninstall was refused: %v", err)
	}
}

// The binding comes back as it was: the fields besides the flag are not lost.
func TestTSRefusedUninstallRestoresTheWholeBinding(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	w.connect(t)
	ctx := context.Background()
	b, _, _ := w.orch.tsBindingOf(ctx)
	b.HeadscaleApplied = "applied"
	must(t, w.orch.saveTSBinding(ctx, b))
	kind := connectorKindPrefix + w.in.ID
	must(t, w.orch.store.Connectors.Delete(ctx, w.cn))
	must(t, w.orch.store.Connectors.Create(ctx, store.Connector{ID: "other", Kind: kind, Name: "o", Host: kind, Settings: `{}`, CreatedAt: time.Now()}))
	b.ConnectorID = w.cn
	if _, err := w.orch.removeConnectorInstall(ctx, nil, nil, w.in.ID, false, true); err == nil {
		t.Fatal("uninstall went through")
	}
	got, bound, _ := w.orch.tsBindingOf(ctx)
	if !bound || got != b {
		t.Fatalf("binding = %+v %v, want %+v", got, bound, b)
	}
}

// The panel stopped after the uninstall dropped the binding and before the install went: the marker is the intent, the beat finishes it.
func TestTSUninstallResumesAfterTheBindingDropped(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	w.connect(t)
	ctx := context.Background()
	b, _, _ := w.orch.tsBindingOf(ctx)
	must(t, w.orch.store.Connectors.Delete(ctx, w.cn))
	must(t, w.orch.store.Settings.Set(ctx, tsUninstallKey, b.InstallID))
	must(t, w.orch.dropTSBinding(ctx))
	w.orch.reconcileConnectors(ctx)
	if _, err := w.orch.extconn.Get(ctx, w.in.ID); !errorsIsNotFound(err) {
		t.Fatalf("the install stayed: %v", err)
	}
	if _, ok, _ := w.orch.store.Settings.Get(ctx, tsUninstallKey); ok {
		t.Fatal("the marker stayed")
	}
}

// A connection saved since the drop keeps the install: the beat clears the marker and removes nothing.
func TestTSUninstallMarkerYieldsToAConnection(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	w.connect(t)
	ctx := context.Background()
	b, _, _ := w.orch.tsBindingOf(ctx)
	must(t, w.orch.store.Settings.Set(ctx, tsUninstallKey, b.InstallID))
	must(t, w.orch.dropTSBinding(ctx))
	w.orch.reconcileConnectors(ctx) // the connection w.cn is still there
	if _, err := w.orch.extconn.Get(ctx, w.in.ID); err != nil {
		t.Fatalf("the install was removed: %v", err)
	}
	if _, ok, _ := w.orch.store.Settings.Get(ctx, tsUninstallKey); ok {
		t.Fatal("the marker stayed")
	}
}

// A person's uninstall of an install with no connection that fails stopping it leaves the beat to finish it.
func TestTSUninstallWithNoConnectionFinishesAfterAStopFailure(t *testing.T) {
	t.Parallel()
	w := newTSWorld(t)
	w.connect(t)
	ctx := context.Background()
	must(t, w.orch.store.Connectors.Delete(ctx, w.cn))
	b, _, _ := w.orch.tsBindingOf(ctx)
	b.ConnectorID = ""
	must(t, w.orch.saveTSBinding(ctx, b))
	boom := map[string]error{"RemoveNetwork(stackr-xconn-" + w.in.ID + ")": errors.New("daemon busy")}
	w.wFake.Edit(func() { w.wFake.Err = boom })
	w.ctlFake.Edit(func() { w.ctlFake.Err = boom })
	if _, err := w.orch.removeConnectorInstall(ctx, nil, nil, w.in.ID, false, true); err == nil {
		t.Fatal("the stop failure was not reported")
	}
	w.wFake.Edit(func() { w.wFake.Err = nil })
	w.ctlFake.Edit(func() { w.ctlFake.Err = nil })
	w.orch.reconcileConnectors(ctx)
	if _, err := w.orch.extconn.Get(ctx, w.in.ID); !errorsIsNotFound(err) {
		t.Fatalf("the install stayed: %v", err)
	}
}
