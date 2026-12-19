package service

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"golang.org/x/net/publicsuffix"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/connector"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/dnscap"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// dnscustom.go is custom DNS records (RFC "Change scope and custom DNS
// records", Part 2): TXT, MX, CNAME, A and AAAA records declared on an app
// hostname (they live and die with it) or on a managed domain itself.
// Every surface runs the same checks (checkCustom): the value fits its
// type, the name is stackr's to write (a managed domain the org may use,
// inside its scope), an app's records stay on its own name and below, a
// name is never both an app hostname and a custom record (TXT and MX
// aside), and a CNAME gets its name to itself. The records sync writes
// them and puts them back when they change outside stackr.

type (
	// CustomRecordIn is one record as a form, the API or a stack file
	// gives it. Name is relative to its owner ("" = the owner itself).
	CustomRecordIn struct {
		Name  string `json:"name"`
		Type  string `json:"type"`
		Value string `json:"value"`
	}
	// CustomRecord is a declared record as read back. Host is its full
	// name. Note is how an add landed ("taken over", "added (1 other
	// there stays)"). Written: stackr has it in the zone. NotLive: why a
	// record stackr wrote is not in the zone now, as the last sync read it
	// (an MX on a zone whose mail setting drops them); it goes live again
	// once the setting takes MX. PutBackAt: it changed outside stackr and
	// stackr put it back then.
	CustomRecord struct {
		ID        string     `json:"id"`
		Name      string     `json:"name"`
		Type      string     `json:"type"`
		Value     string     `json:"value"`
		Host      string     `json:"host"`
		Note      string     `json:"note,omitempty"`
		Written   bool       `json:"written"`
		NotLive   string     `json:"not_live,omitempty"`
		PutBackAt *time.Time `json:"put_back_at,omitempty"`
	}
	// CustomRecords is an owner's declared records and where they are
	// written: "managed by fyrmforge.dev via Namecheap (server)"; Source
	// "" while no managed domain covers the owner (records cannot be
	// added).
	CustomRecords struct {
		Source  string         `json:"source"`
		Records []CustomRecord `json:"records"`
	}
)

// nameClash is decision 7's refusal, the same both ways: a name is an app
// hostname or a custom record, never both, except TXT and MX alongside.
func nameClash(host, typ string) error {
	return errs.Conflictf("%s is an app hostname, so it cannot also have a custom %s record; only TXT and MX can sit next to an app", host, typ)
}

// alongside says whether a custom record of typ may share an app hostname.
func alongside(typ string) bool { return typ == "TXT" || typ == "MX" }

// recordZone is the managed domain stackr writes host's records in, for a
// tile of orgID: the longest match, inside its scope, available to the
// org. Anything else is a conflict naming host and the domain.
func (o *Orchestrator) recordZone(ctx context.Context, orgID, host string) (store.DNSDomain, error) {
	zones, err := o.dns.All(ctx)
	if err != nil {
		return store.DNSDomain{}, err
	}
	z, ok := dnscap.ZoneOf(host, zones)
	if !ok {
		for _, d := range zones {
			if dnscap.Name(host, d.Name) != "" {
				return z, errs.Conflictf("%s is outside the part of %s stackr manages (only under %s); add the record at your DNS host", host, d.Name, d.Scope)
			}
		}
		domain, err := publicsuffix.EffectiveTLDPlusOne(host)
		if err != nil {
			domain = host
		}
		return z, errs.Conflictf("%s is not in a managed domain: stackr does not manage %s", host, domain)
	}
	if !dnscap.MayUse(z, orgID) {
		slug := orgID
		if s := o.orgSlugs(ctx, []string{orgID}); len(s) == 1 {
			slug = s[0]
		}
		return z, errs.Conflictf("%s is managed but not available to org %s", z.Name, slug)
	}
	c, err := o.conns.Of(ctx, z.OrgID, z.ConnectorID)
	if err != nil {
		return z, err
	}
	return z, connector.Available(c)
}

