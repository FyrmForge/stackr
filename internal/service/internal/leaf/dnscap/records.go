package dnscap

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/libdns/libdns"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// readBack is how long the read after a failed write may take.
const readBack = 10 * time.Second

// TTL is every record stackr makes: short, so a repoint lands in minutes.
const TTL = 300

// Want is a record stackr should have on a managed domain: an A or AAAA
// for a tile domain's host, to its ingress node, the panel's or a node's
// own (Kind name), or a custom record (Kind custom).
type Want struct {
	DNSDomainID string
	Zone        string
	Name        string // relative to Zone, "@" the apex
	Type        string // A or AAAA; any of CustomTypes for a custom one
	Value       string
	DomainID    string // the tile domain
	Kind        string // store.RecordApp ("" reads the same), RecordName or RecordCustom
	// Options are the provider options the record carries (an ingress's
	// RecordOptions); a live record that differs is set again.
	Options map[string]string
	// Hold keeps whatever stackr has at Zone and Name as it is: the
	// serving node has no address to point at right now, and deleting a
	// live record over that would take the host down.
	Hold bool
}

// sameWant is a == b, as Want holds a map.
func sameWant(a, b Want) bool { return reflect.DeepEqual(a, b) }

func (w Want) key() string { return w.Zone + "|" + strings.ToLower(w.Name) + "|" + w.Type }

func (w Want) kind() string { return cmp.Or(w.Kind, store.RecordApp) }

// ckey is a custom record's key: a name holds several values of one type.
func (w Want) ckey() string { return w.key() + "|" + valueKey(w.Type, w.Value) }

func rowKey(r store.DNSRecord) string {
	return r.Zone + "|" + strings.ToLower(r.Name) + "|" + r.Type
}

func rowCKey(r store.DNSRecord) string { return rowKey(r) + "|" + valueKey(r.Type, r.Value) }

// Accounts opens a connector's provider by connector id.
type Accounts func(ctx context.Context, connectorID string, orgID *string) (Provider, error)

// RecordTaken is the refusal for a name that has a record stackr did not
// make: Replace (the panel's "Replace it", --replace) takes it over.
type RecordTaken struct{ Hosts []string }

func (e *RecordTaken) Error() string {
	return strings.Join(e.Hosts, ", ") + " already has a DNS record stackr did not create; replace it to take it over"
}

type optionsCheckKey struct{}

// WithOptionsCheck makes a Reconcile read back the options of the records of
// every zone, also one with nothing else to do. Otherwise an idle sync makes
// no provider call.
func WithOptionsCheck(ctx context.Context) context.Context {
	return context.WithValue(ctx, optionsCheckKey{}, true)
}

// OptionsCheck says ctx carries WithOptionsCheck.
func OptionsCheck(ctx context.Context) bool { return ctx.Value(optionsCheckKey{}) != nil }

// ZoneError is one zone's failed reconcile.
type ZoneError struct {
	Zone string
	Err  error
	// OptionsAtRisk: a provider write failed in a zone that has records with
	// options, so a record may sit at the provider without them.
	OptionsAtRisk bool
}

// writeError is a failed provider write.
type writeError struct{ error }

func (e writeError) Unwrap() error { return e.error }

// OptionsAtRisk says whether any zone of a reconcile's error has a failed
// provider write among records with options.
func OptionsAtRisk(err error) bool {
	switch e := err.(type) {
	case nil:
		return false
	case *ZoneError:
		return e.OptionsAtRisk
	case interface{ Unwrap() []error }:
		return slices.ContainsFunc(e.Unwrap(), OptionsAtRisk)
	case interface{ Unwrap() error }:
		return OptionsAtRisk(e.Unwrap())
	}
	return false
}

func (e *ZoneError) Error() string { return "DNS for " + e.Zone + ": " + e.Err.Error() }
func (e *ZoneError) Unwrap() error { return e.Err }

// Name is host relative to zone: "@" for the apex, "" when host is not in
// the zone.
func Name(host, zone string) string {
	host, zone = Normal(host), Normal(zone)
	if host == zone {
		return "@"
	}
	if n, ok := strings.CutSuffix(host, "."+zone); ok {
		return n
	}
	return ""
}

// ZoneOf is the managed domain host sits in (the longest that matches) and
// whether there is one. A host on the domain but outside its scope is in
// none: stackr does not manage it.
func ZoneOf(host string, zones []store.DNSDomain) (store.DNSDomain, bool) {
	best, ok := store.DNSDomain{}, false
	for _, z := range zones {
		if Name(host, Under(z)) != "" && len(z.Name) > len(best.Name) {
			best, ok = z, true
		}
	}
	return best, ok
}

// WithZone runs fn with zone's lock held: fn's provider is the raw one, so
// a read and the write it decides stay one step. A provider may rewrite the
// whole zone on every write; a writer between the two would be lost.
func (l *Leaf) WithZone(ctx context.Context, id string, p Provider, zone string, fn func(Provider) error) error {
	unlock, err := l.lock(ctx, id, zone)
	if err != nil {
		return err
	}
	defer unlock()
	return fn(p)
}

// Namecheap forwarding records also publish an address at their name.
func forwarding(typ string) bool {
	switch strings.ToUpper(typ) {
	case "URL", "URL301", "FRAME":
		return true
	}
	return false
}

// DisplayValue hides credentials, path, query and fragment in forwarding URLs.
func DisplayValue(r libdns.RR) string {
	if !forwarding(r.Type) {
		return r.Data
	}
	u, err := url.Parse(r.Data)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "(forwarding target hidden)"
	}
	origin := u.Scheme + "://" + u.Host + "/"
	if u.Path != "" && u.Path != "/" {
		return origin + "…"
	}
	return origin
}

func blocksAddress(typ string) bool {
	switch strings.ToUpper(typ) {
	case "A", "AAAA", "CNAME":
		return true
	}
	return forwarding(typ)
}

func blocks(r libdns.RR, name string) bool {
	return strings.EqualFold(r.Name, name) && blocksAddress(r.Type)
}

func ours(r libdns.RR, rows []store.DNSRecord, zone string) bool {
	return slices.ContainsFunc(rows, func(x store.DNSRecord) bool {
		return x.Zone == zone && strings.EqualFold(x.Name, r.Name) && x.Type == r.Type && sameData(x.Type, x.Value, r.Data)
	})
}

// foreign is the live records at name stackr did not make.
func foreign(live []libdns.Record, rows []store.DNSRecord, zone, name string) []libdns.Record {
	var out []libdns.Record
	for _, r := range live {
		rr := r.RR()
		if blocks(rr, name) && !ours(rr, rows, zone) {
			out = append(out, rr)
		}
	}
	return out
}

