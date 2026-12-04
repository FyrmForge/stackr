package example_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/libdns/libdns"

	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors/adapter"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors/example"
	"github.com/FyrmForge/stackr/internal/service/internal/extmanifest"
)

func parse(t *testing.T, b []byte) *extmanifest.Manifest {
	t.Helper()
	m, err := extmanifest.Parse(b, func(n string) bool { return n == "github" })
	if err != nil {
		t.Fatalf("manifest: %v", err)
	}
	return m
}

// The example's manifest parses and stays the same as the package's fixture.
func TestManifestInStep(t *testing.T) {
	fixture, err := os.ReadFile("../../extmanifest/testdata/connector-manifest.yml")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(parse(t, example.Manifest), parse(t, fixture)) {
		t.Fatal("the example manifest and the extmanifest fixture differ: change them together")
	}
}

type box struct {
	mu sync.Mutex
	m  map[string][]byte
}

func (b *box) Get(_ context.Context, k string) ([]byte, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.m[k], nil
}
func (b *box) Put(_ context.Context, k string, v []byte) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.m[k] = v
	return nil
}
func (b *box) Addresses(context.Context) ([]string, error) { return nil, nil }

func through(t *testing.T, k connectors.Kind) connectors.Kind {
	t.Helper()
	srv := httptest.NewServer(adapter.Serve(k))
	t.Cleanup(srv.Close)
	return adapter.NewKind("t", parse(t, example.Manifest), adapter.HTTPCaller(srv.Client(), srv.URL))
}

func TestDNSThroughTheWire(t *testing.T) {
	ctx := context.Background()
	b := &box{m: map[string][]byte{}}
	k := through(t, example.New(b))
	c := k.New()
	if err := c.Setup(map[string]string{"token": "t0k", "account": "acme", "page_size": "50"}); err != nil {
		t.Fatal(err)
	}
	d, ok := connectors.DNSOf(c)
	if !ok {
		t.Fatal("no DNS")
	}
	zs, err := d.Zones(ctx)
	if err != nil || len(zs) != 3 || zs[2].Name != "acme.example" {
		t.Fatalf("zones %v %v", zs, err)
	}
	a := libdns.RR{Name: "app", Type: "A", TTL: 0, Data: "203.0.113.5"}
	if _, err := d.Append(ctx, "example.com", []libdns.Record{a, a}); err != nil {
		t.Fatal(err)
	}
	got, err := d.Get(ctx, "example.com")
	if err != nil || len(got) != 1 || got[0].RR().Data != "203.0.113.5" {
		t.Fatalf("get %v %v", got, err)
	}
	if len(b.m["records"]) == 0 {
		t.Error("the box holds nothing")
	}
	if _, err := d.Set(ctx, "example.com", []libdns.Record{libdns.RR{Name: "app", Type: "A", Data: "203.0.113.6"}}); err != nil {
		t.Fatal(err)
	}
	if got, _ = d.Get(ctx, "example.com"); len(got) != 1 || got[0].RR().Data != "203.0.113.6" {
		t.Fatalf("set %v", got)
	}
	if _, err := d.Delete(ctx, "example.com", []libdns.Record{libdns.RR{Name: "app", Type: "A", Data: "203.0.113.6"}}); err != nil {
		t.Fatal(err)
	}
	if got, _ = d.Get(ctx, "example.com"); len(got) != 0 {
		t.Fatalf("delete %v", got)
	}
	if _, err := d.Get(ctx, "other.test"); err == nil {
		t.Error("a zone the account lacks was served")
	}
}

func TestSetupRefusals(t *testing.T) {
	k := through(t, example.New(nil))
	err := k.New().Setup(map[string]string{"account": "Bad Name!", "page_size": "9"})
	if err == nil || !strings.Contains(err.Error(), "token") {
		t.Fatalf("setup = %v", err)
	}
}

func TestIngressAndFacts(t *testing.T) {
	ctx := context.Background()
	c := through(t, example.New(nil)).New()
	if err := c.Setup(map[string]string{"token": "t0k"}); err != nil {
		t.Fatal(err)
	}
	ti, ok := connectors.TileIngressOf(c)
	if !ok || len(ti.Ingresses()) != 1 || ti.RecordOptions("proxy")["proxied"] != "true" {
		t.Fatal("ingress")
	}
	rs, err := ti.Trusted(ctx, "proxy")
	if err != nil || len(rs) != 1 || rs[0].String() != "198.51.100.0/24" {
		t.Fatalf("trusted %v %v", rs, err)
	}
	f, _ := connectors.FactsOf(c)
	facts, err := f.DomainFacts(ctx, "example.org")
	if err != nil || len(facts) != 2 || facts[1].Warning == "" {
		t.Fatalf("facts %+v %v", facts, err)
	}
	d, _ := connectors.DNSOf(c)
	_, _ = d.Append(ctx, "example.org", []libdns.Record{libdns.RR{Name: "@", Type: "A", Data: "203.0.113.5"}})
	if facts, _ = f.DomainFacts(ctx, "example.org"); len(facts) != 1 {
		t.Fatalf("facts after an apex record %+v", facts)
	}
}

