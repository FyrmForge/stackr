package service

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/FyrmForge/stackr/internal/exits"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/environment"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/planfile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// Placement: where an org, stack, env or tile runs (a pin for new envs, the
// env's own placement once made), which placement its public traffic comes in
// on, and the ordered exits its outbound traffic leaves by. A scope with no
// value of its own inherits from the one above it. A placement names one node
// at a time; members see placement names, never node names (D3).
//
// Only placements open to the org are offered (a server admin may use any).
// Verbs here do not check the caller's right: the route's middleware does
// (org.write, stack.write, env.write), except the ones for admins.

// Placement scope kinds, top down.
const (
	ScopeOrg   = "org"
	ScopeStack = "stack"
	ScopeEnv   = "env"
	ScopeTile  = "tile"
)

// OwnRung in an exit ladder is "the node the app runs on": a rung that is
// the own uplink, resolved per env when the mesh is built.
const OwnRung = "own"

// Exit rung states, as the ladder on the node reports them.
const (
	RungInUse   = "in use"
	RungStandby = "standby"
	RungDown    = "down"
)

// PlacementNode is, in a PlacementView, a placement offered to the org: ID
// and Name are both the placement name, never the node's. The exit view
// (nodeexit.go) lists egress nodes with it.
type PlacementNode struct {
	ID, Name   string
	Controller bool
	Ingress    bool   // tagged ingress
	Egress     bool   // tagged egress
	Why        string // a placement that does not fit the scope: "needs storage", "no node yet", "offline"
}

// PlacementRung is one rung of an exit ladder. NodeID is the placement name
// (OwnRung for the own uplink). Up and Down are the whole ladder (placement
// names) after moving this rung; nil = it is at that end.
type PlacementRung struct {
	NodeID   string
	Name     string
	Own      bool
	State    string // RungInUse, RungStandby, RungDown, "" = not known
	Detail   string // "no answer for 40 s"
	Up, Down []string
}

// PlacementView is everything the Placement screen of one scope shows.
type PlacementView struct {
	Kind, ID string
	Nodes    []PlacementNode

	// Runs on. Pin is the placement name picked here ("" = inherit); for an
	// env it is the placement it belongs to. PinFrom is the "From stack: x."
	// hint.
	Pin     string
	PinName string
	PinFrom string

	// Ingress: the pick here (a placement name), and where an inherited one
	// comes from. IngressName is the placement in effect, or "cluster default".
	Ingress     string
	IngressName string
	IngressFrom string

	// Exits. Inherited: the ladder shown is the one above's. From names it.
	Rungs     []PlacementRung
	Inherited bool
	ExitsFrom string
	NoNet     bool   // every rung is down and the own node is not one
	NoNetWhy  string // the ladder's reason
	Spare     []PlacementNode
	OwnListed bool
}

type scopeRef struct{ kind, id, name string }

// chain is the scope and the ones above it, nearest first, with the org id.
func (o *Orchestrator) chain(ctx context.Context, kind, id string) ([]scopeRef, store.Org, error) {
	var out []scopeRef
	var og store.Org
	switch kind {
	case ScopeTile:
		t, err := o.store.Tiles.Get(ctx, id)
		if err != nil {
			return nil, og, err
		}
		out = append(out, scopeRef{ScopeTile, t.ID, t.Name})
		kind, id = ScopeEnv, t.EnvironmentID
		fallthrough
	case ScopeEnv:
		if kind == ScopeEnv {
			e, err := o.store.Environments.Get(ctx, id)
			if err != nil {
				return nil, og, err
			}
			out = append(out, scopeRef{ScopeEnv, e.ID, e.Name})
			kind, id = ScopeStack, e.StackID
		}
		fallthrough
	case ScopeStack:
		if kind == ScopeStack {
			s, err := o.store.Stacks.Get(ctx, id)
			if err != nil {
				return nil, og, err
			}
			out = append(out, scopeRef{ScopeStack, s.ID, s.Name})
			id = s.OrgID
		}
		fallthrough
	case ScopeOrg:
		g, err := o.store.Orgs.Get(ctx, id)
		if err != nil {
			return nil, og, err
		}
		out = append(out, scopeRef{ScopeOrg, g.ID, g.Name})
		return out, g, nil
	}
	return nil, og, errs.Invalidf("scope", "unknown scope %q", kind)
}

// OfferedPlacements are the placements open to the org, default first. need
// is what the scope asks of a node: a placement that does not fit says why.
func (o *Orchestrator) OfferedPlacements(ctx context.Context, orgID string, need Needs) ([]PlacementNode, error) {
	ps, err := o.sortedPlacements(ctx)
	if err != nil {
		return nil, err
	}
	var out []PlacementNode
	for _, p := range ps {
		if ok, err := o.placementOpenTo(ctx, p.ID, orgID); err != nil {
			return nil, err
		} else if !ok {
			continue
		}
		st, err := o.nodeStateOf(ctx, p)
		if err != nil {
			return nil, err
		}
		pn := PlacementNode{ID: p.Name, Name: p.Name}
		switch {
		case !st.HasNode:
			pn.Why = "no node yet"
		default:
			tags := node.Tags(st.Node)
			pn.Ingress, pn.Egress = slices.Contains(tags, node.TagIngress), slices.Contains(tags, node.TagEgress)
			pn.Why = strings.Join(planfile.Fits(tags, need), ", ")
			if pn.Why == "" && !st.Online {
				pn.Why = "offline"
			}
		}
		out = append(out, pn)
	}
	return out, nil
}

// scopeNeeds is what the envs a scope covers ask of a node.
func (o *Orchestrator) scopeNeeds(ctx context.Context, kind, id string) (Needs, error) {
	var n Needs
	switch kind {
	case ScopeEnv:
		return o.envNeeds(ctx, id)
	case ScopeOrg, ScopeStack:
		es, err := o.envsUnder(ctx, kind, id)
		if err != nil {
			return n, err
		}
		for _, e := range es {
			en, err := o.envNeeds(ctx, e.ID)
			if err != nil {
				return n, err
			}
			n.Storage = n.Storage || en.Storage
		}
	}
	return n, nil
}

// Placement is the screen for one scope.
func (o *Orchestrator) Placement(ctx context.Context, kind, id string) (PlacementView, error) {
	v := PlacementView{Kind: kind, ID: id}
	ch, og, err := o.chain(ctx, kind, id)
	if err != nil {
		return v, err
	}
	need, err := o.scopeNeeds(ctx, kind, id)
	if err != nil {
		return v, err
	}
	if v.Nodes, err = o.OfferedPlacements(ctx, og.ID, need); err != nil {
		return v, err
	}
	if err := o.pinView(ctx, &v, ch, og); err != nil {
		return v, err
	}
	if err := o.ingressView(ctx, &v, ch); err != nil {
		return v, err
	}
	return v, o.exitsView(ctx, &v, ch)
}

