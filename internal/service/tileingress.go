package service

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/netip"
	"slices"
	"strings"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/promote"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connector"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/dnscap"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/environment"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/route"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tileingress"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// tileingress.go works out which ingress an address uses: the one it names,
// else its managed domain's default, else direct (leaf/tileingress holds the
// rule). The pick decides the options the address's DNS records carry.

// TileIngressChoice is one ingress an address may name.
type TileIngressChoice struct {
	Name, Label, Hint string
	// Disabled: it cannot be picked now (Tailscale with no connection).
	Disabled bool
}

// TileIngressView is the ingress of one address, for the pages.
type TileIngressView struct {
	Set         string // what the address names, "" = none
	Picked      string // what applies
	Label       string // "Direct", "Cloudflare proxy"
	Why         string // "From vulpe.dev.", "Name is too deep for the certificate."
	Choices     []TileIngressChoice
	ConnectorID string // the connection that carries it, set when Picked is not direct
	Connector   string // its label, for the map
	Private     bool   // Picked has no public address record
	Blocked     string // Private but not servable: the reason; the address stays closed
}

// zoneIngress is a managed domain's connection and what it offers.
type zoneIngress struct {
	conn Connector
	ti   connectors.TileIngress // nil: the connection offers none
	// kindGone: the connection exists but its kind is not registered (a
	// connector that is not loaded). Not the same as "offers none": a caller
	// that writes records or builds the proxy must not read it as direct.
	kindGone bool
	// openErr: the connection's stored form cannot be opened. Handled like a
	// kind that is gone, for its zones alone.
	openErr error
	// private: the pick is a private way in (no public records); blocked is
	// why it cannot be served now, "" = it can. Set on a pick only.
	private bool
	blocked string
	// offers: on the memo's server entry, the server level ingress only
	// installs' offers.
	offers []serverOffer
}

// ingressMemo opens each connection once per call, by connector id.
type ingressMemo map[string]zoneIngress

func (o *Orchestrator) zoneIngress(ctx context.Context, z store.DNSDomain, m ingressMemo) (zoneIngress, error) {
	if v, ok := m[z.ConnectorID]; ok {
		return v, nil
	}
	c, err := o.conns.Of(ctx, z.OrgID, z.ConnectorID)
	var v zoneIngress
	if _, ok := o.kinds.Get(c.Kind); err == nil && (c.RemovalState != "" || !ok) {
		v.kindGone, v.conn = true, c
		v.conn.Settings = ""
		m[z.ConnectorID] = v
		return v, nil
	}
	if err == nil {
		v.ti, err = o.tileIngressOf(c)
		c.Settings = ""
		v.conn = c
		if err != nil && !errors.Is(err, errs.ErrNotFound) {
			v.kindGone, v.openErr, v.ti, err = true, err, nil, nil
		}
	}
	if errors.Is(err, errs.ErrNotFound) {
		err = nil
	}
	if err != nil {
		return zoneIngress{}, err
	}
	m[z.ConnectorID] = v
	return v, nil
}

func (v zoneIngress) offered() []connectors.Ingress {
	if v.ti == nil {
		return nil
	}
	return v.ti.Ingresses()
}

// ingressPick is the ingress that applies to an address and the connection
// that carries it.
type ingressPick struct {
	tileingress.Picked
	zoneIngress
}

// options is what the address's records carry.
func (p ingressPick) options() map[string]string {
	if p.ti == nil || p.Name == tileingress.Direct {
		return nil
	}
	return p.ti.RecordOptions(p.Name)
}

// serverOffer is what one server level ingress only install offers every
// managed domain: its entries, and the connection that carries them.
type serverOffer struct {
	install store.ConnectorInstall
	ti      connectors.TileIngress
	offered []connectors.Ingress
	conn    Connector // zero ID: the install has no connection yet
	openErr error     // the connection exists but its settings cannot be opened
}

// serverMemoKey keys the server offers in an ingressMemo (no connection has it).
const serverMemoKey = "\x00server"

