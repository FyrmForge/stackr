package service

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/FyrmForge/stackr/internal/authz"
	"github.com/FyrmForge/stackr/internal/installspec"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/orgconfig"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/promote"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/dnscap"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domainres"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/environment"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/org"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/orgplan"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/params"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/settings"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tier"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tileingress"
	"github.com/FyrmForge/stackr/internal/service/internal/planfile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

type (
	// OrgPlan is one stored plan of the org's config file; its Plan column
	// is an OrgConfigPlan as JSON.
	OrgPlan       = store.OrgPlan
	OrgConfigPlan = orgconfig.Plan
)

type orgPlanJob struct {
	OrgID string `json:"org_id"`
}

type orgApplyJob struct {
	OrgID         string `json:"org_id"`
	PlanID        string `json:"plan_id"`
	ApproverID    string `json:"approver_id,omitempty"`
	ApproverKeyID string `json:"approver_key_id,omitempty"`
}

// SetOrgConfigRepo binds the org to its stackr-org.yml and plans it at
// once (v0's Save and plan). An empty repo unbinds: the five columns clear
// and the plans nobody approved are rejected.
func (o *Orchestrator) SetOrgConfigRepo(
	ctx context.Context,
	orgID, connectorID, repo, branch, path string,
	auto bool,
) (Org, error) {
	og, err := o.orgs.Get(ctx, orgID)
	if err != nil {
		return og, err
	}
	if err := noRepoCreds(repo); err != nil {
		return og, err
	}
	if connectorID != "" && repo != "" {
		// the org's own connector, or a server one shared with it
		if _, err := o.conns.Usable(ctx, og.ID, connectorID); err != nil {
			return og, err // another org's connector is not there
		}
	}
	repo = o.repoURL(ctx, repo)
	binding := ""
	if repo != "" {
		binding = cmp.Or(connectorID, og.ConfigConnectorID)
	}
	if err := o.connectorBindingWrite(ctx, binding, func(tx store.Tx) error {
		var err error
		og, err = org.New(tx.Orgs, tx.OrgMembers, tx.Invites).SetConfigRepo(ctx, og, connectorID, repo, branch, path, auto)
		return err
	}); err != nil {
		return og, err
	}
	if og.ConfigRepo == "" {
		o.clearConfig(ctx, og.ID)
		return og, o.orgPlans.RejectPending(ctx, og.ID)
	}
	_, err = o.planOrg(ctx, og.ID, io.Discard)
	return og, err
}

// PlanOrgConfig plans the org's file at the bound branch's head now, as
// PlanPromote does, and stores the row.
func (o *Orchestrator) PlanOrgConfig(ctx context.Context, orgID string) (OrgPlan, error) {
	return o.planOrg(ctx, orgID, io.Discard)
}

// PreviewOrgConfig diffs file against the org and stores nothing.
func (o *Orchestrator) PreviewOrgConfig(ctx context.Context, orgID string, file []byte) (OrgConfigPlan, error) {
	og, err := o.orgs.Get(ctx, orgID)
	if err != nil {
		return OrgConfigPlan{}, err
	}
	if og.ConfigRepo == "" {
		return OrgConfigPlan{}, errs.Conflictf("This organization has no config repo; bind one first.")
	}
	f, err := o.parseOrgFile(ctx, file)
	if err != nil {
		return OrgConfigPlan{}, errs.Invalidf("file", "%s", err.Error())
	}
	live, err := o.orgLive(ctx, og)
	if err != nil {
		return OrgConfigPlan{}, err
	}
	if err := o.orgMovesAll(ctx, &live, f); err != nil {
		return OrgConfigPlan{}, err
	}
	return o.orgLimitBlock(ctx, f, orgconfig.Diff(f, live)), nil
}

// OrgPlans is the org's newest plans, newest first, at most limit.
func (o *Orchestrator) OrgPlans(ctx context.Context, orgID string, limit int) ([]OrgPlan, error) {
	ps, err := o.orgPlans.ForOrg(ctx, orgID, limit)
	for i, p := range ps {
		if p.Status == orgplan.Applied {
			if s, ok := appliedPlanSummary(p.Plan, p.Ticked); ok {
				ps[i].Summary = s
			}
		}
	}
	return ps, err
}

func (o *Orchestrator) OrgPlan(ctx context.Context, id string) (OrgPlan, error) {
	return o.orgPlans.Get(ctx, id)
}

// ApproveOrgPlan approves a pending plan with no blocker and queues its
// apply. A blocked plan is refused with the blocker text; a risky one
// without opts.Confirm, and a tick that is no removal row of the plan, are
// refused too; an approved, applied or rejected one is refused by
// leaf/orgplan.
func (o *Orchestrator) ApproveOrgPlan(ctx context.Context, id string, opts ApproveOpts) (Job, error) {
	pl, err := o.orgPlans.Get(ctx, id)
	if err != nil {
		return Job{}, err
	}
	return o.approveOrgPlan(ctx, pl, opts)
}

