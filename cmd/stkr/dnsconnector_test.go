package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// The DNS connector verbs send what the API reads, at both levels; take
// over needs the domain typed, and -y does not stand in for it.
func TestDNSConnectorVerbs(t *testing.T) {
	r := &recorder{}
	r.serve(t)
	const s = "/api/v1/admin/dns-connectors"
	const o = "/api/v1/orgs/acme/dns-connectors"
	const b = "/api/v1/orgs/beta/dns-connectors"
	for _, tc := range []struct{ args, want string }{
		{"server connectors ls --dns", "GET " + s + " "},
		{"server connectors domains c1", "GET " + s + "/c1/domains "},
		{"server connectors manage c1 acme.dev -y", "PUT " + s + `/c1/domains/acme.dev {"adopt":[],"org_ids":[]}`},
		{"server connectors manage c1 acme.dev --adopt=false --org o1 --org o2", "PUT " + s + `/c1/domains/acme.dev {"org_ids":["o1","o2"]}`},
		{"server connectors unmanage c1 acme.dev", "DELETE " + s + "/c1/domains/acme.dev "},
		{"server connectors takeover c1 acme.dev --confirm acme.dev", "POST " + s + `/c1/domains/acme.dev/takeover {"confirm":"acme.dev"}`},
		{"org connectors ls --dns", "GET " + o + " "},
		{"org connectors domains c1 --org beta", "GET " + b + "/c1/domains "},
		{"org connectors manage c1 acme.dev", "PUT " + o + `/c1/domains/acme.dev {"adopt":[],"org_ids":[]}`},
		{"org connectors unmanage c1 acme.dev", "DELETE " + o + "/c1/domains/acme.dev "},
		{"org connectors takeover c1 acme.dev --confirm acme.dev", "POST " + o + `/c1/domains/acme.dev/takeover {"confirm":"acme.dev"}`},
		{"org connectors rm c1 --dns -y", "DELETE " + o + "/c1 "},
	} {
		r.reqs = nil
		var out, errw bytes.Buffer
		code := run(context.Background(), strings.Fields(tc.args), strings.NewReader("s3cret\n"), &out, &errw, false)
		if code != 0 {
			t.Errorf("%s = %d %s", tc.args, code, errw.String())
			continue
		}
		if len(r.reqs) == 0 || r.reqs[len(r.reqs)-1] != tc.want {
			t.Errorf("%s sent %q, want last %q", tc.args, r.reqs, tc.want)
		}
	}
	for _, args := range []string{
		"server connectors takeover c1 acme.dev -y",
		"org connectors takeover c1 acme.dev -y",
		"server connectors manage c1 acme.dev",
	} {
		r.reqs = nil
		code, _, _ := cli(t, strings.Fields(args)...)
		if code == 0 || slicesHasWrite(r.reqs) {
			t.Errorf("%s = %d, sent %q; want a refusal and no write", args, code, r.reqs)
		}
	}
}

// `org connectors plan` goes to the admin route for a connector the org does
// not own, or with --server, and stays on the org route for its own.
func TestOrgConnectorPlanServerOwned(t *testing.T) {
	var mu sync.Mutex
	var reqs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		reqs = append(reqs, req.Method+" "+req.URL.Path)
		mu.Unlock()
		if req.URL.Path == "/api/v1/orgs/acme/dns-connectors" {
			_, _ = io.WriteString(w, `[{"id":"own"}]`)
			return
		}
		_, _ = io.WriteString(w, `{"writes":[],"adopt":[]}`)
	}))
	t.Cleanup(srv.Close)
	useServer(t, srv.URL)
	for _, tc := range []struct{ args, want string }{
		{"org connectors plan shared acme.dev", "GET /api/v1/admin/dns-connectors/shared/domains/acme.dev/plan"},
		{"org connectors plan own acme.dev", "GET /api/v1/orgs/acme/dns-connectors/own/domains/acme.dev/plan"},
		{"org connectors plan own acme.dev --server", "GET /api/v1/admin/dns-connectors/own/domains/acme.dev/plan"},
	} {
		reqs = nil
		if code, _, errw := cli(t, strings.Fields(tc.args)...); code != 0 {
			t.Fatalf("%s = %d %s", tc.args, code, errw)
		}
		if reqs[len(reqs)-1] != tc.want {
			t.Errorf("%s sent %q, want last %q", tc.args, reqs, tc.want)
		}
	}
}

