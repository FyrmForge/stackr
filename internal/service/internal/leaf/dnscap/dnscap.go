// Package dnscap is the DNS capability's stackr side: dns_domains, the
// domains of a DNS connection's account that stackr manages, the records it
// made (records.go), and every provider call on a zone behind one
// process-wide lock. The provider (connectors.DNS, opened from the
// connector row by the service) comes in as an argument.
package dnscap

import (
	"cmp"
	"context"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/libdns/libdns"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// Provider is one DNS account; Zone a domain on it.
type (
	Provider = connectors.DNS
	Zone     = connectors.Zone
)

// readZone is zone's records and why it takes no MX ("" = it does, the
// only answer from a provider without a mail setting). Call it on the
// raw provider: Locked hides connectors.MailDNS.
func readZone(ctx context.Context, p Provider, zone string) ([]libdns.Record, string, error) {
	if m, ok := connectors.MailOf(p); ok {
		return m.GetMail(ctx, zone)
	}
	live, err := p.Get(ctx, zone)
	return live, "", err
}

// Normal is a domain as stored: lower case, no trailing dot.
func Normal(d string) string { return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(d), ".")) }

var hostLabel = regexp.MustCompile(`^[a-z0-9_-]{1,63}$`)

// Host is d as a plain host name, as stored: Normal's form whose labels are
// lower case letters, digits, dashes and underscores, none empty. Anything
// else, a doubled or spaced trailing dot included, is an Invalid on domain.
// Every name a request brings is passed through it once, and that value is
// the only one used after.
func Host(d string) (string, error) {
	n := Normal(d)
	if n == "" || len(n) > 253 || Normal(n) != n {
		return "", errs.Invalidf("domain", "That is not a plain domain name.")
	}
	for _, l := range strings.Split(n, ".") {
		if !hostLabel.MatchString(l) {
			return "", errs.Invalidf("domain", "That is not a plain domain name.")
		}
	}
	return n, nil
}

// Domain states in a connector's list.
const (
	Managed    = "managed"
	NotManaged = "not_managed"
	Elsewhere  = "dns_elsewhere"
	// Taken is a domain managed through another connector: not this
	// one's to manage.
	Taken = "managed_elsewhere"
	// Unavailable is a name another owner's connection manages, told to
	// someone who is not that owner: it says no more than that.
	Unavailable = "not_available"
)

// Domain is a domain on a connector's account as its manager sees it.
// ShareAll and OrgIDs: who may use a managed domain of a server connector.
// Scope: the name stackr manages at and under; "" = the whole domain.
type Domain struct {
	Name     string   `json:"name"`
	State    string   `json:"state"`
	ShareAll bool     `json:"share_all"`
	OrgIDs   []string `json:"org_ids"`
	Scope    string   `json:"scope,omitempty"`
	// TileIngress is the domain's default ingress ("" = direct), Ingresses
	// what its connection offers besides direct, Facts what it last reported.
	TileIngress string               `json:"tile_ingress"`
	Ingresses   []connectors.Ingress `json:"-"`
	Facts       store.Facts          `json:"facts,omitempty"`
}

// Under is the name managed domain d covers: its scope, else the domain.
func Under(d store.DNSDomain) string { return cmp.Or(d.Scope, d.Name) }

var labelRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// Scope is the scope a manage asks for on zone, as stored: "" for the
// whole domain (none given, or the domain itself). A name outside zone or
// not a plain host name is an Invalid on under.
func Scope(zone, scope string) (string, error) {
	zone, scope = Normal(zone), Normal(scope)
	if scope == "" || scope == zone {
		return "", nil
	}
	sub, ok := strings.CutSuffix(scope, "."+zone)
	if !ok {
		return "", errs.Invalidf("under", "%s is not under %s.", scope, zone)
	}
	for _, l := range strings.Split(sub, ".") {
		if !labelRE.MatchString(l) {
			return "", errs.Invalidf("under", "Use letters, digits and dashes, dot between names.")
		}
	}
	return scope, nil
}

type Leaf struct {
	rows  store.DNSDomainStore
	recs  store.DNSRecordStore
	locks sync.Map // connection id and zone -> *Gate
	// createMu is the lock of the last check and the insert of a new row
	createMu sync.Mutex
	recMu    Gate // one reconcile at a time: the table and the zones agree
	// noMX is zone -> why it drops MX records, as the last reconcile read
	// it. ponytail: memory only, empty after a restart until the boot
	// push's records sync; a column on dns_domains if that gap matters.
	noMX sync.Map
}

// NoMX is why zone drops MX records as the last reconcile read it: ""
// when it takes them, or no reconcile read it yet. No provider call.
func (l *Leaf) NoMX(zone string) string {
	why, _ := l.noMX.Load(Normal(zone))
	s, _ := why.(string)
	return s
}