// ingressView fills the ingress part: the nearest pick wins; with none, an
// env enters on its own placement when that node is tagged ingress, else on
// the cluster default (D10).
func (o *Orchestrator) ingressView(ctx context.Context, v *PlacementView, ch []scopeRef) error {
	for i, s := range ch {
		pick, err := o.ingressPick(ctx, s.kind, s.id)
		if err != nil {
			return err
		}
		if pick == "" {
			continue
		}
		name := o.placementName(ctx, pick)
		if i == 0 {
			v.Ingress = name
		}
		v.IngressName = name
		if i > 0 {
			v.IngressFrom = fromHint(s, name)
		}
		return nil
	}
	v.IngressName = "cluster default"
	v.IngressFrom = "From default."
	if v.Kind == ScopeEnv || v.Kind == ScopeTile {
		envID := ch[len(ch)-3].id
		if v.Kind == ScopeEnv {
			envID = ch[0].id
		}
		e, err := o.store.Environments.Get(ctx, envID)
		if err != nil {
			return err
		}
		if n, err := o.store.Nodes.Get(ctx, e.NodeID); err == nil && slices.Contains(node.Tags(n), node.TagIngress) {
			v.IngressName, v.IngressFrom = o.placementName(ctx, e.PlacementID), "From the placement."
		}
	}
	return nil
}

func fromHint(s scopeRef, node string) string {
	return "From " + s.kind + ": " + node + "."
}

// nodeNamer maps a node id to its name, the id itself when unknown.
func (o *Orchestrator) nodeNamer(ctx context.Context) func(string) string {
	names := map[string]string{}
	if ns, err := o.nodeLeaf().List(ctx); err == nil {
		for _, n := range ns {
			names[n.ID] = n.Name
		}
	}
	return func(id string) string {
		if n, ok := names[id]; ok {
			return n
		}
		return id
	}
}

func (o *Orchestrator) pinView(ctx context.Context, v *PlacementView, ch []scopeRef, og store.Org) error {
	if v.Kind == ScopeTile {
		return nil
	}
	pinName := func(pin *string) string {
		if pin == nil {
			return ""
		}
		return o.placementName(ctx, *pin)
	}
	ogPin := pinName(og.PlacementID)
	var stackPin string
	switch v.Kind {
	case ScopeOrg:
		v.Pin = ogPin
	case ScopeStack:
		st, err := o.store.Stacks.Get(ctx, v.ID)
		if err != nil {
			return err
		}
		v.Pin = pinName(st.PlacementID)
		if ogPin != "" {
			v.PinFrom = fromHint(scopeRef{kind: ScopeOrg}, ogPin)
		}
	case ScopeEnv:
		e, err := o.store.Environments.Get(ctx, v.ID)
		if err != nil {
			return err
		}
		st, err := o.store.Stacks.Get(ctx, e.StackID)
		if err != nil {
			return err
		}
		v.Pin = o.placementName(ctx, e.PlacementID)
		stackPin = pinName(st.PlacementID)
		switch {
		case stackPin != "" && stackPin == v.Pin:
			v.PinFrom = fromHint(scopeRef{kind: ScopeStack}, v.Pin)
		case ogPin != "" && ogPin == v.Pin:
			v.PinFrom = fromHint(scopeRef{kind: ScopeOrg}, v.Pin)
		}
	}
	v.PinName = v.Pin
	if v.Kind == ScopeEnv {
		return nil
	}
	// The effective pin new envs get.
	if v.Pin == "" && v.Kind == ScopeStack {
		v.PinName = ogPin
	}
	return nil
}

// envsUnder is every env the org or stack pin covers: an org pin skips
// the stacks with a pin of their own, as the org file plan does, and a PR
// env is its base's, not placed (movable skips them too).
func (o *Orchestrator) envsUnder(ctx context.Context, kind, id string) ([]store.Environment, error) {
	sts := []store.Stack{{ID: id}}
	if kind == ScopeOrg {
		var err error
		if sts, err = o.store.Stacks.ListByOrg(ctx, id); err != nil {
			return nil, err
		}
	}
	var out []store.Environment
	for _, st := range sts {
		if kind == ScopeOrg && st.PlacementID != nil {
			continue
		}
		es, err := o.store.Environments.ListByStack(ctx, st.ID)
		if err != nil {
			return nil, err
		}
		out = append(out, slices.DeleteFunc(es, func(e store.Environment) bool { return e.Type == environment.Ephemeral })...)
	}
	return out, nil
}

// ladders reads the stored ladders of a chain, nearest first, as node ids
// (what the mesh and the resolver use).
func (o *Orchestrator) ladders(ctx context.Context, ch []scopeRef) ([][]string, error) {
	out := make([][]string, len(ch))
	for i, s := range ch {
		l, err := scopeLadder(ctx, o.store, s.kind, s.id)
		if err != nil {
			return nil, err
		}
		out[i] = l
	}
	return out, nil
}

// rawLadders are the stored ladders of a chain, nearest first, as placement
// ids (OwnRung stays), whether or not the placement has a node.
func (o *Orchestrator) rawLadders(ctx context.Context, ch []scopeRef) ([][]string, error) {
	out := make([][]string, len(ch))
	for i, s := range ch {
		rs, err := o.store.ExitLadders.List(ctx, s.kind, s.id)
		if err != nil {
			return nil, err
		}
		for _, r := range rs {
			out[i] = append(out[i], r.TargetID)
		}
	}
	return out, nil
}

func (o *Orchestrator) exitsView(ctx context.Context, v *PlacementView, ch []scopeRef) error {
	ls, err := o.rawLadders(ctx, ch)
	if err != nil {
		return err
	}
	shown, from := ls[0], -1
	if len(shown) == 0 {
		v.Inherited = true
		for i := 1; i < len(ls); i++ {
			if len(ls[i]) > 0 {
				shown, from = ls[i], i
				break
			}
		}
	}
	name := func(id string) string {
		if id == OwnRung {
			return OwnRung
		}
		return o.placementName(ctx, id)
	}
	names := make([]string, len(shown))
	for i, id := range shown {
		names[i] = name(id)
	}
	if from > 0 {
		v.ExitsFrom = "From " + ch[from].kind + ": " + strings.Join(mapNames(names), ", ") + "."
	}
	states, why, down := o.rungStates(ctx, v.Kind, v.ID, shown)
	v.NoNetWhy = why
	for i, id := range shown {
		r := PlacementRung{NodeID: names[i], Own: id == OwnRung, Name: names[i]}
		if r.Own {
			r.Name = "own node (no exit)"
			v.OwnListed = true
		}
		if st, ok := states[id]; ok {
			r.State, r.Detail = st.state, st.detail
		}
		if !v.Inherited {
			r.Up, r.Down = swapped(names, i, i-1), swapped(names, i, i+1)
		}
		v.Rungs = append(v.Rungs, r)
	}
	v.NoNet = down && !v.OwnListed
	for _, n := range v.Nodes {
		if n.Egress && !slices.Contains(names, n.Name) {
			v.Spare = append(v.Spare, n)
		}
	}
	return nil
}