// RejectOrgPlan ends a pending plan nobody approved.
func (o *Orchestrator) RejectOrgPlan(ctx context.Context, id string) (OrgPlan, error) {
	var pl OrgPlan
	err := o.store.Tx(ctx, func(tx store.Tx) (err error) {
		pl, err = orgplan.New(tx.OrgPlans).SetStatus(ctx, id, orgplan.Rejected)
		return err
	})
	if err == nil {
		o.clearConfigDrift(ctx, pl.OrgID)
	}
	return pl, err
}

// ExportOrgConfig writes the org as a stackr-org.yml (orgconfig.Export).
func (o *Orchestrator) ExportOrgConfig(ctx context.Context, orgID string) ([]byte, error) {
	og, err := o.orgs.Get(ctx, orgID)
	if err != nil {
		return nil, err
	}
	live, err := o.orgLive(ctx, og)
	if err != nil {
		return nil, err
	}
	return orgconfig.Export(live)
}

// queueOrgPlan queues a plan of the org's file when a push lands on its
// repo and branch; a newer one supersedes a queued plan.
func (o *Orchestrator) queueOrgPlan(ctx context.Context, orgID, repo, branch, defaultBranch string) error {
	og, err := o.orgs.Get(ctx, orgID)
	if err != nil {
		return err
	}
	if og.ConfigRepo == "" || promote.NormalizeRepo(og.ConfigRepo) != promote.NormalizeRepo(repo) ||
		branch != cmp.Or(og.ConfigBranch, defaultBranch) {
		return nil
	}
	_, err = o.enqueue(ctx, kindOrgPlan, orgPlanJob{OrgID: og.ID}, "orgconfig:"+og.ID)
	return err
}

// planOrg plans the org's file at the bound branch's head and stores the
// row, superseding the last undecided one. A file that does not fetch or
// parse stores an error row. With config_auto on, a pending plan with no
// blocker is approved and its apply queued.
func (o *Orchestrator) planOrg(ctx context.Context, orgID string, log io.Writer) (OrgPlan, error) {
	og, err := o.orgs.Get(ctx, orgID)
	if err != nil {
		return OrgPlan{}, err
	}
	if og.ConfigRepo == "" {
		return OrgPlan{}, errs.Conflictf("This organization has no config repo; bind one first.")
	}
	data, sha, err := o.orgFile(ctx, og, "", log)
	var f *orgconfig.File
	if err == nil {
		f, err = o.parseOrgFile(ctx, data)
	}
	if err != nil {
		_, _ = fmt.Fprintf(log, "org config: %v\n", err)
		o.configState(ctx, og.ID, "The config file of "+og.Name, orgplan.Error, err.Error(), "")
		return o.createOrgPlan(ctx, OrgPlan{
			OrgID:   og.ID,
			Commit:  sha,
			Summary: "org config invalid",
			Status:  orgplan.Error,
			Error:   err.Error(),
		})
	}
	live, err := o.orgLive(ctx, og)
	if err == nil {
		err = o.orgMovesAll(ctx, &live, f)
	}
	if err != nil {
		return OrgPlan{}, err
	}
	p := o.orgLimitBlock(ctx, f, orgconfig.Diff(f, live))
	blob, err := json.Marshal(p)
	if err != nil {
		return OrgPlan{}, err
	}
	status := orgplan.Pending
	if len(p.Changes) == 0 && !p.Blocked() && len(p.Gaps) == 0 { // a gap stays pending: it is filled in place
		status = orgplan.Clean
	}
	row, err := o.createOrgPlan(ctx, OrgPlan{
		OrgID:   og.ID,
		Commit:  sha,
		Summary: p.Summary(),
		Plan:    string(blob),
		Status:  status,
	})
	_, _ = fmt.Fprintf(log, "org plan at %s: %s\n", sha, p.Summary())
	if err == nil {
		o.configState(ctx, og.ID, "The config file of "+og.Name, row.Status, "", row.Summary)
	}
	if err != nil || status != orgplan.Pending || !p.AutoOK() || !og.ConfigAuto {
		return row, err
	}
	_, _ = fmt.Fprintf(log, "auto apply is on: approved\n")
	_, err = o.approveOrgPlan(ctx, row, ApproveOpts{})
	return row, err
}

// createOrgPlan stores a plan; the supersede and the insert are one
// transaction.
func (o *Orchestrator) createOrgPlan(ctx context.Context, p OrgPlan) (OrgPlan, error) {
	err := o.store.Tx(ctx, func(tx store.Tx) error {
		var err error
		p, err = orgplan.New(tx.OrgPlans).Create(ctx, p)
		return err
	})
	return p, err
}

// approveOrgPlan stamps the approve and queues the apply, detached from
// ctx: an approved plan with no apply job would sit approved for good.
// The lock names the plan too, so a later apply never supersedes it.
func (o *Orchestrator) approveOrgPlan(ctx context.Context, pl OrgPlan, opts ApproveOpts) (Job, error) {
	if pl.Status == orgplan.Pending {
		if err := checkApprove(pl.ID, pl.Plan, opts); err != nil {
			return Job{}, err
		}
	}
	actor, key := store.ActorFrom(ctx)
	if actor != "" {
		opts.ApproverID, opts.ApproverKeyID = actor, key
	}
	ctx = context.WithoutCancel(ctx)
	// In a transaction: the connection is one, so a second approve of the
	// same plan waits and then reads it approved (a Conflict).
	if err := o.store.Tx(ctx, func(tx store.Tx) error {
		_, err := orgplan.New(tx.OrgPlans).Approve(ctx, pl.ID, opts.Ticked, opts.Confirm)
		return err
	}); err != nil {
		return Job{}, err
	}
	return o.enqueue(
		ctx,
		kindOrgApply,
		orgApplyJob{
			OrgID:         pl.OrgID,
			PlanID:        pl.ID,
			ApproverID:    opts.ApproverID,
			ApproverKeyID: opts.ApproverKeyID,
		},
		"orgconfig:"+pl.OrgID,
		"orgplan:"+pl.ID,
	)
}