// recordSource is where z's records are written, as the drawer and the
// plan say it: "Managed by fyrmforge.dev via Namecheap (server)".
func (o *Orchestrator) recordSource(ctx context.Context, z store.DNSDomain) string {
	return "Managed by " + z.Name + " " + o.viaOf(ctx, z.ConnectorID)
}

// viaOf is the connector a managed domain is written through, as the
// screens say it: "via Namecheap (server)".
func (o *Orchestrator) viaOf(ctx context.Context, connectorID string) string {
	level, via := "org", "a DNS connector"
	if c, err := o.store.Connectors.Get(ctx, connectorID); err == nil {
		via = o.label(c.Kind)
		if c.RemovalState != "" {
			via = c.Name + " (unavailable)"
		}
		if c.OrgID == nil {
			level = "server"
		}
	}
	return fmt.Sprintf("via %s (%s)", via, level)
}

// customOwner is whose record checkCustom checks: an app hostname (App,
// Host its host) or a managed domain (Zone).
type customOwner struct {
	App     bool
	Host    string
	Org     string          // the app's org
	Zone    store.DNSDomain // the domain's row
	Hosts   []string        // other app hostnames a stack file is adding
	Private bool
}

// checkCustom is every check a custom record takes before it is saved
// (decisions 1, 2, 4, 6, 7, 8 and the value's type): the record as stored,
// the zone it is written in and how it lands there (Fit's note). live
// false skips the provider read (Fit).
func (o *Orchestrator) checkCustom(ctx context.Context, own customOwner, in CustomRecordIn, live bool) (store.CustomRecord, store.DNSDomain, string, error) {
	name, err := dnscap.CustomName(in.Name)
	if err != nil {
		return store.CustomRecord{}, store.DNSDomain{}, "", err
	}
	typ, value, err := dnscap.CustomValue(in.Type, in.Value)
	if err != nil {
		return store.CustomRecord{}, store.DNSDomain{}, "", err
	}
	rec := store.CustomRecord{Name: name, Type: typ, Value: value, PrivateOnly: own.Private}
	owner := own.Host
	if !own.App {
		owner = own.Zone.Name
	}
	host := dnscap.CustomFQDN(name, owner)
	if len(host) > 253 {
		return rec, store.DNSDomain{}, "", errs.Invalidf("name", "The full name is longer than 253 characters.")
	}
	z := own.Zone
	switch {
	case own.Private:
		if slices.Contains(strings.Split(name, "."), "_acme-challenge") {
			return rec, z, "", errs.Invalidf("name", "Certificate verification records are managed separately.")
		}
		if strings.Contains(host, "*") {
			return rec, z, "", errs.Invalidf("name", "Private custom records need an exact name.")
		}
		if mode, err := o.privateRecordMode(ctx); err != nil {
			return rec, z, "", err
		} else if mode == "headscale" {
			return rec, z, "", errs.Conflictf("Headscale private names do not support custom records yet.")
		}

	case own.App:
		if z, err = o.recordZone(ctx, own.Org, host); err != nil {
			return rec, z, "", err
		}

	case !dnscap.InScope(z, dnscap.Name(host, z.Name)):
		return rec, z, "", errs.Conflictf("%s is outside the part of %s stackr manages (only under %s); add the record at your DNS host", host, z.Name, z.Scope)
	}
	ds, err := o.domains.List(ctx)
	if err != nil {
		return rec, z, "", err
	}
	hosts := slices.Clone(own.Hosts)
	for _, d := range ds {
		hosts = append(hosts, d.Host)
	}
	for _, h := range hosts {
		switch {
		case !strings.EqualFold(h, host):
		case own.App && !strings.EqualFold(h, own.Host):
			return rec, z, "", errs.Conflictf("%s is another app's hostname; an app's records stay on its own name and below", host)
		case !alongside(typ):
			return rec, z, "", nameClash(host, typ)
		}
	}
	if p := o.panelDomain(ctx); !alongside(typ) && p != "" && strings.EqualFold(p, host) {
		return rec, z, "", errs.Conflictf("%s is the panel's own address; only TXT and MX can sit on it", host)
	}
	if own.Private {
		for _, d := range ds {
			if err := checkPrivateRecordClash(d.Host, d.Records, host, rec); err != nil {
				return rec, z, "", err
			}
		}
		return rec, z, privateRecordNote, nil
	}
	if !live {
		return rec, z, "", nil
	}
	p, err := o.dnsAccounts(ctx, z.ConnectorID, z.OrgID)
	if err != nil {
		return rec, z, "", err
	}
	note, err := o.dns.Fit(ctx, z.ConnectorID, p, z.Name, dnscap.Name(host, z.Name), typ, value)
	return rec, z, note, err
}

