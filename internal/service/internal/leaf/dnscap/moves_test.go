package dnscap

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/libdns/libdns"

	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/internal/storetest"
)

const (
	oldIP = "203.0.113.9"
	newIP = "198.51.100.7"
)

// zoneFake is a provider that keeps its zones, options and all.
type zoneFake struct {
	fake
	mu         sync.Mutex
	zs         map[string][]libdns.Record
	failGet    map[string]bool
	failDelete bool
	gets       int
	writes     int
}

func (z *zoneFake) Get(_ context.Context, zone string) ([]libdns.Record, error) {
	z.mu.Lock()
	defer z.mu.Unlock()
	z.gets++
	if z.failGet[zone] {
		return nil, errors.New("down")
	}
	return slices.Clone(z.zs[zone]), nil
}

func (z *zoneFake) Append(_ context.Context, zone string, rs []libdns.Record) ([]libdns.Record, error) {
	z.mu.Lock()
	defer z.mu.Unlock()
	z.writes++
	z.zs[zone] = append(z.zs[zone], rs...)
	return rs, nil
}

func (z *zoneFake) Delete(_ context.Context, zone string, rs []libdns.Record) ([]libdns.Record, error) {
	z.mu.Lock()
	defer z.mu.Unlock()
	z.writes++
	if z.failDelete {
		return nil, errors.New("delete refused")
	}
	z.zs[zone] = slices.DeleteFunc(z.zs[zone], func(x libdns.Record) bool {
		return slices.ContainsFunc(rs, func(r libdns.Record) bool {
			a, b := x.RR(), r.RR()
			return strings.EqualFold(a.Name, b.Name) && a.Type == b.Type && sameData(a.Type, a.Data, b.Data)
		})
	})
	return rs, nil
}

// replacer is a zoneFake that also changes a zone in one step.
type replacer struct{ *zoneFake }

func (r replacer) Replace(ctx context.Context, zone string, del, put []libdns.Record) error {
	if _, err := r.zoneFake.Delete(ctx, zone, del); err != nil {
		return err
	}
	_, err := r.zoneFake.Append(ctx, zone, put)
	return err
}

func (z *zoneFake) data(zone string) []libdns.Record {
	z.mu.Lock()
	defer z.mu.Unlock()
	return slices.Clone(z.zs[zone])
}

type moveEnv struct {
	t  *testing.T
	st *store.Store
	l  *Leaf
	pv Provider
	z  *zoneFake
}