// A whole-zone writer reads again before applying a change. Compare only
// blockers at names getting an address so unrelated edits can proceed.
func sameBlockers(before, after, put []libdns.Record, add []Want) bool {
	names := map[string]bool{}
	for _, r := range put {
		if x := r.RR(); blocksAddress(x.Type) {
			names[strings.ToLower(x.Name)] = true
		}
	}
	// Panel moves replace only the owned address. Operators can add another
	// address during the move, but a redirect or CNAME still blocks it.
	panel := map[string]bool{}
	for _, w := range add {
		if w.kind() == store.RecordName {
			panel[strings.ToLower(w.Name)] = true
		}
	}
	snapshot := func(rs []libdns.Record) map[Ref]int {
		counts := map[Ref]int{}
		for _, r := range rs {
			x := r.RR()
			name := strings.ToLower(x.Name)
			if panel[name] && (x.Type == "A" || x.Type == "AAAA") {
				continue
			}
			if names[name] && blocksAddress(x.Type) {
				counts[Ref{Name: name, Type: strings.ToUpper(x.Type), Value: x.Data}]++
			}
		}
		return counts
	}
	return maps.Equal(snapshot(before), snapshot(after))
}

// OutsideScope refuses a zone write that would change or delete a record
// stackr may not touch: outside the managed scope, or not stackr's. Nothing
// of that write was made.
type OutsideScope struct {
	Zone    string
	Records []string // "TYPE host value"
}

func (e *OutsideScope) Error() string {
	return "Refused a DNS change on " + e.Zone + " that would touch records stackr does not manage: " + strings.Join(e.Records, ", ")
}

// Is makes errors.Is(err, errs.ErrRefused) true.
func (e *OutsideScope) Is(target error) bool { return target == errs.ErrRefused }

// InScope says whether name (relative to d's zone) is at or under d's scope.
func InScope(d store.DNSDomain, name string) bool {
	return Name(fqdn(d.Name, name), Under(d)) != ""
}

// checkWrite is the safety net under every record write: the zone before
// (live) against after (live less del, plus put). A record that would go or
// appear outside d's scope, or go while not mine, refuses the whole write.
// It runs before the first provider write, so a refusal writes nothing.
func checkWrite(d store.DNSDomain, live, del, put []libdns.Record, mine func(libdns.RR) bool) error {
	same := func(a, b libdns.RR) bool {
		return strings.EqualFold(a.Name, b.Name) && strings.EqualFold(a.Type, b.Type) && sameData(a.Type, a.Data, b.Data)
	}
	in := func(rs []libdns.Record, x libdns.RR) bool {
		return slices.ContainsFunc(rs, func(r libdns.Record) bool { return same(r.RR(), x) })
	}
	var bad []string
	for _, r := range live {
		if x := r.RR(); in(del, x) && (!InScope(d, x.Name) || !mine(x)) {
			bad = append(bad, x.Type+" "+fqdn(d.Name, x.Name)+" "+DisplayValue(x))
		}
	}
	for _, r := range put {
		if x := r.RR(); !in(live, x) && !InScope(d, x.Name) {
			bad = append(bad, x.Type+" "+fqdn(d.Name, x.Name)+" "+DisplayValue(x))
		}
	}
	if len(bad) > 0 {
		return &OutsideScope{Zone: d.Name, Records: bad}
	}
	return nil
}

func fqdn(zone, name string) string {
	if name == "@" {
		return zone
	}
	return name + "." + zone
}

// Taken says whether host's name in zone has a record stackr did not make.
func (l *Leaf) Taken(ctx context.Context, id string, a Provider, zone, host string) (bool, error) {
	if err := l.recMu.LockCtx(ctx); err != nil {
		return false, err
	}
	defer l.recMu.Unlock()
	rows, err := l.recs.List(ctx)
	if err != nil {
		return false, err
	}
	name := Name(host, zone)
	var taken bool
	err = l.WithZone(ctx, id, a, zone, func(p Provider) error {
		live, err := p.Get(ctx, zone)
		taken = len(foreign(live, rows, zone, name)) > 0
		return err
	})
	return taken, err
}

// Reconcile brings the records stackr made to wants: new ones made,
// changed ones repointed, unwanted ones deleted. Nothing happens, and no
// provider is called, when the table already matches. A name with a record
// stackr did not make is skipped (*RecordTaken) unless replace holds its
// host: then that record goes and stackr's takes its place. A record
// someone edited since is theirs now: left alone. Records of a zone no
// longer managed are dropped from the table only; Forget deleted them.
//
// Custom wants are matched by value too, and their zones are read every
// time: a custom record gone or changed at the provider is put back (the
// row's PutBackAt), one the zone already has is taken over, and one its
// name cannot hold (a CNAME next to anything) is a *RecordClash.
// ponytail: one zone read per sync for zones with custom records; throttle
// per zone if a provider's rate limit bites.
//
// wantsFn is called under the records lock: wants read before it could name
// a scope a rescope has since narrowed, and write back what it handed back.
func (l *Leaf) Reconcile(ctx context.Context, wantsFn func(context.Context) ([]Want, error), replace map[string]bool, acct Accounts) error {
	if err := l.recMu.LockCtx(ctx); err != nil {
		return err
	}
	defer l.recMu.Unlock()
	if ms := movesOf(ctx); ms != nil {
		ctx = ms.fresh(ctx) // what the held pass reports, the second does not
	}
	wants, werr := wantsFn(ctx)
	if wants == nil && werr != nil {
		return werr // the list itself failed: nothing to go on
	}
	held, err := l.reconcile(ctx, wants, replace, acct)
	if held && err == nil { // the panel's new name has its row now: the old one goes
		_, err = l.reconcile(ctx, wants, replace, acct)
	}
	return errors.Join(werr, err)
}