// serverOffers are the offers of every server level install with the
// tile_ingress job and no dns job, built from the live kinds: an install
// whose manifest no longer parses offers nothing. The tailscale entry is
// offered by the bound install alone.
func (o *Orchestrator) serverOffers(ctx context.Context, m ingressMemo) ([]serverOffer, error) {
	if v, ok := m[serverMemoKey]; ok {
		return v.offers, nil
	}
	ins, err := o.extconn.ListServer(ctx)
	if err != nil {
		return nil, err
	}
	b, bound, err := o.tsBindingOf(ctx)
	if err != nil {
		return nil, err
	}
	var all []store.Connector
	var out []serverOffer
	for _, in := range ins {
		k, ok := o.kinds.Get(connectorKindPrefix + in.ID)
		if !ok {
			continue
		}
		if caps := connectors.Caps(k); !slices.Contains(caps, connectors.CapTileIngress) || slices.Contains(caps, connectors.CapDNS) {
			continue
		}
		ti, ok := connectors.TileIngressOf(k.New())
		if !ok {
			continue
		}
		so := serverOffer{install: in, ti: ti}
		for _, i := range ti.Ingresses() {
			if i.Name != tailscaleIngress || bound && b.InstallID == in.ID {
				so.offered = append(so.offered, i)
			}
		}
		if len(so.offered) == 0 {
			continue
		}
		id := ""
		if bound && b.InstallID == in.ID {
			id = b.ConnectorID
		} else {
			if all == nil {
				if all, err = o.store.Connectors.ListServer(ctx); err != nil {
					return nil, err
				}
				all = append(all, store.Connector{}) // never nil
			}
			if i := slices.IndexFunc(all, func(c store.Connector) bool { return c.Kind == k.Name() }); i >= 0 {
				id = all[i].ID
			}
		}
		if id != "" {
			c, err := o.conns.Of(ctx, nil, id)
			switch {
			case errors.Is(err, errs.ErrNotFound):
			case err != nil:
				so.openErr = err
			default:
				conn := k.New()
				if err := json.Unmarshal([]byte(c.Settings), conn); err != nil {
					so.openErr = err
				}
				c.Settings = ""
				so.conn = c
			}
		}
		out = append(out, so)
	}
	m[serverMemoKey] = zoneIngress{offers: out}
	return out, nil
}

// offerNamed is the server offer that has an entry called name.
func offerNamed(offers []serverOffer, name string) (serverOffer, connectors.Ingress, bool) {
	for _, so := range offers {
		if i := slices.IndexFunc(so.offered, func(i connectors.Ingress) bool { return i.Name == name }); i >= 0 {
			return so, so.offered[i], true
		}
	}
	return serverOffer{}, connectors.Ingress{}, false
}

// withOffers is offered plus every server offer's entries.
func withOffers(offered []connectors.Ingress, offers []serverOffer) []connectors.Ingress {
	out := slices.Clone(offered)
	for _, so := range offers {
		out = append(out, so.offered...)
	}
	return out
}

// tsNotEligible is why host may not be served privately: "" = it may. z is
// its managed zone, nil when it has none. Private hosts get their
// certificate from a wildcard by DNS-01, so the name must be one a wildcard
// of a managed domain covers: not the bare domain, not a wildcard itself.
func tsNotEligible(z *store.DNSDomain, host string) string {
	switch {
	case z == nil:
		return "Tailscale needs a name under a domain stackr manages."
	case strings.HasPrefix(host, "*."):
		return "Tailscale cannot serve a wildcard name."
	case len(domain.WildcardSubjects([]string{z.Name}, []string{host})) == 0:
		return "Tailscale cannot serve this name: no wildcard certificate covers it."
	}
	return ""
}

// The reasons tsState gives when no connector is there to serve: fixed by
// connecting Tailscale (problemLink reads them back).
const (
	tsNotSetUpWhy     = "Tailscale is not set up."
	tsNotConnectedWhy = "Tailscale is not connected."
)

// tsState is the server offer that carries the tailscale ingress and why it
// cannot serve now ("" = it can): no binding, being removed, manifest gone,
// no connection, or a connection that cannot be opened.
func (o *Orchestrator) tsState(ctx context.Context, offers []serverOffer) (so serverOffer, offered bool, why string, err error) {
	b, bound, err := o.tsBindingOf(ctx)
	if err != nil {
		return so, false, "", err
	}
	so, _, offered = offerNamed(offers, tailscaleIngress)
	switch {
	case !bound:
		why = tsNotSetUpWhy
	case b.State != tsActive:
		why = "Tailscale is being removed."
	case !offered:
		why = "The Tailscale connector is not available."
	case so.conn.ID == "":
		why = tsNotConnectedWhy
	case so.openErr != nil:
		why = "The Tailscale connection cannot be opened."
	}
	return so, offered, why, nil
}