// orgLive is what the file is diffed against.
func (o *Orchestrator) orgLive(ctx context.Context, og store.Org) (orgconfig.Live, error) {
	live := orgconfig.Live{Org: og}
	var err error
	if live.Orgs, err = o.orgs.ListAll(ctx); err != nil {
		return live, err
	}
	if live.Claims, err = o.claims(ctx); err != nil {
		return live, err
	}
	if live.Params, err = o.params.Values(ctx, params.Scope{Kind: "org", ID: og.ID}, true); err != nil {
		return live, err
	}
	if err = o.tierLive(ctx, &live); err != nil {
		return live, err
	}
	if live.Domains, err = o.domainres.ListAll(ctx); err != nil {
		return live, err
	}
	ing, err := o.resourceIngress(ctx, live.Domains)
	if err != nil {
		return live, err
	}
	for h, v := range ing {
		if live.Ingress == nil {
			live.Ingress = map[string]orgconfig.IngressLive{}
		}
		live.Ingress[h] = orgconfig.IngressLive(v)
	}
	if live.Routes, err = o.routes.List(ctx); err != nil {
		return live, err
	}
	if live.Connectors, err = o.conns.ListConnected(ctx, og.ID); err != nil {
		return live, err
	}
	if live.Shares, err = o.volumes.Shares(ctx, og.ID); err != nil {
		return live, err
	}
	if live.ShareUsers, err = o.shareUsers(ctx, og.ID); err != nil {
		return live, err
	}
	sts, err := o.stacks.List(ctx, og.ID)
	if err != nil {
		return live, err
	}
	for _, st := range sts {
		live.Stacks = append(live.Stacks, orgconfig.StackLive{Stack: st})
	}
	return live, o.orgPlacements(ctx, &live)
}

// tierLive fills the tier side of live: the ladder, each tier's params, the
// pr block, and which stack envs sit in which tier.
func (o *Orchestrator) tierLive(ctx context.Context, live *orgconfig.Live) error {
	og := live.Org
	var err error
	if live.PRParams, err = o.params.Values(ctx, params.Scope{Kind: "org_pr", ID: og.ID}, true); err != nil {
		return err
	}
	if live.Tiers, err = o.tiers.List(ctx, og.ID); err != nil || len(live.Tiers) == 0 {
		return err
	}
	live.TierParams = map[string]map[string]params.Value{}
	live.TierUsers = map[string][]string{}
	names, err := o.placementNames(ctx)
	if err != nil {
		return err
	}
	live.TierPins = map[string]string{}
	for _, t := range live.Tiers {
		if t.PlacementID != nil {
			live.TierPins[t.Slug] = names[*t.PlacementID]
		}
		if live.TierParams[t.Slug], err = o.params.Values(ctx, params.Scope{Kind: "tier", ID: t.ID}, true); err != nil {
			return err
		}
	}
	sts, err := o.stacks.List(ctx, og.ID)
	if err != nil {
		return err
	}
	for _, st := range sts {
		es, err := o.envs.List(ctx, st.ID)
		if err != nil {
			return err
		}
		for _, e := range es {
			if _, in, err := o.tiers.Of(ctx, og.ID, e.Slug); err != nil {
				return err
			} else if in && e.Type == environment.Static {
				live.TierUsers[e.Slug] = append(live.TierUsers[e.Slug], st.Slug+"/"+e.Slug)
			}
		}
	}
	return nil
}

// runOrgApply is the apply job: the plan ends applied, or error with what
// failed. What applied before a failure stays; the next plan shows the rest.
func (o *Orchestrator) runOrgApply(ctx context.Context, r *jobs.Run, p orgApplyJob) error {
	err := o.applyOrgPlan(ctx, p, r.Log)
	done := context.WithoutCancel(ctx)
	if err != nil {
		_, serr := o.orgPlans.SetError(done, p.PlanID, err.Error())
		return errors.Join(err, serr)
	}
	pl, err := o.orgPlans.SetStatus(done, p.PlanID, orgplan.Applied)
	if err == nil {
		o.clearConfigDrift(done, pl.OrgID)
	}
	return err
}

