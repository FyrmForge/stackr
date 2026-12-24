package service

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net/netip"
	"slices"
	"strings"

	"github.com/libdns/libdns"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connector"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/dnscap"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domainres"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// dns.go holds the DNS capability's verbs, on any connection whose kind
// offers it. orgID nil is the server's own connection (admin), else an
// org's (owner). The account's secrets never leave the service: rows come
// back with settings stripped.

// Domain states.
const (
	DNSManaged     = dnscap.Managed
	DNSNotManaged  = dnscap.NotManaged
	DNSElsewhere   = dnscap.Elsewhere
	DNSTaken       = dnscap.Taken
	DNSUnavailable = dnscap.Unavailable
)

// DNSDomain is a domain on a DNS connector's account and its state.
type DNSDomain = dnscap.Domain

// DNSRef is one record in a zone: Name relative to it, "@" the apex.
type DNSRef = dnscap.Ref

// serverIPv4 is the controller's public IPv4, the address a DNS provider
// sees the API calls come from: nodeAddress's (its own, else the one the
// address watch found behind NAT), else what an outside worker sees (the
// cluster map's Public). "" when none is known (a single box behind NAT: the admin types the
// router's address).
func (o *Orchestrator) serverIPv4(ctx context.Context) string {
	id, err := o.controllerID(ctx)
	if err != nil {
		return ""
	}
	if v4, _, _, err := o.nodeAddrs(ctx, id); err == nil && v4.IsValid() {
		return v4.String()
	}
	if o.mesh == nil {
		return ""
	}
	m, err := o.ClusterMap(ctx)
	if err != nil {
		return ""
	}
	return natIPv4(m, id) // until the address watch has found one
}

// natIPv4 is the public IPv4 nodes outside see node id's network's packets
// come from; "" when none has seen it.
func natIPv4(m ClusterMap, id string) string {
	i := slices.IndexFunc(m.Nodes, func(n ClusterNode) bool { return n.ID == id })
	if i < 0 || m.Nodes[i].Net == "" {
		return ""
	}
	for _, c := range m.Networks {
		if a, err := netip.ParseAddr(c.Public); c.ID == m.Nodes[i].Net && err == nil && a.Is4() {
			return a.String()
		}
	}
	return ""
}

// DNSConnectors is orgID's DNS connectors (nil = the server's).
func (o *Orchestrator) DNSConnectors(ctx context.Context, orgID *string) ([]Connector, error) {
	return o.conns.ListOf(ctx, orgID, CapDNS, false)
}

