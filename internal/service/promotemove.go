package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/deploy"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/promote"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/startguard"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// PromoteMoveReview covers exactly one existing environment and the release
// whose file pins it to another node. Ticked are optional rows from that review.
type PromoteMoveReview struct {
	EnvID         string   `json:"-"`
	ReleaseID     string   `json:"release_id"`
	DestinationID string   `json:"destination_id,omitempty"`
	KeepDNS       bool     `json:"keep_dns,omitempty"`
	Review        string   `json:"review,omitempty"`
	Ticked        []string `json:"ticked,omitempty"`
}

type PromoteMovePlan struct {
	PromoteMoveReview
	Move    BackupEnvMovePlan `json:"move"`
	Release *Plan             `json:"release"`
}

type backupMovePromotion struct {
	ReleaseID, JobID               string
	ReleaseNumber                  int
	ReviewDigest, ChangesDigest    string
	SourceRevision, TargetRevision string
	Ticked                         []string
	Candidate                      *backupPromotedTarget
	CandidateRevision              string
	Applied                        *backupPromotedTarget
	Repair                         *promotionRepairEvidence
}

type backupPromotedTarget struct {
	Tiles, Running []string
	Images         map[string]string
	Replicas       []string
}

func (o *Orchestrator) PlanPromoteMove(ctx context.Context, by *Principal, req PromoteMoveReview) (PromoteMovePlan, error) {
	p, changes, approval, err := o.planPromoteMove(ctx, by, req)
	if err != nil {
		return PromoteMovePlan{}, err
	}
	req.DestinationID = p.Destination
	req.Review = o.promoteMoveReviewDigest(p, approval, by)
	changes.Blockers = nil // the dedicated review covers this move
	move, err := o.presentBackupEnvMove(ctx, p, BackupEnvMoveReview{
		EnvID: p.EnvID, Placement: p.ToName, DestinationID: p.Destination, KeepDNS: p.KeepDNS,
	})
	return PromoteMovePlan{PromoteMoveReview: req, Move: move, Release: changes}, err
}

func (o *Orchestrator) StartPromoteMove(ctx context.Context, by *Principal, req PromoteMoveReview) (Job, error) {
	p, _, approval, err := o.planPromoteMove(ctx, by, req)
	if err != nil {
		return Job{}, err
	}
	if req.Review == "" || !hmac.Equal([]byte(req.Review), []byte(o.promoteMoveReviewDigest(p, approval, by))) {
		return Job{}, errs.Conflictf("The move or release plan changed. Review it again.")
	}
	return o.beginBackupMove(ctx, by, p, &approval)
}

func (o *Orchestrator) planPromoteMove(ctx context.Context, by *Principal, req PromoteMoveReview) (plannedBackupMove, *Plan, backupMovePromotion, error) {
	plan, err := o.singleMoveReleasePlan(ctx, by, req.EnvID, req.ReleaseID)
	if err != nil {
		return plannedBackupMove{}, nil, backupMovePromotion{}, err
	}
	ticked := slices.Sorted(slices.Values(req.Ticked))
	for _, key := range ticked {
		if key == "" || !slices.ContainsFunc(plan.Changes, func(c Change) bool { return c.Optional && c.Key == key }) {
			return plannedBackupMove{}, nil, backupMovePromotion{}, errs.Conflictf("A selected release change is no longer in the plan.")
		}
	}
	approval := backupMovePromotion{
		ReleaseID: req.ReleaseID, ReleaseNumber: plan.Release, Ticked: slices.Compact(ticked),
		ReviewDigest: o.movePromoteChanges(plan.Changes, false), ChangesDigest: o.movePromoteChanges(plan.Changes, true),
	}
	p, err := o.backupMovePlan(ctx, by, BackupEnvMoveReview{
		EnvID: req.EnvID, Placement: plan.SingleMove.Refs[0], DestinationID: req.DestinationID, KeepDNS: req.KeepDNS,
	})
	if err != nil {
		return p, nil, approval, err
	}
	approval.SourceRevision, err = o.movePromoteReleaseRevision(ctx, nil, p, approval.ReleaseID, by.User.ID, by.KeyID)
	return p, plan, approval, err
}

