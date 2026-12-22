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
	lostReply  bool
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
	if z.lostReply {
		return nil, errors.New("lost response")
	}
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
	if _, err := r.Delete(ctx, zone, del); err != nil {
		return err
	}
	_, err := r.Append(ctx, zone, put)
	return err
}

func (z *zoneFake) data(zone string) []libdns.Record {
	z.mu.Lock()
	defer z.mu.Unlock()
	return slices.Clone(z.zs[zone])
}

type moveEnv struct {
	t       *testing.T
	st      *store.Store
	l       *Leaf
	pv      Provider
	z       *zoneFake
	exclude []string // hosts the wants func passes to ExcludeMove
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
	err := e.l.Reconcile(ctx, func(ctx context.Context) ([]Want, error) {
		for _, h := range e.exclude {
			ExcludeMove(ctx, h)
		}
		return wants, nil
	}, replace,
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

func adopted(r *store.DNSRecord) { r.Adopted = true }

// An adopted A at Old moves with its TTL and options, its row follows; the
// other records stay byte for byte; a foreign A at Old stays; a record
// outside the scope is listed in Left and stays.
func TestMoveAdoptedKeepsTTLOptionsAndScope(t *testing.T) {
	for _, withReplace := range []bool{true, false} {
		e := newMoveEnv(t, withReplace, store.DNSDomain{ID: "z", Name: "z.dev", Scope: "app.z.dev"})
		e.row("z", "x.app", oldIP, adopted)
		e.row("z", "plain.app", oldIP, adopted)
		prox := connectors.OptRecord{Rec: a("x.app", oldIP), Options: map[string]string{"proxied": "true"}}
		others := []libdns.Record{
			libdns.RR{Name: "@", Type: "MX", Data: "mail.z.dev", TTL: time.Hour},
			libdns.RR{Name: "@", Type: "TXT", Data: oldIP, TTL: time.Hour},
			libdns.RR{Name: "@", Type: "CAA", Data: "0 issue \"x.org\"", TTL: time.Hour},
			libdns.RR{Name: "v6.app", Type: "AAAA", Data: "2001:db8::1", TTL: time.Hour},
			libdns.RR{Name: "cn.app", Type: "CNAME", Data: "x.app.z.dev.", TTL: time.Hour},
			a("other.app", "192.0.2.1"),
			a("f.app", oldIP), // foreign: not ticked
			a("www", oldIP),   // outside the scope
		}
		e.z.zs["z.dev"] = append([]libdns.Record{prox, a("plain.app", oldIP)}, others...)
		done, err := e.run(nil, nil, mv("z.dev"))
		if err != nil || len(done) != 1 {
			t.Fatalf("replace=%v: done %v err %v", withReplace, done, err)
		}
		if got := names(done[0].Moved); !slices.Equal(got, []string{"plain.app", "x.app"}) {
			t.Errorf("moved %v", got)
		}
		if got := names(done[0].Left); !slices.Equal(got, []string{"f.app", "www"}) || !done[0].Left[0].Foreign {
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
		if r := e.rows(); len(r) != 2 || r["x.app"].Value != newIP || r["plain.app"].Value != newIP {
			t.Errorf("rows %v", r)
		}
	}
}

// Only the ticked record moves: of two foreign records at Old one is
// adopted; held (also a held custom name), excluded (private), custom and
// another domain's rows all stay at Old. A second run has nothing to do.
func TestMoveOnlyAdoptedOfThisDomain(t *testing.T) {
	for _, withReplace := range []bool{true, false} {
		e := newMoveEnv(t, withReplace, store.DNSDomain{ID: "z", Name: "z.dev"}, store.DNSDomain{ID: "y", Name: "y.dev"})
		stay := []string{"two", "held", "hc", "priv", "cust", "stale"}
		for _, n := range append([]string{"one"}, stay...) {
			e.z.zs["z.dev"] = append(e.z.zs["z.dev"], a(n, oldIP))
		}
		e.row("z", "one", oldIP, adopted)
		e.row("z", "held", oldIP, adopted)
		e.row("z", "hc", oldIP, adopted)
		e.row("z", "priv", oldIP, adopted)
		e.row("z", "cust", oldIP, func(r *store.DNSRecord) { r.Kind = store.RecordCustom })
		y := "y"
		e.row("z", "stale", oldIP, func(r *store.DNSRecord) { r.Adopted, r.DNSDomainID = true, &y })
		e.exclude = []string{"PRIV.z.dev."}
		wants := []Want{
			{DNSDomainID: "z", Zone: "z.dev", Name: "held", Hold: true},
			{DNSDomainID: "z", Zone: "z.dev", Name: "hc", Kind: store.RecordCustom, Hold: true},
			{DNSDomainID: "z", Zone: "z.dev", Name: "cust", Type: "A", Value: oldIP, Kind: store.RecordCustom},
		}
		done, err := e.run(wants, nil, mv("z.dev"))
		if err != nil || len(done) != 1 || !slices.Equal(names(done[0].Moved), []string{"one"}) || done[0].Moved[0].Foreign {
			t.Fatalf("replace=%v: done %+v err %v", withReplace, done, err)
		}
		live, rows := e.z.data("z.dev"), e.rows()
		if f := find(live, "one"); len(f) != 1 || f[0].RR().Data != newIP || rows["one"].Value != newIP {
			t.Errorf("one: live %+v row %+v", f, rows["one"])
		}
		for _, n := range stay {
			if f := find(live, n); len(f) != 1 || f[0].RR().Data != oldIP {
				t.Errorf("%s moved: %+v", n, f)
			}
			if r, ok := rows[n]; ok && r.Value != oldIP {
				t.Errorf("%s row moved: %+v", n, r)
			}
		}
		if _, ok := rows["two"]; ok {
			t.Error("foreign record got a row")
		}
		if done, err = e.run(wants, nil, mv("z.dev")); err != nil || len(done) != 1 || len(done[0].Moved) != 0 {
			t.Errorf("second run: %+v %v", done, err)
		}
	}
}

// Manage unticked between a failed run and its retry: the retry leaves the
// record where it is.
func TestMoveRevokedBeforeRetry(t *testing.T) {
	e := newMoveEnv(t, true, store.DNSDomain{ID: "z", Name: "z.dev"})
	e.z.zs["z.dev"] = []libdns.Record{a("app", oldIP)}
	e.row("z", "app", oldIP, adopted)
	e.z.failGet["z.dev"] = true
	if done, err := e.run(nil, nil, mv("z.dev")); err == nil || len(done) != 0 {
		t.Fatalf("done %+v err %v", done, err)
	}
	delete(e.z.failGet, "z.dev")
	if err := e.st.DNSRecords.Delete(context.Background(), "z/app"); err != nil {
		t.Fatal(err)
	}
	done, err := e.run(nil, nil, mv("z.dev"))
	if err != nil || len(done) != 1 || len(done[0].Moved) != 0 {
		t.Fatalf("done %+v err %v", done, err)
	}
	if f := e.z.data("z.dev"); len(f) != 1 || f[0].RR().Data != oldIP || len(e.rows()) != 0 {
		t.Errorf("live %+v rows %v", f, e.rows())
	}
}

// A move back while a half-failed move's old record waits for its delete
// (a custom row nothing wants): the name keeps an A at the new address and
// the adopted row follows it; it never ends up bare.
func TestMoveBackOverPendingDelete(t *testing.T) {
	for _, withReplace := range []bool{true, false} {
		e := newMoveEnv(t, withReplace, store.DNSDomain{ID: "z", Name: "z.dev"})
		e.z.zs["z.dev"] = []libdns.Record{a("app", oldIP), a("app", newIP)}
		e.row("z", "app", newIP, adopted)
		e.row("z", "app", oldIP, func(r *store.DNSRecord) { r.ID, r.Kind = "z/app-old", store.RecordCustom })
		if _, err := e.run(nil, nil, Move{Old: newIP, New: oldIP, Zones: []string{"z.dev"}}); err != nil {
			t.Fatal(err)
		}
		f := find(e.z.data("z.dev"), "app")
		rs, _ := e.st.DNSRecords.List(context.Background())
		if len(f) == 0 || slices.ContainsFunc(f, func(r libdns.Record) bool { return r.RR().Data != oldIP }) ||
			len(rs) != 1 || !rs[0].Adopted || rs[0].Value != oldIP {
			t.Errorf("replace=%v: live %+v rows %+v", withReplace, f, rs)
		}
	}
}

// New already there under the same name, not stackr's: only the old one
// goes, with its row; the record at New is not claimed.
func TestMoveNewAlreadyThere(t *testing.T) {
	for _, withReplace := range []bool{true, false} {
		e := newMoveEnv(t, withReplace, store.DNSDomain{ID: "z", Name: "z.dev"})
		e.z.zs["z.dev"] = []libdns.Record{a("app", oldIP), a("app", newIP)}
		e.row("z", "app", oldIP, adopted)
		if _, err := e.run(nil, nil, mv("z.dev")); err != nil {
			t.Fatal(err)
		}
		if f := find(e.z.data("z.dev"), "app"); len(f) != 1 || f[0].RR().Data != newIP || len(e.rows()) != 0 {
			t.Errorf("replace=%v: live %+v rows %v", withReplace, f, e.rows())
		}
	}
}

// An own record with a want is left to the normal sync: written once, and
// listed as moved only because it lands on New. A foreign one next to it in
// the same write stays. A want that goes elsewhere is not listed.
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
		if got := names(done[0].Moved); !slices.Equal(got, []string{"app"}) {
			t.Errorf("moved %v", got)
		}
		live := e.z.data("z.dev")
		if f := find(live, "app"); len(f) != 1 || f[0].RR().Data != newIP {
			t.Errorf("app %+v", f)
		}
		if f := find(live, "far"); len(f) != 1 || f[0].RR().Data != "192.0.2.50" {
			t.Errorf("far %+v", f)
		}
		if f := find(live, "hand"); len(f) != 1 || f[0].RR().Data != oldIP {
			t.Errorf("hand %+v", f)
		}
		if r := e.rows(); r["app"].Value != newIP || len(r) != 2 {
			t.Errorf("rows %v", r)
		}
	}
}

// A foreign A at Old on a name stackr wants: without replace it is taken
// and stays as it is; with replace it is taken over and not listed.
func TestMoveForeignOnWantedName(t *testing.T) {
	wants := []Want{{DNSDomainID: "z", Zone: "z.dev", Name: "app", Type: "A", Value: "192.0.2.50"}}
	e := newMoveEnv(t, true, store.DNSDomain{ID: "z", Name: "z.dev"})
	e.z.zs["z.dev"] = []libdns.Record{a("app", oldIP)}
	done, err := e.run(wants, nil, mv("z.dev"))
	var taken *RecordTaken
	if !errors.As(err, &taken) || len(done) != 1 || len(done[0].Moved) != 0 {
		t.Fatalf("done %+v err %v", done, err)
	}
	if f := e.z.data("z.dev"); len(f) != 1 || f[0].RR().Data != oldIP || len(e.rows()) != 0 {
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
	e.row("a", "x", oldIP, adopted)
	e.row("b", "x", oldIP, adopted)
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
	e.z.zs["z.dev"] = []libdns.Record{a("app", oldIP)}
	e.row("z", "app", oldIP, adopted)
	e.z.failDelete = true
	done, err := e.run(nil, nil, mv("z.dev"))
	if err == nil || len(done) != 0 {
		t.Fatalf("done %+v err %v", done, err)
	}
	// the put landed: the row is at New, the old record is a custom row's
	rs, _ := e.st.DNSRecords.List(context.Background())
	if f := find(e.z.data("z.dev"), "app"); len(f) != 2 || len(rs) != 2 ||
		!slices.ContainsFunc(rs, func(r store.DNSRecord) bool { return r.Adopted && r.Value == newIP }) ||
		!slices.ContainsFunc(rs, func(r store.DNSRecord) bool { return r.Kind == store.RecordCustom && r.Value == oldIP }) {
		t.Fatalf("live %+v rows %+v", f, rs)
	}
	e.z.failDelete = false
	done, err = e.run(nil, nil, mv("z.dev"))
	if err != nil || len(done) != 1 || len(done[0].Moved) != 1 {
		t.Fatalf("done %+v err %v", done, err)
	}
	if f := find(e.z.data("z.dev"), "app"); len(f) != 1 || f[0].RR().Data != newIP || e.rows()["app"].Value != newIP {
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
	e.row("z", "hand", oldIP, adopted)
	wants := []Want{{DNSDomainID: "z", Zone: "z.dev", Name: "panel", Type: "A", Value: "192.0.2.50", Kind: store.RecordName}}
	done, err := e.run(wants, nil, mv("z.dev"))
	if err != nil || len(done) != 1 || names(done[0].Moved) == nil {
		t.Fatalf("done %+v err %v", done, err)
	}
	if r := e.rows(); len(r) != 2 || r["panel"].Value != "192.0.2.50" || r["hand"].Value != newIP {
		t.Errorf("rows %v", r)
	}
	if f := find(e.z.data("z.dev"), "hand"); len(f) != 1 || f[0].RR().Data != newIP {
		t.Errorf("hand %+v", f)
	}
}

func TestAdoptedMoveLostReply(t *testing.T) {
	for _, replace := range []bool{true, false} {
		e := newMoveEnv(t, replace, store.DNSDomain{ID: "z", Name: "z.dev"})
		e.z.zs["z.dev"] = []libdns.Record{a("shop", oldIP)}
		e.row("z", "shop", oldIP, adopted)
		e.z.lostReply = true
		if done, err := e.run(nil, nil, mv("z.dev")); err == nil || len(done) != 0 {
			t.Fatalf("lost response reported success: %v %v", done, err)
		}
		if row := e.rows()["shop"]; !row.Adopted || row.Value != newIP {
			t.Fatalf("replace=%v: lost adoption: %+v", replace, row)
		}
	}
}
