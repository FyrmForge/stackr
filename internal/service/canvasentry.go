package service

import (
	"context"
	"slices"
	"strings"

	"github.com/FyrmForge/stackr/internal/service/internal/flow/graph"
)

// canvasEntries is the env canvas's entry cards: one per connection that
// carries an ingress some address of the env uses. The dot follows the
// connection's last check. Facts already held only; it never asks the provider.
func (o *Orchestrator) canvasEntries(ctx context.Context, envID string) []graph.Entry {
	ts, err := o.tiles.List(ctx, envID)
	if err != nil {
		return nil
	}
	var ds []Domain
	for _, t := range ts {
		if tds, err := o.domains.ListByTile(ctx, t.ID); err == nil {
			ds = append(ds, tds...)
		}
	}
	views, err := o.TileIngressOf(ctx, envID, ds)
	if err != nil {
		return nil
	}
	env, err := o.store.Environments.Get(ctx, envID)
	if err != nil {
		return nil
	}
	st, err := o.stacks.Get(ctx, env.StackID)
	if err != nil {
		return nil
	}
	var out []graph.Entry
	at := map[string]int{}
	for _, d := range ds {
		v := views[d.ID]
		if v.ConnectorID == "" {
			continue
		}
		i, ok := at[v.ConnectorID]
		if !ok {
			c, err := o.conns.Of(ctx, &st.OrgID, v.ConnectorID)
			if err != nil { // a server connection
				c, err = o.conns.Of(ctx, nil, v.ConnectorID)
			}
			if err != nil {
				continue
			}
			e := graph.Entry{ID: "entry:" + v.ConnectorID, Name: o.label(c.Kind), Status: "running"}
			if c.CheckError != "" {
				e.Status = "unhealthy"
			}
			i = len(out)
			at[v.ConnectorID] = i
			out = append(out, e)
		}
		out[i].Hosts = append(out[i].Hosts, d.Host)
		if names := strings.Split(out[i].Detail, ", "); !slices.Contains(names, v.Picked) {
			if out[i].Detail != "" {
				out[i].Detail += ", "
			}
			out[i].Detail += v.Picked
		}
	}
	slices.SortFunc(out, func(a, b graph.Entry) int { return strings.Compare(a.ID, b.ID) })
	return out
}
