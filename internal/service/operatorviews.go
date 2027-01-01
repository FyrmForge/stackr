package service

// What the drawers, the canvas and the CLI say about an imported engine's
// instance and its slices.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/FyrmForge/stackr/internal/service/errs"
	mflow "github.com/FyrmForge/stackr/internal/service/internal/flow/operated"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// Observed is one value an imported engine's observe action printed.
type Observed = mflow.Observed

// RowState is where a slice or a login of an imported engine stands: State is
// "" (done), "pending" or "deleting", Reason why it is not done yet.
type RowState struct{ State, Reason string }

// SliceWords is what only a slice of an imported engine has to say.
type SliceWords struct {
	Noun string // "database 3"; "" for a built-in engine, or no slice yet
	RowState
	Logins map[string]RowState // by consumer tile id
	// Confirm is what removing the tile asks first when its data is dropped;
	// "" = the usual words.
	Confirm string
}

// SliceWords reads slice tile sliceTileID's words; zero for a slice of a
// built-in engine, or one not provisioned.
func (o *Orchestrator) SliceWords(ctx context.Context, sliceTileID string) (SliceWords, error) {
	var w SliceWords
	s, err := o.sliceTile(ctx, sliceTileID)
	if err != nil {
		return w, err
	}
	p, ok, err := o.operated.ProvisionOf(ctx, s.ID)
	if err != nil || !ok {
		return w, err
	}
	m, err := o.operated.Get(ctx, p.InstanceID)
	if err != nil || m.OperatorRevisionID == nil {
		return w, err
	}
	w.State, w.Reason = p.State, p.StateReason
	slots, err := o.slotNumbers(ctx, m)
	if err != nil {
		return w, err
	}
	info, _ := DescribeInstance(m)
	w.Noun = strings.TrimSpace(info.Noun + " " + slots[p.DBName])
	bs, err := o.operated.Bindings(ctx, p.ID)
	if err != nil {
		return w, err
	}
	w.Logins = map[string]RowState{}
	for _, b := range bs {
		state := b.State
		if owed, err := o.engines.OwedRead(ctx, p, b); err != nil {
			return w, err
		} else if owed {
			state = "pending"
		}
		w.Logins[b.ConsumerTileID] = RowState{state, b.StateReason}
	}
	// a branch is a throwaway copy: no backup is taken of it
	if str(s.OnRemove) == tile.Drop && s.BranchOf == nil {
		it, err := o.tiles.Get(ctx, m.TileID)
		if err != nil {
			return w, err
		}
		_, w.Confirm = SliceDropBackup(s.Slug, it.Slug)
	}
	return w, nil
}

// slotNumbers are m's slot numbers by slice name; none when its file numbers
// no slots.
func (o *Orchestrator) slotNumbers(ctx context.Context, m store.OperatedInstance) (map[string]string, error) {
	_, numbered, err := mflow.SlotLimit(m)
	if err != nil || !numbered {
		return nil, err
	}
	held, err := o.operated.Slots(ctx, m.ID)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, s := range held {
		out[s.DBName] = fmt.Sprint(s.Slot)
	}
	return out, nil
}

// InstanceNouns is what each slice of instance tile tileID's instance is, by
// name: "database 3". None for a built-in engine.
func (o *Orchestrator) InstanceNouns(ctx context.Context, tileID string) (map[string]string, error) {
	m, err := o.operated.GetByTile(ctx, tileID)
	if err != nil || m.OperatorRevisionID == nil {
		return nil, err
	}
	slots, err := o.slotNumbers(ctx, m)
	if err != nil {
		return nil, err
	}
	ps, err := o.operated.ByInstance(ctx, m.ID)
	if err != nil {
		return nil, err
	}
	info, _ := DescribeInstance(m)
	out := map[string]string{}
	for _, p := range ps {
		out[p.DBName] = strings.TrimSpace(info.Noun + " " + slots[p.DBName])
	}
	return out, nil
}

// BackupStops is the tile a tar backup of the volume always stops; "" when
// the mode is a choice.
func (o *Orchestrator) BackupStops(ctx context.Context, volumeID string) (string, error) {
	modes, err := o.BackupModes(ctx, volumeID)
	if err != nil || len(modes) != 1 {
		return "", err
	}
	v, err := o.volumes.Get(ctx, volumeID)
	if err != nil {
		return "", err
	}
	m, imported, err := o.imported(ctx, v)
	if err != nil || !imported {
		return "", err
	}
	it, err := o.tiles.Get(ctx, m.TileID)
	return it.Slug, err
}

// Observes says instance tile tileID has values to ask for.
func (o *Orchestrator) Observes(ctx context.Context, tileID string) (bool, error) {
	m, err := o.operated.GetByTile(ctx, tileID)
	if errors.Is(err, errs.ErrNotFound) {
		return false, nil
	}
	return err == nil && mflow.Observes(m), err
}

// Observe asks instance tile tileID for its values, once; ok false = not
// available.
func (o *Orchestrator) Observe(ctx context.Context, tileID string) (values []Observed, ok bool, err error) {
	it, err := o.tiles.Get(ctx, tileID)
	if err != nil {
		return nil, false, err
	}
	m, err := o.operated.GetByTile(ctx, tileID)
	if err != nil {
		return nil, false, err
	}
	values, ok = o.engines.Observe(ctx, it, m)
	return values, ok, nil
}

// cardNoun is what slice tile s is on instance m, as its canvas card says it.
func (o *Orchestrator) cardNoun(ctx context.Context, m store.OperatedInstance, s store.Tile) string {
	info, _ := DescribeInstance(m)
	if m.OperatorRevisionID == nil {
		return info.Noun
	}
	p, ok, err := o.operated.ProvisionOf(ctx, s.ID)
	if err != nil || !ok {
		return info.Noun
	}
	slots, err := o.slotNumbers(ctx, m)
	if err != nil {
		return info.Noun
	}
	return strings.TrimSpace(info.Noun + " " + slots[p.DBName])
}

// engineLabel is instance m's engine as its cards say it.
func engineLabel(m store.OperatedInstance) string {
	info, _ := DescribeInstance(m)
	return cmp.Or(info.Label, m.Engine)
}
