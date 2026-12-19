package service

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connectorlifecycle"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connectorsnapshot"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

func lifecycleUpgradeInput(t *testing.T, w *connWorld, publicOld bool) (store.ConnectorInstall, ConnectorUpdateIn, string) {
	t.Helper()
	ctx := context.Background()
	install := lifecycleInstallInput(t, w, "true")
	if publicOld {
		w.x.mu.Lock()
		raw := string(w.x.manifests[install.Digest])
		w.x.mu.Unlock()
		raw = strings.Replace(raw, "permissions: [storage, private_listener]", "permissions: [storage, private_listener, public_internet]", 1)
		w.x.release(install.Image, install.Digest, []byte(raw))
		install.Approved = []string{connectorPublicApproval("active")}
	}
	start, err := installLifecycleForTest(ctx, w, install)
	must(t, err)
	waitConnectorLifecycle(t, w, start.ID, connectorlifecycle.Done)
	old, err := w.orch.extconn.Get(ctx, start.InstallID)
	must(t, err)
	next := strings.Replace(old.Manifest, "version: 1.0.0", "version: 2.0.0", 1) + `  upgrade:
    permissions: []
    steps:
      - id: migrate
        name: Migrate local state
        command: [connector, migrate]
`
	if publicOld {
		next = strings.Replace(next, "permissions: [storage, private_listener, public_internet]", "permissions: [storage, private_listener]", 1)
	}
	image, digest := "ghcr.io/acme/dns:2", dg("b")
	w.x.release(image, digest, []byte(next))
	plan, err := w.orch.PlanConnectorUpdate(ctx, adminP(), nil, old.ID, ConnectorPlanIn{Image: image, SupportsLifecycle: true})
	must(t, err)
	if plan.Contract != 2 || plan.Digest != digest || plan.SettingsRevision == "" {
		t.Fatalf("lifecycle upgrade plan: %+v", plan)
	}
	return old, ConnectorUpdateIn{Image: image, Digest: digest, SupportsLifecycle: true, SettingsRevision: plan.SettingsRevision}, next
}

func TestConnectorLifecycleUpgradePinsAndActivates(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newConnWorld(t)
	old, req, _ := lifecycleUpgradeInput(t, w, false)
	w.orch.upgrading.Store(true)
	view, err := w.orch.UpdateConnectorInstall(ctx, adminP(), nil, old.ID, req)
	must(t, err)
	if view.Lifecycle == nil || view.Lifecycle.Stage != connectorlifecycle.Upgrade || view.Lifecycle.Status != connectorlifecycle.Queued {
		t.Fatalf("update did not return queued lifecycle status: %+v", view.Lifecycle)
	}
	if _, _, err := w.orch.CallInstall(ctx, old.ID, "GET", "/healthz", nil); !errors.Is(err, errConnectorLifecycleActive) {
		t.Fatalf("normal calls during upgrade: %v", err)
	}
	if _, err := w.orch.MoveConnector(ctx, adminP(), nil, old.ID, "w1"); !errors.Is(err, errConnectorLifecycleActive) {
		t.Fatalf("move during upgrade: %v", err)
	}
	pins := map[string]bool{}
	must(t, w.orch.connectorUpgradeImagePins(ctx, pins))
	if !pins[old.Digest] || !pins[req.Digest] {
		t.Fatalf("upgrade pins = %+v", pins)
	}
	w.x.release(req.Image, dg("c"), []byte("a later publication"))
	w.orch.upgrading.Store(false)
	w.orch.jobs.Wake()
	complete := waitConnectorLifecycle(t, w, view.Lifecycle.RunID, connectorlifecycle.Done)
	if a := complete.Attempts; len(a) != 3 || a[0].StepID != connectorStopServing || a[1].StepID != "migrate" || a[2].StepID != connectorActivateRuntime {
		t.Fatalf("upgrade attempts = %+v", a)
	}
	in, err := w.orch.extconn.Get(ctx, old.ID)
	must(t, err)
	if in.Digest != req.Digest || in.Digest == old.Digest {
		t.Fatalf("upgrade selected image %q", in.Digest)
	}
	var specs []docker.ContainerSpec
	w.ctlFake.Locked(func() { specs = slices.Clone(w.ctlFake.Specs) })
	if !slices.ContainsFunc(specs, func(spec docker.ContainerSpec) bool {
		return strings.HasSuffix(spec.Image, "@"+req.Digest) && slices.Contains(spec.Env, "STACKR_LIFECYCLE_SOURCE_VERSION=1.0.0") &&
			slices.Contains(spec.Env, "STACKR_LIFECYCLE_TARGET_VERSION=2.0.0")
	}) {
		t.Fatal("migration did not receive the pinned version transition")
	}
	if _, err := connectorsnapshot.New(w.st.ConnectorUpgradeSnapshots).Load(ctx, view.Lifecycle.RunID, old.ID); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("successful upgrade retained its snapshot: %v", err)
	}
}