// tsPick is the pick of the tailscale ingress for host: always private,
// never direct. blocked says why it cannot be served; the address stays
// closed (no public record, 404 on the public listeners, as for an unknown host) until it can.
func (o *Orchestrator) tsPick(ctx context.Context, z *store.DNSDomain, host string, pk tileingress.Picked, offers []serverOffer) (ingressPick, error) {
	so, offered, why, err := o.tsState(ctx, offers)
	if err != nil {
		return ingressPick{}, err
	}
	out := ingressPick{Picked: pk}
	out.private = true
	if offered {
		out.conn, out.ti = so.conn, so.ti
	}
	if out.blocked = why; why == "" {
		out.blocked = tsNotEligible(z, host)
	}
	return out, nil
}

// tsSynthetic is the tailscale entry every pick knows about, so a name that
// asks for it is never read as "not offered, so direct".
const unavailableIngress = "unavailable"

var tsSynthetic = connectors.Ingress{Name: tailscaleIngress, Label: "Tailscale", Private: true}

// pickIngress is the ingress host uses in managed domain z: explicit is
// what the address names; tier looks up the default of the address's tier.
// A name the connection no longer offers, a wildcard host (no records) and a
// domain with no ingress capability are direct. The tailscale name is
// never direct: it stays a private pick, blocked when it cannot be served.
func (o *Orchestrator) pickIngress(ctx context.Context, z store.DNSDomain, host, explicit string, tier func() (tileingress.Tier, error), m ingressMemo) (ingressPick, error) {
	v, err := o.zoneIngress(ctx, z, m)
	if err != nil {
		return ingressPick{}, err
	}
	offers, err := o.serverOffers(ctx, m)
	if err != nil {
		return ingressPick{}, err
	}
	direct := ingressPick{Picked: tileingress.Picked{Name: tileingress.Direct, Source: tileingress.SrcDefault}, zoneIngress: v}
	var td tileingress.Tier
	if explicit == "" {
		if td, err = tier(); err != nil {
			return ingressPick{}, err
		}
	}
	zoneOffered := v.offered()
	all := withOffers(zoneOffered, offers)
	if _, _, ok := offerNamed(offers, tailscaleIngress); !ok {
		all = append(all, tsSynthetic)
	}
	pk := tileingress.Pick(explicit, host, tileingress.Zone{Name: z.Name, Default: z.TileIngress}, td, all)
	if v.conn.RemovalState != "" {
		v.private = pk.Name == tailscaleIngress
		v.blocked = connector.Available(v.conn).Error()
		if !v.private {
			pk.Name = unavailableIngress
		}
		return ingressPick{Picked: pk, zoneIngress: v}, nil
	}
	if pk.Name == tailscaleIngress {
		return o.tsPick(ctx, &z, host, pk, offers)
	}
	if strings.HasPrefix(host, "*.") || pk.Name == tileingress.Direct && v.ti == nil && len(offers) == 0 {
		return direct, nil
	}
	if pk.Name != tileingress.Direct {
		inZone := slices.ContainsFunc(zoneOffered, func(i connectors.Ingress) bool { return i.Name == pk.Name })
		if so, _, ok := offerNamed(offers, pk.Name); ok && !inZone {
			if so.conn.ID == "" || so.openErr != nil {
				return direct, nil // an ingress with no usable connection is not offered
			}
			return ingressPick{Picked: pk, zoneIngress: zoneIngress{conn: so.conn, ti: so.ti}}, nil
		}
		if !inZone {
			return direct, nil
		}
	}
	return ingressPick{Picked: pk, zoneIngress: v}, nil
}

// needsPublicWhy is the reason shown for an address kept direct because its
// record would carry an address a provider cannot proxy.
const needsPublicWhy = "Needs a public address."

// pickHost is pickIngress for a tile's address: an ingress that needs a
// public address falls back to direct while a record of the host would point
// at one that is not (a private, loopback, link local, CGNAT or unique local
// one), so the provider is never asked for a record it refuses.
func (o *Orchestrator) pickHost(ctx context.Context, z store.DNSDomain, d store.Domain, explicit string, m ingressMemo) (ingressPick, error) {
	return o.pickHostWith(ctx, z, d, explicit, func() (tileingress.Tier, error) { return o.tierDefaultOf(ctx, d.TileID) }, m)
}

