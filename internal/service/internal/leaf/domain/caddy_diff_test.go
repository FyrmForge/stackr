package domain_test

import (
	"fmt"
	"math/rand"
	"slices"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

func randTilesSeed(seed int64) []domain.TileRoute { return randTiles(rand.New(rand.NewSource(seed))) }

// randTiles is a random mix of rows on a few hosts and paths: every kind of
// login, http-only and https rows, redirects, raw rows, wildcards.
func randTiles(rng *rand.Rand) []domain.TileRoute {
	hosts := []string{"a.example.com", "b.example.com", "*.example.com", "a.example.com", "*.example.com"}
	paths := []string{"", "", "/admin", "/admin/x", "/api"}
	seen := map[string]bool{}
	var tiles []domain.TileRoute
	for ti := 0; ti < 1+rng.Intn(3); ti++ {
		tl := mkTile(cause{name: "ok"}, fmt.Sprintf("t%d", ti), fmt.Sprintf("app%d", ti))
		tl.Fwd[fwdURL] = domain.FwdTarget{IP: ip93}
		if rng.Intn(6) == 0 {
			tl.Protect = &domain.BasicAuth{User: "tile", Password: "pw"}
		}
		for ri := 0; ri < 1+rng.Intn(4); ri++ {
			h, p := hosts[rng.Intn(len(hosts))], paths[rng.Intn(len(paths))]
			if seen[h+p] {
				continue
			}
			seen[h+p] = true
			var e domain.Extras
			switch rng.Intn(7) {
			case 1:
				e.BasicAuth = &domain.BasicAuth{User: fmt.Sprintf("u%d", rng.Intn(2)), Password: "pw"}
			case 2:
				e.ForwardAuth = &domain.ForwardAuth{URL: fwdURL}
			case 3:
				e.Allow = []string{"100.64.0.0/10"}
			case 4:
				e.Allow = []string{"10.0.0.0/8"}
			case 5:
				e.Through = domain.ThroughProxy
			}
			if rng.Intn(5) == 0 {
				e.Methods = []string{"GET"}
			}
			d := row(h, e)
			d.Path, d.ForceHTTPS = p, false
			d.HTTPS = rng.Intn(2) == 0
			switch rng.Intn(14) {
			case 0:
				d.RedirectTo = "new.example.com"
			case 1:
				d.ProxyJSON, d.RawCaddy = "", `{"handle":[{"handler":"static_response","status_code":200,"body":"raw"}]}`
			}
			tl.Domains = append(tl.Domains, d)
		}
		if len(tl.Domains) > 0 {
			tiles = append(tiles, tl)
		}
	}
	return tiles
}

// httpsRef is the old placement rule: only a row with https rides :443. The
// reference config is the same input without the http-only rows.
func httpsRef(tiles []domain.TileRoute) []domain.TileRoute {
	var out []domain.TileRoute
	for _, tl := range tiles {
		ds := slices.Clone(tl.Domains)
		tl.Domains = slices.DeleteFunc(ds, func(d store.Domain) bool { return !d.HTTPS })
		out = append(out, tl)
	}
	return out
}

// worse says whether got is less protected than old for the same request:
// an open app where nothing or a denial was, or an app that asks less.
func worse(old, got result) string {
	switch {
	case got.deny() || !got.app():
		return ""
	case got.what == old.what && slices.Equal(got.gates, old.gates):
		return ""
	case old.deny():
		return "was denied, now the app"
	case old.app():
		for _, g := range old.gates {
			if !slices.Contains(got.gates, g) {
				return "lost gate " + g
			}
		}
	case len(got.gates) == 0:
		return "an open app where there was none"
	}
	return ""
}

// Adding a route on :443 never makes a request answer with less protection
// than without it (8d9ec4cc's rule: only https rows ride :443).
func TestNoLessProtectionOnHTTPSThanBefore(t *testing.T) {
	asks := func() (out []req) {
		for _, h := range []string{"a.example.com", "b.example.com", "c.example.com", "x.y.example.com"} {
			for _, p := range []string{"/", "/admin", "/admin/x", "/api", "/api/z", "/other"} {
				for _, m := range []string{"GET", "POST"} {
					out = append(out, req{h, p, m})
				}
			}
		}
		return
	}()
	for seed := int64(0); seed < 400; seed++ {
		tiles := randTiles(rand.New(rand.NewSource(seed)))
		in := install
		in.TrustedProxies = []string{"10.9.9.9"}
		now, err := domain.Build(in, tiles, nil, expand)
		must(t, err)
		old, err := domain.Build(in, httpsRef(tiles), nil, expand)
		must(t, err)
		rn, ro := routesOf(t, now, "https"), routesOf(t, old, "https")
		for _, r := range asks {
			if why := worse(resolve(t, ro, r), resolve(t, rn, r)); why != "" {
				t.Fatalf("seed %d %v: %s: old %+v, now %+v", seed, r, why, resolve(t, ro, r), resolve(t, rn, r))
			}
		}
	}
}