// reconcile is Reconcile's work, the records lock held. held: a panel-name
// row was kept back (see below), a second pass may let it go.
func (l *Leaf) reconcile(ctx context.Context, wants []Want, replace map[string]bool, acct Accounts) (held bool, _ error) {
	rows, err := l.recs.List(ctx)
	if err != nil {
		return false, err
	}
	type plan struct {
		dnsDomainID string
		add         []Want            // new, or a moved row's new value
		move        []store.DNSRecord // rows whose value changes, the old value
		drop        []store.DNSRecord
		custom      []Want // every custom want: checked against the zone each time
		fix         []Want // wants whose row has the right value: their options are checked against the zone
		moves       []Move // address moves for this zone
	}
	zones := map[string]*plan{}
	at := func(zone, id string) *plan {
		if zones[zone] == nil {
			zones[zone] = &plan{}
		}
		if id != "" {
			zones[zone].dnsDomainID = id
		}
		return zones[zone]
	}
	// Options are read back from the provider only for a zone opened anyway
	// or on the slow check (WithOptionsCheck); a row whose options differ
	// from the want is work at once, known without a read.
	type fixes struct {
		id  string
		ws  []Want
		due bool
	}
	fixAt := map[string]*fixes{}
	want := map[string]Want{}
	heldAt := map[string]bool{}
	customHeldAt := map[string]bool{}
	custom := map[string]bool{}
	for _, w := range wants {
		if w.kind() == store.RecordCustom {
			if w.Hold {
				customHeldAt[w.Zone+"|"+strings.ToLower(w.Name)] = true
				continue
			}
			if !custom[w.ckey()] {
				custom[w.ckey()] = true
				p := at(w.Zone, w.DNSDomainID)
				p.custom = append(p.custom, w)
			}
			continue
		}
		if w.Hold {
			heldAt[w.Zone+"|"+strings.ToLower(w.Name)] = true
			continue
		}
		if _, dup := want[w.key()]; !dup { // ponytail: one host on two ingress nodes points at the first
			want[w.key()] = w
		}
	}
	// The panel's old name keeps its record until the current one has a row
	// (written or taken over): a move whose new name failed, was refused or
	// sits in another zone never leaves the panel with no name at all.
	nameWant, nameRow := map[string]bool{}, false
	for _, w := range wants {
		if w.kind() == store.RecordName {
			nameWant[w.Zone+"|"+strings.ToLower(w.Name)] = true
		}
	}
	for _, r := range rows {
		if r.Kind == store.RecordName && nameWant[r.Zone+"|"+strings.ToLower(r.Name)] {
			nameRow = true
		}
	}
	have := map[string]store.DNSRecord{}
	for _, r := range rows {
		if r.Kind == store.RecordCustom {
			if !custom[rowCKey(r)] && !customHeldAt[r.Zone+"|"+strings.ToLower(r.Name)] {
				p := at(r.Zone, deref(r.DNSDomainID))
				p.drop = append(p.drop, r)
			}
			continue
		}
		have[rowKey(r)] = r
		w, ok := want[rowKey(r)]
		switch {
		case !ok && r.Adopted: // adopted records are repointed, never deleted
		case !ok && heldAt[r.Zone+"|"+strings.ToLower(r.Name)]:
		case !ok && r.Kind == store.RecordName && len(nameWant) > 0 && !nameRow:
			held = true
		case !ok:
			id := ""
			if r.DNSDomainID != nil {
				id = *r.DNSDomainID
			}
			at(r.Zone, id).drop = append(at(r.Zone, id).drop, r)
		case w.Value != r.Value:
			p := at(r.Zone, w.DNSDomainID)
			p.move, p.add = append(p.move, r), append(p.add, w)
		case deref(r.DomainID) != w.DomainID || r.Kind != w.kind():
			r.DomainID, r.Kind = optID(w.DomainID), w.kind()
			if err := l.recs.Update(ctx, r); err != nil {
				return false, err
			}
		}
		if ok && w.Value == r.Value && (len(w.Options) > 0 || len(r.Options) > 0) {
			f := fixAt[r.Zone]
			if f == nil {
				f = &fixes{id: w.DNSDomainID}
				fixAt[r.Zone] = f
			}
			f.ws = append(f.ws, w)
			f.due = f.due || !maps.Equal(r.Options, w.Options)
		}
	}
	for _, w := range wants {
		if _, ok := have[w.key()]; !ok && !w.Hold && w.kind() != store.RecordCustom && sameWant(want[w.key()], w) {
			p := at(w.Zone, w.DNSDomainID)
			p.add = append(p.add, w)
		}
	}
	for zone, f := range fixAt {
		if f.due || zones[zone] != nil || OptionsCheck(ctx) {
			at(zone, f.id).fix = f.ws
		}
	}
	wantedKeys, pinned := map[string]bool{}, map[string]bool{}
	if ms := movesOf(ctx); ms != nil {
		ds, err := l.rows.List(ctx)
		if err != nil {
			return held, err
		}
		maps.Copy(wantedKeys, custom)
		for k := range want {
			wantedKeys[k] = true
		}
		// held names (custom ones too) and ExcludeMove's hosts never move
		for _, w := range wants {
			if w.Hold {
				pinned[Normal(fqdn(w.Zone, w.Name))] = true
			}
		}
		ms.mu.Lock()
		maps.Copy(pinned, ms.skip)
		ms.mu.Unlock()
		seen := map[string]bool{}
		for _, m := range ms.moves {
			for _, z := range m.Zones {
				z = Normal(z)
				if ms.sent[ms.key(z, m)] || seen[ms.key(z, m)] {
					continue
				}
				seen[ms.key(z, m)] = true
				i := slices.IndexFunc(ds, func(d store.DNSDomain) bool { return Normal(d.Name) == z })
				if i < 0 { // no longer managed: nothing to move
					ms.report(ZoneMoved{Zone: z, Old: m.Old, New: m.New})
					continue
				}
				p := at(ds[i].Name, ds[i].ID)
				p.moves = append(p.moves, m)
			}
		}
	}
	var taken []string
	var errsOut []error
	names := slices.Sorted(maps.Keys(zones))
	for i, zone := range names {
		p := zones[zone]
		// a zone's provider calls get what is left of the budget shared by the
		// zones still to do, never more: a slow one fails alone
		var slot time.Duration
		if dl, ok := ctx.Deadline(); ok {
			slot = time.Until(dl) / time.Duration(len(names)-i)
		}
		t, err := l.apply(ctx, slot, zone, p.dnsDomainID, zoneWork{add: p.add, move: p.move, drop: p.drop, custom: p.custom, fix: p.fix, moves: p.moves, wanted: wantedKeys, pinned: pinned}, rows, replace, acct)
		taken = append(taken, t...)
		if err != nil {
			we := writeError{}
			errsOut = append(errsOut, &ZoneError{Zone: zone, Err: err, OptionsAtRisk: fixAt[zone] != nil && errors.As(err, &we)})
		}
	}
	if len(taken) > 0 {
		slices.Sort(taken)
		taken = slices.Compact(taken)
		errsOut = append(errsOut, &RecordTaken{Hosts: taken})
	}
	return held, errors.Join(errsOut...)
}

// zoneWork is one zone's part of a reconcile.
type zoneWork struct {
	review     *Review
	add        []Want
	move, drop []store.DNSRecord
	custom     []Want
	fix        []Want
	moves      []Move
	wanted     map[string]bool // keys of the wants (rowKey, custom rowCKey)
	pinned     map[string]bool // hosts (Normal) a move never touches: held or excluded
}

