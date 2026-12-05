package cloudflare

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/libdns/libdns"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
)

const goodToken = "tok-secret-123"

// fake is a tiny Cloudflare: one zone, a record list, a batch log.
type fake struct {
	mu      sync.Mutex
	zones   int // zones to serve, 50 a page
	records []map[string]any
	batches []map[string]any
	ssl     string // "" = 403
	noIPs   bool
	ipCalls int
}

func (f *fake) serve(t *testing.T) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		out := func(code int, result any, info map[string]any) {
			w.WriteHeader(code)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": code == 200, "errors": []map[string]any{{"code": 9109, "message": "nope"}}, "result": result, "result_info": info})
		}
		if r.URL.Path == "/ips" {
			f.ipCalls++
			if f.noIPs {
				out(500, nil, nil)
				return
			}
			if r.Header.Get("Authorization") != "" {
				t.Error("the range list got a token")
			}
			out(200, map[string]any{"ipv4_cidrs": []string{"198.51.100.0/24"}, "ipv6_cidrs": []string{"2001:db8::/32"}}, nil)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+goodToken {
			out(401, nil, nil)
			return
		}
		switch p := r.URL.Path; p {
		case "/user/tokens/verify":
			out(200, map[string]any{"status": "active"}, nil)
		case "/zones":
			page := 1
			_, _ = fmt.Sscan(r.URL.Query().Get("page"), &page)
			var zs []map[string]any
			for i := (page - 1) * 50; i < f.zones && i < page*50; i++ {
				name := fmt.Sprintf("z%d.example", i)
				if i == 0 {
					name = "example.com"
				}
				zs = append(zs, map[string]any{"id": fmt.Sprintf("id%d", i), "name": name, "status": map[bool]string{true: "active", false: "pending"}[i == 0],
					"name_servers": []string{"a.ns.cloudflare.com", "b.ns.cloudflare.com"}, "account": map[string]any{"name": "Acme"}})
			}
			if n := r.URL.Query().Get("name"); n != "" {
				zs = zs[:0]
				if n == "example.com" {
					zs = append(zs, map[string]any{"id": "id0", "name": n, "status": "active", "name_servers": []string{"a.ns.cloudflare.com", "b.ns.cloudflare.com"}, "account": map[string]any{"name": "Acme"}})
				}
			}
			out(200, zs, map[string]any{"page": page, "total_pages": (f.zones + 49) / 50})
		case "/zones/id0/dns_records":
			out(200, f.records, map[string]any{"page": 1, "total_pages": 1})
		case "/zones/id0/dns_records/batch":
			var b map[string]any
			_ = json.NewDecoder(r.Body).Decode(&b)
			f.batches = append(f.batches, b)
			out(200, map[string]any{}, nil)
		case "/zones/id0/settings/ssl":
			if f.ssl == "" {
				out(403, nil, nil)
				return
			}
			out(200, map[string]any{"id": "ssl", "value": f.ssl}, nil)
		default:
			t.Errorf("unexpected %s", r.URL)
			out(404, nil, nil)
		}
	}))
}

func acct(url, token string) *Account { return &Account{Token: token, endpoint: url} }

func TestSetupTokens(t *testing.T) {
	f := &fake{zones: 120}
	srv := f.serve(t)
	defer srv.Close()
	a := &Account{endpoint: srv.URL}
	if err := a.Setup(map[string]string{"token": goodToken}); err != nil || a.Name() != "Cloudflare · Acme" {
		t.Fatalf("good token: %v %q", err, a.Name())
	}
	zs, err := a.Zones(context.Background())
	if err != nil || len(zs) != 120 || !zs[0].OurDNS || zs[1].OurDNS {
		t.Fatalf("zones %d %v", len(zs), err)
	}
	for _, tok := range []string{"", "bad-token-999"} {
		b := &Account{endpoint: srv.URL}
		err := b.Setup(map[string]string{"token": tok})
		if inv, ok := errs.IsInvalid(err); !ok || inv.Field != "token" {
			t.Errorf("token %q: %v", tok, err)
		}
		if tok != "" && strings.Contains(fmt.Sprint(err), tok) {
			t.Error("error text holds the token")
		}
	}
}

