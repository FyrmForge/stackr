package dnscap

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libdns/libdns"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/internal/storetest"
)

// fake is an account whose writes are a slow read-modify-write: two
// interleaved writers would both see inside > 1.
type fake struct {
	zones       []Zone
	inside, max atomic.Int32
	calls       atomic.Int32
	tookOver    []string
	mu          sync.Mutex
}

func (f *fake) Zones(context.Context) ([]Zone, error) { f.calls.Add(1); return f.zones, nil }

func (f *fake) write() {
	f.calls.Add(1)
	n := f.inside.Add(1)
	for {
		m := f.max.Load()
		if n <= m || f.max.CompareAndSwap(m, n) {
			break
		}
	}
	time.Sleep(5 * time.Millisecond)
	f.inside.Add(-1)
}

func (f *fake) Get(context.Context, string) ([]libdns.Record, error) { f.write(); return nil, nil }
func (f *fake) Append(_ context.Context, _ string, rs []libdns.Record) ([]libdns.Record, error) {
	f.write()
	return rs, nil
}
func (f *fake) Set(_ context.Context, _ string, rs []libdns.Record) ([]libdns.Record, error) {
	f.write()
	return rs, nil
}
func (f *fake) Delete(_ context.Context, _ string, rs []libdns.Record) ([]libdns.Record, error) {
	f.write()
	return rs, nil
}
func (f *fake) TakeOver(_ context.Context, z string) error {
	f.write()
	f.mu.Lock()
	f.tookOver = append(f.tookOver, z)
	f.mu.Unlock()
	return nil
}

func leafWith(t *testing.T, f *fake) *Leaf {
	st := storetest.Store(t)
	return New(st.DNSDomains, st.DNSRecords)
}

// Two writers on one zone never interleave, through two Provider values
// (each call builds its own); two zones run side by side.
func TestZoneLock(t *testing.T) {
	f := &fake{}
	l := leafWith(t, f)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p := l.Locked("c1", f)
			zone := "Example.com."
			if i%2 == 0 {
				zone = "example.com"
			}
			_, _ = p.Set(context.Background(), zone, nil)
			_, _ = p.Append(context.Background(), zone, nil)
		}()
	}
	wg.Wait()
	if m := f.max.Load(); m != 1 {
		t.Errorf("max writers inside one zone = %d, want 1", m)
	}

	f2 := &fake{}
	l2 := leafWith(t, f2)
	for _, z := range []string{"a.com", "b.com"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p := l2.Locked("c1", f2)
			_, _ = p.Set(context.Background(), z, nil)
		}()
	}
	wg.Wait()
	if m := f2.max.Load(); m > 2 {
		t.Errorf("max = %d", m)
	}
}

// Take over needs the exact domain typed and never calls the provider
// otherwise; a domain already on Namecheap DNS is refused too.
func TestTakeOver(t *testing.T) {
	f := &fake{zones: []Zone{{Name: "away.com"}, {Name: "home.com", OurDNS: true}}}
	l := leafWith(t, f)
	ctx := context.Background()
	for _, typed := range []string{"", "away", "AWAY.COM ", "away.com.x"} {
		if inv, ok := errs.IsInvalid(l.TakeOver(ctx, "c1", f, "Namecheap", "away.com", typed)); !ok || inv.Field != "confirm" {
			t.Errorf("typed %q: want an Invalid on confirm", typed)
		}
	}
	if n := f.calls.Load(); n != 0 {
		t.Fatalf("provider called %d times without a confirm", n)
	}
	if _, ok := errs.IsConflict(l.TakeOver(ctx, "c1", f, "Namecheap", "home.com", "home.com")); !ok {
		t.Error("taking over a domain already on Namecheap DNS: want a conflict")
	}
	if err := l.TakeOver(ctx, "c1", f, "Namecheap", "away.com", "away.com"); err != nil || len(f.tookOver) != 1 {
		t.Errorf("take over = %v, calls %v", err, f.tookOver)
	}
}

