package service

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/dnscap"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/environment"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tier"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tileingress"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// Tier is one rung of an org's env ladder. A stack env is in the tier whose
// slug equals its own and takes the tier's lock.
type Tier = store.Tier

// Tiers is the org's tiers, bottom first.
func (o *Orchestrator) Tiers(ctx context.Context, orgID string) ([]Tier, error) {
	return o.tiers.List(ctx, orgID)
}

// CreateTier puts a locked tier on top of the ladder.
func (o *Orchestrator) CreateTier(ctx context.Context, orgID, slug string) (Tier, error) {
	// the org's first tier switches its readers from org to tier blocks
	have, err := o.tiers.List(ctx, orgID)
	if err != nil {
		return Tier{}, err
	}
	var pre []Tile
	if len(have) == 0 {
		if pre, err = o.readersOf(ctx, ParamScope{Kind: "org", ID: orgID}, false); err != nil {
			return Tier{}, err
		}
	}
	t, err := o.tiers.Create(ctx, orgID, slug)
	if err != nil {
		return t, err
	}
	// a live static env with the slug joins the tier and gains its block
	live, err := o.slugTiles(ctx, orgID, t.Slug)
	if err != nil {
		return t, err
	}
	o.resyncAllows(ctx, ParamScope{Kind: "org", ID: orgID})
	return t, o.redeployUnion(ctx, pre, live)
}

// slugTiles is the tiles of the org's static envs named slug.
func (o *Orchestrator) slugTiles(ctx context.Context, orgID, slug string) ([]Tile, error) {
	sts, err := o.stacks.List(ctx, orgID)
	if err != nil {
		return nil, err
	}
	var ts []Tile
	for _, st := range sts {
		e, err := o.envs.GetBySlug(ctx, st.ID, slug)
		if errors.Is(err, errs.ErrNotFound) || (err == nil && e.Type != environment.Static) {
			continue
		}
		if err != nil {
			return nil, err
		}
		more, err := o.tiles.List(ctx, e.ID)
		if err != nil {
			return nil, err
		}
		ts = append(ts, more...)
	}
	return ts, nil
}

