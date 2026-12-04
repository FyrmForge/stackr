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
		switch p := r.URL.Path; {
		case p == "/user/tokens/verify":
			out(200, map[string]any{"status": "active"}, nil)
		case p == "/zones":
			page := 1
			fmt.Sscan(r.URL.Query().Get("page"), &page)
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
		case p == "/zones/id0/dns_records":
			out(200, f.records, map[string]any{"page": 1, "total_pages": 1})
		case p == "/zones/id0/dns_records/batch":
			var b map[string]any
			_ = json.NewDecoder(r.Body).Decode(&b)
			f.batches = append(f.batches, b)
			out(200, map[string]any{}, nil)
		case p == "/zones/id0/settings/ssl":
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
