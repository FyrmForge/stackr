package deploy

import (
	"context"
	"slices"
	"strings"

	mflow "github.com/FyrmForge/stackr/internal/service/internal/flow/operated"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/params"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// RefName is one reference a value may take, without the ${{ }}.
type RefName struct {
	Ref    string
	Secret bool // a secret param: the name is offered, never the value
}

// outputs are the built-in outputs a tile publishes (Endpoint.Outputs).
var outputs = []string{"host", "port", "public_domain", "public_url", "url"}

// RefNames are the references a value in env envID may take, names only:
// the env's own params and its tier or org block's, the env's tiles'
// outputs, the tile's own (self.*, when tileID is set) and stackr.<NAME>.
// forDomain narrows it to what a domain host may read: plain params of the
// two blocks, never a secret, no tile output (a cycle).
func (f *Flow) RefNames(ctx context.Context, envID, tileID string, forDomain bool) ([]RefName, error) {
	e, err := f.Envs.Get(ctx, envID)
	if err != nil {
		return nil, err
	}
	st, err := f.Stacks.Get(ctx, e.StackID)
	if err != nil {
		return nil, err
	}
	tiers, err := f.Tiers.List(ctx, st.OrgID)
	if err != nil {
		return nil, err
	}
	envScope, orgScope, _ := ownScopes(e, st, tiers)
	var out []RefName
	for _, b := range []struct {
		sc     *params.Scope
		prefix string
	}{{&envScope, "params."}, {orgScope, "org.params."}} {
		if b.sc == nil {
			continue
		}
		ps, err := f.Params.Masked(ctx, *b.sc)
		if err != nil {
			return nil, err
		}
		for _, p := range ps {
			if forDomain && p.Kind == params.Secret {
				continue
			}
			out = append(out, RefName{Ref: b.prefix + p.Collection + "." + p.Name, Secret: p.Kind == params.Secret})
		}
	}
	if forDomain {
		return out, nil
	}
	ts, err := f.Tiles.List(ctx, envID)
	if err != nil {
		return nil, err
	}
	for _, t := range ts {
		if t.Kind == tile.Slice {
			// a slice publishes its engine's names, not a service's
			out = append(out, f.sliceRefNames(ctx, t)...)
			continue
		}
		for _, o := range outputs {
			out = append(out, RefName{Ref: "tile." + t.Slug + "." + o})
			if t.ID == tileID {
				out = append(out, RefName{Ref: "self." + o})
			}
		}
	}
	out = append(out, RefName{Ref: "stackr." + params.ProxyIP}, RefName{Ref: "stackr." + params.ProxyCIDR})
	slices.SortStableFunc(out, func(a, b RefName) int { return strings.Compare(a.Ref, b.Ref) })
	return out, nil
}

// sliceRefNames are slice tile s's outputs by its instance's engine; none
// while it resolves to no instance.
func (f *Flow) sliceRefNames(ctx context.Context, s store.Tile) []RefName {
	var id string
	if p, ok, err := f.Operated.ProvisionOf(ctx, s.ID); err == nil && ok {
		id = p.InstanceID
	}
	var m store.OperatedInstance
	var err error
	if id != "" {
		m, err = f.Operated.Get(ctx, id)
	} else {
		var it store.Tile
		if it, err = f.Target(ctx, s); err == nil {
			m, err = f.Operated.GetByTile(ctx, it.ID)
		}
	}
	if err != nil {
		return nil
	}
	var out []RefName
	for _, b := range mflow.OutputsOf(m) {
		out = append(out, RefName{Ref: "tile." + s.Slug + "." + b.Name, Secret: b.Secret})
	}
	return out
}
