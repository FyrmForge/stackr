package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connectorlifecycle"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

func needsConnectorRemovalRecovery(t *testing.T, w *connWorld, withAccounts bool) (store.ConnectorInstall, store.ConnectorLifecycleRun, connectorRecoveryRequest) {
	t.Helper()
	ctx := context.Background()
	in := removalInstall(t, w, nil, `  remove:
    permissions: []
    steps:
      - id: retire
        name: Retire identity
        command: [connector, retire]
`)
	if withAccounts {
		for _, account := range []store.Connector{
			{ID: "managed-account", Name: "Managed", Kind: connectorKindPrefix + in.ID, Settings: `{"name":"Managed","settings":{}}`, CreatedAt: time.Now()},
			{ID: "unrelated-account", Name: "Unrelated", Kind: "some-other-connector", Settings: `{}`, CreatedAt: time.Now()},
		} {
			must(t, w.st.Connectors.Create(ctx, account))
		}
	}
	w.ctlFake.Locked(func() { w.ctlFake.Err = map[string]error{"Wait": errors.New("worker response lost")} })
	started, err := removeLifecycleForTest(ctx, w, in.ID)
	must(t, err)
	run := waitConnectorLifecycle(t, w, started.ID, connectorlifecycle.Attention)
	if a := run.Attempts; len(a) != 2 || a[1].StepID != "retire" || a[1].Status != connectorlifecycle.Unknown {
		t.Fatalf("uncertain removal attempts = %+v", a)
	}
	w.wait(t, Job{ID: run.Attempts[1].JobID})
	return in, run, connectorRecoveryRequest{RunID: run.ID, JobID: run.Attempts[1].JobID, Generation: run.Generation, Evidence: "incident-42"}
}

func TestConnectorLifecycleConfirmProviderStepWithoutReplay(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newConnWorld(t)
	in, run, req := needsConnectorRemovalRecovery(t, w, false)
	if _, err := w.orch.confirmConnectorLifecycleStep(ctx, nil, nil, in.ID, req); !errors.Is(err, errs.ErrRefused) {
		t.Fatalf("unauthorized confirmation: %v", err)
	}
	mismatch := req
	mismatch.JobID = run.Attempts[0].JobID
	if _, err := w.orch.confirmConnectorLifecycleStep(ctx, adminP(), nil, in.ID, mismatch); !errors.Is(err, jobs.ErrPauseChanged) {
		t.Fatalf("confirmation of a previous step: %v", err)
	}
	withoutEvidence := req
	withoutEvidence.Evidence = ""
	if _, err := w.orch.confirmConnectorLifecycleStep(ctx, adminP(), nil, in.ID, withoutEvidence); err == nil {
		t.Fatal("confirmation accepted no evidence reference")
	}
	confirmed, err := w.orch.confirmConnectorLifecycleStep(ctx, adminP(), nil, in.ID, req)
	must(t, err)
	if a := confirmed.Attempts[1]; a.Status != connectorlifecycle.Unknown || a.Recovery == nil ||
		a.Recovery.Decision != connectorlifecycle.ConfirmedStep || a.Recovery.Evidence != req.Evidence {
		t.Fatalf("confirmation rewrote or lost original uncertainty: %+v", a)
	}
	finished := waitConnectorLifecycle(t, w, run.ID, connectorlifecycle.Done)
	if len(finished.Attempts) != 3 || finished.Attempts[2].StepID != connectorRemoveRuntime {
		t.Fatalf("confirmation replayed provider work: %+v", finished.Attempts)
	}
	if _, err := w.orch.confirmConnectorLifecycleStep(ctx, adminP(), nil, in.ID, req); err == nil {
		t.Fatal("duplicate confirmation succeeded")
	}
	events, err := w.orch.SecurityLog(ctx, SecurityFilter{Action: connectorReconcileAction, TargetID: in.ID})
	must(t, err)
	if len(events) != 1 || events[0].ActorID != adminP().User.ID || strings.Contains(events[0].Detail, req.Evidence) {
		t.Errorf("confirmation audit = %+v", events)
	}
}

