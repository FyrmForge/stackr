package service

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/move"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/image"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/volume"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

func backupMoveTestStorage(t *testing.T, n *pmFix, vols ...store.Volume) (*moveStorageDocker, []byte) {
	t.Helper()
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	const body = "the exact source data"
	must(t, tw.WriteHeader(&tar.Header{Name: "data", Size: int64(len(body)), Mode: 0o600}))
	_, err := io.WriteString(tw, body)
	must(t, err)
	must(t, tw.Close())
	must(t, gz.Close())
	n.ctlFake.Locked(func() { n.ctlFake.TarOut = archive.Bytes() })
	src := &moveStorageDocker{Fake: n.ctlFake, volumes: map[string]docker.VolumeInfo{}}
	for _, v := range vols {
		src.volumes[v.Name] = docker.VolumeInfo{Name: v.Name, Driver: "local", Created: "original",
			SizeBytes: int64(len(body)), Labels: map[string]string{"stackr.volume": v.ID}}
	}
	router := n.orch.docker.(*DockerRouter)
	router.Set(n.ctl.ID, src)
	router.Set("w1", &moveStorageDocker{Fake: n.wFake, volumes: map[string]docker.VolumeInfo{}})
	return src, archive.Bytes()
}

func TestBackupMoveCleanupPreservesSharedImagesAndUnrelatedContainers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n, req := backupMoveFixture(t, true)
	backupMoveTestStorage(t, n)
	unshared, shared := "sha256:"+strings.Repeat("1", 64), "sha256:"+strings.Repeat("2", 64)
	labels := map[string]string{tile.LabelTile: n.devT.ID, tile.LabelRole: "replica"}
	n.ctlFake.Locked(func() {
		n.ctlFake.Images = []docker.Image{
			{ID: unshared, Labels: map[string]string{image.LabelBuilt: "true"}},
			{ID: shared, Labels: map[string]string{image.LabelBuilt: "true"}},
		}
		n.ctlFake.Containers = []docker.Container{
			{ID: "obsolete", Name: "obsolete", State: "exited", ImageID: unshared, Labels: labels},
			{ID: "obsolete-shared", Name: "obsolete-shared", State: "exited", ImageID: shared, Labels: labels},
			{ID: "other", Name: "other", State: "exited", ImageID: shared},
		}
	})
	plan, err := n.orch.PlanBackupEnvMove(ctx, n.admin, req)
	must(t, err)
	j, err := n.orch.StartBackupEnvMove(ctx, n.admin, plan.BackupEnvMoveReview)
	must(t, err)
	m, state := waitBackupMove(t, n, j.OperationID, func(m EnvMove, state backupMoveOperation) bool {
		return m.FinishedAt != nil || state.State == moveNeedsAttention
	})
	if m.Phase != move.Done || len(state.Cleanup) != 4 || state.Cleanup[2].Status != moveCleanupRemoved || state.Cleanup[3].Status != moveCleanupRetained {
		t.Fatalf("cleanup did not isolate shared objects: %s %s %+v", m.Phase, m.Error, state.Cleanup)
	}
	if !sawCall(n.ctlFake, "RemoveStopped(obsolete)") || !sawCall(n.ctlFake, "RemoveImage("+unshared+")") ||
		sawCall(n.ctlFake, "RemoveStopped(other)") || sawCall(n.ctlFake, "RemoveImage("+shared+")") {
		t.Fatalf("unexpected cleanup calls: %v", callNames(n.ctlFake))
	}
}