// DNSManaged is how many domains each of orgID's DNS connectors manages
// (nil = the server's), by connector id. No provider call.
func (o *Orchestrator) DNSManaged(ctx context.Context, orgID *string) (map[string]int, error) {
	cs, err := o.DNSConnectors(ctx, orgID)
	if err != nil {
		return nil, err
	}
	out := make(map[string]int, len(cs))
	for _, c := range cs {
		if out[c.ID], err = o.dns.Managed(ctx, c.ID); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// dnsAccount is DNS connector id of orgID, settings stripped, and its
// provider.
func (o *Orchestrator) dnsAccount(ctx context.Context, orgID *string, id string) (Connector, dnscap.Provider, error) {
	return o.dnsAccountAs(ctx, orgID, id, orgID == nil) // a server admin's verb: errors name the node
}

// dnsAccountAs is dnsAccount; named: a failed call through the connection's
// node names it. The shared paths (the sync, an org's tile) never do.
func (o *Orchestrator) dnsAccountAs(ctx context.Context, orgID *string, id string, named bool) (Connector, dnscap.Provider, error) {
	c, err := o.conns.Of(ctx, orgID, id)
	if err != nil {
		return c, nil, err
	}
	if !connector.Has(c, CapDNS) {
		return c, nil, errs.ErrNotFound
	}
	p, err := o.dnsOfAs(c, named)
	c.Settings = ""
	return c, p, err
}

// dnsAccountLoose is dnsAccount for a clean up: a connection that cannot be
// opened comes back with no provider, so its domains can still be forgotten.
// The provider side of that clean up is skipped; its records stay at the
// provider and the log says so.
func (o *Orchestrator) dnsAccountLoose(ctx context.Context, orgID *string, id string) (Connector, dnscap.Provider, error) {
	c, err := o.conns.Of(ctx, orgID, id)
	if err != nil {
		return c, nil, err
	}
	if !connector.Has(c, CapDNS) {
		return c, nil, errs.ErrNotFound
	}
	p, err := o.dnsOf(c)
	c.Settings = ""
	if err != nil {
		slog.Warn("dns: connection cannot be opened, its records at the provider are left as they are", "connection", c.ID, "err", err)
		return c, nil, nil
	}
	return c, p, nil
}

// DNSDomains is every domain on connector id's account: managed, not
// managed, or DNS elsewhere.
func (o *Orchestrator) DNSDomains(ctx context.Context, orgID *string, id string) ([]DNSDomain, error) {
	c, p, err := o.dnsAccount(ctx, orgID, id)
	if err != nil {
		return nil, err
	}
	ds, err := o.dns.Domains(ctx, c.ID, p, orgID)
	o.failed(ctx, c.ID, err)
	return ds, err
}

// ManageDNSDomain makes stackr manage domain, or sets who may use a managed
// one: on a server connector the orgs in orgIDs, or every org when none.
func (o *Orchestrator) ManageDNSDomain(ctx context.Context, orgID *string, id, domain string, orgIDs []string) (DNSDomain, error) {
	return o.ManageDNSDomainAdopting(ctx, orgID, id, domain, "", orgIDs, nil)
}

// ManageDNSDomainAdopting is ManageDNSDomain that also adopts the records in
// adopt: ones PlanManageDNSDomain listed, already in the zone and pointing
// at our nodes. Anything else in adopt is ignored. under is the name stackr
// manages at and under ("" = the whole domain); a managed domain keeps the
// one it was managed with.
func (o *Orchestrator) ManageDNSDomainAdopting(ctx context.Context, orgID *string, id, domain, under string, orgIDs []string, adopt []DNSRef, confirm ...string) (out DNSDomain, err error) {
	return o.manageDNSDomain(ctx, orgID, id, domain, under, orgIDs, adopt, false, confirm...)
}

func (o *Orchestrator) manageDNSDomain(ctx context.Context, orgID *string, id, domain, under string, orgIDs []string, adopt []DNSRef, newOnly bool, confirm ...string) (out DNSDomain, err error) {
	domain, under, err = plainNames(domain, under)
	if err != nil {
		return DNSDomain{}, err
	}
	c, p, err := o.dnsAccount(ctx, orgID, id)
	if err != nil {
		return DNSDomain{}, err
	}
	// one manage of a zone on a connection at a time, from the first read of
	// its row to the end: a second one would read "not there" too, then find
	// the first one's row and take it back when a later step fails
	if _, running := o.managing.LoadOrStore(c.ID+" "+domain, true); running {
		if o.needsProof(c.Kind) {
			return DNSDomain{}, errs.Conflictf("A check for %s is already running.", domain)
		}
		return DNSDomain{}, errs.Conflictf("A change to %s is already running.", domain)
	}
	defer o.managing.Delete(c.ID + " " + domain)
	rows, err := o.dns.ByConnector(ctx, c.ID)
	if err != nil {
		return DNSDomain{}, err
	}
	exists := false
	if i := slices.IndexFunc(rows, func(r store.DNSDomain) bool { return r.Name == domain }); i >= 0 {
		if newOnly {
			return DNSDomain{}, errs.Conflictf("%s is already managed. Review DNS again.", domain)
		}
		defer o.rowLock(rows[i].ID)() // managed already: who may use it changes, not under a rescope
		// an unmanage holds this lock too: read again, since the row may have
		// gone while this waited, and it must never come back without a proof
		again, err := o.dns.ByConnector(ctx, c.ID)
		if err != nil {
			return DNSDomain{}, err
		}
		if !slices.ContainsFunc(again, func(r store.DNSDomain) bool { return r.ID == rows[i].ID }) {
			return DNSDomain{}, errs.Conflictf("%s was just unmanaged. Try again.", domain)
		}
		exists = true
	}
	scope, err := o.scopeOf(ctx, c.ID, domain, under)
	if err != nil {
		return DNSDomain{}, err
	}
	orgIDs = slices.Compact(slices.Sorted(slices.Values(orgIDs)))
	for _, oid := range orgIDs {
		if _, err := o.orgs.Get(ctx, oid); errors.Is(err, errs.ErrNotFound) {
			return DNSDomain{}, errs.Invalidf("org_ids", "No organization %q", oid)
		} else if err != nil {
			return DNSDomain{}, err
		}
	}
	unlock := func() {}
	defer func() { unlock() }()
	if exists {
		unlock = o.lockIngress()
		// who may use a managed domain changes: hosts of an org that may not
		// anymore fall out of its default
		row := rows[slices.IndexFunc(rows, func(r store.DNSDomain) bool { return r.Name == domain })]
		row.ShareAll, row.OrgIDs = len(orgIDs) == 0 && c.OrgID == nil, store.StringList(orgIDs)
		ch := hostChange{ZoneEdit: map[string]store.DNSDomain{row.ID: row}}
		if c.OrgID != nil {
			ch.OrgID = *c.OrgID
		}
		if _, err := o.guard(ctx, ch, pinChange{}, strings.Join(confirm, "")); err != nil {
			return DNSDomain{}, err
		}
	}
	res, made, err := o.managedResource(ctx, c.OrgID, cmp.Or(scope, domain))
	if err != nil {
		return DNSDomain{}, err
	}
	var recheck func(context.Context) error
	if !exists && o.needsProof(c.Kind) {
		if err := o.proveNew(ctx, c, p, domain, cmp.Or(scope, domain)); err != nil {
			return DNSDomain{}, err
		}
		// the proof took a while: the rule is read again with the insert as one step
		recheck = func(ctx context.Context) error { return o.dnsOverlap(ctx, c.OrgID, domain, cmp.Or(scope, domain)) }
	}
	d, created, err := o.dns.Manage(ctx, c.ID, c.OrgID, p, domain, under, orgIDs, recheck)
	unlock()
	if err != nil {
		return d, err
	}
	var linked *DomainResource // the resource this call made
	if created {
		defer func() { // a failed step leaves no row of this call behind
			if err != nil {
				o.undoManage(context.WithoutCancel(ctx), c, p, d.Name, linked)
			}
		}()
	}
	o.refreshFacts(ctx, c.ID, c.OrgID, c.Name, p)
	if len(adopt) > 0 { // before the sync: the records are stackr's by then
		plan, err := o.planManage(ctx, c, p, domain, d.Scope, orgIDs)
		if err != nil {
			return d, err
		}
		var take, eligible []DNSRef
		for _, a := range plan.Adopt {
			eligible = append(eligible, a.DNSRef)
			if slices.Contains(adopt, a.DNSRef) {
				take = append(take, a.DNSRef)
			}
		}
		if err := o.dns.Adopt(ctx, c.ID, d.Name, take, p, eligible...); err != nil {
			return d, err
		}
	}
	if !made {
		o.dnsChanged(ctx)
		return d, nil
	}
	r, err := o.domainres.Adopt(ctx, res, ownerOf(DomainResource{OrgID: c.OrgID}), nil)
	if err != nil {
		return d, err
	}
	linked = &r
	if err := o.dns.Linked(ctx, c.ID, domain, r.ID); err != nil {
		return d, err
	}
	o.dnsChanged(ctx)
	return d, nil
}

// undoManage takes back the row a manage made and the records it adopted,
// best effort: the caller already has an error to give.
func (o *Orchestrator) undoManage(ctx context.Context, c Connector, p dnscap.Provider, name string, res *DomainResource) {
	if err := o.dns.Forget(ctx, c.ID, p, name, nil); err != nil {
		slog.Warn("dns: records of a refused manage not forgotten", "zone", name, "err", err)
	}
	if _, err := o.dns.Unmanage(ctx, c.ID, name); err != nil {
		slog.Warn("dns: row of a refused manage not removed", "zone", name, "err", err)
	}
	if res != nil {
		if err := o.domainres.Delete(ctx, *res, 0); err != nil {
			slog.Warn("dns: resource of a refused manage not removed", "zone", name, "err", err)
		}
	}
}

// plainNames is domain and under ("" stays "") as one plain host name each:
// the form every step below uses, so no step sees another spelling of it.
func plainNames(domain, under string) (string, string, error) {
	d, err := dnscap.Host(domain)
	if err != nil {
		return "", "", err
	}
	if under == "" {
		return d, "", nil
	}
	u, err := dnscap.Host(under)
	if err != nil {
		return "", "", errs.Invalidf("under", "That is not a plain domain name.")
	}
	return d, u, nil
}

// scopeOf is the scope a manage of domain through connector id works with:
// a managed domain's own, else under checked ("" = the whole domain).
func (o *Orchestrator) scopeOf(ctx context.Context, id, domain, under string) (string, error) {
	rows, err := o.dns.ByConnector(ctx, id)
	if err != nil {
		return "", err
	}
	if i := slices.IndexFunc(rows, func(r store.DNSDomain) bool { return r.Name == dnscap.Normal(domain) }); i >= 0 && under == "" {
		return rows[i].Scope, nil
	}
	return dnscap.Scope(domain, under)
}

// dnsChanged pushes the proxy config after the managed domains changed: its
// wildcard certificates follow them.
func (o *Orchestrator) dnsChanged(ctx context.Context) {
	if err := o.sync.Sync(ctx); err != nil {
		slog.Warn("proxy: push after a managed domain change", "err", err) // the periodic sync repairs it
	}
}

// managedResource is the domain resource a managed domain stands for. The
// host may already be one at the connector's level (the server's root for a
// server connector, the org's own row for an org connector): that row is
// used as is. Anywhere else is refused. made: none yet, res is the row to
// make (instance level for a server connector, org level for an org's).
func (o *Orchestrator) managedResource(ctx context.Context, orgID *string, domain string) (res domainres.Spec, made bool, err error) {
	host := dnscap.Normal(domain)
	all, err := o.domainres.ListAll(ctx)
	if err != nil {
		return res, false, err
	}
	res = domainres.Spec{Level: domainres.Instance, Host: host}
	if orgID != nil {
		res = domainres.Spec{Level: domainres.Org, OwnerID: *orgID, Host: host}
	}
	i := slices.IndexFunc(all, func(r DomainResource) bool { return r.Host == host })
	if i < 0 {
		return res, true, nil
	}
	r := all[i]
	mine := r.Level == res.Level && (orgID == nil || r.OrgID != nil && *r.OrgID == *orgID)
	if !mine {
		if orgID != nil { // an org is not told whose it is
			return res, false, errs.Conflictf(dnscap.NotAvailable)
		}
		return res, false, errs.Conflictf("%s is already a domain resource of another level or organization", host)
	}
	return res, false, nil
}

// UnmanageDNSDomain stops managing domain: refused while tiles use it
// (the error names them); else the records stackr made are deleted, then
// the domain is forgotten.
func (o *Orchestrator) UnmanageDNSDomain(ctx context.Context, orgID *string, id, domain string) error {
	_, err := o.UnmanageDNSDomainNoted(ctx, orgID, id, domain)
	return err
}

// LeftAtProvider is what a person is told when a clean up could not reach the
// provider's side of it.
const LeftAtProvider = "Records at the provider were left as they are."

// UnmanageDNSDomainNoted is UnmanageDNSDomain that also returns a sentence
// for the person when the provider's records were not touched.
func (o *Orchestrator) UnmanageDNSDomainNoted(ctx context.Context, orgID *string, id, domain string) (string, error) {
	c, p, err := o.dnsAccountLoose(ctx, orgID, id)
	if err != nil {
		return "", err
	}
	if err := o.forgetDomain(ctx, c, p, domain); err != nil {
		return "", err
	}
	o.dnsChanged(ctx)
	if p == nil {
		return LeftAtProvider, nil
	}
	return "", nil
}

// TakeOverDNSDomain switches domain to the provider's own DNS; confirm is
// the domain typed out.
func (o *Orchestrator) TakeOverDNSDomain(ctx context.Context, orgID *string, id, domain, confirm string) error {
	domain, err := dnscap.Host(domain)
	if err != nil {
		return err
	}
	c, p, err := o.dnsAccount(ctx, orgID, id)
	if err != nil {
		return err
	}
	if err := o.touchesOthers(ctx, c, domain, ""); err != nil {
		return err
	}
	return o.dns.TakeOver(ctx, c.ID, p, o.label(c.Kind), domain, confirm)
}

// forgetAll unmanages every domain DNS connector c manages, each as
// UnmanageDNSDomain does: what removing it does first. Refused while a tile
// uses any of them.
func (o *Orchestrator) forgetAll(ctx context.Context, c store.Connector) error {
	p, err := o.dnsOf(c)
	if err != nil {
		slog.Warn("dns: connection cannot be opened, its records at the provider are left as they are", "connection", c.ID, "err", err)
		p = nil
	}
	ds, err := o.dns.ByConnector(ctx, c.ID)
	if err != nil {
		return err
	}
	var users []Usage
	for _, d := range ds {
		u, err := o.domainUsers(ctx, dnscap.Under(d), c.OrgID)
		if err != nil {
			return err
		}
		users = append(users, u...)
	}
	if len(users) > 0 {
		return &InUse{Msg: "The connector's domains are in use by", Tail: ". Remove those domains first", Usages: users}
	}
	for _, d := range ds {
		if err := o.forgetDomain(ctx, c, p, d.Name); err != nil {
			return err
		}
	}
	return nil
}

// UsableDNSDomains is the managed domains orgID may put tiles under: its
// own connectors', and the server connectors' shared with it.
func (o *Orchestrator) UsableDNSDomains(ctx context.Context, orgID string) ([]string, error) {
	rows, err := o.dns.Usable(ctx, orgID)
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, dnscap.Under(r)) // a scoped domain's tiles sit under its scope
	}
	return out, err
}