// Manage refuses a domain off the account or on DNS elsewhere; the list
// shows the three states.
func TestManageStates(t *testing.T) {
	f := &fake{zones: []Zone{{Name: "away.com"}, {Name: "home.com", OurDNS: true}, {Name: "free.com", OurDNS: true}}}
	l := leafWith(t, f)
	ctx := context.Background()
	if _, _, err := l.Manage(ctx, "c1", nil, f, "other.com", "", nil, nil); err == nil {
		t.Error("a domain off the account was managed")
	}
	if _, ok := errs.IsConflict(func() error { _, _, err := l.Manage(ctx, "c1", nil, f, "away.com", "", nil, nil); return err }()); !ok {
		t.Error("a DNS elsewhere domain: want a conflict")
	}
	ds, err := l.Domains(ctx, "c1", f, nil)
	if err != nil || len(ds) != 3 || ds[0].State != Elsewhere || ds[1].State != NotManaged {
		t.Errorf("domains = %+v %v", ds, err)
	}
}

// staleRows hands out its rows, then runs after: a write landing between
// the read and the write of SetFacts.
type staleRows struct {
	store.DNSDomainStore
	after func()
}

func (s staleRows) ListByConnector(ctx context.Context, id string) ([]store.DNSDomain, error) {
	rows, err := s.DNSDomainStore.ListByConnector(ctx, id)
	s.after()
	return rows, err
}

