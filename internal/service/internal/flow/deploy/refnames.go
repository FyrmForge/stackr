package deploy

import (
	"context"
	"slices"
	"strings"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/params"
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