func TestBackupMoveCleanupStopsAndDoesNotReplayAfterAnUncertainRemoval(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n, req := backupMoveFixture(t, false)
	var vols []store.Volume
	for _, slug := range []string{"one", "two", "three"} {
		v, _, err := n.orch.volumes.Declare(ctx, volume.Scope{Kind: "env", ID: req.EnvID}, slug, nil)
		must(t, err)
		vols = append(vols, v)
	}
	slices.SortFunc(vols, func(a, b store.Volume) int { return strings.Compare(a.ID, b.ID) })
	src, _ := backupMoveTestStorage(t, n, vols...)
	src.removeErr = map[string]error{vols[1].Name: errors.New("response lost")}
	plan, err := n.orch.PlanBackupEnvMove(ctx, n.admin, req)
	must(t, err)
	j, err := n.orch.StartBackupEnvMove(ctx, n.admin, plan.BackupEnvMoveReview)
	must(t, err)
	m, state := waitBackupMove(t, n, j.OperationID, func(_ EnvMove, state backupMoveOperation) bool {
		return state.State == moveNeedsAttention
	})
	if m.FinishedAt != nil || state.Step != backupMoveClean || len(state.Cleanup) != 3 ||
		state.Cleanup[0].Status != moveCleanupRemoved || state.Cleanup[1].Status != moveCleanupUnknown ||
		state.Cleanup[2].Status != moveCleanupPending {
		t.Fatalf("partial cleanup journal = %+v; %s", state.Cleanup, m.Error)
	}
	n.wait(t, Job{ID: state.JobID})
	must(t, n.orch.fenceBackupMovesAtBoot(ctx))
	must(t, n.orch.resumeMoves(ctx))
	_, after, err := loadBackupMove(ctx, n.st.Moves, m.ID)
	must(t, err)
	if !slices.Equal(state.Jobs, after.Jobs) || !slices.Equal(state.Cleanup, after.Cleanup) ||
		sawCall(n.ctlFake, "RemoveVolume("+vols[2].Name+")") {
		t.Fatal("a restart advanced the unfinished cleanup")
	}
	reqRecovery := BackupMoveRecovery{MoveID: m.ID, JobID: state.JobID, Step: state.Step, Action: BackupMoveKeepTarget, Confirmed: true}
	review, err := n.orch.BackupEnvMoveStatus(ctx, req.EnvID, m.ID)
	must(t, err)
	if review.RecoveryAction != BackupMoveKeepTarget {
		t.Fatalf("expected to keep verified target: %+v", review)
	}
	if _, err := n.orch.RecoverBackupEnvMove(ctx, &Principal{}, req.EnvID, reqRecovery); !errors.Is(err, errs.ErrRefused) {
		t.Fatalf("nonadmin recovery = %v", err)
	}
	unconfirmed := reqRecovery
	unconfirmed.Confirmed = false
	if _, err := n.orch.RecoverBackupEnvMove(ctx, n.admin, req.EnvID, unconfirmed); err == nil {
		t.Fatal("accepted unconfirmed recovery")
	}
	stale := reqRecovery
	stale.Step = backupMoveStart
	if _, err := n.orch.RecoverBackupEnvMove(ctx, n.admin, req.EnvID, stale); !errors.Is(err, jobs.ErrPauseChanged) {
		t.Fatalf("stale recovery = %v", err)
	}
	recovery, err := n.orch.RecoverBackupEnvMove(ctx, n.admin, req.EnvID, reqRecovery)
	must(t, err)
	if _, err := n.orch.RecoverBackupEnvMove(ctx, n.admin, req.EnvID, reqRecovery); !errors.Is(err, jobs.ErrPauseChanged) {
		t.Fatalf("repeated attempt = %v", err)
	}
	if result := n.wait(t, recovery); result.State != job.Done {
		t.Fatalf("recovery job = %+v", result)
	}
	m, after = waitBackupMove(t, n, m.ID, func(m EnvMove, _ backupMoveOperation) bool { return m.FinishedAt != nil })
	final, err := n.orch.BackupEnvMoveStatus(ctx, req.EnvID, m.ID)
	must(t, err)
	pauses, err := n.orch.jobs.Pauses(ctx)
	must(t, err)
	if m.Phase != move.Done || !final.SourceRetained || len(pauses) != 0 ||
		after.Cleanup[1].Status != moveCleanupUnknown || after.Cleanup[2].Status != moveCleanupRetained ||
		sawCall(n.ctlFake, "RemoveVolume("+vols[2].Name+")") {
		t.Fatalf("recovery did not retain source and release the pause: %+v %+v", final, pauses)
	}
	for _, v := range vols {
		must(t, n.orch.verifyMoveBackup(ctx, m.ID, v.ID, state.Backups[v.ID], plan.DestinationID))
	}
}