func TestProxiedRoundTripAndReplace(t *testing.T) {
	f := &fake{zones: 1, records: []map[string]any{
		{"id": "r1", "name": "app.example.com", "type": "A", "content": "203.0.113.5", "ttl": 1, "proxied": true},
		{"id": "r2", "name": "example.com", "type": "MX", "content": "mx.example.net", "priority": 10, "ttl": 300},
		{"id": "r3", "name": "old.example.com", "type": "A", "content": "203.0.113.9", "ttl": 300},
	}}
	srv := f.serve(t)
	defer srv.Close()
	a := acct(srv.URL, goodToken)
	ctx := context.Background()
	rs, err := a.Get(ctx, "example.com")
	if err != nil || len(rs) != 3 {
		t.Fatalf("get %v %v", rs, err)
	}
	o, ok := rs[0].(connectors.OptRecord)
	if !ok || o.Options["proxied"] != "true" || o.Rec.Name != "app" || o.Rec.TTL != 0 {
		t.Fatalf("proxied record %#v", rs[0])
	}
	if mx := rs[1].RR(); mx.Name != "@" || mx.Data != "10 mx.example.net" || mx.TTL != 300*time.Second {
		t.Fatalf("mx %#v", mx)
	}
	put := connectors.OptRecord{Rec: libdns.RR{Name: "new", Type: "A", Data: "203.0.113.7", TTL: 300 * time.Second}, Options: map[string]string{"proxied": "true"}}
	del := libdns.RR{Name: "old", Type: "A", Data: "203.0.113.9"}
	if err := a.Replace(ctx, "example.com", []libdns.Record{del}, []libdns.Record{put, rs[0]}); err != nil {
		t.Fatal(err)
	}
	if len(f.batches) != 1 {
		t.Fatalf("%d batches", len(f.batches))
	}
	b := f.batches[0]
	ds := b["deletes"].([]any)
	ps := b["posts"].([]any)
	if len(ds) != 1 || ds[0].(map[string]any)["id"] != "r3" || len(ps) != 1 {
		t.Fatalf("batch %v", b)
	}
	p := ps[0].(map[string]any)
	if p["name"] != "new.example.com" || p["proxied"] != true || p["ttl"] != float64(1) || p["content"] != "203.0.113.7" {
		t.Fatalf("post %v", p)
	}
	if err := a.TakeOver(ctx, "example.com"); err == nil || !strings.Contains(err.Error(), "a.ns.cloudflare.com and b.ns.cloudflare.com") {
		t.Fatalf("takeover %v", err)
	}
}

func TestSSLFacts(t *testing.T) {
	for _, tc := range []struct {
		ssl, value string
		warn       bool
	}{
		{"strict", "Full (strict)", false}, {"flexible", "Flexible", true}, {"off", "Off", true}, {"", "Unknown", true},
	} {
		f := &fake{zones: 1, ssl: tc.ssl}
		srv := f.serve(t)
		fs, err := acct(srv.URL, goodToken).DomainFacts(context.Background(), "example.com")
		srv.Close()
		if err != nil || len(fs) != 1 || fs[0].Value != tc.value || (fs[0].Warning != "") != tc.warn {
			t.Errorf("%q: %v %v", tc.ssl, fs, err)
		}
		if tc.ssl == "" && !strings.Contains(fs[0].Warning, "Zone Settings Read") {
			t.Errorf("warning %q", fs[0].Warning)
		}
	}
}

func TestTrustedRangesFallback(t *testing.T) {
	f := &fake{zones: 1}
	srv := f.serve(t)
	a := acct(srv.URL, goodToken)
	ps, err := a.Trusted(context.Background(), "proxy")
	if err != nil || len(ps) != 2 {
		t.Fatalf("%v %v", ps, err)
	}
	if _, err := a.Trusted(context.Background(), "proxy"); err != nil || f.ipCalls != 1 {
		t.Fatalf("not cached: %d calls", f.ipCalls)
	}
	srv.Close()
	f2 := &fake{zones: 1, noIPs: true}
	srv2 := f2.serve(t)
	defer srv2.Close()
	ps, err = acct(srv2.URL, goodToken).Trusted(context.Background(), "proxy")
	if err == nil || len(ps) != len(bakedRanges) {
		t.Fatalf("fallback %d %v", len(ps), err)
	}
}

func TestTrustedFailureRemembered(t *testing.T) {
	f := &fake{zones: 1, noIPs: true}
	srv := f.serve(t)
	defer srv.Close()
	a := acct(srv.URL, goodToken)
	ctx := context.Background()
	if ps, err := a.Trusted(ctx, "proxy"); err == nil || len(ps) != len(bakedRanges) {
		t.Fatalf("first: %d %v", len(ps), err)
	}
	calls := f.ipCalls
	if ps, err := a.Trusted(ctx, "proxy"); err == nil || len(ps) != len(bakedRanges) || f.ipCalls != calls {
		t.Fatalf("second: %d %v, %d calls", len(ps), err, f.ipCalls)
	}
	f.mu.Lock()
	f.noIPs = false
	f.mu.Unlock()
	ranges.Lock()
	k := a.url()
	b := ranges.bad[k]
	b.at = time.Now().Add(-2 * time.Hour)
	ranges.bad[k] = b
	ranges.Unlock()
	if ps, err := a.Trusted(ctx, "proxy"); err != nil || len(ps) != 2 || f.ipCalls != calls+1 {
		t.Fatalf("after an hour: %v %v, %d calls", ps, err, f.ipCalls)
	}
}

