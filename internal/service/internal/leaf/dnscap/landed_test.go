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

	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/internal/storetest"
)

// memZone is a provider that keeps its records and, while fault is set,
// applies a write and then answers an error (the fake Cloudflare saving its
// state failed after the batch ran).
type memZone struct {
	mu     sync.Mutex
	recs   []libdns.Record
	fault  bool
	refuse bool // with fault: the write is refused, not applied
	noGet  bool // reads fail
	plain  bool // writes drop the record's options
	// failGetAfterWrite: reads fail once a write has been tried
	failGetAfterWrite bool
	wrote             bool
	failNth, appends  int  // the nth Append is refused
	failDelNot        bool // with fault: deletes answer no error
}

func (m *memZone) Zones(context.Context) ([]Zone, error)  { return nil, nil }
func (m *memZone) TakeOver(context.Context, string) error { return nil }
func (m *memZone) Get(context.Context, string) ([]libdns.Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.noGet || m.failGetAfterWrite && m.wrote {
		return nil, errors.New("read failed")
	}
	return slices.Clone(m.recs), nil
}
func (m *memZone) err() error {
	if m.fault {
		return errors.New("Internal error (code 9000)")
	}
	return nil
}
func (m *memZone) Append(_ context.Context, _ string, rs []libdns.Record) ([]libdns.Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.wrote = true
	if m.appends++; m.failNth > 0 && m.appends == m.failNth {
		return nil, errors.New("refused")
	}
	m.put(rs)
	return rs, m.err()
}
func (m *memZone) put(rs []libdns.Record) {
	if m.fault && m.refuse {
		return
	}
	for _, r := range rs {
		if m.plain {
			r = r.RR()
		}
		m.recs = append(m.recs, r)
	}
}
func (m *memZone) Set(ctx context.Context, z string, rs []libdns.Record) ([]libdns.Record, error) {
	return m.Append(ctx, z, rs)
}
func (m *memZone) Delete(_ context.Context, _ string, rs []libdns.Record) ([]libdns.Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.del(rs)
	if m.failDelNot {
		return rs, nil
	}
	return rs, m.err()
}
func (m *memZone) del(rs []libdns.Record) {
	if m.fault && m.refuse {
		return
	}
	m.recs = slices.DeleteFunc(m.recs, func(x libdns.Record) bool {
		return slices.ContainsFunc(rs, func(d libdns.Record) bool {
			a, b := x.RR(), d.RR()
			return strings.EqualFold(a.Name, b.Name) && a.Type == b.Type && a.Data == b.Data
		})
	})
}

type replZone struct{ *memZone }

func (m replZone) Replace(_ context.Context, _ string, del, put []libdns.Record) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.wrote = true
	m.del(del)
	m.put(put)
	return m.err()
}

// A write that landed but answered an error leaves a record with no row.
// Once the provider works again it is ours (it is what the failed write
// put): kept when still wanted, deleted when not, never "someone else's".
func TestLandedWriteWithAnErrorIsOursAgain(t *testing.T) {
	for _, repl := range []bool{true, false} {
		for _, still := range []bool{true, false} {
			name := map[bool]string{true: "replace", false: "steps"}[repl] + map[bool]string{true: "/still wanted", false: "/gone"}[still]
			t.Run(name, func(t *testing.T) {
				ctx := context.Background()
				st := storetest.Store(t)
				must := func(err error) {
					t.Helper()
					if err != nil {
						t.Fatal(err)
					}
				}
				must(st.Connectors.Create(ctx, store.Connector{ID: "c1", Kind: "x", Name: "x", Host: "x", Capabilities: store.StringList{"dns"}, CreatedAt: time.Now()}))
				must(st.DNSDomains.Create(ctx, store.DNSDomain{ID: "d", ConnectorID: "c1", Name: "a.dev", CreatedAt: time.Now()}))
				mz := &memZone{}
				var pv Provider = mz
				if repl {
					pv = replZone{mz}
				}
				l := New(st.DNSDomains, st.DNSRecords)
				w := Want{DNSDomainID: "d", Zone: "a.dev", Name: "app", Type: "A", Value: "203.0.113.1"}
				run := func(ws ...Want) error {
					return l.Reconcile(ctx, func(context.Context) ([]Want, error) { return ws, nil }, nil,
						func(context.Context, string, *string) (Provider, error) { return pv, nil })
				}
				mz.fault = true
				if err := run(w); err == nil {
					t.Fatal("the faulty write reported no error")
				}
				mz.fault = false
				var err error
				if still {
					err = run(w)
				} else {
					err = run()
				}
				var taken *RecordTaken
				if errors.As(err, &taken) {
					t.Fatalf("our own record reads as someone else's: %v", err)
				}
				must(err)
				rows, _ := st.DNSRecords.List(ctx)
				live, _ := mz.Get(ctx, "a.dev")
				if still && (len(rows) != 1 || len(live) != 1) {
					t.Fatalf("still wanted: rows %d, live %d, want 1 and 1", len(rows), len(live))
				}
				if !still && (len(rows) != 0 || len(live) != 0) {
					t.Fatalf("gone: rows %d, live %d, want 0 and 0 (a public record outlived its host)", len(rows), len(live))
				}
			})
		}
	}
}

