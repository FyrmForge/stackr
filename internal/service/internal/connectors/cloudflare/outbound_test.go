package cloudflare

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Setup calls the API itself, so UseDial comes first: every call, the
// token check included, leaves through the dial func, and the API host's
// certificate is checked by this process.
func TestCloudflareThroughDial(t *testing.T) {
	var auths []string
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auths = append(auths, r.Header.Get("Authorization"))
		res := any(map[string]any{"status": "active"})
		if r.URL.Path == "/zones" {
			res = []map[string]any{{"id": "z", "name": "example.com", "account": map[string]any{"name": "Acme"}}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "result": res, "result_info": map[string]any{"page": 1, "total_pages": 1}})
	}))
	defer api.Close()
	var dialled []string
	a := &Account{endpoint: "https://example.com"}
	a.UseDial(func(ctx context.Context, network, addr string) (net.Conn, error) {
		dialled = append(dialled, addr)
		return (&net.Dialer{}).DialContext(ctx, network, api.Listener.Addr().String())
	})
	if err := a.Setup(map[string]string{"token": goodToken, "through_node": " n1 "}); err == nil {
		t.Fatal("an untrusted API certificate was accepted")
	}
	pool := x509.NewCertPool()
	pool.AddCert(api.Certificate())
	a.httpc.Transport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: pool}
	if err := a.Setup(map[string]string{"token": goodToken, "through_node": " n1 "}); err != nil {
		t.Fatal(err)
	}
	if a.Through() != "n1" || a.Values()["through_node"] != "n1" || a.CanChange() {
		t.Fatalf("outbound: %q %v", a.Through(), a.Values())
	}
	if len(dialled) == 0 || dialled[0] != "example.com:443" || len(auths) == 0 || auths[0] != "Bearer "+goodToken {
		t.Fatalf("dialled %v auths %v", dialled, auths)
	}
	for _, d := range dialled {
		if strings.Contains(d, "127.0.0.1") {
			t.Fatalf("dialled the real address %q", d)
		}
	}
}

// No dial func is today's shared client, and a fake endpoint still works.
func TestCloudflareDirectUnchanged(t *testing.T) {
	f := &fake{zones: 1}
	srv := f.serve(t)
	defer srv.Close()
	a := &Account{endpoint: srv.URL}
	if a.hc() != client {
		t.Fatal("not the shared client")
	}
	if err := a.Setup(map[string]string{"token": goodToken}); err != nil || a.Through() != "" {
		t.Fatalf("setup: %v", err)
	}
	a.UseDial(nil)
	if a.hc() != client {
		t.Fatal("nil dial did not restore the shared client")
	}
}