// applyOrgPlan refetches the file at the plan's commit, diffs it again
// (the org may have moved since the plan), walks the changes, then queues
// a push of each stack it created or rebound so its file makes its envs.
func (o *Orchestrator) applyOrgPlan(ctx context.Context, job orgApplyJob, log io.Writer) error {
	ctx, queued := withRedeploys(ctx)
	pl, err := o.orgPlans.Get(ctx, job.PlanID)
	if err != nil {
		return err
	}
	og, err := o.orgs.Get(ctx, pl.OrgID)
	if err != nil {
		return err
	}
	data, _, err := o.orgFile(ctx, og, pl.Commit, log)
	if err != nil {
		return err
	}
	f, err := o.parseOrgFile(ctx, data)
	if err != nil {
		return err
	}
	live, err := o.orgLive(ctx, og)
	if err == nil {
		err = o.orgMovesAll(ctx, &live, f)
	}
	if err != nil {
		return err
	}
	plan := o.orgLimitBlock(ctx, f, orgconfig.Diff(f, live))
	if plan.Blocked() {
		return fmt.Errorf("plan again: %s", strings.Join(plan.Blockers, "; "))
	}
	// a removal row applies only when the approver ticked it
	plan.Plan = plan.OnlyTicked(pl.Ticked)
	if err := newRisk(selectedPlanJSON(pl.Plan, pl.Ticked), pl.Confirmed, plan.Plan); err != nil {
		return err
	}
	by, err := o.configMoveApprover(ctx, job.ApproverID, job.ApproverKeyID, plan.Plan)
	if err != nil {
		return err
	}
	if by != nil && authz.Can(by.Access, "orgplan.approve", authz.Resource{OrgID: og.ID}) != nil {
		return errs.ErrRefused
	}
	// the approver saw exactly these hosts and envs: the guard does not ask again
	ctx = trustedApply(ctx, plan.Plan)
	if f := o.afterCompare.Load(); f != nil {
		(*f)()
	}
	bound, err := o.walkOrgPlan(ctx, og, f, live, plan, log, by)
	if err != nil {
		return err
	}
	// ponytail: a push that fails to queue marks the plan error though the
	// walk applied; the next plan reads clean, so that stack waits for its
	// repo's next webhook push. Retry the push on the next plan if it bites.
	var errList []error
	for _, s := range bound {
		errList = append(errList, o.pushBound(ctx, s, f.Stacks[s.Slug], pl.Commit, log))
	}
	errList = append(errList, queued.await(ctx, o, log))
	return errors.Join(errList...)
}

// fileApplier is who the org file's apply acts as: the approved plan is the
// owner's say, so its moves run.
var fileApplier = &Principal{User: User{ID: "configfile"}}

// walkOrgPlan applies plan's changes in its order, each through its verb,
// and returns the stacks it created or rebound. A stack's rebind fields
// and a domain's two fields are one call each, and every param, new or
// changed, is one SetParams.
func (o *Orchestrator) walkOrgPlan(
	ctx context.Context,
	og store.Org,
	f *orgconfig.File,
	live orgconfig.Live,
	plan orgconfig.Plan,
	log io.Writer,
	by *Principal,
) ([]store.Stack, error) {
	stackIDs := map[string]string{}
	for _, s := range live.Stacks {
		stackIDs[s.Stack.Slug] = s.Stack.ID
	}
	var bound []store.Stack
	done := map[string]bool{}
	for _, c := range plan.Changes {
		ctx := withConfigMoves(ctx, by, c, "")
		key := ""
		switch c.Kind {
		case "param", "param-update":
			key = "param:" + c.Tile
		case "tier-order":
			key = c.Kind
		case "rebind", "domain-update", "share-update":
			key = c.Kind + ":" + c.Tile
		}
		if key != "" {
			if done[key] {
				continue
			}
			done[key] = true
		}
		// a param row's New is its value; the key names it
		what := cmp.Or(c.Tile, c.New, c.Field)
		switch c.Kind {
		case "rename":
			what = c.Old + " → " + c.New
		case "param", "param-update", "param-remove":
			what = strings.TrimSpace(c.Tile + " " + c.Field)
		}
		if (c.Kind == "param" || c.Kind == "param-update" || c.Kind == "param-remove") && c.Tile == orgconfig.All {
			// all is read only once no tier is left; an unticked tier removal holds it
			ts, err := o.tiers.List(ctx, og.ID)
			if err != nil {
				return bound, err
			}
			if len(ts) > 0 {
				_, _ = fmt.Fprintf(log, "held %s %s: the org still has tiers\n", c.Kind, what)
				continue
			}
		}
		_, _ = fmt.Fprintf(log, "%s %s\n", c.Kind, what)
		var err error
		switch c.Kind {
		case "rename":
			var warn []string
			_, warn, err = o.RenameStack(ctx, stackIDs[c.Old], c.New)
			for _, w := range warn {
				_, _ = fmt.Fprintln(log, w)
			}
			stackIDs[c.New] = stackIDs[c.Old]
		case "org":
			var warn []string
			_, warn, err = o.RenameOrg(ctx, og.ID, c.New)
			for _, w := range warn {
				_, _ = fmt.Fprintln(log, w)
			}
		case "param", "param-update":
			err = o.putOrgParams(ctx, og, f, plan, c.Tile)
		case "tier":
			_, err = o.CreateTier(ctx, og.ID, c.Tile)
		case "tier-rename":
			_, _, err = o.RenameTierMove(ctx, fileApplier, og.ID, c.Old, c.New, "")
		case "tier-lock":
			_, err = o.SetTierLock(ctx, og.ID, c.Tile, c.New == "locked")
		case "tier-ingress":
			if c.Tile == tier.PR {
				err = o.SetPRIngress(ctx, og.ID, f.PRTileIngress, "")
			} else {
				_, err = o.SetTierIngress(ctx, og.ID, c.Tile, fileTier(f, c.Tile).TileIngress, "")
			}
		case "tier-pin":
			err = o.setTierPinFile(ctx, og.ID, c.Tile, fileTier(f, c.Tile).Pin)
		case "tier-delete":
			_, err = o.DeleteTierMove(ctx, fileApplier, og.ID, c.Tile, "")
		case "tier-order":
			err = o.orderOrgTiers(ctx, og.ID, f.Tiers.Slugs())
		case "defaults":
			_, err = o.SetOrgSettings(ctx, og.ID, settings.Settings(*f.Defaults).JSON())
		case "colors":
			_, err = o.SetOrgEnvColors(ctx, og.ID, c.New)
		case "create", "rebind":
			var st Stack
			if st, err = o.bindOrgStack(ctx, og, live.Connectors, stackIDs[c.Tile], c.Tile, f.Stacks[c.Tile]); err == nil {
				stackIDs[c.Tile] = st.ID
				bound = append(bound, st)
			}
		case "domain", "domain-update":
			err = o.putOrgDomain(ctx, og.ID, cmp.Or(c.Tile, c.New), f.Domains, live.Domains)
		case "share", "share-update":
			err = o.putOrgShare(ctx, og.ID, c.Tile, f.Shares[c.Tile], live.Shares)
		case "share-delete":
			err = o.DeleteShare(ctx, og.ID, c.Tile)
		case "param-remove":
			err = o.removeOrgParam(ctx, og, c.Tile, c.Field)
		case "pin", "ingress", "exits":
			err = o.applyOrgPlacing(ctx, og, f, live, c.Kind)
		}
		if err != nil {
			return bound, fmt.Errorf("%s %s: %w", c.Kind, what, err)
		}
	}
	return bound, nil
}

