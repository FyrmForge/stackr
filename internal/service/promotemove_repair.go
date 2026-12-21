package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/deploy"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/promote"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/startguard"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

type BackupMoveRepairPlan struct {
	MoveID        string                 `json:"move_id"`
	JobID         string                 `json:"job_id"`
	Step          string                 `json:"step"`
	Target        string                 `json:"target"`
	ReleaseID     string                 `json:"release_id"`
	ReleaseNumber int                    `json:"release_number"`
	Review        string                 `json:"review"`
	Slots         []BackupMoveRepairSlot `json:"slots"`
}

type BackupMoveRepairSlot struct {
	Tile     string `json:"tile"`
	Replicas int    `json:"replicas"`
	Ordinals []int  `json:"ordinals"`
}

// promotionRepairEvidence records the complete target after metadata lands.
// A rollout entry needs either all of its known healthy replicas or proof
// that control never reached its first possible replica mutation.
type promotionRepairEvidence struct {
	ConfigRevision  string
	ReleaseRevision string
	RepairStarted   bool
	Tiles           []promotionRepairTile
}

type promotionRepairTile struct {
	ID, Slug, Image, Inputs string
	Count                   int
	Rollout                 bool
	Attempted               bool
	Replicas                []string
	Created                 []string // by reviewed ordinal, before each Start
}

func (e *promotionRepairEvidence) missing() ([]promotionRepairTile, bool) {
	var out []promotionRepairTile
	for _, t := range e.Tiles {
		if len(t.Replicas) == t.Count {
			continue
		}
		if !t.Rollout || t.Attempted || len(t.Replicas) != 0 {
			return nil, false
		}
		out = append(out, t)
	}
	return out, len(out) > 0
}

func (e *promotionRepairEvidence) repaired() bool {
	return e.RepairStarted && !slices.ContainsFunc(e.Tiles, func(t promotionRepairTile) bool {
		return len(t.Replicas) != t.Count
	})
}

func (o *Orchestrator) moveRepairAdmin(ctx context.Context, actor, key string) bool {
	if !o.adminActor(ctx, actor, key) {
		return false
	}
	if key == "" {
		return true
	}
	k, err := o.users.KeyOf(ctx, key)
	return err == nil && k.UserID == actor && (k.ExpiresAt == nil || k.ExpiresAt.After(time.Now()))
}

