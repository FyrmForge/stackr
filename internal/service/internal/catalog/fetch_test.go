package catalog

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/registry"
)

func TestFetch(t *testing.T) {
	const good = "catalog: 1\nname: x\nentries: []\n"
	tests := []struct {
		name     string
		status   int
		body     string
		redirect string
		want     string // substring of the refusal; "" = accepted
	}{
		{"good", http.StatusOK, good, "", ""},
		{"not found", http.StatusNotFound, "", "", "There is no file at that address."},
		{"gone", http.StatusGone, "", "", "There is no file at that address."},
		{"server error", http.StatusInternalServerError, "", "", "That address answered with an error (500)."},
		{"too big", http.StatusOK, strings.Repeat("#", MaxSize+1), "", "larger than 512 KB"},
		{"not a catalog", http.StatusOK, "catalog: 2\n", "", `must start with "catalog: 1"`},
		{"aliases", http.StatusOK, "catalog: 1\nname: x\nbase: &b x\nentries:\n" + strings.Repeat("  - *b\n", 1000), "", "at most 500 entries"},
		{"alias bomb", http.StatusOK, "catalog: 1\nname: x\na: &a [x, x, x, x, x, x, x, x, x, x]\nb: &b [*a, *a, *a, *a, *a, *a, *a, *a, *a, *a]\nc: &c [*b, *b, *b, *b, *b, *b, *b, *b, *b, *b]\nd: &d [*c, *c, *c, *c, *c, *c, *c, *c, *c, *c]\nentries:\n  - *d\n", "", "Entry 1 is not a mapping"},
		{"redirect to http", http.StatusOK, "", "http://127.0.0.1:1/c", "Could not reach that address"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tt.redirect != "" {
					http.Redirect(w, r, tt.redirect, http.StatusFound)
					return
				}
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer srv.Close()
			client := srv.Client()
			client.CheckRedirect = func(req *http.Request, _ []*http.Request) error {
				if req.URL.Scheme != "https" {
					return errors.New("redirected to a plain http address")
				}
				return nil
			}
			body, _, err := Fetch(context.Background(), client, srv.URL+"/c")
			if tt.want == "" {
				if err != nil || string(body) != tt.body {
					t.Fatalf("want accepted, got %v", err)
				}
				return
			}
			var r *Refusal
			if !errors.As(err, &r) || !strings.Contains(r.Msg, tt.want) || body != nil {
				t.Fatalf("want refusal containing %q, got %v", tt.want, err)
			}
		})
	}
}

func TestFetchRefusesBeforeDialing(t *testing.T) {
	for _, raw := range []string{
		"http://example.com/c",
		"https://user:pass@example.com/c",
		"https://example.com/c#frag",
		"  ",
	} {
		_, _, err := Fetch(context.Background(), http.DefaultClient, raw)
		var r *Refusal
		if !errors.As(err, &r) {
			t.Fatalf("%q: want refusal, got %v", raw, err)
		}
	}
}

func TestFetchUnreachableDoesNotLeakAddress(t *testing.T) {
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	client := srv.Client()
	addr := srv.URL
	srv.Close()
	_, _, err := Fetch(context.Background(), client, addr+"/c")
	var r *Refusal
	if !errors.As(err, &r) || strings.Contains(r.Msg, "127.0.0.1") {
		t.Fatalf("want refusal without the address, got %v", err)
	}
}

func TestCheckURL(t *testing.T) {
	got, err := CheckURL("  https://EXAMPLE.com/c.yml  ")
	if err != nil || got != "https://example.com/c.yml" {
		t.Fatalf("got %q %v", got, err)
	}
	if _, err := CheckURL("https://example.com/" + strings.Repeat("a", 500)); err == nil {
		t.Fatal("a 500 plus character address is accepted")
	}
}

func TestFetchPrivateAddress(t *testing.T) {
	_, _, err := Fetch(context.Background(), registry.HTTP, "https://127.0.0.1/catalog.yml")
	if err == nil || !strings.Contains(err.Error(), "private") {
		t.Fatalf("got %v, want a refusal that names the private address", err)
	}
}
