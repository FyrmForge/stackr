package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/FyrmForge/stackr/internal/authz"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/orgconfig"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/promote"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connector"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/environment"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/planfile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// Config files and placements: the org file and the stack file name a pin,
// an ingress and exits by placement name. This file gathers the facts their
// plans check (flows never read the store) and applies the changes through
// the same verbs the panel uses (SetPin, SetIngress, SetExits).

// placementNames is every placement id -> name.
func (o *Orchestrator) placementNames(ctx context.Context) (map[string]string, error) {
	ps, err := o.store.Placements.List(ctx)
	names := make(map[string]string, len(ps))
	for _, p := range ps {
		names[p.ID] = p.Name
	}
	return names, err
}

// placementFacts is the placements as org orgID sees them, by name: open to
// the org, has a node, node online, node tags.
func (o *Orchestrator) placementFacts(ctx context.Context, orgID string) (planfile.PlacementFacts, error) {
	f := planfile.PlacementFacts{Known: map[string]planfile.PlacementFact{}}
	ps, err := o.store.Placements.List(ctx)
	if err != nil {
		return f, err
	}
	for _, p := range ps {
		fact := planfile.PlacementFact{Open: p.OpenToAll}
		if !fact.Open {
			if fact.Open, err = o.store.PlacementOrgs.Has(ctx, p.ID, orgID); err != nil {
				return f, err
			}
		}
		if p.NodeID != "" {
			switch n, err := o.store.Nodes.Get(ctx, p.NodeID); {
			case err == nil:
				fact.HasNode = true
				fact.Online = n.Role == node.Controller || n.Status == node.StatusOnline
				fact.Tags = node.Tags(n)
			case !errors.Is(err, errs.ErrNotFound): // a forgotten node: the placement names it, nothing stands there
				return f, err
			}
		}
		f.Known[p.Name] = fact
	}
	return f, nil
}

// placingOf is the pin, ingress and exits set at one scope, by name. pin is
// the scope's pin id, nil for none.
func (o *Orchestrator) placingOf(ctx context.Context, kind, id string, pin *string, names map[string]string) (planfile.Placing, error) {
	name := func(x string) string {
		if n, ok := names[x]; ok {
			return n
		}
		return x // own
	}
	var p planfile.Placing
	if pin != nil {
		p.Pin = name(*pin)
	}
	pick, err := o.store.IngressPicks.Get(ctx, kind, id)
	if err != nil {
		return p, err
	}
	if pick != "" {
		p.Ingress = name(pick)
	}
	rungs, err := o.store.ExitLadders.List(ctx, kind, id)
	for _, r := range rungs {
		p.Exits = append(p.Exits, name(r.TargetID))
	}
	return p, err
}

// stackFileNeeds is, per env slug, what the stack's file at its config
// branch's head asks of a node (volumes, an operated tile): a pin is checked
// against an env the file declares before its first deploy writes it down.
// No config repo: nil. A file that cannot be read refuses, as the stack
// plan does, rather than let a pin through unchecked.
func (o *Orchestrator) stackFileNeeds(ctx context.Context, og store.Org, st store.Stack) (map[string]planfile.Needs, error) {
	r, err := o.stackFileResolved(ctx, og, st)
	if err != nil {
		return nil, errs.Conflictf("stack %s: its file cannot be read to check the pin: %v", st.Slug, err)
	}
	if r == nil {
		return nil, nil
	}
	out := make(map[string]planfile.Needs, len(r.Envs))
	for slug, e := range r.Envs {
		out[slug] = promote.FileNeeds(e)
	}
	return out, nil
}

// stackFileResolved is the stack's file at its config branch's head, parsed;
// nil with no config repo.
func (o *Orchestrator) stackFileResolved(ctx context.Context, og store.Org, st store.Stack) (*promote.Resolved, error) {
	if st.ConfigRepo == "" {
		return nil, nil
	}
	_, sha, err := o.configHead(ctx, st)
	if err != nil {
		return nil, err
	}
	data, fetch, err := o.stackFile(ctx, st, sha, io.Discard)
	if err != nil {
		return nil, err
	}
	return promote.Load(data, fetch, og.Slug)
}

// envPath is "stack/env", the key plans use for an env.
func envPath(st store.Stack, e store.Environment) string { return st.Slug + "/" + e.Slug }

