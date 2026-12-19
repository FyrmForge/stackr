package service

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/extmanifest"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connectorlifecycle"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

func lifecycleManifestBase(base []byte) string {
	s := strings.Replace(string(base), "contract: 1", "contract: 2", 1)
	beforeNetwork, networkAndRun, hasNetwork := strings.Cut(s, "network:\n")
	_, run, hasRun := strings.Cut(networkAndRun, "run:\n")
	if !hasNetwork || !hasRun {
		panic("expected network section followed by run section in connector fixture")
	}
	return beforeNetwork + "run:\n" + run
}

func removalInstall(t *testing.T, w *connWorld, org *string, remove string) store.ConnectorInstall {
	t.Helper()
	base := xManifest("1.0.0")
	if org != nil {
		base = xOrgManifest("1.0.0")
	}
	manifest := lifecycleManifestBase(base) + `
lifecycle:
  active:
    command: [connector, serve]
    permissions: []
` + remove
	in, err := w.orch.extconn.Create(context.Background(), store.ConnectorInstall{
		OrgID: org, Name: "example-dns", Label: "Example DNS", Image: "localhost:5000/acme/lifecycle:1", Digest: dg("a"),
		Manifest: manifest, NodeID: w.ctl.ID, Port: 8080, MemoryMB: 128, CPULimit: 0.5,
	})
	must(t, err)
	m, err := extmanifest.ParseWithLifecycle([]byte(in.Manifest), w.orch.builtinKind)
	must(t, err)
	must(t, w.orch.addInstallKind(in, m))
	must(t, w.orch.extconn.KVPut(context.Background(), in.ID, "key", []byte("retained")))
	return in
}

func waitConnectorLifecycle(t *testing.T, w *connWorld, id, status string) store.ConnectorLifecycleRun {
	t.Helper()
	ctx := context.Background()
	for range 500 {
		run, err := w.orch.connectorLifecycle.Get(ctx, id)
		must(t, err)
		if run.Status == status {
			return run
		}
		time.Sleep(10 * time.Millisecond)
	}
	run, _ := w.orch.connectorLifecycle.Get(ctx, id)
	t.Fatalf("removal status = %q, want %q (error %q)", run.Status, status, run.Error)
	return store.ConnectorLifecycleRun{}
}

func removeLifecycleForTest(ctx context.Context, w *connWorld, id string) (store.ConnectorLifecycleRun, error) {
	plan, err := w.orch.PlanConnectorRemoval(ctx, adminP(), nil, id)
	if err != nil {
		return store.ConnectorLifecycleRun{}, err
	}
	var approvals []string
	for _, permission := range plan.Permissions {
		approvals = append(approvals, permission.Name)
	}
	view, err := w.orch.StartConnectorRemoval(ctx, adminP(), nil, id, ConnectorRemovalIn{Revision: plan.Revision, Approved: approvals})
	if err != nil {
		return store.ConnectorLifecycleRun{}, err
	}
	return w.orch.connectorLifecycle.Get(ctx, view.RunID)
}

func TestConnectorLifecycleRemovalReviewRequiresStageApprovalAndCurrentSettings(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newConnWorld(t)
	in := removalInstall(t, w, nil, `  remove:
    permissions: [public_internet]
    steps:
      - id: cleanup
        name: Clean up provider state
        command: [connector, cleanup]
`)
	if _, err := w.orch.PlanConnectorRemoval(ctx, adminP(), nil, in.ID); err == nil {
		t.Fatal("removal review widened the existing grant")
	}
	m, err := w.orch.parseStored(in)
	must(t, err)
	must(t, w.orch.extconn.SetGrants(ctx, in.ID, grantsOf(in.ID, m)))
	plan, err := w.orch.PlanConnectorRemoval(ctx, adminP(), nil, in.ID)
	must(t, err)
	if !plan.PublicInternet || len(plan.Permissions) != 1 || plan.Permissions[0].Name != connectorPublicApproval("remove") {
		t.Fatalf("removal egress review = %+v", plan)
	}
	req := ConnectorRemovalIn{Revision: plan.Revision, Approved: []string{connectorPublicApproval("active")}}
	if _, err := w.orch.StartConnectorRemoval(ctx, adminP(), nil, in.ID, req); err == nil {
		t.Fatal("active-stage review approved public internet during removal")
	}
	req.Approved = []string{connectorPublicApproval("remove")}
	removalAccount(t, w, in, "new-account", `{"token":"owned"}`)
	if _, err := w.orch.StartConnectorRemoval(ctx, adminP(), nil, in.ID, req); err == nil {
		t.Fatal("stale removal review was accepted after an account was created")
	}
	if _, ok := w.orch.kinds.Entry(connectorKindPrefix + in.ID); !ok {
		t.Fatal("rejected removal disturbed the active connector")
	}
}

