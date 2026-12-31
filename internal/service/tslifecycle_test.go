package service

import (
	"encoding/base64"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/extmanifest"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connectorlifecycle"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

func tailscaleLifecycleManifest(t *testing.T, w *connWorld) *extmanifest.Manifest {
	t.Helper()
	raw, err := os.ReadFile("../../cmd/stackr-tailscale/manifest.yml")
	must(t, err)
	m, err := extmanifest.ParseWithLifecycle(raw, w.orch.builtinKind)
	must(t, err)
	return m
}

func TestTailscaleLifecycleUpgradePreservesTheOriginalDeviceKey(t *testing.T) {
	w := newTSWorld(t)
	w.connect(t)
	ctx := t.Context()
	old, err := w.orch.tsStateKey(ctx, w.in.ID)
	must(t, err)
	must(t, w.orch.extconn.KVPut(ctx, w.in.ID, "state/live", []byte("device-generation")))
	must(t, w.orch.store.Tx(ctx, func(tx store.Tx) error {
		return migrateTSLifecycle(ctx, tx, w.in.ID)
	}))
	migrated, err := w.orch.lifecycleTSIdentity(ctx, w.in)
	must(t, err)
	if migrated != old {
		t.Fatal("the device state key changed during migration")
	}
	v, err := w.orch.extconn.KVGet(ctx, w.in.ID, "state/live")
	must(t, err)
	if string(v) != "device-generation" {
		t.Fatal("migration overwrote device state")
	}
	must(t, w.orch.store.Settings.Delete(ctx, tsStateKeyPrefix+w.in.ID))
	if err := w.orch.store.Tx(ctx, func(tx store.Tx) error {
		return migrateTSLifecycle(ctx, tx, w.in.ID)
	}); err == nil {
		t.Fatal("migration generated a replacement key after losing the original")
	}
}

func TestTailscaleLifecycleRemovalClosesAndCleansOnlyReviewedInstall(t *testing.T) {
	w := newTSWorld(t)
	w.connect(t)
	ctx := t.Context()
	m := tailscaleLifecycleManifest(t, w.connWorld)
	in := w.in
	in.Manifest = m.Raw
	_, err := w.orch.extconn.Update(ctx, in)
	must(t, err)
	must(t, w.orch.extconn.SetGrants(ctx, in.ID, grantsOf(in.ID, m)))
	must(t, w.orch.store.Settings.Set(ctx, "panel_tailscale", "true"))
	must(t, w.orch.extconn.KVPut(ctx, in.ID, tsLifecycleIdentityKey, []byte(base64.StdEncoding.EncodeToString(make([]byte, 32)))))
	must(t, w.orch.store.Connectors.Create(ctx, store.Connector{ID: "foreign-install-account", Kind: "x-other-install", Name: "other", Host: "other", Settings: "{}"}))
	plan, err := w.orch.PlanConnectorRemoval(ctx, adminP(), nil, in.ID)
	must(t, err)
	if plan.Accounts != 1 || !slices.Contains(plan.Warnings, PanelRemovalWarning) {
		t.Fatalf("removal review missed the account or panel warning: %+v", plan)
	}
	if len(plan.Steps) != 4 || plan.Steps[1].ID != "clear_dns" || !plan.Steps[1].RetrySafe ||
		plan.Steps[2].ID != "retire_device" || plan.Steps[2].RetrySafe {
		t.Fatalf("cleanup step order or retry safety: %+v", plan.Steps)
	}
	w.orch.ts.holdJoin(in.ID)
	w.orch.openProblem(ctx, panelTSAlert, SevWarning, "Tailscale is being removed.")
	run, err := removeLifecycleForTest(ctx, w.connWorld, in.ID)
	must(t, err)
	b, _, err := w.orch.tsBindingOf(ctx)
	must(t, err)
	if b.State != tsRemoving && b.InstallID != "" {
		t.Fatalf("private serving was not closed: %+v", b)
	}
	done := waitConnectorLifecycle(t, w.connWorld, run.ID, connectorlifecycle.Done)
	waitFor(t, "cleared Tailscale removal state", func() bool {
		raw, _, err := w.orch.store.Settings.Get(ctx, problemKey(panelTSAlert))
		return err == nil && !strings.Contains(raw, "being removed") && !w.orch.ts.joinHeld(in.ID)
	})
	if len(done.Attempts) != 4 {
		t.Fatalf("removal attempts = %+v", done.Attempts)
	}
	if _, err := w.orch.extconn.Get(ctx, in.ID); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("install remains after removal: %v", err)
	}
	_, err = w.orch.store.Connectors.Get(ctx, "foreign-install-account")
	must(t, err)
	on, err := w.orch.panelTailnetOnly(ctx)
	must(t, err)
	if !on {
		t.Fatal("removal changed panel access mode")
	}
}

