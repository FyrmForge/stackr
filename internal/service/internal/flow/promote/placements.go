package promote

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/environment"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/planfile"
)

func (f *File) placing() planfile.Placing {
	return planfile.Placing{Pin: f.Pin, Ingress: f.Ingress, Exits: f.Exits}
}

func (e EnvConf) placing() planfile.Placing {
	return planfile.Placing{Pin: e.Pin, Ingress: e.Ingress, Exits: e.Exits}
}

// PlacementWrite is one pin, ingress or exits change the apply hands to
// PlacementLive.Set. Field is pin, ingress or exits; Scope is stack or env
// and ScopeID its row. Except is the env slugs a stack pin leaves alone: the
// file pins them itself.
type PlacementWrite struct {
	Scope, ScopeID string
	Field          string
	Refs           []string // pin and ingress: one placement; exits: the ladder
	Except         []string
}

// NeedsOwner is the blocker of a plan that changes pin, ingress or exits
// when its approver is no org owner (PlacementLive.MayPlace).
const NeedsOwner = "This changes pin, ingress or exits, so an org owner must promote it."

// placeStep is a PlacementWrite the plan decided on.
type placeStep struct{ PlacementWrite }

// planPlacing plans the stack file's pin, ingress and exits against the
// placements the service gathered: the stack's own keys land with the bottom
// rung (as its defaults do), an env's with that env. Nothing here runs a move;
// apply hands each change to PlacementLive.Set after the rollout.
func (f *Flow) planPlacing(ctx context.Context, p *Plan, w *work, r *Resolved) error {
	re := w.re
	stackKeys, envKeys := r.Placing, re.Placing
	if w.e.Type == environment.Ephemeral { // a PR env is made, not placed, by its base
		envKeys = planfile.Placing{}
	}
	if (stackKeys.IsZero() || !w.bottom) && envKeys.IsZero() {
		return nil
	}
	if f.Placements == nil {
		p.Warnings = append(p.Warnings, "pin, ingress and exits are not read here")
		return nil
	}
	live, err := f.Placements(ctx, w.e.ID)
	if err != nil {
		return err
	}
	w.place = &live
	if w.bottom && !stackKeys.IsZero() {
		var except []string // envs the file pins itself are not moved by the stack's pin
		for _, n := range slices.Sorted(maps.Keys(r.Envs)) {
			if r.Envs[n].Placing.Pin != "" {
				except = append(except, n)
			}
		}
		var need planfile.Needs
		if stackKeys.Pin != "" && live.Needs != nil {
			ns, err := live.Needs(ctx)
			if err != nil {
				return err
			}
			for _, n := range ns {
				need.Storage = need.Storage || n.Storage
			}
		}
		if stackKeys.Pin != "" {
			for n, e := range r.Envs {
				if !slices.Contains(except, n) {
					need.Storage = need.Storage || FileNeeds(e).Storage
				}
			}
		}
		if err := f.planScope(ctx, p, w, "stack", w.st.ID, w.st.Slug, stackKeys, live.Stack, need, except); err != nil {
			return err
		}
	}
	if envKeys.IsZero() {
		return nil
	}
	var need planfile.Needs
	if envKeys.Pin != "" && live.Needs != nil {
		ns, err := live.Needs(ctx)
		if err != nil {
			return err
		}
		need = ns[w.e.Slug]
	}
	if envKeys.Pin != "" {
		need.Storage = need.Storage || FileNeeds(*re).Storage
	}
	return f.planScope(ctx, p, w, "env", w.e.ID, w.e.Slug, envKeys, live.Env, need, nil)
}

// FileNeeds is what an env asks of its node by the file alone: volumes or a
// operated tile need storage before the first deploy writes them down. Pins
// set outside the file (CLI, API, panel, org file) check it too.
func FileNeeds(e ResolvedEnv) planfile.Needs {
	n := planfile.Needs{Storage: len(e.Volumes) > 0}
	for _, t := range e.Tiles {
		n.Storage = n.Storage || t.Type == tile.Operated
	}
	return n
}