// pickHostWith is pickHost with the tier default given.
func (o *Orchestrator) pickHostWith(ctx context.Context, z store.DNSDomain, d store.Domain, explicit string, tier func() (tileingress.Tier, error), m ingressMemo) (ingressPick, error) {
	pk, err := o.pickIngress(ctx, z, d.Host, explicit, tier, m)
	if err != nil || pk.Name == tileingress.Direct || pk.private {
		return pk, err
	}
	i := slices.IndexFunc(pk.offered(), func(i connectors.Ingress) bool { return i.Name == pk.Name })
	if i < 0 || !pk.offered()[i].NeedsPublicIP {
		return pk, nil
	}
	def, err := o.DefaultIngress(ctx)
	if err != nil {
		return pk, err
	}
	node, err := o.IngressFor(ctx, d.TileID)
	if err != nil {
		return pk, err
	}
	if node == "" {
		node = def
	}
	v4, v6, _, err := o.nodeAddrs(ctx, node)
	if err != nil {
		return pk, err
	}
	if (v4.IsValid() && !isPublicAddr(v4)) || (v6.IsValid() && !isPublicAddr(v6)) {
		return ingressPick{Picked: tileingress.Picked{Name: tileingress.Direct, Why: needsPublicWhy, Source: pk.Source}, zoneIngress: pk.zoneIngress}, nil
	}
	return pk, nil
}

func normIngress(name string) string { return strings.ToLower(strings.TrimSpace(name)) }

// TileIngressOf is the ingress of each domain of ds, by domain id; ds are the
// domains of one environment.
func (o *Orchestrator) TileIngressOf(ctx context.Context, envID string, ds []Domain) (map[string]TileIngressView, error) {
	env, err := o.store.Environments.Get(ctx, envID)
	if err != nil {
		return nil, err
	}
	st, err := o.stacks.Get(ctx, env.StackID)
	if err != nil {
		return nil, err
	}
	all, err := o.domains.List(ctx)
	if err != nil {
		return nil, err
	}
	hi := domain.HostIngresses(all)
	m := ingressMemo{}
	tsOn := o.TailscaleConnected(ctx)
	out := make(map[string]TileIngressView, len(ds))
	for _, d := range ds {
		v := TileIngressView{Set: hi[d.Host], Picked: tileingress.Direct, Label: "Direct"}
		z, ok, err := o.managedZone(ctx, st.OrgID, d.Host)
		if _, conflict := errs.IsConflict(err); err != nil && !conflict {
			return nil, err
		}
		if ok && err == nil {
			pk, err := o.pickHost(ctx, z, d, hi[d.Host], m)
			if err != nil {
				return nil, err
			}
			offers, err := o.serverOffers(ctx, m)
			if err != nil {
				return nil, err
			}
			offered := pk.offered()
			v.Picked, v.Why = pk.Name, pk.Why
			if i := slices.IndexFunc(offered, func(i connectors.Ingress) bool { return i.Name == pk.Name }); i >= 0 {
				v.Label = cmp.Or(offered[i].Label, pk.Name)
			} else if pk.private {
				v.Label = tsSynthetic.Label
			} else if pk.Name == unavailableIngress {
				v.Label, v.Why = "Connector unavailable", pk.blocked
			}
			if pk.Name != tileingress.Direct {
				v.ConnectorID, v.Connector = pk.conn.ID, pk.conn.Name
			}
			v.Private, v.Blocked = pk.private, pk.blocked
			zv, err := o.zoneIngress(ctx, z, m)
			if err != nil {
				return nil, err
			}
			if all := withOffers(zv.offered(), offers); len(all) > 0 {
				v.Choices = append(v.Choices, TileIngressChoice{Name: tileingress.Direct, Label: "Direct"})
				for _, i := range all {
					v.Choices = append(v.Choices, TileIngressChoice{Name: i.Name, Label: i.Label, Hint: i.Hint, Disabled: i.Name == tailscaleIngress && !tsOn})
				}
				if !tsOn && o.cfg.TailscaleImage != "" && !slices.ContainsFunc(v.Choices, func(c TileIngressChoice) bool { return c.Name == tailscaleIngress }) {
					v.Choices = append(v.Choices, TileIngressChoice{Name: tailscaleIngress, Label: tsSynthetic.Label, Disabled: true})
				}
			}
		} else if name := o.noZoneName(ctx, d.TileID, hi[d.Host]); name == tailscaleIngress {
			v.Picked, v.Label, v.Private, v.Blocked = tailscaleIngress, tsSynthetic.Label, true, tsNotEligible(nil, d.Host)
			// closed for good as it is: Direct is the one way out, so the row offers it
			v.Choices = []TileIngressChoice{{Name: tileingress.Direct, Label: "Direct"}, {Name: tailscaleIngress, Label: tsSynthetic.Label}}
		}
		out[d.ID] = v
	}
	return out, nil
}