// SetFacts writes the facts only: a default saved after its read stays.
func TestSetFactsKeepsOtherColumns(t *testing.T) {
	ctx := context.Background()
	st := storetest.Store(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(st.Connectors.Create(ctx, store.Connector{ID: "c1", Kind: "x", Name: "x", Host: "x", Capabilities: store.StringList{"dns"}, CreatedAt: time.Now()}))
	row := store.DNSDomain{ID: "d1", ConnectorID: "c1", Name: "acme.dev", CreatedAt: time.Now()}
	must(st.DNSDomains.Create(ctx, row))
	l := New(staleRows{st.DNSDomains, func() {
		r := row
		r.TileIngress = "proxy"
		must(st.DNSDomains.Update(ctx, r))
	}}, st.DNSRecords)
	must(l.SetFacts(ctx, "c1", "acme.dev", store.Facts{{Label: "SSL", Value: "Full"}}))
	got, err := st.DNSDomains.Get(ctx, "d1")
	must(err)
	if got.TileIngress != "proxy" || len(got.Facts) != 1 {
		t.Errorf("row = %+v, want the default kept and the facts set", got)
	}
}

// Host takes one plain name and nothing that Normal would change twice.
func TestHost(t *testing.T) {
	for in, want := range map[string]string{"Acme.Dev": "acme.dev", "acme.dev.": "acme.dev", "a_b.c-d.io": "a_b.c-d.io"} {
		if got, err := Host(in); err != nil || got != want {
			t.Errorf("Host(%q) = %q %v, want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", ".", "acme.dev..", "acme.dev .", "a..dev", "*.acme.dev", "acme.dev/x", "ünï.dev"} {
		if got, err := Host(in); err == nil {
			t.Errorf("Host(%q) = %q, want a refusal", in, got)
		}
	}
}

type holding struct {
	*fake
	in, release chan struct{}
}

func (h holding) Get(ctx context.Context, z string) ([]libdns.Record, error) {
	close(h.in)
	<-h.release
	return h.fake.Get(ctx, z)
}

// A slow call on one connection holds the zone of that connection only: the
// same zone name on another connection is not made to wait.
func TestZoneLockIsPerConnection(t *testing.T) {
	l := leafWith(t, &fake{})
	h := holding{&fake{}, make(chan struct{}), make(chan struct{})}
	go func() { _, _ = l.Locked("c1", h).Get(context.Background(), "example.com") }()
	<-h.in
	done := make(chan struct{})
	go func() {
		_, _ = l.Locked("c2", &fake{}).Get(context.Background(), "Example.com.")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Error("another connection waited on the held zone")
	}
	close(h.release)
}

// A caller waiting for a zone's lock gives up with its context; a caller
// with no deadline waits for the holder; the other zones are never held.
func TestZoneLockWaitEndsWithTheContext(t *testing.T) {
	l := New(nil, nil)
	held := make(chan struct{})
	release := make(chan struct{})
	go func() {
		_ = l.WithZone(context.Background(), "c1", &fake{}, "a.dev", func(Provider) error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	ran := false
	err := l.WithZone(ctx, "c1", &fake{}, "A.dev.", func(Provider) error { ran = true; return nil })
	if !errors.Is(err, context.DeadlineExceeded) || ran {
		t.Fatalf("the waiter got %v, ran %v", err, ran)
	}
	if err := l.WithZone(context.Background(), "c1", &fake{}, "b.dev", func(Provider) error { return nil }); err != nil {
		t.Errorf("another zone was held: %v", err)
	}
	if err := l.WithZone(context.Background(), "c2", &fake{}, "a.dev", func(Provider) error { return nil }); err != nil {
		t.Errorf("another connection was held: %v", err)
	}
	waited := make(chan struct{})
	go func() {
		_ = l.WithZone(context.Background(), "c1", &fake{}, "a.dev", func(Provider) error { return nil })
		close(waited)
	}()
	select {
	case <-waited:
		t.Fatal("a caller with no deadline did not wait")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	<-waited
}

// Manage says whether it made the row: only the first call of a domain did.
func TestManageSaysWhetherItMadeTheRow(t *testing.T) {
	f := &fake{zones: []Zone{{Name: "home.com", OurDNS: true}}}
	st := storetest.Store(t)
	ctx := context.Background()
	if err := st.Connectors.Create(ctx, store.Connector{ID: "c1", Kind: "x", Name: "x", Host: "x", Capabilities: store.StringList{"dns"}, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	l := New(st.DNSDomains, st.DNSRecords)
	for i, want := range []bool{true, false} {
		if _, created, err := l.Manage(ctx, "c1", nil, f, "home.com", "", nil, nil); err != nil || created != want {
			t.Errorf("call %d: created %v, err %v, want created %v", i+1, created, err, want)
		}
	}
}

// The check Manage is given runs under one lock with the insert of the
// row: a second manage's check waits for the first's row, so two names that
// nest cannot both pass it.
func TestManageCheckAndInsertAreOneStep(t *testing.T) {
	f := &fake{zones: []Zone{{Name: "example.com", OurDNS: true}, {Name: "team.example.com", OurDNS: true}}}
	st := storetest.Store(t)
	ctx := context.Background()
	for _, id := range []string{"c1", "c2"} {
		if err := st.Connectors.Create(ctx, store.Connector{ID: id, Kind: "x", Name: id, Host: "x", Capabilities: store.StringList{"dns"}, CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	l := New(st.DNSDomains, st.DNSRecords)
	inFirst, secondAsked := make(chan struct{}), make(chan struct{})
	first := make(chan error, 1)
	go func() {
		_, _, err := l.Manage(ctx, "c1", nil, f, "example.com", "", nil, func(context.Context) error {
			close(inFirst)
			<-secondAsked
			time.Sleep(150 * time.Millisecond) // the second arrives meanwhile and must wait
			return nil
		})
		first <- err
	}()
	<-inFirst
	sawFirst := false
	second := make(chan error, 1)
	go func() {
		close(secondAsked)
		_, _, err := l.Manage(ctx, "c2", nil, f, "team.example.com", "", nil, func(ctx context.Context) error {
			rows, err := l.All(ctx)
			sawFirst = len(rows) == 1
			return err
		})
		second <- err
	}()
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if err := <-second; err != nil {
		t.Fatal(err)
	}
	if !sawFirst {
		t.Error("the second check ran before the first row was made")
	}
}

// SetTileIngress writes the default only: a share saved after its read stays.
func TestSetTileIngressKeepsOtherColumns(t *testing.T) {
	ctx := context.Background()
	st := storetest.Store(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(st.Connectors.Create(ctx, store.Connector{ID: "c1", Kind: "x", Name: "x", Host: "x", Capabilities: store.StringList{"dns"}, CreatedAt: time.Now()}))
	row := store.DNSDomain{ID: "d1", ConnectorID: "c1", Name: "acme.dev", CreatedAt: time.Now()}
	must(st.DNSDomains.Create(ctx, row))
	l := New(staleRows{st.DNSDomains, func() {
		r := row
		r.ShareAll = true
		must(st.DNSDomains.Update(ctx, r))
	}}, st.DNSRecords)
	_, err := l.SetTileIngress(ctx, "c1", "acme.dev", "proxy", nil)
	must(err)
	got, err := st.DNSDomains.Get(ctx, "d1")
	must(err)
	if got.TileIngress != "proxy" || !got.ShareAll {
		t.Errorf("row = %+v, want the default set and the share kept", got)
	}
}
