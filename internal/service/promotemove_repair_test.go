package service

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
)

func TestMoveAndPromoteRepairRetriesRoutingWithoutRestartingReplicas(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	n, req, _, m, state, target := movePromotionBeforeStartFailure(t)
	target.Locked(func() {
		target.Details["repair-web-2"] = docker.Detail{Running: true}
	})
	review, err := n.orch.PlanBackupMoveRepair(ctx, n.admin, req.EnvID, m.ID)
	must(t, err)
	repair, err := n.orch.RecoverBackupEnvMove(ctx, n.admin, req.EnvID, BackupMoveRecovery{
		MoveID: m.ID, JobID: state.JobID, Step: state.Step, Action: BackupMoveRepair, Review: review.Review, Confirmed: true,
	})
	must(t, err)
	if result := n.wait(t, repair); result.State != job.Failed || !strings.Contains(result.Error, "without a running address") {
		t.Fatalf("expected repair routing to fail while a replica had no address: %+v", result)
	}
	if err := n.orch.guardBackupMove(ctx, req.EnvID); !errors.Is(err, jobs.ErrPaused) {
		t.Fatalf("routing failure released the move pause: %v", err)
	}
	_, stopped, err := loadBackupMove(ctx, n.st.Moves, m.ID)
	must(t, err)
	if stopped.Promote.Candidate != nil || !stopped.Promote.Repair.repaired() {
		t.Fatalf("routing failure lost the completed replica records: %+v", stopped.Promote)
	}
	replicaStarts := func() int {
		var starts int
		for _, c := range target.Calls() {
			if c.Method == "Start" {
				starts++
			}
		}
		return starts
	}
	starts := replicaStarts()
	target.Locked(func() {
		target.Details["repair-web-2"] = docker.Detail{Running: true, Networks: map[string]string{n.dev.Network: "10.209.0.5"}}
	})
	retry, err := n.orch.RecoverBackupEnvMove(ctx, n.admin, req.EnvID, BackupMoveRecovery{
		MoveID: m.ID, JobID: repair.ID, Step: state.Step, Action: BackupMoveKeepTarget, Confirmed: true,
	})
	must(t, err)
	if result := n.wait(t, retry); result.State != job.Done {
		t.Fatalf("repair routing retry failed: %+v", result)
	}
	waitBackupMove(t, n, m.ID, func(m EnvMove, _ backupMoveOperation) bool { return m.FinishedAt != nil })
	if starts != 2 || replicaStarts() != starts {
		t.Fatalf("expected two replica starts across repair and retry, got %d before and %d after retry", starts, replicaStarts())
	}
	assertMoveRepairRoute(t, n, stopped.Promote.Repair.Tiles[0])
}

type changingRepairInputsDocker struct {
	*repairFixtureDocker
	afterFirstStart, afterSecondCreate func(context.Context) error
	created, started                   atomic.Int32
}

func (d *changingRepairInputsDocker) Create(ctx context.Context, spec docker.ContainerSpec) (string, error) {
	id, err := d.repairFixtureDocker.Create(ctx, spec)
	if err == nil && spec.Labels[tile.LabelRole] == "replica" && d.created.Add(1) == 2 && d.afterSecondCreate != nil {
		err = d.afterSecondCreate(ctx)
	}
	return id, err
}

func (d *changingRepairInputsDocker) Start(ctx context.Context, id string) error {
	if err := d.repairFixtureDocker.Start(ctx, id); err != nil {
		return err
	}
	if d.started.Add(1) == 1 && d.afterFirstStart != nil {
		return d.afterFirstStart(ctx)
	}
	return nil
}

func TestMoveAndPromoteRepairRechecksInputsBeforeEveryStart(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		created int32
	}{
		{name: "after first start", created: 1},
		{name: "during second create", created: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			n, req, _, m, state, base := movePromotionBeforeStartFailure(t)
			target := &changingRepairInputsDocker{repairFixtureDocker: base}
			change := func(ctx context.Context) error { return n.orch.SetSetting(ctx, "pids_limit", "64") }
			if tc.created == 1 {
				target.afterFirstStart = change
			} else {
				target.afterSecondCreate = change
			}
			n.orch.docker.(*DockerRouter).Set("w1", target)
			review, err := n.orch.PlanBackupMoveRepair(ctx, n.admin, req.EnvID, m.ID)
			must(t, err)
			repair, err := n.orch.RecoverBackupEnvMove(ctx, n.admin, req.EnvID, BackupMoveRecovery{
				MoveID: m.ID, JobID: state.JobID, Step: state.Step, Action: BackupMoveRepair, Review: review.Review, Confirmed: true,
			})
			must(t, err)
			if result := n.wait(t, repair); result.State != job.Failed || !strings.Contains(result.Error, "reviewed replica changed") {
				t.Fatalf("expected repair to refuse changed pids_limit, got %+v", result)
			}
			if target.started.Load() != 1 || target.created.Load() != tc.created {
				t.Fatalf("created %d replicas and started %d after pids_limit changed", target.created.Load(), target.started.Load())
			}
			if err := n.orch.guardBackupMove(ctx, req.EnvID); !errors.Is(err, jobs.ErrPaused) {
				t.Fatalf("stale replica settings released the move pause: %v", err)
			}
		})
	}
}