// DNSWrite is a record stackr will write when it manages a domain, for a
// host a tile already uses.
type DNSWrite struct {
	Host  string `json:"host"`
	Type  string `json:"type"`
	Value string `json:"value"`
}

// DNSAdopt is a record already in the zone that points at one of our
// nodes. Serves: a tile uses its host, so it starts ticked.
type DNSAdopt struct {
	DNSRef
	Host   string `json:"host"`
	Serves bool   `json:"serves"`
}

// DNSConflict is an existing record that prevents an address write.
type DNSConflict struct {
	DNSWrite
	Serves bool `json:"serves"`
}

// DNSManagePlan is what managing a domain does: the records stackr writes,
// those it may adopt, in-scope conflicts, and those outside the scope it never
// touches. Scope is the name managed ("" = the whole domain).
type DNSManagePlan struct {
	review    dnscap.Review
	Scope     string        `json:"scope,omitempty"`
	Writes    []DNSWrite    `json:"writes"`
	Conflicts []DNSConflict `json:"conflicts"`
	Adopt     []DNSAdopt    `json:"adopt"`
	LeftAlone []DNSWrite    `json:"left_alone"`
}

// PlanManageDNSDomain is what ManageDNSDomain would write now and what it
// may adopt, for the confirm that comes first. under and orgIDs are what
// to manage and who may use it, as ManageDNSDomainAdopting takes them.
// Wildcards and records pointing anywhere but our nodes are never adopted.
func (o *Orchestrator) PlanManageDNSDomain(ctx context.Context, orgID *string, id, domain, under string, orgIDs []string) (DNSManagePlan, error) {
	domain, under, err := plainNames(domain, under)
	if err != nil {
		return DNSManagePlan{}, err
	}
	c, p, err := o.dnsAccount(ctx, orgID, id)
	if err != nil {
		return DNSManagePlan{}, err
	}
	scope, err := o.scopeOf(ctx, c.ID, domain, under)
	if err != nil {
		return DNSManagePlan{}, err
	}
	rows, err := o.dns.ByConnector(ctx, c.ID)
	if err != nil {
		return DNSManagePlan{}, err
	}
	if !slices.ContainsFunc(rows, func(r store.DNSDomain) bool { return r.Name == domain }) {
		if err := o.touchesOthers(ctx, c, domain, scope); err != nil {
			return DNSManagePlan{}, err // before any call to the connector
		}
	}
	return o.planManage(ctx, c, p, domain, scope, slices.Sorted(slices.Values(orgIDs)))
}