func (o *Orchestrator) singleMoveReleasePlan(ctx context.Context, by *Principal, envID, releaseID string) (*Plan, error) {
	ok, err := o.mayPlace(ctx, by, envID)
	if err != nil {
		return nil, err
	}
	if !ok || by.User.ID == "" {
		return nil, errs.Refusedf("An organization owner must approve a move and promote.")
	}
	out, err := o.PlanPromote(promote.WithFixedRelease(ctx), by, envID, releaseID)
	if err != nil {
		return nil, err
	}
	p := out.Plan
	if p.RetainedVolumeChange {
		return nil, errs.Conflictf("Review changes to retained volumes separately before moving and promoting.")
	}
	if len(p.Opens) != 0 {
		return nil, errs.Conflictf("Review opening private addresses separately before moving and promoting.")
	}
	if !p.OnlySingleMove() || p.SingleMove.ScopeID != envID {
		return nil, errs.Conflictf("The release must require just one move of this environment and have no other blockers.")
	}
	for _, c := range p.Changes {
		switch c.Kind {
		case "pin":
			if c.Field != "env" || c.New != p.SingleMove.Refs[0] {
				return nil, errs.Conflictf("Review other placement changes separately before moving and promoting.")
			}
		case "ingress", "exits":
			return nil, errs.Conflictf("Review other placement changes separately before moving and promoting.")
		}
	}
	return p, nil
}

func (o *Orchestrator) movePromoteChanges(changes []Change, afterMove bool) string {
	var rows []string
	for _, c := range changes {
		if afterMove && (c.Kind == "pin" || c.Kind == "dns") {
			continue
		}
		row, _ := json.Marshal(c)
		rows = append(rows, string(row))
	}
	slices.Sort(rows)
	mac := hmac.New(sha256.New, []byte(o.cfg.SecretsKey))
	_ = json.NewEncoder(mac).Encode(rows)
	return hex.EncodeToString(mac.Sum(nil))
}

func (o *Orchestrator) promoteMoveReviewDigest(p plannedBackupMove, a backupMovePromotion, by *Principal) string {
	mac := hmac.New(sha256.New, []byte(o.cfg.SecretsKey))
	_ = json.NewEncoder(mac).Encode([]string{"move-and-promote-1", o.backupMoveRevision(p, by.User.ID, by.KeyID), a.ReleaseID, a.SourceRevision, a.ReviewDigest})
	return hex.EncodeToString(mac.Sum(nil))
}

func (o *Orchestrator) movePromoteReleaseRevision(ctx context.Context, tx *store.Tx, p plannedBackupMove, releaseID, actor, key string) (string, error) {
	payload, _ := json.Marshal(queuedJobTarget{EnvID: p.EnvID, ReleaseID: releaseID})
	return o.jobDispatchRevision(ctx, tx, store.Job{ID: p.EnvID, Kind: string(kindPromote), Payload: string(payload), ActorID: actor, ActorKeyID: key, ReleaseID: &releaseID})
}

func (o *Orchestrator) checkMovePromoteRevision(ctx context.Context, tx *store.Tx, state backupMoveOperation, onTarget bool) error {
	a := state.Promote
	if a == nil {
		return nil
	}
	want := a.SourceRevision
	if onTarget {
		want = a.TargetRevision
	}
	got, err := o.movePromoteReleaseRevision(ctx, tx, state.Plan, a.ReleaseID, state.ActorID, state.KeyID)
	if err != nil || want == "" || got != want {
		return errors.Join(err, errs.Conflictf("The approved release or environment configuration changed."))
	}
	return nil
}

func (o *Orchestrator) movePromotePrincipal(ctx context.Context, state backupMoveOperation) (*Principal, error) {
	if state.KeyID == "" {
		return o.SessionPrincipal(ctx, state.ActorID)
	}
	u, err := o.users.Get(ctx, state.ActorID)
	if err != nil {
		return nil, err
	}
	k, err := o.users.KeyOf(ctx, state.KeyID)
	if err != nil || k.UserID != u.ID || k.ExpiresAt != nil && !k.ExpiresAt.After(time.Now()) {
		return nil, errs.ErrRefused
	}
	by, err := o.principal(ctx, u, &k)
	if err == nil {
		by.KeyID = k.ID
	}
	return by, err
}