func TestConnectorLifecycleRemovalRetainsStateUntilConfirmed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newConnWorld(t)
	in := removalInstall(t, w, nil, `  remove:
    permissions: []
    steps:
      - id: first
        name: First cleanup step
        command: [connector, first]
      - id: second
        name: Second cleanup step
        command: [connector, second]
`)
	if _, conflict := errs.IsConflict(w.orch.RemoveConnectorInstall(ctx, adminP(), nil, in.ID)); !conflict {
		t.Fatal("legacy removal accepted a lifecycle manifest")
	}
	w.ctlFake.Locked(func() { w.ctlFake.Err = map[string]error{"RemoveNetwork": errors.New("node temporarily unavailable")} })
	start, err := removeLifecycleForTest(ctx, w, in.ID)
	must(t, err)
	run := waitConnectorLifecycle(t, w, start.ID, connectorlifecycle.Attention)
	if len(run.Attempts) != 4 || run.Attempts[0].StepID != connectorStopServing || run.Attempts[1].StepID != "first" ||
		run.Attempts[2].StepID != "second" || run.Attempts[2].Status != connectorlifecycle.Succeeded || run.Attempts[3].StepID != connectorRemoveRuntime {
		t.Fatalf("unexpected attempts: %+v", run.Attempts)
	}
	if got := w.wait(t, Job{ID: run.Attempts[3].JobID}); got.State != job.Failed {
		t.Fatalf("local removal job = %s", got.State)
	}
	if _, ok := w.orch.kinds.Entry(connectorKindPrefix + in.ID); ok {
		t.Error("removal advertised normal capabilities")
	}
	if _, _, err := w.orch.CallInstall(ctx, in.ID, "GET", "/healthz", nil); !errors.Is(err, errConnectorLifecycleActive) {
		t.Errorf("active connector call during removal: %v", err)
	}
	if _, err := w.orch.MoveConnector(ctx, adminP(), nil, in.ID, "w1"); !errors.Is(err, errConnectorLifecycleActive) {
		t.Errorf("move during removal: %v", err)
	}
	apiCtx := WithConnectorNetwork(WithConnectorNode(ctx, w.ctl.ID), in.ID)
	req := httptest.NewRequestWithContext(apiCtx, "GET", "/v1/kv/key", nil)
	req.Header.Set("Authorization", "Bearer "+in.Token)
	res := httptest.NewRecorder()
	w.orch.ConnectorAPI().ServeHTTP(res, req)
	if res.Code != http.StatusForbidden {
		t.Errorf("normal connector token during removal: %d", res.Code)
	}
	if value, err := w.orch.extconn.KVGet(ctx, in.ID, "key"); err != nil || string(value) != "retained" {
		t.Fatalf("cleanup data = %q, %v", value, err)
	}
	pauses, err := w.orch.jobs.Pauses(ctx)
	must(t, err)
	if len(pauses) != 1 || pauses[0].OperationID != run.ID {
		t.Fatalf("pause = %+v", pauses)
	}
	w.ctlFake.Locked(func() { delete(w.ctlFake.Err, "RemoveNetwork") })
	_, err = w.orch.retryConnectorRemoval(ctx, adminP(), nil, in.ID, run.ID, run.Generation)
	must(t, err)
	if _, err := w.orch.retryConnectorRemoval(ctx, adminP(), nil, in.ID, run.ID, run.Generation); !errors.Is(err, jobs.ErrPauseChanged) && !errors.Is(err, errs.ErrNotFound) {
		t.Errorf("stale retry: %v", err)
	}
	completed := waitConnectorLifecycle(t, w, run.ID, connectorlifecycle.Done)
	if attempts := completed.Attempts; len(attempts) != 5 || attempts[4].StepID != connectorRemoveRuntime || attempts[4].Number != 2 {
		t.Fatalf("retry replayed a completed step: %+v", attempts)
	}
	if _, err := w.orch.extconn.Get(ctx, in.ID); !errors.Is(err, errs.ErrNotFound) {
		t.Errorf("confirmed cleanup left the install: %v", err)
	}
	if pauses, err := w.orch.jobs.Pauses(ctx); err != nil || len(pauses) != 0 {
		t.Errorf("confirmed cleanup left the pause: %+v, %v", pauses, err)
	}
	events, err := w.orch.SecurityLog(ctx, SecurityFilter{Action: securitylog.ConnectorRemove, TargetID: in.ID})
	must(t, err)
	if len(events) != 1 || events[0].ActorID != adminP().User.ID {
		t.Errorf("removal audit = %+v", events)
	}
}

