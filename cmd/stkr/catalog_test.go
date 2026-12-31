package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

const (
	listsJSON = `[{"id":"l1","name":"FyrmForge","enabled":true},{"id":"l2","name":"Other","enabled":false}]`
	widgetRow = `{"results":[{"list":"Other","list_id":"l2","name":"widget","label":"Widget","publisher":"Acme","version":"1.1.0","image":"ghcr.io/acme/widget:1.1.0@sha256:bb","fits":false,"why":"Needs stackr >=0.9.0.","installed":false}],"notes":["Other could not be refreshed: timeout"]}`
	// the install the update tests read: it has a listed update
	listedInstall = `{"id":"i1","label":"Widget","version":"1.0.0","catalog":{"list":"Other","update":"1.1.0","update_image":"ghcr.io/acme/widget:1.1.0@sha256:bb","warning":"Listed 1.0.0 has another digest."}}`
)

// catalogSrv answers the routes in answers by "METHOD path" and everything else
// with {}; it records every request as the other fakes do.
func catalogSrv(t *testing.T, answers map[string]string) *recorder {
	t.Helper()
	r := &recorder{}
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		mu.Lock()
		r.reqs = append(r.reqs, req.Method+" "+req.URL.RequestURI()+" "+string(b))
		mu.Unlock()
		if out, ok := answers[req.Method+" "+req.URL.Path]; ok {
			_, _ = io.WriteString(w, out)
			return
		}
		if req.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		_, _ = io.WriteString(w, `{}`)
	}))
	t.Cleanup(srv.Close)
	useServer(t, srv.URL)
	return r
}

// The server's lists: a name or an id names one, a name in any case; on, off
// and edit send one field; refresh with no list reads the enabled ones.
func TestServerCatalogsRoutes(t *testing.T) {
	const c = "/api/v1/admin/catalogs"
	answers := map[string]string{"GET " + c: listsJSON}
	for _, tc := range []struct{ args, want string }{
		{"catalogs ls", "GET " + c + " "},
		{"catalogs add https://lists.example.com/a.yaml", "POST " + c + ` {"url":"https://lists.example.com/a.yaml"}`},
		{"catalogs edit OTHER https://lists.example.com/b.yaml", "PATCH " + c + `/l2 {"url":"https://lists.example.com/b.yaml"}`},
		{"catalogs on Other", "PATCH " + c + `/l2 {"enabled":true}`},
		{"catalogs off l1", "PATCH " + c + `/l1 {"enabled":false}`},
		{"catalogs refresh", "POST " + c + "/l1/refresh "},
		{"catalogs refresh other", "POST " + c + "/l2/refresh "},
		{"catalogs rm Other -y", "DELETE " + c + "/l2 "},
	} {
		r := catalogSrv(t, answers)
		if code, _, errw := cli(t, append([]string{"server"}, strings.Fields(tc.args)...)...); code != 0 {
			t.Errorf("%s = %d %s", tc.args, code, errw)
			continue
		}
		if len(r.reqs) == 0 || r.reqs[len(r.reqs)-1] != tc.want {
			t.Errorf("%s sent %q, want last %q", tc.args, r.reqs, tc.want)
		}
	}
	r := catalogSrv(t, answers)
	if code, _, _ := cli(t, "server", "catalogs", "refresh"); code != 0 || len(r.reqs) != 2 {
		t.Errorf("refresh with no list sent %q, want the list and one refresh", r.reqs)
	}
	r = catalogSrv(t, answers)
	if code, _, errw := cli(t, "server", "catalogs", "rm", "Other"); code == 0 || len(r.reqs) != 0 || !strings.Contains(errw, "--yes") {
		t.Errorf("rm without --yes = %d %q, sent %q; want a refusal and no request", code, errw, r.reqs)
	}
	r = catalogSrv(t, answers)
	code, _, errw := cli(t, "server", "catalogs", "on", "nowhere")
	if code != 2 || !strings.Contains(errw, "FyrmForge, Other") {
		t.Errorf("unknown list = %d %q, want a usage error naming the lists", code, errw)
	}
	if len(r.reqs) != 1 {
		t.Errorf("unknown list sent %q, want the list read only", r.reqs)
	}
}