func TestConnectorLifecycleUpgradeRollsBackKnownLocalFailure(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newConnWorld(t)
	old, req, next := lifecycleUpgradeInput(t, w, true)
	w.x.release(req.Image, req.Digest, []byte(strings.Replace(next, "upgrade:\n    permissions: []", "upgrade:\n    permissions: [storage]", 1)))
	must(t, w.orch.extconn.KVPut(ctx, old.ID, "state", []byte("original")))
	w.ctlFake.Locked(func() {
		w.ctlFake.Helper = func(spec docker.ContainerSpec) (string, int, bool) {
			if !slices.Contains(spec.Env, "STACKR_LIFECYCLE_STEP=migrate") {
				return "", 0, false
			}
			// Simulate the migration changing its scoped state before its
			// command returns a definitive failure.
			if err := w.orch.extconn.KVPut(ctx, old.ID, "state", []byte("modified")); err != nil {
				return "", 10, true
			}
			return "", 2, true
		}
	})
	run, err := w.orch.startConnectorUpgradeLifecycle(ctx, adminP(), nil, old.ID, req)
	must(t, err)
	result := waitConnectorLifecycle(t, w, run.ID, connectorlifecycle.Abandoned)
	if a := result.Attempts; len(a) != 3 || a[1].Status != connectorlifecycle.Failed || a[2].StepID != connectorlifecycle.RollbackStepID || a[2].Status != connectorlifecycle.Succeeded {
		t.Fatalf("rollback attempts = %+v", a)
	}
	in, err := w.orch.extconn.Get(ctx, old.ID)
	must(t, err)
	if in.Image != old.Image || in.Digest != old.Digest || in.Manifest != old.Manifest || in.Token == old.Token {
		t.Fatal("rollback did not restore the previous runtime with a fresh token")
	}
	allowed, err := w.orch.extconn.HasGrant(ctx, old.ID, connectorPublicApproval("active"))
	must(t, err)
	if !allowed {
		t.Fatal("rollback lost the previous runtime's approved public internet grant")
	}
	value, err := w.orch.extconn.KVGet(ctx, old.ID, "state")
	must(t, err)
	if string(value) != "original" {
		t.Fatalf("restored value = %q", value)
	}
	must(t, w.orch.ConnectorHealthy(ctx, old.ID))
	if _, err := connectorsnapshot.New(w.st.ConnectorUpgradeSnapshots).Load(ctx, run.ID, old.ID); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("verified rollback retained its snapshot: %v", err)
	}
	view, err := w.orch.ConnectorInstallOf(ctx, adminP(), nil, old.ID)
	must(t, err)
	if view.Lifecycle != nil || view.LastLifecycle == nil || view.LastLifecycle.Status != "rolled_back" ||
		view.LastLifecycle.RunID != run.ID || view.LastLifecycle.SourceVersion != "1.0.0" || view.LastLifecycle.TargetVersion != "2.0.0" ||
		view.LastLifecycle.Message != connectorRollbackOutcome || view.Version != "1.0.0" {
		t.Fatalf("rollback outcome = %+v, active = %+v, version = %s", view.LastLifecycle, view.Lifecycle, view.Version)
	}

	w.ctlFake.Locked(func() { w.ctlFake.Helper = nil })
	plan, err := w.orch.PlanConnectorUpdate(ctx, adminP(), nil, old.ID, ConnectorPlanIn{Image: req.Image, SupportsLifecycle: true})
	must(t, err)
	req.SettingsRevision = plan.SettingsRevision
	w.orch.upgrading.Store(true)
	queued, err := w.orch.UpdateConnectorInstall(ctx, adminP(), nil, old.ID, req)
	must(t, err)
	if queued.Lifecycle == nil || queued.LastLifecycle != nil {
		t.Fatalf("new upgrade should supersede the rollback: active = %+v, terminal = %+v", queued.Lifecycle, queued.LastLifecycle)
	}
	w.orch.upgrading.Store(false)
	w.orch.jobs.Wake()
	waitConnectorLifecycle(t, w, queued.Lifecycle.RunID, connectorlifecycle.Done)
	view, err = w.orch.ConnectorInstallOf(ctx, adminP(), nil, old.ID)
	must(t, err)
	if view.Lifecycle != nil || view.LastLifecycle == nil || view.LastLifecycle.Status != "completed" ||
		view.LastLifecycle.RunID != queued.Lifecycle.RunID || view.Version != "2.0.0" {
		t.Fatalf("new outcome = %+v, active = %+v, version = %s", view.LastLifecycle, view.Lifecycle, view.Version)
	}
}