func TestBackupMoveCleanupStopsWhenTheTargetCopyChanges(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n, req := backupMoveFixture(t, false)
	first, _, err := n.orch.volumes.Declare(ctx, volume.Scope{Kind: "env", ID: req.EnvID}, "first", nil)
	must(t, err)
	second, _, err := n.orch.volumes.Declare(ctx, volume.Scope{Kind: "env", ID: req.EnvID}, "second", nil)
	must(t, err)
	if first.ID > second.ID {
		first, second = second, first
	}
	src, _ := backupMoveTestStorage(t, n, first, second)
	router := n.orch.docker.(*DockerRouter)
	target := &moveStorageDocker{Fake: n.wFake, volumes: map[string]docker.VolumeInfo{}}
	router.Set("w1", target)
	src.onRemove = func(_ string) {
		target.mu.Lock()
		defer target.mu.Unlock()
		info := target.volumes[second.Name]
		info.Created = "replacement"
		target.volumes[second.Name] = info
	}
	plan, err := n.orch.PlanBackupEnvMove(ctx, n.admin, req)
	must(t, err)
	j, err := n.orch.StartBackupEnvMove(ctx, n.admin, plan.BackupEnvMoveReview)
	must(t, err)
	m, state := waitBackupMove(t, n, j.OperationID, func(_ EnvMove, state backupMoveOperation) bool {
		return state.State == moveNeedsAttention
	})
	if m.FinishedAt != nil || state.Step != backupMoveClean || !strings.Contains(m.Error, "verified target copy") ||
		len(state.Cleanup) != 2 || state.Cleanup[0].Status != moveCleanupRemoved || state.Cleanup[1].Status != moveCleanupPending ||
		sawCall(n.ctlFake, "RemoveVolume("+second.Name+")") {
		t.Fatalf("cleanup continued after the target copy changed: %+v; %s", state.Cleanup, m.Error)
	}
}

func TestBackupMoveRestoresItsArchiveBeforeSwitchingNode(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n, req := backupMoveFixture(t, false)
	vol, _, err := n.orch.volumes.Declare(ctx, volume.Scope{Kind: "env", ID: req.EnvID}, "unmounted", nil)
	must(t, err)
	_, archive := backupMoveTestStorage(t, n, vol)
	plan, err := n.orch.PlanBackupEnvMove(ctx, n.admin, req)
	must(t, err)
	j, err := n.orch.StartBackupEnvMove(ctx, n.admin, plan.BackupEnvMoveReview)
	must(t, err)
	m, state := waitBackupMove(t, n, j.OperationID, func(m EnvMove, state backupMoveOperation) bool {
		return m.FinishedAt != nil || state.State == moveNeedsAttention
	})
	env, err := n.st.Environments.Get(ctx, req.EnvID)
	must(t, err)
	if env.PinPlacementID != nil || env.PlacementID != state.Plan.Placement {
		t.Fatalf("plain move: placement=%s pin=%v", env.PlacementID, env.PinPlacementID)
	}
	if m.Phase != move.Done || env.NodeID != "w1" || !state.Restored[vol.ID] || state.Backups[vol.ID] == "" || len(state.Jobs) != 5 {
		t.Fatalf("backup move did not finish: %+v, %+v, environment %+v", m, state, env)
	}
	for _, step := range state.Jobs {
		scope, err := n.orch.ChildOf(ctx, "job", step)
		must(t, err)
		if scope != (Child{Org: state.Plan.OrgID, Stack: env.StackID, Env: env.ID}) {
			t.Fatalf("move step scope = %+v", scope)
		}
	}
	if !bytes.Equal(n.wFake.Untarred, archive) || !sawCall(n.ctlFake, "RemoveVolume("+vol.Name+")") {
		t.Fatal("the move did not restore its archive and remove its verified source volume")
	}
	if len(state.Cleanup) != 1 || state.Cleanup[0].Status != moveCleanupRemoved {
		t.Fatalf("source volume cleanup = %+v", state.Cleanup)
	}
	if err := n.orch.verifyMoveBackup(ctx, m.ID, vol.ID, state.Backups[vol.ID], plan.DestinationID); err != nil {
		t.Fatalf("source cleanup lost the backup archive: %v", err)
	}
}