func mapNames(names []string) []string {
	out := slices.Clone(names)
	for i, n := range out {
		if n == OwnRung {
			out[i] = "own node"
		}
	}
	return out
}

func swapped(ids []string, i, j int) []string {
	if j < 0 || j >= len(ids) {
		return nil
	}
	out := slices.Clone(ids)
	out[i], out[j] = out[j], out[i]
	return out
}

type rungState struct{ state, detail string }

// rungStates is the live state of the rungs an env or tile uses, from the
// ladder on the env's node: the one in use, the others standby, or all down.
// Org and stack scopes cover many envs and show none. Unknown (no worker
// connection, no ladder running) is an empty map.
func (o *Orchestrator) rungStates(ctx context.Context, kind, id string, ids []string) (map[string]rungState, string, bool) {
	envID := id
	if kind == ScopeTile {
		t, err := o.store.Tiles.Get(ctx, id)
		if err != nil {
			return nil, "", false
		}
		envID = t.EnvironmentID
	} else if kind != ScopeEnv {
		return nil, "", false
	}
	e, err := o.store.Environments.Get(ctx, envID)
	if err != nil || e.NodeID == "" || e.Subnet == "" {
		return nil, "", false
	}
	if o.mesh == nil {
		return nil, "", false
	}
	// The mesh's own lookup: a worker's client, or the controller's node in
	// process, so an env on the controller shows its exit state too.
	c, ok := o.mesh.nodes(e.NodeID)
	if !ok {
		return nil, "", false
	}
	info, err := c.MeshInfo(ctx)
	if err != nil {
		return nil, "", false
	}
	for _, l := range info.Ladders {
		if !slices.Contains(l.Sources, e.Subnet) {
			continue
		}
		st, out := l.State, map[string]rungState{}
		since := time.Since(st.Since).Round(time.Second)
		name := o.nodeNamer(ctx)
		for _, rid := range ids {
			real := e.NodeID
			if rid != OwnRung {
				real, _ = placementNode(ctx, o.store.Placements, rid)
			}
			if real != "" {
				st.Reason = strings.ReplaceAll(st.Reason, real, name(real)) // the ladder names nodes by id
			}
			switch {
			case st.Down:
				out[rid] = rungState{RungDown, fmt.Sprintf("no answer for %d s", int(since.Seconds()))}
			case st.NodeID == real:
				out[rid] = rungState{RungInUse, ""}
			default:
				out[rid] = rungState{RungStandby, ""}
			}
		}
		return out, st.Reason, st.Down
	}
	return nil, "", false
}

// ladderNames is the ladder in effect at a scope as placement names (OwnRung
// stays): its own, else the nearest above.
func (o *Orchestrator) ladderNames(ctx context.Context, kind, id string) ([]string, error) {
	ch, _, err := o.chain(ctx, kind, id)
	if err != nil {
		return nil, err
	}
	ls, err := o.rawLadders(ctx, ch)
	if err != nil {
		return nil, err
	}
	for _, l := range ls {
		if len(l) > 0 {
			names := make([]string, len(l))
			for i, t := range l {
				names[i] = t
				if t != OwnRung {
					names[i] = o.placementName(ctx, t)
				}
			}
			return names, nil
		}
	}
	return nil, nil
}

// scopeTier is a tier row as a pin scope: the tier whose slug envs carry.
const scopeTier = "tier"

// envLike is what the resolver needs of an env, a real one or a would-be one
// (a stack file env that is not made yet).
type envLike struct {
	ID, StackID, Slug, Type   string
	BaseEnvID, PinPlacementID *string
}

func envLikeOf(e store.Environment) envLike {
	return envLike{e.ID, e.StackID, e.Slug, e.Type, e.BaseEnvID, e.PinPlacementID}
}

// scopeChange is a pin or a rename that is not stored yet: what the resolver
// answers "after" with. Kind is org, stack, env or tier. Pin is the new pin
// (nil clears it) and only counts with SetPin; Rename is a new slug (env,
// tier).
type scopeChange struct {
	Kind, ID string
	Pin      *string
	SetPin   bool
	Rename   string
	// Delete drops the tier (Kind tier): its pin no longer covers its envs.
	Delete bool
	// NewTier is a tier the change would create (a plan only): it joins the
	// snapshot, so a pin on it shows the moves it would cause.
	NewTier *store.Tier
	// After is a change that has gone in before this one (a tier's rename, then
	// its pin, in one org file): the moves counted are those from its end state.
	After *scopeChange
}

// envMove is an env whose resolved placement changes, from Old to New.
type envMove struct {
	Env      store.Environment
	Path     string
	Old, New store.Placement
}

// placeSnap is one org's pins, read once: the resolver and the bulk
// calculation both run on it.
type placeSnap struct {
	org    store.Org
	stacks []store.Stack
	tiers  []store.Tier
	def    store.Placement
	envs   map[string]store.Environment // static envs by stack id + "/" + slug; set by pinDelta
	places map[string]store.Placement
}