// putOrgParams writes the plan's param rows of one env key: all is the
// org-wide scope, pr the org's PR scope, anything else a tier.
func (o *Orchestrator) putOrgParams(ctx context.Context, og store.Org, f *orgconfig.File, plan orgconfig.Plan, tile string) error {
	sc, err := o.orgParamScope(ctx, og, tile)
	if err != nil {
		return err
	}
	_, err = o.SetParams(ctx, sc, orgParams(f, plan, tile))
	return err
}

func (o *Orchestrator) orgParamScope(ctx context.Context, og store.Org, tile string) (ParamScope, error) {
	sc := ParamScope{Kind: "org", ID: og.ID}
	switch tile {
	case orgconfig.All:
	case planfile.PR:
		sc.Kind = "org_pr"
	default:
		t, err := o.tiers.GetBySlug(ctx, og.ID, tile)
		if err != nil {
			return sc, err
		}
		sc = ParamScope{Kind: "tier", ID: t.ID}
	}
	return sc, nil
}

// FillOrgGap saves secrets a pending org plan is missing (a gap) on the env
// key's scope (all, pr or a tier slug), then plans the file again so the gap
// closes.
func (o *Orchestrator) FillOrgGap(ctx context.Context, orgID, envKey string, es []ParamEntry) (OrgPlan, error) {
	og, err := o.store.Orgs.Get(ctx, orgID)
	if err != nil {
		return OrgPlan{}, err
	}
	sc, err := o.orgParamScope(ctx, og, envKey)
	if errors.Is(err, errs.ErrNotFound) {
		return OrgPlan{}, errs.Conflictf("Tier %s is made by this plan; approve it first, then fill the secret.", envKey)
	}
	if err != nil {
		return OrgPlan{}, err
	}
	if _, err := o.SetParams(ctx, sc, es); err != nil {
		return OrgPlan{}, err
	}
	return o.PlanOrgConfig(ctx, orgID)
}

// removeOrgParam drops one name from an env key's scope (see putOrgParams).
func (o *Orchestrator) removeOrgParam(ctx context.Context, og store.Org, tile, key string) error {
	sc, err := o.orgParamScope(ctx, og, tile)
	if err != nil {
		return err
	}
	col, name, _ := strings.Cut(key, ".")
	_, err = o.DeleteParam(ctx, sc, col, name)
	return err
}

// orderOrgTiers puts the file's order on the ladder; a tier the file does
// not name (a removal that was not ticked) keeps its place above.
func (o *Orchestrator) orderOrgTiers(ctx context.Context, orgID string, want []string) error {
	have, err := o.Tiers(ctx, orgID)
	if err != nil {
		return err
	}
	var order []string
	for _, s := range want {
		if slices.ContainsFunc(have, func(t Tier) bool { return t.Slug == s }) {
			order = append(order, s)
		}
	}
	for _, t := range have {
		if !slices.Contains(order, t.Slug) {
			order = append(order, t.Slug)
		}
	}
	return o.ReorderTiers(ctx, orgID, order)
}