func (o *Orchestrator) verifyMovePromoteAtSource(ctx context.Context, state backupMoveOperation) error {
	if state.Promote == nil {
		return nil
	}
	by, err := o.movePromotePrincipal(ctx, state)
	if err != nil {
		return err
	}
	plan, err := o.singleMoveReleasePlan(ctx, by, state.Plan.EnvID, state.Promote.ReleaseID)
	if err != nil {
		return err
	}
	if plan.SingleMove.Refs[0] != state.Plan.ToName || o.movePromoteChanges(plan.Changes, false) != state.Promote.ReviewDigest {
		return errs.Conflictf("The approved release plan changed before the move.")
	}
	return o.checkMovePromoteRevision(ctx, nil, state, false)
}

func (o *Orchestrator) runBackupMovePromotion(ctx context.Context, r *jobs.Run, m EnvMove, state *backupMoveOperation) error {
	p, a := state.Plan, state.Promote
	if a == nil || a.JobID != r.Job.ID || a.Applied != nil || r.Job.ReleaseID == nil || *r.Job.ReleaseID != a.ReleaseID {
		return jobs.ErrPauseChanged
	}
	if err := o.verifyMoveCleanupTarget(ctx, m, state); err != nil {
		return err
	}
	by, err := o.movePromotePrincipal(ctx, *state)
	if err != nil {
		return err
	}
	if ok, err := o.mayPlace(ctx, by, p.EnvID); err != nil || !ok {
		return errors.Join(err, errs.ErrRefused)
	}
	if err := o.checkMovePromoteRevision(ctx, nil, *state, true); err != nil {
		return err
	}
	ctx = docker.WithNode(withBackupMove(ctx, m.ID), p.To)
	ctx = withRanFirst(ctx, r.Job.CreatedAt)
	ctx = promote.WithFixedRelease(ctx)
	ctx = promote.WithMovedStoppedReplicas(ctx, p.StoppedReplicas)
	ctx = promote.WithRolloutJournal(ctx, o.movePromotionJournal(m, state))
	if err := o.runGateEnv(ctx, p.EnvID); err != nil {
		return err
	}
	if err := o.checkLayout(ctx, p.EnvID); err != nil {
		return err
	}
	gate := func() error { return o.runGateEnv(ctx, p.EnvID) }
	ctx = startguard.With(ctx, gate)
	guard := func(plan *promote.Plan) error {
		if plan.Blocked() || plan.RetainedVolumeChange || len(plan.Opens) != 0 || o.movePromoteChanges(plan.Changes, true) != a.ChangesDigest {
			return errs.Conflictf("The approved release plan changed after the move.")
		}
		for _, change := range plan.Changes {
			// The reviewed environment pin can still need to be written after
			// the transfer puts the environment on its destination.
			switch change.Kind {
			case "pin":
				if change.Field != "env" || change.New != p.ToName || change.Impact != "" {
					return errs.Conflictf("The approved environment pin changed after the move.")
				}
			case "ingress", "exits":
				return errs.Conflictf("Review other placement changes separately before moving and promoting.")
			}
		}
		return o.checkMovePromoteRevision(ctx, nil, *state, true)
	}
	plan, err := o.applyPromotion(ctx, r, promoteJob{
		EnvID: p.EnvID, ReleaseID: a.ReleaseID, Ticked: a.Ticked, MayPlace: true, Admin: by.Access.Admin,
	}, guard)
	if err != nil {
		return err
	}
	target := plannedBackupMove{StableRevision: p.StableRevision, ScopePin: p.ScopePin, EnvID: p.EnvID, To: p.To, Placement: p.Placement, Release: &a.ReleaseID, Volumes: p.Volumes, Images: map[string]string{}}
	revision, err := o.backupMoveConfigRevision(ctx, nil, target, state.ActorID, state.KeyID)
	if err != nil {
		return err
	}
	fresh, err := o.store.Tiles.ListByEnv(ctx, p.EnvID)
	if err != nil {
		return err
	}
	target.Tiles = job.LockSet(ids(fresh)...)
	env, err := o.store.Environments.Get(ctx, p.EnvID)
	if err != nil {
		return err
	}
	for _, t := range fresh {
		if tile.RunToCompletion(t.Kind) || t.Kind == tile.Slice ||
			(!slices.Contains(p.Running, t.ID) && !slices.Contains(plan.Deployed, t.ID)) {
			continue
		}
		ref, pinned, err := o.deploy.Current(ctx, t, env)
		if err != nil {
			return err
		}
		if pinned {
			target.Images[t.ID] = ref
		} else {
			replicas, err := o.docker.List(ctx, map[string]string{tile.LabelTile: t.ID, tile.LabelRole: "replica"})
			if err != nil {
				return err
			}
			for _, c := range replicas {
				if c.State == "running" && target.Images[t.ID] == "" {
					target.Images[t.ID] = c.Labels[deploy.LabelRef]
					if target.Images[t.ID] == "" {
						target.Images[t.ID] = c.Image
					}
				}
			}
		}
		target.Running = append(target.Running, t.ID)
	}
	replicas, err := o.movePromotionReplicas(ctx, target.To, target.Tiles)
	if err != nil {
		return err
	}
	candidate := &backupPromotedTarget{Tiles: target.Tiles, Running: target.Running, Images: target.Images, Replicas: replicas}
	// Record the completed apply before any later verification can fail.
	if err := o.mutateBackupMove(ctx, m.ID, state.JobID, func(ctx context.Context, tx store.Tx, _ *EnvMove, current *backupMoveOperation) error {
		if current.State != moveStepRunning || current.Step != backupMovePromote || current.Promote.JobID != r.Job.ID {
			return jobs.ErrPauseChanged
		}
		currentRevision, err := o.backupMoveConfigRevision(ctx, &tx, target, current.ActorID, current.KeyID)
		if err != nil || currentRevision != revision {
			return errors.Join(err, errs.Conflictf("The target configuration changed while recording the completed release."))
		}
		current.Promote.Candidate, current.Promote.CandidateRevision = candidate, revision
		return nil
	}); err != nil {
		return err
	}
	a.Candidate, a.CandidateRevision = candidate, revision
	if err := o.rebuildVIPs(ctx); err != nil {
		return err
	}
	o.waitProxyLanded(ctx, 15*time.Second)
	verified := state.withPromotionCandidate()
	if err := o.verifyMoveCurrentTarget(ctx, m, &verified); err != nil {
		return err
	}
	return o.recordMovePromotionVerified(ctx, m.ID, state.JobID)
}