func newMoveEnv(t *testing.T, withReplace bool, domains ...store.DNSDomain) *moveEnv {
	t.Helper()
	ctx := context.Background()
	st := storetest.Store(t)
	if err := st.Connectors.Create(ctx, store.Connector{ID: "c1", Kind: "x", Name: "x", Host: "x", Capabilities: store.StringList{"dns"}, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	z := &zoneFake{zs: map[string][]libdns.Record{}, failGet: map[string]bool{}}
	for _, d := range domains {
		d.ConnectorID, d.CreatedAt = "c1", time.Now()
		if err := st.DNSDomains.Create(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	e := &moveEnv{t: t, st: st, l: New(st.DNSDomains, st.DNSRecords), pv: z, z: z}
	if withReplace {
		e.pv = replacer{z}
	}
	return e
}

func a(name, ip string) libdns.RR {
	return libdns.RR{Name: name, Type: "A", Data: ip, TTL: time.Hour}
}

func (e *moveEnv) row(zone, name, value string, f func(*store.DNSRecord)) {
	e.t.Helper()
	r := store.DNSRecord{ID: zone + "/" + name, DNSDomainID: &zone, Zone: zone + ".dev", Name: name, Type: "A", Value: value, TTL: TTL, Kind: store.RecordApp, CreatedAt: time.Now()}
	if f != nil {
		f(&r)
	}
	if err := e.st.DNSRecords.Create(context.Background(), r); err != nil {
		e.t.Fatal(err)
	}
}

func (e *moveEnv) run(wants []Want, replace map[string]bool, moves ...Move) ([]ZoneMoved, error) {
	var done []ZoneMoved
	ctx := WithMoves(context.Background(), moves, func(z ZoneMoved) { done = append(done, z) })
	err := e.l.Reconcile(ctx, func(context.Context) ([]Want, error) { return wants, nil }, replace,
		func(context.Context, string, *string) (Provider, error) { return e.pv, nil })
	return done, err
}

func (e *moveEnv) rows() map[string]store.DNSRecord {
	rs, err := e.st.DNSRecords.List(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	out := map[string]store.DNSRecord{}
	for _, r := range rs {
		out[r.Name] = r
	}
	return out
}

func names(rs []MovedRecord) []string {
	var out []string
	for _, r := range rs {
		out = append(out, r.Name)
	}
	slices.Sort(out)
	return out
}

func find(rs []libdns.Record, name string) []libdns.Record {
	var out []libdns.Record
	for _, r := range rs {
		if strings.EqualFold(r.RR().Name, name) {
			out = append(out, r)
		}
	}
	return out
}

func mv(zones ...string) Move { return Move{Old: oldIP, New: newIP, Zones: zones} }

// A foreign A at Old moves with its TTL and options; a zone with only
// foreign records is visited; the others stay byte for byte; a record
// outside the scope is listed in Left and stays.
func TestMoveForeignKeepsTTLOptionsAndScope(t *testing.T) {
	for _, withReplace := range []bool{true, false} {
		e := newMoveEnv(t, withReplace, store.DNSDomain{ID: "z", Name: "z.dev", Scope: "app.z.dev"})
		prox := connectors.OptRecord{Rec: a("x.app", oldIP), Options: map[string]string{"proxied": "true"}}
		others := []libdns.Record{
			libdns.RR{Name: "@", Type: "MX", Data: "mail.z.dev", TTL: time.Hour},
			libdns.RR{Name: "@", Type: "TXT", Data: oldIP, TTL: time.Hour},
			libdns.RR{Name: "@", Type: "CAA", Data: "0 issue \"x.org\"", TTL: time.Hour},
			libdns.RR{Name: "v6.app", Type: "AAAA", Data: "2001:db8::1", TTL: time.Hour},
			libdns.RR{Name: "cn.app", Type: "CNAME", Data: "x.app.z.dev.", TTL: time.Hour},
			a("other.app", "192.0.2.1"),
			a("www", oldIP), // outside the scope
		}
		e.z.zs["z.dev"] = append([]libdns.Record{prox, a("plain.app", oldIP)}, others...)
		done, err := e.run(nil, nil, mv("z.dev"))
		if err != nil || len(done) != 1 {
			t.Fatalf("replace=%v: done %v err %v", withReplace, done, err)
		}
		if got := names(done[0].Moved); !slices.Equal(got, []string{"plain.app", "x.app"}) {
			t.Errorf("moved %v", got)
		}
		if got := names(done[0].Left); !slices.Equal(got, []string{"www"}) || !done[0].Left[0].Foreign {
			t.Errorf("left %+v", done[0].Left)
		}
		live := e.z.data("z.dev")
		o, ok := find(live, "x.app")[0].(connectors.OptRecord)
		if !ok || o.Options["proxied"] != "true" || o.Rec.Data != newIP || o.Rec.TTL != time.Hour || len(find(live, "x.app")) != 1 {
			t.Errorf("proxied record: %+v", find(live, "x.app"))
		}
		if p := find(live, "plain.app"); len(p) != 1 || p[0].RR() != a("plain.app", newIP) {
			t.Errorf("plain record: %+v", p)
		}
		for _, r := range others {
			if f := find(live, r.RR().Name); !slices.ContainsFunc(f, func(x libdns.Record) bool { return x.RR() == r.RR() }) {
				t.Errorf("record changed: %+v", r)
			}
		}
		if len(e.rows()) != 0 {
			t.Errorf("foreign move made rows: %v", e.rows())
		}
	}
}

// Held and adopted rows (no want) move with their record and stay stackr's.
func TestMoveHeldAndAdoptedRowsStayOurs(t *testing.T) {
	for _, withReplace := range []bool{true, false} {
		e := newMoveEnv(t, withReplace, store.DNSDomain{ID: "z", Name: "z.dev"})
		e.z.zs["z.dev"] = []libdns.Record{a("held", oldIP), a("adopted", oldIP)}
		e.row("z", "held", oldIP, nil)
		e.row("z", "adopted", oldIP, func(r *store.DNSRecord) { r.Adopted = true })
		wants := []Want{{DNSDomainID: "z", Zone: "z.dev", Name: "held", Type: "A", Value: oldIP, Hold: true}}
		done, err := e.run(wants, nil, mv("z.dev"))
		if err != nil || len(done) != 1 || len(done[0].Moved) != 2 {
			t.Fatalf("done %+v err %v", done, err)
		}
		for _, m := range done[0].Moved {
			if m.Foreign {
				t.Errorf("%s listed foreign", m.Name)
			}
		}
		live, rows := e.z.data("z.dev"), e.rows()
		for _, n := range []string{"held", "adopted"} {
			if f := find(live, n); len(f) != 1 || f[0].RR().Data != newIP || rows[n].Value != newIP || !ours(f[0].RR(), []store.DNSRecord{rows[n]}, "z.dev") {
				t.Errorf("%s: live %+v row %+v", n, f, rows[n])
			}
		}
		// idle again: the second run finds nothing to move
		if done, err = e.run(wants, nil, mv("z.dev")); err != nil || len(done) != 1 || len(done[0].Moved) != 0 {
			t.Errorf("second run: %+v %v", done, err)
		}
	}
}

// New already there under the same name: only the old one goes.
func TestMoveNewAlreadyThere(t *testing.T) {
	e := newMoveEnv(t, true, store.DNSDomain{ID: "z", Name: "z.dev"})
	e.z.zs["z.dev"] = []libdns.Record{a("app", oldIP), a("app", newIP)}
	if _, err := e.run(nil, nil, mv("z.dev")); err != nil {
		t.Fatal(err)
	}
	if f := find(e.z.data("z.dev"), "app"); len(f) != 1 || f[0].RR().Data != newIP {
		t.Errorf("live %+v", f)
	}
}

// An own record with a want is left to the normal sync: written once, and
// listed as moved only because it lands on New. A foreign one next to it in
// the same write moves too. A want that goes elsewhere is not listed.
func TestMoveOwnWithWantAndForeignInOneWrite(t *testing.T) {
	for _, withReplace := range []bool{true, false} {
		e := newMoveEnv(t, withReplace, store.DNSDomain{ID: "z", Name: "z.dev"})
		e.z.zs["z.dev"] = []libdns.Record{a("app", oldIP), a("far", oldIP), a("hand", oldIP)}
		e.row("z", "app", oldIP, nil)
		e.row("z", "far", oldIP, nil)
		wants := []Want{
			{DNSDomainID: "z", Zone: "z.dev", Name: "app", Type: "A", Value: newIP},
			{DNSDomainID: "z", Zone: "z.dev", Name: "far", Type: "A", Value: "192.0.2.50"},
		}
		done, err := e.run(wants, nil, mv("z.dev"))
		if err != nil || len(done) != 1 {
			t.Fatalf("done %+v err %v", done, err)
		}
		if got := names(done[0].Moved); !slices.Equal(got, []string{"app", "hand"}) {
			t.Errorf("moved %v", got)
		}
		live := e.z.data("z.dev")
		if f := find(live, "app"); len(f) != 1 || f[0].RR().Data != newIP {
			t.Errorf("app %+v", f)
		}
		if f := find(live, "far"); len(f) != 1 || f[0].RR().Data != "192.0.2.50" {
			t.Errorf("far %+v", f)
		}
		if f := find(live, "hand"); len(f) != 1 || f[0].RR().Data != newIP {
			t.Errorf("hand %+v", f)
		}
		if r := e.rows(); r["app"].Value != newIP || len(r) != 2 {
			t.Errorf("rows %v", r)
		}
	}
}

// A foreign A at Old on a name stackr wants: without replace it is taken
// (as today) and moved; with replace it is taken over and not listed.
func TestMoveForeignOnWantedName(t *testing.T) {
	wants := []Want{{DNSDomainID: "z", Zone: "z.dev", Name: "app", Type: "A", Value: "192.0.2.50"}}
	e := newMoveEnv(t, true, store.DNSDomain{ID: "z", Name: "z.dev"})
	e.z.zs["z.dev"] = []libdns.Record{a("app", oldIP)}
	done, err := e.run(wants, nil, mv("z.dev"))
	var taken *RecordTaken
	if !errors.As(err, &taken) || len(done) != 1 || len(done[0].Moved) != 1 {
		t.Fatalf("done %+v err %v", done, err)
	}
	if f := e.z.data("z.dev"); len(f) != 1 || f[0].RR().Data != newIP || len(e.rows()) != 0 {
		t.Errorf("live %+v rows %v", f, e.rows())
	}

	e = newMoveEnv(t, true, store.DNSDomain{ID: "z", Name: "z.dev"})
	e.z.zs["z.dev"] = []libdns.Record{a("app", oldIP)}
	done, err = e.run(wants, map[string]bool{"app.z.dev": true}, mv("z.dev"))
	if err != nil || len(done) != 1 || len(done[0].Moved) != 0 {
		t.Fatalf("done %+v err %v", done, err)
	}
	if f := e.z.data("z.dev"); len(f) != 1 || f[0].RR().Data != "192.0.2.50" || e.rows()["app"].Value != "192.0.2.50" {
		t.Errorf("live %+v rows %v", f, e.rows())
	}
}

// One zone fails: the other finishes and is reported, the failed one is not;
// the next run finishes it.
func TestMoveFailedZoneIsDoneNextRun(t *testing.T) {
	e := newMoveEnv(t, true, store.DNSDomain{ID: "a", Name: "a.dev"}, store.DNSDomain{ID: "b", Name: "b.dev"})
	e.z.zs["a.dev"] = []libdns.Record{a("x", oldIP)}
	e.z.zs["b.dev"] = []libdns.Record{a("x", oldIP)}
	e.z.failGet["a.dev"] = true
	done, err := e.run(nil, nil, mv("a.dev", "b.dev"))
	if err == nil || len(done) != 1 || done[0].Zone != "b.dev" {
		t.Fatalf("done %+v err %v", done, err)
	}
	delete(e.z.failGet, "a.dev")
	done, err = e.run(nil, nil, mv("a.dev", "b.dev"))
	if err != nil || len(done) != 2 {
		t.Fatalf("done %+v err %v", done, err)
	}
	for _, z := range []string{"a.dev", "b.dev"} {
		if f := e.z.data(z); len(f) != 1 || f[0].RR().Data != newIP {
			t.Errorf("%s: %+v", z, f)
		}
	}
}

// Without Replace the put lands first: a failed delete leaves both records,
// reports nothing and keeps the row, and the next run only removes the old.
func TestMoveStepPathHalfFailedRunsAgain(t *testing.T) {
	e := newMoveEnv(t, false, store.DNSDomain{ID: "z", Name: "z.dev"})
	e.z.zs["z.dev"] = []libdns.Record{a("held", oldIP)}
	e.row("z", "held", oldIP, nil)
	held := []Want{{DNSDomainID: "z", Zone: "z.dev", Name: "held", Type: "A", Value: oldIP, Hold: true}}
	e.z.failDelete = true
	done, err := e.run(held, nil, mv("z.dev"))
	if err == nil || len(done) != 0 {
		t.Fatalf("done %+v err %v", done, err)
	}
	if f := find(e.z.data("z.dev"), "held"); len(f) != 2 || e.rows()["held"].Value != oldIP {
		t.Fatalf("live %+v rows %v", f, e.rows())
	}
	e.z.failDelete = false
	done, err = e.run(held, nil, mv("z.dev"))
	if err != nil || len(done) != 1 || len(done[0].Moved) != 1 {
		t.Fatalf("done %+v err %v", done, err)
	}
	if f := find(e.z.data("z.dev"), "held"); len(f) != 1 || f[0].RR().Data != newIP || e.rows()["held"].Value != newIP {
		t.Errorf("live %+v rows %v", f, e.rows())
	}
}

// A zone no longer managed is done with nothing moved and no provider call.
func TestMoveUnmanagedZone(t *testing.T) {
	e := newMoveEnv(t, true)
	done, err := e.run(nil, nil, mv("gone.dev"))
	if err != nil || len(done) != 1 || done[0].Zone != "gone.dev" || len(done[0].Moved)+len(done[0].Left) != 0 || e.z.gets != 0 {
		t.Errorf("done %+v err %v gets %d", done, err, e.z.gets)
	}
}

// No moves: an idle zone makes no provider call.
func TestNoMovesIsIdle(t *testing.T) {
	e := newMoveEnv(t, true, store.DNSDomain{ID: "z", Name: "z.dev"})
	e.z.zs["z.dev"] = []libdns.Record{a("app", oldIP)}
	e.row("z", "app", oldIP, nil)
	wants := []Want{{DNSDomainID: "z", Zone: "z.dev", Name: "app", Type: "A", Value: oldIP}}
	if _, err := e.run(wants, nil); err != nil {
		t.Fatal(err)
	}
	if e.z.gets != 0 || e.z.writes != 0 {
		t.Errorf("gets %d writes %d", e.z.gets, e.z.writes)
	}
}

// The held panel name makes Reconcile run twice: a zone is reported once.
func TestMoveReportedOnceOverTwoPasses(t *testing.T) {
	e := newMoveEnv(t, true, store.DNSDomain{ID: "z", Name: "z.dev"})
	e.z.zs["z.dev"] = []libdns.Record{a("old", oldIP), a("hand", oldIP)}
	e.row("z", "old", oldIP, func(r *store.DNSRecord) { r.Kind = store.RecordName })
	wants := []Want{{DNSDomainID: "z", Zone: "z.dev", Name: "panel", Type: "A", Value: "192.0.2.50", Kind: store.RecordName}}
	done, err := e.run(wants, nil, mv("z.dev"))
	if err != nil || len(done) != 1 || names(done[0].Moved) == nil {
		t.Fatalf("done %+v err %v", done, err)
	}
	if r := e.rows(); len(r) != 1 || r["panel"].Value != "192.0.2.50" {
		t.Errorf("rows %v", r)
	}
	if f := find(e.z.data("z.dev"), "hand"); len(f) != 1 || f[0].RR().Data != newIP {
		t.Errorf("hand %+v", f)
	}
}