// orgParams is one entry per param line of the plan for a tile, as the file
// declares it: a param with its value, a secret declared (Merge keeps its
// value), a generated secret with a fresh one.
func orgParams(f *orgconfig.File, plan orgconfig.Plan, tile string) []ParamEntry {
	var es []ParamEntry
	for _, c := range plan.Changes {
		if (c.Kind != "param" && c.Kind != "param-update") || c.Tile != tile {
			continue
		}
		col, name, _ := strings.Cut(c.Field, ".")
		e := ParamEntry{Collection: col, Name: name}
		decl := f.Blocks()[tile][c.Field]
		e.Kind, e.Value = params.Param, decl.Value
		if decl.Secret {
			e.Kind, e.Value = params.Secret, ""
			if decl.Generate > 0 && c.Note == "generated" {
				e.Value = params.Generate(decl.Generate)
			}
		}
		es = append(es, e)
	}
	return es
}

// bindOrgStack makes the stack when id is "" and binds it where ref says.
func (o *Orchestrator) bindOrgStack(
	ctx context.Context,
	og store.Org,
	conns []store.Connector,
	id, slug string,
	ref orgconfig.StackRef,
) (Stack, error) {
	if id == "" {
		st, err := o.CreateStack(ctx, og.ID, slug, "")
		if err != nil {
			return st, err
		}
		id = st.ID
	}
	b := ref.Binding(og, conns)
	return o.SetConfigRepo(ctx, id, b.ConnectorID, b.Repo, b.Branch, b.Path)
}

// pushBound queues the push a webhook would for a stack the apply created
// or rebound, at its config branch's head; a stack whose file is in the
// org repo (path alone) is pushed at the plan's commit.
func (o *Orchestrator) pushBound(
	ctx context.Context,
	st Stack,
	ref orgconfig.StackRef,
	commit string,
	log io.Writer,
) error {
	branch, sha, err := o.configHead(ctx, st)
	if err != nil {
		return fmt.Errorf("stack %s: head of %s: %w", st.Slug, st.ConfigRepo, err)
	}
	if ref.Repo == "" {
		sha = commit
	}
	p := pushJob{
		StackID: st.ID,
		Event: promote.Event{
			Repo:   st.ConfigRepo,
			Branch: branch,
			Commit: sha,
		},
	}
	if st.ConfigBranch == "" {
		p.DefaultBranch = branch
	}
	_, _ = fmt.Fprintf(log, "push %s at %s@%s\n", st.Slug, branch, sha)
	_, err = o.enqueuePush(ctx, p)
	return err
}

// putOrgDomain creates or updates the org domain resource for host (as
// Diff normalized it) from its domains: entry.
func (o *Orchestrator) putOrgDomain(
	ctx context.Context,
	orgID, host string,
	want []orgconfig.Reservation,
	have []store.DomainResource,
) error {
	i := slices.IndexFunc(want, func(r orgconfig.Reservation) bool { return installspec.CleanHost(r.Host) == host })
	if i < 0 {
		return fmt.Errorf("no domains: entry for %s", host)
	}
	r := want[i]
	j := slices.IndexFunc(have, func(d store.DomainResource) bool { return d.Host == host })
	if j < 0 {
		_, err := o.CreateDomainResource(ctx, domainres.Org, orgID, host, r.IncludeEnvOnDefault, r.ACMEEmail)
		return err
	}
	if _, err := o.UpdateDomainResource(ctx, have[j].ID, r.IncludeEnvOnDefault, r.ACMEEmail); err != nil {
		return err
	}
	return o.setResourceTileIngress(ctx, have[j].ID, r.TileIngress)
}

// putOrgShare creates or updates the org share slug from its shares: entry.
func (o *Orchestrator) putOrgShare(
	ctx context.Context,
	orgID, slug string,
	want orgconfig.Share,
	have []store.Share,
) error {
	i := slices.IndexFunc(have, func(s store.Share) bool { return s.Slug == slug })
	if i < 0 {
		_, err := o.CreateShare(ctx, orgID, want.Spec(slug))
		return err
	}
	_, err := o.UpdateShare(ctx, orgID, slug, want.Spec(slug))
	return err
}

// fileTier is the file's entry of tier slug.
func fileTier(f *orgconfig.File, slug string) orgconfig.Tier {
	for _, t := range f.Tiers {
		if t.Slug == slug {
			return t
		}
	}
	return orgconfig.Tier{}
}

