package dnscap

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/libdns/libdns"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/internal/storetest"
)

// slowZone is a zone whose read and write each take a while: a writer that
// slips between another's read and write loses that one's change.
type slowZone struct {
	fake
	mu sync.Mutex
	rs []libdns.RR
}

func (z *slowZone) Get(context.Context, string) ([]libdns.Record, error) {
	z.mu.Lock()
	snap := append([]libdns.RR(nil), z.rs...)
	z.mu.Unlock()
	time.Sleep(2 * time.Millisecond)
	out := make([]libdns.Record, len(snap))
	for i, r := range snap {
		out[i] = r
	}
	return out, nil
}

// Set here replaces the whole zone, as some providers do.
func (z *slowZone) Set(_ context.Context, _ string, rs []libdns.Record) ([]libdns.Record, error) {
	time.Sleep(2 * time.Millisecond)
	z.mu.Lock()
	defer z.mu.Unlock()
	z.rs = z.rs[:0]
	for _, r := range rs {
		z.rs = append(z.rs, r.RR())
	}
	return rs, nil
}

// WithZone holds the zone's lock across a read and the write it decides:
// eight writers each adding one record all land.
func TestWithZoneHoldsLockAcrossReadAndWrite(t *testing.T) {
	z := &slowZone{}
	l := New(nil, nil)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := l.WithZone(context.Background(), "c1", z, "example.com", func(p Provider) error {
				rs, err := p.Get(context.Background(), "example.com")
				if err != nil {
					return err
				}
				rs = append(rs, libdns.RR{Name: string(rune('a' + i)), Type: "A", Data: "198.51.100.1"})
				_, err = p.Set(context.Background(), "example.com", rs)
				return err
			})
			if err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if len(z.rs) != 8 {
		t.Errorf("%d of 8 records landed: writers interleaved", len(z.rs))
	}
}

// checkWrite refuses a write that removes a record outside the scope or
// not stackr's, or adds one outside the scope; a write inside, on its own
// records, passes.
func TestCheckWrite(t *testing.T) {
	d := store.DNSDomain{Name: "acme.dev", Scope: "stackr.acme.dev"}
	whole := store.DNSDomain{Name: "acme.dev"}
	rec := func(name, ip string) libdns.Record { return libdns.RR{Name: name, Type: "A", Data: ip} }
	live := []libdns.Record{rec("www", "203.0.113.9"), rec("app.stackr", "198.51.100.1"), rec("hand.stackr", "203.0.113.5")}
	mine := func(r libdns.RR) bool { return r.Name == "app.stackr" || r.Name == "www" }
	cases := []struct {
		name     string
		d        store.DNSDomain
		del, put []libdns.Record
		ok       bool
	}{
		{"own record in scope", d, []libdns.Record{rec("app.stackr", "198.51.100.1")}, []libdns.Record{rec("app.stackr", "198.51.100.2")}, true},
		{"delete outside scope", d, []libdns.Record{rec("www", "203.0.113.9")}, nil, false},
		{"add outside scope", d, nil, []libdns.Record{rec("blog", "198.51.100.1")}, false},
		{"delete someone else's in scope", d, []libdns.Record{rec("hand.stackr", "203.0.113.5")}, nil, false},
		{"delete someone else's on a whole domain", whole, []libdns.Record{rec("hand.stackr", "203.0.113.5")}, nil, false},
		{"delete of a record not there", d, []libdns.Record{rec("gone", "203.0.113.1")}, nil, true},
	}
	for _, c := range cases {
		err := checkWrite(c.d, live, c.del, c.put, mine)
		if (err == nil) != c.ok {
			t.Errorf("%s: err = %v", c.name, err)
		}
		if err != nil && !errors.Is(err, errs.ErrRefused) {
			t.Errorf("%s: not a refusal: %v", c.name, err)
		}
	}
}

// hangZones is a provider whose listed zones never answer (until their
// context ends); the others answer at once.
type hangZones struct {
	fake
	hang map[string]bool
}

