package service

import (
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/worker"
)

func TestPausedWorkerRolloutReview(t *testing.T) {
	for _, tc := range []struct {
		name        string
		beforePause bool
		legacy      bool
		noWorkers   bool
		noReport    bool
		change      func(*testing.T, *world)
		want        string
	}{
		{name: "unchanged with no workers", noWorkers: true},
		{name: "unchanged with new heartbeat", change: func(t *testing.T, w *world) {
			w.orch.mesh.Report(t.Context(), "worker", worker.Facts{Version: "v1", Arch: "amd64", UptimeS: 10})
		}},
		{name: "queued before pause", beforePause: true},
		{name: "changed rollout approval", change: func(t *testing.T, w *world) {
			must(t, w.orch.setRolloutTarget(t.Context(), "v3"))
		}, want: "changed during its pause"},
		{name: "operator stop", change: func(t *testing.T, w *world) {
			must(t, w.orch.store.Settings.Set(t.Context(), keyRolloutStopped, "rollout stopped"))
		}, want: "changed during its pause"},
		{name: "changed worker", change: func(t *testing.T, w *world) {
			w.orch.mesh.Report(t.Context(), "worker", worker.Facts{Version: "v2", Arch: "amd64"})
		}, want: "changed during its pause"},
		{name: "missing worker report", noReport: true, want: "could not be verified"},
		{name: "legacy payload", legacy: true, want: "could not be verified"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			w := newWorld(t, withCfgVersion("v2"))
			o := w.orch
			o.upgrading.Store(true)
			must(t, o.setRolloutTarget(ctx, "v2"))
			if !tc.noWorkers {
				must(t, o.store.Nodes.Create(ctx, store.Node{ID: "worker", Name: "worker", Slug: "worker",
					Role: node.Worker, Status: node.StatusOnline, Tags: "[]", CreatedAt: time.Now()}))
				if !tc.noReport {
					o.mesh.Report(ctx, "worker", worker.Facts{Version: "v1", Arch: "amd64"})
				}
			}

			queue := func() Job {
				if tc.legacy {
					j, err := o.enqueue(ctx, kindWorkerRollout, struct{}{}, job.All)
					must(t, err)
					return j
				}
				j, err := o.enqueueRollout(ctx)
				must(t, err)
				return j
			}
			var rollout Job
			if tc.beforePause {
				rollout = queue()
			}
			step, err := o.jobs.EnqueueStep(ctx, jobs.Step{OperationID: "move-hold", Phase: "inspect",
				Kind: "test-move-step", Resources: []string{"env:" + w.env}})
			must(t, err)
			if !tc.beforePause {
				rollout = queue()
			}
			queued, err := o.jobs.Get(ctx, rollout.ID)
			must(t, err)
			if queued.State != job.Queued || queued.StartedAt != nil || queued.DispatchReview == "" {
				t.Fatalf("paused rollout = %s, started %v, review %q", queued.State, queued.StartedAt, queued.DispatchReview)
			}
			if tc.change != nil {
				tc.change(t, w)
			}

			o.upgrading.Store(false)
			o.jobs.Wake()
			w.wait(t, step.ID)
			must(t, o.jobs.Resolve(ctx, step.OperationID, step.ID))
			finished := w.wait(t, rollout.ID)
			if tc.want == "" {
				if finished.State != job.Done || finished.StartedAt == nil {
					t.Fatalf("unchanged rollout = %s, started %v, %q", finished.State, finished.StartedAt, finished.Error)
				}
			} else if finished.State != job.Cancelled || finished.StartedAt != nil || !strings.Contains(finished.Error, tc.want) {
				t.Fatalf("rollout = %s, started %v, %q", finished.State, finished.StartedAt, finished.Error)
			}
		})
	}
}
