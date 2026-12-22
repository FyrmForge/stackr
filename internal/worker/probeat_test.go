package worker

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
)

// The probe connects to the given address while the URL's host stays the
// name asked for (Host, SNI and the certificate check are the host's).
func TestProbeAtConnectsToTheGivenAddress(t *testing.T) {
	var host string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host = r.Host
		_, _ = w.Write([]byte("node-1\n"))
	}))
	defer srv.Close()
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	old := probePublic
	probePublic = func(a netip.Addr) bool { return a == netip.MustParseAddr("127.0.0.1") }
	defer func() { probePublic = old }()

	url := fmt.Sprintf("http://panel.example.test:%s%sabc", port, ProbePrefix)
	r, err := ProbeAt(context.Background(), url, "127.0.0.1")
	if err != nil || r.Status != 200 || r.Body != "node-1" || host != "panel.example.test:"+port {
		t.Fatalf("result %+v, host %q, err %v", r, host, err)
	}
	// the dial ignores what the name resolves to: nothing resolves here at all
	if r, _ := ProbeAt(context.Background(), url, ""); r.Status != 0 {
		t.Fatalf("without an address the name was asked: %+v", r)
	}
}

func TestProbeAtRefusesWhatIsNotPublicOrNotAProbe(t *testing.T) {
	for _, addr := range []string{"10.0.0.1", "192.168.1.5", "127.0.0.1", "2001:db8::1", "not-an-ip", "100.64.0.9"} {
		if _, err := ProbeAt(context.Background(), "https://h.test"+ProbePrefix+"x", addr); err == nil {
			t.Errorf("%q was connected to", addr)
		}
	}
	for _, u := range []string{"https://h.test/other", "ftp://h.test" + ProbePrefix + "x", "::"} {
		if _, err := ProbeAt(context.Background(), u, "8.8.8.8"); err == nil {
			t.Errorf("%q was fetched", u)
		}
	}
	_ = strings.TrimSpace
}