// checkNotCustom refuses host as an app hostname while a custom record
// other than TXT or MX is declared on that name (decision 7's other way).
func (o *Orchestrator) checkNotCustom(ctx context.Context, host string) error {
	host = dnscap.Normal(host)
	ds, err := o.domains.List(ctx)
	if err != nil {
		return err
	}
	for _, d := range ds {
		for _, r := range d.Records {
			if !alongside(r.Type) && dnscap.CustomFQDN(r.Name, d.Host) == host {
				return nameClash(host, r.Type)
			}
		}
	}
	zones, err := o.dns.All(ctx)
	if err != nil {
		return err
	}
	for _, z := range zones {
		for _, r := range z.Records {
			if !alongside(r.Type) && dnscap.CustomFQDN(r.Name, z.Name) == host {
				return nameClash(host, r.Type)
			}
		}
	}
	return nil
}

// checkMovedRecords runs a tile domain's records through checkCustom at
// host, its new name: they move with it. live: one provider read per zone
// an MX lands in, none without one: the zone's mail setting may drop it,
// refused as an add is. Renames pass false (the row is committed by then;
// a dropped MX reads not live). Any other clash there is the records
// sync's to report.
func (o *Orchestrator) checkMovedRecords(ctx context.Context, t Tile, host, ingress string, rs []store.CustomRecord, live bool) error {
	if len(rs) == 0 {
		return nil
	}
	org, err := o.tileOrg(ctx, t)
	if err != nil {
		return err
	}
	dnsIngress, err := o.EffectiveIngress(ctx, org, host, ingress)
	if err != nil {
		return err
	}
	var mx []store.DNSDomain // the zones an MX lands in
	for _, r := range rs {
		_, z, _, err := o.checkCustom(ctx, customOwner{App: true, Host: dnscap.Normal(host), Org: org, Private: r.PrivateOnly || dnsIngress == tailscaleIngress}, CustomRecordIn{r.Name, r.Type, r.Value}, false)
		if err != nil {
			return err
		}
		if live && z.Name != "" && r.Type == "MX" && !slices.ContainsFunc(mx, func(x store.DNSDomain) bool { return x.Name == z.Name }) {
			mx = append(mx, z)
		}
	}
	for _, z := range mx {
		p, err := o.dnsAccounts(ctx, z.ConnectorID, z.OrgID)
		if err != nil {
			return err
		}
		if err := o.dns.MXRefused(ctx, z.ConnectorID, p, z.Name); err != nil {
			return err
		}
	}
	return nil
}