func pinDevRelease(t *testing.T, n *twoNodes) {
	t.Helper()
	ctx := t.Context()
	release := store.Release{ID: "reviewed-release", StackID: n.dev.StackID, Number: 90, CreatedAt: time.Now()}
	must(t, n.st.Releases.Create(ctx, release))
	must(t, n.st.ReleaseTiles.Create(ctx, store.ReleaseTile{ID: "tile-pin", ReleaseID: release.ID,
		Slug: n.devT.Slug, Repo: n.devT.ImageRef, Digest: "sha256:" + strings.Repeat("a", 64)}))
	env, err := n.st.Environments.Get(ctx, n.dev.ID)
	must(t, err)
	env.ReleaseID = &release.ID
	must(t, n.st.Environments.Update(ctx, env))
}

func backupMoveFixture(t *testing.T, withTile bool, opts ...Option) (*pmFix, BackupEnvMoveReview) {
	t.Helper()
	ctx := context.Background()
	n := newPMFix(t, opts...)
	// The review binds the persisted actor as well as the placement.
	if _, err := n.st.Users.Get(ctx, n.admin.User.ID); errors.Is(err, errs.ErrNotFound) {
		now := time.Now()
		must(t, n.st.Users.Create(ctx, store.User{ID: n.admin.User.ID, Email: "move@example.com", Role: "admin", Active: true, CreatedAt: now, UpdatedAt: now}))
	} else {
		must(t, err)
	}
	target := n.placement(t, "backup-move-target", "w1")
	if withTile {
		pinDevRelease(t, n.twoNodes)
	} else {
		must(t, n.st.Tiles.Delete(ctx, n.devT.ID))
	}
	return n, BackupEnvMoveReview{EnvID: n.dev.ID, Placement: target.Name}
}

func waitBackupMove(t *testing.T, n *pmFix, id string, done func(EnvMove, backupMoveOperation) bool) (EnvMove, backupMoveOperation) {
	t.Helper()
	for range 400 {
		m, state, err := loadBackupMove(context.Background(), n.st.Moves, id)
		must(t, err)
		if done(m, state) {
			return m, state
		}
		time.Sleep(10 * time.Millisecond)
	}
	m, _, _ := loadBackupMove(context.Background(), n.st.Moves, id)
	t.Fatalf("backup move did not settle: %+v", m)
	return EnvMove{}, backupMoveOperation{}
}

func TestBackupMoveRejectsPlanDriftAfterQueueing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n, req := backupMoveFixture(t, false)
	plan, err := n.orch.PlanBackupEnvMove(ctx, n.admin, req)
	must(t, err)
	n.orch.upgrading.Store(true)
	j, err := n.orch.StartBackupEnvMove(ctx, n.admin, plan.BackupEnvMoveReview)
	must(t, err)
	must(t, n.st.Placements.SetNode(ctx, n.eu.ID, "w1"))
	target, err := n.st.Placements.GetByName(ctx, req.Placement)
	must(t, err)
	must(t, n.st.Placements.SetNode(ctx, target.ID, n.ctl.ID))
	n.orch.upgrading.Store(false)
	n.orch.jobs.Wake()
	m, state := waitBackupMove(t, n, j.OperationID, func(m EnvMove, _ backupMoveOperation) bool { return m.FinishedAt != nil })
	if state.SourceTouched || m.Phase != move.RolledBack || m.Error == "" {
		t.Fatalf("stale plan = %+v, %+v", m, state)
	}
	pauses, err := n.orch.jobs.Pauses(ctx)
	must(t, err)
	if len(pauses) != 0 {
		t.Fatalf("stale move held its pause: %+v", pauses)
	}
}

