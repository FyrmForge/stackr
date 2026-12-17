package domain_test

import (
	"context"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/errs"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
)

// Tomcat, Jetty and Spring drop ;... from a segment and some stacks read \ as
// /: a request that spells /admin that way reaches the app of the open / row
// unless the login row catches it too. Checked on the real Caddy (table in
// the work notes): path_regexp sees the decoded path.
func TestLoginCatchesPathSyntax(t *testing.T) {
	login := "login>" + app1
	for _, l := range []string{"http", "https"} {
		rs, _ := buildPaths(t, l, loginAt("h.example.com", "/admin"))
		for p, want := range map[string]string{
			"/admin;x=1": login, "/admin;/x": login, "/;/admin": login, "/;x=1/admin": login,
			"/%3badmin": login, "/admin%5cx": login, "/\\admin": login, "/x/..%5cadmin": login,
			"/x/..;/admin": login, "/ADMIN;a": login, "/admin%3bx": login, "//admin;x": login,
			"/admin": login, "/admin/x": login,
			"/": app2, "/admins;x": app2, "/x;y": app2, "/other\\admins": app2, "/%2561dmin": app2,
		} {
			if got := answer(t, rs, req{"h.example.com", p, "GET"}); got != want {
				t.Errorf("%s %q: %s, want %s", l, p, got, want)
			}
		}
	}
}

// A longer open row below the login does not take the request first, and the
// segments of a longer login path must all be there, in order.
func TestPathSyntaxBeforeLongerOpenRow(t *testing.T) {
	login := "login>" + app1
	rs, _ := buildPaths(t, "http", loginAt("h.example.com", "/admin"), okRow("h.example.com", "/admin/public/page"), loginAt("h.example.com", "/a/b"))
	for p, want := range map[string]string{
		"/admin;x/public/page": login, "/admin\\public/page": login,
		"/admin/public/page": app1, "/a;x/b": login, "/a/\\/b;y": login, "/a;x": app2, "/b;x/a": app2,
	} {
		if got := answer(t, rs, req{"h.example.com", p, "GET"}); got != want {
			t.Errorf("%q: %s, want %s", p, got, want)
		}
	}
	_ = domain.Extras{}
}

// A stored protected /a?b is held at /a (what a URL calls the path) and also
// as the glob Caddy made of it, with what is below: /aXb and /a%3fb were
// protected on master, and stay out of the open row's reach.
func TestProtectedQueryMarkHeldTwice(t *testing.T) {
	for _, stored := range []string{"/a?b", "/a#b"} {
		for _, l := range []string{"http", "https"} {
			rs, problems := buildPaths(t, l, loginAt("h.example.com", stored), okRow("h.example.com", "/open"))
			probes := map[string]string{"/a": "503", "/a/x": "503", "/a%3fb": "503", "/aXb": "503", "/a%3fb/x": "503", "/open": app1, "/": app2}
			if stored == "/a#b" {
				probes = map[string]string{"/a": "503", "/a/x": "503", "/a%23b": "503", "/a%23b/x": "503", "/open": app1, "/": app2}
			}
			for p, want := range probes {
				if got := answer(t, rs, req{"h.example.com", p, "GET"}); got != want {
					t.Errorf("%s %s %q: %s, want %s", stored, l, p, got, want)
				}
			}
			if len(problems) == 0 {
				t.Errorf("%s: no problem raised", stored)
			}
		}
	}
}

// Save refuses what no real address is: a host past DNS's limits, a path that
// is the whole host written strangely, a login user a browser would split.
// An IP host, which works over http, stays; a trailing dot is dropped.
func TestSaveRefusals(t *testing.T) {
	l, _, web, api := setup(t)
	label := strings.Repeat("a", 64)
	long := strings.Repeat("a.", 130) + "com"
	for i, s := range []domain.Spec{
		{Host: label + ".example.com", Port: 80},
		{Host: long, Port: 80},
		{Host: "h1.example.com", Path: "/..", Port: 80},
		{Host: "h2.example.com", Path: "/a/../..", Port: 80},
		{Host: "h3.example.com", Port: 80, Extras: domain.Extras{BasicAuth: &domain.BasicAuth{User: "a:b", Password: "pw"}}},
	} {
		if _, err := l.Attach(ctx, web, s, false, nil); err == nil {
			t.Errorf("case %d: saved", i)
		} else if _, ok := errs.IsInvalid(err); !ok {
			t.Errorf("case %d: %v", i, err)
		}
	}
	d, err := l.Attach(ctx, web, domain.Spec{Host: "10.1.2.3", Port: 80}, false, nil)
	if err != nil || d.Host != "10.1.2.3" {
		t.Errorf("ip host: %v %v", d.Host, err)
	}
	d, err = l.Attach(ctx, api, domain.Spec{Host: "Dotted.example.com.", Port: 80}, false, nil)
	if err != nil || d.Host != "dotted.example.com" {
		t.Errorf("dotted host: %q %v", d.Host, err)
	}
}