// customWants is the custom records stackr should have now: each tile
// domain's in the managed domain the record's name sits in (one its org
// may use), and each managed domain's own inside its scope.
func (o *Orchestrator) customWants(ctx context.Context, zones []store.DNSDomain, plan HostPlan, ds []Domain) ([]dnscap.Want, error) {
	orgOf := map[string]string{}
	privateOwners := map[string]bool{}
	var out []dnscap.Want
	for _, d := range ds {
		if privateRecordName(plan, d.Host) {
			privateOwners[d.ID] = true
		}
		if len(d.Records) == 0 || strings.HasPrefix(d.Host, "*.") {
			continue
		}
		org, ok := orgOf[d.TileID]
		if !ok {
			t, err := o.tiles.Get(ctx, d.TileID)
			if err != nil {
				return nil, err
			}
			if org, err = o.tileOrg(ctx, t); err != nil {
				return nil, err
			}
			orgOf[d.TileID] = org
		}
		for _, r := range d.Records {
			host := dnscap.CustomFQDN(r.Name, d.Host)
			z, ok := dnscap.ZoneOf(host, zones)
			if !ok || !dnscap.MayUse(z, org) {
				continue
			}
			w := dnscap.Want{Zone: z.Name, Name: dnscap.Name(host, z.Name), Kind: store.RecordCustom}
			p, known := plan.Hosts[canonHost(d.Host)]
			if r.PrivateOnly || !known || p.Private || privateRecordName(plan, host) {
				// Existing public records need an ownership audit and explicit migration.
				w.Hold = true
			} else {
				w.DNSDomainID, w.DomainID, w.Kind = z.ID, d.ID, store.RecordCustom
				w.Type, w.Value = r.Type, r.Value
			}
			out = append(out, w)
		}
	}
	for _, z := range zones {
		for _, r := range z.Records {
			host := dnscap.CustomFQDN(r.Name, z.Name)
			name := dnscap.Name(host, z.Name)
			if !dnscap.InScope(z, name) {
				continue
			}
			w := dnscap.Want{Zone: z.Name, Name: name, Kind: store.RecordCustom}
			if privateRecordName(plan, host) {
				w.Hold = true
			} else {
				w.DNSDomainID, w.Kind, w.Type, w.Value = z.ID, store.RecordCustom, r.Type, r.Value
			}
			out = append(out, w)
		}
	}
	// A deletion from the private inventory does not authorize a public
	// provider write against legacy rows. Keep those rows for ownership review.
	if len(privateOwners) > 0 || plan.Panel != nil {
		old, err := o.dns.Records(ctx)
		if err != nil {
			return nil, err
		}
		for _, r := range old {
			if r.Kind == store.RecordCustom && (privateOwners[deref(r.DomainID)] || privateRecordName(plan, zoneHost(r.Name, r.Zone))) {
				out = append(out, dnscap.Want{Zone: r.Zone, Name: r.Name, Kind: store.RecordCustom, Hold: true})
			}
		}
	}
	return out, nil
}

const privateRecordNote = "Served inside the tailnet. Public DNS verification cannot read this record."

func checkPrivateRecordClash(owner string, rs []store.CustomRecord, name string, rec store.CustomRecord) error {
	for _, other := range rs {
		if dnscap.CustomFQDN(other.Name, owner) == name &&
			(rec.Type == "CNAME" || other.Type == "CNAME") &&
			(other.Type != rec.Type || other.Value != rec.Value) {
			return errs.Conflictf("%s has another declared record. A CNAME needs the name to itself.", name)
		}
	}
	return nil
}

func privateRecordName(plan HostPlan, host string) bool {
	host = canonHost(host)
	_, unknown := plan.Unknown[host]
	return unknown || plan.Hosts[host].Private || plan.Panel != nil && plan.Panel.Host == host
}

func (o *Orchestrator) privateRecordMode(ctx context.Context) (string, error) {
	b, bound, err := o.tsBindingOf(ctx)
	if err != nil || !bound {
		return "", err
	}
	mode, _ := o.tsConnSettings(ctx, b)
	return mode, nil
}