func (f *Flow) planScope(
	ctx context.Context,
	p *Plan,
	w *work,
	scope, scopeID, tile string,
	want, have planfile.Placing,
	need planfile.Needs,
	except []string,
) error {
	in := planfile.PlacingIn{Scope: scope, Tile: tile, Want: want, Have: have, Need: need, Facts: w.place.Placements}
	if want.Pin != "" && want.Pin != have.Pin && w.place.Moves != nil {
		var err error
		if in.Moves, err = w.place.Moves(ctx, scope, want.Pin, except); err != nil {
			return err
		}
	}
	cs, blockers, warns := planfile.PlacingPlan(in)
	for _, b := range blockers {
		p.block("%s", b)
	}
	// A promote without a confirm never moves a filled env: the review lists
	// the move and waits for it; an empty env takes the pin by itself.
	for _, c := range cs {
		if c.Kind == "pin" && c.Impact != "" {
			p.planMoves(in.Moves)
		}
	}
	for _, c := range cs {
		if c.Kind != "pin" {
			continue
		}
		if mf, ok := in.Moves[w.st.Slug+"/"+w.e.Slug]; ok && mf.Empty {
			w.rehome = &PlacementWrite{Scope: scope, ScopeID: scopeID, Field: "pin", Refs: []string{c.New}, Except: except}
			p.Rehoming = true
		}
	}
	if len(cs) > 0 && !w.place.MayPlace && !slices.Contains(p.Blockers, NeedsOwner) {
		p.block("%s", NeedsOwner)
	}
	p.Warnings = append(p.Warnings, warns...)
	for _, c := range cs {
		p.add(c)
		st := placeStep{PlacementWrite{Scope: scope, ScopeID: scopeID, Field: c.Kind, Refs: []string{c.New}}}
		switch c.Kind {
		case "exits":
			st.Refs = want.Exits
		case "pin":
			st.Except = except
		}
		w.placing = append(w.placing, st)
	}
	return nil
}

// applyPlacing writes the planned changes, last: a move queues behind the
// rollout that just ran, never alongside it.
func (f *Flow) applyPlacing(ctx context.Context, w *work, log io.Writer) error {
	if len(w.placing) == 0 || w.place == nil || w.place.Set == nil {
		return nil
	}
	for _, s := range w.placing {
		if err := f.refuseFilled(ctx, w, s); err != nil {
			return err
		}
		logf(log, "%s %s %s\n", s.Field, s.Scope, s.Refs)
		if err := w.place.Set(ctx, s.PlacementWrite); err != nil {
			return fmt.Errorf("%s: %w", s.Field, err)
		}
	}
	return nil
}

// placementsOf gathers the facts for env, nil when nothing is wired.
func (f *Flow) placementsOf(ctx context.Context, envID string) (*PlacementLive, error) {
	if f.Placements == nil {
		return nil, nil
	}
	live, err := f.Placements(ctx, envID)
	return &live, err
}

// putPlacing writes a scope's pin, ingress and exits, the ones it holds.
func putPlacing(m *omap, p planfile.Placing) {
	if p.Pin != "" {
		m.put("pin", p.Pin)
	}
	if p.Ingress != "" {
		m.put("ingress", p.Ingress)
	}
	if len(p.Exits) > 0 {
		m.put("exits", p.Exits)
	}
}

// refuseFilled runs right before a promote writes a pin: what the pin would
// move is worked out again, and an env with something on it (it filled up
// since the plan) is never moved here, only by a confirmed move.
func (f *Flow) refuseFilled(ctx context.Context, w *work, s placeStep) error {
	if s.Field != "pin" || w.place.Moves == nil {
		return nil
	}
	moves, err := w.place.Moves(ctx, s.Scope, s.Refs[0], s.Except)
	if err != nil {
		return err
	}
	for _, path := range slices.Sorted(maps.Keys(moves)) {
		if b := moves[path].Busy; b != "" {
			return errs.Conflictf("%s", b)
		}
		if !moves[path].Empty {
			return errs.Conflictf("%s has something on it now, so the pin needs a move. Confirm the move, then promote again.", path)
		}
	}
	return nil
}