// nodeIPs is every address our nodes' records point at.
func (o *Orchestrator) nodeIPs(ctx context.Context) (map[string]bool, error) {
	ns, err := o.store.Nodes.List(ctx)
	if err != nil {
		return nil, err
	}
	ips := map[string]bool{}
	for _, n := range ns {
		v4, v6, _, err := o.nodeAddrs(ctx, n.ID)
		if err != nil {
			return nil, err
		}
		for _, a := range []netip.Addr{v4, v6} {
			if a.IsValid() {
				ips[a.String()] = true
			}
		}
	}
	return ips, nil
}

func (o *Orchestrator) planManage(ctx context.Context, c Connector, p dnscap.Provider, domain, scope string, orgIDs []string) (DNSManagePlan, error) {
	// the zone as it will be managed: who may use it decides whose tiles count
	z := store.DNSDomain{ConnectorID: c.ID, Name: dnscap.Normal(domain), OrgID: c.OrgID, ShareAll: c.OrgID == nil && len(orgIDs) == 0, OrgIDs: orgIDs, Scope: scope}
	return o.planZone(ctx, p, z)
}

// planZone is planManage for z, the managed domain row as it will be.
func (o *Orchestrator) planZone(ctx context.Context, p dnscap.Provider, z store.DNSDomain) (DNSManagePlan, error) {
	zone, scope := z.Name, z.Scope
	all, err := o.dns.Live(ctx, z.ConnectorID, p, zone)
	if err != nil {
		return DNSManagePlan{}, err
	}
	live := dnscap.Addresses(all)
	rows, err := o.dns.Records(ctx)
	if err != nil {
		return DNSManagePlan{}, err
	}
	ips, err := o.nodeIPs(ctx)
	if err != nil {
		return DNSManagePlan{}, err
	}
	hosts, wants, err := o.zoneWants(ctx, z)
	if err != nil {
		return DNSManagePlan{}, err
	}
	plan := DNSManagePlan{Scope: scope, Writes: []DNSWrite{}, Adopt: []DNSAdopt{}, LeftAlone: []DNSWrite{}, Conflicts: []DNSConflict{}} // the API schema requires the arrays
	for _, r := range all {
		if !dnscap.InScope(z, r.Name) {
			plan.LeftAlone = append(plan.LeftAlone, DNSWrite{Host: zoneHost(r.Name, zone), Type: r.Type, Value: dnscap.DisplayValue(r)})
		}
	}
	live = slices.DeleteFunc(live, func(r libdns.RR) bool { return !dnscap.InScope(z, r.Name) })
	adoptable, conflicts := dnscap.Classify(live, rows, zone, ips)
	for _, r := range conflicts {
		plan.Conflicts = append(plan.Conflicts, DNSConflict{DNSWrite: DNSWrite{Host: zoneHost(r.Name, zone), Type: r.Type, Value: dnscap.DisplayValue(r)}, Serves: hosts[strings.ToLower(r.Name)]})
	}
	// A takeover requires a concrete public tile target. Include every
	// address at a mixed name, even one already pointing at our node.
	replacing := map[string]bool{}
	for _, w := range wants {
		if w.Kind == store.RecordName || !slices.ContainsFunc(conflicts, func(r libdns.RR) bool { return strings.EqualFold(r.Name, w.Name) }) {
			continue
		}
		replacing[strings.ToLower(w.Name)] = true
		ref := DNSRef{Name: w.Name, Type: w.Type, Value: w.Value}
		if !slices.Contains(plan.review.After, ref) {
			plan.review.After = append(plan.review.After, ref)
		}
	}
	for _, r := range live {
		if replacing[strings.ToLower(r.Name)] {
			plan.review.Before = append(plan.review.Before, r)
		}
	}
	for _, a := range adoptable {
		plan.Adopt = append(plan.Adopt, DNSAdopt{DNSRef: a, Host: zoneHost(a.Name, zone), Serves: hosts[strings.ToLower(a.Name)]})
	}
	for _, w := range wants {
		at := func(r libdns.RR) bool { return strings.EqualFold(r.Name, w.Name) }
		if slices.ContainsFunc(live, func(r libdns.RR) bool { return at(r) && r.Type == w.Type && r.Data == w.Value }) {
			continue // there already: an adoptable record, or stackr's own
		}
		// a record that blocks the name and is not ours to adopt is the
		// Replace question when the host is attached, not a write
		if slices.ContainsFunc(live, func(r libdns.RR) bool {
			return at(r) && !slices.ContainsFunc(adoptable, func(a dnscap.Ref) bool {
				return strings.EqualFold(a.Name, r.Name) && a.Type == r.Type && a.Value == r.Data
			})
		}) {
			continue
		}
		plan.Writes = append(plan.Writes, DNSWrite{Host: zoneHost(w.Name, zone), Type: w.Type, Value: w.Value})
	}
	return plan, nil
}