func pinID(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func (s *placeSnap) at(kind, id string, ch *scopeChange) bool {
	return ch != nil && ch.Kind == kind && ch.ID == id && id != ""
}

// pick is the placement id an env resolves to under ch (nil = as stored):
// env pin, stack pin, tier pin by slug, org pin, default. A PR env is not
// handled here: it copies its base env (resolvePlacement).
func (s *placeSnap) pick(e envLike, ch *scopeChange) string {
	slug, pin := e.Slug, e.PinPlacementID
	if s.at(ScopeEnv, e.ID, ch) {
		if ch.Rename != "" {
			slug = ch.Rename
		}
		if ch.SetPin {
			pin = ch.Pin
		}
	}
	if id := pinID(pin); id != "" {
		return id
	}
	for _, st := range s.stacks {
		if st.ID != e.StackID {
			continue
		}
		pin = st.PlacementID
		if s.at(ScopeStack, st.ID, ch) && ch.SetPin {
			pin = ch.Pin
		}
		if id := pinID(pin); id != "" {
			return id
		}
	}
	for _, t := range s.tiers {
		ts, pin := t.Slug, t.PlacementID
		if s.at(scopeTier, t.ID, ch) {
			if ch.Delete {
				continue
			}
			if ch.Rename != "" {
				ts = ch.Rename
			}
			if ch.SetPin {
				pin = ch.Pin
			}
		}
		if id := pinID(pin); ts == slug && id != "" {
			return id
		}
	}
	pin = s.org.PlacementID
	if s.at(ScopeOrg, s.org.ID, ch) && ch.SetPin {
		pin = ch.Pin
	}
	if id := pinID(pin); id != "" {
		return id
	}
	return s.def.ID
}

// loadSnap reads the org's tiers and the default placement; stacks are the
// ones the caller resolves envs of.
func (o *Orchestrator) loadSnap(ctx context.Context, og store.Org, stacks []store.Stack) (*placeSnap, error) {
	ts, err := o.tiers.List(ctx, og.ID)
	if err != nil {
		return nil, err
	}
	def, err := o.store.Placements.GetByName(ctx, DefaultPlacement)
	if err != nil {
		return nil, err
	}
	return &placeSnap{org: og, stacks: stacks, tiers: ts, def: def, places: map[string]store.Placement{def.ID: def}}, nil
}

func (o *Orchestrator) snapPlace(ctx context.Context, s *placeSnap, id string) (store.Placement, error) {
	if p, ok := s.places[id]; ok {
		return p, nil
	}
	p, err := o.store.Placements.Get(ctx, id)
	if err == nil {
		s.places[id] = p
	}
	return p, err
}

// resolvePlacement is the placement an env belongs to: a PR env copies its
// base env (found by type, never by slug); any other takes its own pin, else
// its stack's, its tier's (by slug), its org's, else default.
func (o *Orchestrator) resolvePlacement(ctx context.Context, e envLike) (store.Placement, error) {
	return o.resolveWith(ctx, e, nil)
}

func (o *Orchestrator) resolveWith(ctx context.Context, e envLike, ch *scopeChange) (store.Placement, error) {
	if e.Type == environment.Ephemeral && e.BaseEnvID != nil {
		b, err := o.store.Environments.Get(ctx, *e.BaseEnvID)
		if err == nil && b.PlacementID != "" {
			return o.store.Placements.Get(ctx, b.PlacementID)
		} else if err != nil && !errors.Is(err, errs.ErrNotFound) {
			return store.Placement{}, err
		}
	}
	st, err := o.store.Stacks.Get(ctx, e.StackID)
	if err != nil {
		return store.Placement{}, err
	}
	og, err := o.store.Orgs.Get(ctx, st.OrgID)
	if err != nil {
		return store.Placement{}, err
	}
	s, err := o.loadSnap(ctx, og, []store.Stack{st})
	if err != nil {
		return store.Placement{}, err
	}
	return o.snapPlace(ctx, s, s.pick(e, ch))
}

// pinDelta is the one bulk calculation: every env of the org whose resolved
// placement differs between now and after ch, with both. PR envs never
// appear (they copy their base); except are env slugs left where they are.
func (o *Orchestrator) pinDelta(ctx context.Context, og store.Org, ch scopeChange, except []string) ([]envMove, *placeSnap, error) {
	sts, err := o.store.Stacks.ListByOrg(ctx, og.ID)
	if err != nil {
		return nil, nil, err
	}
	s, err := o.loadSnap(ctx, og, sts)
	if err != nil {
		return nil, nil, err
	}
	if ch.NewTier != nil {
		s.tiers = append(s.tiers, *ch.NewTier)
	}
	s.envs = map[string]store.Environment{}
	var out []envMove
	for _, st := range sts {
		es, err := o.store.Environments.ListByStack(ctx, st.ID)
		if err != nil {
			return nil, nil, err
		}
		for _, e := range es {
			if e.Type == environment.Ephemeral {
				continue
			}
			s.envs[st.ID+"/"+e.Slug] = e
			if slices.Contains(except, e.Slug) {
				continue
			}
			was, now := s.pick(envLikeOf(e), ch.After), s.pick(envLikeOf(e), &ch)
			if was == now {
				continue
			}
			m := envMove{Env: e, Path: envPath(st, e)}
			if m.Old, err = o.snapPlace(ctx, s, was); err != nil {
				return nil, nil, err
			}
			if m.New, err = o.snapPlace(ctx, s, now); err != nil {
				return nil, nil, err
			}
			if ch.After != nil { // the env stands where the earlier change leaves it
				m.Env.PlacementID, m.Env.NodeID = m.Old.ID, m.Old.NodeID
			}
			out = append(out, m)
		}
	}
	return out, s, nil
}

// SetPin places an empty environment directly. An occupied environment
// changing nodes requires a reviewed move. Clearing a pin restores inheritance.
func (o *Orchestrator) SetPin(ctx context.Context, by *Principal, kind, id, name string) error {
	_, err := o.PinScope(ctx, by, kind, id, name, "")
	return err
}

// PinScope is SetPin that, when confirm is the scope's slug (the org's,
// stack's or env's), moves the envs the pin takes to another node instead of
// refusing. Every move's checks must pass; the moves are queued jobs, one
// per env. An env whose placement stays on its node only changes placement;
// a placement with no node moves nothing (D6).
// except are env slugs left where they are: a stack file pins them itself.
func (o *Orchestrator) PinScope(ctx context.Context, by *Principal, kind, id, name, confirm string, except ...string) ([]Job, error) {
	if kind != ScopeOrg && kind != ScopeStack && kind != ScopeEnv {
		return nil, errs.Invalidf("scope", "only an org, a stack or an env is pinned")
	}
	_, og, err := o.chain(ctx, kind, id)
	if err != nil {
		return nil, err
	}
	var p store.Placement
	if name != "" {
		if p, err = o.offers(ctx, by, og.ID, name); err != nil {
			return nil, err
		}
	}
	if kind == ScopeEnv {
		return o.pinEnv(ctx, by, id, p, name == "", confirm)
	}
	return o.pinScope(ctx, by, og, kind, id, p, name, confirm, except)
}

// SetTierPin pins the org's tier to a placement by name ("" clears it): its
// envs follow, as PinScope does. The caller holds tier.write (middleware).
// Moves that ask are refused with *ConfirmNeeded until confirm is its code.
func (o *Orchestrator) SetTierPin(ctx context.Context, by *Principal, orgID, slug, name, confirm string) ([]Job, error) {
	if by == nil {
		return nil, errs.Refusedf("an org owner pins a tier")
	}
	t, err := o.tiers.GetBySlug(ctx, orgID, slug)
	if err != nil {
		return nil, err
	}
	_, jobs, err := o.setTierDefaults(ctx, by, orgID, slug, t.TileIngress, name, confirm)
	return jobs, err
}

// pinScope sets or clears the pin of an org, stack or tier (name "" clears).
func (o *Orchestrator) pinScope(ctx context.Context, by *Principal, og store.Org, kind, id string, p store.Placement, name, confirm string, except []string) ([]Job, error) {
	ch := scopeChange{Kind: kind, ID: id, SetPin: true}
	if name != "" {
		ch.Pin = &p.ID
	}
	pp, err := o.planChange(ctx, og, ch, except, confirm == o.scopeSlug(ctx, kind, id))
	pp.pinName = name
	token := o.markPinReview(pp.plans, by, kind, id, name)
	if err != nil {
		return nil, err
	}
	ctx, err = acceptPinReview(ctx, pp.plans, by, token)
	if err != nil {
		return nil, err
	}
	if len(pp.moves) == 0 {
		resumed, err := o.retryReviewedPin(ctx, by, pp)
		if err != nil || len(resumed) > 0 {
			return resumed, err
		}
	}
	pm, err := o.prepareReviewedPinBatch(ctx, pp)
	if err != nil {
		return nil, err
	}
	err = o.writeFirstPlacementMoves(ctx, pp.first, func(tx store.Tx) error {
		if err := o.recordReviewedPinBatch(ctx, tx, pm, pp); err != nil {
			return err
		}
		pin := ch.Pin
		switch kind {
		case ScopeOrg:
			og.PlacementID = pin
			if err := tx.Orgs.Update(ctx, og); err != nil {
				return err
			}
		case ScopeStack:
			st, err := tx.Stacks.Get(ctx, id)
			if err != nil {
				return err
			}
			st.PlacementID = pin
			if err := tx.Stacks.Update(ctx, st); err != nil {
				return err
			}
		default:
			t, err := tx.Tiers.Get(ctx, id)
			if err != nil {
				return err
			}
			t.PlacementID = pin
			if err := tx.Tiers.Update(ctx, t); err != nil {
				return err
			}
		}
		return o.auditPlacement(ctx, tx, by, "placement.pin", kind, id, "placement "+name)
	})
	if err != nil {
		return nil, err
	}
	pp.parentID = pm.ID
	jobs, err := o.runMoves(ctx, by, pp)
	if err != nil {
		return jobs, err
	}
	if err := o.followPin(ctx, pp); err != nil {
		return jobs, err
	}
	o.kickMesh()
	return jobs, nil
}

// scopeSlug is the word that confirms a pin moving envs: the org's, stack's,
// env's or tier's slug.
func (o *Orchestrator) scopeSlug(ctx context.Context, kind, id string) string {
	switch kind {
	case ScopeOrg:
		if og, err := o.store.Orgs.Get(ctx, id); err == nil {
			return og.Slug
		}
	case ScopeStack:
		if st, err := o.store.Stacks.Get(ctx, id); err == nil {
			return st.Slug
		}
	case ScopeEnv:
		if e, err := o.store.Environments.Get(ctx, id); err == nil {
			return e.Slug
		}
	case scopeTier:
		if t, err := o.tiers.Get(ctx, id); err == nil {
			return t.Slug
		}
	}
	return ""
}

// PlanPin is the moves pinning an org or stack to placement ("" = clearing
// the pin) would cause, one plan per env that changes node; none when nothing
// moves. A pin the envs do not fit is refused here, before any plan.
func (o *Orchestrator) PlanPin(ctx context.Context, by *Principal, kind, id, name string) ([]PlacementMovePlan, error) {
	if kind != ScopeOrg && kind != ScopeStack {
		return nil, errs.Invalidf("scope", "only an org or a stack pin moves several envs")
	}
	_, og, err := o.chain(ctx, kind, id)
	if err != nil {
		return nil, err
	}
	return o.planPinOf(ctx, by, og, scopeChange{Kind: kind, ID: id, SetPin: true}, name)
}

// planNewTierPin is PlanTierPin for a tier the org file creates: no row yet,
// so the tier joins the snapshot for the plan.
func (o *Orchestrator) planNewTierPin(ctx context.Context, orgID, slug, name string) ([]PlacementMovePlan, error) {
	og, err := o.store.Orgs.Get(ctx, orgID)
	if err != nil {
		return nil, err
	}
	t := store.Tier{ID: "new-tier-" + slug, OrgID: orgID, Slug: slug}
	return o.planPinOf(ctx, nil, og, scopeChange{Kind: scopeTier, ID: t.ID, SetPin: true, NewTier: &t}, name)
}

// PlanTierPin is PlanPin for a tier.
func (o *Orchestrator) PlanTierPin(ctx context.Context, by *Principal, orgID, slug, name string) ([]PlacementMovePlan, error) {
	t, err := o.tiers.GetBySlug(ctx, orgID, slug)
	if err != nil {
		return nil, err
	}
	og, err := o.store.Orgs.Get(ctx, orgID)
	if err != nil {
		return nil, err
	}
	return o.planPinOf(ctx, by, og, scopeChange{Kind: scopeTier, ID: t.ID, SetPin: true}, name)
}

func (o *Orchestrator) planPinOf(ctx context.Context, by *Principal, og store.Org, ch scopeChange, name string) ([]PlacementMovePlan, error) {
	if name != "" {
		p, err := o.offers(ctx, by, og.ID, name)
		if err != nil {
			return nil, err
		}
		ch.Pin = &p.ID
	}
	moves, s, err := o.pinDelta(ctx, og, ch, nil)
	if err != nil {
		return nil, err
	}
	if err := o.pinFits(ctx, s, ch, moves, nil); err != nil {
		return nil, err
	}
	_, plans, first, err := o.pinPlans(ctx, moves)
	if err != nil {
		return nil, err
	}
	o.markPinReview(plans, by, ch.Kind, ch.ID, name)
	for _, move := range first {
		plans = append(plans, PlacementMovePlan{
			Placement: move.New.Name, From: move.Old.Name, To: move.New.Name, OK: true,
			Envs: []MoveEnvLine{{Path: move.Path, Downtime: "none"}},
		})
	}
	return plans, nil
}

// pinChange is a bulk change worked out: what moves and what the moves look
// like.
type pinChange struct {
	parentID string
	pinName  string
	scope    string
	moves    []envMove
	moving   []envMove // the ones that change node
	plans    []PlacementMovePlan
	first    []envMove
}

// planChange computes ch's delta, refuses what does not fit or cannot move,
// and asks for confirmation (confirmed = the caller typed the scope's slug)
// when a move would touch running things. Nothing is written.
func (o *Orchestrator) planChange(ctx context.Context, og store.Org, ch scopeChange, except []string, confirmed bool) (pinChange, error) {
	pp := pinChange{scope: ch.Kind + ":" + ch.ID}
	moves, s, err := o.pinDelta(ctx, og, ch, except)
	if err != nil {
		return pp, err
	}
	if err := o.pinFits(ctx, s, ch, moves, except); err != nil {
		return pp, err
	}
	pp.moves = moves
	pp.moving, pp.plans, pp.first, err = o.pinPlans(ctx, moves)
	if err != nil {
		return pp, err
	}
	if len(pp.plans) > 0 {
		if !ch.SetPin && slices.ContainsFunc(pp.plans, func(p PlacementMovePlan) bool { return p.backup != nil }) {
			return pp, errs.Conflictf("Change placement before renaming or deleting this scope. The environment move must verify the reviewed configuration.")
		}
		if !confirmed && pmAsks(pp.plans) {
			return pp, &MoveNeeded{Plans: pp.plans}
		}
		for _, pl := range pp.plans {
			if !pl.OK {
				return pp, errs.Conflictf("%s cannot move: %s", pl.Placement, pmFailedChecks(pl.Checks))
			}
		}
	}
	if approved, ok := ctx.Value(configMovesKey{}).(configMoves); ok {
		if err := checkConfigPinMoves(approved, pp.plans); err != nil {
			return pp, err
		}
	}
	return pp, nil
}

// runMoves queues the moves a planChange found, one job per env.
func (o *Orchestrator) runMoves(ctx context.Context, by *Principal, pp pinChange) ([]Job, error) {
	var jobs []Job
	if pp.parentID != "" {
		j, err := o.dispatchReviewedRepoint(ctx, pp.parentID, false)
		if err != nil {
			return jobs, err
		}
		jobs = append(jobs, j)
	}
	for i, m := range pp.moving {
		if pp.plans[i].backup != nil {
			continue
		}
		e, err := o.store.Environments.Get(ctx, m.Env.ID) // a rename may have changed the slug
		if err != nil {
			return jobs, err
		}
		j, err := o.MoveEnvToPlacement(ctx, by, e.ID, m.New.Name, e.Slug)
		if err != nil {
			return jobs, err
		}
		jobs = append(jobs, j)
	}
	return jobs, nil
}

// pinPlans is the envs of a bulk change that go to another node, with each
// one's plan; an env waiting for a node (D6) takes the new placement's and
// deploys. Envs already on it or on its node do not move; nor does anything
// when the new placement has no node.
func (o *Orchestrator) pinPlans(ctx context.Context, moves []envMove) ([]envMove, []PlacementMovePlan, []envMove, error) {
	var moving, empty []envMove
	var plans []PlacementMovePlan
	for _, m := range moves {
		if m.New.NodeID == "" || m.Env.PlacementID == m.New.ID || m.Env.NodeID == m.New.NodeID {
			continue
		}
		if o.firstPlacementEmpty(ctx, m.Env) {
			empty = append(empty, m)
			continue
		}
		pl, err := o.PlanEnvPin(ctx, m.Env.ID, m.New.Name)
		if err != nil {
			return nil, nil, nil, err
		}
		moving, plans = append(moving, m), append(plans, pl)
	}
	return moving, plans, empty, nil
}

// pinFits refuses a change whose new placements cannot hold the envs they
// take over: the moved ones, and the envs the stack files declare that do
// not exist yet. A pin being set is checked against its node even when no
// env needs anything.
func (o *Orchestrator) pinFits(ctx context.Context, s *placeSnap, ch scopeChange, moves []envMove, except []string) error {
	need := map[string]Needs{}
	if ch.SetPin && ch.Pin != nil {
		need[*ch.Pin] = Needs{}
	}
	for _, m := range moves {
		en, err := o.envNeeds(ctx, m.Env.ID)
		if err != nil {
			return err
		}
		n := need[m.New.ID]
		n.Storage = n.Storage || en.Storage
		need[m.New.ID] = n
	}
	for _, st := range s.stacks {
		if ch.Kind == ScopeStack && ch.ID != st.ID || len(moves) == 0 && !ch.SetPin { // a rename that moves nothing reads no stack file
			continue
		}
		fn, err := o.stackFileNeeds(ctx, s.org, st)
		if err != nil {
			return err
		}
		for slug, fnd := range fn {
			if slices.Contains(except, slug) {
				continue
			}
			el := envLike{StackID: st.ID, Slug: slug, Type: environment.Static}
			if e, ok := s.envs[st.ID+"/"+slug]; ok {
				el = envLikeOf(e)
			}
			was, now := s.pick(el, nil), s.pick(el, &ch)
			if was == now {
				continue
			}
			n := need[now]
			n.Storage = n.Storage || fnd.Storage
			need[now] = n
		}
	}
	for _, id := range slices.Sorted(maps.Keys(need)) {
		p, err := o.snapPlace(ctx, s, id)
		if err != nil {
			return err
		}
		if why, err := o.unfit(ctx, p, need[id]); err != nil {
			return err
		} else if why != "" {
			return errs.Invalidf("placement", "%s does not fit the envs here: %s", p.Name, why)
		}
	}
	return nil
}

// followPin re-homes the envs of a change whose new placement is on their
// own node. Moving to another node is not done here.
func (o *Orchestrator) followPin(ctx context.Context, pp pinChange) error {
	for _, m := range pp.moves {
		if m.New.ID != m.Env.PlacementID && m.New.NodeID == m.Env.NodeID {
			if err := o.store.Environments.SetPlacement(ctx, m.Env.ID, m.New.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

// setEnvPin records or clears the env's explicit pin, from a fresh read.
func (o *Orchestrator) setEnvPin(ctx context.Context, tx store.Tx, envID string, pin *string) error {
	e, err := tx.Environments.Get(ctx, envID)
	if err != nil {
		return err
	}
	e.PinPlacementID = pin
	return tx.Environments.Update(ctx, e)
}

// pinEnv is PinScope on an env. inherit clears its pin: it falls back to
// what its stack, tier, org or the default gives. The pin is recorded (or
// cleared) whether or not the env has to move. A pin onto another node is
// refused with *MoveNeeded unless confirm is the env's slug or nothing in it
// runs or holds data; then the env moves.
func (o *Orchestrator) pinEnv(ctx context.Context, by *Principal, envID string, p store.Placement, inherit bool, confirm string) ([]Job, error) {
	e, err := o.store.Environments.Get(ctx, envID)
	if err != nil {
		return nil, err
	}
	token, _ := ctx.Value(pinMoveReviewKey{}).(string)
	if token != "" && (inherit || e.NodeID == p.NodeID || o.firstPlacementEmpty(ctx, e)) {
		return nil, errs.Conflictf("The reviewed move changed. Review the pin again.")
	}
	var pin *string
	if inherit {
		if p, err = o.resolveWith(ctx, envLikeOf(e), &scopeChange{Kind: ScopeEnv, ID: e.ID, SetPin: true}); err != nil {
			return nil, err
		}
	} else {
		pin = &p.ID
	}
	record := func(tx store.Tx) error {
		if err := o.setEnvPin(ctx, tx, envID, pin); err != nil {
			return err
		}
		if e.PlacementID != p.ID && e.NodeID == p.NodeID {
			if err := tx.Environments.SetPlacement(ctx, envID, p.ID); err != nil {
				return err
			}
		}
		return o.auditPlacement(ctx, tx, by, "placement.pin", ScopeEnv, envID, "placement "+p.Name)
	}
	if e.PlacementID == p.ID {
		return nil, o.store.Tx(ctx, record)
	}
	need, err := o.envNeeds(ctx, envID)
	if err != nil {
		return nil, err
	}
	st, err := o.store.Stacks.Get(ctx, e.StackID)
	if err != nil {
		return nil, err
	}
	og, err := o.store.Orgs.Get(ctx, st.OrgID)
	if err != nil {
		return nil, err
	}
	fn, err := o.stackFileNeeds(ctx, og, st)
	if err != nil {
		return nil, err
	}
	need.Storage = need.Storage || fn[e.Slug].Storage
	if why, err := o.unfit(ctx, p, need); err != nil {
		return nil, err
	} else if why != "" {
		return nil, errs.Invalidf("placement", "%s does not fit this env: %s", p.Name, why)
	}
	var empty []store.Environment
	switch {
	case e.NodeID == p.NodeID: // same node, or both waiting: only the belonging changes
	case p.NodeID == "":
		return nil, errs.Conflictf("%s has no node yet; %s would have nowhere to run.", p.Name, e.Slug)
	case o.firstPlacementEmpty(ctx, e):
		empty = append(empty, e)
	default:
		if e.NodeID != "" {
			forgotten, err := o.pmForgotten(ctx, e.NodeID)
			if err != nil {
				return nil, err
			}
			if !forgotten {
				if inherit {
					return nil, errs.Conflictf("Choose an explicit placement to review this backup move.")
				}
				if token != "" && confirm == e.Slug {
					j, err := o.StartBackupEnvMove(ctx, by, BackupEnvMoveReview{EnvID: e.ID, Placement: p.Name, KeepDNS: keepsDNS(ctx), Review: token, Pin: true})
					if err != nil {
						return nil, err
					}
					return []Job{j}, nil
				}
				return nil, &BackupEnvMoveNeeded{Placement: p.Name}
			}
		}
		plan, err := o.PlanEnvPin(ctx, envID, p.Name)
		if err != nil {
			return nil, err
		}
		if confirm != e.Slug && pmAsks([]PlacementMovePlan{plan}) {
			return nil, &MoveNeeded{Plans: []PlacementMovePlan{plan}}
		}
		j, err := o.MoveEnvToPlacement(ctx, by, envID, p.Name, e.Slug)
		if err != nil {
			return nil, err
		}
		if err := o.store.Tx(ctx, func(tx store.Tx) error { return o.setEnvPin(ctx, tx, envID, pin) }); err != nil {
			return []Job{j}, err
		}
		return []Job{j}, nil
	}
	if err := o.writeFirstPlacements(ctx, empty, p, record); err != nil {
		return nil, err
	}
	o.kickMesh()
	return nil, nil
}

// IngressHostsMove is PickIngress's refusal when the pick sends hosts to
// another proxy: their DNS must point there or they stop answering.
type IngressHostsMove struct {
	Hosts []string // the hand-managed ones
	To    string   // the placement, or "the default ingress"
	DNS   DNSMove
}

func (e *IngressHostsMove) Error() string {
	return fmt.Sprintf("%s will be served by %s; point their DNS there first", strings.Join(e.Hosts, ", "), e.To)
}

// SetIngress picks the placement whose node's Caddy serves a scope's public
// routes ("" = inherit). The placement must be open to the org and, once it
// has a node, that node must be tagged ingress.
func (o *Orchestrator) SetIngress(ctx context.Context, by *Principal, kind, id, name string) error {
	return o.PickIngress(ctx, by, kind, id, name, true)
}

// PickIngress is SetIngress that, unless confirm, refuses with
// *IngressHostsMove when the scope's hosts would move to another proxy.
func (o *Orchestrator) PickIngress(ctx context.Context, by *Principal, kind, id, name string, confirm bool) error {
	_, og, err := o.chain(ctx, kind, id)
	if err != nil {
		return err
	}
	var pick string
	if name != "" {
		p, err := o.offers(ctx, by, og.ID, name)
		if err != nil {
			return err
		}
		if why, err := o.unfit(ctx, p, Needs{Ingress: true}); err != nil {
			return err
		} else if why != "" {
			return errs.Invalidf("placement", "%s cannot be an ingress: %s", p.Name, why)
		}
		pick = p.ID
	}
	if !confirm {
		dns, err := o.ingressMoveDNS(ctx, kind, id, pick)
		if err != nil {
			return err
		}
		if !dns.Empty() {
			to := name
			if to == "" {
				to = "the inherited ingress"
			}
			return &IngressHostsMove{Hosts: dns.HandHosts(), To: to, DNS: dns}
		}
	} else if keepsDNS(ctx) {
		dns, err := o.ingressMoveDNS(ctx, kind, id, pick)
		if err != nil {
			return err
		}
		if err := o.keepManaged(ctx, dns); err != nil {
			return err
		}
	}
	err = o.store.Tx(ctx, func(tx store.Tx) error {
		if err := tx.IngressPicks.Set(ctx, kind, id, pick); err != nil {
			return err
		}
		return o.auditPlacement(ctx, tx, by, "placement.ingress", kind, id, "placement "+name)
	})
	if err != nil {
		return err
	}
	// the routes move to the picked node's proxy now, not at the next sync
	return o.sync.Sync(ctx)
}

// SetExits replaces a scope's exit ladder: placement names top to bottom,
// OwnRung for the own node's uplink. None = inherit. Each placement must be
// open to the org and, once it has a node, that node must be tagged egress.
func (o *Orchestrator) SetExits(ctx context.Context, by *Principal, kind, id string, names []string) error {
	_, og, err := o.chain(ctx, kind, id)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	ids := make([]string, 0, len(names))
	for _, n := range names {
		if seen[n] {
			return errs.Invalidf("exits", "an exit is listed twice")
		}
		seen[n] = true
		if n == OwnRung {
			ids = append(ids, OwnRung)
			continue
		}
		p, err := o.offers(ctx, by, og.ID, n)
		if err != nil {
			return err
		}
		if why, err := o.unfit(ctx, p, Needs{Egress: true}); err != nil {
			return err
		} else if why != "" {
			return errs.Invalidf("exits", "%s cannot be an exit: %s", p.Name, why)
		}
		ids = append(ids, p.ID)
	}
	if kind == ScopeTile { // the mesh and the start gate never read a tile's ladder: only what is stored may stay or go
		cur, err := o.store.ExitLadders.List(ctx, kind, id)
		if err != nil {
			return err
		}
		for _, want := range ids {
			if !slices.ContainsFunc(cur, func(r store.ExitRung) bool { return r.TargetID == want }) {
				return errs.Invalidf("exits", "An app cannot have its own exit yet. Set the exit on its environment.")
			}
		}
	}
	err = o.store.Tx(ctx, func(tx store.Tx) error {
		if err := tx.ExitLadders.Set(ctx, kind, id, ids); err != nil {
			return err
		}
		return o.auditPlacement(ctx, tx, by, "placement.exits", kind, id, strings.Join(names, ","))
	})
	if err == nil {
		o.kickMesh()
	}
	return err
}

// ExitsAdd appends a rung; ExitsRemove drops one. Both read the ladder in
// effect at the scope itself (an inherited ladder is copied first).
func (o *Orchestrator) ExitsAdd(ctx context.Context, by *Principal, kind, id, name string) error {
	cur, err := o.ladderNames(ctx, kind, id)
	if err != nil {
		return err
	}
	return o.SetExits(ctx, by, kind, id, append(cur, name))
}

func (o *Orchestrator) ExitsRemove(ctx context.Context, by *Principal, kind, id, name string) error {
	cur, err := o.ladderNames(ctx, kind, id)
	if err != nil {
		return err
	}
	return o.SetExits(ctx, by, kind, id, slices.DeleteFunc(cur, func(n string) bool { return n == name }))
}

// ResolveExits is the ladder a tile uses (tile, env, stack, org, its node), for
// callers that wire it (the mesh builds its own from env, stack and org).
func (o *Orchestrator) ResolveExits(ctx context.Context, tileID string) (exits.Resolution, error) {
	ch, _, err := o.chain(ctx, ScopeTile, tileID)
	if err != nil {
		return exits.Resolution{}, err
	}
	ls, err := o.ladders(ctx, ch)
	if err != nil {
		return exits.Resolution{}, err
	}
	e, err := o.store.Environments.Get(ctx, ch[1].id)
	if err != nil {
		return exits.Resolution{}, err
	}
	n, err := o.store.Nodes.Get(ctx, e.NodeID)
	if err != nil {
		return exits.Resolution{}, err
	}
	res, _, err := resolveExits(ctx, o.store, exits.Levels{Tile: ls[0], Env: ls[1], Stack: ls[2], Org: ls[3]}, n)
	return res, err
}

// ingressOver is a scope's ingress pick as it would be.
// envNode, when set, stands in for the env's own node (an env move's target).
type ingressOver struct{ kind, id, pick, envNode, repoint string }

// ingressMoveDNS are the hosts of the scope's tiles whose ingress node
// changes when the scope's pick becomes pick.
func (o *Orchestrator) ingressMoveDNS(ctx context.Context, kind, id, pick string) (DNSMove, error) {
	var tileIDs []string
	switch kind {
	case ScopeTile:
		tileIDs = []string{id}
	default:
		var envs []store.Environment
		if kind == ScopeEnv {
			e, err := o.store.Environments.Get(ctx, id)
			if err != nil {
				return DNSMove{}, err
			}
			envs = []store.Environment{e}
		} else {
			sts := []store.Stack{{ID: id}}
			if kind == ScopeOrg {
				var err error
				if sts, err = o.store.Stacks.ListByOrg(ctx, id); err != nil {
					return DNSMove{}, err
				}
			}
			for _, st := range sts {
				es, err := o.store.Environments.ListByStack(ctx, st.ID)
				if err != nil {
					return DNSMove{}, err
				}
				envs = append(envs, es...)
			}
		}
		for _, e := range envs {
			ts, err := o.store.Tiles.ListByEnv(ctx, e.ID)
			if err != nil {
				return DNSMove{}, err
			}
			for _, t := range ts {
				tileIDs = append(tileIDs, t.ID)
			}
		}
	}
	to := map[string]string{}
	for _, tid := range tileIDs {
		after, err := o.ingressWith(ctx, tid, &ingressOver{kind: kind, id: id, pick: pick})
		if err != nil {
			return DNSMove{}, err
		}
		to[tid] = after
	}
	return o.DNSForMove(ctx, to)
}

// ingressPick is the scope's own ingress pick as a placement id ("" = inherit).
func (o *Orchestrator) ingressPick(ctx context.Context, kind, id string) (string, error) {
	return o.store.IngressPicks.Get(ctx, kind, id)
}

// IngressFor is the ingress node id in effect for a tile (D10): the node of
// the nearest picked placement; else the env's own node when it is tagged
// ingress; else "" = the default ingress node.
func (o *Orchestrator) IngressFor(ctx context.Context, tileID string) (string, error) {
	return o.ingressWith(ctx, tileID, nil)
}

// ingressWith is IngressFor with over, when set, standing in for the
// stored pick of its scope (what a pick would change).
func (o *Orchestrator) ingressWith(ctx context.Context, tileID string, over *ingressOver) (string, error) {
	ch, _, err := o.chain(ctx, ScopeTile, tileID)
	if err != nil {
		return "", err
	}
	for _, s := range ch {
		pick, err := o.ingressPick(ctx, s.kind, s.id)
		if err != nil {
			return "", err
		}
		if over != nil && over.kind == s.kind && over.id == s.id {
			pick = over.pick
		}
		if pick == "" {
			continue
		}
		if over != nil && over.repoint != "" && over.repoint == pick {
			return over.envNode, nil
		}
		if nid, err := placementNode(ctx, o.store.Placements, pick); err != nil {
			return "", err
		} else if nid != "" {
			if _, err := o.store.Nodes.Get(ctx, nid); err == nil {
				return nid, nil
			} else if !errors.Is(err, errs.ErrNotFound) {
				return "", err
			}
		}
	}
	e, err := o.store.Environments.Get(ctx, ch[1].id)
	if err != nil {
		return "", err
	}
	if over != nil && over.envNode != "" {
		e.NodeID = over.envNode
	}
	if n, err := o.store.Nodes.Get(ctx, e.NodeID); err == nil && slices.Contains(node.Tags(n), node.TagIngress) {
		return n.ID, nil
	}
	return "", nil
}