func TestBackupMoveFencesUnfinishedStepsOnBoot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n, req := backupMoveFixture(t, false)
	plan, err := n.orch.PlanBackupEnvMove(ctx, n.admin, req)
	must(t, err)
	n.orch.upgrading.Store(true)
	j, err := n.orch.StartBackupEnvMove(ctx, n.admin, plan.BackupEnvMoveReview)
	must(t, err)
	if err := n.orch.DeleteEnv(ctx, req.EnvID); !errors.Is(err, jobs.ErrPaused) {
		t.Fatalf("delete during a move: %v", err)
	}
	must(t, n.orch.fenceBackupMovesAtBoot(ctx))
	must(t, n.orch.resumeMoves(ctx))
	_, state, err := loadBackupMove(ctx, n.st.Moves, j.OperationID)
	must(t, err)
	after, err := n.orch.GetJob(ctx, j.ID)
	must(t, err)
	pauses, err := n.orch.jobs.Pauses(ctx)
	must(t, err)
	if len(state.Jobs) != 1 || state.State != moveNeedsAttention || after.State != job.Cancelled ||
		len(pauses) != 3 || pauses[0].OperationID != j.OperationID {
		t.Fatalf("restart replayed or released the move: state=%+v job=%+v pauses=%+v", state, after, pauses)
	}
	must(t, n.orch.CancelBackupEnvMove(ctx, n.admin, req.EnvID, j.OperationID, j.ID))
	pauses, err = n.orch.jobs.Pauses(ctx)
	must(t, err)
	if len(pauses) != 0 {
		t.Fatalf("cancel of an idle move left pauses: %+v", pauses)
	}
}

func TestBackupMoveCancelsQueuedStopAndReleasesItsPause(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	n, req := backupMoveFixture(t, false)
	plan, err := n.orch.PlanBackupEnvMove(ctx, n.admin, req)
	must(t, err)
	n.orch.upgrading.Store(true)
	j, err := n.orch.StartBackupEnvMove(ctx, n.admin, plan.BackupEnvMoveReview)
	must(t, err)
	if err := n.orch.CancelJob(ctx, j.ID); !pmConflict(err) {
		t.Fatalf("generic job cancellation = %v", err)
	}
	must(t, n.orch.CancelBackupEnvMove(ctx, n.admin, req.EnvID, j.OperationID, j.ID))
	after, err := n.orch.GetJob(ctx, j.ID)
	must(t, err)
	m, state, err := loadBackupMove(ctx, n.st.Moves, j.OperationID)
	must(t, err)
	pauses, err := n.orch.jobs.Pauses(ctx)
	must(t, err)
	if after.State != job.Cancelled || m.Phase != move.RolledBack || m.FinishedAt == nil || state.SourceTouched || len(pauses) != 0 {
		t.Fatalf("queued cancel left move=%+v state=%+v job=%+v pauses=%+v", m, state, after, pauses)
	}
	status, err := n.orch.BackupEnvMoveStatus(ctx, req.EnvID, m.ID)
	must(t, err)
	if !state.Cancelled || status.Active || !status.Cancelled || status.FailureReason != "" || status.Move.Error != "" {
		t.Fatalf("cancellation was not saved as an explicit successful outcome: %+v", status)
	}
}

func TestBackupMoveBootDoesNotAdvanceARecordedStep(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n, req := backupMoveFixture(t, false)
	plan, err := n.orch.PlanBackupEnvMove(ctx, n.admin, req)
	must(t, err)
	n.orch.upgrading.Store(true)
	j, err := n.orch.StartBackupEnvMove(ctx, n.admin, plan.BackupEnvMoveReview)
	must(t, err)
	// Simulate a restart after backup completion reached disk but before
	// the coordinator could queue any restore.
	must(t, n.orch.mutateBackupMove(ctx, j.OperationID, j.ID, func(_ context.Context, _ store.Tx, _ *EnvMove, state *backupMoveOperation) error {
		state.Step, state.State, state.SourceTouched = backupMoveArchive, moveStepSucceeded, true
		state.Backups["data"] = "approved-backup-id"
		return nil
	}))
	must(t, job.New(n.st.Jobs).Finish(ctx, j, job.Done, ""))
	must(t, n.orch.fenceBackupMovesAtBoot(ctx))
	must(t, n.orch.resumeMoves(ctx))
	_, state, err := loadBackupMove(ctx, n.st.Moves, j.OperationID)
	must(t, err)
	if state.Backups["data"] != "approved-backup-id" || state.State != moveNeedsAttention || len(state.Jobs) != 1 {
		t.Fatalf("restart advanced or discarded a confirmed backup: %+v", state)
	}
	if err := n.orch.CancelBackupEnvMove(ctx, n.admin, req.EnvID, j.OperationID, j.ID); !pmConflict(err) {
		t.Fatalf("cancel cleared a move that had touched its source: %v", err)
	}
}