func TestHealthz(t *testing.T) {
	rec := httptest.NewRecorder()
	adapter.Serve(example.New(nil)).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, adapter.Health, nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"contract":1`) {
		t.Fatalf("healthz %d %s", rec.Code, rec.Body)
	}
}

func TestLoadRestoresRecords(t *testing.T) {
	ctx := context.Background()
	b := &box{m: map[string][]byte{}}
	c := through(t, example.New(b)).New()
	_ = c.Setup(map[string]string{"token": "t0k"})
	d, _ := connectors.DNSOf(c)
	_, _ = d.Append(ctx, "example.com", []libdns.Record{libdns.RR{Name: "a", Type: "TXT", Data: "hi"}})
	k2 := example.New(b)
	if err := k2.Load(ctx); err != nil {
		t.Fatal(err)
	}
	c2 := through(t, k2).New()
	_ = c2.Setup(map[string]string{"token": "t0k"})
	d2, _ := connectors.DNSOf(c2)
	if got, _ := d2.Get(ctx, "example.com"); len(got) != 1 {
		t.Fatalf("restored %v", got)
	}
}

type flaky struct {
	*box
	fails int
}

func (f *flaky) Get(ctx context.Context, key string) ([]byte, error) {
	if f.fails > 0 {
		f.fails--
		return nil, errors.New("stackr: could not be reached")
	}
	return f.box.Get(ctx, key)
}

func TestLoadWithinRetries(t *testing.T) {
	ctx := context.Background()
	f := &flaky{box: &box{m: map[string][]byte{}}, fails: 3}
	if err := example.New(f).LoadWithin(ctx, 5*time.Second, time.Millisecond); err != nil || f.fails != 0 {
		t.Fatalf("err %v, fails left %d", err, f.fails)
	}
	f = &flaky{box: &box{m: map[string][]byte{}}, fails: 1000}
	if err := example.New(f).LoadWithin(ctx, 20*time.Millisecond, time.Millisecond); err == nil {
		t.Fatal("a box that never answers must end in an error")
	}
}

func TestStackrClient(t *testing.T) {
	var seen string
	store := map[string][]byte{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Get("Authorization")
		switch {
		case r.URL.Path == "/v1/addresses":
			_, _ = w.Write([]byte(`{"addresses":[{"host":"app.example.com"}]}`))
		case r.Method == http.MethodPut && r.URL.Path == "/v1/storage":
			b := make([]byte, 100)
			n, _ := r.Body.Read(b)
			store[r.URL.Query().Get("key")] = b[:n]
		case store[r.URL.Query().Get("key")] == nil:
			http.NotFound(w, r)
		default:
			_, _ = w.Write(store[r.URL.Query().Get("key")])
		}
	}))
	defer srv.Close()
	t.Setenv("STACKR_URL", srv.URL)
	t.Setenv("STACKR_TOKEN", "s3cret")
	c := example.FromEnv()
	ctx := context.Background()
	if v, err := c.Get(ctx, "k"); v != nil || err != nil {
		t.Fatalf("empty get %q %v", v, err)
	}
	if err := c.Put(ctx, "k", []byte("v")); err != nil {
		t.Fatal(err)
	}
	if v, _ := c.Get(ctx, "k"); string(v) != "v" {
		t.Fatalf("get %q", v)
	}
	if a, err := c.Addresses(ctx); err != nil || len(a) != 1 || seen != "Bearer s3cret" {
		t.Fatalf("addresses %v %v %q", a, err, seen)
	}
	srv.Close()
	if _, err := c.Addresses(ctx); err == nil || strings.Contains(err.Error(), "s3cret") {
		t.Fatalf("closed server: %v", err)
	}
	t.Setenv("STACKR_TOKEN", "")
	if example.FromEnv() != nil {
		t.Error("a client without a token")
	}
}

// The box keeps a TTL as seconds, and an old value in nanoseconds still reads.
func TestBoxKeepsTTLInSeconds(t *testing.T) {
	ctx := context.Background()
	b := &box{m: map[string][]byte{}}
	k := through(t, example.New(b))
	c := k.New()
	if err := c.Setup(map[string]string{"token": "t0k", "account": "acme"}); err != nil {
		t.Fatal(err)
	}
	d, _ := connectors.DNSOf(c)
	if _, err := d.Append(ctx, "example.com", []libdns.Record{libdns.RR{Name: "app", Type: "A", TTL: 300 * time.Second, Data: "203.0.113.5"}}); err != nil {
		t.Fatal(err)
	}
	if got := string(b.m["records"]); !strings.Contains(got, `"ttl":300,`) {
		t.Fatalf("box = %s", got)
	}
	b.m["records"] = []byte(`{"example.com":[{"name":"old","type":"A","ttl":300000000000,"data":"203.0.113.9"}]}`)
	k2 := example.New(b)
	if err := k2.Load(ctx); err != nil {
		t.Fatal(err)
	}
	c2 := k2.New()
	if err := c2.Setup(map[string]string{"token": "t0k", "account": "acme"}); err != nil {
		t.Fatal(err)
	}
	d2, _ := connectors.DNSOf(c2)
	got, err := d2.Get(ctx, "example.com")
	if err != nil || len(got) != 1 || got[0].RR().TTL != 300*time.Second {
		t.Fatalf("old value %v %v", got, err)
	}
}
