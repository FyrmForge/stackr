package namecheap

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/connectors"
)

// form records the parameters of the last call.
func form(t *testing.T) (*httptest.Server, func() url.Values) {
	t.Helper()
	var mu sync.Mutex
	var last url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		mu.Lock()
		last = r.PostForm
		mu.Unlock()
		_, _ = w.Write([]byte(`<ApiResponse Status="OK"><Errors/><CommandResponse><DomainGetListResult/><Paging><TotalItems>0</TotalItems></Paging></CommandResponse></ApiResponse>`))
	}))
	t.Cleanup(srv.Close)
	return srv, func() url.Values { mu.Lock(); defer mu.Unlock(); return last }
}

// A blob stored before address_mode existed is fixed and sends what it
// always sent.
func TestOldBlobIsFixedAndUnchangedOnTheWire(t *testing.T) {
	srv, got := form(t)
	var a Account
	if err := json.Unmarshal([]byte(`{"user":"u","key":"k","client_ip":"203.0.113.7"}`), &a); err != nil {
		t.Fatal(err)
	}
	a.endpoint = srv.URL
	if _, err := a.Zones(context.Background()); err != nil {
		t.Fatal(err)
	}
	q := got()
	want := map[string]string{"ApiUser": "u", "ApiKey": "k", "UserName": "u", "ClientIp": "203.0.113.7", "Command": "namecheap.domains.getList", "PageSize": "100", "Page": "1"}
	if len(q) != len(want) {
		t.Fatalf("params %v", q)
	}
	for k, v := range want {
		if q.Get(k) != v {
			t.Errorf("%s = %q, want %q", k, q.Get(k), v)
		}
	}
	if a.CanChange() || a.Through() != "" || a.Values()["address_mode"] != "fixed" {
		t.Fatalf("not fixed: %v", a.Values())
	}
	// Setup from the old form values is fixed and still wants client_ip.
	var b Account
	if err := b.Setup(map[string]string{"user": "u", "key": "k", "client_ip": "203.0.113.7"}); err != nil || b.CanChange() {
		t.Fatalf("old form: %v", err)
	}
	if err := (&Account{}).Setup(map[string]string{"user": "u", "key": "k"}); err == nil {
		t.Fatal("fixed without client_ip passed")
	}
	// An old blob saved again keeps no new key but the mode.
	raw, _ := json.Marshal(&a)
	if strings.Contains(string(raw), "through_node") {
		t.Fatalf("blob %s", raw)
	}
}

func TestChangeModeClientIP(t *testing.T) {
	srv, got := form(t)
	var a Account
	// No client_ip asked for; a hidden one is dropped; through_node stays.
	err := a.Setup(map[string]string{"user": "u", "key": "k", "address_mode": "change", "client_ip": "203.0.113.7", "through_node": "n1"})
	if err != nil || !a.CanChange() || a.Through() != "n1" || a.ClientIP != "" {
		t.Fatalf("setup: %v %+v", err, a)
	}
	a.endpoint = srv.URL
	ctx := context.Background()
	if _, err := a.Zones(ctx); err != nil {
		t.Fatal(err)
	}
	ip := got().Get("ClientIp")
	if ip != anyIP {
		t.Fatalf("no source: %q", ip)
	}
	a.UseSource("198.51.100.4")
	_, _ = a.Zones(ctx)
	if got().Get("ClientIp") != "198.51.100.4" {
		t.Fatalf("source: %q", got().Get("ClientIp"))
	}
	a.UseSource("")
	_, _ = a.Zones(ctx)
	if got().Get("ClientIp") != anyIP {
		t.Fatal("source not cleared")
	}
	// Fixed mode drops through_node and never uses a source.
	var f Account
	_ = f.Setup(map[string]string{"user": "u", "key": "k", "address_mode": "fixed", "client_ip": "203.0.113.7", "through_node": "n1"})
	f.endpoint = srv.URL
	f.UseSource("198.51.100.4")
	_, _ = f.Zones(ctx)
	if f.Through() != "" || got().Get("ClientIp") != "203.0.113.7" {
		t.Fatalf("fixed: through %q ip %q", f.Through(), got().Get("ClientIp"))
	}
	if err := (&Account{}).Setup(map[string]string{"user": "u", "key": "k", "address_mode": "sometimes"}); err == nil {
		t.Fatal("a bad mode passed")
	} else if inv, ok := errs.IsInvalid(err); !ok || inv.Field != "address_mode" {
		t.Fatalf("bad mode: %v", err)
	}
	if v := a.Values(); v["address_mode"] != "change" || v["through_node"] != "n1" || v["key"] != "k" {
		t.Fatalf("values %v", v)
	}
}