func zoneHost(name, zone string) string {
	if name == "@" {
		return zone
	}
	return name + "." + zone
}

// PlanAdoptDNSHost is the existing records host would meet in a managed
// domain orgID may use when a tile domain is added for it: ones pointing
// at our nodes, which stackr may adopt instead of refusing the host. None
// when host is in no managed domain, nothing there points at us, or a
// record pointing elsewhere is there too (that keeps the Replace question).
func (o *Orchestrator) PlanAdoptDNSHost(ctx context.Context, orgID, host string) ([]DNSAdopt, error) {
	z, ok, err := o.managedZone(ctx, orgID, host)
	if err != nil || !ok {
		return nil, err
	}
	a, err := o.dnsAccounts(ctx, z.ConnectorID, z.OrgID)
	if err != nil {
		return nil, err
	}
	live, err := o.dns.Existing(ctx, z.ConnectorID, a, z.Name)
	if err != nil {
		return nil, err
	}
	rows, err := o.dns.Records(ctx)
	if err != nil {
		return nil, err
	}
	ips, err := o.nodeIPs(ctx)
	if err != nil {
		return nil, err
	}
	name := dnscap.Name(host, z.Name)
	var out []DNSAdopt
	eligible, _ := dnscap.Classify(live, rows, z.Name, ips)
	for _, r := range eligible {
		if strings.EqualFold(r.Name, name) {
			out = append(out, DNSAdopt{DNSRef: r, Host: dnscap.Normal(host), Serves: true})
		}
	}
	return out, nil
}

