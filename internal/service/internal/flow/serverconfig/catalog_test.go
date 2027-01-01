package serverconfig_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/flow/serverconfig"
)

const catA = "https://lists.example.com/a.yml"
const catB = "https://lists.example.com/b.yml"

// catRows is each change as kind, tile and field, and "?" when it is optional.
func catRows(p serverconfig.Plan) []string {
	var out []string
	for _, c := range p.Changes {
		row := strings.TrimSpace(c.Kind + " " + c.Tile + " " + c.Field)
		if c.Optional {
			row += " ?"
		}
		out = append(out, row)
	}
	return out
}

func withCatalogs(l *serverconfig.Live) {
	l.Catalogs = []serverconfig.CatalogLive{
		{ID: "default", Builtin: true, Enabled: true},
		{ID: "id-a", URL: catA, Enabled: true},
		{ID: "id-b", URL: catB, Enabled: false},
	}
}

func TestDiffCatalogs(t *testing.T) {
	for _, tc := range []struct {
		name, file string
		mut        func(*serverconfig.Live)
		rows       []string
	}{
		{name: "no block says nothing", file: "", mut: withCatalogs},
		{name: "built-in on and nothing else says nothing", file: "catalogs:\n  builtin: true\n", mut: withCatalogs},
		{name: "add a list", file: "catalogs:\n  lists:\n    - url: " + catA + "\n", rows: []string{"catalog-add " + catA}},
		{name: "add a list off", file: "catalogs:\n  lists:\n    - url: " + catA + "\n      enabled: false\n",
			rows: []string{"catalog-add " + catA, "catalog-switch " + catA + " enabled"}},
		{name: "switch a list off", file: "catalogs:\n  lists:\n    - url: " + catA + "\n      enabled: false\n    - url: " + catB + "\n", mut: withCatalogs,
			rows: []string{"catalog-switch " + catA + " enabled", "catalog-switch " + catB + " enabled"}},
		{name: "switch a list on", file: "catalogs:\n  lists:\n    - url: " + catA + "\n    - url: " + catB + "\n      enabled: true\n", mut: withCatalogs,
			rows: []string{"catalog-switch " + catB + " enabled"}},
		{name: "a list with enabled left out is on", file: "catalogs:\n  lists:\n    - url: " + catA + "\n    - url: " + catB + "\n", mut: withCatalogs,
			rows: []string{"catalog-switch " + catB + " enabled"}},
		{name: "built-in off", file: "catalogs:\n  builtin: false\n", mut: withCatalogs,
			rows: []string{"catalog-switch built-in enabled"}},
		{name: "built-in already off", file: "catalogs:\n  builtin: false\n", mut: func(l *serverconfig.Live) {
			withCatalogs(l)
			l.Catalogs[0].Enabled = false
		}},
		{name: "own list left out is an unticked removal", file: "catalogs:\n  lists: []\n", mut: withCatalogs,
			rows: []string{"catalog-delete " + catA + " ?", "catalog-delete " + catB + " ?"}},
		{name: "lists left out says nothing about own lists", file: "catalogs:\n  builtin: true\n", mut: withCatalogs},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mut []func(*serverconfig.Live)
			if tc.mut != nil {
				mut = append(mut, tc.mut)
			}
			p := diff(t, tc.file, mut...)
			if p.Blocked() {
				t.Fatalf("blockers: %q", p.Blockers)
			}
			if got := catRows(p); !slices.Equal(got, tc.rows) {
				t.Errorf("rows = %q\nwant   %q", got, tc.rows)
			}
		})
	}
}

func TestDiffCatalogsRemovalNeverBuiltIn(t *testing.T) {
	p := diff(t, "catalogs:\n  lists: []\n", withCatalogs)
	for _, c := range p.Changes {
		if c.Tile == serverconfig.CatalogBuiltin || c.Kind == "catalog-delete" && !c.Optional {
			t.Errorf("unexpected row: %+v", c)
		}
	}
}

func TestParseCatalogsRefuses(t *testing.T) {
	for _, body := range []string{
		"catalogs:\n  lists:\n    - url: http://lists.example.com/a.yml\n",
		"catalogs:\n  lists:\n    - url: https://user:pw@lists.example.com/a.yml\n",
		"catalogs:\n  lists:\n    - url: https://lists.example.com/a.yml#frag\n",
		"catalogs:\n  lists:\n    - url: ''\n",
		"catalogs:\n  lists:\n    - url: " + catA + "\n    - url: " + catA + "\n",
		"catalogs:\n  lists:\n    - url: " + catA + "\n      nope: 1\n",
		"catalogs:\n  nope: 1\n",
	} {
		if _, err := serverconfig.Parse([]byte(v1 + body)); err == nil {
			t.Errorf("parsed %q", body)
		}
	}
}

func TestParseCatalogsNormalises(t *testing.T) {
	f := parse(t, "catalogs:\n  lists:\n    - url: https://LISTS.example.com/a.yml\n")
	if got := f.Catalogs.Lists[0].URL; got != "https://lists.example.com/a.yml" {
		t.Errorf("url = %q", got)
	}
}

func TestExportCatalogsThenDiffIsClean(t *testing.T) {
	l := full()
	withCatalogs(&l)
	l.Catalogs[0].Enabled = false // built-in off
	out, err := serverconfig.Export(l)
	if err != nil {
		t.Fatal(err)
	}
	f, err := serverconfig.Parse(out)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if p := serverconfig.Diff(f, l); len(p.Changes) != 0 || p.Blocked() {
		t.Errorf("export diffs against itself: %+v\n%s", p, out)
	}
	s := string(out)
	for _, want := range []string{"catalogs:", "builtin: false", "url: " + catA, "url: " + catB, "enabled: false"} {
		if !strings.Contains(s, want) {
			t.Errorf("export lacks %q:\n%s", want, s)
		}
	}
	if strings.Contains(s, "name:") && strings.Contains(s, "FyrmForge") {
		t.Errorf("the list name is not written:\n%s", s)
	}
	if out, _ := serverconfig.Export(full()); strings.Contains(string(out), "catalogs") {
		t.Errorf("no lists and built-in on exports a block:\n%s", out)
	}
}