// pinMoves is, per env path, the move pinning envs to placement would cause:
// the envs whose node would change (PlanEnvPin). Nothing is computed for a
// placement that is not declared or has no node; the plan reports those.
func (o *Orchestrator) pinMoves(ctx context.Context, facts planfile.PlacementFacts, placement string, envs map[string]store.Environment) (map[string]planfile.MoveFact, error) {
	if f, ok := facts.Known[placement]; !ok || !f.HasNode {
		return nil, nil
	}
	target, err := o.store.Placements.GetByName(ctx, placement)
	if err != nil {
		return nil, err
	}
	out := map[string]planfile.MoveFact{}
	for _, path := range slices.Sorted(maps.Keys(envs)) {
		e := envs[path]
		// The placement says target while a move that failed may have left the
		// env on the old node: it takes the pin only when it also runs there
		// (or nowhere yet) and no move of it is unfinished. A move in cleaning
		// is leftovers only once the env stays where it is.
		same := e.PlacementID == target.ID && (e.NodeID == "" || e.NodeID == target.NodeID)
		var berr error
		if !o.moveJobLive(ctx, e.ID) { // a move with a job is waited for: its promote asks again when it runs
			berr = o.promoteBusy(ctx, e.ID, false, !same)
		}
		if berr != nil {
			if _, ok := errs.IsConflict(berr); !ok && !errors.Is(berr, errs.ErrRefused) {
				return nil, berr
			}
			out[path] = planfile.MoveFact{From: o.placementName(ctx, e.PlacementID), To: placement, Env: e.ID, Busy: berr.Error()}
			continue
		}
		if same {
			continue
		}
		if o.envEmpty(ctx, e.ID) { // nothing on it: it takes the pin, no move
			if e.NodeID == target.NodeID {
				continue
			}
			if out[path], err = o.emptyMoveFact(ctx, e, target); err != nil {
				return nil, err
			}
			continue
		}
		pl, err := o.PlanEnvPin(ctx, e.ID, placement)
		if err != nil {
			return nil, err
		}
		if len(pl.Envs) == 0 { // same node: the env is re-homed, nothing moves
			continue
		}
		if pl.Restore || e.NodeID == "" { // no way to confirm it here: Runs on does it
			out[path] = planfile.MoveFact{From: pl.From, To: placement, Env: e.ID, Busy: path + " cannot be moved from here. Use Runs on in its Placement settings."}
			continue
		}
		l := pl.Envs[0]
		out[path] = planfile.MoveFact{
			From: pl.From, To: placement, Checks: pl.Checks, Downtime: l.Downtime,
			Env: e.ID, ToID: target.ID, Mark: moveMark(e.ID, e.NodeID, target.NodeID, pl.From, placement), Volumes: l.Volumes, Tiles: l.Tiles, Bytes: l.Bytes, Warnings: pl.Warnings,
		}
	}
	return out, nil
}

// moveMark names one move: the env, both nodes and both placements. Sizes are
// not in it, they change all the time.
func moveMark(envID, fromNode, toNode, from, to string) string {
	h := sha256.Sum256([]byte(strings.Join([]string{envID, fromNode, toNode, from, to}, "\x00")))
	return hex.EncodeToString(h[:6])
}

// movable are the stack's envs a pin can move: static ones, by path.
func (o *Orchestrator) movable(ctx context.Context, st store.Stack, skip ...string) (map[string]store.Environment, error) {
	es, err := o.envs.List(ctx, st.ID)
	out := map[string]store.Environment{}
	for _, e := range es {
		if e.Type != environment.Ephemeral && !slices.Contains(skip, e.Slug) {
			out[envPath(st, e)] = e
		}
	}
	return out, err
}

