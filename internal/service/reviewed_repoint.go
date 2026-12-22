package service

import (
	"context"
	"crypto/hmac"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/authz"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/move"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

const backupMoveDowntime = "while backed up, restored, and restarted"

// repointReview keeps the original placement and exact membership with the
// plans still eligible for dispatch when a child is interrupted.
type repointReview struct {
	Placement, From, To string
	PinName             string
	Placements          []string
	Envs                []string
	Moves               []plannedBackupMove
}

// A stripe serializes duplicate dispatch notifications for the same parent
// without keeping a lock for every operation ever recorded.
var reviewedMoveLocks [32]sync.Mutex

func reviewedMoveLock(id string) *sync.Mutex {
	h := fnv.New32a()
	_, _ = h.Write([]byte(id))
	return &reviewedMoveLocks[h.Sum32()%uint32(len(reviewedMoveLocks))]
}

func (o *Orchestrator) planRepointEnv(ctx context.Context, p store.Placement, to, envID string, sizes map[string]int64) (plannedBackupMove, error) {
	env, err := o.store.Environments.Get(ctx, envID)
	if err != nil {
		return plannedBackupMove{}, err
	}
	if env.PlacementID != p.ID {
		return plannedBackupMove{}, errs.Conflictf("The environment's placement changed. Review the move again.")
	}
	st, err := o.store.Stacks.Get(ctx, env.StackID)
	if err != nil {
		return plannedBackupMove{}, err
	}
	from := p.NodeID
	p.NodeID = to
	return o.planBackupMoveTo(ctx, env, st, p, BackupEnvMoveReview{sizes: sizes}, from)
}

func (o *Orchestrator) moveStorageLabel(ctx context.Context, p plannedBackupMove) string {
	if p.Destination == "" {
		return "No volumes to copy"
	}
	dest, err := o.backups.For(ctx, p.OrgID, p.Destination)
	if err != nil {
		return "Backup destination changed"
	}
	return fmt.Sprintf("%s through %s", plural(len(p.Volumes), "volume"), dest.Name)
}

func (o *Orchestrator) repointRevision(p repointReview, actor, key string) string {
	return o.moveReviewDigest("placement-repoint-1", p, actor, key)
}

// ReviewPlacementMove is the panel and API preview, with a review bound to
// the authenticated principal who may use it.
func (o *Orchestrator) ReviewPlacementMove(ctx context.Context, by *Principal, placement, to string) (PlacementMovePlan, error) {
	if by == nil || !by.Access.Admin {
		return PlacementMovePlan{}, errs.ErrRefused
	}
	plan, err := o.PlanPlacementMove(ctx, placement, to)
	if err == nil && len(plan.review.Moves) > 0 {
		plan.Review = o.repointRevision(plan.review, by.User.ID, by.KeyID)
	}
	return plan, err
}

func (o *Orchestrator) acceptRepoint(ctx context.Context, by *Principal, p repointReview, review []string) error {
	if approved, _ := ctx.Value(configMovesKey{}).(configMoves); approved.repoints[p.Placement] == o.repointRevision(p, "", "") {
		return nil
	}
	if len(review) != 1 || !hmac.Equal([]byte(review[0]), []byte(o.repointRevision(p, by.User.ID, by.KeyID))) {
		return errs.Conflictf("The placement move needs review. Open a fresh plan before moving it.")
	}
	return nil
}

func (o *Orchestrator) beginReviewedRepoint(ctx context.Context, by *Principal, plan PlacementMovePlan) (Job, error) {
	if !by.Access.Admin {
		return Job{}, errs.ErrRefused
	}
	review, err := json.Marshal(plan.review)
	if err != nil {
		return Job{}, err
	}
	pm := store.PlacementMove{ID: uuid.NewString(), PlacementID: plan.review.Placement, FromNode: plan.review.From, ToNode: plan.review.To,
		By: by.User.ID, KeyID: by.KeyID, State: pmRunning, StartedAt: time.Now().UTC(), Review: string(review)}
	err = o.store.Tx(ctx, func(tx store.Tx) error {
		if err := verifyRepointInventory(ctx, tx.Tables, pm, plan.review); err != nil {
			return err
		}
		if err := noConcurrentPlacementMove(ctx, tx.Tables, pm.ID, []string{pm.PlacementID}); err != nil {
			return err
		}
		return tx.PlacementMoves.Create(ctx, pm)
	})
	if err != nil {
		return Job{}, err
	}
	o.pmAudit(ctx, by, auditPlacementMove, "placement", pm.PlacementID, fmt.Sprintf("%s: %s → %s", plan.Placement, plan.From, plan.To))
	return o.dispatchReviewedRepoint(ctx, pm.ID, false)
}

func verifyRepointInventory(ctx context.Context, tables store.Tables, pm store.PlacementMove, r repointReview) error {
	p, err := tables.Placements.Get(ctx, pm.PlacementID)
	if err != nil {
		return err
	}
	envs, err := tables.Environments.ListByPlacement(ctx, p.ID)
	if err != nil {
		return err
	}
	ids := make([]string, 0, len(envs))
	for _, env := range envs {
		ids = append(ids, env.ID)
	}
	slices.Sort(ids)
	if p.NodeID != pm.FromNode || r.From != pm.FromNode || r.To != pm.ToNode || r.Placement != p.ID || !slices.Equal(ids, r.Envs) {
		return errs.Conflictf("The placement or its environments changed. Review a fresh plan.")
	}
	return nil
}

// Each child claims its two nodes until the whole child completes. Schedule
// the next child only after those pauses are released. A failed child that
// has touched a node stays in the existing recovery workflow.
func (o *Orchestrator) dispatchReviewedRepoint(ctx context.Context, id string, retry bool) (Job, error) {
	next, settled, err := o.dispatchReviewedRepointLocked(ctx, id, retry)
	if settled {
		o.kickMesh()
		if err := o.sync.Sync(ctx); err != nil {
			slog.Warn("placement move: route refresh", "move", id, "err", err)
		}
	}
	return next, err
}

func (o *Orchestrator) dispatchReviewedRepointLocked(ctx context.Context, id string, retry bool) (Job, bool, error) {
	mu := reviewedMoveLock(id)
	mu.Lock()
	defer mu.Unlock()
	read, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	pm, err := o.store.PlacementMoves.Get(read, id)
	if err != nil {
		return Job{}, false, err
	}
	if retry && pm.State != pmFailed && pm.State != pmRunning {
		return Job{}, false, errs.Conflictf("The placement move is %s. Use its current step to recover any paused environment.", pm.State)
	}
	if !retry && pm.State != pmRunning {
		return Job{}, false, nil
	}
	var r repointReview
	if err := json.Unmarshal([]byte(pm.Review), &r); err != nil {
		return Job{}, false, err
	}
	// An unfinished child holds its pauses until an administrator recovers
	// it. Keep the parent running so recovery stays possible, and revalidate
	// the batch's authority only once no child is open.
	for _, p := range r.Moves {
		latest, err := latestRepointChild(read, o.store.Moves, pm.ID, p.EnvID)
		if err != nil {
			return Job{}, false, err
		}
		if latest.ID != "" && latest.FinishedAt == nil {
			if retry {
				return Job{}, false, errs.Conflictf("An environment move is still open. Check its current step before retrying.")
			}
			return Job{}, false, nil
		}
	}
	next, err := o.nextReviewedRepoint(ctx, pm, r, retry)
	record, done := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer done()
	if err != nil {
		now := time.Now().UTC()
		return Job{}, false, errors.Join(err, o.store.PlacementMoves.SetState(record, id, pmFailed, err.Error(), &now))
	}
	if pm.PinScope != "" {
		next.PinMoveID = pm.ID
	}
	if next.ID == "" && pm.PinScope == "" {
		current, err := o.store.PlacementMoves.Get(record, id)
		return next, err == nil && current.State == pmDone, err
	}
	return next, false, nil
}

func (o *Orchestrator) nextReviewedRepoint(ctx context.Context, pm store.PlacementMove, r repointReview, retry bool) (Job, error) {
	by, err := o.movePromotePrincipal(ctx, backupMoveOperation{ActorID: pm.By, KeyID: pm.KeyID})
	if err != nil {
		return Job{}, err
	}
	if pm.PinScope == "" {
		if err := verifyRepointInventory(ctx, o.store.Tables, pm, r); err != nil {
			return Job{}, err
		}
		if authz.Can(by.Access, "node.manage", authz.Resource{}) != nil {
			return Job{}, errs.ErrRefused
		}
	}
	var pending []plannedBackupMove
	for _, p := range r.Moves {
		latest, err := latestRepointChild(ctx, o.store.Moves, pm.ID, p.EnvID)
		if err != nil {
			return Job{}, err
		}
		switch {
		case latest.Phase == move.Done && latest.FinishedAt != nil:
			env, err := o.store.Environments.Get(ctx, p.EnvID)
			if err != nil || env.NodeID != p.To || env.PlacementID != p.Placement {
				return Job{}, errors.Join(err, errs.Conflictf("A completed environment changed nodes. Review a fresh plan."))
			}
		case latest.ID != "" && latest.FinishedAt == nil:
			return Job{}, nil // its pause must be recovered before dispatch continues
		case latest.ID != "" && !retry && pm.State == pmRunning:
			return Job{}, errs.Conflictf("An environment move stopped before changing the source. Inspect it and retry the placement move.")
		default:
			pending = append(pending, p)
		}
	}
	if len(pending) == 0 {
		if pm.PinScope != "" {
			now := time.Now().UTC()
			return Job{}, o.store.PlacementMoves.SetState(ctx, pm.ID, pmDone, "", &now)
		}
		err := o.store.Tx(ctx, func(tx store.Tx) error {
			if err := verifyRepointInventory(ctx, tx.Tables, pm, r); err != nil {
				return err
			}
			for _, p := range r.Moves {
				child, err := latestRepointChild(ctx, tx.Moves, pm.ID, p.EnvID)
				if err != nil {
					return err
				}
				env, err := tx.Environments.Get(ctx, p.EnvID)
				if err != nil {
					return err
				}
				if child.Phase != move.Done || child.FinishedAt == nil || env.NodeID != pm.ToNode {
					return errs.Conflictf("An environment has not finished on the reviewed target.")
				}
			}
			if err := tx.Placements.SetNode(ctx, pm.PlacementID, pm.ToNode); err != nil {
				return err
			}
			now := time.Now().UTC()
			return tx.PlacementMoves.SetState(ctx, pm.ID, pmDone, "", &now)
		})
		if err != nil {
			return Job{}, err
		}
		return Job{}, nil
	}
	if retry {
		// Normal dispatch queues the reviewed facts and the stop job probes
		// them before touching the source. A retry also checks every
		// outstanding environment before starting any of them again.
		for _, p := range pending {
			if err := o.checkOutstandingPlacementMove(ctx, pm, p, by); err != nil {
				return Job{}, err
			}
		}
		if err := o.store.Tx(ctx, func(tx store.Tx) error {
			placements := append(slices.Clone(r.Placements), pm.PlacementID)
			if err := noConcurrentPlacementMove(ctx, tx.Tables, pm.ID, placements); err != nil {
				return err
			}
			return tx.PlacementMoves.SetState(ctx, pm.ID, pmRunning, "", nil)
		}); err != nil {
			return Job{}, err
		}
	}
	p := pending[0]
	p.ParentID = pm.ID
	return o.beginBackupMove(ctx, by, p, nil)
}

func (o *Orchestrator) checkOutstandingPlacementMove(ctx context.Context, pm store.PlacementMove, p plannedBackupMove, by *Principal) error {
	var got plannedBackupMove
	var preflightErr error
	if pm.PinScope == "" {
		placement, err := o.store.Placements.Get(ctx, pm.PlacementID)
		if err != nil {
			return err
		}
		got, preflightErr = o.planRepointEnv(ctx, placement, pm.ToNode, p.EnvID, nil)
	} else {
		if ok, err := o.mayPlace(ctx, by, p.EnvID); err != nil || !ok {
			return errors.Join(err, errs.ErrRefused)
		}
		env, err := o.store.Environments.Get(ctx, p.EnvID)
		if err != nil {
			return err
		}
		placement, err := o.resolveWith(ctx, envLikeOf(env), nil)
		if err != nil || placement.ID != p.Placement {
			return errors.Join(err, errs.Conflictf("The pin no longer resolves to the approved placement. Review a fresh plan."))
		}
		got, preflightErr = o.backupMovePlan(ctx, by, BackupEnvMoveReview{EnvID: p.EnvID, Placement: placement.Name, KeepDNS: p.KeepDNS, scopePin: true})
	}
	if preflightErr != nil {
		return preflightErr
	}
	if o.backupMoveRevision(got, "", "") != o.backupMoveRevision(p, "", "") {
		return errs.Conflictf("The approved placement move changed. Review a fresh plan.")
	}
	return nil
}

func latestRepointChild(ctx context.Context, moves store.MoveStore, parentID, envID string) (EnvMove, error) {
	rows, err := moves.ListByEnv(ctx, envID)
	var latest EnvMove
	for _, row := range rows {
		if row.PlacementMoveID != nil && *row.PlacementMoveID == parentID && (latest.ID == "" || row.StartedAt.After(latest.StartedAt)) {
			latest = row
		}
	}
	return latest, err
}

func (o *Orchestrator) dispatchRepointAfterStep(ctx context.Context, id string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	m, err := o.store.Moves.Get(ctx, id)
	if err != nil || m.PlacementMoveID == nil || m.FinishedAt == nil {
		return
	}
	if _, err := o.dispatchReviewedRepoint(ctx, *m.PlacementMoveID, false); err != nil {
		slog.Warn("placement move stopped", "move", *m.PlacementMoveID, "err", err)
	}
}

func (o *Orchestrator) resumeReviewedRepoints(ctx context.Context) error {
	rows, err := o.store.PlacementMoves.ListRunning(ctx)
	if err != nil {
		return err
	}
	for _, pm := range rows {
		if pm.Review != "" {
			if _, err := o.dispatchReviewedRepoint(ctx, pm.ID, false); err != nil {
				slog.Warn("placement move stopped on startup", "move", pm.ID, "err", err)
			}
		}
	}
	return nil
}

// A scope pin may share node pauses across environments. Persist all
// approved children before starting the first one, just as for a repoint.
func (o *Orchestrator) prepareReviewedPinBatch(ctx context.Context, pp pinChange) (store.PlacementMove, error) {
	approved, _ := ctx.Value(configMovesKey{}).(configMoves)
	var moves []plannedBackupMove
	for _, pl := range pp.plans {
		if pl.backup == nil {
			continue
		}
		if approved.by == nil || approved.pins[pl.backup.EnvID] != pl.revision {
			return store.PlacementMove{}, errs.Conflictf("Review this placement change before moving environments.")
		}
		if ok, err := o.mayPlace(ctx, approved.by, pl.backup.EnvID); err != nil || !ok {
			return store.PlacementMove{}, errors.Join(err, errs.ErrRefused)
		}
		if _, err := o.offers(ctx, approved.by, pl.backup.OrgID, pl.backup.ToName); err != nil {
			return store.PlacementMove{}, err
		}
		moves = append(moves, *pl.backup)
	}
	if len(moves) == 0 {
		return store.PlacementMove{}, nil
	}
	review, err := json.Marshal(repointReview{Moves: moves, PinName: pp.pinName, Placements: pp.affectedPlacements()})
	if err != nil {
		return store.PlacementMove{}, err
	}
	first, by := moves[0], approved.by
	return store.PlacementMove{ID: uuid.NewString(), PlacementID: first.Placement, FromNode: first.From, ToNode: first.To,
		PinScope: pp.scope, By: by.User.ID, KeyID: by.KeyID, State: pmRunning, StartedAt: time.Now().UTC(), Review: string(review)}, nil
}

func (pp pinChange) affectedPlacements() []string {
	var ids []string
	for _, m := range pp.moves {
		ids = append(ids, m.Env.PlacementID, m.New.ID)
	}
	slices.Sort(ids)
	return slices.DeleteFunc(slices.Compact(ids), func(id string) bool { return id == "" })
}

// Effective pin changes and repoints must agree on the membership and node
// mapping of each logical placement until the existing operation settles.
func noConcurrentPlacementMove(ctx context.Context, tables store.Tables, except string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	running, err := tables.PlacementMoves.ListRunning(ctx)
	if err != nil {
		return err
	}
	for _, pm := range running {
		if pm.ID == except {
			continue
		}
		inUse := []string{pm.PlacementID}
		if pm.Review != "" {
			var r repointReview
			if err := json.Unmarshal([]byte(pm.Review), &r); err != nil {
				return err
			}
			inUse = append(inUse, r.Placements...)
		}
		if slices.ContainsFunc(inUse, func(id string) bool { return slices.Contains(ids, id) }) {
			return errs.Conflictf("A placement move already uses one of these placements. Wait for it to finish.")
		}
	}
	return nil
}

// The approved children and the pin are written by the same transaction,
// before any child can claim its nodes.
func (o *Orchestrator) recordReviewedPinBatch(ctx context.Context, tx store.Tx, pm store.PlacementMove, pp pinChange) error {
	if pp.scope == "" {
		return nil
	}
	last, err := tx.PlacementMoves.LatestPin(ctx, pp.scope)
	if err == nil && last.State == pmRunning {
		return errs.Conflictf("An approved pin move is still running. Check its environments for progress.")
	}
	if err != nil && !errors.Is(err, errs.ErrNotFound) {
		return err
	}
	if err := noConcurrentPlacementMove(ctx, tx.Tables, pm.ID, pp.affectedPlacements()); err != nil || pm.ID == "" {
		return err
	}
	for _, pl := range pp.plans {
		if p := pl.backup; p != nil {
			if err := verifyBackupMovePlacement(ctx, tx.Tables, *p); err != nil {
				return err
			}
			revision, err := o.backupMoveConfigRevision(ctx, &tx, *p, pm.By, pm.KeyID)
			if err != nil || revision != p.Revision {
				return errors.Join(err, errs.Conflictf("The approved environment configuration changed. Review a fresh plan."))
			}
		}
	}
	return tx.PlacementMoves.Create(ctx, pm)
}

// Reapplying a pin that is already set can resume a failed batch with its
// durable approval. A pin to a different placement gets a new review.
func (o *Orchestrator) retryReviewedPin(ctx context.Context, by *Principal, pp pinChange) ([]Job, error) {
	if by == nil {
		return nil, nil
	}
	pm, err := o.store.PlacementMoves.LatestPin(ctx, pp.scope)
	if errors.Is(err, errs.ErrNotFound) || err == nil && pm.State == pmDone {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var r repointReview
	if err := json.Unmarshal([]byte(pm.Review), &r); err != nil {
		return nil, err
	}
	if r.PinName != pp.pinName {
		return nil, nil
	}
	for _, p := range r.Moves {
		if ok, err := o.mayPlace(ctx, by, p.EnvID); err != nil || !ok {
			return nil, errors.Join(err, errs.ErrRefused)
		}
	}
	j, err := o.dispatchReviewedRepoint(ctx, pm.ID, true)
	if err != nil || j.ID == "" {
		return nil, err
	}
	return []Job{j}, nil
}

// PinProgress describes the whole batch without exposing node names or
// provider errors to org readers. The pin itself may already be saved.
type PinProgress struct {
	Revision                  string
	Moving, Attention, Failed bool
}

func (o *Orchestrator) PinProgress(ctx context.Context, kind, id string) (PinProgress, error) {
	pm, err := o.store.PlacementMoves.LatestPin(ctx, kind+":"+id)
	if errors.Is(err, errs.ErrNotFound) {
		return PinProgress{}, nil
	}
	if err != nil {
		return PinProgress{}, err
	}
	state := pinMoveState(pm)
	return PinProgress{Revision: pm.ID + "/" + state, Moving: pm.State == pmRunning, Attention: state == moveNeedsAttention, Failed: state == pmFailed}, nil
}

func pinMoveState(pm store.PlacementMove) string {
	if pm.State == pmRunning && pm.Error != "" {
		return moveNeedsAttention
	}
	return pm.State
}