func TestConnectorLifecycleRemovalDoesNotReplayUnsafeStep(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newConnWorld(t)
	w.ctlFake.Locked(func() { w.ctlFake.ExitCode = 2 })
	in := removalInstall(t, w, nil, `  remove:
    permissions: []
    steps:
      - id: retire
        name: Retire provider identity
        command: [connector, retire]
`)
	run, err := removeLifecycleForTest(ctx, w, in.ID)
	must(t, err)
	run = waitConnectorLifecycle(t, w, run.ID, connectorlifecycle.Attention)
	if len(run.Attempts) != 2 || run.Attempts[1].StepID != "retire" {
		t.Fatalf("attempts = %+v", run.Attempts)
	}
	w.wait(t, Job{ID: run.Attempts[1].JobID})
	if _, err := w.orch.retryConnectorRemoval(ctx, adminP(), nil, in.ID, run.ID, run.Generation); !errors.Is(err, connectorlifecycle.ErrUnsafeRetry) {
		t.Fatalf("unsafe retry: %v", err)
	}
	w.orch.reconcileConnectorLifecycle(ctx)
	still, err := w.orch.connectorLifecycle.Get(ctx, run.ID)
	must(t, err)
	if still.Status != connectorlifecycle.Attention || len(still.Attempts) != 2 {
		t.Errorf("reconcile replayed unsafe work: %+v", still.Attempts)
	}
}

func TestConnectorLifecycleRemovalRecoversInterruptedJob(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newConnWorld(t)
	w.orch.upgrading.Store(true) // let the test persist the state left at the restart boundary
	org := orgB(t, w)
	in := removalInstall(t, w, &org, "")
	step := store.ConnectorLifecycleStep{ID: "retire", Name: "Retire provider identity"}
	run, err := w.orch.queueConnectorLifecycle(ctx, store.ConnectorLifecycleRun{
		ID: in.ID, InstallID: in.ID, Stage: connectorlifecycle.Remove, Image: in.Image, ImageDigest: in.Digest,
		Manifest: in.Manifest, SettingsRevision: connectorRuntimeRevision(in), Steps: []store.ConnectorLifecycleStep{step},
	}, step, "", connectorLifecycleStart{})
	must(t, err)
	j, err := w.orch.jobRows.Get(ctx, run.Attempts[0].JobID)
	must(t, err)
	j, err = w.orch.jobRows.Start(ctx, j)
	must(t, err)
	_, err = w.orch.connectorLifecycle.Begin(ctx, run.ID, run.Generation, j.ID)
	must(t, err)
	// The queue recovers the job before the service reconciles the run.
	must(t, w.orch.jobRows.Finish(ctx, j, job.Failed, "step interrupted"))
	w.orch.reconcileConnectorLifecycle(ctx)
	run = waitConnectorLifecycle(t, w, run.ID, connectorlifecycle.Attention)
	if len(run.Attempts) != 1 || run.Attempts[0].Status != connectorlifecycle.Unknown {
		t.Fatalf("interrupted attempt = %+v", run.Attempts)
	}
	if _, err := w.orch.retryConnectorRemoval(ctx, ownerP(org), &org, in.ID, run.ID, run.Generation); !errors.Is(err, connectorlifecycle.ErrUnsafeRetry) {
		t.Fatalf("interrupted unsafe retry: %v", err)
	}
	if pauses, err := w.orch.jobs.Pauses(ctx); err != nil || len(pauses) != 1 || pauses[0].JobID != j.ID {
		t.Errorf("interrupted removal pause = %+v, %v", pauses, err)
	}
	if err := w.orch.DeleteOrg(ctx, org); !errors.Is(err, errConnectorLifecycleActive) {
		t.Errorf("org deletion could cascade an interrupted cleanup: %v", err)
	}
}
