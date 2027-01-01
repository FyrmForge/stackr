package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

const testPlan = `{"label":"Example DNS","version":"1.0.0","name":"example-dns","hint":"Manages zones.",` +
	`"jobs":[{"name":"dns","words":"Manages DNS records"}],` +
	`"permissions":[{"name":"addresses.read","words":"Can see the addresses","reason":"To know which need records.","dangerous":false}],` +
	`"hosts":[{"host":"api.example.com","reason":"To call the provider."}],` +
	`"image":"ghcr.io/acme/dns@sha256:aa","digest":"sha256:aa","memory_mb":64,"cpu":0.25,` +
	`"nodes":[{"id":"n1","name":"main","default":true},{"id":"n2","name":"edge"},{"id":"n3","name":"old","why":"It is offline."}],` +
	`"sees_provider_logins":true,"stackr_proxy":true,"change":{"version_from":"0.9","version_to":"1.0.0","permissions_added":[{"name":"nodes.read","reason":"r"}]}}`

// plansrv answers the plan and nodes calls with a plan and records the rest.
func plansrv(t *testing.T) *recorder {
	t.Helper()
	r := &recorder{}
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		mu.Lock()
		r.reqs = append(r.reqs, req.Method+" "+req.URL.RequestURI()+" "+string(b))
		mu.Unlock()
		switch {
		case strings.HasSuffix(req.URL.Path, "/plan") || strings.HasSuffix(req.URL.Path, "/update-plan"):
			_, _ = io.WriteString(w, testPlan)
		case strings.HasSuffix(req.URL.Path, "/nodes"):
			_, _ = io.WriteString(w, `[{"id":"n1","name":"main","default":true},{"id":"n2","name":"edge"}]`)
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/admin/tailscale"):
			_, _ = io.WriteString(w, `{"installed":true,"install_id":"ts1"}`)
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/connector-installs/ts1"):
			_, _ = io.WriteString(w, `{"id":"ts1","contract":2}`)
		case strings.HasSuffix(req.URL.Path, "/ts1/remove-plan"):
			_, _ = io.WriteString(w, `{"revision":"ts-review","accounts":1,"cuts_off_panel":true,"warnings":["Removing this cuts off panel access. Continue?"],"permissions":[{"name":"lifecycle.remove.public_internet"}]}`)
		case req.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			_, _ = io.WriteString(w, `{"id":"i1","label":"Example DNS"}`)
		}
	}))
	t.Cleanup(srv.Close)
	useServer(t, srv.URL)
	return r
}

// install shows the review, asks, then installs the digest it reviewed with
// every permission the plan listed; the registry password goes in the
// request and nowhere in the output.
func TestInstallConnectorCLI(t *testing.T) {
	r := plansrv(t)
	t.Setenv("STACKR_REGISTRY_PASSWORD", "hunter2")
	base := "/api/v1/orgs/acme/connector-installs"
	code, out, errw := cli(t, "org", "connectors", "install", "ghcr.io/acme/dns:1", "--user", "me", "--node", "edge", "--memory", "128", "-y")
	if code != 0 {
		t.Fatalf("install = %d %s", code, errw)
	}
	if len(r.reqs) != 2 || r.reqs[0] != "POST "+base+`/plan {"image":"ghcr.io/acme/dns:1","password":"hunter2","user":"me"}` {
		t.Fatalf("requests = %q", r.reqs)
	}
	if !strings.Contains(r.reqs[1], `"approved":["addresses.read"]`) || !strings.Contains(r.reqs[1], `"digest":"sha256:aa"`) || !strings.Contains(r.reqs[1], `"node_id":"n2"`) || !strings.Contains(r.reqs[1], `"memory_mb":128`) {
		t.Fatalf("install request = %s", r.reqs[1])
	}
	for _, s := range []string{"Example DNS 1.0.0", "Manages DNS records", "asks for addresses.read", "its reason: To know", "wants to reach api.example.com", "does not hold it to those hosts", "provider logins", "stackr's private listener"} {
		if !strings.Contains(errw+out, s) {
			t.Errorf("review lacks %q:\n%s", s, errw+out)
		}
	}
	if strings.Contains(errw+out, "hunter2") {
		t.Error("the registry password is in the output")
	}
	r.reqs = nil
	if code, _, errw := cli(t, "org", "connectors", "install", "ghcr.io/acme/dns:1"); code == 0 || !strings.Contains(errw, "--yes") || len(r.reqs) != 1 {
		t.Errorf("without --yes = %d %q, %q", code, errw, r.reqs)
	}
	r.reqs = nil
	if code, _, _ := cli(t, "org", "connectors", "install", "ghcr.io/acme/dns:1", "--node", "old", "-y"); code == 0 {
		t.Error("a node that cannot run it was accepted")
	}
	if code, _, _ := cli(t, "org", "connectors", "install", "ghcr.io/acme/dns:1", "--node", "nowhere", "-y"); code != 2 {
		t.Errorf("an unknown node = %d, want a usage error", code)
	}
}