// refreshRecoveredPromotionRoutes gets current proxy evidence after a restart
// or a failed verification. The cache of held routes is not a completion ack.
func (o *Orchestrator) refreshRecoveredPromotionRoutes(ctx context.Context, p plannedBackupMove) error {
	n, err := o.store.Nodes.Get(ctx, p.To)
	if err != nil {
		return err
	}
	if err := o.rebuildNodeVIPs(docker.WithNode(ctx, n.ID), n); err != nil {
		return err
	}
	base := o.sync.Runs()
	priorRefusals := o.refused.snapshot()
	if err := o.sync.Sync(ctx); err != nil {
		return errors.Join(errs.Conflictf("Could not refresh proxy configuration for the recovered release."), err)
	}
	var required, routeRows []string
	private, err := o.privateFacts(ctx)
	if err != nil {
		return err
	}
	for _, id := range p.Running {
		rows, err := o.domains.ListByTile(ctx, id)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			continue
		}
		nodes, ok := o.servingNodes(ctx, id)
		if !ok {
			return errs.Conflictf("Could not identify the proxy for a recovered release route.")
		}
		var privateRoute bool
		for _, row := range rows {
			routeRows = append(routeRows, row.ID)
			host := canonHost(row.Host)
			if !slices.Contains(private.Closed, host) {
				continue
			}
			if !slices.Contains(private.Private, host) {
				return errs.Conflictf("A private route for the recovered release is still closed.")
			}
			privateRoute = true
		}
		if privateRoute {
			// The private listener and public closures must both be
			// current. The closure is carried on every ingress node.
			nodes, err = o.proxyNodes(ctx, nodes)
			if err != nil {
				return err
			}
		}
		required = append(required, nodes...)
	}
	if len(required) > 0 {
		o.waitProxyLanded(ctx, 15*time.Second, required...)
		if o.sync.BuildAll != nil {
			states := o.sync.Nodes()
			for _, id := range job.LockSet(required...) {
				if !slices.ContainsFunc(states, func(n domain.NodeState) bool {
					return n.Node == id && n.Applied > base && n.Applied >= n.Wanted
				}) {
					return errs.Conflictf("The proxy has not confirmed a route for the recovered release.")
				}
			}
		}
	}
	// A repaired proxy push can acknowledge a config that serves a 503 for a
	// refused row before the next build can update the held-route cache.
	refusals := o.refused.snapshot()
	for _, id := range routeRows {
		if refusals[id] != "" && refusals[id] != priorRefusals[id] {
			return errs.Conflictf("The proxy refused a route for the recovered release.")
		}
	}
	for _, id := range p.Running {
		if o.HeldCount(id) != 0 {
			return errs.Conflictf("The recovered release still has a held route.")
		}
	}
	return ctx.Err()
}