// pinCovered are the static envs, by path, that a pin set at an org or stack
// would decide: the ones no env pin, stack pin or tier pin (by slug) answers
// first. The resolver itself says so, so preview, fit, DNS and apply agree.
func (o *Orchestrator) pinCovered(ctx context.Context, orgID, kind, id string, skip ...string) (map[string]store.Environment, error) {
	og, err := o.orgs.Get(ctx, orgID)
	if err != nil {
		return nil, err
	}
	sts, err := o.store.Stacks.ListByOrg(ctx, orgID)
	if err != nil {
		return nil, err
	}
	s, err := o.loadSnap(ctx, og, sts)
	if err != nil {
		return nil, err
	}
	mark := "covered"
	ch := scopeChange{Kind: kind, ID: id, Pin: &mark, SetPin: true}
	out := map[string]store.Environment{}
	for _, st := range sts {
		es, err := o.envs.List(ctx, st.ID)
		if err != nil {
			return nil, err
		}
		for _, e := range es {
			if e.Type != environment.Ephemeral && !slices.Contains(skip, e.Slug) && s.pick(envLikeOf(e), &ch) == mark {
				out[envPath(st, e)] = e
			}
		}
	}
	return out, nil
}

// orgPlacements fills what the org plan checks its pin, ingress and exits
// against; orgMoves adds what depends on the file.
func (o *Orchestrator) orgPlacements(ctx context.Context, live *orgconfig.Live) error {
	var err error
	if live.Placements, err = o.placementFacts(ctx, live.Org.ID); err != nil {
		return err
	}
	names, err := o.placementNames(ctx)
	if err != nil {
		return err
	}
	if live.Current, err = o.placingOf(ctx, ScopeOrg, live.Org.ID, live.Org.PlacementID, names); err != nil {
		return err
	}
	return nil
}

// orgMoves fills what depends on the parsed file, and only when it names a
// pin: EnvNeeds, what the envs the org pin covers ask of their node, and
// Moves, the envs the pin would move. A stack with its own pin is not covered.
func (o *Orchestrator) orgMoves(ctx context.Context, live *orgconfig.Live, f *orgconfig.File) error {
	live.Moves, live.EnvNeeds, live.FileErrors, live.DNS, live.DNSNotes, live.FileNotes = nil, nil, nil, nil, nil, nil
	o.orgFileWarns(ctx, live, f)
	var ws []promote.PlacementWrite
	if f.Pin != "" && f.Pin != live.Current.Pin {
		ws = append(ws, promote.PlacementWrite{Scope: ScopeOrg, ScopeID: live.Org.ID, Field: "pin", Refs: []string{f.Pin}})
	}
	if f.Ingress != "" && f.Ingress != live.Current.Ingress {
		ws = append(ws, promote.PlacementWrite{Scope: ScopeOrg, ScopeID: live.Org.ID, Field: "ingress", Refs: []string{f.Ingress}})
	}
	var err error
	if live.DNS, live.DNSNotes, err = o.configDNS(ctx, ws); err != nil {
		return err
	}
	return o.orgPinMoves(ctx, live, f)
}

// orgFileWarns notes, before approval, an env a stack's file declares that is
// not made yet and gives no branch or promote: the push would skip it. The
// stack files are read at the binding the org file gives (as orgFileNeeds
// does); one that cannot be read is no warning here, the stack plan says so.
// ponytail: a second read of each file when a pin is set too; share the read
// if a git fetch per stack on every org plan shows up.
func (o *Orchestrator) orgFileWarns(ctx context.Context, live *orgconfig.Live, f *orgconfig.File) {
	for _, slug := range slices.Sorted(maps.Keys(f.Stacks)) {
		st := store.Stack{ID: "new-" + live.Org.ID + "-" + slug, OrgID: live.Org.ID, Slug: slug}
		for _, sl := range live.Stacks {
			if sl.Stack.Slug == slug {
				st = sl.Stack
			}
		}
		b := f.Stacks[slug].Binding(live.Org, live.Connectors)
		st.ConfigRepo, st.ConfigBranch, st.ConfigPath, st.ConfigConnectorID = b.Repo, b.Branch, b.Path, b.ConnectorID
		if c, err := connector.ForStack(live.Connectors, live.Org, st); err == nil && b.Repo != "" {
			if w := o.repoWarning(c, b.Repo); w != "" {
				live.FileNotes = append(live.FileNotes, "stacks."+slug+": "+w)
			}
		}
		r, err := o.stackFileResolved(ctx, live.Org, st)
		if err != nil || r == nil {
			continue
		}
		have, err := o.envs.Ladder(ctx, st.ID)
		if err != nil {
			continue
		}
		for _, name := range r.Order {
			if r.Envs[name].FromKind == "" && !slices.ContainsFunc(have, func(e store.Environment) bool { return e.Slug == name }) {
				live.FileNotes = append(live.FileNotes, slug+"/"+name+": the file gives it no branch or promote")
			}
		}
	}
}