// orgMovesAll is orgMoves plus what the file's tier defaults ask: the hosts
// a tile_ingress would move between public and private (IngressFlips), the
// envs a tier pin would move (PinMoves), what a tier rename or delete flips
// and moves (Impact), a private default the file clears (DropsPrivate), and
// a refusal as a FileErrors line. The tile_ingress values are checked as one
// end state, not tier by tier.
func (o *Orchestrator) orgMovesAll(ctx context.Context, live *orgconfig.Live, f *orgconfig.File) error {
	if err := o.orgMoves(ctx, live, f); err != nil {
		return err
	}
	live.IngressFlips, live.PinMoves = map[string][]string{}, map[string]int{}
	live.IngressOpens, live.OpensOf, live.MovesOf = map[string][]string{}, map[string][]string{}, map[string][]string{}
	live.MoveReviews, live.MoveDetails = map[string]string{}, map[string]string{}
	live.DropsPrivate, live.Impact = map[string]bool{}, map[string]string{}
	fail := func(key, field string, err error) error {
		_, conflict := errs.IsConflict(err)
		_, invalid := errs.IsInvalid(err)
		if conflict || invalid || errors.Is(err, errs.ErrRefused) {
			live.FileErrors = append(live.FileErrors, fmt.Sprintf("tiers.%s.%s: %v", key, field, err))
			return nil
		}
		return err
	}
	have := map[string]store.Tier{}
	for _, t := range live.Tiers {
		have[t.Slug] = t
	}
	// a tier the file renames (moved) is its new slug with the old one's values
	renamed := map[string]string{} // new slug -> old slug
	for _, m := range f.Moved {
		_, from, ok1 := strings.Cut(m.From, ".")
		_, to, ok2 := strings.Cut(m.To, ".")
		if _, has := have[from]; ok1 && ok2 && strings.HasPrefix(m.From, "tier.") && has && have[to].ID == "" {
			have[to], renamed[to] = have[from], from
			delete(have, from)
		}
	}
	change := func(slug, ti string) hostChange {
		c := hostChange{OrgID: live.Org.ID, Tiers: map[string]*string{slug: &ti}}
		if from, ok := renamed[slug]; ok {
			c.Tiers[from] = nil
		}
		return c
	}
	private := func(name string) bool { return o.privateIngress(ctx, live.Org.ID, name) }
	end := hostChange{OrgID: live.Org.ID, Tiers: map[string]*string{}}
	ingress := func(key, haveName, want string, base, c hostChange, covers func(rowFacts) bool) error {
		if want == haveName {
			return nil
		}
		if err := o.checkIngressDefault(ctx, live.Org.ID, want, covers); err != nil {
			return fail(key, "tile_ingress", err)
		}
		flips, err := o.flipsBetween(ctx, base, c)
		if err != nil {
			return fail(key, "tile_ingress", err)
		}
		for _, fl := range flips {
			live.IngressFlips[key] = append(live.IngressFlips[key], fl.Host)
			if !fl.ToPrivate {
				live.IngressOpens[key] = append(live.IngressOpens[key], fl.Host)
			}
		}
		live.DropsPrivate[key] = haveName != "" && private(haveName) && !private(want)
		return nil
	}
	for _, w := range f.Tiers {
		w := w
		ti := w.TileIngress
		c := change(w.Slug, ti)
		covers := func(r rowFacts) bool { return !r.pr && r.slug == w.Slug }
		if ti != have[w.Slug].TileIngress {
			maps.Copy(end.Tiers, c.Tiers)
		}
		// a renamed tier's ingress change is the step after its rename: the
		// envs of the new name already took the old default
		var base hostChange
		if from, ok := renamed[w.Slug]; ok {
			old := have[w.Slug].TileIngress
			base = hostChange{OrgID: live.Org.ID, Tiers: map[string]*string{from: nil, w.Slug: &old}}
		}
		if err := ingress(w.Slug, have[w.Slug].TileIngress, ti, base, c, covers); err != nil {
			return err
		}
		pinWas, from := live.TierPins[w.Slug], renamed[w.Slug]
		if from != "" {
			pinWas = live.TierPins[from]
		}
		if w.Pin != pinWas {
			plan := o.PlanTierPin
			if from != "" { // the pin step after the rename: the moves of the end state, the renamed envs included
				plan = func(ctx context.Context, by *Principal, orgID, _, name string) ([]PlacementMovePlan, error) {
					t, err := o.tiers.GetBySlug(ctx, orgID, from)
					if err != nil {
						return nil, err
					}
					og, err := o.store.Orgs.Get(ctx, orgID)
					if err != nil {
						return nil, err
					}
					return o.planPinOf(ctx, by, og, scopeChange{Kind: scopeTier, ID: t.ID, SetPin: true, Rename: w.Slug, After: &scopeChange{Kind: scopeTier, ID: t.ID, Rename: w.Slug}}, name)
				}
			} else if _, ok := have[w.Slug]; !ok {
				plan = func(ctx context.Context, by *Principal, orgID, slug, name string) ([]PlacementMovePlan, error) {
					return o.planNewTierPin(ctx, orgID, slug, name)
				}
			}
			plans, err := plan(ctx, nil, live.Org.ID, w.Slug, w.Pin)
			if err != nil {
				if err := fail(w.Slug, "pin", err); err != nil {
					return err
				}
				continue
			}
			for _, plan := range plans {
				if !plan.OK {
					live.FileErrors = append(live.FileErrors, fmt.Sprintf("tiers.%s.pin: %s", w.Slug, pmFailedChecks(plan.Checks)))
				}
			}
			key := "tier-pin:" + w.Slug
			live.MoveReviews[key], live.MoveDetails[key] = pinMoveReview(plans)
			live.PinMoves[w.Slug] = len(plans)
			live.Impact["tier-pin:"+w.Slug] = impactText(nil, plans)
			live.MovesOf["tier-pin:"+w.Slug] = movedNames(plans)
		}
	}
	pr := f.PRTileIngress
	prc := hostChange{OrgID: live.Org.ID, PR: &pr}
	if pr != live.Org.PRTileIngress {
		end.PR = &pr
	}
	if err := ingress(tier.PR, live.Org.PRTileIngress, pr, hostChange{}, prc, func(r rowFacts) bool { return r.pr }); err != nil {
		return err
	}
	if len(end.Tiers) > 0 || end.PR != nil {
		if err := o.checkHostConflicts(ctx, end); err != nil {
			if err := fail("defaults", "tile_ingress", err); err != nil {
				return err
			}
		}
		// tiers that share a host flip it only together: the end state names
		// what no single tier's change does, on the first row that changes
		if flips, err := o.planFlips(ctx, end); err != nil {
			if err := fail("defaults", "tile_ingress", err); err != nil {
				return err
			}
		} else {
			named := map[string]bool{}
			for _, hs := range live.IngressFlips {
				for _, h := range hs {
					named[h] = true
				}
			}
			keys := []string{}
			for _, w := range f.Tiers {
				if _, ok := end.Tiers[w.Slug]; ok {
					keys = append(keys, w.Slug)
				}
			}
			if end.PR != nil {
				keys = append(keys, tier.PR)
			}
			for _, fl := range flips {
				if !named[fl.Host] && len(keys) > 0 {
					live.IngressFlips[keys[0]] = append(live.IngressFlips[keys[0]], fl.Host)
					if !fl.ToPrivate {
						live.IngressOpens[keys[0]] = append(live.IngressOpens[keys[0]], fl.Host)
					}
				}
			}
		}
	}
	// a rename or a delete of a tier flips addresses and moves envs too
	og, err := o.orgs.Get(ctx, live.Org.ID)
	if err != nil {
		return err
	}
	gone := func(kind, slug string, c hostChange, ch scopeChange) error {
		flips, err := o.planFlips(ctx, c)
		if err != nil {
			return fail(slug, kind, err)
		}
		pp, err := o.planChange(ctx, og, ch, nil, true)
		if err != nil {
			return fail(slug, kind, err)
		}
		key := kind + ":" + slug
		live.MoveReviews[key], live.MoveDetails[key] = pinMoveReview(pp.plans)
		live.Impact[key] = impactText(flips, pp.plans)
		live.OpensOf[kind+":"+slug] = openedHosts(flips)
		names := movedNames(pp.plans)
		for _, first := range pp.first {
			names = append(names, first.Path)
		}
		live.MovesOf[kind+":"+slug] = names
		return nil
	}
	for to, from := range renamed {
		t, err := o.tiers.GetBySlug(ctx, live.Org.ID, from)
		if err != nil {
			return err
		}
		c := hostChange{OrgID: live.Org.ID, Tiers: map[string]*string{from: nil, to: &t.TileIngress}}
		if err := gone("tier-rename", from, c, scopeChange{Kind: scopeTier, ID: t.ID, Rename: to}); err != nil {
			return err
		}
	}
	for slug, t := range have {
		if slices.ContainsFunc(f.Tiers, func(w orgconfig.Tier) bool { return w.Slug == slug }) {
			continue
		}
		c := hostChange{OrgID: live.Org.ID, Tiers: map[string]*string{slug: nil}}
		if err := gone("tier-delete", slug, c, scopeChange{Kind: scopeTier, ID: t.ID, Delete: true}); err != nil {
			return err
		}
	}
	return nil
}