// apply is one zone's changes under its lock, then the table. slot (0 = no
// limit) is how long its provider calls may take together.
func (l *Leaf) apply(ctx context.Context, slot time.Duration, zone, dnsDomainID string, zw zoneWork,
	rows []store.DNSRecord, replace map[string]bool, acct Accounts) ([]string, error) {
	add, move, drop := zw.add, zw.move, zw.drop
	d, err := l.rows.Get(ctx, dnsDomainID)
	if dnsDomainID == "" || errors.Is(err, errs.ErrNotFound) {
		if zw.review != nil {
			return nil, errs.ErrNotFound
		}
		// the zone is no longer managed: nothing to call, forget the rows
		for _, r := range drop {
			if err := l.recs.Delete(ctx, r.ID); err != nil {
				return nil, err
			}
		}
		moveDone(ctx, moveWork{out: zeroMoves(zone, zw.moves)})
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	a, err := acct(ctx, d.ConnectorID, d.OrgID)
	if err != nil {
		return nil, err
	}
	var taken []string
	var made, putWants []Want
	confirmed := map[string]map[string]string{} // key -> live options: a failed write whose record is read back, so it is ours
	var cw customWork
	var mw moveWork
	// the names whose delete or put did not land (a provider without
	// connectors.ReplaceDNS fails step by step); ran: the writes began
	delPending, putPending, ran := map[string]bool{}, map[string]bool{}, false
	kept := map[string]bool{}     // moved rows that stay as they are
	var fixed []Want              // wants whose live options are right now
	setAgain := map[string]bool{} // names whose record is deleted and put again for its options
	var again []Want              // those wants
	var liveOld []store.DNSRecord // moved rows whose old record is live
	pctx := ctx                   // the wait for the zone and the provider calls: the table below keeps the whole budget
	if slot > 0 {
		var cancel context.CancelFunc
		pctx, cancel = context.WithTimeout(ctx, slot)
		defer cancel()
	}
	err = l.WithZone(pctx, d.ConnectorID, a, zone, func(pv Provider) error {
		ctx := pctx
		live, noMX, err := readZone(ctx, pv, zone)
		if err != nil {
			return err
		}
		var targets []libdns.Record
		if zw.review != nil {
			for _, w := range add {
				targets = append(targets, wantRR(w))
			}
			if !sameBlockers(zw.review.Before, live, targets, nil) {
				return errs.Conflictf("DNS changed for %s. Review DNS again.", zone)
			}
		}
		l.noMX.Store(Normal(zone), noMX)
		isLive := func(r store.DNSRecord) bool {
			return slices.ContainsFunc(live, func(x libdns.Record) bool {
				rr := x.RR()
				return strings.EqualFold(rr.Name, r.Name) && rr.Type == r.Type && sameData(r.Type, rr.Data, r.Value)
			})
		}
		var del, put []libdns.Record
		for _, r := range drop {
			// another surviving row owns the same record: drop the row only
			owned := slices.ContainsFunc(rows, func(o store.DNSRecord) bool {
				return o.ID != r.ID && rowCKey(o) == rowCKey(r) &&
					!slices.ContainsFunc(drop, func(d store.DNSRecord) bool { return d.ID == o.ID })
			})
			if isLive(r) && !owned {
				del = append(del, rr(r.Name, r.Type, r.Value))
			}
		}
		// a moved row whose old record is gone or edited: its name is
		// judged like a new one
		others := slices.DeleteFunc(slices.Clone(rows), func(r store.DNSRecord) bool {
			return slices.ContainsFunc(move, func(m store.DNSRecord) bool { return m.ID == r.ID && !isLive(m) })
		})
		for _, r := range move {
			if isLive(r) {
				del = append(del, rr(r.Name, r.Type, r.Value))
				liveOld = append(liveOld, r)
			}
		}
		// a move that cannot be written keeps its row and its old record:
		// the old value goes only when the new one is written
		keepOld := func(w Want) {
			for _, r := range move {
				if rowKey(r) == w.key() {
					kept[r.ID] = true
					del = slices.DeleteFunc(del, func(x libdns.Record) bool {
						y := x.RR()
						return strings.EqualFold(y.Name, r.Name) && y.Type == r.Type && sameData(r.Type, y.Data, r.Value)
					})
				}
			}
		}
		removed := map[string]bool{}
		for _, w := range add {
			f := foreign(live, others, zone, w.Name)
			if len(f) > 0 && !replace[fqdn(zone, w.Name)] {
				if w.kind() == store.RecordName {
					// the panel's own name: a record just like the want is
					// taken over (a row, no write); a different one is the
					// admin's, left quietly (alert.panel.resolve speaks)
					if slices.ContainsFunc(f, func(x libdns.Record) bool {
						y := x.RR()
						return y.Type == w.Type && sameData(y.Type, y.Data, w.Value)
					}) {
						made = append(made, w)
					} else {
						keepOld(w)
					}
					continue
				}
				// a move whose write landed but whose answer was lost: the
				// live record is the new value already, so it is ours again
				if len(f) == 1 && slices.ContainsFunc(move, func(r store.DNSRecord) bool { return rowKey(r) == w.key() }) &&
					slices.ContainsFunc(f, func(x libdns.Record) bool {
						y := x.RR()
						return y.Type == w.Type && sameData(y.Type, y.Data, w.Value)
					}) {
					made = append(made, w)
					continue
				}
				keepOld(w)
				taken = append(taken, fqdn(zone, w.Name))
				continue
			}
			if name := strings.ToLower(w.Name); len(f) > 0 && !removed[name] {
				del = append(del, f...)
				removed[name] = true
			}
			// A correct owned address alongside a redirect stays in place.
			if zw.review != nil && slices.ContainsFunc(liveOld, func(r store.DNSRecord) bool { return rowKey(r) == w.key() && sameData(w.Type, r.Value, w.Value) }) {
				keepOld(w)
				continue
			}
			put = append(put, wantRR(w))
			made = append(made, w)
			if !slices.ContainsFunc(move, func(r store.DNSRecord) bool { return rowKey(r) == w.key() }) {
				putWants = append(putWants, w) // a move has its own check below
			}
		}
		for _, w := range zw.fix {
			i := slices.IndexFunc(live, func(x libdns.Record) bool {
				y := x.RR()
				return strings.EqualFold(y.Name, w.Name) && y.Type == w.Type && sameData(w.Type, y.Data, w.Value)
			})
			if i < 0 {
				continue // edited or gone at the provider: left alone
			}
			if !ours(live[i].RR(), rows, zone) {
				continue // someone else's now: left alone
			}
			j := slices.IndexFunc(rows, func(r store.DNSRecord) bool { return rowKey(r) == w.key() })
			if sameOpts(optsOf(live[i]), w.Options, rows[j].Options) {
				fixed = append(fixed, w)
				continue
			}
			del = append(del, live[i].RR())
			put = append(put, wantRR(w))
			setAgain[strings.ToLower(w.Name)] = true
			again = append(again, w)
			fixed = append(fixed, w)
		}
		cw = customs(zone, live, del, zw.custom, rows, noMX)
		del, put = append(del, cw.del...), append(put, cw.put...)
		mw = planMoves(d, zw, live, del, put, rows)
		del, put = append(del, mw.del...), append(put, mw.put...)
		mine := func(x libdns.RR) bool {
			return ours(x, rows, zone) || replace[fqdn(zone, strings.ToLower(x.Name))] || slices.ContainsFunc(cw.del, func(r libdns.Record) bool {
				y := r.RR()
				return strings.EqualFold(y.Name, x.Name) && y.Type == x.Type && y.Data == x.Data
			})
		}
		if err := checkWrite(d, live, del, put, mine); err != nil {
			made, taken, cw, mw, putWants = nil, nil, customWork{}, moveWork{}, nil
			return err
		}
		// A failed write may still have run (the answer was an error, or lost).
		// Read the zone back at once, under the same lock: a put of ours that
		// is there now, and was not before, is ours (its row is made below).
		// Nothing read back, or no such record: nothing is claimed, so a record
		// someone else makes after the error is never mistaken for ours.
		fail := func(werr error) error {
			if strings.Contains(strings.ToLower(werr.Error()), "already exist") {
				return writeError{werr}
			}
			rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), readBack)
			defer cancel()
			now, _, rerr := readZone(rctx, pv, zone)
			if rerr != nil {
				return writeError{werr}
			}
			has := func(set []libdns.Record, w Want) (libdns.Record, bool) {
				i := slices.IndexFunc(set, func(x libdns.Record) bool {
					y := x.RR()
					return strings.EqualFold(y.Name, w.Name) && y.Type == w.Type && sameData(w.Type, y.Data, w.Value)
				})
				if i < 0 {
					return nil, false
				}
				return set[i], true
			}
			// A lost response can follow a successful move. Only follow an
			// adopted row when this write introduced the new address.
			for _, m := range mw.rows {
				if m.drop || !hasA(now, m.name, m.to) || hasA(live, m.name, m.to) {
					continue
				}
				if ran {
					confirmed[rowKey(m.row)] = nil
				} else if !hasA(now, m.name, m.row.Value) {
					m.row.Value = m.to
					if err := l.recs.Update(rctx, m.row); err != nil {
						return writeError{errors.Join(werr, err)}
					}
				}
			}
			for _, w := range putWants {
				if r, ok := has(now, w); ok {
					if _, was := has(live, w); !was {
						confirmed[w.key()] = optsOf(r)
					}
				}
			}
			return writeError{werr}
		}
		// One provider step when it can (a fresh read, the exact deletes and
		// the puts in one write): nothing is half done. Else per name, the
		// put first and the delete after, so a failure never leaves a name
		// bare; a CNAME cannot share its name, so there the delete goes first.
		if rp, ok := connectors.ReplaceOf(pv); ok {
			if len(del)+len(put) > 0 {
				var err error
				if zw.review == nil {
					targets = put
				}
				if checked, ok := connectors.CheckedReplaceOf(pv); ok && len(targets) > 0 {
					err = checked.ReplaceChecked(ctx, zone, del, put, func(fresh []libdns.Record) bool {
						return sameBlockers(live, fresh, targets, add)
					})
				} else {
					err = rp.Replace(ctx, zone, del, put)
				}
				if err != nil {
					if _, stale := errs.IsConflict(err); stale {
						return writeError{err}
					}
					return fail(err)
				}
			}
			return nil
		}
		// a record that is both deleted and put stays: the put is a no-op
		// and the delete would leave the name bare
		del = slices.DeleteFunc(del, func(x libdns.Record) bool {
			return !setAgain[strings.ToLower(x.RR().Name)] && slices.ContainsFunc(put, func(p libdns.Record) bool {
				a, b := x.RR(), p.RR()
				return strings.EqualFold(a.Name, b.Name) && a.Type == b.Type && sameData(a.Type, a.Data, b.Data)
			})
		})
		ran = true
		type step struct{ del, put []libdns.Record }
		steps := map[string]*step{}
		at := func(r libdns.Record) *step {
			n := strings.ToLower(r.RR().Name)
			if steps[n] == nil {
				steps[n] = &step{}
			}
			return steps[n]
		}
		for _, r := range del {
			at(r).del = append(at(r).del, r)
			delPending[strings.ToLower(r.RR().Name)] = true
		}
		for _, r := range put {
			at(r).put = append(at(r).put, r)
			putPending[strings.ToLower(r.RR().Name)] = true
		}
		var soft error // a put that landed with an error: its delete ran, the error is still reported
		for _, n := range slices.Sorted(maps.Keys(steps)) {
			s := steps[n]
			delFirst := setAgain[n] || slices.ContainsFunc(append(slices.Clone(s.del), s.put...), func(r libdns.Record) bool { return r.RR().Type == "CNAME" })
			doDel := func() error {
				if len(s.del) == 0 {
					return nil
				}
				if _, err := pv.Delete(ctx, zone, s.del); err != nil {
					return err
				}
				delete(delPending, n)
				return nil
			}
			doPut := func() error {
				if len(s.put) == 0 {
					return nil
				}
				if _, err := pv.Append(ctx, zone, s.put); err != nil {
					return err
				}
				delete(putPending, n)
				return nil
			}
			// a put that answered an error but is read back as written is done:
			// the delete paired with it still has to run, or the name keeps both
			landed := func() bool {
				return len(s.put) > 0 && !slices.ContainsFunc(s.put, func(r libdns.Record) bool {
					_, ok := confirmed[Want{Zone: zone, Name: r.RR().Name, Type: r.RR().Type}.key()]
					return !ok
				})
			}
			first, second := doPut, doDel
			if delFirst {
				first, second = doDel, doPut
			}
			if err := first(); err != nil {
				ferr := fail(err)
				if delFirst || !landed() || len(s.del) == 0 {
					return ferr
				}
				delete(putPending, n)
				soft = ferr
			}
			if err := second(); err != nil {
				return fail(err)
			}
		}
		return soft
	})
	werr := err
	for i, w := range made { // a record read back keeps only the options it really has
		if o, ok := confirmed[w.key()]; ok {
			made[i].Options = o
		}
	}
	if werr != nil && !ran {
		for _, w := range made { // a replace that failed: only a record read back has a row
			if _, ok := confirmed[w.key()]; !ok {
				continue
			}
			if err := l.recs.Create(ctx, store.DNSRecord{
				ID: uuid.NewString(), DNSDomainID: &d.ID, Zone: zone, Name: w.Name, Type: w.Type,
				Value: w.Value, TTL: TTL, DomainID: optID(w.DomainID), Kind: w.kind(), Options: w.Options, CreatedAt: time.Now().UTC(),
			}); err != nil {
				return taken, errors.Join(werr, err)
			}
		}
		return taken, werr
	}
	// After a step failed, the rows still follow what landed: a record
	// written is adopted (its row), so the next sync heals and never takes
	// it for someone else's.
	made = slices.DeleteFunc(made, func(w Want) bool {
		_, ok := confirmed[w.key()]
		return putPending[strings.ToLower(w.Name)] && !ok
	})
	drop = slices.DeleteFunc(drop, func(r store.DNSRecord) bool { return delPending[strings.ToLower(r.Name)] })
	for _, r := range drop {
		if err := l.recs.Delete(ctx, r.ID); err != nil {
			return taken, errors.Join(werr, err)
		}
	}
	if err := l.moveRows(ctx, mw, delPending, putPending); err != nil {
		return taken, errors.Join(werr, err)
	}
	// a set again whose delete landed and whose put did not: the row goes, so
	// the next sync adds the record like a new one, with its clash checks
	for _, w := range again {
		n := strings.ToLower(w.Name)
		if i := slices.IndexFunc(rows, func(r store.DNSRecord) bool { return rowKey(r) == w.key() }); i >= 0 && putPending[n] && !delPending[n] {
			if err := l.recs.Delete(ctx, rows[i].ID); err != nil {
				return taken, errors.Join(werr, err)
			}
		}
	}
	if werr == nil {
		if err := l.customRows(ctx, d, cw); err != nil {
			return taken, err
		}
	}
	if werr == nil {
		for _, w := range fixed {
			i := slices.IndexFunc(rows, func(r store.DNSRecord) bool { return rowKey(r) == w.key() })
			if i >= 0 && !maps.Equal(rows[i].Options, w.Options) {
				r := rows[i]
				r.Options = w.Options
				if err := l.recs.Update(ctx, r); err != nil {
					return taken, err
				}
			}
		}
	}
	for _, w := range made {
		i := slices.IndexFunc(move, func(r store.DNSRecord) bool { return rowKey(r) == w.key() })
		if i >= 0 {
			r := move[i]
			// the new value landed, the delete of the old one did not: the
			// old record stays owned (a custom row) so the next sync retries
			if n := strings.ToLower(w.Name); delPending[n] && slices.ContainsFunc(liveOld, func(o store.DNSRecord) bool { return o.ID == r.ID }) {
				if err := l.recs.Create(ctx, store.DNSRecord{
					ID: uuid.NewString(), DNSDomainID: &d.ID, Zone: zone, Name: r.Name, Type: r.Type,
					Value: r.Value, TTL: TTL, Kind: store.RecordCustom, CreatedAt: time.Now().UTC(),
				}); err != nil {
					return taken, err
				}
			}
			r.Value, r.DomainID, r.Options = w.Value, optID(w.DomainID), w.Options
			if err := l.recs.Update(ctx, r); err != nil {
				return taken, err
			}
			continue
		}
		if err := l.recs.Create(ctx, store.DNSRecord{
			ID: uuid.NewString(), DNSDomainID: &d.ID, Zone: zone, Name: w.Name, Type: w.Type,
			Value: w.Value, TTL: TTL, DomainID: optID(w.DomainID), Kind: w.kind(), Options: w.Options, CreatedAt: time.Now().UTC(),
		}); err != nil {
			return taken, err
		}
	}
	if werr != nil {
		return taken, werr
	}
	// a moved row left behind (its name now someone else's) is no longer ours
	for _, r := range move {
		if !kept[r.ID] && !slices.ContainsFunc(made, func(w Want) bool { return w.key() == rowKey(r) }) {
			if err := l.recs.Delete(ctx, r.ID); err != nil {
				return taken, err
			}
		}
	}
	moveDone(ctx, mw)
	return taken, errors.Join(cw.clash...)
}