func TestConnectorLifecycleForceRemovalRetainsStateUntilLocalCleanup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newConnWorld(t)
	in, run, req := needsConnectorRemovalRecovery(t, w, true)
	w.ctlFake.Locked(func() { w.ctlFake.Err["RemoveNetwork"] = errors.New("bridge still busy") })
	forced, err := w.orch.forceConnectorRemoval(ctx, adminP(), nil, in.ID, req)
	must(t, err)
	w.wait(t, Job{ID: forced.Attempts[2].JobID})
	incomplete := waitConnectorLifecycle(t, w, run.ID, connectorlifecycle.Attention)
	if a := incomplete.Attempts; len(a) != 3 || a[1].Recovery == nil || a[1].Recovery.Decision != connectorlifecycle.ForceRemoval ||
		a[2].StepID != connectorlifecycle.ForceRemoveStepID || a[2].Status != connectorlifecycle.Failed {
		t.Fatalf("force removal attempts = %+v", a)
	}
	value, err := w.orch.extconn.KVGet(ctx, in.ID, "key")
	must(t, err)
	if string(value) != "retained" {
		t.Fatal("unconfirmed local cleanup discarded the connector's state")
	}
	_, err = w.st.Connectors.Get(ctx, "managed-account")
	must(t, err)
	pauses, err := w.orch.jobs.Pauses(ctx)
	must(t, err)
	if len(pauses) != 1 || pauses[0].JobID != incomplete.Attempts[2].JobID {
		t.Fatalf("unconfirmed force cleanup lost its pause: %+v", pauses)
	}
	if _, err := w.orch.forceConnectorRemoval(ctx, adminP(), nil, in.ID, req); !errors.Is(err, jobs.ErrPauseChanged) {
		t.Fatalf("stale force request: %v", err)
	}
	w.ctlFake.Locked(func() { delete(w.ctlFake.Err, "RemoveNetwork") })
	retry := connectorRecoveryRequest{RunID: run.ID, JobID: incomplete.Attempts[2].JobID, Generation: incomplete.Generation, Evidence: "incident-43"}
	_, err = w.orch.forceConnectorRemoval(ctx, adminP(), nil, in.ID, retry)
	must(t, err)
	done := waitConnectorLifecycle(t, w, run.ID, connectorlifecycle.Abandoned)
	if a := done.Attempts; len(a) != 4 || a[1].Status != connectorlifecycle.Unknown || a[3].StepID != connectorlifecycle.ForceRemoveStepID || a[3].Number != 2 {
		t.Fatalf("force removal replayed provider cleanup: %+v", a)
	}
	if _, err := w.orch.extconn.Get(ctx, in.ID); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("confirmed force removal retained install: %v", err)
	}
	if _, err := w.st.Connectors.Get(ctx, "managed-account"); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("confirmed force removal retained the installation's account: %v", err)
	}
	_, err = w.st.Connectors.Get(ctx, "unrelated-account")
	must(t, err)
	pauses, err = w.orch.jobs.Pauses(ctx)
	must(t, err)
	if len(pauses) != 0 {
		t.Fatalf("finished force cleanup kept its pause: %+v", pauses)
	}
	events, err := w.orch.SecurityLog(ctx, SecurityFilter{Action: connectorForceDoneAction, TargetID: in.ID})
	must(t, err)
	if len(events) != 1 || events[0].ActorID != adminP().User.ID || !strings.Contains(events[0].Detail, "provider_cleanup=abandoned") {
		t.Errorf("terminal force audit = %+v", events)
	}
}

func TestConnectorLifecycleReconciledRuntimeStillRequiresReadiness(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newConnWorld(t)
	old, req, next := lifecycleUpgradeInput(t, w, false)
	next = strings.Replace(next, "permissions: [storage, private_listener]", "permissions: [storage, private_listener, public_internet]", 1)
	w.x.release(req.Image, req.Digest, []byte(next))
	req.Approved = []string{connectorPublicApproval("active")}
	w.x.mu.Lock()
	w.x.sick = func(image string) bool { return strings.HasSuffix(image, "@"+req.Digest) }
	w.x.mu.Unlock()
	upgraded, err := w.orch.startConnectorUpgradeLifecycle(ctx, adminP(), nil, old.ID, req)
	must(t, err)
	run := waitConnectorLifecycle(t, w, upgraded.ID, connectorlifecycle.Attention)
	last := run.Attempts[len(run.Attempts)-1]
	w.wait(t, Job{ID: last.JobID})
	recovery := connectorRecoveryRequest{RunID: run.ID, JobID: last.JobID, Generation: run.Generation, Evidence: "incident-44"}
	if _, err := w.orch.confirmConnectorLifecycleStep(ctx, adminP(), nil, old.ID, recovery); err == nil {
		t.Fatal("operator attestation bypassed runtime readiness")
	}
	if _, err := w.orch.forceConnectorRemoval(ctx, adminP(), nil, old.ID, recovery); err == nil {
		t.Fatal("force removal accepted a live upgrade")
	}
	w.x.mu.Lock()
	w.x.sick = nil
	w.x.mu.Unlock()
	queued, err := w.orch.resumeReconciledConnectorRuntime(ctx, adminP(), nil, old.ID, recovery)
	must(t, err)
	if a := queued.Attempts; len(a) != 4 || a[2].Status != connectorlifecycle.Unknown || a[2].Recovery == nil ||
		a[2].Recovery.Decision != connectorlifecycle.RetryRuntime || a[3].StepID != connectorActivateRuntime {
		t.Fatalf("reconciled activation attempts = %+v", a)
	}
	done := waitConnectorLifecycle(t, w, run.ID, connectorlifecycle.Done)
	if a := done.Attempts[len(done.Attempts)-1]; a.Status != connectorlifecycle.Succeeded {
		t.Fatalf("fresh readiness did not succeed: %+v", a)
	}
	must(t, w.orch.ConnectorHealthy(ctx, old.ID))
}