// noZoneName is the ingress a host outside every managed domain asks for,
// the tailscale name or "": only that name cannot fall back to direct.
func (o *Orchestrator) noZoneName(ctx context.Context, tileID, explicit string) string {
	if explicit != "" {
		return normIngress(explicit)
	}
	td, err := o.tierDefaultOf(ctx, tileID)
	if err != nil {
		return ""
	}
	return normIngress(td.Default)
}

// CheckTileIngress refuses a name host may not use: not offered by the
// managed domain's connection (the refusal lists the ones that are), or too
// deep for it. "" and direct pass.
func (o *Orchestrator) CheckTileIngress(ctx context.Context, orgID, host, name string) error {
	name = normIngress(name)
	if name == "" || name == tileingress.Direct {
		return nil
	}
	if name == tailscaleIngress && !o.TailscaleConnected(ctx) {
		return errTSNotConnected("tile_ingress")
	}
	z, ok, err := o.managedZone(ctx, orgID, host)
	if err != nil {
		return err
	}
	if !ok {
		if name == tailscaleIngress {
			return errs.Invalidf("tile_ingress", "%s", tsNotEligible(nil, host))
		}
		return tileingress.Check(name, host, tileingress.Zone{}, nil)
	}
	v, err := o.zoneIngress(ctx, z, ingressMemo{})
	if err != nil {
		return err
	}
	m := ingressMemo{}
	offers, err := o.serverOffers(ctx, m)
	if err != nil {
		return err
	}
	if err := tileingress.Check(name, host, tileingress.Zone{Name: z.Name, Default: z.TileIngress}, withOffers(v.offered(), offers)); err != nil {
		return err
	}
	if name == tailscaleIngress {
		if why := tsNotEligible(&z, host); why != "" {
			return errs.Invalidf("tile_ingress", "%s", why)
		}
		return o.checkTSHostFree(ctx, host)
	}
	return nil
}

// checkTSHostFree refuses a private name for a host another route would
// still answer in public: an L4 pass-through route covering it is served
// before the proxy can close it, and a row's raw Caddy replaces the
// generated route the private listener is built from.
func (o *Orchestrator) checkTSHostFree(ctx context.Context, host string) error {
	rows, err := o.routes.List(ctx)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if r.Mode == route.Passthrough && route.Overlap(r.Host, host) {
			return errs.Conflictf("The pass-through route for %s covers %s: it would stay reachable in public.", r.Host, host)
		}
	}
	ds, err := o.domains.List(ctx)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(ds, func(d store.Domain) bool { return d.RawCaddy != "" && canonHost(d.Host) == canonHost(host) }) {
		return errs.Conflictf("%s has its own Caddy config: it cannot be private.", host)
	}
	return nil
}

// EffectiveIngress is the ingress an address of org's uses when it names
// explicit ("" = its managed domain's default): "direct" or the name. A
// target env in ctx (promote.WithIngressEnv) is the env the address is in, or
// is going to be in, whose tier default applies; without one the tier is read
// from the host's stored rows.
func (o *Orchestrator) EffectiveIngress(ctx context.Context, orgID, host, explicit string) (string, error) {
	explicit = normIngress(explicit)
	tier := func() (tileingress.Tier, error) {
		if e, ok := promote.IngressEnvFrom(ctx); ok {
			return o.envIngressDefault(ctx, orgID, e.Slug, e.PR, hostChange{})
		}
		return o.hostTierDefault(ctx, orgID, host)
	}
	z, ok, err := o.managedZone(ctx, orgID, host)
	if _, conflict := errs.IsConflict(err); conflict || (err == nil && !ok) {
		if explicit == "" {
			td, terr := tier()
			if terr != nil {
				return "", terr
			}
			explicit = normIngress(td.Default)
		}
		if explicit == tailscaleIngress { // closed, not direct
			return explicit, nil
		}
		return tileingress.Direct, nil
	}
	if err != nil {
		return "", err
	}
	pk, err := o.pickIngress(ctx, z, host, explicit, tier, ingressMemo{})
	return pk.Name, err
}