// customWork is a zone's custom records against its live records: what to
// write, the rows to make (new or taken over), the ones put back, and the
// ones their name cannot hold.
type customWork struct {
	del, put []libdns.Record
	made     []Want            // written or taken over: new rows
	back     []store.DNSRecord // rows put back
	moved    []store.DNSRecord // rows whose tile domain changed
	clash    []error
}

// customs is customWork for wants in zone. del is what the zone's other
// changes delete already: a record about to go is no clash. noMX is why
// the zone drops MX records: an MX not there is reported, never written,
// so it is not put back on every sync.
func customs(zone string, live, del []libdns.Record, wants []Want, rows []store.DNSRecord, noMX string) customWork {
	var cw customWork
	mxRefused := false
	gone := func(x libdns.RR) bool {
		return slices.ContainsFunc(del, func(r libdns.Record) bool {
			y := r.RR()
			return strings.EqualFold(y.Name, x.Name) && y.Type == x.Type && sameData(x.Type, y.Data, x.Data)
		})
	}
	var left []libdns.Record // live less what goes
	for _, r := range live {
		if !gone(r.RR()) {
			left = append(left, r)
		}
	}
	for _, w := range wants {
		i := slices.IndexFunc(rows, func(r store.DNSRecord) bool { return r.Kind == store.RecordCustom && rowCKey(r) == w.ckey() })
		there := slices.ContainsFunc(left, func(r libdns.Record) bool {
			x := r.RR()
			return strings.EqualFold(x.Name, w.Name) && x.Type == w.Type && sameData(w.Type, x.Data, w.Value)
		})
		switch {
		case there && i >= 0:
			if deref(rows[i].DomainID) != w.DomainID {
				r := rows[i]
				r.DomainID = optID(w.DomainID)
				cw.moved = append(cw.moved, r)
			}
			continue
		case there: // the same record by hand: taken over, no duplicate
			if err := clash(left, zone, w.Name, w.Type, w.Value); err != nil {
				cw.clash = append(cw.clash, err)
				continue
			}
			cw.made = append(cw.made, w)
			continue
		}
		if w.Type == "MX" && noMX != "" {
			if !mxRefused {
				mxRefused = true
				cw.clash = append(cw.clash, errs.Conflictf("MX on %s not written. %s", fqdn(zone, w.Name), noMX))
			}
			continue
		}
		look := left
		if i >= 0 && w.Type == "CNAME" {
			// put back over a hand edit: the edited CNAME goes, a name holds one
			look = nil
			for _, r := range left {
				if x := r.RR(); strings.EqualFold(x.Name, w.Name) && x.Type == "CNAME" {
					cw.del = append(cw.del, r)
					continue
				}
				look = append(look, r)
			}
		}
		// what this sync queued already counts: a CNAME and a TXT declared
		// on one empty name clash too
		if err := clash(append(slices.Clone(look), cw.put...), zone, w.Name, w.Type, w.Value); err != nil {
			cw.clash = append(cw.clash, err)
			continue
		}
		cw.put = append(cw.put, rr(w.Name, w.Type, w.Value))
		if i >= 0 {
			cw.back = append(cw.back, rows[i])
		} else {
			cw.made = append(cw.made, w)
		}
	}
	return cw
}