func TestTailscaleLifecycleRefusesLegacyRemovalInProgress(t *testing.T) {
	w := newTSWorld(t)
	w.connect(t)
	ctx := t.Context()
	b, _, err := w.orch.tsBindingOf(ctx)
	must(t, err)
	b.Uninstalling = true
	must(t, w.orch.saveTSBinding(ctx, b))
	err = w.orch.store.Tx(ctx, func(tx store.Tx) error {
		return migrateTSLifecycle(ctx, tx, w.in.ID)
	})
	if err == nil || !strings.Contains(err.Error(), "Resolve the previous") {
		t.Fatalf("unresolved legacy removal = %v", err)
	}
}

func TestTailscaleLifecycleUpgradeKeepsInstallationAndAccount(t *testing.T) {
	w := newConnWorld(t)
	x := xsetup(t, w)
	ctx := t.Context()
	target := tailscaleLifecycleManifest(t, w)
	legacy, _, _ := strings.Cut(target.Raw, "\nlifecycle:")
	legacy = strings.Replace(legacy, "contract: 2", "contract: 1", 1)
	legacy = strings.Replace(legacy, "\nrun:", "\nnetwork:\n  - stackr_proxy: true\n    reason: Private ingress.\nrun:", 1)
	const from, to = "ghcr.io/fyrmforge/stackr-tailscale:old", "ghcr.io/fyrmforge/stackr-tailscale:new"
	x.release(from, dg("a"), []byte(legacy))
	x.release(to, dg("b"), []byte(target.Raw))
	oldManifest, err := extmanifest.Parse([]byte(legacy), w.orch.builtinKind)
	must(t, err)
	approvals := func(m *extmanifest.Manifest) []string {
		var out []string
		for _, p := range permissionsOf(m) {
			out = append(out, p.Name)
		}
		return out
	}
	installed, err := w.orch.InstallConnector(ctx, adminP(), ConnectorInstallIn{Image: from, Digest: dg("a"), Approved: approvals(oldManifest)})
	must(t, err)
	const account = "tailnet-account"
	kind := connectorKindPrefix + installed.ID
	must(t, w.st.Connectors.Create(ctx, store.Connector{
		ID: account, Kind: kind, Name: "Tailscale", Host: kind,
		Settings: `{"name":"Tailscale","settings":{"mode":"tailscale","oauth_client_id":"client-id","oauth_secret":"credential"}}`,
	}))
	must(t, w.orch.tsBindAdded(ctx, kind, account))
	identity, err := w.orch.tsStateKey(ctx, installed.ID)
	must(t, err)
	plan, err := w.orch.PlanConnectorUpdate(ctx, adminP(), nil, installed.ID, ConnectorPlanIn{Image: to, SupportsLifecycle: true})
	must(t, err)
	req := ConnectorUpdateIn{
		Image: to + "@" + dg("b"), Digest: dg("b"), SettingsRevision: plan.SettingsRevision, SupportsLifecycle: true,
		Approved: approvals(target),
	}
	view, err := w.orch.UpdateConnectorInstall(ctx, adminP(), nil, installed.ID, req)
	must(t, err)
	// the update is marked past the queued run, and a second call leaves the mark
	for range 2 {
		if st, err := w.orch.TailscaleUpdateState(ctx); err != nil || !st.Updating || st.Err != "" {
			t.Fatalf("update mark: %+v %v", st, err)
		}
		if _, err := w.orch.UpdateConnectorInstall(ctx, adminP(), nil, installed.ID, req); !isConflict(err) {
			t.Fatalf("second update: %v", err)
		}
	}
	if view.Lifecycle == nil {
		t.Fatal("upgrade did not enter lifecycle")
	}
	waitConnectorLifecycle(t, w, view.Lifecycle.RunID, connectorlifecycle.Done)
	b, ok, err := w.orch.tsBindingOf(ctx)
	must(t, err)
	if !ok || b.InstallID != installed.ID || b.ConnectorID != account || b.State != tsActive {
		t.Fatalf("upgrade changed the binding: %+v", b)
	}
	active, err := w.orch.extconn.Get(ctx, installed.ID)
	must(t, err)
	key, err := w.orch.lifecycleTSIdentity(ctx, active)
	must(t, err)
	if key != identity || active.Digest != dg("b") {
		t.Fatal("upgrade did not preserve the device key through activation")
	}
	after, err := w.orch.ConnectorInstallOf(ctx, adminP(), nil, installed.ID)
	must(t, err)
	if after.Source != to+"@"+dg("b") || after.Catalog == nil || after.Catalog.UpdateImage != "" {
		t.Fatalf("after the upgrade: source %q catalog %+v", after.Source, after.Catalog)
	}
}