// an address switches between direct and proxy by the same name, type and
// value with another proxied flag: one record is left, the wanted one.
func TestProxiedFlagSwitch(t *testing.T) {
	rec := func(proxied bool) map[string]any {
		return map[string]any{"id": "r1", "name": "app.example.com", "type": "A", "content": "203.0.113.5", "ttl": 1, "proxied": proxied}
	}
	want := func(proxied bool) libdns.Record {
		rr := libdns.RR{Name: "app", Type: "A", Data: "203.0.113.5"}
		if proxied {
			return connectors.OptRecord{Rec: rr, Options: map[string]string{"proxied": "true"}}
		}
		return rr
	}
	for _, tc := range []struct {
		name         string
		live, wanted bool
		run          func(a *Account, r libdns.Record) error
		batch        bool
	}{
		{"append plain over proxied", true, false, func(a *Account, r libdns.Record) error {
			_, err := a.Append(context.Background(), "example.com", []libdns.Record{r})
			return err
		}, true},
		{"append proxied over plain", false, true, func(a *Account, r libdns.Record) error {
			_, err := a.Append(context.Background(), "example.com", []libdns.Record{r})
			return err
		}, true},
		{"replace put proxied over plain", false, true, func(a *Account, r libdns.Record) error {
			return a.Replace(context.Background(), "example.com", nil, []libdns.Record{r})
		}, true},
		{"set proxied over plain", false, true, func(a *Account, r libdns.Record) error {
			_, err := a.Set(context.Background(), "example.com", []libdns.Record{r})
			return err
		}, true},
		{"replace del and put the same twin", true, true, func(a *Account, r libdns.Record) error {
			return a.Replace(context.Background(), "example.com", []libdns.Record{r}, []libdns.Record{r})
		}, true},
		{"append exact twin", true, true, func(a *Account, r libdns.Record) error {
			_, err := a.Append(context.Background(), "example.com", []libdns.Record{r})
			return err
		}, false},
		{"replace exact twin", false, false, func(a *Account, r libdns.Record) error {
			return a.Replace(context.Background(), "example.com", nil, []libdns.Record{r})
		}, false},
	} {
		f := &fake{zones: 1, records: []map[string]any{rec(tc.live)}}
		srv := f.serve(t)
		if err := tc.run(acct(srv.URL, goodToken), want(tc.wanted)); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		srv.Close()
		if !tc.batch {
			if len(f.batches) != 0 {
				t.Errorf("%s: sent a batch %v", tc.name, f.batches)
			}
			continue
		}
		if len(f.batches) != 1 {
			t.Fatalf("%s: %d batches", tc.name, len(f.batches))
		}
		ds, _ := f.batches[0]["deletes"].([]any)
		ps, _ := f.batches[0]["posts"].([]any)
		if len(ds) != 1 || len(ps) != 1 || ds[0].(map[string]any)["id"] != "r1" {
			t.Errorf("%s: batch %v", tc.name, f.batches[0])
			continue
		}
		if got, _ := ps[0].(map[string]any)["proxied"].(bool); got != tc.wanted {
			t.Errorf("%s: posted proxied=%v", tc.name, got)
		}
	}
}

