package promote

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/deploy"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/environment"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// usableEngines are the engines the work's org may make an instance of.
func (f *Flow) usableEngines(ctx context.Context, w *work) ([]string, error) {
	if f.UsableEngines == nil {
		return append(deploy.EngineNames(), deploy.ImportedNames()...), nil
	}
	return f.UsableEngines(ctx, w.st.OrgID)
}

// engineRefusal is why tile name may not run engine, "" when it may. An
// instance that already runs it goes on, shared or not. An unknown engine and
// one not shared with the org read the same, so no name leaks.
func (f *Flow) engineRefusal(ctx context.Context, w *work, name, engine string, old store.Tile, exists bool) (string, error) {
	usable, err := f.usableEngines(ctx, w)
	if err != nil {
		return "", err
	}
	ok := slices.Contains(usable, engine)
	if exists && old.Kind == tile.Operated {
		m, err := f.D.Operated.GetByTile(ctx, old.ID)
		if err != nil && !errors.Is(err, errs.ErrNotFound) {
			return "", err
		}
		ok = ok || m.Engine == engine && deploy.KnownEngine(engine)
	}
	if ok {
		return "", nil
	}
	return fmt.Sprintf("tile %s: engine %q is not supported (%s)", name, engine, strings.Join(usable, " or ")), nil
}

// planRev remembers the revision of engine that tile name was checked
// against; the apply makes the instance at it, not at whatever is current then.
func (w *work) planRev(name, engine string) {
	if w.revs == nil {
		w.revs = map[string]string{}
	}
	w.revs[name] = deploy.RevisionOf(engine)
}

// sliceWant is one slice tile of the desired state and the instance it
// resolves to; moved = new, or aimed somewhere else than before.
type sliceWant struct {
	row    store.Tile
	target string // stack/env/tile
	inst   store.OperatedInstance
	moved  bool
}

// checkSlots blocks a plan whose new slices do not fit their instance, all of
// them counted together. A removed slice gives its slot back only when the
// apply drops its data, which Remove does before the rollout provisions.
func (f *Flow) checkSlots(ctx context.Context, p *Plan, w *work) error {
	skip, dropped := map[string]bool{}, map[string]bool{}
	for _, t := range w.deletes {
		skip[t.ID] = true
		if deref(t.OnRemove) == tile.Drop || w.e.Type == environment.Ephemeral {
			dropped[t.ID] = true
		}
	}
	on := map[string][]sliceWant{}
	for _, s := range w.cuts {
		skip[s.row.ID] = true
		on[s.target] = append(on[s.target], s)
	}
	for _, target := range slices.Sorted(maps.Keys(on)) {
		m, adds, moved := on[target][0].inst, 0, false
		for _, s := range on[target] {
			takes, err := f.D.TakesSlot(ctx, m, s.row)
			if err != nil {
				return err
			}
			if takes {
				adds++
				moved = moved || s.moved
			}
		}
		if !moved { // nothing new: an instance already over is not this plan's
			continue
		}
		err := f.D.SlotRoom(ctx, m, target[strings.LastIndex(target, "/")+1:], skip, dropped, adds)
		if _, full := errs.IsConflict(err); full {
			p.block("%v", err)
		} else if err != nil {
			return err
		}
	}
	return nil
}

// stillUsable looks again right before the apply makes instances: a share can
// stop between the plan and here.
func (f *Flow) stillUsable(ctx context.Context, w *work) error {
	for _, row := range w.creates {
		if row.Kind != tile.Operated {
			continue
		}
		engine := w.re.Tiles[row.Slug].Engine
		why, err := f.engineRefusal(ctx, w, row.Slug, engine, store.Tile{}, false)
		if err != nil {
			return err
		}
		if why != "" {
			return errs.Conflictf("%s", why)
		}
		// an operator removed since the plan reads as "" here, which is only
		// right for a built-in engine
		rev := deploy.RevisionOf(engine)
		if rev != w.revs[row.Slug] || rev == "" && !slices.Contains(deploy.EngineNames(), engine) {
			return errs.Conflictf("%s changed since this was planned. Try again.", engine)
		}
	}
	return nil
}