func (o *Orchestrator) promotionRepairInputs(ctx context.Context, t store.Tile, env store.Environment) (string, error) {
	digest := hmac.New(sha256.New, []byte(o.cfg.SecretsKey))
	if err := o.deploy.WriteRepairInputs(ctx, t, env, digest); err != nil {
		return "", err
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

func (o *Orchestrator) checkRepairInputs(ctx context.Context, t store.Tile, env store.Environment, tr promotionRepairTile) error {
	inputs, err := o.promotionRepairInputs(ctx, t, env)
	if err != nil || inputs != tr.Inputs {
		return errors.Join(errs.Conflictf("The resolved settings of a reviewed replica changed."), err)
	}
	return nil
}

func (o *Orchestrator) movePromotionJournal(m EnvMove, state *backupMoveOperation) promote.RolloutJournal {
	return promote.RolloutJournal{
		Before: func(ctx context.Context, rollout []store.Tile) (bool, error) {
			return o.recordPromotionRepairEvidence(ctx, m, state, rollout)
		},
		Starting: func(ctx context.Context, t store.Tile) error {
			return o.markPromotionRepairStart(ctx, m.ID, state.JobID, t.ID)
		},
		Finished: func(ctx context.Context, t store.Tile) error {
			return o.recordPromotionRepairReplicas(ctx, m.ID, state.JobID, t.ID)
		},
	}
}

func (o *Orchestrator) recordPromotionRepairEvidence(ctx context.Context, m EnvMove, state *backupMoveOperation, rollout []store.Tile) (bool, error) {
	if len(rollout) == 0 {
		return false, nil
	}
	p, a := state.Plan, state.Promote
	ctx = docker.WithNode(ctx, p.To)
	env, err := o.store.Environments.Get(ctx, p.EnvID)
	if err != nil || env.NodeID != p.To || env.PlacementID != p.Placement || env.PinPlacementID == nil ||
		*env.PinPlacementID != p.Placement || !sameMoveRelease(env.ReleaseID, &a.ReleaseID) {
		return false, err
	}
	target := p
	target.Release = &a.ReleaseID
	e := &promotionRepairEvidence{}
	e.ConfigRevision, err = o.backupMoveConfigRevision(ctx, nil, target, state.ActorID, state.KeyID)
	if err != nil {
		return false, err
	}
	e.ReleaseRevision, err = o.movePromoteReleaseRevision(ctx, nil, p, a.ReleaseID, state.ActorID, state.KeyID)
	if err != nil {
		return false, err
	}
	pins, err := o.releases.Pins(ctx, a.ReleaseID)
	if err != nil {
		return false, err
	}
	ts, err := o.store.Tiles.ListByEnv(ctx, p.EnvID)
	if err != nil {
		return false, err
	}
	for _, t := range ts {
		// Whole-environment verification must cover every required rollout.
		// This proof cannot settle a skipped engine step or on-deploy hook.
		if t.Kind != tile.Image {
			return false, nil
		}
		tr := promotionRepairTile{ID: t.ID, Slug: t.Slug, Rollout: slices.ContainsFunc(rollout, func(r store.Tile) bool { return r.ID == t.ID })}
		if tr.Rollout || slices.Contains(p.Running, t.ID) {
			pin := pins[t.Slug]
			if pin.Digest == "" || pin.Repo != t.ImageRef || pin.ImageID != nil {
				return false, nil
			}
			ref, pinned, err := o.deploy.Current(ctx, t, env)
			if err != nil || !pinned {
				return false, err
			}
			tr.Image, tr.Count = ref, max(t.Replicas, 1)
		}
		want := tr.Count
		if tr.Rollout {
			if slices.Contains(p.Tiles, t.ID) {
				return false, nil // the existing tile can have old replicas or routes
			}
			eligible, err := o.deploy.RepairableImage(ctx, t, env)
			if err != nil || !eligible {
				return false, err
			}
			tr.Inputs, err = o.promotionRepairInputs(ctx, t, env)
			if err != nil {
				return false, err
			}
			want = 0 // Repair never replaces an existing replica.
		}
		rows, err := o.docker.List(ctx, map[string]string{tile.LabelTile: t.ID, tile.LabelRole: "replica"})
		if err != nil {
			return false, err
		}
		tr.Replicas, err = verifiedRepairReplicas(rows, tr.Image, want)
		if err != nil {
			return false, nil // no repair evidence for a rollout with old or unready replicas
		}
		e.Tiles = append(e.Tiles, tr)
	}
	slices.SortFunc(e.Tiles, func(a, b promotionRepairTile) int { return strings.Compare(a.ID, b.ID) })
	err = o.mutateBackupMove(ctx, m.ID, state.JobID, func(ctx context.Context, tx store.Tx, _ *EnvMove, current *backupMoveOperation) error {
		if current.State != moveStepRunning || current.Step != backupMovePromote || current.Promote == nil ||
			current.Promote.JobID != state.JobID || current.Promote.Repair != nil {
			return jobs.ErrPauseChanged
		}
		if err := o.checkPromotionRepairRevision(ctx, &tx, *current, e); err != nil {
			return err
		}
		current.Promote.Repair = e
		return nil
	})
	return err == nil, err
}

func verifiedRepairReplicas(rows []docker.Container, image string, count int) ([]string, error) {
	if len(rows) != count {
		return nil, errs.Conflictf("The target replica inventory changed after release review.")
	}
	ids := make([]string, 0, count)
	for _, c := range rows {
		if c.ID == "" || c.State != "running" || c.Health != "" && c.Health != "healthy" ||
			c.Image != image && c.Labels[deploy.LabelRef] != image {
			return nil, errs.Conflictf("A target replica is unfamiliar, unready, or no longer runs the approved image.")
		}
		ids = append(ids, c.ID)
	}
	return job.LockSet(ids...), nil
}

func (o *Orchestrator) markPromotionRepairStart(ctx context.Context, moveID, jobID, tileID string) error {
	return o.mutateBackupMove(ctx, moveID, jobID, func(ctx context.Context, tx store.Tx, _ *EnvMove, current *backupMoveOperation) error {
		a := current.Promote
		if current.State != moveStepRunning || current.Step != backupMovePromote || a == nil || a.Repair == nil {
			return jobs.ErrPauseChanged
		}
		if err := o.checkPromotionRepairRevision(ctx, &tx, *current, a.Repair); err != nil {
			return err
		}
		i := slices.IndexFunc(a.Repair.Tiles, func(t promotionRepairTile) bool { return t.ID == tileID })
		if i < 0 || !a.Repair.Tiles[i].Rollout || a.Repair.Tiles[i].Attempted {
			return jobs.ErrPauseChanged
		}
		a.Repair.Tiles[i].Attempted = true
		if current.Recovery == BackupMoveRepair {
			a.Repair.RepairStarted = true
		}
		return nil
	})
}

func (o *Orchestrator) recordRepairReplicaCreated(ctx context.Context, moveID, jobID, tileID string, ordinal int, id string) error {
	return o.mutateBackupMove(ctx, moveID, jobID, func(ctx context.Context, tx store.Tx, _ *EnvMove, current *backupMoveOperation) error {
		a := current.Promote
		if current.State != moveStepRunning || current.Step != backupMovePromote || current.Recovery != BackupMoveRepair ||
			a == nil || a.Repair == nil || id == "" {
			return jobs.ErrPauseChanged
		}
		if err := o.checkPromotionRepairRevision(ctx, &tx, *current, a.Repair); err != nil {
			return err
		}
		i := slices.IndexFunc(a.Repair.Tiles, func(t promotionRepairTile) bool { return t.ID == tileID })
		if i < 0 {
			return jobs.ErrPauseChanged
		}
		record := &a.Repair.Tiles[i]
		if !record.Attempted || ordinal != len(record.Created)+1 || ordinal > record.Count || slices.Contains(record.Created, id) {
			return jobs.ErrPauseChanged
		}
		record.Created = append(record.Created, id)
		return nil
	})
}

func (o *Orchestrator) recordPromotionRepairReplicas(ctx context.Context, moveID, jobID, tileID string) error {
	_, state, err := loadBackupMove(ctx, o.store.Moves, moveID)
	if err != nil {
		return err
	}
	if state.JobID != jobID || state.Promote == nil || state.Promote.Repair == nil {
		return jobs.ErrPauseChanged
	}
	tr := state.Promote.Repair.Tiles
	i := slices.IndexFunc(tr, func(t promotionRepairTile) bool { return t.ID == tileID })
	if i < 0 || !tr[i].Attempted {
		return jobs.ErrPauseChanged
	}
	rows, err := o.docker.List(docker.WithNode(ctx, state.Plan.To), map[string]string{tile.LabelTile: tileID, tile.LabelRole: "replica"})
	if err != nil {
		return err
	}
	ids, err := verifiedRepairReplicas(rows, tr[i].Image, tr[i].Count)
	if err != nil {
		return err
	}
	if state.Recovery == BackupMoveRepair && !slices.Equal(ids, job.LockSet(tr[i].Created...)) {
		return errs.Conflictf("The repaired replicas do not match the containers recorded before start.")
	}
	return o.mutateBackupMove(ctx, moveID, jobID, func(ctx context.Context, tx store.Tx, _ *EnvMove, current *backupMoveOperation) error {
		a := current.Promote
		if current.State != moveStepRunning || current.Step != backupMovePromote || a == nil ||
			a.Repair == nil || !a.Repair.Tiles[i].Attempted || a.Repair.Tiles[i].ID != tileID {
			return jobs.ErrPauseChanged
		}
		if err := o.checkPromotionRepairRevision(ctx, &tx, *current, a.Repair); err != nil {
			return err
		}
		a.Repair.Tiles[i].Replicas = ids
		return nil
	})
}

func (o *Orchestrator) checkPromotionRepairRevision(ctx context.Context, tx *store.Tx, state backupMoveOperation, proof *promotionRepairEvidence) error {
	p, a := state.Plan, state.Promote
	p.Release = &a.ReleaseID
	revision, err := o.backupMoveConfigRevision(ctx, tx, p, state.ActorID, state.KeyID)
	if err != nil || revision == "" || revision != proof.ConfigRevision {
		return errors.Join(errs.Conflictf("The target configuration changed after the release metadata was recorded."), err)
	}
	revision, err = o.movePromoteReleaseRevision(ctx, tx, p, a.ReleaseID, state.ActorID, state.KeyID)
	if err != nil || revision == "" || revision != proof.ReleaseRevision {
		return errors.Join(errs.Conflictf("The reviewed release or its fixed images changed."), err)
	}
	return nil
}

// PlanBackupMoveRepair rechecks a stopped operation and binds a fresh review
// to the exact unattempted replicas, the destination, and the pinned release.
func (o *Orchestrator) PlanBackupMoveRepair(ctx context.Context, by *Principal, envID, moveID string) (BackupMoveRepairPlan, error) {
	if by == nil || !o.moveRepairAdmin(ctx, by.User.ID, by.KeyID) {
		return BackupMoveRepairPlan{}, errs.ErrRefused
	}
	m, state, err := loadBackupMove(ctx, o.store.Moves, moveID)
	if err != nil {
		return BackupMoveRepairPlan{}, err
	}
	if m.EnvID != envID {
		return BackupMoveRepairPlan{}, errs.ErrNotFound
	}
	return o.planBackupMoveRepair(ctx, m, state, by)
}

func (o *Orchestrator) planBackupMoveRepair(ctx context.Context, m EnvMove, state backupMoveOperation, by *Principal) (BackupMoveRepairPlan, error) {
	if m.FinishedAt != nil || state.recoveryAction() != BackupMoveRepair {
		return BackupMoveRepairPlan{}, errs.Conflictf("There are no proven unattempted replica slots to repair for this move.")
	}
	j, err := o.jobs.Get(ctx, state.JobID)
	if err != nil || j.FinishedAt == nil || !job.Terminal(j.State) || j.OperationID != m.ID || j.Lane != job.System {
		return BackupMoveRepairPlan{}, errors.Join(jobs.ErrPauseChanged, err)
	}
	target, err := o.verifyPromotionRepair(ctx, m, state, true)
	if err != nil {
		return BackupMoveRepairPlan{}, err
	}
	a := state.Promote
	out := BackupMoveRepairPlan{MoveID: m.ID, JobID: state.JobID, Step: state.Step, Target: state.Plan.ToName,
		ReleaseID: a.ReleaseID, ReleaseNumber: a.ReleaseNumber}
	missing, _ := a.Repair.missing()
	for _, tr := range missing {
		slot := BackupMoveRepairSlot{Tile: tr.Slug, Replicas: tr.Count}
		for i := 1; i <= tr.Count; i++ {
			slot.Ordinals = append(slot.Ordinals, i)
		}
		out.Slots = append(out.Slots, slot)
	}
	slices.SortFunc(out.Slots, func(a, b BackupMoveRepairSlot) int { return strings.Compare(a.Tile, b.Tile) })
	digest := hmac.New(sha256.New, []byte(o.cfg.SecretsKey))
	_ = json.NewEncoder(digest).Encode([]any{"move-promotion-repair-1", out, state.ActorID, state.KeyID, by.User.ID, by.KeyID,
		state.Plan, state.Backups, state.TargetStorage, a.ReleaseID, a.Ticked, a.ReviewDigest, a.Repair, target})
	out.Review = hex.EncodeToString(digest.Sum(nil))
	return out, nil
}

func (o *Orchestrator) verifyPromotionRepair(ctx context.Context, m EnvMove, state backupMoveOperation, checkArchives bool) (backupPromotedTarget, error) {
	p, a := state.Plan, state.Promote
	proof := a.Repair
	env, err := o.store.Environments.Get(ctx, p.EnvID)
	if err != nil || env.NodeID != p.To || env.PlacementID != p.Placement || env.PinPlacementID == nil ||
		*env.PinPlacementID != p.Placement || !sameMoveRelease(env.ReleaseID, &a.ReleaseID) {
		return backupPromotedTarget{}, errors.Join(errs.Conflictf("The reviewed release is no longer on the move's target."), err)
	}
	placement, err := o.store.Placements.Get(ctx, p.Placement)
	if err != nil || placement.NodeID != p.To {
		return backupPromotedTarget{}, errors.Join(errs.Conflictf("The reviewed placement changed."), err)
	}
	by, err := o.movePromotePrincipal(ctx, state)
	if err != nil {
		return backupPromotedTarget{}, err
	}
	if ok, err := o.mayPlace(ctx, by, p.EnvID); err != nil || !ok {
		return backupPromotedTarget{}, errors.Join(err, errs.ErrRefused)
	}
	if err := o.checkPromotionRepairRevision(ctx, nil, state, proof); err != nil {
		return backupPromotedTarget{}, err
	}
	if err := o.nodeUp(ctx, p.To); err != nil {
		return backupPromotedTarget{}, err
	}
	target := backupPromotedTarget{Images: map[string]string{}}
	fresh, err := o.store.Tiles.ListByEnv(ctx, p.EnvID)
	if err != nil {
		return target, err
	}
	for _, tr := range proof.Tiles {
		target.Tiles = append(target.Tiles, tr.ID)
		if tr.Count > 0 {
			target.Running = append(target.Running, tr.ID)
			target.Images[tr.ID] = tr.Image
		}
		i := slices.IndexFunc(fresh, func(t store.Tile) bool { return t.ID == tr.ID && t.Slug == tr.Slug })
		if i < 0 {
			return target, errs.Conflictf("The target tile inventory changed after review.")
		}
		if tr.Rollout {
			ok, err := o.deploy.RepairableImage(ctx, fresh[i], env)
			if err != nil || !ok {
				return target, errors.Join(errs.Conflictf("A replica is no longer eligible for add-only repair."), err)
			}
			if err := o.checkRepairInputs(ctx, fresh[i], env, tr); err != nil {
				return target, err
			}
		}
		rows, err := o.docker.List(docker.WithNode(ctx, p.To), map[string]string{tile.LabelTile: tr.ID, tile.LabelRole: "replica"})
		if err != nil {
			return target, err
		}
		ids, err := verifiedRepairReplicas(rows, tr.Image, len(tr.Replicas))
		if err != nil || !slices.Equal(ids, tr.Replicas) {
			return target, errors.Join(errs.Conflictf("The reviewed target replicas changed."), err)
		}
		target.Replicas = append(target.Replicas, ids...)
	}
	if !slices.Equal(job.LockSet(ids(fresh)...), target.Tiles) {
		return target, errs.Conflictf("The target tile inventory changed after review.")
	}
	target.Replicas = job.LockSet(target.Replicas...)
	if err := o.verifyMoveTargetStorage(ctx, m, &state); err != nil {
		return target, err
	}
	candidate := *a
	candidate.Applied = &target
	state.Promote = &candidate // source verification uses the old approved inventory
	if checkArchives {
		return target, o.verifyBackupMoveSourceAndArchives(ctx, m, &state)
	}
	return target, o.verifyBackupMoveSource(ctx, &state)
}

func (o *Orchestrator) runBackupMoveRepair(ctx context.Context, r *jobs.Run, m EnvMove, state *backupMoveOperation) error {
	a := state.Promote
	if a == nil || a.Repair == nil || !o.moveRepairAdmin(ctx, r.Job.ActorID, r.Job.ActorKeyID) {
		return errs.ErrRefused
	}
	missing, ok := a.Repair.missing()
	if !ok {
		return jobs.ErrPauseChanged
	}
	p := state.Plan
	ctx = docker.WithNode(withBackupMove(ctx, m.ID), p.To)
	ctx = startguard.With(ctx, func() error { return o.runGateEnv(ctx, p.EnvID) })
	if _, err := o.verifyPromotionRepair(ctx, m, *state, true); err != nil {
		return err
	}
	for _, tr := range missing {
		t, err := o.store.Tiles.Get(ctx, tr.ID)
		if err != nil {
			return err
		}
		prepared := hmac.New(sha256.New, []byte(o.cfg.SecretsKey))
		replicaRepair := deploy.ReplicaRepair{
			Inputs: prepared,
			BeforeStart: func() error {
				if !hmac.Equal([]byte(tr.Inputs), []byte(hex.EncodeToString(prepared.Sum(nil)))) {
					return errs.Conflictf("The prepared replica inputs differ from the reviewed inputs.")
				}
				_, current, err := loadBackupMove(ctx, o.store.Moves, m.ID)
				if err != nil {
					return err
				}
				if current.JobID != r.Job.ID || current.Promote == nil || current.Promote.Repair == nil || current.Recovery != BackupMoveRepair {
					return jobs.ErrPauseChanged
				}
				if _, err := o.verifyPromotionRepair(ctx, m, current, false); err != nil {
					return err
				}
				return o.markPromotionRepairStart(ctx, m.ID, r.Job.ID, tr.ID)
			},
			CheckInputs: func() error {
				fresh, err := o.store.Tiles.Get(ctx, tr.ID)
				if err != nil {
					return err
				}
				env, err := o.store.Environments.Get(ctx, p.EnvID)
				if err != nil {
					return err
				}
				return o.checkRepairInputs(ctx, fresh, env, tr)
			},
			Created: func(ordinal int, id string) error {
				return o.recordRepairReplicaCreated(ctx, m.ID, r.Job.ID, tr.ID, ordinal, id)
			},
		}
		if err := o.deploy.AddMissingReplicas(ctx, t, tr.Image, tr.Count, r.Log, replicaRepair); err != nil {
			return err
		}
		if err := o.recordPromotionRepairReplicas(ctx, m.ID, r.Job.ID, tr.ID); err != nil {
			return err
		}
	}
	_, current, err := loadBackupMove(ctx, o.store.Moves, m.ID)
	if err != nil {
		return err
	}
	return o.verifyRepairedPromotion(ctx, m, current, r.Log)
}

func (o *Orchestrator) verifyRepairedPromotion(ctx context.Context, m EnvMove, current backupMoveOperation, log io.Writer) error {
	if current.Promote == nil || current.Promote.Repair == nil || !current.Promote.Repair.repaired() {
		return jobs.ErrPauseChanged
	}
	target, err := o.verifyPromotionRepair(ctx, m, current, true)
	if err != nil {
		return err
	}
	p := current.Plan
	ctx = docker.WithNode(withBackupMove(ctx, m.ID), p.To)
	ctx = startguard.With(ctx, func() error { return o.runGateEnv(ctx, p.EnvID) })
	env, err := o.store.Environments.Get(ctx, p.EnvID)
	if err != nil {
		return err
	}
	// The replica journal is durable by now. A route failure leaves it
	// available for keep-target recovery to retry without starting replicas.
	for _, tr := range current.Promote.Repair.Tiles {
		if len(tr.Created) == 0 {
			continue
		}
		t, err := o.store.Tiles.Get(ctx, tr.ID)
		if err != nil {
			return err
		}
		if err := o.deploy.PublishRepairRoute(ctx, t, env, tr.Replicas, log); err != nil {
			return fmt.Errorf("publish the repaired route for %s: %w", tr.Slug, err)
		}
	}
	if err := o.mutateBackupMove(ctx, m.ID, current.JobID, func(ctx context.Context, tx store.Tx, _ *EnvMove, row *backupMoveOperation) error {
		if row.State != moveStepRunning || row.Step != backupMovePromote || row.Recovery != BackupMoveRepair && row.Recovery != BackupMoveKeepTarget ||
			row.Promote == nil || row.Promote.Repair == nil {
			return jobs.ErrPauseChanged
		}
		if err := o.checkPromotionRepairRevision(ctx, &tx, *row, row.Promote.Repair); err != nil {
			return err
		}
		row.Promote.Candidate, row.Promote.CandidateRevision = &target, row.Promote.Repair.ConfigRevision
		return nil
	}); err != nil {
		return err
	}
	current.Promote.Candidate, current.Promote.CandidateRevision = &target, current.Promote.Repair.ConfigRevision
	verified := current.withPromotionCandidate()
	if err := o.refreshRecoveredPromotionRoutes(ctx, verified.targetPlan()); err != nil {
		return err
	}
	if err := o.verifyMoveTarget(ctx, m, &verified, o.verifyBackupMoveWorkloads); err != nil {
		return err
	}
	return o.recordMovePromotionVerified(ctx, m.ID, current.JobID)
}