// slicesHasWrite says whether any request in reqs is not a GET.
func slicesHasWrite(reqs []string) bool {
	for _, r := range reqs {
		if !strings.HasPrefix(r, "GET ") {
			return true
		}
	}
	return false
}

// --under reaches plan and manage; the plan lists what it leaves alone and
// a scoped domain reads "managed under".
func TestDNSUnder(t *testing.T) {
	r := fake(t, map[string]string{
		"/plan":       `{"scope":"stackr.acme.dev","writes":[],"adopt":[{"name":"stackr.acme.dev","type":"A","value":"192.0.2.9","host":"stackr","serves":true},{"name":"old.stackr.acme.dev","type":"A","value":"192.0.2.9","host":"old.stackr","serves":false}],"left_alone":[{"host":"www.acme.dev","type":"A","value":"192.0.2.1"}]}`,
		"/acme.dev":   `{"name":"acme.dev","state":"managed","scope":"stackr.acme.dev","share_all":true,"org_ids":[]}`,
		"/c1/domains": `[{"name":"acme.dev","state":"managed","scope":"stackr.acme.dev"},{"name":"b.dev","state":"managed"}]`,
	})
	code, out, errw := cli(t, "server", "connectors", "plan", "c1", "acme.dev", "--under", "stackr")
	if code != 0 || !strings.Contains(out, "1 record outside stackr.acme.dev left alone") || !strings.Contains(out, "www.acme.dev") {
		t.Fatalf("plan = %d %q %q", code, out, errw)
	}
	if got := r.reqs[len(r.reqs)-1]; got != "GET /api/v1/admin/dns-connectors/c1/domains/acme.dev/plan?under=stackr " {
		t.Errorf("plan sent %q", got)
	}
	if code, out, errw = cli(t, "-y", "server", "connectors", "manage", "c1", "acme.dev", "--under", "stackr"); code != 0 || !strings.Contains(out, "managed under stackr.acme.dev") {
		t.Fatalf("manage = %d %q %q", code, out, errw)
	}
	if w := writes(r); w[len(w)-1] != `PUT /api/v1/admin/dns-connectors/c1/domains/acme.dev {"adopt":[{"name":"stackr.acme.dev","type":"A","value":"192.0.2.9"}],"org_ids":[],"under":"stackr"}` {
		t.Errorf("manage sent %q", w)
	}
	if code, out, _ = cli(t, "server", "connectors", "domains", "c1"); code != 0 || !strings.Contains(out, "managed under stackr.acme.dev") || strings.Contains(out, "under (none)") {
		t.Errorf("domains = %d %q", code, out)
	}
	if code, out, _ = cli(t, "--json", "server", "connectors", "domains", "c1"); code != 0 || !strings.Contains(out, `"scope": "stackr.acme.dev"`) {
		t.Errorf("domains --json = %d %q", code, out)
	}
}