// impactText names what a change flips and moves, one sorted line: the
// addresses that become public first, then those that become private, then
// the envs that move.
func impactText(flips []IngressFlip, plans []PlacementMovePlan) string {
	sortFlips(flips)
	var parts []string
	for _, f := range flips {
		if f.ToPrivate {
			parts = append(parts, f.Host+" becomes private")
		} else {
			parts = append(parts, f.Host+" becomes public")
		}
	}
	var envs []string
	for _, p := range plans {
		for _, e := range p.Envs {
			envs = append(envs, e.Path+" moves")
		}
		if len(p.Envs) == 0 {
			envs = append(envs, p.Placement+" moves")
		}
	}
	slices.Sort(envs)
	return strings.Join(append(parts, envs...), ", ")
}

// privateIngress says whether the ingress name keeps its addresses off the
// public records (tailscale, or an offer that says so). An unknown name is
// not private.
func (o *Orchestrator) privateIngress(ctx context.Context, orgID, name string) bool {
	switch name {
	case "", tileingress.Direct:
		return false
	case tailscaleIngress:
		return true
	}
	m := ingressMemo{}
	offers, err := o.serverOffers(ctx, m)
	if err != nil {
		return false
	}
	zones, _ := o.dns.All(ctx)
	var offered []connectors.Ingress
	for _, z := range zones {
		if !dnscap.MayUse(z, orgID) {
			continue
		}
		if zi, err := o.zoneIngress(ctx, z, m); err == nil {
			offered = append(offered, zi.offered()...)
		}
	}
	for _, i := range withOffers(offered, offers) {
		if i.Name == name {
			return i.Private
		}
	}
	return false
}

// openedHosts are the hosts of flips that turn public.
func openedHosts(flips []IngressFlip) []string {
	var out []string
	for _, f := range flips {
		if !f.ToPrivate {
			out = append(out, f.Host)
		}
	}
	return out
}

// movedNames are the envs plans move, by path (a placement with no env by its name).
func movedNames(plans []PlacementMovePlan) []string {
	var out []string
	for _, p := range plans {
		for _, e := range p.Envs {
			out = append(out, e.Path)
		}
		if len(p.Envs) == 0 {
			out = append(out, p.Placement)
		}
	}
	return out
}
