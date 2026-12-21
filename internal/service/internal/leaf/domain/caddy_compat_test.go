package domain_test

import (
	"math/rand"
	"net/url"
	"path"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// storable are paths master accepts on save (a /, no space, * or braces) and
// that are not clean: dirty dots and slashes, case, marks and escapes.
var storable = []string{
	"", "/", "/admin", "/Admin/", "//admin", "/a/../admin", "/./api//", "/ADMIN", "/api", "/api/v1",
	"/adm[in]", "/foo?x", "/x#y", "/my%20app", "/MY%20APP/", "/a%2Fb", "/a%zz", "/a%25b", "/admin\\", "/a[b", "/p%3Fq",
}

type compatRow struct {
	d    store.Domain
	open bool
}

// masterAnswer is what master's build did with the rows as stored: a pattern
// of the stored path and one below it, in the order of master's sort (longer
// stored path first), the first that matches answers. true when that is an
// open row.
func masterAnswer(rows []compatRow, rawPath string) (open, found bool) {
	rs := slices.Clone(rows)
	sort.SliceStable(rs, func(i, j int) bool {
		a, b := rs[i].d.Path, rs[j].d.Path
		if len(a) != len(b) {
			return len(a) > len(b)
		}
		return a < b
	})
	for _, r := range rs {
		p := r.d.Path
		if p == "" || caddyPathMatch(p, rawPath) || caddyPathMatch(p+"/*", rawPath) {
			return r.open, true
		}
	}
	return false, false
}

// meant is whether the protected row q was meant to cover the request: its
// path as read (cleaned, decoded), or the whole host when it cannot be read.
func meant(q store.Domain, rawPath string) bool {
	ip, err := domain.CleanPath(q.Path)
	if err != nil {
		ip = domain.HeldPath(q.Path)
	}
	ip = strings.ToLower(ip)
	d, err := url.PathUnescape(rawPath)
	if err != nil {
		d = rawPath
	}
	d = strings.ToLower(path.Clean(d))
	return ip == "" || d == ip || strings.HasPrefix(d, ip+"/")
}

// Every address that served an app without a login on master, and that no
// protected row was meant to cover, still serves it: a stored row that is
// open must not be closed by the new reading of paths, cases and escapes.
func TestNoOpenAddressClosedForStoredRows(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	for seed := 0; seed < 400; seed++ {
		var rows []compatRow
		var tiles []domain.TileRoute
		for i := 0; i < 1+rng.Intn(4); i++ {
			p := storable[rng.Intn(len(storable))]
			open := rng.Intn(3) != 0
			d := okRow("h.example.com", p)
			if !open {
				d = loginAt("h.example.com", p)
			}
			d.ID = ""
			rows = append(rows, compatRow{d, open})
			tiles = append(tiles, mkTile(cause{name: "ok"}, "t"+string(rune('a'+i)), "app"+string(rune('a'+i)), d))
		}
		in := install
		in.OnTile = func(string, error) {}
		cfg, err := domain.Build(in, tiles, nil, expand)
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		rs := routesOf(t, cfg, "http")
		probes := []string{"/", "/admin", "/ADMIN/x", "/api/v1", "/my%20app", "/my app", "/admin/x"}
		for _, r := range rows {
			p := r.d.Path
			for _, x := range []string{p, strings.ToUpper(p), p + "/x"} {
				probes = append(probes, strings.NewReplacer("[in]", "i", "?", "z", "[", "b", "\\", "z").Replace(x))
			}
			if c, err := domain.CleanPath(p); err == nil {
				probes = append(probes, c, c+"/x", strings.ReplaceAll(c, " ", "%20"))
			}
		}
		for _, raw := range probes {
			if !strings.HasPrefix(raw, "/") {
				continue
			}
			open, found := masterAnswer(rows, raw)
			if !found || !open {
				continue
			}
			covered := false
			for _, q := range rows {
				covered = covered || !q.open && meant(q.d, raw)
			}
			if covered {
				continue
			}
			if got := answer(t, rs, req{"h.example.com", raw, "GET"}); !strings.HasPrefix(got, "app:") {
				t.Fatalf("seed %d: %q got %s, master served it open; rows %+v", seed, raw, got, rowsText(rows))
			}
		}
	}
}

func rowsText(rows []compatRow) []string {
	var out []string
	for _, r := range rows {
		k := "open"
		if !r.open {
			k = "login"
		}
		out = append(out, k+" "+r.d.Path)
	}
	return out
}