func TestTXTChunks(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{`"v=spf1 -all"`, "v=spf1 -all"},
		{`"part one" "part two"`, "part onepart two"},
		{`"a\"b" "c"`, `a"bc`},
		{"v=spf1 -all", "v=spf1 -all"},
		{`"open`, `"open`},
		{`"a""b"`, `"a""b"`},
	} {
		got := cfRecord{Name: "example.com", Type: "TXT", Content: tc.in}.record("example.com").RR().Data
		if got != tc.want {
			t.Errorf("%q = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// Once a list was fetched, a failed refresh answers with that list, not the
// baked in one: a range dropped since must not come back.
func TestTrustedStaleListBeatsBaked(t *testing.T) {
	f := &fake{zones: 1}
	srv := f.serve(t)
	defer srv.Close()
	a := acct(srv.URL, goodToken)
	ctx := context.Background()
	if ps, err := a.Trusted(ctx, "proxy"); err != nil || len(ps) != 2 {
		t.Fatalf("fetch: %v %v", ps, err)
	}
	f.mu.Lock()
	f.noIPs = true
	f.mu.Unlock()
	ranges.Lock()
	k := a.url()
	ranges.at[k] = time.Now().Add(-48 * time.Hour)
	ranges.Unlock()
	ps, err := a.Trusted(ctx, "proxy")
	if err == nil || len(ps) != 2 {
		t.Fatalf("stale refresh: %d ranges, %v; want the 2 fetched and an error", len(ps), err)
	}
	if ps, err = a.Trusted(ctx, "proxy"); err == nil || len(ps) != 2 {
		t.Fatalf("remembered failure: %d ranges, %v", len(ps), err)
	}
}

// A caller that gives up does not make the fetch a failure for an hour: the
// next caller asks again.
func TestTrustedCallerGivingUpIsNotRemembered(t *testing.T) {
	f := &fake{zones: 1}
	srv := f.serve(t)
	defer srv.Close()
	a := acct(srv.URL, goodToken)
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := a.Trusted(gone, "proxy"); err == nil {
		t.Fatal("a cancelled caller got ranges")
	}
	if ps, err := a.Trusted(context.Background(), "proxy"); err != nil || len(ps) != 2 {
		t.Fatalf("next caller: %v %v", ps, err)
	}
}

// Two records of one name and type differ by value: Delete and Replace of
// one send only its id.
func TestDeleteAndReplaceMatchByValue(t *testing.T) {
	recs := func() []map[string]any {
		return []map[string]any{
			{"id": "r1", "name": "app.example.com", "type": "A", "content": "203.0.113.5", "ttl": 300},
			{"id": "r2", "name": "app.example.com", "type": "A", "content": "203.0.113.6", "ttl": 300},
		}
	}
	two := libdns.RR{Name: "app", Type: "A", Data: "203.0.113.6"}
	for name, run := range map[string]func(a *Account) error{
		"delete": func(a *Account) error {
			_, err := a.Delete(context.Background(), "example.com", []libdns.Record{two})
			return err
		},
		"replace": func(a *Account) error {
			return a.Replace(context.Background(), "example.com", []libdns.Record{two}, []libdns.Record{libdns.RR{Name: "app", Type: "A", Data: "203.0.113.7"}})
		},
	} {
		f := &fake{zones: 1, records: recs()}
		srv := f.serve(t)
		if err := run(acct(srv.URL, goodToken)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		srv.Close()
		if len(f.batches) != 1 {
			t.Fatalf("%s: %d batches", name, len(f.batches))
		}
		ds, _ := f.batches[0]["deletes"].([]any)
		if len(ds) != 1 || ds[0].(map[string]any)["id"] != "r2" {
			t.Errorf("%s: deletes = %v, want only r2", name, ds)
		}
	}
}

// A change over the batch limit goes in several calls, and the delete and the
// post of one name stay in the same call.
func TestBatchSplitsKeepingANamesWorkTogether(t *testing.T) {
	var recs []map[string]any
	var del, put []libdns.Record
	for i := range 150 {
		name := fmt.Sprintf("h%d", i)
		recs = append(recs, map[string]any{"id": fmt.Sprintf("r%d", i), "name": name + ".example.com", "type": "A", "content": "203.0.113.5", "ttl": 300})
		del = append(del, libdns.RR{Name: name, Type: "A", Data: "203.0.113.5"})
		put = append(put, libdns.RR{Name: name, Type: "A", Data: "203.0.113.6"})
	}
	f := &fake{zones: 1, records: recs}
	srv := f.serve(t)
	defer srv.Close()
	if err := acct(srv.URL, goodToken).Replace(context.Background(), "example.com", del, put); err != nil {
		t.Fatal(err)
	}
	if len(f.batches) < 2 {
		t.Fatalf("%d batches, want a split", len(f.batches))
	}
	delOf := map[string]int{}
	for i, b := range f.batches {
		ds, _ := b["deletes"].([]any)
		ps, _ := b["posts"].([]any)
		if len(ds)+len(ps) > batchMax {
			t.Errorf("batch %d has %d operations", i, len(ds)+len(ps))
		}
		for _, d := range ds {
			delOf[d.(map[string]any)["id"].(string)] = i
		}
		for _, p := range ps {
			n := strings.TrimSuffix(p.(map[string]any)["name"].(string), ".example.com")
			if delOf["r"+strings.TrimPrefix(n, "h")] != i {
				t.Errorf("%s: delete and post are in different calls", n)
			}
		}
	}
}
