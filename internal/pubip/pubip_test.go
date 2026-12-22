package pubip

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
)

func srv(body string, code int) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}))
}

func lookup(a, b string, codeB int) (netip.Addr, error) {
	s1, s2 := srv(a, 200), srv(b, codeB)
	defer s1.Close()
	defer s2.Close()
	return Finder{URLs: [2]string{s1.URL, s2.URL}, Client: &http.Client{CheckRedirect: client().CheckRedirect}}.Lookup(t0)
}

var t0 = context.Background()

func TestLookup(t *testing.T) {
	trace := "fl=1\nip=8.8.4.4\nts=1\n"
	if ip, err := lookup(trace, "8.8.4.4\n", 200); err != nil || ip.String() != "8.8.4.4" {
		t.Fatalf("agree: %v %v", ip, err)
	}
	if _, err := lookup(trace, "8.8.8.8", 200); !errors.Is(err, ErrDisagree) {
		t.Fatalf("disagree: %v", err)
	}
	if _, err := lookup("ip=10.0.0.1\n", "10.0.0.1", 200); !errors.Is(err, ErrNoAnswer) {
		t.Fatalf("private: %v", err)
	}
	if _, err := lookup("ip=100.64.1.1\n", "100.64.1.1", 200); !errors.Is(err, ErrNoAnswer) {
		t.Fatalf("cgnat: %v", err)
	}
	if _, err := lookup(trace, "boom", 500); !errors.Is(err, ErrNoAnswer) {
		t.Fatalf("dead endpoint: %v", err)
	}
	if _, err := lookup(trace, "2001:4860::1", 200); !errors.Is(err, ErrNoAnswer) {
		t.Fatalf("v6: %v", err)
	}
}

func TestRedirectNotFollowed(t *testing.T) {
	target := srv("8.8.8.8", 200)
	defer target.Close()
	r := httptest.NewServer(http.RedirectHandler(target.URL, http.StatusFound))
	defer r.Close()
	_, err := Finder{URLs: [2]string{r.URL, target.URL}, Client: &http.Client{CheckRedirect: client().CheckRedirect}}.Lookup(t0)
	if !errors.Is(err, ErrNoAnswer) {
		t.Fatalf("redirect followed: %v", err)
	}
}

func TestPublic(t *testing.T) {
	for ip, want := range map[string]bool{
		"8.8.8.8": true, "10.1.1.1": false, "127.0.0.1": false, "169.254.1.1": false,
		"100.64.0.1": false, "100.127.255.255": false, "192.168.1.1": false,
		"::1": false, "fe80::1": false, "fd00::1": false, "2606:4700::1": true,
		"::ffff:10.0.0.1": false, "0.0.0.0": false, "224.0.0.1": false,
	} {
		if got := Public(netip.MustParseAddr(ip)); got != want {
			t.Errorf("%s: %v", ip, got)
		}
	}
}