// tierDefaultOf is the ingress default of the tile's env: its org's PR
// default for a PR env, else its tier's. A tile that is gone has none.
func (o *Orchestrator) tierDefaultOf(ctx context.Context, tileID string) (tileingress.Tier, error) {
	t, err := o.tiles.Get(ctx, tileID)
	if errors.Is(err, errs.ErrNotFound) {
		return tileingress.Tier{}, nil
	}
	if err != nil {
		return tileingress.Tier{}, err
	}
	env, err := o.store.Environments.Get(ctx, t.EnvironmentID)
	if errors.Is(err, errs.ErrNotFound) {
		return tileingress.Tier{}, nil
	}
	if err != nil {
		return tileingress.Tier{}, err
	}
	org, err := o.tileOrg(ctx, t)
	if err != nil {
		return tileingress.Tier{}, err
	}
	return o.envIngressDefault(ctx, org, env.Slug, env.Type == environment.Ephemeral, hostChange{})
}

// envIngressDefault is the default of an env slug in org: the PR default for
// a PR env, else the tier of that slug (none when no tier has it).
// c lays a hypothetical change over what is stored.
func (o *Orchestrator) envIngressDefault(ctx context.Context, orgID, envSlug string, pr bool, c hostChange) (tileingress.Tier, error) {
	if pr {
		if c.PR != nil {
			return tileingress.Tier{Source: tileingress.SrcPR, Label: "PR default", Default: *c.PR}, nil
		}
		org, err := o.orgs.Get(ctx, orgID)
		return tileingress.Tier{Source: tileingress.SrcPR, Label: "PR default", Default: org.PRTileIngress}, err
	}
	if v, ok := c.Tiers[envSlug]; ok {
		if v == nil {
			return tileingress.Tier{}, nil
		}
		return tileingress.Tier{Source: tileingress.SrcTier, Label: "tier " + envSlug, Default: *v}, nil
	}
	t, ok, err := o.tiers.Of(ctx, orgID, envSlug)
	if err != nil || !ok {
		return tileingress.Tier{}, err
	}
	return tileingress.Tier{Source: tileingress.SrcTier, Label: "tier " + t.Slug, Default: t.TileIngress}, nil
}

// hostTierDefault is the tier default of host in org, read from the row the
// host's own pick would come from (the lowest id; a conflict check keeps the
// rows of one host agreeing). A host with no row has none.
func (o *Orchestrator) hostTierDefault(ctx context.Context, orgID, host string) (tileingress.Tier, error) {
	all, err := o.domains.List(ctx)
	if err != nil {
		return tileingress.Tier{}, err
	}
	slices.SortFunc(all, func(a, b store.Domain) int { return cmp.Compare(a.ID, b.ID) })
	for _, d := range all {
		if d.Host != host {
			continue
		}
		t, err := o.tiles.Get(ctx, d.TileID)
		if errors.Is(err, errs.ErrNotFound) {
			continue
		}
		if err != nil {
			return tileingress.Tier{}, err
		}
		if org, err := o.tileOrg(ctx, t); err != nil || org != orgID {
			if err != nil {
				return tileingress.Tier{}, err
			}
			continue
		}
		return o.tierDefaultOf(ctx, d.TileID)
	}
	return tileingress.Tier{}, nil
}

// checkTileIngress is CheckTileIngress for a tile's org.
func (o *Orchestrator) checkTileIngress(ctx context.Context, t Tile, host, name string) error {
	if name == "" {
		return nil
	}
	org, err := o.tileOrg(ctx, t)
	if err != nil {
		return err
	}
	return o.CheckTileIngress(ctx, org, host, name)
}

// ingressLockRefusal is the refusal of a connector ingress the server lock
// cannot open.
const ingressLockRefusal = "The server sends sites through its own proxy. A server admin has to trust this connector's addresses first."

