package dnscap

import (
	"context"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/libdns/libdns"

	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// Move repoints the adopted A records at Old to New (see planMoves). Zones
// are the managed zones still to do.
type Move struct {
	Old, New string
	Zones    []string
}

// MovedRecord is one record a move touched, or left. Name is relative to
// the zone, "@" the apex.
type MovedRecord struct {
	Name, Type string
	Foreign    bool
}

// ZoneMoved is one zone's finished move. Left includes unselected
// records and records outside the connector's scope.
type ZoneMoved struct {
	Zone, Old, New string
	Moved, Left    []MovedRecord
}

type movesKey struct{}

// moveSet is a Reconcile's moves and which zones it has reported already,
// so the second pass of a held panel name never reports a zone twice.
type moveSet struct {
	moves []Move
	done  func(ZoneMoved)
	sent  map[string]bool
	mu    sync.Mutex
	skip  map[string]bool // hosts (Normal) ExcludeMove keeps out
}

// ExcludeMove keeps host's records out of the address moves of the
// Reconcile running with ctx. Call it from the wants func; with no moves it
// does nothing.
func ExcludeMove(ctx context.Context, host string) {
	m := movesOf(ctx)
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.skip == nil {
		m.skip = map[string]bool{}
	}
	m.skip[Normal(host)] = true
}

// WithMoves makes a Reconcile repoint the adopted A records at each move's
// Old inside its zones, also a zone with nothing else to do. done runs once per
// zone and move, after that zone's provider write and its table rows are
// saved; a zone that fails is not reported and is done again by the next run.
func WithMoves(ctx context.Context, moves []Move, done func(ZoneMoved)) context.Context {
	if len(moves) == 0 {
		return ctx
	}
	return context.WithValue(ctx, movesKey{}, &moveSet{moves: moves, done: done})
}

func movesOf(ctx context.Context) *moveSet {
	m, _ := ctx.Value(movesKey{}).(*moveSet)
	return m
}

// fresh is a copy with nothing reported yet: one per Reconcile.
func (m *moveSet) fresh(ctx context.Context) context.Context {
	return context.WithValue(ctx, movesKey{}, &moveSet{moves: m.moves, done: m.done, sent: map[string]bool{}, skip: map[string]bool{}})
}

func (m *moveSet) key(zone string, mv Move) string { return zone + "|" + mv.Old + "|" + mv.New }

func (m *moveSet) report(z ZoneMoved) {
	k := m.key(z.Zone, Move{Old: z.Old, New: z.New})
	if m.sent[k] {
		return
	}
	m.sent[k] = true
	if m.done != nil {
		m.done(z)
	}
}

// rowMove is a row of stackr's own that follows its record to a new value,
// or goes (drop) when New was there already: that record is not claimed.
type rowMove struct {
	row  store.DNSRecord
	name string // lower case, for the step path's pending maps
	to   string
	drop bool
}

// moveWork is a zone's moves against its live records.
type moveWork struct {
	del, put []libdns.Record
	rows     []rowMove
	out      []ZoneMoved
}

func hasA(rs []libdns.Record, name, data string) bool {
	return slices.ContainsFunc(rs, func(r libdns.Record) bool {
		y := r.RR()
		return strings.EqualFold(y.Name, name) && y.Type == "A" && sameData("A", y.Data, data)
	})
}

// planMoves is zw.moves against live, the zone's other changes (del, put)
// already decided. Only A records move; one outside d's scope is never
// touched (listed in Left), one this write already deletes is not moved as
// well, one stackr wants is left to the normal sync (listed as moved only
// when it really lands on New). Besides those, only a record the user
// adopted (ticked Manage) on d itself moves: never a held or excluded
// name, a custom or foreign record, or a row of another domain. It is
// replaced by a copy with New, so its TTL and options (proxied) survive,
// and its row follows; when the name has New already, only the old record
// goes and so does the row, so the record at New is never claimed.
func planMoves(d store.DNSDomain, zw zoneWork, live, del, put []libdns.Record, rows []store.DNSRecord) moveWork {
	var mw moveWork
	for _, m := range zw.moves {
		zm := ZoneMoved{Zone: d.Name, Old: m.Old, New: m.New}
		for _, r := range live {
			x := r.RR()
			if x.Type != "A" || !sameData("A", x.Data, m.Old) {
				continue
			}
			isOurs := ours(x, rows, d.Name)
			rec := MovedRecord{Name: x.Name, Type: "A", Foreign: !isOurs}
			if !isOurs || !InScope(d, x.Name) {
				zm.Left = append(zm.Left, rec)
				continue
			}
			if hasA(del, x.Name, x.Data) || hasA(mw.del, x.Name, x.Data) {
				// the normal sync repoints it, or a step-path retry deletes the old
				// record of a row that is at New already
				lands := hasA(put, x.Name, m.New) || hasA(live, x.Name, m.New) && ours(libdns.RR{Name: x.Name, Type: "A", Data: m.New}, rows, d.Name)
				if lands {
					zm.Moved = append(zm.Moved, rec)
				}
				continue
			}
			if zw.pinned[Normal(fqdn(d.Name, x.Name))] {
				continue
			}
			i := slices.IndexFunc(rows, func(o store.DNSRecord) bool {
				return o.Adopted && o.Kind != store.RecordCustom && deref(o.DNSDomainID) == d.ID && o.Zone == d.Name &&
					strings.EqualFold(o.Name, x.Name) && o.Type == "A" && sameData("A", o.Value, x.Data)
			})
			if i < 0 || zw.wanted[rowKey(rows[i])] || zw.wanted[rowCKey(rows[i])] {
				continue
			}
			mw.del = append(mw.del, x)
			rm := rowMove{row: rows[i], name: strings.ToLower(x.Name), to: m.New}
			if hasA(live, x.Name, m.New) && !hasA(del, x.Name, m.New) || hasA(put, x.Name, m.New) {
				rm.drop = true
			} else {
				n := x
				n.Data = m.New
				var p libdns.Record = n
				if o, ok := r.(connectors.OptRecord); ok {
					p = connectors.OptRecord{Rec: n, Options: maps.Clone(o.Options)}
				}
				mw.put = append(mw.put, p)
			}
			mw.rows = append(mw.rows, rm)
			zm.Moved = append(zm.Moved, rec)
		}
		mw.out = append(mw.out, zm)
	}
	return mw
}

// moveRows saves the rows of mw's records that landed: a name whose put is
// still pending keeps its old row, and the run is done again. A put that
// landed while its delete did not (the step path) moves the row anyway and
// leaves the old record owned by a custom row nothing wants, so the next
// sync deletes it; the record at New is never taken for someone else's.
func (l *Leaf) moveRows(ctx context.Context, mw moveWork, delPending, putPending map[string]bool) error {
	for _, m := range mw.rows {
		if m.drop {
			if delPending[m.name] {
				continue
			}
			if err := l.recs.Delete(ctx, m.row.ID); err != nil {
				return err
			}
			continue
		}
		if putPending[m.name] {
			continue
		}
		if delPending[m.name] {
			old := m.row
			old.ID, old.Kind, old.Adopted, old.DomainID, old.Options, old.CreatedAt = uuid.NewString(), store.RecordCustom, false, nil, nil, time.Now().UTC()
			if err := l.recs.Create(ctx, old); err != nil {
				return err
			}
		}
		m.row.Value = m.to
		if err := l.recs.Update(ctx, m.row); err != nil {
			return err
		}
	}
	return nil
}

// moveDone reports mw's zones once everything is written and saved.
func moveDone(ctx context.Context, mw moveWork) {
	if ms := movesOf(ctx); ms != nil {
		for _, z := range mw.out {
			ms.report(z)
		}
	}
}

// zeroMoves is the empty result of moves in zone.
func zeroMoves(zone string, ms []Move) []ZoneMoved {
	var out []ZoneMoved
	for _, m := range ms {
		out = append(out, ZoneMoved{Zone: zone, Old: m.Old, New: m.New})
	}
	return out
}
