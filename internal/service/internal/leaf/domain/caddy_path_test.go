package domain_test

import (
	"encoding/json"
	"slices"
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
		{"/admin%2Fx", app2, login, app2},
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
	for _, p := range []string{"/a?b", "/a#b", "/a[b]", "/a\\b", "/a*", "/a%zz", "/a%2A", "/a b", "/a{b}", "admin"} {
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

// The absolute form of a host (a trailing dot) is answered exactly like the
// host, whatever sits beside it, hostless custom routes included.
func TestAbsoluteHostAnswersLikeTheHost(t *testing.T) {
	asks := []req{}
	for _, h := range []string{"a.example.com", "b.example.com", "c.example.com", "x.example.com"} {
		for _, p := range []string{"/", "/admin", "/admin/x", "/api", "/other"} {
			for _, m := range []string{"GET", "POST"} {
				asks = append(asks, req{h, p, m}, req{h + ".", p, m})
			}
		}
	}
	for seed := int64(0); seed < 300; seed++ {
		in := install
		in.TrustedProxies = []string{"10.9.9.9"}
		in.Custom = `[{"handle":[{"handler":"static_response","status_code":200,"body":"custom"}]}]`
		in.Probe, in.ProbeID = "/.probe", "n"
		cfg, err := domain.Build(in, randTilesSeed(seed), nil, expand)
		must(t, err)
		for _, l := range []string{"http", "https"} {
			rs := routesOf(t, cfg, l)
			for i := 0; i < len(asks); i += 2 {
				a, b := resolve(t, rs, asks[i]), resolve(t, rs, asks[i+1])
				if a.what != b.what || !slicesEqual(a.gates, b.gates) {
					t.Fatalf("seed %d %s %v: %+v, with a dot %+v", seed, l, asks[i], a, b)
				}
			}
		}
	}
}

func slicesEqual(a, b []string) bool { return strings.Join(a, "|") == strings.Join(b, "|") }

// No certificate is asked for the absolute form of a host, on any listener;
// the host itself keeps its own.
func TestAbsoluteHostIsNoCertificate(t *testing.T) {
	tl := mkTile(cause{name: "ok"}, "t1", "app1", okRow("h.example.com", ""), okRow("*.wild.example.com", "/x"), waitRow("w.example.com", ""))
	in := install
	in.Managed = []string{"wild.example.com"}
	cfg, err := domain.Build(in, []domain.TileRoute{tl}, nil, expand)
	must(t, err)
	got := managed(t, cfg, "https")
	for _, h := range got {
		if strings.HasSuffix(h, ".") {
			t.Errorf("a certificate is requested for %q", h)
		}
	}
	if !slices.Contains(got, "h.example.com") {
		t.Errorf("h.example.com lost its certificate: %v", got)
	}
}

func buildPaths(t *testing.T, l string, rows ...store.Domain) (rs []json.RawMessage, problems []error) {
	t.Helper()
	in := install
	in.OnTile = func(_ string, err error) {
		if err != nil {
			problems = append(problems, err)
		}
	}
	tiles := []domain.TileRoute{mkTile(cause{name: "ok"}, "t1", "app1", rows...), mkTile(cause{name: "ok"}, "t2", "app2", okRow("h.example.com", ""))}
	cfg, err := domain.Build(in, tiles, nil, expand)
	must(t, err)
	return routesOf(t, cfg, l), problems
}

// An escape is read the way Caddy reads a request: /my%20app is the path
// "/my app", so a login on it protects it, and /admin%2Fx is /admin/x.
func TestPercentPathsAreDecoded(t *testing.T) {
	for _, l := range []string{"http", "https"} {
		rs, problems := buildPaths(t, l, loginAt("h.example.com", "/my%20app"), loginAt("h.example.com", "/admin%2Fx"))
		for p, want := range map[string]string{"/my app": "login>" + app1, "/MY APP/x": "login>" + app1, "/admin/x": "login>" + app1, "/admin": app2, "/": app2} {
			if got := answer(t, rs, req{"h.example.com", p, "GET"}); got != want {
				t.Errorf("%s %q: %s, want %s", l, p, got, want)
			}
		}
		if len(problems) != 0 {
			t.Errorf("%s: %v", l, problems)
		}
	}
}

// An open row with a path that cannot be read keeps serving where it did
// (Caddy reads the stored text as it always did); it never closes the host.
func TestOpenJunkKeepsServing(t *testing.T) {
	for p, probe := range map[string]string{"/adm[in]": "/admi", "/foo?x": "/foozx", "/a%zz": "/a%zz"} {
		rs, problems := buildPaths(t, "http", okRow("h.example.com", p))
		if got := answer(t, rs, req{"h.example.com", probe, "GET"}); got != app1 {
			t.Errorf("%s: %s", p, got)
		}
		if got := answer(t, rs, req{"h.example.com", "/", "GET"}); got != app2 {
			t.Errorf("%s: the host answers %s", p, got)
		}
		if len(problems) != 0 {
			t.Errorf("%s: %v", p, problems)
		}
	}
}

// ... unless its pattern could catch a protected address: then only its own
// path is held (503, with a problem), the host and the sibling are not.
func TestOpenJunkNextToLoginHeldAlone(t *testing.T) {
	for _, l := range []string{"http", "https"} {
		rs, problems := buildPaths(t, l, okRow("h.example.com", "/adm[ij]n"), loginAt("h.example.com", "/admin"))
		for p, want := range map[string]string{"/admjn": "503", "/admin": "login>" + app1, "/admin/x": "login>" + app1, "/": app2} {
			if got := answer(t, rs, req{"h.example.com", p, "GET"}); got != want {
				t.Errorf("%s %q: %s, want %s", l, p, got, want)
			}
		}
		if len(problems) != 1 {
			t.Errorf("%s: %v", l, problems)
		}
	}
}

// A path that is not UTF-8 or ends in a Unicode space (a no-break space typed
// as an escape) does not survive the config or a trim: it is refused, and a
// stored one holds the part before it instead of guarding another path.
func TestPathsThatDoNotRoundTripAreRefused(t *testing.T) {
	for _, p := range []string{"/a%C2%A0", "/caf%E9", "/a%E2%80%83"} {
		if c, err := domain.CleanPath(p); err == nil {
			t.Errorf("%q cleaned to %q, want refused", p, c)
		}
	}
	if c, err := domain.CleanPath("/my%20app"); err != nil || c != "/my app" {
		t.Errorf("/my%%20app = %q %v", c, err)
	}
	rs, _ := buildPaths(t, "https", loginAt("h.example.com", "/a\u00a0"))
	for p, want := range map[string]string{"/a": "503", "/a/x": "503", "/b": app2} {
		if got := answer(t, rs, req{"h.example.com", p, "GET"}); got != want {
			t.Errorf("stored /a+NBSP, %q: %s, want %s", p, got, want)
		}
	}
}

// A stored open glob that could catch a protected address below it stays held:
// /*/yyyyyy reads as /admin/yyyyyy, which the login on /admin asks more of.
func TestOpenGlobThatReachesBelowAProtectedPathIsHeld(t *testing.T) {
	for _, junk := range []string{"/*/yyyyyy", "/adm%69n*"} {
		rs, _ := buildPaths(t, "https", loginAt("h.example.com", "/admin"), okRow("h.example.com", junk))
		for _, p := range []string{"/admin/yyyyyy", "/admin/x"} {
			if got := answer(t, rs, req{"h.example.com", p, "GET"}); got == app1 {
				t.Errorf("open %s serves %s with no login", junk, p)
			}
		}
	}
}