// A foreign record equal to the want, never put by us, still asks.
func TestForeignRecordStillAsks(t *testing.T) {
	ctx := context.Background()
	st := storetest.Store(t)
	if err := st.Connectors.Create(ctx, store.Connector{ID: "c1", Kind: "x", Name: "x", Host: "x", Capabilities: store.StringList{"dns"}, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := st.DNSDomains.Create(ctx, store.DNSDomain{ID: "d", ConnectorID: "c1", Name: "a.dev", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	mz := &memZone{recs: []libdns.Record{rr("app", "A", "203.0.113.1")}}
	l := New(st.DNSDomains, st.DNSRecords)
	w := Want{DNSDomainID: "d", Zone: "a.dev", Name: "app", Type: "A", Value: "203.0.113.1"}
	err := l.Reconcile(ctx, func(context.Context) ([]Want, error) { return []Want{w}, nil }, nil,
		func(context.Context, string, *string) (Provider, error) { return mz, nil })
	var taken *RecordTaken
	if !errors.As(err, &taken) {
		t.Fatalf("a record stackr did not put was taken over silently: %v", err)
	}
}

// A delete that landed but answered an error keeps its row; the next sync
// finds the record gone and drops the row.
func TestLandedDeleteWithAnErrorHeals(t *testing.T) {
	for _, repl := range []bool{true, false} {
		ctx := context.Background()
		st := storetest.Store(t)
		must := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		must(st.Connectors.Create(ctx, store.Connector{ID: "c1", Kind: "x", Name: "x", Host: "x", Capabilities: store.StringList{"dns"}, CreatedAt: time.Now()}))
		must(st.DNSDomains.Create(ctx, store.DNSDomain{ID: "d", ConnectorID: "c1", Name: "a.dev", CreatedAt: time.Now()}))
		mz := &memZone{}
		var pv Provider = mz
		if repl {
			pv = replZone{mz}
		}
		l := New(st.DNSDomains, st.DNSRecords)
		w := Want{DNSDomainID: "d", Zone: "a.dev", Name: "app", Type: "A", Value: "203.0.113.1"}
		run := func(ws ...Want) error {
			return l.Reconcile(ctx, func(context.Context) ([]Want, error) { return ws, nil }, nil,
				func(context.Context, string, *string) (Provider, error) { return pv, nil })
		}
		must(run(w))
		mz.fault = true
		if err := run(); err == nil {
			t.Fatal("the faulty delete reported no error")
		}
		mz.fault = false
		must(run())
		rows, _ := st.DNSRecords.List(ctx)
		live, _ := mz.Get(ctx, "a.dev")
		if len(rows) != 0 || len(live) != 0 {
			t.Fatalf("replace=%v: rows %d, live %d, want 0 and 0", repl, len(rows), len(live))
		}
	}
}

func rigOf(t *testing.T, repl bool) (context.Context, *store.Store, *memZone, *Leaf, func(...Want) error) {
	t.Helper()
	ctx := context.Background()
	st := storetest.Store(t)
	if err := st.Connectors.Create(ctx, store.Connector{ID: "c1", Kind: "x", Name: "x", Host: "x", Capabilities: store.StringList{"dns"}, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := st.DNSDomains.Create(ctx, store.DNSDomain{ID: "d", ConnectorID: "c1", Name: "a.dev", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	mz := &memZone{}
	var pv Provider = mz
	if repl {
		pv = replZone{mz}
	}
	l := New(st.DNSDomains, st.DNSRecords)
	return ctx, st, mz, l, func(ws ...Want) error {
		return l.Reconcile(ctx, func(context.Context) ([]Want, error) { return ws, nil }, nil,
			func(context.Context, string, *string) (Provider, error) { return pv, nil })
	}
}

var appWant = Want{DNSDomainID: "d", Zone: "a.dev", Name: "app", Type: "A", Value: "203.0.113.1"}

// A write the provider refused made nothing. The same record made by hand
// afterwards is the user's: it still asks, and going private never deletes it.
func TestRefusedWriteThenSameRecordByHandIsNotOurs(t *testing.T) {
	for _, repl := range []bool{true, false} {
		ctx, st, mz, _, run := rigOf(t, repl)
		mz.fault, mz.refuse = true, true
		if err := run(appWant); err == nil {
			t.Fatal("the refused write reported no error")
		}
		mz.fault, mz.refuse = false, false
		mz.recs = append(mz.recs, rr("app", "A", "203.0.113.1")) // the user's own
		var taken *RecordTaken
		if err := run(appWant); !errors.As(err, &taken) {
			t.Fatalf("replace=%v: the user's record was taken over: %v", repl, err)
		}
		if err := run(); err != nil {
			t.Fatal(err)
		}
		rows, _ := st.DNSRecords.List(ctx)
		if live, _ := mz.Get(ctx, "a.dev"); len(live) != 1 || len(rows) != 0 {
			t.Fatalf("replace=%v: going private touched the user's record: live %d rows %d", repl, len(live), len(rows))
		}
	}
}

// Write failed and the read back failed too: unknown, so nothing is claimed.
func TestLandedWriteWithoutReadBackKeepsAsking(t *testing.T) {
	for _, repl := range []bool{true, false} {
		_, _, mz, _, run := rigOf(t, repl)
		mz.fault = true
		mz.noGet = false
		// the read before the write works; only the read back fails
		mz.failGetAfterWrite = true
		_ = run(appWant)
		mz.fault, mz.failGetAfterWrite, mz.noGet = false, false, false
		var taken *RecordTaken
		if err := run(appWant); !errors.As(err, &taken) {
			t.Fatalf("replace=%v: an unread write was adopted: %v", repl, err)
		}
	}
}

// A record the provider keeps without its options gets a row without them.
func TestLandedWriteRowCarriesOnlyLiveOptions(t *testing.T) {
	ctx, st, mz, _, run := rigOf(t, true)
	mz.fault, mz.plain = true, true
	w := appWant
	w.Options = map[string]string{"proxied": "true"}
	_ = run(w)
	rows, _ := st.DNSRecords.List(ctx)
	if len(rows) != 1 || len(rows[0].Options) != 0 {
		t.Fatalf("rows %+v, want one without options", rows)
	}
}

// Two puts, the first lands, the second never ran: one row.
func TestPartialStepWriteOwnsOnlyWhatLanded(t *testing.T) {
	ctx, st, mz, _, run := rigOf(t, false)
	mz.failNth = 2 // the second Append fails, refused
	b := appWant
	b.Name = "www"
	_ = run(appWant, b)
	rows, _ := st.DNSRecords.List(ctx)
	live, _ := mz.Get(ctx, "a.dev")
	if len(rows) != len(live) {
		t.Fatalf("rows %d, live %d: must match", len(rows), len(live))
	}
}

// "Replace it" on a provider with no one step write: the put answers an error
// but landed, so the delete of the foreign record still runs. The name does not
// keep both records.
func TestLandedPutStillDeletesTheReplacedRecord(t *testing.T) {
	ctx, st, mz, _, _ := rigOf(t, false)
	mz.recs = []libdns.Record{rr("app", "A", "1.1.1.1")}
	l := New(st.DNSDomains, st.DNSRecords)
	mz.fault = true
	mz.failDelNot = true // only the put is faulty
	err := l.Reconcile(ctx, func(context.Context) ([]Want, error) { return []Want{appWant}, nil }, map[string]bool{"app.a.dev": true},
		func(context.Context, string, *string) (Provider, error) { return mz, nil })
	if err == nil {
		t.Fatal("the faulty put reported no error")
	}
	live, _ := mz.Get(ctx, "a.dev")
	rows, _ := st.DNSRecords.List(ctx)
	if len(live) != 1 || live[0].RR().Data != "203.0.113.1" || len(rows) != 1 {
		t.Fatalf("live %v, rows %d: want only the new record and its row", live, len(rows))
	}
}