// AdoptDNSHost adopts the records PlanAdoptDNSHost lists for host: the
// answer to its one-row question. The caller attaches the domain after.
func (o *Orchestrator) AdoptDNSHost(ctx context.Context, orgID, host string) error {
	rs, err := o.PlanAdoptDNSHost(ctx, orgID, host)
	if err != nil || len(rs) == 0 {
		return err
	}
	z, _, err := o.managedZone(ctx, orgID, host)
	if err != nil {
		return err
	}
	refs := make([]DNSRef, len(rs))
	for i, r := range rs {
		refs[i] = r.DNSRef
	}
	p, err := o.dnsAccounts(ctx, z.ConnectorID, z.OrgID)
	if err != nil {
		return err
	}
	return o.dns.Adopt(ctx, z.ConnectorID, z.Name, refs, p)
}

// DNSSuggestion is a manage the Domains list offers: Host, the panel
// address (Panel) or the root domain for tiles, sits on Domain, a domain
// of the account stackr does not manage yet. Sub is Host relative to
// Domain, "" when Host is the domain itself.
type DNSSuggestion struct {
	Domain, Host, Sub string
	Panel             bool
}

// DNSSuggestions is what ds, a server connector's domain list, suggests
// managing: one per domain the panel address or the root for tiles sits
// on. When both sit there, the one covering the other is managed; two
// apart suggest the panel's. An org's connector suggests nothing: both
// are the server's.
func (o *Orchestrator) DNSSuggestions(ctx context.Context, orgID *string, ds []DNSDomain) []DNSSuggestion {
	if orgID != nil {
		return nil
	}
	panel := o.panelDomain(ctx)
	root, _ := o.settings.Get(ctx, "root_domain")
	root = strings.TrimPrefix(dnscap.Normal(root), "*.")
	var out []DNSSuggestion
	for _, d := range ds {
		if d.State != DNSNotManaged { // managed here or through another connector: nothing to offer
			continue
		}
		p, r := panel != "" && dnscap.Name(panel, d.Name) != "", root != "" && dnscap.Name(root, d.Name) != ""
		s := DNSSuggestion{Domain: d.Name, Host: panel, Panel: true}
		switch {
		case p && r && dnscap.Name(panel, root) != "": // the panel under the root
			s = DNSSuggestion{Domain: d.Name, Host: root}
		case r && !p:
			s = DNSSuggestion{Domain: d.Name, Host: root}
		case !p:
			continue
		}
		if s.Sub = dnscap.Name(s.Host, d.Name); s.Sub == "@" {
			s.Sub = ""
		}
		out = append(out, s)
	}
	return out
}