// customOut is rs as read back, owner's (a host or a zone), with what the
// records table says of each: written, put back.
func (o *Orchestrator) customOut(ctx context.Context, rs []store.CustomRecord, owner string, domainID *string) ([]CustomRecord, error) {
	rows, err := o.dns.Records(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]CustomRecord, 0, len(rs))
	for _, r := range rs {
		c := CustomRecord{ID: r.ID, Name: r.Name, Type: r.Type, Value: r.Value, Host: dnscap.CustomFQDN(r.Name, owner)}
		for _, x := range rows {
			if x.Kind == store.RecordCustom && deref(x.DomainID) == deref(domainID) && x.Type == r.Type &&
				strings.EqualFold(zoneHost(x.Name, x.Zone), c.Host) && dnscap.SameValue(r.Type, x.Value, r.Value) {
				c.Written, c.PutBackAt = true, x.PutBackAt
				if why := o.dns.NoMX(x.Zone); x.Type == "MX" && why != "" { // the sync skips it, the row stays
					c.Written, c.NotLive = false, why
				}
			}
		}
		out = append(out, c)
	}
	return out, nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// tileDomain is tile's domain id, refused as not found when it is
// another tile's.
func (o *Orchestrator) tileDomain(ctx context.Context, tileID, id string) (Domain, Tile, string, error) {
	d, err := o.domains.Get(ctx, id)
	if err != nil {
		return d, Tile{}, "", err
	}
	if d.TileID != tileID {
		return d, Tile{}, "", errs.ErrNotFound
	}
	t, err := o.tiles.Get(ctx, tileID)
	if err != nil {
		return d, t, "", err
	}
	org, err := o.tileOrg(ctx, t)
	return d, t, org, err
}

// TileDomainRecords is the custom records declared on a tile domain's
// host, and where they are written.
func (o *Orchestrator) TileDomainRecords(ctx context.Context, tileID, id string) (CustomRecords, error) {
	d, _, org, err := o.tileDomain(ctx, tileID, id)
	if err != nil {
		return CustomRecords{}, err
	}
	out := CustomRecords{}
	plan, err := o.rawHostPlan(ctx)
	if err != nil {
		return out, err
	}
	if privateRecordName(plan, d.Host) {
		out.Source = privateRecordNote
		for _, r := range d.Records {
			out.Records = append(out.Records, CustomRecord{ID: r.ID, Name: r.Name, Type: r.Type, Value: r.Value,
				Host: dnscap.CustomFQDN(r.Name, d.Host), Note: privateRecordNote})
		}
		return out, nil
	}
	if !strings.HasPrefix(d.Host, "*.") {
		if z, err := o.recordZone(ctx, org, d.Host); err == nil {
			out.Source = o.recordSource(ctx, z)
		}
	}
	out.Records, err = o.customOut(ctx, d.Records, d.Host, &d.ID)
	return out, err
}

