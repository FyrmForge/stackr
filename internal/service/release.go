package service

import (
	"context"
	"io"
	"strings"

	"github.com/FyrmForge/stackr/internal/service/internal/flow/promote"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/hostgrant"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/release"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

type (
	Release = store.Release
	Pin     = release.Pin
	Plan    = promote.Plan
	Change  = promote.Change
)

// PromotePlan is the dry run and its verdict: CanDeploy is false exactly
// when Plan.Blockers is not empty, the same list Promote refuses with (B20),
// except a plan blocked only on host access: that queues and parks on an
// admin's approval.
type PromotePlan struct {
	Plan          *Plan `json:"plan"`
	CanDeploy     bool  `json:"can_deploy"`
	CanReviewMove bool  `json:"can_review_move,omitempty"`
	// Access is the "<tile> <perm>" lines of the elevated access the plan
	// waits on, when that is its only blocker; nil = none.
	Access []string `json:"access,omitempty"`
}

func (o *Orchestrator) Releases(ctx context.Context, stackID string) ([]Release, error) {
	return o.releases.List(ctx, stackID)
}

// Release is one release and its pins by slug.
func (o *Orchestrator) Release(ctx context.Context, id string) (Release, map[string]Pin, error) {
	r, err := o.releases.Get(ctx, id)
	if err != nil {
		return r, nil, err
	}
	pins, err := o.releases.Pins(ctx, id)
	return r, pins, err
}

// PlanPromote is the dry run of taking releaseID into envID, as by would
// approve it: a plan that changes pin, ingress or exits is blocked unless by
// is an org owner.
func (o *Orchestrator) PlanPromote(ctx context.Context, by *Principal, envID, releaseID string) (PromotePlan, error) {
	ok, err := o.mayPlace(ctx, by, envID)
	if err != nil {
		return PromotePlan{}, err
	}
	p, err := o.promote.Plan(context.WithValue(withMayPlace(ctx, ok), placeAdminKey{}, by != nil && by.Access.Admin), envID, releaseID, io.Discard)
	if err != nil {
		return PromotePlan{}, err
	}
	out := PromotePlan{Plan: p, CanDeploy: !p.Blocked() || p.OnlyHostAccess(), CanReviewMove: ok && p.OnlySingleMove() && len(p.Opens) == 0 && !p.RetainedVolumeChange}
	if p.OnlyHostAccess() {
		if s, ok := hostgrant.Parse(p.Blockers[0]); ok {
			out.Access = s.Lines
		}
	}
	p.Unsettled = o.unsettled(ctx, envID, p.Release)
	return out, nil
}

// unsettled is whether env does not fully run release number n.
func (o *Orchestrator) unsettled(ctx context.Context, envID string, n int) bool {
	if st, ok := o.RolloutStop(ctx, envID); ok && st.Release == n {
		return true
	}
	e, err := o.envs.Get(ctx, envID)
	if err != nil || e.ReleaseID == nil {
		return true
	}
	r, err := o.releases.Get(ctx, *e.ReleaseID)
	return err != nil || r.Number != n
}

// Promote queues taking releaseID into envID, approved by by. The job
// re-plans and refuses with the same blockers the dry run shows.
func (o *Orchestrator) Promote(ctx context.Context, by *Principal, envID, releaseID string) (Job, error) {
	return o.PromoteTicked(ctx, by, envID, releaseID, nil)
}

// PromoteTicked is Promote that also applies the plan's secret removal rows
// (Change.Key) named in ticked; unticked ones stay.
//
// A promote that turns private sites public is refused with a *ConfirmNeeded
// naming them until confirm is its code; the job carries that code, so a plan
// that grew since is refused again.
func (o *Orchestrator) PromoteTicked(ctx context.Context, by *Principal, envID, releaseID string, ticked []string, confirm ...string) (Job, error) {
	ok, err := o.mayPlace(ctx, by, envID)
	if err != nil {
		return Job{}, err
	}
	code := strings.Join(confirm, "")
	// a plan that cannot be read now is read again by the job, which refuses alike
	if pl, err := o.PlanPromote(ctx, by, envID, releaseID); err == nil && pl.Plan.OpensCode != "" && !pl.Plan.Blocked() && code != pl.Plan.OpensCode {
		opens := pl.Plan.OpensCode
		cn := &ConfirmNeeded{Code: opens}
		for _, h := range pl.Plan.Opens {
			cn.Flips = append(cn.Flips, IngressFlip{Host: h})
		}
		return Job{}, cn
	}
	return o.enqueuePromoteJob(ctx, promoteJob{EnvID: envID, ReleaseID: releaseID, Ticked: ticked, MayPlace: ok, Admin: by != nil && by.Access.Admin, Opens: code})
}

// Rollback is Promote with an older release: one path, one rule (B2).
func (o *Orchestrator) Rollback(ctx context.Context, by *Principal, envID, releaseID string) (Job, error) {
	return o.Promote(ctx, by, envID, releaseID)
}