// A host stored with a trailing dot answers for the normal name, and a
// login on it protects it.
func TestStoredDottedHostServesTheName(t *testing.T) {
	d := loginAt("Dot.example.com.", "/admin")
	rs, _ := buildPaths(t, "http", d, okRow("dot.example.com.", ""))
	for p, want := range map[string]string{"/admin": "login>" + app1, "/": app1} {
		for _, h := range []string{"dot.example.com", "dot.example.com."} {
			if got := answer(t, rs, req{h, p, "GET"}); got != want {
				t.Errorf("%s%s: %s, want %s", h, p, got, want)
			}
		}
	}
}

// The clash says which row has the address and on which tile, and that case
// does not count; a port out of range says what a port is.
func TestSaveWords(t *testing.T) {
	l, _, web, api := setup(t)
	l.WithTileName(func(_ context.Context, id string) string { return "web-" + id })
	if _, err := l.Attach(ctx, web, domain.Spec{Host: "w.example.com", Path: "/admin", Port: 80}, false, nil); err != nil {
		t.Fatal(err)
	}
	_, err := l.Attach(ctx, api, domain.Spec{Host: "W.example.com", Path: "/Admin/", Port: 80}, false, nil)
	if err == nil || !strings.Contains(err.Error(), "w.example.com/admin already exists on tile web-") || !strings.Contains(err.Error(), "upper and lower case count as the same") {
		t.Errorf("clash: %v", err)
	}
	// another org's row is not named: no tile, no spelling, only that it is taken
	l.WithOrgOf(func(_ context.Context, id string) (string, error) {
		if id == api {
			return "org-b", nil
		}
		return "org-a", nil
	})
	_, err = l.Attach(ctx, api, domain.Spec{Host: "W.example.com", Path: "/Admin/", Port: 80}, false, nil)
	if err == nil || !strings.Contains(err.Error(), "is already used by another organization") || strings.Contains(err.Error(), "tile") || strings.Contains(err.Error(), "web-") {
		t.Errorf("clash with another org: %v", err)
	}
	for _, port := range []int{70000, -1} {
		_, err = l.Attach(ctx, api, domain.Spec{Host: "p.example.com", Port: port}, false, nil)
		if err == nil || !strings.Contains(err.Error(), "must be 1 to 65535") {
			t.Errorf("port %d: %v", port, err)
		}
	}
}

// The private listener judges a row's path syntax the same way.
func TestLoginCatchesPathSyntaxPrivate(t *testing.T) {
	login := "login>" + app1
	tiles := []domain.TileRoute{
		mkTile(cause{name: "ok"}, "t1", "app1", loginAt("h.example.com", "/admin")),
		mkTile(cause{name: "ok"}, "t2", "app2", okRow("h.example.com", "")),
	}
	cfg, err := heldBuild(t, "private", tiles)
	if err != nil {
		t.Fatal(err)
	}
	rs := routesOf(t, cfg, "private")
	for p, want := range map[string]string{"/admin": login, "/admin;x=1": login, "/\\admin": login, "/%3badmin": login, "/": app2, "/x;y": app2} {
		if got := answer(t, rs, req{"h.example.com", p, "GET"}); got != want {
			t.Errorf("%q: %s, want %s", p, got, want)
		}
	}
}

// A visitor list keeps its ranges in the copy that catches ; and \ in a
// path: a visitor in range gets the app, one outside gets 403.
func TestPathSyntaxKeepsTheVisitorRanges(t *testing.T) {
	for _, tc := range []struct {
		allow string
		deny  bool
	}{{"100.64.0.0/10", false}, {"10.0.0.0/8", true}} {
		d := row("h.example.com", domain.Extras{Allow: []string{tc.allow}})
		d.Path, d.ForceHTTPS = "/api", false
		rs, _ := buildPaths(t, "https", d)
		for _, p := range []string{"/api", "/api/x", "/api;jsessionid=a", "/api\\x"} {
			if got := answer(t, rs, req{"h.example.com", p, "GET"}); (got == "403") != tc.deny {
				t.Errorf("allow %s %q: %s, deny = %v", tc.allow, p, got, tc.deny)
			}
		}
	}
}