// AddTileDomainRecord declares a custom record on a tile domain's host and
// writes it. The record is saved before the write: one the sync could not
// write comes back Written false, the reason in its Note, and the records
// sync tries again (addedOut).
func (o *Orchestrator) AddTileDomainRecord(ctx context.Context, tileID, id string, in CustomRecordIn) (CustomRecord, error) {
	unlock := o.lockIngress()
	defer unlock()
	d, _, org, err := o.tileDomain(ctx, tileID, id)
	if err != nil {
		return CustomRecord{}, err
	}
	if strings.HasPrefix(d.Host, "*.") {
		return CustomRecord{}, errs.Invalidf("name", "A wildcard host takes no custom records.")
	}
	plan, err := o.rawHostPlan(ctx)
	if err != nil {
		return CustomRecord{}, err
	}
	pol, known := plan.Hosts[canonHost(d.Host)]
	if !known {
		return CustomRecord{}, errs.Conflictf("The hostname's ingress could not be determined.")
	}
	if !pol.Private {
		unlock() // the public provider can block while it reads the zone
	}
	rec, z, note, err := o.checkCustom(ctx, customOwner{App: true, Host: d.Host, Org: org, Private: pol.Private}, in, true)
	if err == nil && !pol.Private {
		release := o.lockIngress()
		defer release()
		unlock = release
		current, readErr := o.rawHostPlan(ctx)
		if readErr != nil {
			return CustomRecord{}, readErr
		}
		if p, ok := current.Hosts[canonHost(d.Host)]; !ok || p.Private {
			return CustomRecord{}, errs.Conflictf("The hostname's ingress changed. Review the DNS record again.")
		}
		fresh, readErr := o.domains.Get(ctx, id)
		if readErr != nil {
			return CustomRecord{}, readErr
		}
		if fresh.Host != d.Host {
			return CustomRecord{}, errs.Conflictf("The hostname changed. Review the DNS record again.")
		}
		d = fresh
	}

	if err != nil {
		return CustomRecord{}, err
	}
	if hasRecord(d.Records, rec) {
		return CustomRecord{}, errs.Conflictf("That record is already there.")
	}
	rec.ID = uuid.NewString()
	s, err := specOf(d)
	if err != nil {
		return CustomRecord{}, err
	}
	s.Records = append(slices.Clone(d.Records), rec)
	if _, err := o.domains.Update(ctx, d, s, o.dns01(ctx, s.Host)); err != nil {
		return CustomRecord{}, err
	}
	unlock()
	if pol.Private {
		return CustomRecord{ID: rec.ID, Name: rec.Name, Type: rec.Type, Value: rec.Value,
			Host: dnscap.CustomFQDN(rec.Name, d.Host), Note: privateRecordNote}, nil
	}
	return o.addedOut(ctx, rec, d.Host, &d.ID, note, dnsErrFor(o.reconcileDNS(ctx, nil), z.Name, d.Host))
}

// addedOut is a just saved record as its add answers: Written as the
// records table says after the sync. Not written, its Note is why (the
// sync's error about its zone, or the zone's mail setting), never the
// add's error: the record is saved and the sync tries again.
func (o *Orchestrator) addedOut(ctx context.Context, rec store.CustomRecord, owner string, domainID *string, note string, syncErr error) (CustomRecord, error) {
	rs, err := o.customOut(ctx, []store.CustomRecord{rec}, owner, domainID)
	if err != nil {
		return CustomRecord{}, err
	}
	out := rs[0]
	out.Note = note
	if !out.Written {
		why := "the next sync writes it"
		if out.NotLive != "" {
			why = out.NotLive
		} else if syncErr != nil {
			why = syncErr.Error()
		}
		out.Note = "saved, not written yet: " + strings.TrimSuffix(why, ".")
	}
	return out, nil
}

// RemoveTileDomainRecord drops a custom record from a tile domain; stackr
// deletes it from the zone.
func (o *Orchestrator) RemoveTileDomainRecord(ctx context.Context, tileID, id, recordID string) error {
	d, _, _, err := o.tileDomain(ctx, tileID, id)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(d.Records, func(r store.CustomRecord) bool { return r.ID == recordID })
	if i < 0 {
		return errs.ErrNotFound
	}
	s, err := specOf(d)
	if err != nil {
		return err
	}
	s.Records = slices.Delete(slices.Clone(d.Records), i, i+1)
	if _, err := o.domains.Update(ctx, d, s, o.dns01(ctx, s.Host)); err != nil {
		return err
	}
	zone := ""
	if z, ok := dnscap.ZoneOf(d.Host, o.managedZones(ctx)); ok {
		zone = z.Name
	}
	return dnsErrFor(o.reconcileDNS(ctx, nil), zone, d.Host)
}

func hasRecord(rs []store.CustomRecord, r store.CustomRecord) bool {
	return slices.ContainsFunc(rs, func(x store.CustomRecord) bool {
		return x.Name == r.Name && x.Type == r.Type && dnscap.SameValue(r.Type, x.Value, r.Value)
	})
}

// managedZones is every managed domain; none when they cannot be read.
func (o *Orchestrator) managedZones(ctx context.Context) []store.DNSDomain {
	zs, _ := o.dns.All(ctx)
	return zs
}