func TestBackupMoveFailedStopKeepsTheEnvironmentPaused(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n, req := backupMoveFixture(t, true)
	n.ctlFake.Locked(func() {
		n.ctlFake.Containers = append(n.ctlFake.Containers, docker.Container{
			ID: "old-source", Name: "old-source", State: "running",
			Labels: map[string]string{tile.LabelTile: n.devT.ID, tile.LabelRole: "replica"},
		})
		n.ctlFake.Err = map[string]error{"Stop": errors.New("stop outcome unknown")}
	})
	plan, err := n.orch.PlanBackupEnvMove(ctx, n.admin, req)
	must(t, err)
	j, err := n.orch.StartBackupEnvMove(ctx, n.admin, plan.BackupEnvMoveReview)
	must(t, err)
	j = n.wait(t, j)
	m, state := waitBackupMove(t, n, j.OperationID, func(_ EnvMove, state backupMoveOperation) bool {
		return state.State == moveNeedsAttention
	})
	env, err := n.st.Environments.Get(ctx, req.EnvID)
	must(t, err)
	pauses, err := n.orch.jobs.Pauses(ctx)
	must(t, err)
	if j.State != job.Failed || m.FinishedAt != nil || !state.SourceTouched || state.TargetMayWrite ||
		env.NodeID != n.ctl.ID || len(pauses) != 3 || len(state.Jobs) != 1 {
		t.Fatalf("failed stop lost its source fence: %+v, %+v, %+v, %+v", m, state, env, pauses)
	}
	if sawCall(n.ctlFake, "Start(old-source)") || sawCall(n.ctlFake, "StopRemove(old-source)") {
		t.Fatal("failed move restarted or removed its source")
	}
	recovery, err := n.orch.RecoverBackupEnvMove(ctx, n.admin, req.EnvID, BackupMoveRecovery{
		MoveID: m.ID, JobID: state.JobID, Step: state.Step, Action: BackupMoveResume, Confirmed: true,
	})
	must(t, err)
	if result := n.wait(t, recovery); result.State != job.Failed {
		t.Fatalf("recovery did not reject a running source: %+v", result)
	}
	calls := callNames(n.ctlFake)
	if len(slices.DeleteFunc(calls, func(c string) bool { return c != "Stop(old-source)" })) != 1 {
		t.Fatal("recovery replayed a failed stop")
	}
}