// checkIngressLock refuses a non direct ingress while sites_through is proxy
// and the admin's trusted list does not hold every range of the connector's
// ingress: the lock never takes the connector's ranges in, so every visitor
// of that address would get a 403. Only where an ingress is set; rows already
// set are not looked at.
func (o *Orchestrator) checkIngressLock(ctx context.Context, ti connectors.TileIngress, name string) error {
	name = normIngress(name)
	if ti == nil || name == "" || name == tileingress.Direct {
		return nil
	}
	// a private way in is stricter than the lock: its visitors never pass the through guard
	if i := slices.IndexFunc(ti.Ingresses(), func(i connectors.Ingress) bool { return i.Name == name }); i >= 0 && ti.Ingresses()[i].Private {
		return nil
	}
	through, err := o.settings.Get(ctx, "sites_through")
	if err != nil {
		return err
	}
	if through != domain.ThroughProxy {
		return nil
	}
	set, err := o.settings.Get(ctx, "trusted_proxies")
	if err != nil {
		return err
	}
	var admin []netip.Prefix
	for _, s := range domain.ExpandProxies(splitList(set), false) {
		if p, err := netip.ParsePrefix(s); err == nil {
			admin = append(admin, p)
		} else if a, err := netip.ParseAddr(s); err == nil {
			admin = append(admin, netip.PrefixFrom(a, a.BitLen()))
		}
	}
	ranges, _ := ti.Trusted(ctx, name) // a failed fetch still answers the ranges it can
	for _, r := range ranges {
		if !slices.ContainsFunc(admin, func(a netip.Prefix) bool { return a.Bits() <= r.Bits() && a.Contains(r.Addr()) }) {
			return errs.Conflictf(ingressLockRefusal)
		}
	}
	return nil
}

// CheckIngressLock is checkIngressLock for an address of org's, through its
// managed domain's connection.
func (o *Orchestrator) CheckIngressLock(ctx context.Context, orgID, host, name string) error {
	if name = normIngress(name); name == "" || name == tileingress.Direct {
		return nil
	}
	z, ok, err := o.managedZone(ctx, orgID, host)
	if err != nil || !ok {
		return err
	}
	m := ingressMemo{}
	v, err := o.zoneIngress(ctx, z, m)
	if err != nil {
		return err
	}
	offers, err := o.serverOffers(ctx, m)
	if err != nil {
		return err
	}
	if so, _, ok := offerNamed(offers, name); ok && !slices.ContainsFunc(v.offered(), func(i connectors.Ingress) bool { return i.Name == name }) {
		return o.checkIngressLock(ctx, so.ti, name)
	}
	return o.checkIngressLock(ctx, v.ti, name)
}

// checkIngressLockOf is CheckIngressLock for a tile's org.
func (o *Orchestrator) checkIngressLockOf(ctx context.Context, t Tile, host, name string) error {
	if name == "" {
		return nil
	}
	org, err := o.tileOrg(ctx, t)
	if err != nil {
		return err
	}
	return o.CheckIngressLock(ctx, org, host, name)
}

// SetDomainTileIngress sets the ingress the address names ("" = its domain's
// default) and takes the rest of its row as it is, by way of UpdateDomain:
// the same checks, then the records and the proxy follow.
func (o *Orchestrator) SetDomainTileIngress(ctx context.Context, id, name string, confirm ...string) (Domain, error) {
	d, err := o.domains.Get(ctx, id)
	if err != nil {
		return d, err
	}
	s, err := specOf(d)
	if err != nil {
		return d, err
	}
	s.TileIngress = normIngress(name)
	s.Confirm = strings.Join(confirm, "")
	return o.UpdateDomain(ctx, id, s)
}

// refuseManagedPrivate refuses the private ingress as the default of a
// managed domain: the tier defaults and per site picks carry it.
func refuseManagedPrivate(name string) error {
	if normIngress(name) == tailscaleIngress {
		return errs.Refusedf("Tailscale cannot be the default of a managed domain. Set Tailscale as a tier default or per site.")
	}
	return nil
}

