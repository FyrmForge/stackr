package domain_test

import (
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

func loginAt(host, path string) store.Domain {
	d := row(host, domain.Extras{BasicAuth: &domain.BasicAuth{User: "u", Password: "pw"}})
	d.Path, d.ForceHTTPS = path, false
	return d
}

// A stored path that is not clean still protects what it was meant to:
// /admin/ left /admin and /admin/x open, the case of /Admin never mattered to
// Caddy. What cannot be cleaned is held, as wide as HeldPath says.
func TestStoredPathsProtectWhatTheyMeant(t *testing.T) {
	login, held := "login>"+app1, "503"
	for _, c := range []struct {
		path               string
		admin, adminX, top string
	}{
		{"/admin", login, login, app2},
		{"/admin/", login, login, app2},
		{"//admin", login, login, app2},
		{"/a/../admin", login, login, app2},
		{"/./admin//", login, login, app2},
		{"/ADMIN", login, login, app2},
		{"/admin?x=1", held, held, app2},
		{"/admin#top", held, held, app2},
		{"/adm[in]", held, held, held},
		{"/admin%2Fx", held, held, held},
		{"/admin\\", held, held, held},
		{"/admin*", held, held, held},
		{"/a/b[1]", app2, app2, app2},
	} {
		for _, l := range []string{"http", "https"} {
			t.Run(c.path+"/"+l, func(t *testing.T) {
				var errsSeen []error
				in := install
				in.OnTile = func(_ string, err error) {
					if err != nil {
						errsSeen = append(errsSeen, err)
					}
				}
				tiles := []domain.TileRoute{
					mkTile(cause{name: "ok"}, "t1", "app1", loginAt("h.example.com", c.path)),
					mkTile(cause{name: "ok"}, "t2", "app2", okRow("h.example.com", "")),
				}
				cfg, err := domain.Build(in, tiles, nil, expand)
				must(t, err)
				rs := routesOf(t, cfg, l)
				for _, a := range []struct{ path, want string }{{"/admin", c.admin}, {"/admin/x", c.adminX}, {"/Admin/X", c.adminX}, {"/", c.top}} {
					if got := answer(t, rs, req{"h.example.com", a.path, "GET"}); got != a.want {
						t.Errorf("%s: %s, want %s", a.path, got, a.want)
					}
				}
				if (c.admin == held || c.top == held) && len(errsSeen) == 0 {
					t.Error("a held row raised no problem")
				}
			})
		}
	}
}

// Rows with the same address once cleaned and compared without case: the
// protected one wins, whichever comes first, and the other is named.
func TestSameAddressProtectedWins(t *testing.T) {
	for _, order := range []string{"login first", "open first"} {
		for _, path := range []string{"/Admin", "/admin/", "//ADMIN"} {
			t.Run(order+path, func(t *testing.T) {
				var seen []domain.Held
				in := install
				in.OnTile = func(_ string, err error) { seen = append(seen, domain.HeldRows(err)...) }
				a := mkTile(cause{name: "ok"}, "t1", "app1", loginAt("h.example.com", "/admin"))
				b := mkTile(cause{name: "ok"}, "t2", "app2", okRow("h.example.com", path))
				tiles := []domain.TileRoute{a, b}
				if order == "open first" {
					tiles = []domain.TileRoute{b, a}
				}
				cfg, err := domain.Build(in, tiles, nil, expand)
				must(t, err)
				for _, l := range []string{"http", "https"} {
					rs := routesOf(t, cfg, l)
					for _, p := range []string{"/admin", "/ADMIN", "/Admin/x"} {
						if got := answer(t, rs, req{"h.example.com", p, "GET"}); got != "login>"+app1 {
							t.Errorf("%s %s: %s", l, p, got)
						}
					}
				}
				if len(seen) == 0 || !strings.Contains(seen[0].Addr, "h.example.com") {
					t.Errorf("the row left out is not named: %+v", seen)
				}
			})
		}
	}
}

// A path is cleaned and compared without case on save.
func TestPathOnSave(t *testing.T) {
	l, _, web, api := setup(t)
	d, err := l.Attach(ctx, web, domain.Spec{Host: "a.example.com", Path: "//Admin//x/", Port: 80}, false, nil)
	if err != nil || d.Path != "/Admin/x" {
		t.Fatalf("%q, %v", d.Path, err)
	}
	for _, p := range []string{"/admin/X", "/ADMIN/x/", "/a/../Admin/x"} {
		if _, err := l.Attach(ctx, api, domain.Spec{Host: "A.example.com", Path: p, Port: 80}, false, nil); err == nil {
			t.Errorf("%q: the same address as /Admin/x was taken", p)
		} else if _, ok := errs.IsConflict(err); !ok {
			t.Errorf("%q: %v", p, err)
		}
	}
	for _, p := range []string{"/a?b", "/a#b", "/a[b]", "/a\\b", "/a*", "/a%2Fb", "/a b", "/a{b}", "admin"} {
		_, err := l.Attach(ctx, api, domain.Spec{Host: "b.example.com", Path: p, Port: 80}, false, nil)
		if inv, ok := errs.IsInvalid(err); !ok || inv.Field != "path" {
			t.Errorf("%q: %v", p, err)
		}
	}
}

// The visitor list, the proxy lock and the 405 of a method limited login row
// read a dirty path the same way.
func TestGuardsReadDirtyPaths(t *testing.T) {
	for _, path := range []string{"/admin/", "//Admin", "/a/../admin"} {
		for _, k := range loginKinds("h.example.com", path) {
			t.Run(path+"/"+k.name, func(t *testing.T) {
				admin := mkTile(cause{name: "ok"}, "t1", "app1", httpOnly(k.row()))
				admin.Fwd[fwdURL] = domain.FwdTarget{IP: ip93}
				if k.tile != nil {
					k.tile(&admin)
				}
				in := install
				if k.in != nil {
					k.in(&in)
				}
				tiles := []domain.TileRoute{admin, mkTile(cause{name: "ok"}, "t2", "app2", okRow("h.example.com", ""))}
				cfg, err := domain.Build(in, tiles, nil, expand)
				must(t, err)
				for _, l := range []string{"http", "https"} {
					rs := routesOf(t, cfg, l)
					for _, p := range []string{"/admin", "/admin/x", "/ADMIN/x"} {
						if got := answer(t, rs, req{"h.example.com", p, "GET"}); got != k.want {
							t.Errorf("%s %s: %s, want %s", l, p, got, k.want)
						}
					}
				}
			})
		}
	}
}
