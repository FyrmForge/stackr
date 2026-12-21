package service

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connectorlifecycle"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

func installLifecycleForTest(ctx context.Context, w *connWorld, in ConnectorInstallIn) (store.ConnectorLifecycleRun, error) {
	in.SupportsLifecycle = true
	view, err := w.orch.InstallConnector(ctx, adminP(), in)
	if err != nil {
		return store.ConnectorLifecycleRun{}, err
	}
	return w.orch.connectorLifecycle.Get(ctx, view.Lifecycle.RunID)
}

func lifecycleInstallInput(t *testing.T, w *connWorld, retrySafe string) ConnectorInstallIn {
	t.Helper()
	x := xsetup(t, w)
	manifest := lifecycleManifestBase(xManifest("1.0.0")) + `
lifecycle:
  install:
    permissions: []
    steps:
      - id: prepare
        name: Prepare connector
        command: [connector, prepare]
        retry_safe: ` + retrySafe + `
  active:
    command: [connector, active]
    permissions: [storage, private_listener]
  remove:
    permissions: []
    steps:
      - id: cleanup
        name: Remove prepared state
        command: [connector, cleanup]
`
	image, digest := "ghcr.io/acme/dns:1", dg("a")
	x.release(image, digest, []byte(manifest))
	return ConnectorInstallIn{Image: image, Digest: digest}
}

func TestConnectorLifecycleInstallRetryAndActivate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newConnWorld(t)
	input := lifecycleInstallInput(t, w, "true")
	if _, err := w.orch.InstallConnector(ctx, adminP(), input); err == nil {
		t.Fatal("legacy client accepted contract 2")
	}
	w.ctlFake.Locked(func() { w.ctlFake.ExitCode = 2 })
	start, err := installLifecycleForTest(ctx, w, input)
	must(t, err)
	run := waitConnectorLifecycle(t, w, start.ID, connectorlifecycle.Attention)
	w.wait(t, Job{ID: run.Attempts[0].JobID})
	if len(run.Attempts) != 1 || run.Attempts[0].StepID != "prepare" || run.Attempts[0].Status != connectorlifecycle.Failed {
		t.Fatalf("install attempts = %+v", run.Attempts)
	}
	if _, ok := w.orch.kinds.Entry(connectorKindPrefix + run.InstallID); ok {
		t.Fatal("incomplete installation advertised a connector kind")
	}
	if err := w.orch.EnsureConnector(ctx, run.InstallID); !errors.Is(err, errConnectorLifecycleActive) {
		t.Fatalf("ordinary reconcile reached incomplete runtime: %v", err)
	}
	w.ctlFake.Locked(func() { w.ctlFake.ExitCode = 0 })
	_, err = w.orch.retryConnectorInstall(ctx, adminP(), nil, run.InstallID, run.ID, run.Generation)
	must(t, err)
	complete := waitConnectorLifecycle(t, w, run.ID, connectorlifecycle.Done)
	if a := complete.Attempts; len(a) != 3 || a[1].StepID != "prepare" || a[1].Number != 2 || a[2].StepID != connectorActivateRuntime {
		t.Fatalf("completed attempts = %+v", a)
	}
	if _, _, err := w.orch.CallInstall(ctx, run.InstallID, "GET", "/healthz", nil); err != nil {
		t.Fatalf("active install health: %v", err)
	}
	w.orch.registerInstalledKinds(ctx)
	if _, ok := w.orch.kinds.Entry(connectorKindPrefix + run.InstallID); !ok {
		t.Fatal("activated installation did not advertise its kind")
	}
	var specs []docker.ContainerSpec
	w.ctlFake.Locked(func() { specs = slices.Clone(w.ctlFake.Specs) })
	if !slices.ContainsFunc(specs, func(spec docker.ContainerSpec) bool {
		return spec.Name == connectorName(run.InstallID) && slices.Equal(spec.Entrypoint, []string{"connector"}) && slices.Equal(spec.Cmd, []string{"active"})
	}) {
		t.Fatal("activation did not run the reviewed active command")
	}
}

func TestConnectorLifecycleRemovePartialInstall(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newConnWorld(t)
	input := lifecycleInstallInput(t, w, "false")
	w.ctlFake.Locked(func() { w.ctlFake.ExitCode = 2 })
	start, err := installLifecycleForTest(ctx, w, input)
	must(t, err)
	run := waitConnectorLifecycle(t, w, start.ID, connectorlifecycle.Attention)
	w.wait(t, Job{ID: run.Attempts[0].JobID})
	if _, err := w.orch.retryConnectorInstall(ctx, adminP(), nil, run.InstallID, run.ID, run.Generation); !errors.Is(err, connectorlifecycle.ErrUnsafeRetry) {
		t.Fatalf("unsafe initial step retry: %v", err)
	}
	w.ctlFake.Locked(func() { w.ctlFake.ExitCode = 0 })
	remove, err := removeLifecycleForTest(ctx, w, run.InstallID)
	must(t, err)
	prior := waitConnectorLifecycle(t, w, run.ID, connectorlifecycle.Abandoned)
	if len(prior.Attempts) != 1 {
		t.Fatalf("abandoned setup replayed: %+v", prior.Attempts)
	}
	completed := waitConnectorLifecycle(t, w, remove.ID, connectorlifecycle.Done)
	if a := completed.Attempts; len(a) != 3 || a[1].StepID != "cleanup" {
		t.Fatalf("partial install cleanup = %+v", a)
	}
	if _, err := w.orch.extconn.Get(ctx, run.InstallID); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("partial installation retained after confirmed removal: %v", err)
	}
}