// slugEnvs is the org's static envs named slug.
func (o *Orchestrator) slugEnvs(ctx context.Context, orgID, slug string) ([]Environment, error) {
	sts, err := o.stacks.List(ctx, orgID)
	if err != nil {
		return nil, err
	}
	var out []Environment
	for _, st := range sts {
		e, err := o.envs.GetBySlug(ctx, st.ID, slug)
		if errors.Is(err, errs.ErrNotFound) || (err == nil && e.Type != environment.Static) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}

// RenameTier moves the slug. Stack envs keep theirs, so they leave the tier.
// A rename that moves envs to another placement or flips addresses between
// public and private is refused with *ConfirmNeeded; RenameTierMove confirms
// it with the code.
func (o *Orchestrator) RenameTier(ctx context.Context, orgID, slug, newSlug string) (Tier, error) {
	t, _, err := o.RenameTierMove(ctx, nil, orgID, slug, newSlug, "")
	return t, err
}

// RenameTierMove is RenameTier that, when confirm is the code of the refusal,
// moves the envs that the renamed tier's pin now covers (an env already named
// newSlug) and starts the cutovers of the addresses that flip.
func (o *Orchestrator) RenameTierMove(ctx context.Context, by *Principal, orgID, slug, newSlug, confirm string) (Tier, []Job, error) {
	unlock := o.lockIngress()
	defer unlock()
	t, err := o.tiers.GetBySlug(ctx, orgID, slug)
	if err != nil {
		return t, nil, err
	}
	sts, err := o.stacks.List(ctx, orgID)
	if err != nil {
		return t, nil, err
	}
	for _, st := range sts {
		es, err := o.envs.List(ctx, st.ID)
		if err != nil {
			return t, nil, err
		}
		for _, e := range es {
			if e.Type == environment.Static && e.Slug == slug {
				return t, nil, errs.Conflictf("%s/%s is still in tier %s; rename the env first", st.Slug, e.Slug, slug)
			}
		}
	}
	var pp pinChange
	var flips []IngressFlip
	if newSlug != slug {
		og, err := o.orgs.Get(ctx, orgID)
		if err != nil {
			return t, nil, err
		}
		if pp, err = o.planChange(ctx, og, scopeChange{Kind: scopeTier, ID: t.ID, Rename: newSlug}, nil, true); err != nil {
			return t, nil, err
		}
		// envs already named newSlug join the tier and take its ingress default
		c := hostChange{OrgID: orgID, Tiers: map[string]*string{slug: nil, newSlug: &t.TileIngress}}
		if flips, err = o.guardDefaults(ctx, c, by, pp, confirm); err != nil {
			return t, nil, err
		}
	}
	// [old] refs and the envs of the old slug lose the block; [new] refs and
	// an env already named new gain it
	sc := ParamScope{Kind: "tier", ID: t.ID}
	old, err := o.readersOf(ctx, sc, false)
	if err != nil {
		return t, nil, err
	}
	err = o.writeFirstPlacementMoves(ctx, pp.first, func(tx store.Tx) error {
		var err error
		if t, err = tier.New(tx.Tiers).Rename(ctx, t, newSlug); err != nil {
			return err
		}
		return enqueueFlips(ctx, tx, flips)
	})
	unlock()
	if err != nil {
		return t, nil, err
	}
	now, err := o.readersOf(ctx, sc, false)
	if err != nil {
		return t, nil, err
	}
	jobs, err := o.runMoves(ctx, by, pp)
	if err == nil {
		err = o.followPin(ctx, pp)
	}
	if err != nil {
		return t, jobs, err
	}
	o.resyncAllows(ctx, ParamScope{Kind: "org", ID: orgID})
	return t, jobs, o.redeployUnion(ctx, old, now)
}

// ReorderTiers sets the ladder, bottom first: every tier once.
func (o *Orchestrator) ReorderTiers(ctx context.Context, orgID string, slugs []string) error {
	return o.store.Tx(ctx, func(tx store.Tx) error { return tier.New(tx.Tiers).Reorder(ctx, orgID, slugs) })
}

// DeleteTier drops the tier; the stack envs named like it leave it (they
// keep their names and take their own lock). It refuses while its envs'
// addresses would move between public and private or its envs would move to
// another placement (*ConfirmNeeded); DeleteTierConfirm takes its code.
func (o *Orchestrator) DeleteTier(ctx context.Context, orgID, slug string) error {
	return o.DeleteTierConfirm(ctx, orgID, slug, "")
}

// DeleteTierConfirm is DeleteTier that, when confirm is the code of the
// refusal, goes ahead and starts the cutovers of the addresses that flip.
func (o *Orchestrator) DeleteTierConfirm(ctx context.Context, orgID, slug, confirm string) error {
	_, err := o.DeleteTierMove(ctx, nil, orgID, slug, confirm)
	return err
}

// DeleteTierMove is DeleteTierConfirm that, with a principal, also moves the
// envs whose placement the tier's pin gave them (one job each).
func (o *Orchestrator) DeleteTierMove(ctx context.Context, by *Principal, orgID, slug, confirm string) ([]Job, error) {
	unlock := o.lockIngress()
	defer unlock()
	t, err := o.tiers.GetBySlug(ctx, orgID, slug)
	if err != nil {
		return nil, err
	}
	og, err := o.orgs.Get(ctx, orgID)
	if err != nil {
		return nil, err
	}
	pp, err := o.planChange(ctx, og, scopeChange{Kind: scopeTier, ID: t.ID, Delete: true}, nil, true)
	if err != nil {
		return nil, err
	}
	// the addresses of envs in the tier lose its ingress default (the check
	// is the same one a rename makes)
	flips, err := o.guardDefaults(ctx, hostChange{OrgID: orgID, Tiers: map[string]*string{slug: nil}}, by, pp, confirm)
	if err != nil {
		return nil, err
	}
	// a locked tier's envs keep the lock as their own when they leave
	var kept []Environment
	if t.Locked {
		if kept, err = o.slugEnvs(ctx, orgID, slug); err != nil {
			return nil, err
		}
	}
	// [slug] refs elsewhere and the tiles of the envs in it lose the block
	refs, err := o.readersOf(ctx, ParamScope{Kind: "tier", ID: t.ID}, false)
	if err != nil {
		return nil, err
	}
	err = o.writeFirstPlacementMoves(ctx, pp.first, func(tx store.Tx) error {
		if err := tier.New(tx.Tiers).Delete(ctx, t.ID); err != nil {
			return err
		}
		return enqueueFlips(ctx, tx, flips)
	})
	unlock()
	if err != nil {
		return nil, err
	}
	for _, e := range kept {
		if _, err := o.envs.SetLocked(ctx, e, true); err != nil {
			return nil, err
		}
	}
	jobs, err := o.runMoves(ctx, by, pp)
	if err == nil {
		err = o.followPin(ctx, pp)
	}
	if err != nil {
		return jobs, err
	}
	// the last tier gone: the org's readers go back to org blocks
	left, err := o.tiers.List(ctx, orgID)
	if err != nil {
		return jobs, err
	}
	var org []Tile
	if len(left) == 0 {
		if org, err = o.readersOf(ctx, ParamScope{Kind: "org", ID: orgID}, false); err != nil {
			return jobs, err
		}
	}
	o.resyncAllows(ctx, ParamScope{Kind: "org", ID: orgID})
	return jobs, o.redeployUnion(ctx, refs, org)
}

// SetTierLock locks or unlocks the tier for every env in it.
func (o *Orchestrator) SetTierLock(ctx context.Context, orgID, slug string, locked bool) (Tier, error) {
	unlock := o.lockIngress()
	defer unlock()
	t, err := o.tiers.GetBySlug(ctx, orgID, slug)
	if err != nil || t.Locked == locked {
		return t, err
	}
	t, err = o.tiers.SetLocked(ctx, t, locked)
	unlock()
	if err != nil {
		return t, err
	}
	o.resyncAllows(ctx, ParamScope{Kind: "tier", ID: t.ID})
	ts, err := o.readersOf(ctx, ParamScope{Kind: "tier", ID: t.ID}, true)
	if err != nil {
		return t, err
	}
	return t, o.redeployRunning(ctx, ts)
}

// SetEnvLock locks or unlocks an off-tier env. A tiered env's lock is its
// tier's.
func (o *Orchestrator) SetEnvLock(ctx context.Context, envID string, locked bool) (Environment, error) {
	was := false
	e, err := o.onEnv(ctx, envID, func(e Environment) (Environment, error) {
		was = e.Locked
		if e.Type == environment.Ephemeral {
			return e, errs.Conflictf("PR envs have no lock")
		}
		if e.Type == environment.Static {
			st, err := o.stacks.Get(ctx, e.StackID)
			if err != nil {
				return e, err
			}
			if _, in, err := o.tiers.Of(ctx, st.OrgID, e.Slug); err != nil {
				return e, err
			} else if in {
				return e, errs.Conflictf("%s's lock is the org's tier lock", e.Slug)
			}
		}
		return o.envs.SetLocked(ctx, e, locked)
	})
	if err != nil || was == locked {
		return e, err
	}
	o.resyncAllows(ctx, ParamScope{Kind: "env", ID: e.ID})
	ts, err := o.readersOf(ctx, ParamScope{Kind: "env", ID: e.ID}, true)
	if err != nil {
		return e, err
	}
	return e, o.redeployRunning(ctx, ts)
}

// guardDefaults is guard for a change of the tier or env names, which can
// only flip addresses once the org has an ingress default. Without a
// principal the envs of pp cannot be moved, so they are asked about too.
func (o *Orchestrator) guardDefaults(ctx context.Context, c hostChange, by *Principal, pp pinChange, confirm string) ([]IngressFlip, error) {
	og, err := o.orgs.Get(ctx, c.OrgID)
	if err != nil {
		return nil, err
	}
	set := og.PRTileIngress != ""
	ts, err := o.tiers.List(ctx, c.OrgID)
	if err != nil {
		return nil, err
	}
	for _, t := range ts {
		set = set || t.TileIngress != ""
	}
	if !set {
		c = hostChange{OrgID: c.OrgID, Rows: c.Rows} // only a row that moves can still flip an address
	}
	flips, err := o.guard(ctx, c, pp, confirm)
	if err == nil && by == nil && len(pp.moving) > 0 {
		return nil, &ConfirmNeeded{Moves: pp.plans, Code: confirmCode(nil, pp.plans)}
	}
	return flips, err
}

// checkIngressDefault refuses a default name some address it would cover
// cannot take: not offered by the address's managed domain, too deep for it,
// or shut out by the sites_through lock. Addresses with their own pick, or
// outside any managed domain, are not covered.
func (o *Orchestrator) checkIngressDefault(ctx context.Context, orgID, name string, covers func(rowFacts) bool) error {
	if name == "" || name == tileingress.Direct {
		return nil
	}
	if name == tailscaleIngress && !o.TailscaleConnected(ctx) {
		return errTSNotConnected("tile_ingress")
	}
	ds, err := o.domains.List(ctx)
	if err != nil {
		return err
	}
	own := domain.HostIngresses(ds)
	memo, seen := map[string]rowFacts{}, map[string]bool{}
	for _, d := range ds {
		if own[d.Host] != "" || seen[d.Host] || strings.HasPrefix(d.Host, "*.") && name != tailscaleIngress {
			continue
		}
		f, err := o.rowFactsOf(ctx, d.TileID, memo)
		if errors.Is(err, errs.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if f.org != orgID || !covers(f) {
			continue
		}
		if _, ok, err := o.managedZone(ctx, orgID, d.Host); err != nil || !ok {
			if _, conflict := errs.IsConflict(err); conflict || err == nil {
				if err == nil && name == tailscaleIngress { // it cannot be private, so it would be shut
					return errs.Invalidf("tile_ingress", "%s: %s", d.Host, tsNotEligible(nil, d.Host))
				}
				continue
			}
			return err
		}
		seen[d.Host] = true
		if err := o.CheckTileIngress(ctx, orgID, d.Host, name); err != nil {
			return err
		}
		if err := o.CheckIngressLock(ctx, orgID, d.Host, name); err != nil {
			return err
		}
	}
	return nil
}

// ingressFollows pushes records and routes after a default changed.
func (o *Orchestrator) ingressFollows(ctx context.Context) error {
	return errors.Join(o.reconcileDNS(ctx, nil), o.sync.Sync(ctx))
}

// SetTierIngress sets the tile ingress the tier's addresses use unless they
// name their own ("" clears it). Addresses that would move between public and
// private are refused with *ConfirmNeeded unless confirm is its code.
func (o *Orchestrator) SetTierIngress(ctx context.Context, orgID, slug, name, confirm string) (Tier, error) {
	unlock := o.lockIngress()
	defer unlock()
	t, err := o.tiers.GetBySlug(ctx, orgID, slug)
	if err != nil {
		return t, err
	}
	if name = normIngress(name); name == t.TileIngress {
		return t, nil
	}
	covers := func(f rowFacts) bool { return !f.pr && f.slug == slug }
	if err := o.checkIngressDefault(ctx, orgID, name, covers); err != nil {
		return t, err
	}
	c := hostChange{OrgID: orgID, Tiers: map[string]*string{slug: &name}}
	flips, err := o.guard(ctx, c, pinChange{}, confirm)
	if err != nil {
		return t, err
	}
	t.TileIngress = name
	err = o.store.Tx(ctx, func(tx store.Tx) error {
		if err := tx.Tiers.Update(ctx, t); err != nil {
			return err
		}
		return enqueueFlips(ctx, tx, flips)
	})
	unlock()
	if err != nil {
		return t, err
	}
	return t, o.ingressFollows(ctx)
}

// SetPRIngress is SetTierIngress for the org's PR envs.
func (o *Orchestrator) SetPRIngress(ctx context.Context, orgID, name, confirm string) error {
	unlock := o.lockIngress()
	defer unlock()
	og, err := o.orgs.Get(ctx, orgID)
	if err != nil {
		return err
	}
	if name = normIngress(name); name == og.PRTileIngress {
		return nil
	}
	if err := o.checkIngressDefault(ctx, orgID, name, func(f rowFacts) bool { return f.pr }); err != nil {
		return err
	}
	c := hostChange{OrgID: orgID, PR: &name}
	flips, err := o.guard(ctx, c, pinChange{}, confirm)
	if err != nil {
		return err
	}
	og.PRTileIngress = name
	err = o.store.Tx(ctx, func(tx store.Tx) error {
		if err := tx.Orgs.Update(ctx, og); err != nil {
			return err
		}
		return enqueueFlips(ctx, tx, flips)
	})
	unlock()
	if err != nil {
		return err
	}
	return o.ingressFollows(ctx)
}

// TierView is a tier with its pin by placement name.
type TierView struct {
	Tier
	Pin string `json:"pin"`
}

// TierViewOf adds the pin's name to t.
func (o *Orchestrator) TierViewOf(ctx context.Context, t Tier) (TierView, error) {
	v := TierView{Tier: t}
	if t.PlacementID == nil {
		return v, nil
	}
	p, err := o.store.Placements.Get(ctx, *t.PlacementID)
	v.Pin = p.Name
	return v, err
}

// setTierPinFile is SetTierPin for the org file: the approved plan is the
// owner's say, the moves it shows are confirmed.
func (o *Orchestrator) setTierPinFile(ctx context.Context, orgID, slug, name string) error {
	t, err := o.tiers.GetBySlug(ctx, orgID, slug)
	if err != nil {
		return err
	}
	og, err := o.orgs.Get(ctx, orgID)
	if err != nil {
		return err
	}
	by := &Principal{User: User{ID: "configfile"}}
	var p store.Placement
	if name != "" {
		if p, err = o.offers(ctx, by, orgID, name); err != nil {
			return err
		}
	}
	_, err = o.pinScope(ctx, by, og, scopeTier, t.ID, p, name, slug, nil)
	return err
}

// TierBySlug is the org's tier with that slug.
func (o *Orchestrator) TierBySlug(ctx context.Context, orgID, slug string) (Tier, error) {
	return o.tiers.GetBySlug(ctx, orgID, slug)
}

// TiersPage is what the org's Tiers page offers beside the tiers themselves.
type TiersPage struct {
	Tiers   []TierView
	Choices []TileIngressChoice // direct, then what the org's zones and the server offer
	Places  []PlacementNode     // placements open to the org, for the pin
	// PRIngress is the org's PR default, "" = none.
	PRIngress string
	// PRPublicWhileTiersPrivate: every tier has a private default and PR envs
	// still have a public one.
	PRPublicWhileTiersPrivate bool
}

// TiersPageOf reads the Tiers page of org.
func (o *Orchestrator) TiersPageOf(ctx context.Context, orgID string) (TiersPage, error) {
	var p TiersPage
	og, err := o.orgs.Get(ctx, orgID)
	if err != nil {
		return p, err
	}
	ts, err := o.tiers.List(ctx, orgID)
	if err != nil {
		return p, err
	}
	m := ingressMemo{}
	offers, err := o.serverOffers(ctx, m)
	if err != nil {
		return p, err
	}
	zones, err := o.dns.All(ctx)
	if err != nil {
		return p, err
	}
	var offered []connectors.Ingress
	for _, z := range zones {
		if !dnscap.MayUse(z, orgID) {
			continue
		}
		zi, err := o.zoneIngress(ctx, z, m)
		if err != nil {
			return p, err
		}
		offered = append(offered, zi.offered()...)
	}
	private := map[string]bool{}
	p.Choices = []TileIngressChoice{{Name: tileingress.Direct, Label: "Direct"}}
	for _, i := range withOffers(offered, offers) {
		if _, dup := private[i.Name]; dup {
			continue
		}
		private[i.Name] = i.Private
		p.Choices = append(p.Choices, TileIngressChoice{Name: i.Name, Label: cmp.Or(i.Label, i.Name), Hint: i.Hint})
	}
	private[tailscaleIngress] = true
	for _, t := range ts {
		v, err := o.TierViewOf(ctx, t)
		if err != nil {
			return p, err
		}
		p.Tiers = append(p.Tiers, v)
	}
	if p.Places, err = o.OfferedPlacements(ctx, orgID, Needs{}); err != nil {
		return p, err
	}
	p.PRIngress = og.PRTileIngress
	allPrivate := len(ts) > 0
	for _, t := range ts {
		allPrivate = allPrivate && private[t.TileIngress]
	}
	p.PRPublicWhileTiersPrivate = allPrivate && !private[og.PRTileIngress]
	return p, nil
}

// SetTierDefaults sets a tier's ingress default and its pin ("" clears each)
// in one go: one plan, one confirm, one write. A change that flips addresses
// or moves envs answers *ConfirmNeeded, with both lists, until confirm is its
// code; nothing is written before that.
func (o *Orchestrator) SetTierDefaults(ctx context.Context, by *Principal, orgID, slug, ingress, pin, confirm string) (Tier, error) {
	t, _, err := o.setTierDefaults(ctx, by, orgID, slug, ingress, pin, confirm)
	return t, err
}

func (o *Orchestrator) setTierDefaults(ctx context.Context, by *Principal, orgID, slug, ingress, pin, confirm string) (Tier, []Job, error) {
	unlock := o.lockIngress()
	defer unlock()
	d, err := o.planTierDefaults(ctx, by, orgID, slug, ingress, pin, confirm)
	if err != nil {
		return d.t, nil, err
	}
	ctx = bindPinReview(ctx, by, d.pp.plans)
	d.pp.scope, d.pp.pinName = scopeTier+":"+d.t.ID, pin
	if !d.pinSet && !d.ingress {
		jobs, err := o.retryReviewedPin(ctx, by, d.pp)
		if err != nil || len(jobs) > 0 {
			return d.t, jobs, err
		}
	}
	t := d.t
	pm, err := o.prepareReviewedPinBatch(ctx, d.pp)
	if err != nil {
		return t, nil, err
	}
	err = o.writeFirstPlacementMoves(ctx, d.pp.first, func(tx store.Tx) error {
		if d.pinSet {
			if err := o.recordReviewedPinBatch(ctx, tx, pm, d.pp); err != nil {
				return err
			}
		}
		if d.ingress {
			t.TileIngress = d.name
		}
		if d.pinSet {
			t.PlacementID = d.ch.Pin
		}
		if d.ingress || d.pinSet {
			if err := tx.Tiers.Update(ctx, t); err != nil {
				return err
			}
		}
		if d.pinSet {
			if err := o.auditPlacement(ctx, tx, by, "placement.pin", scopeTier, t.ID, "placement "+pin); err != nil {
				return err
			}
		}
		return enqueueFlips(ctx, tx, d.flips)
	})
	unlock()
	if err != nil {
		return t, nil, err
	}
	d.pp.parentID = pm.ID
	jobs, err := o.runMoves(ctx, by, d.pp)
	if err == nil {
		err = o.followPin(ctx, d.pp)
	}
	if err != nil {
		return t, jobs, err
	}
	if d.pinSet {
		o.kickMesh()
	}
	return t, jobs, o.ingressFollows(ctx)
}

// tierDefaults is a tier defaults change worked out, nothing written.
type tierDefaults struct {
	t       Tier
	name    string // the ingress default after
	ingress bool   // it changes
	ch      scopeChange
	pinSet  bool // the pin changes
	pp      pinChange
	flips   []IngressFlip
}

func (o *Orchestrator) planTierDefaults(ctx context.Context, by *Principal, orgID, slug, ingress, pin, confirm string) (tierDefaults, error) {
	var d tierDefaults
	t, err := o.tiers.GetBySlug(ctx, orgID, slug)
	if err != nil {
		return d, err
	}
	d.t = t
	og, err := o.orgs.Get(ctx, orgID)
	if err != nil {
		return d, err
	}
	d.name = normIngress(ingress)
	d.ingress = d.name != t.TileIngress
	c := hostChange{}
	if d.ingress {
		covers := func(f rowFacts) bool { return !f.pr && f.slug == slug }
		if err := o.checkIngressDefault(ctx, orgID, d.name, covers); err != nil {
			return d, err
		}
		c = hostChange{OrgID: orgID, Tiers: map[string]*string{slug: &d.name}}
	}
	d.ch = scopeChange{Kind: scopeTier, ID: t.ID, SetPin: true}
	if pin != "" {
		p, err := o.offers(ctx, by, orgID, pin)
		if err != nil {
			return d, err
		}
		d.ch.Pin = &p.ID
	}
	d.pinSet = (d.ch.Pin == nil) != (t.PlacementID == nil) || d.ch.Pin != nil && *d.ch.Pin != *t.PlacementID
	if d.pinSet {
		if d.pp, err = o.planChange(ctx, og, d.ch, nil, true); err != nil {
			return d, err
		}
		if d.ingress && slices.ContainsFunc(d.pp.plans, func(p PlacementMovePlan) bool { return p.backup != nil }) {
			return d, errs.Conflictf("Save the ingress and the environment move in separate changes so the move can verify its reviewed routes.")
		}
		o.markPinReview(d.pp.plans, by, scopeTier, t.ID, pin)
	}
	d.flips, err = o.guard(ctx, c, d.pp, confirm)
	return d, err
}

// PlanTierDefaults is what SetTierDefaults with no confirm would answer,
// with nothing written: *ConfirmNeeded when the change waits for a confirm,
// a refusal, or nil.
func (o *Orchestrator) PlanTierDefaults(ctx context.Context, by *Principal, orgID, slug, ingress, pin string) error {
	_, err := o.planTierDefaults(ctx, by, orgID, slug, ingress, pin, "")
	return err
}

// PlanPRIngress is SetPRIngress with no confirm and nothing written.
func (o *Orchestrator) PlanPRIngress(ctx context.Context, orgID, name string) error {
	og, err := o.orgs.Get(ctx, orgID)
	if err != nil {
		return err
	}
	if name = normIngress(name); name == og.PRTileIngress {
		return nil
	}
	if err := o.checkIngressDefault(ctx, orgID, name, func(f rowFacts) bool { return f.pr }); err != nil {
		return err
	}
	_, err = o.guard(ctx, hostChange{OrgID: orgID, PR: &name}, pinChange{}, "")
	return err
}

// TierEdit is a tier PATCH: a field left nil stays. A rename stands alone
// (its moves and flips are its own list); lock may go with anything.
type TierEdit struct {
	Slug, TileIngress, Pin *string
	Locked                 *bool
	Confirm                string
}

// PatchTier applies a TierEdit in one call: the ingress and the pin are
// planned, confirmed and written together before the lock is touched.
func (o *Orchestrator) PatchTier(ctx context.Context, by *Principal, orgID, slug string, e TierEdit) (Tier, []Job, error) {
	t, err := o.tiers.GetBySlug(ctx, orgID, slug)
	if err != nil {
		return t, nil, err
	}
	var jobs []Job
	switch {
	case e.Slug != nil && *e.Slug != slug:
		if e.TileIngress != nil || e.Pin != nil {
			return t, nil, errs.Invalidf("slug", "rename a tier on its own; change its ingress or pin in another call")
		}
		if t, jobs, err = o.RenameTierMove(ctx, by, orgID, slug, *e.Slug, e.Confirm); err != nil {
			return t, jobs, err
		}
		slug = t.Slug
	case e.TileIngress != nil || e.Pin != nil:
		v, err := o.TierViewOf(ctx, t)
		if err != nil {
			return t, nil, err
		}
		ingress, pin := t.TileIngress, v.Pin
		if e.TileIngress != nil {
			ingress = *e.TileIngress
		}
		if e.Pin != nil {
			pin = *e.Pin
		}
		if t, jobs, err = o.setTierDefaults(ctx, by, orgID, slug, ingress, pin, e.Confirm); err != nil {
			return t, jobs, err
		}
	}
	if e.Locked != nil {
		t, err = o.SetTierLock(ctx, orgID, slug, *e.Locked)
	}
	return t, jobs, err
}
