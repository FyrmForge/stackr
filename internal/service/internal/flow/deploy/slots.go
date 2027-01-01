package deploy

// An imported engine has a fixed number of slots. These count them before a
// deploy would run out; the slot table under the instance lock stays the last
// word for races.

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/FyrmForge/stackr/internal/service/errs"
	mflow "github.com/FyrmForge/stackr/internal/service/internal/flow/operated"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/operated"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// TakesSlot says slice tile s would use up a new slot on instance m: it is not
// provisioned on m and m keeps no data for its address.
func (f *Flow) TakesSlot(ctx context.Context, m store.OperatedInstance, s store.Tile) (bool, error) {
	if s.ID != "" {
		p, ok, err := f.Operated.ProvisionOf(ctx, s.ID)
		if err != nil || ok && p.InstanceID == m.ID {
			return false, err
		}
	}
	if m.ID == "" {
		return true, nil
	}
	e, err := f.Envs.Get(ctx, s.EnvironmentID)
	if err != nil {
		return false, err
	}
	st, err := f.Stacks.Get(ctx, s.StackID)
	if err != nil {
		return false, err
	}
	_, kept, err := f.Operated.Kept(ctx, m.ID, operated.Address{OrgID: st.OrgID, Stack: st.Slug, Env: e.Slug, Slice: s.Slug})
	return !kept, err
}

// SlotRoom refuses adds more slices on instance m, called name, when its slots
// do not take them. Held are its slots (live and kept data) and the slices of
// any env that resolve to it and have none yet. skip are slice tiles the caller
// counts in adds or removes; dropped are those whose data, and so slot, goes
// first.
func (f *Flow) SlotRoom(ctx context.Context, m store.OperatedInstance, name string, skip, dropped map[string]bool, adds int) error {
	limit, limited, err := mflow.SlotLimit(m)
	if err != nil || !limited {
		return err
	}
	held, kept := 0, 0
	if m.ID != "" {
		slots, err := f.Operated.Slots(ctx, m.ID)
		if err != nil {
			return err
		}
		ps, err := f.Operated.ByInstance(ctx, m.ID)
		if err != nil {
			return err
		}
		live, err := f.Operated.LiveNames(ctx, m.ID)
		if err != nil {
			return err
		}
		keptNames, err := f.Operated.KeptNames(ctx, m.ID)
		if err != nil {
			return err
		}
		for _, s := range slots {
			if slices.ContainsFunc(ps, func(p store.Provision) bool { return p.DBName == s.DBName && dropped[p.TileID] }) {
				continue
			}
			held++
			if slices.Contains(keptNames, s.DBName) && !slices.Contains(live, s.DBName) {
				kept++
			}
		}
		ss, err := f.Tiles.ListByKind(ctx, tile.Slice)
		if err != nil {
			return err
		}
		for _, s := range ss {
			if skip[s.ID] {
				continue
			}
			// one provisioned elsewhere does not move here: its deploy refuses
			if _, cut, err := f.Operated.ProvisionOf(ctx, s.ID); err != nil {
				return err
			} else if cut {
				continue
			}
			takes, err := f.TakesSlot(ctx, m, s)
			if err != nil {
				return err
			}
			if !takes {
				continue
			}
			it, err := f.Target(ctx, s)
			_, conflict := errs.IsConflict(err)
			_, unset := errs.IsUnset(err)
			_, invalid := errs.IsInvalid(err)
			switch {
			case conflict || unset || invalid || errors.Is(err, errs.ErrNotFound): // aims at nothing
			case err != nil:
				return err
			case it.ID == m.TileID:
				held++
			}
		}
	}
	if held+adds <= limit {
		return nil
	}
	return slotsFull(name, limit, held, kept, adds)
}

// slotsFull is the refusal for a new slice on instance name, which has room for
// limit slices and holds held of them, kept of those keep data.
func slotsFull(name string, limit, held, kept, adds int) error {
	switch {
	case held < limit:
		return errs.Conflictf("%s holds %s at most, and this would make %d.", name, sliceCount(limit), held+adds)
	case kept > 0:
		return errs.Conflictf("%s is full: it has %s, %d of them kept data that still holds its place. Remove one first.", name, sliceCount(held), kept)
	}
	return errs.Conflictf("%s is full: it has %s. Remove one first.", name, sliceCount(held))
}

// sliceCount is n with the word slice in the right form: "1 slice", "2 slices".
func sliceCount(n int) string {
	if n == 1 {
		return "1 slice"
	}
	return fmt.Sprintf("%d slices", n)
}
