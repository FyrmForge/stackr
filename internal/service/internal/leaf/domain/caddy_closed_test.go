package domain_test

import (
	"slices"
	"strings"
	"encoding/json"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// handlersWithoutLog is the route's handlers less log_append, as JSON.
func handlersWithoutLog(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var r struct {
		Handle []map[string]any `json:"handle"`
	}
	must(t, json.Unmarshal(raw, &r))
	var keep []map[string]any
	for _, h := range r.Handle {
		if h["handler"] != "log_append" {
			keep = append(keep, h)
		}
	}
	b, _ := json.Marshal(keep)
	return string(b)
}

// A closed (private) host answers on the public listeners exactly what a host
// stackr does not know answers: the same handler (404, no body, no redirect),
// first of all, with only the access log saying why.
func TestClosedHostAnswersLikeAnUnknownHost(t *testing.T) {
	in := privInstall()
	in.Private = nil
	in.Probe, in.ProbeID = "/.well-known/stackr-probe/x", "node1"
	in.Custom = `[{"handle":[{"handler":"static_response","status_code":200,"body":"custom"}]}]`
	tile := domain.TileRoute{TileID: "t1", Upstreams: []string{"web-r1"}, Domains: []store.Domain{
		row("*.example.com", domain.Extras{}),
		row("wiki.example.com", domain.Extras{}),
	}}
	ext := []domain.Route{{Host: "wiki.example.com", Mode: "http", Target: "10.0.0.5:80"}}
	raw, err := domain.Build(in, []domain.TileRoute{tile}, ext, nil)
	must(t, err)
	for _, l := range []string{"http", "https"} {
		rs := routesOf(t, raw, l)
		for _, h := range []string{"wiki.example.com", "WIKI.example.com", "wiki.example.com.", "blocked.example.com"} {
			for _, m := range []string{"GET", "HEAD", "POST", "OPTIONS"} {
				for _, p := range []string{"/", "/x", "/.well-known/acme-challenge/tok", "/.well-known/stackr-probe/x"} {
					if got := answer(t, rs, req{h, p, m}); got != "404" {
						t.Errorf("%s %s %s %s: %s, want 404", l, m, h, p, got)
					}
				}
			}
		}
		// the closed route is first and its handler is the unknown host's
		last := rs[len(rs)-1]
		if got, want := handlersWithoutLog(t, rs[0]), handlersWithoutLog(t, last); got != want {
			t.Errorf("%s: closed host handlers %s differ from the catch-all %s", l, got, want)
		}
		var first struct {
			Handle []map[string]any `json:"handle"`
		}
		must(t, json.Unmarshal(rs[0], &first))
		if len(first.Handle) != 2 || first.Handle[0]["handler"] != "log_append" || first.Handle[0]["key"] != "blocked_by" || first.Handle[0]["value"] != "private" {
			t.Errorf("%s: no blocked_by in the closed route: %s", l, rs[0])
		}
	}
}

// What else answers still answers as before: a visitor list 403, a held
// address 503.
func TestClosedHostChangeLeavesGuardsAndHeld(t *testing.T) {
	allow := row("v.example.com", domain.Extras{Allow: []string{"10.0.0.0/8"}})
	allow.ForceHTTPS = false
	tl := mkTile(causes[0], "t1", "app1", allow, waitRow("w.example.com", ""))
	in := privInstall()
	in.Private = nil
	cfg, _ := domain.Build(in, []domain.TileRoute{tl}, nil, expand)
	for _, l := range []string{"http", "https"} {
		rs := routesOf(t, cfg, l)
		if got := answer(t, rs, req{"v.example.com", "/", "GET"}); got != "403" {
			t.Errorf("%s visitor list: %s", l, got)
		}
		if got := answer(t, rs, req{"w.example.com", "/", "GET"}); got != "503" {
			t.Errorf("%s held: %s", l, got)
		}
	}
}

// A closed or private host is asked a certificate only when a row serves it
// over https or a managed wildcard covers it. An http-only private row on an
// unmanaged domain gets none (no CA could issue it), and its closed answer is
// still the unknown host's.
func TestClosedHostCertificate(t *testing.T) {
	for _, c := range []struct {
		name    string
		managed []string
		row     store.Domain
		cert    bool
	}{
		{"http-only, unmanaged", nil, httpOnly(okRow("wiki.example.com", "")), false},
		{"http-only, mixed case", nil, httpOnly(okRow("Wiki.Example.COM", "")), false},
		{"http-only, managed wildcard", []string{"example.com"}, httpOnly(okRow("wiki.example.com", "")), true},
		{"https, unmanaged", nil, okRow("wiki.example.com", ""), true},
		{"no row", nil, okRow("other.example.com", ""), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			in := privInstall()
			in.Managed = c.managed
			in.ClosedHosts = []string{"wiki.example.com"}
			tl := mkTile(cause{name: "ok"}, "t1", "app1", c.row)
			all, err := domain.BuildAll(in, []domain.TileRoute{tl}, nil, expand)
			must(t, err)
			got := managed(t, all["ctl"], "https")
			if has := slices.Contains(got, "wiki.example.com"); has != c.cert {
				t.Errorf("certificate for wiki.example.com: %v, want %v (%v)", has, c.cert, got)
			}
			for _, h := range got {
				if strings.HasSuffix(h, ".") {
					t.Errorf("a certificate is requested for %q", h)
				}
			}
			for _, p := range []string{"/", "/x"} {
				if a := answer(t, routesOf(t, all["ctl"], "https"), req{"wiki.example.com", p, "GET"}); a != "404" {
					t.Errorf("closed host %s: %s", p, a)
				}
			}
		})
	}
}

// A stored mixed case wildcard (rows written before hosts were lower cased)
// is skipped under its lower case name.
func TestStoredMixedCaseWildcardIsSkipped(t *testing.T) {
	tl := mkTile(cause{name: "ok"}, "t1", "app1", httpOnly(okRow("*.Legacy.Example.net", "")), okRow("keep.example.com", ""))
	cfg, err := domain.Build(install, []domain.TileRoute{tl}, nil, expand)
	must(t, err)
	if got := managed(t, cfg, "https"); slices.Contains(got, "*.legacy.example.net") || !slices.Contains(got, "keep.example.com") {
		t.Errorf("managed = %v", got)
	}
	if strings.Contains(string(cfg), "Legacy") {
		t.Error("a host matcher keeps its upper case: Caddy compares the skip list as written")
	}
}