// managedRow is connector id's managed domain.
func (o *Orchestrator) managedRow(ctx context.Context, orgID *string, id, domain string) (store.DNSDomain, error) {
	c, err := o.conns.Of(ctx, orgID, id)
	if err != nil {
		return store.DNSDomain{}, err
	}
	if !connector.Has(c, CapDNS) {
		return store.DNSDomain{}, errs.ErrNotFound
	}
	rows, err := o.dns.ByConnector(ctx, c.ID)
	if err != nil {
		return store.DNSDomain{}, err
	}
	i := slices.IndexFunc(rows, func(r store.DNSDomain) bool { return r.Name == dnscap.Normal(domain) })
	if i < 0 {
		return store.DNSDomain{}, errs.ErrNotFound
	}
	return rows[i], nil
}

// lockedRow is managedRow under its rowLock, read again once locked: a
// write of its records never lands on a row a rescope changed meanwhile.
func (o *Orchestrator) lockedRow(ctx context.Context, orgID *string, id, domain string) (store.DNSDomain, func(), error) {
	z, err := o.managedRow(ctx, orgID, id, domain)
	if err != nil {
		return z, nil, err
	}
	unlock := o.rowLock(z.ID)
	if _, _, err := o.dnsAccount(ctx, orgID, id); err != nil {
		unlock()
		return z, nil, err
	}
	if z, err = o.managedRow(ctx, orgID, id, domain); err != nil {
		unlock()
		return z, nil, err
	}
	return z, unlock, nil
}

// DNSDomainRecords is the custom records declared on a managed domain
// itself (an apex MX, a verification TXT).
func (o *Orchestrator) DNSDomainRecords(ctx context.Context, orgID *string, id, domain string) (CustomRecords, error) {
	z, err := o.managedRow(ctx, orgID, id, domain)
	if err != nil {
		return CustomRecords{}, err
	}
	out := CustomRecords{Source: o.recordSource(ctx, z)}
	out.Records, err = o.customOut(ctx, z.Records, z.Name, nil)
	return out, err
}

// AddDNSDomainRecord declares a custom record on a managed domain and
// writes it; saved before the write, as AddTileDomainRecord.
func (o *Orchestrator) AddDNSDomainRecord(ctx context.Context, orgID *string, id, domain string, in CustomRecordIn) (CustomRecord, error) {
	z, unlock, err := o.lockedRow(ctx, orgID, id, domain)
	if err != nil {
		return CustomRecord{}, err
	}
	defer unlock()
	plan, err := o.rawHostPlan(ctx)
	if err != nil {
		return CustomRecord{}, err
	}
	name, err := dnscap.CustomName(in.Name)
	if err != nil {
		return CustomRecord{}, err
	}
	if privateRecordName(plan, dnscap.CustomFQDN(name, z.Name)) {
		return CustomRecord{}, errs.Conflictf("Use the private application's records for this hostname.")
	}
	rec, _, note, err := o.checkCustom(ctx, customOwner{Zone: z}, in, true)
	if err != nil {
		return CustomRecord{}, err
	}
	if hasRecord(z.Records, rec) {
		return CustomRecord{}, errs.Conflictf("That record is already there.")
	}
	rec.ID = uuid.NewString()
	if _, err := o.dns.SetRecords(ctx, z.ID, append(slices.Clone(z.Records), rec)); err != nil {
		return CustomRecord{}, err
	}
	return o.addedOut(ctx, rec, z.Name, nil, note, dnsErrFor(o.reconcileDNS(ctx, nil), z.Name, ""))
}