func New(rows store.DNSDomainStore, recs store.DNSRecordStore) *Leaf {
	return &Leaf{rows: rows, recs: recs}
}

// Locked is p, the account of connection id, with every zone call behind
// the lock of that zone on that connection: a provider may rewrite a whole
// zone per change (some do), so two writers through one account would drop
// each other's records. The key holds the connection, so a slow provider
// holds only its own zones, never another connection's of the same name.
func (l *Leaf) Locked(id string, p Provider) Provider { return locked{p, l, id} }

// lock is the lock of zone on connection id, given up with ctx: a caller
// whose deadline passes never waits behind a slow provider call. A ctx
// without a deadline waits as long as it takes.
func (l *Leaf) lock(ctx context.Context, id, zone string) (func(), error) {
	m, _ := l.locks.LoadOrStore(id+" "+Normal(zone), &Gate{})
	g := m.(*Gate)
	if err := g.LockCtx(ctx); err != nil {
		return nil, err
	}
	return g.Unlock, nil
}

// locked is a Provider whose zone calls hold the zone's lock.
type locked struct {
	Provider
	l  *Leaf
	id string
}

func (p locked) Get(ctx context.Context, zone string) ([]libdns.Record, error) {
	unlock, err := p.l.lock(ctx, p.id, zone)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return p.Provider.Get(ctx, zone)
}

func (p locked) Append(ctx context.Context, zone string, rs []libdns.Record) ([]libdns.Record, error) {
	unlock, err := p.l.lock(ctx, p.id, zone)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return p.Provider.Append(ctx, zone, rs)
}

func (p locked) Set(ctx context.Context, zone string, rs []libdns.Record) ([]libdns.Record, error) {
	unlock, err := p.l.lock(ctx, p.id, zone)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return p.Provider.Set(ctx, zone, rs)
}

func (p locked) Delete(ctx context.Context, zone string, rs []libdns.Record) ([]libdns.Record, error) {
	unlock, err := p.l.lock(ctx, p.id, zone)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return p.Provider.Delete(ctx, zone, rs)
}

func (p locked) TakeOver(ctx context.Context, zone string) error {
	unlock, err := p.l.lock(ctx, p.id, zone)
	if err != nil {
		return err
	}
	defer unlock()
	return p.Provider.TakeOver(ctx, zone)
}

// NotAvailable is the one line an owner is told about a name that belongs to
// somebody else's connection or is refused because of one.
const NotAvailable = "That domain is not available."

// Domains is every domain on connector id's account with its state, plus
// managed ones the account no longer lists. One another connector manages
// is Taken, or Unavailable when that connection is not viewer's (nil: the
// server admin's view, which sees every owner).
func (l *Leaf) Domains(ctx context.Context, id string, p Provider, viewer *string) ([]Domain, error) {
	zs, err := p.Zones(ctx)
	if err != nil {
		return nil, err
	}
	all, err := l.rows.List(ctx)
	if err != nil {
		return nil, err
	}
	var rows []store.DNSDomain
	for _, r := range all {
		if r.ConnectorID == id {
			rows = append(rows, r)
		}
	}
	ds := merge(zs, rows)
	var offered []connectors.Ingress
	if ti, ok := connectors.TileIngressOf(p); ok {
		offered = ti.Ingresses()
	}
	for i, d := range ds {
		if d.State == Managed {
			ds[i].Ingresses = offered
		}
		if d.State == Managed {
			continue
		}
		if j := slices.IndexFunc(all, func(r store.DNSDomain) bool { return r.Name == d.Name }); j >= 0 {
			ds[i].State = Taken
			if viewer != nil && (all[j].OrgID == nil || *all[j].OrgID != *viewer) {
				ds[i].State = Unavailable
			}
		}
	}
	return ds, nil
}

// SavedDomains is the managed inventory of an account that cannot be opened.
func (l *Leaf) SavedDomains(ctx context.Context, id string) ([]Domain, error) {
	rows, err := l.rows.ListByConnector(ctx, id)
	return merge(nil, rows), err
}

// Managed is how many domains connector id manages, from stackr's own
// rows: no provider call.
func (l *Leaf) Managed(ctx context.Context, id string) (int, error) {
	rows, err := l.rows.ListByConnector(ctx, id)
	return len(rows), err
}

// States is a new connector's list: zs, none managed yet.
func States(zs []Zone) []Domain { return merge(zs, nil) }

