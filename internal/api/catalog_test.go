package api_test

import (
	"strings"
	"testing"
)

const widgetList = `catalog: 1
name: Other
entries:
  - kind: connector
    name: widget
    label: Widget
    hint: Serves widgets.
    publisher: Acme
    source: https://github.com/acme/widget
    versions:
      - version: 1.0.0
        image: ghcr.io/acme/widget:1.0.0@sha256:e2f5352a521e11416a76b70593657ccf94dad36fe58a8872b78ebc28aaca150b
        contract: 2
`

// The list routes: the server admin reads and changes the lists, an owner or a
// stranger gets 403 on the admin verb; the org search is the owner's, a
// stranger is 404.
func TestCatalogListRoutes(t *testing.T) {
	w := newWorld(t)
	for _, c := range []struct {
		key, method, path, body string
		want                    int
	}{
		{w.admin, "GET", "/admin/catalogs", "", 200},
		{w.owner, "GET", "/admin/catalogs", "", 403},
		{w.stranger, "GET", "/admin/catalogs", "", 403},
		{w.admin, "POST", "/admin/catalogs", `{"url":"http://example.com/list.yaml"}`, 400},
		{w.owner, "POST", "/admin/catalogs", `{"url":"https://example.com/list.yaml"}`, 403},
		{w.stranger, "POST", "/admin/catalogs", `{"url":"https://example.com/list.yaml"}`, 403},
		{w.admin, "POST", "/admin/catalogs", `{"url":"https://example.com/list.yaml","extra":1}`, 400},
		{w.admin, "PATCH", "/admin/catalogs/x", `{}`, 400},
		{w.admin, "PATCH", "/admin/catalogs/x", `{"enabled":false}`, 404},
		{w.owner, "PATCH", "/admin/catalogs/x", `{"enabled":false}`, 403},
		{w.stranger, "PATCH", "/admin/catalogs/x", `{"enabled":false}`, 403},
		{w.admin, "POST", "/admin/catalogs/x/refresh", "", 404},
		{w.owner, "POST", "/admin/catalogs/x/refresh", "", 403},
		{w.admin, "DELETE", "/admin/catalogs/x", "", 404},
		{w.owner, "DELETE", "/admin/catalogs/x", "", 403},
		{w.admin, "GET", "/admin/catalog?q=widget", "", 200},
		{w.owner, "GET", "/admin/catalog?q=widget", "", 403},
		{w.owner, "GET", "/orgs/acme/catalog?q=widget", "", 200},
		{w.owner, "GET", "/orgs/acme/catalog?q=widget&refresh=true", "", 200},
		{w.stranger, "GET", "/orgs/acme/catalog?q=widget", "", 404},
	} {
		if code, out := w.do(t, c.key, c.method, c.path, c.body); code != c.want {
			t.Errorf("%s %s = %d %s, want %d", c.method, c.path, code, out, c.want)
		}
	}
}

// A refused address saves nothing; a patch with both fields is refused whole
// when the address is bad, so the switch does not move either.
func TestCatalogListChanges(t *testing.T) {
	w := newWorld(t)
	id := w.env.CatalogList(t, "Other", "https://lists.example.com/other.yaml", widgetList, "")
	path := "/admin/catalogs/" + id

	if code, out := w.do(t, w.admin, "PATCH", path, `{"url":"http://lists.example.com/x.yaml","enabled":false}`); code != 400 || !strings.Contains(out, `"url"`) {
		t.Fatalf("bad url with enabled = %d %s, want a 400 naming url", code, out)
	}
	if code, out := w.do(t, w.admin, "GET", "/admin/catalogs", ""); code != 200 || !strings.Contains(out, `"enabled":true`) {
		t.Fatalf("list after a refused patch = %d %s, want the list still on", code, out)
	}
	if code, out := w.do(t, w.admin, "PATCH", path, `{"enabled":false}`); code != 200 || !strings.Contains(out, `"enabled":false`) {
		t.Fatalf("switch off = %d %s", code, out)
	}
	if code, out := w.do(t, w.admin, "POST", "/admin/catalogs/"+id+"/refresh", ""); code != 200 || !strings.Contains(out, `"name":"Other"`) {
		t.Fatalf("refresh = %d %s", code, out)
	}
	if code, out := w.do(t, w.admin, "GET", "/admin/catalog?q=widget", ""); code != 200 || strings.Contains(out, `"Widget"`) {
		t.Fatalf("search with the list off = %d %s, want no widget", code, out)
	}
	if code, _ := w.do(t, w.admin, "DELETE", path, ""); code != 204 {
		t.Fatalf("remove = %d, want 204", code)
	}
	if code, out := w.do(t, w.admin, "GET", "/admin/catalogs", ""); code != 200 || strings.Contains(out, id) {
		t.Fatalf("list after remove = %d %s", code, out)
	}
}

// The search reads the copies the lists hold, by every word of q, and a refused
// add saves nothing.
func TestCatalogSearchReads(t *testing.T) {
	w := newWorld(t)
	w.env.CatalogList(t, "Other", "https://lists.example.com/other.yaml", widgetList, "")
	code, out := w.do(t, w.owner, "GET", "/orgs/acme/catalog?q=widget+acme", "")
	if code != 200 || !strings.Contains(out, `"name":"widget"`) || !strings.Contains(out, `"fits":true`) {
		t.Fatalf("org search = %d %s", code, out)
	}
	if _, out := w.do(t, w.owner, "GET", "/orgs/acme/catalog?q=zzz-nothing", ""); !strings.Contains(out, `"results":[]`) {
		t.Errorf("no match = %s, want results []", out)
	}
	if code, out := w.do(t, w.admin, "GET", "/admin/catalog?q=widget", ""); code != 200 || !strings.Contains(out, `"name":"widget"`) {
		t.Errorf("server search = %d %s", code, out)
	}
	if code, out := w.do(t, w.admin, "POST", "/admin/catalogs", `{"url":"http://example.com/list.yaml"}`); code != 400 || !strings.Contains(out, `"url"`) {
		t.Errorf("add refused = %d %s", code, out)
	}
	if _, out := w.do(t, w.admin, "GET", "/admin/catalogs", ""); strings.Contains(out, "http://example.com") {
		t.Errorf("a refused add was saved: %s", out)
	}
}