// orgPinMoves is the part of orgMoves that only a pin asks for.
func (o *Orchestrator) orgPinMoves(ctx context.Context, live *orgconfig.Live, f *orgconfig.File) error {
	if f.Pin == "" {
		return nil
	}
	envs, err := o.pinCovered(ctx, live.Org.ID, ScopeOrg, live.Org.ID)
	if err != nil {
		return err
	}
	live.EnvNeeds = map[string]planfile.Needs{}
	for path, e := range envs {
		n, err := o.envNeeds(ctx, e.ID)
		if err != nil {
			return err
		}
		live.EnvNeeds[path] = n
	}
	o.orgFileNeeds(ctx, live, f)
	if f.Pin == live.Current.Pin {
		return nil
	}
	live.Moves, err = o.pinMoves(ctx, live.Placements, f.Pin, envs)
	return err
}

// orgFileNeeds adds to live.EnvNeeds what the stack files of the stacks the
// org pin covers declare, read at the binding the org file gives them (a
// stack it adds too), so a volume no deploy wrote down yet still needs
// storage. A file that cannot be read is a blocker in FileErrors.
func (o *Orchestrator) orgFileNeeds(ctx context.Context, live *orgconfig.Live, f *orgconfig.File) {
	covered := map[string]store.Stack{}
	pinned := map[string]bool{}
	for _, sl := range live.Stacks {
		if sl.Stack.PlacementID != nil {
			pinned[sl.Stack.Slug] = true
		} else {
			covered[sl.Stack.Slug] = sl.Stack
		}
	}
	for slug, ref := range f.Stacks {
		if pinned[slug] {
			continue
		}
		st, ok := covered[slug]
		if !ok { // the apply creates it; its clone gets a directory of its own
			st = store.Stack{ID: "new-" + live.Org.ID + "-" + slug, OrgID: live.Org.ID, Slug: slug}
		}
		b := ref.Binding(live.Org, live.Connectors)
		st.ConfigRepo, st.ConfigBranch, st.ConfigPath, st.ConfigConnectorID = b.Repo, b.Branch, b.Path, b.ConnectorID
		covered[slug] = st
	}
	for _, slug := range slices.Sorted(maps.Keys(covered)) {
		fn, err := o.stackFileNeeds(ctx, live.Org, covered[slug])
		if err != nil {
			live.FileErrors = append(live.FileErrors, err.Error())
			continue
		}
		for env, n := range fn {
			path := slug + "/" + env
			cur := live.EnvNeeds[path]
			cur.Storage = cur.Storage || n.Storage
			live.EnvNeeds[path] = cur
		}
	}
}

// mayPlaceKey marks a promote's ctx as approved by someone who may change
// pin, ingress and exits: an org owner (placement.write), the same right the
// Placement tab and the pin routes ask. No mark: a stack plan that changes
// one is blocked (promote.NeedsOwner), so a member's promote or a push's
// auto promote never moves an env; it waits for an owner.
type mayPlaceKey struct{}

func withMayPlace(ctx context.Context, ok bool) context.Context {
	return context.WithValue(ctx, mayPlaceKey{}, ok)
}

// placeAdminKey marks a promote's ctx as approved by a server admin, who may
// use any node.
type placeAdminKey struct{}

// mayPlace says by may change the placing of the env's stack.
func (o *Orchestrator) mayPlace(ctx context.Context, by *Principal, envID string) (bool, error) {
	if by == nil {
		return false, nil
	}
	e, err := o.envs.Get(ctx, envID)
	if err != nil {
		return false, err
	}
	st, err := o.stacks.Get(ctx, e.StackID)
	if err != nil {
		return false, err
	}
	return authz.Can(by.Access, "placement.write", authz.Resource{OrgID: st.OrgID, StackID: st.ID}) == nil, nil
}