func TestConnectorLifecycleUpgradeUnknownKeepsPause(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newConnWorld(t)
	old, req, _ := lifecycleUpgradeInput(t, w, false)
	w.ctlFake.Locked(func() { w.ctlFake.Err = map[string]error{"Wait": errors.New("worker response lost")} })
	run, err := w.orch.startConnectorUpgradeLifecycle(ctx, adminP(), nil, old.ID, req)
	must(t, err)
	result := waitConnectorLifecycle(t, w, run.ID, connectorlifecycle.Attention)
	if len(result.Attempts) != 2 || result.Attempts[1].Status != connectorlifecycle.Unknown {
		t.Fatalf("uncertain attempts = %+v", result.Attempts)
	}
	w.wait(t, Job{ID: result.Attempts[1].JobID})
	w.orch.reconcileConnectorLifecycle(ctx)
	if _, err := w.orch.retryConnectorUpgrade(ctx, adminP(), nil, old.ID, run.ID, result.Generation); !errors.Is(err, connectorlifecycle.ErrUnsafeRetry) {
		t.Fatalf("unsafe upgrade retry: %v", err)
	}
	if err := w.orch.ConnectorHealthy(ctx, old.ID); !errors.Is(err, errConnectorLifecycleActive) {
		t.Fatalf("uncertain upgrade resumed serving: %v", err)
	}
	if _, err := connectorsnapshot.New(w.st.ConnectorUpgradeSnapshots).Load(ctx, run.ID, old.ID); err != nil {
		t.Fatalf("uncertain upgrade lost its snapshot: %v", err)
	}
}

func TestConnectorLifecycleUpgradeChecksCredentialsBeforeFreeze(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newConnWorld(t)
	old, req, next := lifecycleUpgradeInput(t, w, false)
	must(t, w.st.Connectors.Create(ctx, store.Connector{
		ID: "account", Kind: connectorKindPrefix + old.ID, Name: "Account", Settings: `{"name":"Account","settings":{"token":"old"}}`, CreatedAt: time.Now(),
	}))
	if _, err := w.orch.startConnectorUpgradeLifecycle(ctx, adminP(), nil, old.ID, req); err == nil || !strings.Contains(err.Error(), "settings changed") {
		t.Fatalf("stale review: %v", err)
	}
	plan, err := w.orch.PlanConnectorUpdate(ctx, adminP(), nil, old.ID, ConnectorPlanIn{Image: req.Image, SupportsLifecycle: true})
	must(t, err)
	req.SettingsRevision = plan.SettingsRevision
	next = strings.Replace(next, "label: Account name\n        type: text", "label: Account name\n        type: text\n        required: true", 1)
	w.x.release(req.Image, req.Digest, []byte(next))
	if _, err := w.orch.startConnectorUpgradeLifecycle(ctx, adminP(), nil, old.ID, req); err == nil || !strings.Contains(err.Error(), "Account name") {
		t.Fatalf("credential validation: %v", err)
	}
	must(t, w.orch.ConnectorHealthy(ctx, old.ID))
	if pauses, err := w.orch.jobs.Pauses(ctx); err != nil || len(pauses) != 0 {
		t.Fatalf("rejected upgrade disturbed the active connector: %+v, %v", pauses, err)
	}
}

func TestConnectorLifecycleUpgradeHealthFailureRestartsPreviousVersion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newConnWorld(t)
	old, req, _ := lifecycleUpgradeInput(t, w, false)
	w.x.mu.Lock()
	w.x.sick = func(image string) bool { return strings.HasSuffix(image, "@"+req.Digest) }
	w.x.mu.Unlock()
	run, err := w.orch.startConnectorUpgradeLifecycle(ctx, adminP(), nil, old.ID, req)
	must(t, err)
	result := waitConnectorLifecycle(t, w, run.ID, connectorlifecycle.Abandoned)
	if a := result.Attempts; len(a) != 4 || a[2].StepID != connectorActivateRuntime || a[2].Status != connectorlifecycle.Failed ||
		a[3].StepID != connectorlifecycle.RollbackStepID || a[3].Status != connectorlifecycle.Succeeded {
		t.Fatalf("health rollback attempts = %+v", a)
	}
	in, err := w.orch.extconn.Get(ctx, old.ID)
	must(t, err)
	if in.Digest != old.Digest {
		t.Fatalf("rollback selected digest %q", in.Digest)
	}
	must(t, w.orch.ConnectorHealthy(ctx, old.ID))
}