func merge(zs []Zone, rows []store.DNSDomain) []Domain {
	out := make([]Domain, 0, len(zs))
	for _, z := range zs {
		d := Domain{Name: z.Name, State: NotManaged, OrgIDs: []string{}}
		if !z.OurDNS {
			d.State = Elsewhere
		}
		if i := slices.IndexFunc(rows, func(r store.DNSDomain) bool { return r.Name == z.Name }); i >= 0 {
			d.State, d.ShareAll, d.OrgIDs, d.Scope = Managed, rows[i].ShareAll, orEmpty(rows[i].OrgIDs), rows[i].Scope
			d.TileIngress, d.Facts = rows[i].TileIngress, rows[i].Facts
			rows = slices.Delete(rows, i, i+1)
		}
		out = append(out, d)
	}
	for _, r := range rows {
		out = append(out, Domain{Name: r.Name, State: Managed, ShareAll: r.ShareAll, OrgIDs: orEmpty(r.OrgIDs), Scope: r.Scope, TileIngress: r.TileIngress, Facts: r.Facts})
	}
	return out
}

func orEmpty(ids []string) []string {
	if ids == nil {
		return []string{}
	}
	return ids
}

// zone finds name on the account; not there is an Invalid on domain.
func (l *Leaf) zone(ctx context.Context, p Provider, name string) (Zone, error) {
	zs, err := p.Zones(ctx)
	if err != nil {
		return Zone{}, err
	}
	i := slices.IndexFunc(zs, func(z Zone) bool { return z.Name == name })
	if i < 0 {
		return Zone{}, errs.Invalidf("domain", "%s is not on this account", name)
	}
	return zs[i], nil
}

// ZoneServed is nil when name is on the account and served by the provider's
// DNS: the refusals Manage gives otherwise.
func (l *Leaf) ZoneServed(ctx context.Context, p Provider, name string) error {
	z, err := l.zone(ctx, p, Normal(name))
	if err != nil {
		return err
	}
	if !z.OurDNS {
		return errs.Conflictf("%s uses DNS elsewhere; take over its DNS first", Normal(name))
	}
	return nil
}

// Manage makes stackr manage name through connector id of orgID (nil = a
// server connector), or for a managed one sets who may use it. A server
// connector's domain is available to orgIDs, or every org when none; an
// org connector's is only ever its org's. The domain must be on the
// account, served by the provider's DNS. scope is the name stackr manages
// at and under ("" = the whole domain): a managed domain keeps its own, and
// asking for another is refused (Rescope changes it). check, when given, runs
// last before the row is made, the two as one step: the rule that decides
// whether the row may exist, read with every other new row in view.
func (l *Leaf) Manage(ctx context.Context, id string, orgID *string, p Provider, name, scope string, orgIDs []string, check func(context.Context) error) (d Domain, created bool, err error) {
	if n, err := Host(name); err != nil || n != name {
		return Domain{}, false, errs.Invalidf("domain", "That is not a plain domain name.")
	}
	if orgID != nil && len(orgIDs) > 0 {
		return Domain{}, false, errs.Invalidf("org_ids", "An organization's connector serves that organization only")
	}
	scope, err = Scope(name, scope)
	if err != nil {
		return Domain{}, false, err
	}
	d = Domain{Name: name, State: Managed, ShareAll: len(orgIDs) == 0, OrgIDs: orEmpty(orgIDs), Scope: scope}
	if orgID != nil {
		d.ShareAll = false
	}
	rows, err := l.rows.ListByConnector(ctx, id)
	if err != nil {
		return Domain{}, false, err
	}
	if i := slices.IndexFunc(rows, func(r store.DNSDomain) bool { return r.Name == name }); i >= 0 {
		r := rows[i]
		if scope != "" && scope != r.Scope {
			return Domain{}, false, errs.Conflictf("%s is already managed. Use Change scope to change what stackr manages.", name)
		}
		r.ShareAll, r.OrgIDs = d.ShareAll, store.StringList(orgIDs)
		d.Scope, d.TileIngress, d.Facts = r.Scope, r.TileIngress, r.Facts
		return d, false, l.rows.Update(ctx, r)
	}
	if err := l.ZoneServed(ctx, p, name); err != nil {
		return Domain{}, false, err
	}
	if check != nil { // no provider call in it: it holds up every other new domain
		l.createMu.Lock()
		defer l.createMu.Unlock()
		if err := check(ctx); err != nil {
			return Domain{}, false, err
		}
	}
	err = l.rows.Create(ctx, store.DNSDomain{
		ID:          uuid.NewString(),
		ConnectorID: id,
		OrgID:       orgID,
		Name:        name,
		ShareAll:    d.ShareAll,
		OrgIDs:      store.StringList(orgIDs),
		Scope:       scope,
		CreatedAt:   time.Now().UTC(),
	})
	if _, ok := errs.IsConflict(err); ok {
		if r, gerr := l.rows.GetByName(ctx, name); orgID != nil && (gerr != nil || r.OrgID == nil || *r.OrgID != *orgID) {
			return Domain{}, false, errs.Conflictf(NotAvailable)
		}
		return Domain{}, false, errs.Conflictf("%s is managed through another connector", name)
	}
	return d, err == nil, err
}

