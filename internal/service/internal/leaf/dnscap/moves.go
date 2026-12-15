package dnscap

import (
	"context"
	"maps"
	"slices"
	"strings"

	"github.com/libdns/libdns"

	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// Move repoints every live A at Old to New. Zones are the managed zones
// still to do.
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

// ZoneMoved is one zone's finished move. Left is what sits outside the
// connector's scope.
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
}

// WithMoves makes a Reconcile repoint the live A records at each move's Old
// inside its zones, also a zone with nothing else to do. done runs once per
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
	return context.WithValue(ctx, movesKey{}, &moveSet{moves: m.moves, done: m.done, sent: map[string]bool{}})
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

// rowMove is a row of stackr's own that follows its record to a new value.
type rowMove struct {
	row  store.DNSRecord
	name string // lower case, for the step path's pending maps
	to   string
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
// touched, one this write already takes over or deletes is not moved as
// well, one stackr wants is left to the normal sync (which repoints it, and
// is listed as moved only when it really lands on New). A record of stackr's
// without a want (held, adopted) is replaced and its row follows, so it does
// not turn foreign; a held row that also has a want elsewhere in the
// same zone is simply one with a want. A foreign record is replaced by a
// copy with New, so its TTL and options (proxied) survive; it gets no row.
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
			if !InScope(d, x.Name) {
				zm.Left = append(zm.Left, rec)
				continue
			}
			if hasA(del, x.Name, x.Data) || hasA(mw.del, x.Name, x.Data) {
				if isOurs && hasA(put, x.Name, m.New) { // the normal sync repoints it
					zm.Moved = append(zm.Moved, rec)
				}
				continue
			}
			if slices.ContainsFunc(zw.custom, func(w Want) bool {
				return strings.EqualFold(w.Name, x.Name) && w.Type == "A" && sameData("A", w.Value, m.Old)
			}) {
				continue
			}
			var own []store.DNSRecord
			for _, o := range rows {
				if o.Zone == d.Name && strings.EqualFold(o.Name, x.Name) && o.Type == "A" && sameData("A", o.Value, x.Data) &&
					!slices.ContainsFunc(zw.drop, func(g store.DNSRecord) bool { return g.ID == o.ID }) {
					own = append(own, o)
				}
			}
			if slices.ContainsFunc(own, func(o store.DNSRecord) bool { return zw.wanted[rowKey(o)] || zw.wanted[rowCKey(o)] }) {
				continue
			}
			rec.Foreign = len(own) == 0
			mw.del = append(mw.del, x)
			if !hasA(live, x.Name, m.New) && !hasA(put, x.Name, m.New) && !hasA(mw.put, x.Name, m.New) {
				n := x
				n.Data = m.New
				var p libdns.Record = n
				if o, ok := r.(connectors.OptRecord); ok {
					p = connectors.OptRecord{Rec: n, Options: maps.Clone(o.Options)}
				}
				mw.put = append(mw.put, p)
			}
			for _, o := range own {
				mw.rows = append(mw.rows, rowMove{row: o, name: strings.ToLower(o.Name), to: m.New})
			}
			zm.Moved = append(zm.Moved, rec)
		}
		mw.out = append(mw.out, zm)
	}
	return mw
}

// moveRows saves the rows of mw's records that landed: a name whose delete
// or put is still pending keeps its old row, and the run is done again.
func (l *Leaf) moveRows(ctx context.Context, mw moveWork, delPending, putPending map[string]bool) error {
	for _, m := range mw.rows {
		if delPending[m.name] || putPending[m.name] {
			continue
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