func TestCallerRefused(t *testing.T) {
	const xml = `<?xml version="1.0"?><ApiResponse Status="ERROR"><Errors><Error Number="%s">Invalid request IP: 203.0.113.7</Error></Errors><CommandResponse/></ApiResponse>`
	for _, code := range []string{"1011150", "1017150", "1011105", "1017105", "1010105"} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(strings.Replace(xml, "%s", code, 1)))
		}))
		for _, mode := range []string{"fixed", "change"} {
			a := &Account{User: "someuser", Key: "k", ClientIP: "203.0.113.7", Mode: mode, endpoint: srv.URL}
			// sync path: typed, plain words, nothing of the account
			_, err := a.Get(context.Background(), "acme.dev")
			var cr connectors.CallerRefused
			if !errors.As(err, &cr) || !errors.Is(err, errs.ErrRefused) || cr.Provider != "Namecheap" {
				t.Fatalf("%s %s: %v", code, mode, err)
			}
			for _, bad := range []string{"someuser", "203.0.113.7", "<", "Error"} {
				if strings.Contains(err.Error(), bad) {
					t.Errorf("%s leaks %q: %v", mode, bad, err)
				}
			}
			for _, fix := range []string{"node with a fixed address", "Allow API access from any IP"} {
				if !strings.Contains(err.Error(), fix) {
					t.Errorf("no fix %q in %v", fix, err)
				}
			}
			// form path: the field that is on the form for the mode
			_, err = a.Zones(context.Background())
			inv, ok := errs.IsInvalid(err)
			want := map[string]string{"fixed": "client_ip", "change": "address_mode"}[mode]
			if !ok || inv.Field != want {
				t.Errorf("%s form: %v, want an Invalid on %s", mode, err, want)
			}
		}
		srv.Close()
	}
}

// Calls leave through the dial func and the controller does the TLS: the
// API host's certificate is checked here, so the dial func's node never
// holds the key in the clear.
func TestDialThroughNode(t *testing.T) {
	var seen string
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		seen = r.PostForm.Get("ApiKey")
		_, _ = w.Write([]byte(`<ApiResponse Status="OK"><Errors/><CommandResponse><DomainGetListResult/><Paging><TotalItems>0</TotalItems></Paging></CommandResponse></ApiResponse>`))
	}))
	defer api.Close()
	var dialled []string
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		dialled = append(dialled, addr)
		return (&net.Dialer{}).DialContext(ctx, network, api.Listener.Addr().String())
	}
	a := &Account{User: "u", Key: "k", ClientIP: "203.0.113.7", endpoint: "https://example.com/xml.response"}
	a.UseDial(dial)
	// The test server's certificate is not a public one: without it the call fails.
	if _, err := a.Zones(context.Background()); err == nil {
		t.Fatal("an untrusted certificate was accepted")
	}
	pool := x509.NewCertPool()
	pool.AddCert(api.Certificate())
	a.httpc.Transport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: pool}
	if _, err := a.Zones(context.Background()); err != nil {
		t.Fatal(err)
	}
	if seen != "k" || !slices.Contains(dialled, "example.com:443") {
		t.Fatalf("key %q dialled %v", seen, dialled)
	}
	// nil goes back to today's client.
	a.UseDial(nil)
	if a.hc() != client {
		t.Fatal("not back to the shared client")
	}
}