// customRows writes cw's rows once its records are in the zone.
func (l *Leaf) customRows(ctx context.Context, d store.DNSDomain, cw customWork) error {
	now := time.Now().UTC()
	for _, r := range cw.back {
		r.PutBackAt = &now
		if err := l.recs.Update(ctx, r); err != nil {
			return err
		}
	}
	for _, r := range cw.moved {
		if err := l.recs.Update(ctx, r); err != nil {
			return err
		}
	}
	for _, w := range cw.made {
		if err := l.recs.Create(ctx, store.DNSRecord{
			ID: uuid.NewString(), DNSDomainID: &d.ID, Zone: d.Name, Name: w.Name, Type: w.Type,
			Value: w.Value, TTL: TTL, DomainID: optID(w.DomainID), Kind: store.RecordCustom, CreatedAt: now,
		}); err != nil {
			return err
		}
	}
	return nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// optID is a link column's value: nil for none (a panel or node record
// has no tile domain).
func optID(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// wantRR is w as the record to write: an OptRecord when it has options.
func wantRR(w Want) libdns.Record {
	r := rr(w.Name, w.Type, w.Value)
	if len(w.Options) == 0 {
		return r
	}
	return connectors.OptRecord{Rec: r.RR(), Options: w.Options}
}

// optsOf is the options a live record reports; none for a plain record.
func optsOf(r libdns.Record) map[string]string {
	if o, ok := r.(connectors.OptRecord); ok {
		return o.Options
	}
	return nil
}

// sameOpts says whether live has want's options and none of the options the
// row carried that want drops. Options neither side set are the provider's.
func sameOpts(live, want, row map[string]string) bool {
	for _, m := range []map[string]string{want, row} {
		for k := range m {
			if live[k] != want[k] {
				return false
			}
		}
	}
	return true
}

func rr(name, typ, value string) libdns.Record {
	return libdns.RR{Name: name, Type: typ, Data: value, TTL: TTL * time.Second}
}

// PublicAnswer returns a display-safe reference for a record that can
// direct public traffic. Never use its redacted value for provider writes.
func PublicAnswer(r libdns.RR) (Ref, bool) {
	if !blocksAddress(r.Type) {
		return Ref{}, false
	}
	return Ref{Name: r.Name, Type: r.Type, Value: DisplayValue(r)}, true
}

// Ref names one record in a zone: Name relative, "@" the apex.
type Ref struct {
	Name  string `json:"name"`
	Type  string `json:"type"`
	Value string `json:"value"`
}

// Existing is the address and forwarding records live in zone, the ones that
// can be adopted or that block a name.
func (l *Leaf) Existing(ctx context.Context, id string, p Provider, zone string) ([]libdns.RR, error) {
	live, err := l.Live(ctx, id, p, zone)
	return Addresses(live), err
}

// Live is every record in zone.
func (l *Leaf) Live(ctx context.Context, id string, p Provider, zone string) ([]libdns.RR, error) {
	live, err := l.Locked(id, p).Get(ctx, zone)
	out := make([]libdns.RR, 0, len(live))
	for _, r := range live {
		out = append(out, r.RR())
	}
	return out, err
}

// Addresses is the address and forwarding records of rs.
func Addresses(rs []libdns.RR) []libdns.RR {
	var out []libdns.RR
	for _, x := range rs {
		if blocksAddress(x.Type) {
			out = append(out, x)
		}
	}
	return out
}

// Classify separates adoptable addresses from foreign blockers. A name
// with even one blocker cannot be adopted, including its matching addresses.
func Classify(live []libdns.RR, rows []store.DNSRecord, zone string, ips map[string]bool) (eligible []Ref, conflicts []libdns.RR) {
	blocked := map[string]bool{}
	for _, r := range live {
		if !blocksAddress(r.Type) || ours(r, rows, zone) {
			continue
		}
		if (r.Type == "A" || r.Type == "AAAA") && ips[r.Data] && !strings.Contains(r.Name, "*") {
			eligible = append(eligible, Ref{Name: r.Name, Type: r.Type, Value: r.Data})
			continue
		}
		conflicts = append(conflicts, r)
		blocked[strings.ToLower(r.Name)] = true
	}
	return slices.DeleteFunc(eligible, func(r Ref) bool { return blocked[strings.ToLower(r.Name)] }), conflicts
}

// Adopt records refs in zone of connector id as stackr's own, adopted: it
// repoints them with their host's ingress and never deletes them. Records
// already in the table are left as they are.
func (l *Leaf) Adopt(ctx context.Context, id, zone string, refs []Ref, p Provider, eligible ...Ref) error {
	if len(refs) == 0 {
		return nil
	}
	if err := l.recMu.LockCtx(ctx); err != nil {
		return err
	}
	defer l.recMu.Unlock()
	d, err := l.byName(ctx, id, zone)
	if err != nil {
		return err
	}
	return l.adopt(ctx, d, refs, p, eligible)
}

// byName is the managed domain zone of connector id.
func (l *Leaf) byName(ctx context.Context, id, zone string) (store.DNSDomain, error) {
	ds, err := l.rows.ListByConnector(ctx, id)
	if err != nil {
		return store.DNSDomain{}, err
	}
	i := slices.IndexFunc(ds, func(d store.DNSDomain) bool { return d.Name == Normal(zone) })
	if i < 0 {
		return store.DNSDomain{}, errs.ErrNotFound
	}
	return ds[i], nil
}

// HandBack is the records of rows stackr made in d's zone that sit outside
// d's scope: what a change to that scope gives back to the user.
func HandBack(d store.DNSDomain, rows []store.DNSRecord) []store.DNSRecord {
	var out []store.DNSRecord
	for _, r := range rows {
		if r.Zone == d.Name && !InScope(d, r.Name) {
			out = append(out, r)
		}
	}
	return out
}

// Rescope sets managed domain zone's scope ("" = the whole domain) and
// adopts refs inside it. The records stackr made outside the new scope are
// handed back: they stay in the zone, their rows are marked handed back
// (List no longer has them), and stackr stops updating them. Marks inside
// the new scope go: a widening manages the name again. The domain's own
// custom records stay declared; the ones outside the scope are not written
// (customWants filters them) until a widening brings them back. One step under the
// records lock, so a reconcile never sees the new scope without its rows.
// Running it again is harmless.
func (l *Leaf) Rescope(ctx context.Context, id, zone, scope string, refs []Ref, p Provider, eligible ...Ref) (store.DNSDomain, error) {
	scope, err := Scope(zone, scope)
	if err != nil {
		return store.DNSDomain{}, err
	}
	if err := l.recMu.LockCtx(ctx); err != nil {
		return store.DNSDomain{}, err
	}
	defer l.recMu.Unlock()
	d, err := l.byName(ctx, id, zone)
	if err != nil {
		return d, err
	}
	d.Scope = scope
	// the zone is read for the adoption before anything is committed: a fetch
	// that fails leaves the old scope, and the same change can be run again
	refs = slices.DeleteFunc(slices.Clone(refs), func(f Ref) bool { return !InScope(d, f.Name) })
	live, err := l.liveFor(ctx, d, refs, p, eligible)
	if err != nil {
		return d, err
	}
	if err := l.rows.Update(ctx, d); err != nil {
		return d, err
	}
	rows, err := l.recs.List(ctx)
	if err != nil {
		return d, err
	}
	now := time.Now().UTC()
	for _, r := range HandBack(d, rows) {
		r.HandedBackAt = &now
		if err := l.recs.Update(ctx, r); err != nil {
			return d, err
		}
	}
	back, err := l.recs.ListHandedBack(ctx)
	if err != nil {
		return d, err
	}
	for _, r := range back {
		if r.Zone == d.Name && InScope(d, r.Name) {
			if err := l.recs.Delete(ctx, r.ID); err != nil {
				return d, err
			}
		}
	}
	return d, l.adoptLive(ctx, d, refs, live)
}

// adopt is Adopt's write, the records lock held. A row keeps the options its
// live record has (read from p), so the next reconcile sees a difference
// from what the address wants and repairs the record.
func (l *Leaf) adopt(ctx context.Context, d store.DNSDomain, refs []Ref, p Provider, eligible []Ref) error {
	live, err := l.liveFor(ctx, d, refs, p, eligible)
	if err != nil {
		return err
	}
	return l.adoptLive(ctx, d, refs, live)
}

// liveFor is the zone as the provider has it now, read for refs to adopt;
// nil when there are none or no provider.
func (l *Leaf) liveFor(ctx context.Context, d store.DNSDomain, refs []Ref, p Provider, eligible []Ref) ([]libdns.Record, error) {
	if p == nil || len(refs) == 0 {
		return nil, nil
	}
	live, err := l.Locked(d.ConnectorID, p).Get(ctx, d.Name)
	if err != nil {
		return nil, err
	}
	rows, err := l.recs.List(ctx)
	if err != nil {
		return nil, err
	}
	// Validate before Rescope commits any change. A new sibling or a missing
	// address invalidates the approved set. A sibling explicitly left
	// unticked in this plan stays with its owner.
	if len(eligible) == 0 {
		eligible = refs
	}
	for _, ref := range refs {
		found := false
		for _, record := range live {
			x := record.RR()
			if !blocks(x, ref.Name) {
				continue
			}
			if x.Type == ref.Type && x.Data == ref.Value {
				found = true
				continue
			}
			if !ours(x, rows, d.Name) && !slices.ContainsFunc(eligible, func(f Ref) bool { return strings.EqualFold(f.Name, x.Name) && f.Type == x.Type && f.Value == x.Data }) {
				return nil, errs.Conflictf("DNS changed for %s. Review the plan again.", fqdn(d.Name, ref.Name))
			}
		}
		if !found {
			return nil, errs.Conflictf("DNS changed for %s. Review the plan again.", fqdn(d.Name, ref.Name))
		}
	}
	return live, nil
}

// adoptLive is adopt's write over live, the zone as liveFor read it.
func (l *Leaf) adoptLive(ctx context.Context, d store.DNSDomain, refs []Ref, live []libdns.Record) error {
	rows, err := l.recs.List(ctx)
	if err != nil {
		return err
	}
	for _, f := range refs {
		r := store.DNSRecord{
			ID: uuid.NewString(), DNSDomainID: &d.ID, Zone: d.Name, Name: f.Name, Type: f.Type,
			Value: f.Value, TTL: TTL, Adopted: true, Kind: store.RecordApp, CreatedAt: time.Now().UTC(),
		}
		if slices.ContainsFunc(rows, func(x store.DNSRecord) bool { return rowKey(x) == rowKey(r) }) {
			continue
		}
		for _, x := range live {
			if o, ok := x.(connectors.OptRecord); ok && o.Rec.Type == f.Type && o.Rec.Data == f.Value && strings.EqualFold(o.Rec.Name, f.Name) {
				r.Options = maps.Clone(o.Options)
			}
		}
		if err := l.recs.Create(ctx, r); err != nil {
			return err
		}
	}
	return nil
}

// Records is every record stackr made.
func (l *Leaf) Records(ctx context.Context) ([]store.DNSRecord, error) { return l.recs.List(ctx) }

// Forget deletes the records stackr made in zone, from the provider then
// the table: what unmanaging a domain does before the domain row goes.
// Records at keep's names (relative, lower case: the panel's and nodes'
// own) stay in the zone; only their rows go, so the names keep working.
func (l *Leaf) Forget(ctx context.Context, id string, a Provider, zone string, keep map[string]bool) error {
	if err := l.recMu.LockCtx(ctx); err != nil {
		return err
	}
	defer l.recMu.Unlock()
	rows, err := l.recs.List(ctx)
	if err != nil {
		return err
	}
	rows = slices.DeleteFunc(rows, func(r store.DNSRecord) bool { return r.Zone != zone })
	back, err := l.recs.ListHandedBack(ctx)
	if err != nil {
		return err
	}
	for _, r := range back { // the user's already: only the mark goes
		if r.Zone == zone {
			if err := l.recs.Delete(ctx, r.ID); err != nil {
				return err
			}
		}
	}
	if len(rows) == 0 {
		return nil
	}

	var del []libdns.Record
	for _, r := range rows {
		if !r.Adopted && !keep[strings.ToLower(r.Name)] { // an adopted or kept record stays in the zone; only its row goes
			del = append(del, rr(r.Name, r.Type, r.Value))
		}
	}
	// Delete matches name, type and value: a record edited since stays. No
	// provider (its connection cannot be opened): the rows go, the records stay.
	if len(del) > 0 && a != nil {
		d, err := l.rows.GetByName(ctx, zone)
		if err != nil {
			return err
		}
		if err := l.WithZone(ctx, id, a, zone, func(p Provider) error {
			live, err := p.Get(ctx, zone)
			if err != nil {
				return err
			}
			if err := checkWrite(d, live, del, nil, func(x libdns.RR) bool { return ours(x, rows, zone) }); err != nil {
				return err
			}
			_, err = p.Delete(ctx, zone, del)
			return err
		}); err != nil {
			return err
		}
	}
	for _, r := range rows {
		if err := l.recs.Delete(ctx, r.ID); err != nil {
			return err
		}
	}
	return nil
}