func TestTailscaleLifecycleForcePreservesTailnetOnlyPanel(t *testing.T) {
	w := newTSWorld(t, tsImage("ghcr.io/acme/ts:1@"+dg("b")))
	w.connect(t)
	ctx := t.Context()
	m := tailscaleLifecycleManifest(t, w.connWorld)
	in := w.in
	in.Manifest = m.Raw
	_, err := w.orch.extconn.Update(ctx, in)
	must(t, err)
	must(t, w.orch.extconn.SetGrants(ctx, in.ID, grantsOf(in.ID, m)))
	must(t, w.orch.store.Settings.Set(ctx, "panel_domain", "panel.example.com"))
	must(t, w.orch.store.Settings.Set(ctx, "panel_tailscale", "true"))
	w.ctlFake.Locked(func() { w.ctlFake.Err = map[string]error{"Wait": errors.New("worker response lost")} })
	started, err := removeLifecycleForTest(ctx, w.connWorld, in.ID)
	must(t, err)
	run := waitConnectorLifecycle(t, w.connWorld, started.ID, connectorlifecycle.Attention)
	if len(run.Attempts) != 2 || run.Attempts[1].StepID != "clear_dns" {
		t.Fatalf("provider cleanup did not pause as expected: %+v", run.Attempts)
	}
	w.wait(t, Job{ID: run.Attempts[1].JobID})
	if st, err := w.orch.TailscaleUpdateState(ctx); err != nil || !st.Blocked {
		t.Fatalf("update during removal: %+v %v", st, err)
	}
	if err := w.orch.StartUpdateTailscale(ctx, adminP()); !isConflict(err) {
		t.Fatalf("async update during removal: %v", err)
	}
	if _, err := w.orch.UpdateConnectorInstall(ctx, adminP(), nil, in.ID, ConnectorUpdateIn{Digest: dg("b"), SupportsLifecycle: true}); !isConflict(err) {
		t.Fatalf("update during removal: %v", err)
	}
	w.orch.ts.holdJoin(in.ID)

	w.ctlFake.Locked(func() { delete(w.ctlFake.Err, "Wait") })
	_, err = w.orch.forceConnectorRemoval(ctx, adminP(), nil, in.ID, connectorRecoveryRequest{
		RunID: run.ID, JobID: run.Attempts[1].JobID, Generation: run.Generation, Evidence: "tailnet cleanup ticket",
	})
	must(t, err)
	done := waitConnectorLifecycle(t, w.connWorld, run.ID, connectorlifecycle.Abandoned)
	waitFor(t, "join hold cleared after force removal", func() bool { return !w.orch.ts.joinHeld(in.ID) })
	if len(done.Attempts) != 3 || done.Attempts[2].StepID != connectorlifecycle.ForceRemoveStepID {
		t.Fatalf("force attempted a provider action: %+v", done.Attempts)
	}
	plan, err := w.orch.ingressPlan(ctx)
	must(t, err)
	if plan.Panel == nil || plan.Panel.PublicRoute || plan.Panel.PrivateRoute {
		t.Fatalf("force left the panel reachable: %+v", plan.Panel)
	}
	cfgs, err := w.orch.proxyConfigs(ctx)
	must(t, err)
	for node, cfg := range cfgs {
		if !strings.Contains(string(cfg), `"host":["panel.example.com","panel.example.com."]`) {
			t.Errorf("%s has no public panel denial", node)
		}
	}
}
