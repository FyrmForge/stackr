package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

// The install routes: an owner has the org's, an admin the server's, nobody
// the other's; nothing is stored by a plan that fails; an id that is not an
// install of the level is 404 and the body never has to carry a secret.
func TestConnectorInstallRoutes(t *testing.T) {
	w := newWorld(t)
	for _, c := range []struct {
		key, method, path, body string
		want                    int
	}{
		{w.owner, "GET", "/orgs/acme/connector-installs", "", 200},
		{w.owner, "GET", "/orgs/acme/connector-installs/nodes", "", 200},
		{w.admin, "GET", "/admin/connector-installs", "", 200},
		{w.admin, "GET", "/admin/connector-installs/nodes", "", 200},
		{w.owner, "GET", "/admin/connector-installs", "", 403},
		{w.stranger, "GET", "/orgs/acme/connector-installs", "", 404},
		{w.owner, "POST", "/orgs/acme/connector-installs/plan", `{"image":"not an image"}`, 400},
		{w.owner, "POST", "/orgs/acme/connector-installs/plan", `{"image":"x","extra":1}`, 400},
		{w.owner, "POST", "/orgs/acme/connector-installs", `{"image":"ghcr.io/acme/dns:1","digest":"","approved":[]}`, 400},
		{w.admin, "POST", "/admin/connector-installs", `{"image":"ghcr.io/acme/dns:1","digest":"nope","approved":[]}`, 400},
		{w.owner, "GET", "/orgs/acme/connector-installs/x", "", 404},
		{w.admin, "GET", "/admin/connector-installs/x", "", 404},
		{w.owner, "DELETE", "/orgs/acme/connector-installs/x", "", 404},
		{w.owner, "PUT", "/orgs/acme/connector-installs/x/limits", `{"memory_mb":64,"cpu":0.5}`, 404},
		{w.owner, "PUT", "/orgs/acme/connector-installs/x/node", `{"node_id":"n"}`, 404},
	} {
		if code, out := w.do(t, c.key, c.method, c.path, c.body); code != c.want {
			t.Errorf("%s %s = %d %s, want %d", c.method, c.path, code, out, c.want)
		}
	}
	if _, out := w.do(t, w.owner, "GET", "/orgs/acme/connector-installs", ""); strings.TrimSpace(out) != "[]" {
		t.Errorf("an org with no installs lists %q, want []", out)
	}
	_, out := w.do(t, w.owner, "POST", "/orgs/acme/connector-installs/plan", `{"image":"not an image","password":"hunter2"}`)
	if strings.Contains(out, "hunter2") {
		t.Errorf("an error echoes the registry password: %s", out)
	}
}

func TestConnectorLifecycleRoutes(t *testing.T) {
	w := newWorld(t)
	id := w.env.Install(t, servicetest.InstallSpec{Org: &w.acme})
	orgPath := "/orgs/acme/connector-installs/" + id
	adminPath := "/admin/connector-installs/" + id
	code, body := w.do(t, w.owner, "POST", "/orgs/acme/keys", `{"name":"Lifecycle reader","level":"viewer"}`)
	var key struct{ Token string }
	if err := json.Unmarshal([]byte(body), &key); err != nil || code != http.StatusCreated || key.Token == "" {
		t.Fatalf("create viewer key = %d %s, error = %v", code, body, err)
	}

	for _, suffix := range []string{
		"/remove-plan", "/remove", "/lifecycle/retry", "/lifecycle/confirm-step",
		"/lifecycle/resume", "/lifecycle/force-remove",
	} {
		for _, c := range []struct {
			key, path string
			want      int
		}{
			{w.stranger, orgPath, http.StatusNotFound},
			{key.Token, orgPath, http.StatusForbidden},
			{w.owner, adminPath, http.StatusForbidden},
			{w.admin, adminPath, http.StatusNotFound},
			{w.admin, "/orgs/other/connector-installs/" + id, http.StatusNotFound},
		} {
			if code, out := w.do(t, c.key, "POST", c.path+suffix, "{}"); code != c.want {
				t.Errorf("%s%s = %d %s, want %d", c.path, suffix, code, out, c.want)
			}
		}
	}
}