// Search sends the words and the refresh flag, prints the fitting table and
// the reason for a connector that does not fit, and the notes.
func TestCatalogSearchCLI(t *testing.T) {
	r := catalogSrv(t, map[string]string{
		"GET /api/v1/orgs/acme/catalog": widgetRow,
		"GET /api/v1/admin/catalog":     widgetRow,
	})
	code, out, errw := cli(t, "org", "connectors", "search", "widget", "acme")
	if code != 0 || !strings.Contains(r.reqs[0], "GET /api/v1/orgs/acme/catalog?q=widget+acme ") {
		t.Fatalf("org search = %d %q %s", code, r.reqs, errw)
	}
	for _, s := range []string{"widget", "Acme", "1.1.0", "Other", "Needs stackr >=0.9.0.", "Other could not be refreshed"} {
		if !strings.Contains(out+errw, s) {
			t.Errorf("search output lacks %q:\n%s%s", s, out, errw)
		}
	}
	if code, _, _ := cli(t, "server", "connectors", "search", "widget", "--refresh"); code != 0 ||
		r.reqs[len(r.reqs)-1] != "GET /api/v1/admin/catalog?q=widget&refresh=true " {
		t.Errorf("server search sent %q", r.reqs)
	}
	if code, out, _ := cli(t, "--json", "org", "connectors", "search", "widget"); code != 0 || !strings.Contains(out, `"results"`) || !strings.Contains(out, `"notes"`) {
		t.Errorf("json search = %d %s, want the whole answer", code, out)
	}
}

// Installing by a catalog name sends the list and installs the image the
// review showed, not the name typed.
func TestInstallFromListCLI(t *testing.T) {
	r := plansrv(t)
	if code, _, errw := cli(t, "org", "connectors", "install", "widget", "--list", "Other", "-y"); code != 0 {
		t.Fatalf("install = %d %s", code, errw)
	}
	if !strings.Contains(r.reqs[0], `"list":"Other"`) || !strings.Contains(r.reqs[0], `"image":"widget"`) {
		t.Errorf("plan sent %q", r.reqs[0])
	}
	if !strings.Contains(r.reqs[1], `"image":"ghcr.io/acme/dns@sha256:aa"`) || !strings.Contains(r.reqs[1], `"list":"Other"`) {
		t.Errorf("install sent %q, want the plan's image", r.reqs[1])
	}
}

// update with no image takes the listed update; with none it says so and
// sends nothing to update.
func TestUpdateListedCLI(t *testing.T) {
	const base = "/api/v1/orgs/acme/connector-installs/i1"
	r := catalogSrv(t, map[string]string{
		"GET " + base:                             listedInstall,
		"POST " + base + "/update-plan":           testPlan,
		"GET /api/v1/admin/connector-installs/i1": `{"id":"i1","catalog":{}}`,
	})
	if code, _, errw := cli(t, "org", "connectors", "update", "i1", "-y"); code != 0 {
		t.Fatalf("update = %d %s", code, errw)
	}
	if len(r.reqs) != 3 || !strings.Contains(r.reqs[1], `"image":"ghcr.io/acme/widget:1.1.0@sha256:bb"`) {
		t.Errorf("update sent %q, want the listed image in the plan", r.reqs)
	}
	r = catalogSrv(t, map[string]string{"GET /api/v1/admin/connector-installs/i1": `{"id":"i1","catalog":{}}`})
	code, out, errw := cli(t, "server", "connectors", "update", "i1", "-y")
	if code != 0 || !strings.Contains(out+errw, "No update is listed for i1.") || len(r.reqs) != 1 {
		t.Errorf("no listed update = %d %q %q, sent %q", code, out, errw, r.reqs)
	}
	if code, _, _ := cli(t, "server", "connectors", "update"); code == 0 {
		t.Errorf("update with no install = %d, want an error", code)
	}
}

// inspect and installs say an update is on offer and that a listed version has
// another digest.
func TestInstallCatalogNotesCLI(t *testing.T) {
	catalogSrv(t, map[string]string{
		"GET /api/v1/orgs/acme/connector-installs/i1": listedInstall,
		"GET /api/v1/orgs/acme/connector-installs":    `[` + listedInstall + `]`,
	})
	code, out, errw := cli(t, "org", "connectors", "inspect", "i1")
	if code != 0 || !strings.Contains(out+errw, "update available: 1.1.0") || !strings.Contains(out+errw, "another digest") {
		t.Errorf("inspect = %d %s%s", code, out, errw)
	}
	code, out, errw = cli(t, "org", "connectors", "installs")
	if code != 0 || !strings.Contains(out+errw, "update available: 1.1.0") {
		t.Errorf("installs = %d %s%s", code, out, errw)
	}
}