func (h *hangZones) Get(ctx context.Context, zone string) ([]libdns.Record, error) {
	if h.hang[zone] {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return nil, nil
}

// One slow connector with several zones does not use the whole budget: a
// healthy zone that sorts after them still gets synced, and the slow ones
// fail alone.
func TestReconcileGivesEachZoneItsSlot(t *testing.T) {
	ctx := context.Background()
	st := storetest.Store(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(st.Connectors.Create(ctx, store.Connector{ID: "c1", Kind: "x", Name: "x", Host: "x", Capabilities: store.StringList{"dns"}, CreatedAt: time.Now()}))
	var wants []Want
	for _, z := range []string{"a.dev", "b.dev", "z.dev"} {
		must(st.DNSDomains.Create(ctx, store.DNSDomain{ID: z, ConnectorID: "c1", Name: z, CreatedAt: time.Now()}))
		wants = append(wants, Want{DNSDomainID: z, Zone: z, Name: "app", Type: "A", Value: "198.51.100.1"})
	}
	pv := &hangZones{hang: map[string]bool{"a.dev": true, "b.dev": true}}
	l := New(st.DNSDomains, st.DNSRecords)
	rctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	err := l.Reconcile(rctx, func(context.Context) ([]Want, error) { return wants, nil }, nil,
		func(context.Context, string, *string) (Provider, error) { return pv, nil })
	var failed []string
	for _, e := range splitJoined(err) {
		var ze *ZoneError
		if errors.As(e, &ze) {
			failed = append(failed, ze.Zone)
		}
	}
	if !slices.Equal(failed, []string{"a.dev", "b.dev"}) {
		t.Fatalf("failed zones %v, want the two slow ones only (%v)", failed, err)
	}
	for _, e := range splitJoined(err) {
		var ze *ZoneError
		if errors.As(e, &ze) && !errors.Is(ze.Err, context.DeadlineExceeded) {
			t.Errorf("%s failed with %v, want its slot's deadline", ze.Zone, ze.Err)
		}
	}
	rows, _ := st.DNSRecords.List(ctx)
	if len(rows) != 1 || rows[0].Zone != "z.dev" {
		t.Errorf("the healthy zone was not synced: rows %+v", rows)
	}
}

// A zone whose lock somebody else holds is given up on at the end of its
// slot like a slow provider: it fails alone and the next zone is synced.
func TestReconcileGivesUpOnAHeldZoneLockAtItsSlot(t *testing.T) {
	ctx := context.Background()
	st := storetest.Store(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(st.Connectors.Create(ctx, store.Connector{ID: "c1", Kind: "x", Name: "x", Host: "x", Capabilities: store.StringList{"dns"}, CreatedAt: time.Now()}))
	var wants []Want
	for _, z := range []string{"a.dev", "z.dev"} {
		must(st.DNSDomains.Create(ctx, store.DNSDomain{ID: z, ConnectorID: "c1", Name: z, CreatedAt: time.Now()}))
		wants = append(wants, Want{DNSDomainID: z, Zone: z, Name: "app", Type: "A", Value: "198.51.100.1"})
	}
	pv := &hangZones{}
	l := New(st.DNSDomains, st.DNSRecords)
	held, release := make(chan struct{}), make(chan struct{})
	go func() {
		_ = l.WithZone(ctx, "c1", pv, "a.dev", func(Provider) error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	defer close(release)
	rctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	start := time.Now()
	err := l.Reconcile(rctx, func(context.Context) ([]Want, error) { return wants, nil }, nil,
		func(context.Context, string, *string) (Provider, error) { return pv, nil })
	var failed []string
	for _, e := range splitJoined(err) {
		var ze *ZoneError
		if errors.As(e, &ze) && errors.Is(ze.Err, context.DeadlineExceeded) {
			failed = append(failed, ze.Zone)
		}
	}
	if !slices.Equal(failed, []string{"a.dev"}) || time.Since(start) > 1500*time.Millisecond {
		t.Errorf("failed %v after %v (%v)", failed, time.Since(start), err)
	}
	if rows, _ := st.DNSRecords.List(ctx); len(rows) != 1 || rows[0].Zone != "z.dev" {
		t.Errorf("the free zone was not synced: %+v", rows)
	}
}

func splitJoined(err error) []error {
	if err == nil {
		return nil
	}
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		var out []error
		for _, e := range j.Unwrap() {
			out = append(out, splitJoined(e)...)
		}
		return out
	}
	return []error{err}
}

// Many slow zones that sort first never use more than their fair share:
// the healthy zone behind them is still synced.
func TestReconcileSlowZonesNeverTakeMoreThanTheirShare(t *testing.T) {
	ctx := context.Background()
	st := storetest.Store(t)
	if err := st.Connectors.Create(ctx, store.Connector{ID: "c1", Kind: "x", Name: "x", Host: "x", Capabilities: store.StringList{"dns"}, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	hang := map[string]bool{}
	var wants []Want
	add := func(z string) {
		if err := st.DNSDomains.Create(ctx, store.DNSDomain{ID: z, ConnectorID: "c1", Name: z, CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		wants = append(wants, Want{DNSDomainID: z, Zone: z, Name: "app", Type: "A", Value: "198.51.100.1"})
	}
	for i := 0; i < 12; i++ {
		z := fmt.Sprintf("0%02d.evil.dev", i)
		hang[z] = true
		add(z)
	}
	add("shop.io")
	l := New(st.DNSDomains, st.DNSRecords)
	rctx, cancel := context.WithTimeout(ctx, 1300*time.Millisecond)
	defer cancel()
	_ = l.Reconcile(rctx, func(context.Context) ([]Want, error) { return wants, nil }, nil,
		func(context.Context, string, *string) (Provider, error) { return &hangZones{hang: hang}, nil })
	if rows, _ := st.DNSRecords.List(ctx); len(rows) != 1 || rows[0].Zone != "shop.io" {
		t.Errorf("the healthy zone behind the slow ones was not synced: %+v", rows)
	}
}

type failGet struct{ fake }

func (*failGet) Get(context.Context, string) ([]libdns.Record, error) {
	return nil, context.DeadlineExceeded
}

// A rescope whose fetch for adoption fails commits nothing: the scope stays
// what it was, so the same change can be tried again and its domain resource
// still moves with it.
func TestRescopeKeepsTheScopeWhenTheAdoptionFetchFails(t *testing.T) {
	ctx := context.Background()
	st := storetest.Store(t)
	if err := st.Connectors.Create(ctx, store.Connector{ID: "c1", Kind: "x", Name: "x", Host: "x", Capabilities: store.StringList{"dns"}, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := st.DNSDomains.Create(ctx, store.DNSDomain{ID: "z", ConnectorID: "c1", Name: "z.dev", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	l := New(st.DNSDomains, st.DNSRecords)
	_, err := l.Rescope(ctx, "c1", "z.dev", "app.z.dev", []Ref{{Name: "www.app", Type: "A", Value: "198.51.100.1"}}, &failGet{})
	if err == nil {
		t.Fatal("the fetch failed and the rescope went on")
	}
	if d, _ := st.DNSDomains.Get(ctx, "z"); d.Scope != "" {
		t.Errorf("the scope was committed: %q", d.Scope)
	}
}

func TestForwardingBlocksWholeName(t *testing.T) {
	ips := map[string]bool{"192.0.2.1": true, "2001:db8::1": true}
	live := []libdns.RR{{Name: "app", Type: "A", Data: "192.0.2.1"}, {Name: "APP", Type: "AAAA", Data: "2001:db8::1"}}
	if eligible, blocked := Classify(live, nil, "example.com", ips); len(eligible) != 2 || len(blocked) != 0 {
		t.Fatal(eligible, blocked)
	}
	live = append(live, libdns.RR{Name: "app", Type: "url301", Data: "https://other.example/"})
	if eligible, blocked := Classify(live, nil, "example.com", ips); len(eligible) != 0 || len(blocked) != 1 {
		t.Fatal(eligible, blocked)
	}
}

func TestParkingLastRead(t *testing.T) {
	before := []libdns.Record{libdns.RR{Name: "APP", Type: "FRAME", Data: "https://example.com/One"}}
	put := []libdns.Record{libdns.RR{Name: "app", Type: "A", Data: "192.0.2.1"}}
	for _, typ := range []string{"A", "AAAA", "CNAME", "URL", "URL301", "FRAME"} {
		changed := libdns.RR{Name: "app", Type: typ, Data: "other"}
		if sameBlockers(before, append(before, changed), put, nil) {
			t.Errorf("missed new %s", typ)
		}
		changed.Name = "elsewhere"
		if !sameBlockers(before, append(before, changed), put, nil) {
			t.Errorf("blocked unrelated %s", typ)
		}
	}
	if sameBlockers(before, []libdns.Record{libdns.RR{Name: "app", Type: "FRAME", Data: "https://example.com/one"}}, put, nil) {
		t.Fatal("missed edited redirect")
	}
}