func TestConnectorLifecycleInstallRequiresHealthBeforeActivation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newConnWorld(t)
	input := lifecycleInstallInput(t, w, "true")
	w.x.mu.Lock()
	w.x.sick = func(string) bool { return true }
	w.x.mu.Unlock()
	start, err := installLifecycleForTest(ctx, w, input)
	must(t, err)
	run := waitConnectorLifecycle(t, w, start.ID, connectorlifecycle.Attention)
	if a := run.Attempts; len(a) != 2 || a[0].Status != connectorlifecycle.Succeeded ||
		a[1].StepID != connectorActivateRuntime || a[1].Status != connectorlifecycle.Failed {
		t.Fatalf("failed activation attempts = %+v", a)
	}
	w.wait(t, Job{ID: run.Attempts[1].JobID})
	activated, err := w.orch.connectorLifecycle.Activated(ctx, run.InstallID)
	must(t, err)
	if activated {
		t.Fatal("health failure was persisted as an active installation")
	}
	w.orch.registerInstalledKinds(ctx)
	if _, ok := w.orch.kinds.Entry(connectorKindPrefix + run.InstallID); ok {
		t.Fatal("unhealthy candidate advertised capabilities on a registration pass")
	}
	containers, err := w.orch.connectorContainers(ctx, run.InstallID, w.ctl.ID)
	must(t, err)
	if len(containers) != 0 {
		t.Fatal("unhealthy candidate remained running")
	}
	w.x.mu.Lock()
	w.x.sick = nil
	w.x.mu.Unlock()
	_, err = w.orch.retryConnectorInstall(ctx, adminP(), nil, run.InstallID, run.ID, run.Generation)
	must(t, err)
	complete := waitConnectorLifecycle(t, w, run.ID, connectorlifecycle.Done)
	if a := complete.Attempts; len(a) != 3 || a[2].StepID != connectorActivateRuntime || a[2].Number != 2 {
		t.Fatalf("retry reran a completed provider step: %+v", a)
	}
}

func TestConnectorLifecycleInstallPublicReadinessRequiresReconciliation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newConnWorld(t)
	in := lifecycleInstallInput(t, w, "true")
	w.x.mu.Lock()
	manifest := string(w.x.manifests[in.Digest])
	w.x.sick = func(string) bool { return true }
	w.x.mu.Unlock()
	manifest = strings.Replace(manifest, "[storage, private_listener]", "[storage, private_listener, public_internet]", 1)
	w.x.release(in.Image, in.Digest, []byte(manifest))
	in.Approved = []string{connectorPublicApproval("active")}

	start, err := installLifecycleForTest(ctx, w, in)
	must(t, err)
	run := waitConnectorLifecycle(t, w, start.ID, connectorlifecycle.Attention)
	attempt := run.Attempts[len(run.Attempts)-1]
	if attempt.StepID != connectorActivateRuntime || attempt.Status != connectorlifecycle.Unknown {
		t.Fatalf("public readiness result = %+v", attempt)
	}
	if finished := w.wait(t, Job{ID: attempt.JobID}); finished.State != job.Failed {
		t.Fatalf("activation job finished as %q", finished.State)
	}
	view, err := w.orch.ConnectorInstallOf(ctx, adminP(), nil, run.InstallID)
	must(t, err)
	if view.Lifecycle == nil || view.Lifecycle.CanRetry || !view.Lifecycle.CanResume {
		t.Fatalf("public readiness recovery options = %+v", view.Lifecycle)
	}
	if _, err := w.orch.RetryConnectorLifecycle(ctx, adminP(), nil, run.InstallID, run.ID, run.Generation); !errors.Is(err, connectorlifecycle.ErrUnsafeRetry) {
		t.Fatalf("ordinary retry after uncertain public readiness: %v", err)
	}
	w.x.mu.Lock()
	w.x.sick = nil
	w.x.mu.Unlock()
	_, err = w.orch.ResumeConnectorLifecycle(ctx, adminP(), nil, run.InstallID, ConnectorRecoveryIn{
		RunID: run.ID, JobID: attempt.JobID, Generation: run.Generation, Evidence: "Checked the provider events for this account.",
	})
	must(t, err)
	waitConnectorLifecycle(t, w, run.ID, connectorlifecycle.Done)
}