// rescope shows the plan, records handed back first, asks, then posts the
// new scope with the adopted records a tile serves and the plan's from.
func TestDNSRescope(t *testing.T) {
	r := fake(t, map[string]string{
		"/rescope": `{"from":"","scope":"test.acme.dev","hand_back":[{"host":"shop.acme.dev","type":"A","value":"192.0.2.9"}],"writes":[],"adopt":[{"name":"app.test","type":"A","value":"192.0.2.9","host":"app.test.acme.dev","serves":true}],"resource":"test.acme.dev"}`,
	})
	code, out, _ := cli(t, "server", "connectors", "rescope", "c1", "acme.dev", "--under", "test")
	if code == 0 || slicesHasWrite(r.reqs) {
		t.Fatalf("rescope without -y = %d, sent %v", code, r.reqs)
	}
	if !strings.Contains(out, "These become yours") || !strings.Contains(out, "shop.acme.dev") || !strings.Contains(out, "go under test.acme.dev") {
		t.Errorf("plan = %q", out)
	}
	if got := r.reqs[0]; got != "GET /api/v1/admin/dns-connectors/c1/domains/acme.dev/rescope?under=test " {
		t.Errorf("plan sent %q", got)
	}
	if code, _, errw := cli(t, "-y", "server", "connectors", "rescope", "c1", "acme.dev", "--under", "test"); code != 0 {
		t.Fatalf("rescope -y = %d %q", code, errw)
	}
	if w := writes(r); len(w) != 1 || w[0] != `POST /api/v1/admin/dns-connectors/c1/domains/acme.dev/rescope {"adopt":[{"name":"app.test","type":"A","value":"192.0.2.9"}],"from":"","under":"test"}` {
		t.Errorf("rescope sent %q", w)
	}
	// --json prints the plan too, before the answer
	if code, out, errw := cli(t, "--json", "-y", "server", "connectors", "rescope", "c1", "acme.dev", "--under", "test"); code != 0 || !strings.Contains(out, `"hand_back"`) {
		t.Errorf("rescope --json -y = %d %q %q", code, out, errw)
	}
}

// A list of plain names prints one per line, not an empty table.
func TestShowPlainList(t *testing.T) {
	fake(t, map[string]string{"/managed-domains": `["acme.dev","test.b.dev"]`})
	code, out, errw := cli(t, "tile", "domain", "managed", "web", "--stack", "shop", "--env", "dev")
	if code != 0 || out != "acme.dev\ntest.b.dev\n" {
		t.Errorf("managed = %d %q %q", code, out, errw)
	}
}

// `server|org domains [domain]` read the Domains page's routes.
func TestManagedDomainsVerbs(t *testing.T) {
	r := &recorder{}
	r.serve(t)
	for _, tc := range []struct{ args, want string }{
		{"server domains", "GET /api/v1/admin/managed-domains "},
		{"server domains acme.dev", "GET /api/v1/admin/managed-domains/acme.dev "},
		{"org domains", "GET /api/v1/orgs/acme/managed-domains "},
		{"org domains acme.dev --org beta", "GET /api/v1/orgs/beta/managed-domains/acme.dev "},
	} {
		r.reqs = nil
		var out, errw bytes.Buffer
		code := run(context.Background(), strings.Fields(tc.args), strings.NewReader(""), &out, &errw, false)
		if code != 0 {
			t.Errorf("%s = %d %s", tc.args, code, errw.String())
			continue
		}
		if len(r.reqs) == 0 || r.reqs[len(r.reqs)-1] != tc.want {
			t.Errorf("%s sent %q, want last %q", tc.args, r.reqs, tc.want)
		}
	}
}

// unmanage prints nothing on a 204 and the note on a 200 with one.
func TestUnmanagePrintsTheNoteOnlyWhenThereIsOne(t *testing.T) {
	note := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !note {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"note":"Records at the provider were left as they are."}`)
	}))
	t.Cleanup(srv.Close)
	useServer(t, srv.URL)
	for _, withNote := range []bool{false, true} {
		note = withNote
		code, out, errw := cli(t, "org", "connectors", "unmanage", "c1", "acme.dev")
		if code != 0 || strings.Contains(out, "left as they are") != withNote || (!withNote && out != "") {
			t.Errorf("note %v: code %d out %q err %q", withNote, code, out, errw)
		}
	}
}

func TestDNSParkingPlan(t *testing.T) {
	fake(t, map[string]string{"/plan": `{"writes":[],"adopt":[],"conflicts":[{"host":"acme.dev","type":"URL","value":"http://www.acme.dev/","serves":false}]}`})
	code, out, errw := cli(t, "server", "connectors", "plan", "c1", "acme.dev")
	if code != 0 || strings.Contains(out, "(none)") || !strings.Contains(out, "DNS conflicts") || !strings.Contains(out, "http://www.acme.dev/") {
		t.Fatalf("%d %q %q", code, out, errw)
	}
}
