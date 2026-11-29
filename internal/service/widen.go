package service

import (
	"context"
	"strings"

	"github.com/FyrmForge/stackr/internal/service/internal/flow/deploy"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/hostgrant"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// grantWidened is the admin's own write of a loosening: what the tiles ask
// for beyond host access (hostgrant.Direct or hostgrant.InternetOpen lines,
// by kind) and the stack's grant lacks is approved in the admin's name in the
// same call. A caller that is not a live server admin grants nothing; the
// stack file is the way to ask.
func (o *Orchestrator) grantWidened(ctx context.Context, kind string, ts ...Tile) error {
	user, key := store.ActorFrom(ctx)
	if !o.adminActor(ctx, user, key) {
		return nil
	}
	asks := map[string][]string{}
	for _, t := range ts {
		e, err := o.envs.Get(ctx, t.EnvironmentID)
		if err != nil {
			return err
		}
		st, err := o.stacks.Get(ctx, t.StackID)
		if err != nil {
			return err
		}
		w, err := o.deploy.Widen(ctx, st, e, t)
		if err != nil {
			return err
		}
		for _, l := range w.Lines {
			if _, p := hostgrant.Split(l); strings.HasPrefix(p, kind) {
				asks[t.StackID] = append(asks[t.StackID], l)
			}
		}
	}
	for stack, ls := range asks {
		have, err := o.hostgrant.Of(ctx, stack)
		if err != nil {
			return err
		}
		if m := (hostgrant.Set{Lines: ls}).Norm().Missing(have); len(m) > 0 {
			if err := o.grantLines(ctx, stack, user, hostgrant.Set{Lines: m}); err != nil {
				return err
			}
		}
	}
	return nil
}

// grantDomainsDirect grants, in the admin's name, every domain row that says
// direct: the server just turned sites_through to proxy, and rows set to
// direct by hand have no line yet.
func (o *Orchestrator) grantDomainsDirect(ctx context.Context) error {
	ds, err := o.domains.List(ctx)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	var ts []Tile
	for _, d := range ds {
		if x, err := domain.ExtrasOf(d); err != nil || x.Through != domain.ThroughDirect || seen[d.TileID] {
			continue
		}
		t, err := o.tiles.Get(ctx, d.TileID)
		if err != nil {
			continue
		}
		seen[d.TileID], ts = true, append(ts, t)
	}
	return o.grantWidened(ctx, hostgrant.Direct, ts...)
}

// followDomain keeps a domain's grant line in step with its row after a save:
// a host or path that moved carries its line along (the row's approver stays),
// and whatever the tile no longer asks for is cut.
func (o *Orchestrator) followDomain(ctx context.Context, t Tile, was Domain, now Domain) error {
	if was.Host != now.Host || was.Path != now.Path {
		if _, err := o.hostgrant.Move(ctx, t.StackID, deploy.DirectLine(t.Slug, was.Host, was.Path), deploy.DirectLine(t.Slug, now.Host, now.Path)); err != nil {
			return err
		}
	}
	return o.retainGrant(ctx, t, true)
}