// The other verbs send what the API reads, at both levels.
func TestInstallConnectorVerbsCLI(t *testing.T) {
	r := plansrv(t)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"org", "connectors", "installs"}, "GET /api/v1/orgs/acme/connector-installs "},
		{[]string{"server", "connectors", "installs"}, "GET /api/v1/admin/connector-installs "},
		{[]string{"server", "connectors", "inspect", "i1"}, "GET /api/v1/admin/connector-installs/i1 "},
		{[]string{"org", "connectors", "limits", "i1", "--memory", "128", "--cpu", "0.5"}, `PUT /api/v1/orgs/acme/connector-installs/i1/limits {"cpu":0.5,"memory_mb":128}`},
		{[]string{"server", "connectors", "move", "i1", "edge"}, `PUT /api/v1/admin/connector-installs/i1/node {"node_id":"n2"}`},
		{[]string{"org", "connectors", "uninstall", "i1", "-y"}, "DELETE /api/v1/orgs/acme/connector-installs/i1 "},
	} {
		r.reqs = nil
		if code, _, errw := cli(t, tc.args...); code != 0 {
			t.Errorf("%v = %d %s", tc.args, code, errw)
			continue
		}
		if len(r.reqs) == 0 || r.reqs[len(r.reqs)-1] != tc.want {
			t.Errorf("%v sent %q, want last %q", tc.args, r.reqs, tc.want)
		}
	}
	r.reqs = nil
	code, out, errw := cli(t, "server", "connectors", "uninstall", "ts1", "-y", "--approve-public-internet", "remove")
	if code != 0 || !strings.Contains(out+errw, "cuts off panel access") || len(r.reqs) != 3 ||
		r.reqs[2] != `POST /api/v1/admin/connector-installs/ts1/remove {"approved":["lifecycle.remove.public_internet"],"revision":"ts-review"}` {
		t.Errorf("tailscale lifecycle uninstall = %d %q %s", code, r.reqs, errw)
	}
	r.reqs = nil
	if code, _, errw := cli(t, "server", "connectors", "uninstall", "i1", "-y"); code != 0 || r.reqs[len(r.reqs)-1] != "DELETE /api/v1/admin/connector-installs/i1 " {
		t.Errorf("plain server uninstall = %d %q %s", code, r.reqs, errw)
	}
	if code, _, errw := cli(t, "server", "connectors", "uninstall", "i1"); code == 0 || !strings.Contains(errw, "--yes") {
		t.Errorf("uninstall without --yes = %d %q", code, errw)
	}
	if code, _, _ := cli(t, "server", "connectors", "limits", "i1", "--memory", "128"); code != 2 {
		t.Errorf("limits without --cpu = %d, want a usage error", code)
	}
	r.reqs = nil
	code, out, errw = cli(t, "server", "connectors", "update", "i1", "ghcr.io/acme/dns:2", "-y")
	if code != 0 || len(r.reqs) != 2 || !strings.HasSuffix(strings.Fields(r.reqs[0])[1], "/i1/update-plan") ||
		!strings.Contains(r.reqs[1], `"approved":["addresses.read"]`) || !strings.Contains(out+errw, "now asks for nodes.read") {
		t.Errorf("update = %d %q %s", code, r.reqs, errw)
	}
}

// The literal "tailscale" goes to the server as it is: the server picks the image.
func TestInstallTailscaleAliasCLI(t *testing.T) {
	r := plansrv(t)
	if code, _, errw := cli(t, "server", "connectors", "install", "tailscale", "-y"); code != 0 {
		t.Fatalf("install = %d %s", code, errw)
	}
	if len(r.reqs) != 2 || !strings.HasPrefix(r.reqs[0], `POST /api/v1/admin/connector-installs/plan {"image":"tailscale"`) ||
		!strings.Contains(r.reqs[1], `"image":"tailscale"`) {
		t.Fatalf("requests = %q", r.reqs)
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"server", "connectors", "tailscale"}, "GET /api/v1/admin/tailscale "},
		{[]string{"server", "connectors", "tailscale-applied", "abc"}, `POST /api/v1/admin/tailscale/headscale-applied {"hash":"abc"}`},
	} {
		r.reqs = nil
		if code, _, errw := cli(t, tc.args...); code != 0 {
			t.Errorf("%v = %d %s", tc.args, code, errw)
			continue
		}
		if len(r.reqs) == 0 || r.reqs[len(r.reqs)-1] != tc.want {
			t.Errorf("%v sent %q, want %q", tc.args, r.reqs, tc.want)
		}
	}
}

// The install sends the reference as typed as its source, so the next update
// form shows the tag the person picked; the image installed stays the reviewed one.
func TestInstallConnectorKeepsTypedSourceCLI(t *testing.T) {
	r := plansrv(t)
	if code, _, errw := cli(t, "org", "connectors", "install", "ghcr.io/acme/dns:1", "-y"); code != 0 {
		t.Fatalf("install = %d %s", code, errw)
	}
	if len(r.reqs) != 2 || !strings.Contains(r.reqs[1], `"image":"ghcr.io/acme/dns@sha256:aa"`) || !strings.Contains(r.reqs[1], `"source":"ghcr.io/acme/dns:1"`) {
		t.Fatalf("install request = %q", r.reqs)
	}
}
