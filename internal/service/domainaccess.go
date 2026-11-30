package service

import (
	"context"
	"slices"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// DomainAccess is a domain's "Who can reach it" as the tile drawer reads and
// edits it.
type DomainAccess struct {
	Through string   // stored: "" (server default), direct or proxy
	Allow   []string // as written; nil = anyone
	// Default is what the server default resolves to today: direct or proxy.
	Default string
	// NoDirect says the viewer may not pick Direct: the server sends sites
	// through the proxy and only a server admin lifts a site out of it.
	NoDirect bool
	// Problem is why the allow list cannot be resolved ("" = it can); the
	// site answers 403 to everyone meanwhile.
	Problem string
}

// DomainAccessOf reads the access of each of the env's domains ds (as
// Domains returns them). A row whose extras cannot be read is absent.
func (o *Orchestrator) DomainAccessOf(ctx context.Context, envID string, ds []Domain) map[string]DomainAccess {
	def := domain.ThroughDirect
	// An unreadable policy shows as the stricter one, never as direct.
	if v, err := o.settings.Get(ctx, "sites_through"); err != nil || v == domain.ThroughProxy {
		def = domain.ThroughProxy
	}
	locked := false
	if def == domain.ThroughProxy {
		user, key := store.ActorFrom(ctx)
		locked = !o.adminActor(ctx, user, key)
	}
	problems := map[string]string{}
	if ts, err := o.tiles.List(ctx, envID); err == nil {
		tiles := make(map[string]store.Tile, len(ts))
		for _, t := range ts {
			tiles[t.ID] = t
		}
		problems = o.deploy.AllowProblems(ctx, slices.Clone(ds), tiles)
	}
	out := map[string]DomainAccess{}
	for _, d := range ds {
		x, err := domain.ExtrasOf(d)
		if err != nil {
			continue
		}
		through := domain.ThroughOf(x.Through)
		out[d.ID] = DomainAccess{
			Through:  through,
			Allow:    x.Allow,
			Default:  def,
			NoDirect: locked && through != domain.ThroughDirect,
			Problem:  problems[d.ID],
		}
	}
	return out
}

// SetDomainAccess changes only the domain's through and allow fields (allow
// nil = anyone) and takes the rest of its row as it is, by way of
// UpdateDomain: the same checks, including the refusal of Direct to anyone but
// a server admin while the server sends sites through the proxy.
func (o *Orchestrator) SetDomainAccess(ctx context.Context, id, through string, allow []string) (Domain, error) {
	d, err := o.domains.Get(ctx, id)
	if err != nil {
		return d, err
	}
	s, err := specOf(d)
	if err != nil {
		return d, err
	}
	s.Extras.Through = domain.ThroughOf(through)
	s.Extras.Allow = allow
	return o.UpdateDomain(ctx, id, s)
}