func TestBackupMoveUnknownRestoreStaysPausedAfterRestart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n, req := backupMoveFixture(t, false)
	v, _, err := n.orch.volumes.Declare(ctx, volume.Scope{Kind: "env", ID: req.EnvID}, "uploads", nil)
	must(t, err)
	backupMoveTestStorage(t, n, v)
	n.wFake.Locked(func() { n.wFake.Err = map[string]error{"UntarVolume": errors.New("restore result unknown")} })
	plan, err := n.orch.PlanBackupEnvMove(ctx, n.admin, req)
	must(t, err)
	j, err := n.orch.StartBackupEnvMove(ctx, n.admin, plan.BackupEnvMoveReview)
	must(t, err)
	m, state := waitBackupMove(t, n, j.OperationID, func(_ EnvMove, state backupMoveOperation) bool {
		return state.State == moveNeedsAttention
	})
	n.wait(t, Job{ID: state.JobID})
	must(t, n.orch.fenceBackupMovesAtBoot(ctx))
	status, err := n.orch.BackupEnvMoveStatus(ctx, req.EnvID, m.ID)
	must(t, err)
	if state.Step != backupMoveRestore || !status.NeedsAttention || status.RecoveryAction != "" {
		t.Fatalf("uncertain restore offered replay: %+v", status)
	}
	_, err = n.orch.RecoverBackupEnvMove(ctx, n.admin, req.EnvID, BackupMoveRecovery{
		MoveID: m.ID, JobID: state.JobID, Step: state.Step, Action: BackupMoveResume, Confirmed: true,
	})
	if !pmConflict(err) {
		t.Fatalf("uncertain restore replay = %v", err)
	}
	info, err := n.orch.docker.InspectVolume(docker.WithNode(ctx, "w1"), v.Name)
	must(t, err)
	if info.Labels["stackr.move"] != m.ID || sawCall(n.ctlFake, "RemoveVolume("+v.Name+")") {
		t.Fatal("failed restore did not preserve both volume copies")
	}
	must(t, n.orch.verifyMoveBackup(ctx, m.ID, v.ID, state.Backups[v.ID], plan.DestinationID))
}

func TestBackupMoveResumeArchiveKeepsSource(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n, req := backupMoveFixture(t, false)
	v, _, err := n.orch.volumes.Declare(ctx, volume.Scope{Kind: "env", ID: req.EnvID}, "uploads", nil)
	must(t, err)
	_, archive := backupMoveTestStorage(t, n, v)
	n.ctlFake.Locked(func() { n.ctlFake.Err = map[string]error{"TarVolume": errors.New("backup interrupted")} })
	plan, err := n.orch.PlanBackupEnvMove(ctx, n.admin, req)
	must(t, err)
	j, err := n.orch.StartBackupEnvMove(ctx, n.admin, plan.BackupEnvMoveReview)
	must(t, err)
	m, state := waitBackupMove(t, n, j.OperationID, func(_ EnvMove, state backupMoveOperation) bool {
		return state.State == moveNeedsAttention
	})
	n.wait(t, Job{ID: state.JobID})
	if state.Step != backupMoveArchive || state.TargetMayWrite || !state.SourceTouched {
		t.Fatalf("expected an interrupted archive: %+v", state)
	}
	must(t, n.orch.fenceBackupMovesAtBoot(ctx))
	n.ctlFake.Locked(func() { delete(n.ctlFake.Err, "TarVolume") })
	review := BackupMoveRecovery{
		MoveID: m.ID, JobID: state.JobID, Step: state.Step, Action: BackupMoveResume, Confirmed: true,
	}
	n.orch.upgrading.Store(true)
	interrupted, err := n.orch.RecoverBackupEnvMove(ctx, n.admin, req.EnvID, review)
	must(t, err)
	must(t, n.orch.fenceBackupMovesAtBoot(ctx))
	must(t, n.orch.resumeMoves(ctx))
	status, err := n.orch.BackupEnvMoveStatus(ctx, req.EnvID, m.ID)
	must(t, err)
	interrupted, err = n.orch.GetJob(ctx, interrupted.ID)
	must(t, err)
	if !status.NeedsAttention || status.JobID != interrupted.ID || interrupted.State != job.Cancelled {
		t.Fatalf("boot ran or lost a queued recovery: %+v, %+v", status, interrupted)
	}
	review.JobID = interrupted.ID
	n.orch.upgrading.Store(false)
	_, err = n.orch.RecoverBackupEnvMove(ctx, n.admin, req.EnvID, review)
	must(t, err)
	m, state = waitBackupMove(t, n, m.ID, func(m EnvMove, s backupMoveOperation) bool {
		return m.FinishedAt != nil || s.State == moveNeedsAttention
	})
	pauses, err := n.orch.jobs.Pauses(ctx)
	must(t, err)
	status, err = n.orch.BackupEnvMoveStatus(ctx, req.EnvID, m.ID)
	must(t, err)
	if m.Phase != move.Done || !status.SourceRetained || len(pauses) != 0 || !bytes.Equal(n.wFake.Untarred, archive) ||
		sawCall(n.ctlFake, "RemoveVolume("+v.Name+")") {
		t.Fatalf("resume did not keep the original data: %+v, %+v, pauses=%+v", m, state, pauses)
	}
}