// stackPlacements is promote's Placements: the facts and lookups for the
// stack plan of one env.
func (o *Orchestrator) stackPlacements(ctx context.Context, envID string) (promote.PlacementLive, error) {
	var live promote.PlacementLive
	e, err := o.envs.Get(ctx, envID)
	if err != nil {
		return live, err
	}
	st, err := o.stacks.Get(ctx, e.StackID)
	if err != nil {
		return live, err
	}
	og, err := o.orgs.Get(ctx, st.OrgID)
	if err != nil {
		return live, err
	}
	names, err := o.placementNames(ctx)
	if err != nil {
		return live, err
	}
	if live.Placements, err = o.placementFacts(ctx, og.ID); err != nil {
		return live, err
	}
	if live.Stack, err = o.placingOf(ctx, ScopeStack, st.ID, st.PlacementID, names); err != nil {
		return live, err
	}
	if live.Env, err = o.placingOf(ctx, ScopeEnv, e.ID, e.PinPlacementID, names); err != nil {
		return live, err
	}
	snap, err := o.loadSnap(ctx, og, []store.Stack{st})
	if err != nil {
		return live, err
	}
	noPin := envLikeOf(e)
	noPin.PinPlacementID = nil
	live.Inherit = names[snap.pick(noPin, nil)]
	all, err := o.movable(ctx, st)
	if err != nil {
		return live, err
	}
	live.Needs = func(ctx context.Context) (map[string]planfile.Needs, error) {
		out := map[string]planfile.Needs{}
		for _, x := range all {
			n, err := o.envNeeds(ctx, x.ID)
			if err != nil {
				return nil, err
			}
			out[x.Slug] = n
		}
		return out, nil
	}
	live.Moves = func(ctx context.Context, scope, placement string, except []string) (map[string]planfile.MoveFact, error) {
		envs := map[string]store.Environment{envPath(st, e): e}
		if scope == ScopeStack {
			var err error
			if envs, err = o.pinCovered(ctx, og.ID, ScopeStack, st.ID, except...); err != nil {
				return nil, err
			}
		}
		return o.pinMoves(ctx, live.Placements, placement, envs)
	}
	live.Set = func(ctx context.Context, w promote.PlacementWrite) error { return o.setPlacing(ctx, w) }
	live.Rehome = o.rehomeEnv
	live.DNS = o.configDNS
	live.MayPlace, _ = ctx.Value(mayPlaceKey{}).(bool)
	return live, nil
}

// setPlacing applies one planned stack-file change.
func (o *Orchestrator) setPlacing(ctx context.Context, w promote.PlacementWrite) error {
	switch w.Field {
	case "pin":
		return o.setPin(ctx, w.Scope, w.ScopeID, w.Refs[0], w.Except, false)
	case "ingress":
		return o.SetIngress(ctx, nil, w.Scope, w.ScopeID, w.Refs[0])
	case "exits":
		return o.SetExits(ctx, nil, w.Scope, w.ScopeID, w.Refs)
	}
	return nil
}

// setPin pins a scope and moves the envs it takes along (D4), but the ones
// in except. A move is a queued job, not awaited; the writes act as the
// config file (the security log reads "configfile"; no admin rights, so the
// org's open-to check still holds). confirmed says the moves of filled envs
// were approved: the org file's plan names them and its approval stands for
// them. A promote's pin is not: it only takes envs with nothing on them, and
// one that filled up since the plan refuses (a filled env moves by Move and
// promote, before the promote runs).
func (o *Orchestrator) setPin(ctx context.Context, kind, id, placement string, except []string, confirmed bool) error {
	by := &Principal{User: User{ID: "configfile"}}
	confirm := ""
	if confirmed {
		confirm = o.scopeSlug(ctx, kind, id)
	}
	_, err := o.PinScope(ctx, by, kind, id, placement, confirm, except...)
	return err
}

// applyOrgPlacing applies the org file's pin, ingress and exits changes. The
// moving envs are the ones the diff just computed.
func (o *Orchestrator) applyOrgPlacing(ctx context.Context, og store.Org, f *orgconfig.File, live orgconfig.Live, kind string) error {
	switch kind {
	case "pin":
		return o.setPin(ctx, ScopeOrg, og.ID, f.Pin, nil, true)
	case "ingress":
		return o.SetIngress(ctx, nil, ScopeOrg, og.ID, f.Ingress)
	case "exits":
		return o.SetExits(ctx, nil, ScopeOrg, og.ID, f.Exits)
	}
	return nil
}