// RemoveDNSDomainRecord drops a managed domain's custom record; stackr
// deletes it from the zone.
func (o *Orchestrator) RemoveDNSDomainRecord(ctx context.Context, orgID *string, id, domain, recordID string) error {
	z, unlock, err := o.lockedRow(ctx, orgID, id, domain)
	if err != nil {
		return err
	}
	defer unlock()
	i := slices.IndexFunc(z.Records, func(r store.CustomRecord) bool { return r.ID == recordID })
	if i < 0 {
		return errs.ErrNotFound
	}
	if _, err := o.dns.SetRecords(ctx, z.ID, slices.Delete(slices.Clone(z.Records), i, i+1)); err != nil {
		return err
	}
	return dnsErrFor(o.reconcileDNS(ctx, nil), z.Name, "")
}

// CheckFileRecords is the stack file's DNS check of one domain entry: its
// records: (each as checkCustom takes it) and dns: managed (managed, with
// no records, still needs a managed domain covering host). have is the
// row's records today (kept ids, no provider read for those); hosts the
// other hostnames the file adds. It returns the records as stored and a
// note per new one.
func (o *Orchestrator) CheckFileRecords(ctx context.Context, orgID, host string, recs, have []store.CustomRecord, managed bool, hosts []string) ([]store.CustomRecord, []string, error) {
	return o.checkFileRecordsForIngress(ctx, orgID, host, "", recs, have, managed, hosts)
}

func (o *Orchestrator) checkFileRecordsForIngress(ctx context.Context, orgID, host, ingress string, recs, have []store.CustomRecord, managed bool, hosts []string) ([]store.CustomRecord, []string, error) {
	if err := o.checkNotCustom(ctx, host); err != nil {
		return nil, nil, err
	}
	if len(recs) == 0 && !managed {
		return nil, nil, nil
	}
	if len(recs) > 0 && strings.HasPrefix(host, "*.") {
		return nil, nil, errs.Invalidf("records", "a wildcard host takes no records")
	}
	ingress, err := o.EffectiveIngress(ctx, orgID, host, ingress)
	if err != nil {
		return nil, nil, err
	}
	plan, err := o.rawHostPlan(ctx)
	if err != nil {
		return nil, nil, err
	}
	private := ingress == tailscaleIngress || privateRecordName(plan, host)
	var notes []string
	if private {
		if len(recs) > 0 {
			notes = append(notes, privateRecordNote)
		}
	} else {
		z, err := o.recordZone(ctx, orgID, dnscap.Normal(host))
		if err != nil {
			return nil, nil, err
		}
		notes = append(notes, o.recordSource(ctx, z))
	}
	var out []store.CustomRecord
	for _, in := range recs {
		rec, _, _, err := o.checkCustom(ctx, customOwner{App: true, Host: dnscap.Normal(host), Org: orgID, Hosts: hosts, Private: private}, CustomRecordIn{in.Name, in.Type, in.Value}, false)
		if err != nil {
			return nil, nil, err
		}
		if private {
			if err := checkPrivateRecordClash(host, out, dnscap.CustomFQDN(rec.Name, host), rec); err != nil {
				return nil, nil, err
			}
		}
		if hasRecord(out, rec) {
			return nil, nil, errs.Invalidf("records", "%s %s is declared twice", rec.Type, dnscap.CustomFQDN(rec.Name, host))
		}
		if i := slices.IndexFunc(have, func(x store.CustomRecord) bool { return hasRecord([]store.CustomRecord{x}, rec) }); i >= 0 {
			old := have[i]
			old.PrivateOnly = old.PrivateOnly || private
			out = append(out, old)
			continue
		}
		_, _, note, err := o.checkCustom(ctx, customOwner{App: true, Host: dnscap.Normal(host), Org: orgID, Hosts: hosts, Private: private}, CustomRecordIn{in.Name, in.Type, in.Value}, true)
		if err != nil {
			return nil, nil, err
		}
		rec.ID = uuid.NewString()
		out = append(out, rec)
		if note != "" {
			notes = append(notes, rec.Type+" "+dnscap.CustomFQDN(rec.Name, host)+": "+note)
		}
	}
	return out, notes, nil
}
