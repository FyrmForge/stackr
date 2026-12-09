package service

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net/netip"
	"slices"
	"strings"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/dnscap"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tileingress"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// tileingress.go works out which ingress an address uses: the one it names,
// else its managed domain's default, else direct (leaf/tileingress holds the
// rule). The pick decides the options the address's DNS records carry.

// TileIngressChoice is one ingress an address may name.
type TileIngressChoice struct{ Name, Label, Hint string }

// TileIngressView is the ingress of one address, for the pages.
type TileIngressView struct {
	Set         string // what the address names, "" = none
	Picked      string // what applies
	Label       string // "Direct", "Cloudflare proxy"
	Why         string // "From vulpe.dev.", "Name is too deep for the certificate."
	Choices     []TileIngressChoice
	ConnectorID string // the connection that carries it, set when Picked is not direct
	Connector   string // its label, for the map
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
}

// ingressMemo opens each connection once per call, by connector id.
type ingressMemo map[string]zoneIngress

func (o *Orchestrator) zoneIngress(ctx context.Context, z store.DNSDomain, m ingressMemo) (zoneIngress, error) {
	if v, ok := m[z.ConnectorID]; ok {
		return v, nil
	}
	c, err := o.conns.Of(ctx, z.OrgID, z.ConnectorID)
	var v zoneIngress
	if _, ok := o.kinds.Get(c.Kind); err == nil && !ok {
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

// pickIngress is the ingress host uses in managed domain z: explicit is
// what the address names. A name the connection no longer offers, a wildcard
// host (no records) and a domain with no ingress capability are direct.
func (o *Orchestrator) pickIngress(ctx context.Context, z store.DNSDomain, host, explicit string, m ingressMemo) (ingressPick, error) {
	v, err := o.zoneIngress(ctx, z, m)
	if err != nil {
		return ingressPick{}, err
	}
	direct := ingressPick{Picked: tileingress.Picked{Name: tileingress.Direct}, zoneIngress: v}
	if v.ti == nil || strings.HasPrefix(host, "*.") {
		return direct, nil
	}
	offered := v.offered()
	pk := tileingress.Pick(explicit, host, tileingress.Zone{Name: z.Name, Default: z.TileIngress}, offered)
	if pk.Name != tileingress.Direct && !slices.ContainsFunc(offered, func(i connectors.Ingress) bool { return i.Name == pk.Name }) {
		return direct, nil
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
	pk, err := o.pickIngress(ctx, z, d.Host, explicit, m)
	if err != nil || pk.Name == tileingress.Direct {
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
		return ingressPick{Picked: tileingress.Picked{Name: tileingress.Direct, Why: needsPublicWhy}, zoneIngress: pk.zoneIngress}, nil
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
			offered := pk.offered()
			v.Picked, v.Why = pk.Name, pk.Why
			if i := slices.IndexFunc(offered, func(i connectors.Ingress) bool { return i.Name == pk.Name }); i >= 0 {
				v.Label = cmp.Or(offered[i].Label, pk.Name)
			}
			if pk.Name != tileingress.Direct {
				v.ConnectorID, v.Connector = pk.conn.ID, pk.conn.Name
			}
			if len(offered) > 0 {
				v.Choices = append(v.Choices, TileIngressChoice{Name: tileingress.Direct, Label: "Direct"})
				for _, i := range offered {
					v.Choices = append(v.Choices, TileIngressChoice{Name: i.Name, Label: i.Label, Hint: i.Hint})
				}
			}
		}
		out[d.ID] = v
	}
	return out, nil
}

// CheckTileIngress refuses a name host may not use: not offered by the
// managed domain's connection (the refusal lists the ones that are), or too
// deep for it. "" and direct pass.
func (o *Orchestrator) CheckTileIngress(ctx context.Context, orgID, host, name string) error {
	name = normIngress(name)
	if name == "" || name == tileingress.Direct {
		return nil
	}
	z, ok, err := o.managedZone(ctx, orgID, host)
	if err != nil {
		return err
	}
	if !ok {
		return tileingress.Check(name, host, tileingress.Zone{}, nil)
	}
	v, err := o.zoneIngress(ctx, z, ingressMemo{})
	if err != nil {
		return err
	}
	return tileingress.Check(name, host, tileingress.Zone{Name: z.Name, Default: z.TileIngress}, v.offered())
}

// EffectiveIngress is the ingress an address of org's uses when it names
// explicit ("" = its managed domain's default): "direct" or the name.
func (o *Orchestrator) EffectiveIngress(ctx context.Context, orgID, host, explicit string) (string, error) {
	z, ok, err := o.managedZone(ctx, orgID, host)
	if _, conflict := errs.IsConflict(err); conflict || (err == nil && !ok) {
		return tileingress.Direct, nil
	}
	if err != nil {
		return "", err
	}
	pk, err := o.pickIngress(ctx, z, host, normIngress(explicit), ingressMemo{})
	return pk.Name, err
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
	v, err := o.zoneIngress(ctx, z, ingressMemo{})
	if err != nil {
		return err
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
func (o *Orchestrator) SetDomainTileIngress(ctx context.Context, id, name string) (Domain, error) {
	d, err := o.domains.Get(ctx, id)
	if err != nil {
		return d, err
	}
	s, err := specOf(d)
	if err != nil {
		return d, err
	}
	s.TileIngress = normIngress(name)
	return o.UpdateDomain(ctx, id, s)
}

// SetDNSDomainTileIngress sets the default ingress of managed domain on
// connector connectorID ("" = direct). The records and the proxy follow; the
// default is saved even when a provider refuses the records.
func (o *Orchestrator) SetDNSDomainTileIngress(ctx context.Context, orgID *string, connectorID, domain, name string) (DNSDomain, error) {
	c, p, err := o.dnsAccount(ctx, orgID, connectorID)
	if err != nil {
		return DNSDomain{}, err
	}
	var offered []connectors.Ingress
	if ti, ok := connectors.TileIngressOf(p); ok {
		offered = ti.Ingresses()
	}
	name = normIngress(name)
	if err := tileingress.Check(name, dnscap.Normal(domain), tileingress.Zone{Name: dnscap.Normal(domain)}, offered); err != nil {
		return DNSDomain{}, err
	}
	if ti, ok := p.(connectors.TileIngress); ok {
		if err := o.checkIngressLock(ctx, ti, name); err != nil {
			return DNSDomain{}, err
		}
	}
	if name == tileingress.Direct {
		name = ""
	}
	d, err := o.dns.SetTileIngress(ctx, c.ID, domain, name, offered)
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
		if pk.Name == tileingress.Direct {
			continue
		}
		i := slices.IndexFunc(out, func(u ingressUse) bool { return u.ConnectorID == pk.conn.ID && u.Ingress == pk.Name })
		if i < 0 {
			out = append(out, ingressUse{ConnectorID: pk.conn.ID, Connector: pk.conn.Name, Ingress: pk.Name, Kind: pk.conn.Kind, ti: pk.ti})
			i = len(out) - 1
		}
		out[i].Hosts = append(out[i].Hosts, d.Host)
	}
	slices.SortFunc(out, func(a, b ingressUse) int {
		return cmp.Or(cmp.Compare(a.ConnectorID, b.ConnectorID), cmp.Compare(a.Ingress, b.Ingress))
	})
	return out, nil
}
