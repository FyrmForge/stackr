package service

import (
	"context"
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

func TestTSLegacyOrphanedUninstallMarkerFencesRemoval(t *testing.T) {
	t.Parallel()
	for _, keepAccount := range []bool{false, true} {
		w := newTSWorld(t)
		w.connect(t)
		ctx := t.Context()
		if !keepAccount {
			must(t, w.orch.store.Connectors.Delete(ctx, w.cn))
		}
		must(t, w.orch.store.Settings.Set(ctx, tsUninstallKey, w.in.ID))
		must(t, w.orch.dropTSBinding(ctx))
		w.orch.reconcileConnectors(ctx)
		if err := w.orch.RemoveConnectorInstall(ctx, adminP(), nil, w.in.ID); !isConflict(err) {
			t.Fatalf("removing with an unresolved marker = %v", err)
		}
		marker, ok, err := w.orch.store.Settings.Get(ctx, tsUninstallKey)
		must(t, err)
		if !ok || marker != w.in.ID {
			t.Fatalf("legacy uninstall marker changed: %q", marker)
		}
		_, err = w.orch.extconn.Get(ctx, w.in.ID)
		must(t, err)
	}
}