// SetDNSDomainTileIngress sets the default ingress of managed domain on
// connector connectorID ("" = direct). The records and the proxy follow; the
// default is saved even when a provider refuses the records.
func (o *Orchestrator) SetDNSDomainTileIngress(ctx context.Context, orgID *string, connectorID, domain, name string, confirm ...string) (DNSDomain, error) {
	c, p, err := o.dnsAccount(ctx, orgID, connectorID)
	if err != nil {
		return DNSDomain{}, err
	}
	var offered []connectors.Ingress
	if ti, ok := connectors.TileIngressOf(p); ok {
		offered = ti.Ingresses()
	}
	offers, err := o.serverOffers(ctx, ingressMemo{})
	if err != nil {
		return DNSDomain{}, err
	}
	offered = withOffers(offered, offers)
	name = normIngress(name)
	if err := refuseManagedPrivate(name); err != nil {
		return DNSDomain{}, err
	}
	if err := tileingress.Check(name, dnscap.Normal(domain), tileingress.Zone{Name: dnscap.Normal(domain)}, offered); err != nil {
		return DNSDomain{}, err
	}
	if so, _, ok := offerNamed(offers, name); ok {
		if err := o.checkIngressLock(ctx, so.ti, name); err != nil {
			return DNSDomain{}, err
		}
	} else if ti, ok := p.(connectors.TileIngress); ok {
		if err := o.checkIngressLock(ctx, ti, name); err != nil {
			return DNSDomain{}, err
		}
	}
	if name == tileingress.Direct {
		name = ""
	}
	unlock := o.lockIngress()
	defer unlock()
	// every address the domain's default serves may change who can reach it
	z, err := o.managedRow(ctx, orgID, connectorID, domain)
	if err != nil {
		return DNSDomain{}, err
	}
	if z.TileIngress != name {
		c := hostChange{Zones: map[string]string{z.ID: name}}
		if z.OrgID != nil {
			c.OrgID = *z.OrgID
		}
		if _, err := o.guard(ctx, c, pinChange{}, strings.Join(confirm, "")); err != nil {
			return DNSDomain{}, err
		}
	}
	d, err := o.dns.SetTileIngress(ctx, c.ID, domain, name, offered)
	unlock()
	if err != nil {
		return d, err
	}
	err = dnsErrFor(o.reconcileDNS(ctx, nil), dnscap.Normal(domain), "")
	if serr := o.sync.Sync(ctx); serr != nil {
		err = errors.Join(err, serr)
	}
	return d, err
}

// ingressUse is a non direct ingress in use and the addresses that use it.
type ingressUse struct {
	ConnectorID, Connector, Ingress string
	Kind                            string
	Hosts                           []string
	Private                         bool // no proxy ranges to ask for
	ti                              connectors.TileIngress
	ranges                          []netip.Prefix // filled by ingressRanges
}

// ingressesInUse lists the ingresses the addresses use besides direct, one
// per connection and ingress, sorted by them; the connection's TileIngress
// comes with each, for its Trusted ranges.
func (o *Orchestrator) ingressesInUse(ctx context.Context) ([]ingressUse, error) {
	if f := o.inUseErr.Load(); f != nil {
		if err := (*f)(); err != nil {
			return nil, err
		}
	}
	zones, err := o.dns.All(ctx)
	if err != nil || len(zones) == 0 {
		return nil, err
	}
	ds, err := o.domains.List(ctx)
	if err != nil {
		return nil, err
	}
	hi := domain.HostIngresses(ds)
	m := ingressMemo{}
	orgs := map[string]string{}
	var out []ingressUse
	warned := map[string]bool{}
	for _, d := range ds {
		z, ok := dnscap.ZoneOf(d.Host, zones)
		if !ok || strings.HasPrefix(d.Host, "*.") {
			continue
		}
		org, seen := orgs[d.TileID]
		if !seen {
			t, err := o.tiles.Get(ctx, d.TileID)
			if err != nil {
				return nil, err
			}
			if org, err = o.tileOrg(ctx, t); err != nil {
				return nil, err
			}
			orgs[d.TileID] = org
		}
		if !dnscap.MayUse(z, org) {
			continue
		}
		pk, err := o.pickHost(ctx, z, d, hi[d.Host], m)
		if err != nil {
			return nil, err
		}
		if pk.kindGone { // one broken connection never blocks a proxy build: this host gets no connector ranges
			if !warned[pk.conn.ID] {
				warned[pk.conn.ID] = true
				slog.Warn("proxy: connection not usable, its hosts get no connector ranges", "connection", pk.conn.ID, "zone", z.Name)
			}
			continue
		}
		if pk.Name == tileingress.Direct || pk.ti == nil { // a private pick with no connector has nothing to ask
			continue
		}
		i := slices.IndexFunc(out, func(u ingressUse) bool { return u.ConnectorID == pk.conn.ID && u.Ingress == pk.Name })
		if i < 0 {
			out = append(out, ingressUse{ConnectorID: pk.conn.ID, Connector: pk.conn.Name, Ingress: pk.Name, Kind: pk.conn.Kind, Private: pk.private, ti: pk.ti})
			i = len(out) - 1
		}
		out[i].Hosts = append(out[i].Hosts, d.Host)
	}
	slices.SortFunc(out, func(a, b ingressUse) int {
		return cmp.Or(cmp.Compare(a.ConnectorID, b.ConnectorID), cmp.Compare(a.Ingress, b.Ingress))
	})
	return out, nil
}
