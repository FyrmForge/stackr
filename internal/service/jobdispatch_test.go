package service

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/hostgrant"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	lrun "github.com/FyrmForge/stackr/internal/service/internal/leaf/run"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

func TestJobDispatchRevisionChecksConfigReleaseAndApproval(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newWorld(t)
	tile := w.tile(t, "web", false)
	now := time.Now()
	must(t, w.st.Users.Create(ctx, store.User{ID: "approver", Email: "admin@example.com", Role: "admin", Active: true, CreatedAt: now, UpdatedAt: now}))
	release := store.Release{ID: "dispatch-release", StackID: w.stack, Number: 80, CreatedAt: now}
	must(t, w.st.Releases.Create(ctx, release))
	payload, err := json.Marshal(promoteJob{EnvID: w.env, ReleaseID: release.ID})
	must(t, err)
	j := store.Job{ID: "waiting-promote", Kind: string(kindPromote), Payload: string(payload), ReleaseID: &release.ID}
	stamp := func() string {
		t.Helper()
		rev, err := w.orch.jobDispatchRevision(ctx, nil, j)
		must(t, err)
		return rev
	}
	before := stamp()
	must(t, w.st.Environments.SetSubnet(ctx, w.env, "10.34.1.0/24"))
	if after := stamp(); after != before {
		t.Fatal("runtime network assignment changed the reviewed target")
	}
	row, err := w.st.Tiles.Get(ctx, tile.ID)
	must(t, err)
	row.EnvJSON = `{"EXAMPLE":"changed"}`
	must(t, w.st.Tiles.Update(ctx, row))
	afterConfig := stamp()
	if afterConfig == before {
		t.Fatal("tile config drift did not change the review")
	}
	release.CommitSHA = "updated-commit"
	must(t, w.st.Releases.Update(ctx, release))
	afterRelease := stamp()
	if afterRelease == afterConfig {
		t.Fatal("release drift did not change the review")
	}
	must(t, w.st.HostGrants.Create(ctx, store.HostGrant{ID: "grant", StackID: w.stack, Lines: "web privileged", ApprovedBy: "approver", CreatedAt: now}))
	if after := stamp(); after == afterRelease {
		t.Fatal("host grant drift did not change the review")
	}
}

func TestJobDispatchRevisionAllowsTheSpecificApprovalAJobWasWaitingOn(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newWorld(t)
	tile := w.tile(t, "web", false)
	want := "web privileged"
	what := hostgrant.Text([]string{want})
	payload, err := json.Marshal(queuedJobTarget{TileID: tile.ID, HostAccess: &hostAccess{Stack: w.stack, What: what}})
	must(t, err)
	j := store.Job{ID: "approval-wait", Kind: string(kindDeploy), Payload: string(payload), WaitingParam: &what}
	before, err := w.orch.jobDispatchRevision(ctx, nil, j)
	must(t, err)
	j.DispatchReview = "stored review"
	if _, err := w.orch.jobDispatchRevision(ctx, nil, j); !errors.Is(err, errs.ErrRefused) {
		t.Fatalf("dispatch without the required approval: %v", err)
	}
	now := time.Now()
	must(t, w.st.Users.Create(ctx, store.User{ID: "approver", Email: "admin@example.com", Role: "admin", Active: true, CreatedAt: now, UpdatedAt: now}))
	grant := store.HostGrant{ID: "approval", StackID: w.stack, Lines: want, ApprovedBy: "approver", CreatedAt: now}
	must(t, w.st.HostGrants.Create(ctx, grant))
	after, err := w.orch.jobDispatchRevision(ctx, nil, j)
	must(t, err)
	if after != before {
		t.Fatal("granting the specific pending approval invalidated its revision")
	}
}

func TestJobDispatchCancelsStaleScheduledRun(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := newWorld(t)
	tile := w.tile(t, "web", false)
	w.orch.upgrading.Store(true)
	run, err := w.orch.runs.Start(ctx, tile.ID, nil, lrun.Schedule)
	must(t, err)
	queued, err := w.orch.enqueue(ctx, kindRun, runJob{TileID: tile.ID, RunID: run.ID}, tile.ID, "run:"+run.ID)
	must(t, err)
	_, err = w.orch.runs.SetJob(ctx, run.ID, queued.ID)
	must(t, err)
	step, err := w.orch.jobs.EnqueueStep(ctx, jobs.Step{
		OperationID: "test-operation", Phase: "move", Resources: []string{"env:" + w.env}, Kind: "test-step",
	})
	must(t, err)
	w.orch.upgrading.Store(false)
	w.orch.jobs.Wake()
	w.wait(t, step.ID) // the fake operation is resolved explicitly below
	row, err := w.st.Tiles.Get(ctx, tile.ID)
	must(t, err)
	row.Schedule = "* * * * *"
	must(t, w.st.Tiles.Update(ctx, row))
	must(t, w.orch.jobs.Resolve(ctx, step.OperationID, step.ID))
	finished := w.wait(t, queued.ID)
	run, err = w.orch.runs.Get(ctx, tile.ID, run.ID)
	must(t, err)
	if finished.State != job.Cancelled || finished.StartedAt != nil || run.Status != lrun.Cancelled || run.Reason != finished.Error {
		t.Fatalf("stale schedule was not cancelled as one result: job=%+v run=%+v", finished, run)
	}
}