func (o *Orchestrator) movePromotionReplicas(ctx context.Context, node string, tiles []string) ([]string, error) {
	ctx = docker.WithNode(ctx, node)
	ids := []string{}
	for _, tileID := range tiles {
		replicas, err := o.docker.List(ctx, map[string]string{tile.LabelTile: tileID, tile.LabelRole: "replica"})
		if err != nil {
			return nil, err
		}
		for _, c := range replicas {
			ids = append(ids, c.ID)
		}
	}
	slices.Sort(ids)
	return ids, nil
}

// withPromotionCandidate projects what must be verified without marking the
// release applied in the durable move record.
func (s backupMoveOperation) withPromotionCandidate() backupMoveOperation {
	promotion := *s.Promote
	promotion.Applied = promotion.Candidate
	s.Promote, s.TargetRevision = &promotion, promotion.CandidateRevision
	return s
}

func (o *Orchestrator) recordMovePromotionVerified(ctx context.Context, moveID, jobID string) error {
	return o.mutateBackupMove(ctx, moveID, jobID, func(ctx context.Context, tx store.Tx, _ *EnvMove, current *backupMoveOperation) error {
		if current.State != moveStepRunning || current.Step != backupMovePromote || current.Promote == nil ||
			current.Promote.Applied != nil || current.Promote.Candidate == nil {
			return jobs.ErrPauseChanged
		}
		verified := current.withPromotionCandidate()
		if err := o.verifyBackupMoveRetained(ctx, tx, verified); err != nil {
			return err
		}
		current.Promote.Applied, current.TargetRevision = verified.Promote.Applied, verified.TargetRevision
		current.Promote.Candidate, current.Promote.CandidateRevision = nil, ""
		return nil
	})
}

func (s backupMoveOperation) targetPlan() plannedBackupMove {
	p := s.Plan
	if s.Promote != nil && s.Promote.Applied != nil {
		p.Release = &s.Promote.ReleaseID
		p.Tiles, p.Running, p.Images = s.Promote.Applied.Tiles, s.Promote.Applied.Running, s.Promote.Applied.Images
	}
	return p
}

// Once the promoted release changed the live target rows, cleanup must
// enumerate A using the old approval, never using B's newer inventory.
func (o *Orchestrator) moveSourceApprovalInventory(ctx context.Context, state *backupMoveOperation) ([]store.Tile, []store.Volume, error) {
	if state.Promote == nil || state.Promote.Applied == nil {
		return o.moveBackupInventory(ctx, state.Plan.EnvID)
	}
	tiles := make([]store.Tile, 0, len(state.Plan.Tiles))
	for _, id := range state.Plan.Tiles {
		tiles = append(tiles, store.Tile{ID: id})
	}
	return tiles, state.Plan.Volumes, nil
}