func TestConnectorLifecycleUpgradeRejectsPublicInternet(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newConnWorld(t)
	old, req, next := lifecycleUpgradeInput(t, w, false)
	next = strings.Replace(next, "upgrade:\n    permissions: []", "upgrade:\n    permissions: [public_internet]\n    reversible: true", 1)
	w.x.release(req.Image, req.Digest, []byte(next))
	if _, err := w.orch.startConnectorUpgradeLifecycle(ctx, adminP(), nil, old.ID, req); err == nil || !strings.Contains(err.Error(), "outbound access") {
		t.Fatalf("public-internet upgrade: %v", err)
	}
	must(t, w.orch.ConnectorHealthy(ctx, old.ID))
}

func TestConnectorLifecycleUpgradePublicTargetReadinessDoesNotRollBack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newConnWorld(t)
	old, req, next := lifecycleUpgradeInput(t, w, false)
	next = strings.Replace(next, "permissions: [storage, private_listener]", "permissions: [storage, private_listener, public_internet]", 1)
	w.x.release(req.Image, req.Digest, []byte(next))
	if _, err := w.orch.startConnectorUpgradeLifecycle(ctx, adminP(), nil, old.ID, req); err == nil {
		t.Fatal("target active public internet lacked its separate approval")
	}
	req.Approved = []string{connectorPublicApproval("active")}
	w.x.mu.Lock()
	w.x.sick = func(image string) bool { return strings.HasSuffix(image, "@"+req.Digest) }
	w.x.mu.Unlock()
	run, err := w.orch.startConnectorUpgradeLifecycle(ctx, adminP(), nil, old.ID, req)
	must(t, err)
	result := waitConnectorLifecycle(t, w, run.ID, connectorlifecycle.Attention)
	if a := result.Attempts; len(a) != 3 || a[2].StepID != connectorActivateRuntime || a[2].Status != connectorlifecycle.Unknown {
		t.Fatalf("public activation attempts = %+v", a)
	}
	w.wait(t, Job{ID: result.Attempts[2].JobID})
	w.orch.reconcileConnectorLifecycle(ctx)
	if _, err := w.orch.retryConnectorUpgrade(ctx, adminP(), nil, old.ID, run.ID, result.Generation); !errors.Is(err, connectorlifecycle.ErrUnsafeRetry) {
		t.Fatalf("public activation retry: %v", err)
	}
	in, err := w.orch.extconn.Get(ctx, old.ID)
	must(t, err)
	if in.Digest != req.Digest {
		t.Fatalf("unverified target was replaced by %q", in.Digest)
	}
}

func TestConnectorLifecycleUpgradePublicRollbackReadinessNeedsRecovery(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newConnWorld(t)
	old, req, _ := lifecycleUpgradeInput(t, w, true)
	w.ctlFake.Locked(func() { w.ctlFake.ExitCode = 2 })
	w.x.mu.Lock()
	w.x.sick = func(image string) bool { return strings.HasSuffix(image, "@"+old.Digest) }
	w.x.mu.Unlock()
	started, err := w.orch.startConnectorUpgradeLifecycle(ctx, adminP(), nil, old.ID, req)
	must(t, err)
	for range 500 {
		run, err := w.orch.connectorLifecycle.Get(ctx, started.ID)
		must(t, err)
		if run.Status == connectorlifecycle.Attention && len(run.Attempts) == 3 {
			last := run.Attempts[2]
			if last.StepID != connectorlifecycle.RollbackStepID || last.Status != connectorlifecycle.Unknown {
				t.Fatalf("rollback readiness outcome = %+v", last)
			}
			w.wait(t, Job{ID: last.JobID})
			if _, err := w.orch.retryConnectorUpgrade(ctx, adminP(), nil, old.ID, run.ID, run.Generation); !errors.Is(err, connectorlifecycle.ErrUnsafeRetry) {
				t.Fatalf("uncertain public rollback retry: %v", err)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("public rollback did not retain an unresolved readiness result")
}