func TestConnectorLifecycleRemovalReview(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	id := w.env.Install(t, servicetest.InstallSpec{Perms: []string{"lifecycle.remove.account_settings"}})
	path := "/admin/connector-installs/" + id
	w.env.SharedConnection(t, id, w.acme)
	install, err := w.env.Store.ConnectorInstalls.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	manifest := strings.Replace(install.Manifest, "contract: 1", "contract: 2", 1)
	i, j := strings.Index(manifest, "network:\n"), strings.Index(manifest, "run:\n")
	install.Manifest = manifest[:i] + manifest[j:] + `
lifecycle:
  active:
    command: [connector, serve]
    permissions: []
  remove:
    permissions: [account_settings]
    warnings: [This removes provider state.]
    steps:
      - id: cleanup
        name: Clean up provider state
        command: [connector, private-command-marker]
`
	if err := w.env.Store.ConnectorInstalls.Update(ctx, install); err != nil {
		t.Fatal(err)
	}
	if code, body := w.do(t, w.admin, "DELETE", path, ""); code != http.StatusConflict {
		t.Fatalf("legacy DELETE = %d %s, want 409", code, body)
	}
	code, body := w.do(t, w.admin, "POST", path+"/remove-plan", "")
	var plan service.ConnectorRemovalPlan
	if err := json.Unmarshal([]byte(body), &plan); err != nil || code != http.StatusOK {
		t.Fatalf("removal plan = %d %s, error = %v", code, body, err)
	}
	if plan.Revision == "" || !strings.Contains(body, "lifecycle.remove.account_settings") ||
		!strings.Contains(body, "will be kept") || !strings.Contains(body, "This removes provider state.") || !strings.Contains(body, "Clean up provider state") {
		t.Errorf("missing removal review details in %s", body)
	}
	for _, private := range []string{install.Token, "private-command-marker"} {
		if private != "" && strings.Contains(body, private) {
			t.Error("removal plan exposes private runtime data")
		}
	}
	for _, c := range []struct {
		input service.ConnectorRemovalIn
		want  int
	}{
		{service.ConnectorRemovalIn{Revision: plan.Revision, Approved: []string{}}, http.StatusBadRequest},
		{service.ConnectorRemovalIn{Revision: "old", Approved: []string{"lifecycle.remove.account_settings"}}, http.StatusConflict},
	} {
		b, err := json.Marshal(c.input)
		if err != nil {
			t.Fatal(err)
		}
		if code, body := w.do(t, w.admin, "POST", path+"/remove", string(b)); code != c.want {
			t.Errorf("unreviewed removal = %d %s, want %d", code, body, c.want)
		}
	}
}

func TestConnectorLifecycleInstallAndRetry(t *testing.T) {
	w := newWorld(t)
	registry := w.env.Connectors(t)
	const installs = "/admin/connector-installs"
	const image = "ghcr.io/acme/lifecycle:1"
	digest := servicetest.Digest("a")
	manifest := strings.Replace(string(servicetest.Manifest("1.0.0")), "contract: 1", "contract: 2", 1)
	i, j := strings.Index(manifest, "network:\n"), strings.Index(manifest, "run:\n")
	registry.Release(image, digest, []byte(manifest[:i]+manifest[j:]+`
lifecycle:
  install:
    permissions: []
    steps:
      - id: prepare
        name: Prepare state
        command: [connector, private-command-marker]
        retry_safe: true
  active:
    command: [connector, serve]
    permissions: [private_listener]
`))
	const login = "private-registry-password"
	code, body := w.do(t, w.admin, "POST", installs+"/plan", `{"image":"`+image+`","password":"`+login+`"}`)
	var plan service.ConnectorPlan
	if err := json.Unmarshal([]byte(body), &plan); err != nil || code != http.StatusOK {
		t.Fatalf("install plan = %d %s, error = %v", code, body, err)
	}
	if plan.Digest != digest || !strings.Contains(body, "Prepare state") {
		t.Fatalf("missing digest or lifecycle review in %s", body)
	}
	if strings.Contains(body, login) || strings.Contains(body, "private-command-marker") {
		t.Error("install plan exposes private runtime data")
	}

	w.env.Docker.Edit(func() { w.env.Docker.ExitCode = 2 })
	code, body = w.do(t, w.admin, "POST", installs, `{"image":"`+image+`","digest":"`+digest+`","approved":[]}`)
	var install service.ConnectorInstallView
	if err := json.Unmarshal([]byte(body), &install); err != nil || code != http.StatusCreated || install.Lifecycle == nil {
		t.Fatalf("install = %d %s, error = %v", code, body, err)
	}
	path := installs + "/" + install.ID
	eventually(t, "failed installation to allow retry", func() bool {
		code, body = w.do(t, w.admin, "GET", path, "")
		return code == http.StatusOK && json.Unmarshal([]byte(body), &install) == nil &&
			install.Lifecycle != nil && install.Lifecycle.CanRetry
	})
	if install.Lifecycle.StepID != "prepare" || install.Lifecycle.JobID == "" {
		t.Fatalf("missing failed step and job from %s", body)
	}
	retryPath := path + "/lifecycle/retry"
	if code, body := w.do(t, w.admin, "POST", retryPath, `{"run_id":"stale","generation":1}`); code != http.StatusConflict {
		t.Errorf("stale retry = %d %s, want 409", code, body)
	}
	input := struct {
		RunID      string `json:"run_id"`
		Generation int64  `json:"generation"`
	}{install.Lifecycle.RunID, install.Lifecycle.Generation}
	retryBody, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	w.env.Docker.Edit(func() { w.env.Docker.ExitCode = 0 })
	if code, body := w.do(t, w.admin, "POST", retryPath, string(retryBody)); code != http.StatusAccepted {
		t.Fatalf("retry = %d %s, want 202", code, body)
	}
	eventually(t, "retried installation to finish", func() bool {
		code, body = w.do(t, w.admin, "GET", path, "")
		install = service.ConnectorInstallView{}
		return code == http.StatusOK && json.Unmarshal([]byte(body), &install) == nil && install.Running &&
			(install.Lifecycle == nil || install.Lifecycle.Status == "done")
	})
}