// SetTileIngress sets the default ingress of managed domain name ("" =
// direct) and returns it as the list shows it. The caller checked the name
// is on offer; offered is what the connection offers.
func (l *Leaf) SetTileIngress(ctx context.Context, id, name, ingress string, offered []connectors.Ingress) (Domain, error) {
	rows, err := l.rows.ListByConnector(ctx, id)
	if err != nil {
		return Domain{}, err
	}
	i := slices.IndexFunc(rows, func(r store.DNSDomain) bool { return r.Name == Normal(name) })
	if i < 0 {
		return Domain{}, errs.ErrNotFound
	}
	r := rows[i]
	r.TileIngress = ingress
	return Domain{
		Name: r.Name, State: Managed, ShareAll: r.ShareAll, OrgIDs: orEmpty(r.OrgIDs), Scope: r.Scope,
		TileIngress: r.TileIngress, Ingresses: offered, Facts: r.Facts,
	}, l.rows.SetTileIngress(ctx, r.ID, ingress)
}

// SetFacts keeps what the connector last reported about managed domain name.
func (l *Leaf) SetFacts(ctx context.Context, id, name string, facts store.Facts) error {
	rows, err := l.rows.ListByConnector(ctx, id)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(rows, func(r store.DNSDomain) bool { return r.Name == Normal(name) })
	if i < 0 {
		return errs.ErrNotFound
	}
	return l.rows.SetFacts(ctx, rows[i].ID, facts)
}

// Unmanage forgets a managed domain and returns its row. The caller has
// refused it while tiles use the domain and deleted stackr's records
// (Forget) first.
func (l *Leaf) Unmanage(ctx context.Context, id, name string) (store.DNSDomain, error) {
	name = Normal(name)
	rows, err := l.rows.ListByConnector(ctx, id)
	if err != nil {
		return store.DNSDomain{}, err
	}
	i := slices.IndexFunc(rows, func(r store.DNSDomain) bool { return r.Name == name })
	if i < 0 {
		return store.DNSDomain{}, errs.ErrNotFound
	}
	return rows[i], l.rows.Delete(ctx, rows[i].ID)
}

// ByConnector is the domains connector id manages.
func (l *Leaf) ByConnector(ctx context.Context, id string) ([]store.DNSDomain, error) {
	return l.rows.ListByConnector(ctx, id)
}

// Linked records the domain resource stackr made for managed domain name;
// "" unlinks it.
func (l *Leaf) Linked(ctx context.Context, id, name, resourceID string) error {
	rows, err := l.rows.ListByConnector(ctx, id)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(rows, func(r store.DNSDomain) bool { return r.Name == Normal(name) })
	if i < 0 {
		return errs.ErrNotFound
	}
	rows[i].ResourceID = optID(resourceID)
	return l.rows.Update(ctx, rows[i])
}

// All is every managed domain on the server.
func (l *Leaf) All(ctx context.Context) ([]store.DNSDomain, error) { return l.rows.List(ctx) }

// MayUse says whether orgID may put tiles under managed domain d: an org
// connector's only its org, a server one its "Available to" orgs.
func MayUse(d store.DNSDomain, orgID string) bool {
	if d.OrgID != nil {
		return *d.OrgID == orgID
	}
	return d.ShareAll || slices.Contains(d.OrgIDs, orgID)
}

// TakeOver switches name to the provider's DNS. confirm must be the domain
// typed out: records at the old DNS host stop applying. label is the
// provider as the refusal names it.
func (l *Leaf) TakeOver(ctx context.Context, id string, p Provider, label, name, confirm string) error {
	name = Normal(name)
	if strings.TrimSpace(confirm) != name || name == "" {
		return errs.Invalidf("confirm", "Type %s to confirm", name)
	}
	z, err := l.zone(ctx, p, name)
	if err != nil {
		return err
	}
	if z.OurDNS {
		return errs.Conflictf("%s already uses %s DNS", name, label)
	}
	return l.Locked(id, p).TakeOver(ctx, name)
}

// Usable is the managed domains orgID may use: its own connectors' and
// the server connectors' shared with it.
func (l *Leaf) Usable(ctx context.Context, orgID string) ([]store.DNSDomain, error) {
	return l.rows.ListFor(ctx, orgID)
}