func TestBackupMoveFailedTargetDoesNotSwitchBack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n, req := backupMoveFixture(t, true)
	n.ctlFake.Locked(func() {
		n.ctlFake.Containers = append(n.ctlFake.Containers, docker.Container{
			ID: "old-source", Name: "old-source", State: "running",
			Labels: map[string]string{tile.LabelTile: n.devT.ID, tile.LabelRole: "replica"},
		})
		n.ctlFake.StopExits = map[string]bool{"old-source": true}
	})
	n.wFake.Locked(func() { n.wFake.Err = map[string]error{"Run": errors.New("target application failed")} })
	plan, err := n.orch.PlanBackupEnvMove(ctx, n.admin, req)
	must(t, err)
	j, err := n.orch.StartBackupEnvMove(ctx, n.admin, plan.BackupEnvMoveReview)
	must(t, err)
	m, state := waitBackupMove(t, n, j.OperationID, func(_ EnvMove, state backupMoveOperation) bool {
		return state.State == moveNeedsAttention
	})
	env, err := n.st.Environments.Get(ctx, req.EnvID)
	must(t, err)
	pauses, err := n.orch.jobs.Pauses(ctx)
	must(t, err)
	if m.FinishedAt != nil || !state.TargetMayWrite || env.NodeID != "w1" || len(pauses) != 3 || state.Step != backupMoveStart {
		t.Fatalf("target start failure lost its safety state: %+v, %+v, %+v, %+v", m, state, env, pauses)
	}
	if sawCall(n.ctlFake, "Start(old-source)") || sawCall(n.ctlFake, "StopRemove(old-source)") {
		t.Fatal("target start failure restarted or removed the source")
	}
	n.wait(t, Job{ID: state.JobID})
	keep := BackupMoveRecovery{MoveID: m.ID, JobID: state.JobID, Step: state.Step, Action: BackupMoveKeepTarget, Confirmed: true}
	recovery, err := n.orch.RecoverBackupEnvMove(ctx, n.admin, req.EnvID, keep)
	must(t, err)
	if result := n.wait(t, recovery); result.State != job.Failed {
		t.Fatalf("recovery accepted an unhealthy target: %+v", result)
	}
	n.ctlFake.Locked(func() {
		n.ctlFake.Details["old-source"] = docker.Detail{ID: "old-source", State: "exited", RestartPolicy: "no"}
	})
	n.wFake.Locked(func() {
		n.wFake.Containers = append(n.wFake.Containers, docker.Container{
			ID: "repaired-target", State: "running", Health: "healthy", Image: state.Plan.Images[n.devT.ID],
			Labels: map[string]string{tile.LabelTile: n.devT.ID, tile.LabelRole: "replica"},
		})
	})
	keep.JobID = recovery.ID
	recovery, err = n.orch.RecoverBackupEnvMove(ctx, n.admin, req.EnvID, keep)
	must(t, err)
	if result := n.wait(t, recovery); result.State != job.Done {
		t.Fatalf("recovery of repaired target = %+v", result)
	}
	waitBackupMove(t, n, m.ID, func(m EnvMove, state backupMoveOperation) bool {
		return m.FinishedAt != nil || state.State == moveNeedsAttention
	})
	status, err := n.orch.BackupEnvMoveStatus(ctx, req.EnvID, m.ID)
	must(t, err)
	if status == nil || !status.SourceRetained || status.Active || sawCall(n.ctlFake, "RemoveStopped(old-source)") ||
		sawCall(n.ctlFake, "Start(old-source)") || sawCall(n.wFake, "StopRemove(repaired-target)") {
		t.Fatalf("repaired target recovery changed or removed a copy: %+v", status)
	}
}