// configDNS shows, for the pin and ingress writes a file plans, the hosts
// that would enter by another ingress node (DNSForMove, the list the panel's
// move screen shows): a managed host is a change row the connector repoints
// on apply, a hand-managed one a note to set by hand. Neither blocks.
// ponytail: one ingress write wins per tile (the last that covers it); the
// files only plan one per scope, so this holds until a tile has two.
func (o *Orchestrator) configDNS(ctx context.Context, ws []promote.PlacementWrite) ([]planfile.Change, []string, error) {
	over := map[string]*ingressOver{}
	for _, w := range ws {
		if w.Field != "pin" && w.Field != "ingress" {
			continue
		}
		p, err := o.store.Placements.GetByName(ctx, w.Refs[0])
		if err != nil {
			continue // an unknown placement is the plan's blocker, not ours
		}
		envs, err := o.writeEnvs(ctx, w)
		if err != nil {
			return nil, nil, err
		}
		for _, e := range envs {
			ts, err := o.store.Tiles.ListByEnv(ctx, e.ID)
			if err != nil {
				return nil, nil, err
			}
			for _, t := range ts {
				if over[t.ID] == nil {
					over[t.ID] = &ingressOver{}
				}
				if w.Field == "pin" {
					over[t.ID].envNode = p.NodeID
				} else {
					over[t.ID].kind, over[t.ID].id, over[t.ID].pick = w.Scope, w.ScopeID, p.ID
				}
			}
		}
	}
	to := map[string]string{}
	for tid, ov := range over {
		var err error
		if to[tid], err = o.ingressWith(ctx, tid, ov); err != nil {
			return nil, nil, err
		}
	}
	m, err := o.DNSForMove(ctx, to)
	if err != nil {
		return nil, nil, err
	}
	var cs []planfile.Change
	var notes []string
	// a destination with no public address has nothing to point at: say so
	noIP := func(h DNSHost) bool {
		if len(h.Want) > 0 {
			return false
		}
		name := h.Host
		for tid, dest := range to {
			ds, _ := o.store.Domains.ListByTile(ctx, tid)
			if slices.ContainsFunc(ds, func(d store.Domain) bool { return d.Host == h.Host }) {
				if _, _, nm, err := o.nodeAddrs(ctx, dest); err == nil && nm != "" {
					name = nm
				}
			}
		}
		notes = append(notes, fmt.Sprintf("%s: Node %s has no public IP address; set one on the node before traffic moves", h.Host, name))
		return true
	}
	for _, h := range m.Managed {
		if !noIP(h) {
			cs = append(cs, planfile.Change{Kind: "dns", Tile: h.Connector, Field: h.Host, Old: strings.Join(h.Old, ", "), New: strings.Join(h.New, ", ")})
		}
	}
	for _, h := range m.Hand {
		if noIP(h) {
			continue
		}
		recs := make([]string, len(h.Records))
		for i, r := range h.Records {
			recs[i] = r.Type + " " + r.Value
		}
		notes = append(notes, fmt.Sprintf("%s -> %s: set by hand before traffic moves", h.Host, strings.Join(recs, ", ")))
	}
	return cs, notes, nil
}

// writeEnvs are the envs a pin or ingress write covers: a pin skips the
// ephemeral envs, the stacks with a pin of their own (org scope) and the
// envs the file pins itself (Except).
func (o *Orchestrator) writeEnvs(ctx context.Context, w promote.PlacementWrite) ([]store.Environment, error) {
	if w.Scope == ScopeEnv {
		e, err := o.store.Environments.Get(ctx, w.ScopeID)
		return []store.Environment{e}, err
	}
	orgID := w.ScopeID
	if w.Scope == ScopeStack {
		st, err := o.stacks.Get(ctx, w.ScopeID)
		if err != nil {
			return nil, err
		}
		orgID = st.OrgID
	}
	if w.Field == "pin" {
		m, err := o.pinCovered(ctx, orgID, w.Scope, w.ScopeID, w.Except...)
		return slices.Collect(maps.Values(m)), err
	}
	sts := []store.Stack{{ID: w.ScopeID}}
	if w.Scope != ScopeStack {
		var err error
		if sts, err = o.store.Stacks.ListByOrg(ctx, w.ScopeID); err != nil {
			return nil, err
		}
	}
	var out []store.Environment
	for _, st := range sts {
		es, err := o.store.Environments.ListByStack(ctx, st.ID)
		if err != nil {
			return nil, err
		}
		out = append(out, es...)
	}
	return out, nil
}
