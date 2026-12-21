package api_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/FyrmForge/hamr/pkg/server"

	"github.com/FyrmForge/stackr/internal/api"
	"github.com/FyrmForge/stackr/internal/api/handler/v1"
	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/authz"
	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

// world: acme with shop/dev/api, an owner, a stranger from another org, an
// admin, each with a key.
type world struct {
	env                    *servicetest.Env
	h                      http.Handler
	acme, other            string
	tile                   servicetest.Tile
	owner, stranger, admin string
}

func newWorld(t *testing.T, opts ...service.Option) *world {
	t.Helper()
	env := servicetest.NewWith(t, opts)
	srv, err := server.New(server.WithDevMode(true), server.WithGzipConfig(api.Gzip))
	if err != nil {
		t.Fatal(err)
	}
	api.RegisterRoutes(srv, &api.Deps{Orch: env.Orch, Access: middleware.NewAccess(env.Orch), CSRFCookie: "csrf"})
	w := &world{env: env, h: srv.Echo(), acme: env.Org(t, "acme")}
	other := env.Org(t, "other")
	w.other = other
	o, s := env.User(t, "owner@x", false), env.User(t, "stranger@x", false)
	env.Member(t, w.acme, o, "owner")
	env.Member(t, other, s, "owner")
	w.owner, w.stranger = env.APIKey(t, o, w.acme), env.APIKey(t, s, other)
	w.admin = env.APIKey(t, env.User(t, "admin@x", true), "")
	w.tile = env.Tile(t, w.acme)
	return w
}

func (w *world) do(t *testing.T, key, method, path, body string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(method, "/api/v1"+path, strings.NewReader(body))
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	rec := httptest.NewRecorder()
	w.h.ServeHTTP(rec, req)
	b, _ := io.ReadAll(rec.Body)
	return rec.Code, string(b)
}

// fill puts the seeded slugs in a route path; ids the world lacks get "x".
func fill(path string) string {
	r := strings.NewReplacer(":org", "acme", ":stack", "shop", ":env", "dev", ":tile", "api")
	parts := strings.Split(r.Replace(path), "/")
	for i, p := range parts {
		if strings.HasPrefix(p, ":") {
			parts[i] = "x"
		}
	}
	return strings.Join(parts, "/")
}

// The table itself: unique ops, known verbs, every param checked.
func TestRouteTable(t *testing.T) {
	ops := map[string]bool{}
	for _, r := range api.Routes(&v1.H{}) {
		if ops[r.Op] {
			t.Errorf("op %s twice", r.Op)
		}
		ops[r.Op] = true
		if r.Verb != api.Self && r.Verb != api.Public && !authz.KnownVerb(r.Verb) {
			t.Errorf("%s %s: unknown verb %q", r.Method, r.Path, r.Verb)
		}
		for _, seg := range strings.Split(r.Path, "/") {
			if name, ok := strings.CutPrefix(seg, ":"); ok && !middleware.KnownParam(name) {
				t.Errorf("%s %s: param %s has no org check", r.Method, r.Path, name)
			}
		}
	}
}

// Every route, three callers: anonymous is 401, a stranger to acme is 404
// (403 on an admin verb), an owner below an admin verb is 403.
func TestEveryRouteGated(t *testing.T) {
	w := newWorld(t)
	dom := w.env.Domain(t, w.tile.ID, "gated.example.com") // a real child id: a missing one is 404 before the gate
	for _, r := range api.Routes(&v1.H{}) {
		if r.Verb == api.Public {
			continue
		}
		path := strings.Replace(fill(r.Path), "/domains/x", "/domains/"+dom, 1)
		if got, _ := w.do(t, "", r.Method, path, "{}"); got != 401 {
			t.Errorf("anonymous %s %s = %d, want 401", r.Method, path, got)
		}
		if r.Verb == api.Self {
			continue
		}
		admin := authz.LevelOf(r.Verb) == authz.LevelAdmin
		if strings.HasPrefix(r.Path, "/orgs/:org") {
			want := 404
			if admin {
				want = 403
			}
			if got, _ := w.do(t, w.stranger, r.Method, path, "{}"); got != want {
				t.Errorf("stranger %s %s = %d, want %d", r.Method, path, got, want)
			}
		}
		if admin {
			if got, _ := w.do(t, w.owner, r.Method, path, "{}"); got != 403 {
				t.Errorf("owner %s %s = %d, want 403", r.Method, path, got)
			}
		}
	}
}

// Every read an owner can make: no seeded secret comes back, nothing 500s,
// and an empty list is [] not null.
func TestReadsLeakNoSecret(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	orch := w.env.Orch
	if _, err := orch.CreateCredential(ctx, w.acme, service.CredentialSpec{
		Name:     "hub",
		URL:      "r.io",
		Username: "u",
		Password: "LEAK-cred",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := orch.CreateBackupDest(ctx, &w.acme, service.BackupDestSpec{
		Name:      "s3",
		Endpoint:  "https://s3.example.com",
		Bucket:    "b",
		AccessKey: "LEAK-ak",
		SecretKey: "LEAK-sk",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := orch.SetParams(ctx, service.ParamScope{Kind: "org", ID: w.acme}, []service.ParamEntry{
		{
			Collection: "app",
			Name:       "token",
			Kind:       "secret",
			Value:      "LEAK-param",
		},
	}); err != nil {
		t.Fatal(err)
	}
	if code, body := w.do(t, w.owner, "POST", "/orgs/acme/stacks/shop/envs/dev/tiles/api/domains",
		`{"host":"a.example.com","proxy":{"basic_auth":{"user":"u","password":"LEAK-basic"}}}`); code != 201 ||
		strings.Contains(body, "LEAK") {
		t.Fatalf("attach = %d %s", code, body)
	}
	if code, body := w.do(t, w.owner, "POST", "/orgs/acme/keys", `{"name":"ci"}`); code != 201 ||
		!strings.Contains(body, `"token"`) {
		t.Fatalf("mint = %d %s", code, body)
	}
	for _, r := range api.Routes(&v1.H{}) {
		// env.events never ends on its own (TestEnvEvents reads it);
		// registry.list asks the registry, which this world has not
		if r.Method != http.MethodGet || r.Verb == "variable.write" || r.Op == "env.events" || r.Op == "registry.list" {
			continue
		}
		path := fill(r.Path)
		code, body := w.do(t, w.owner, r.Method, path, "")
		if code >= 500 || strings.Contains(body, "LEAK") || strings.Contains(body, "token_hash") ||
			strings.HasPrefix(body, "null") {
			t.Errorf("GET %s = %d %s", path, code, body)
		}
	}
	// The stronger verb reads the secret (B37).
	if _, body := w.do(t, w.owner, "GET", "/orgs/acme/params/secrets", ""); !strings.Contains(body, "LEAK-param") {
		t.Errorf("secrets route lacks the secret: %s", body)
	}
	if _, body := w.do(t, w.owner, "GET", "/orgs/acme/volumes", ""); body != "[]\n" {
		t.Errorf("empty list = %q, want []", body)
	}
}

// B1, B21, B22: a patch sets only what it sends; identity is not editable.
func TestTilePatch(t *testing.T) {
	w := newWorld(t)
	const path = "/orgs/acme/stacks/shop/envs/dev/tiles/api"
	if code, body := w.do(t, w.owner, "PATCH", path, `{"health_http_path":"/up"}`); code != 200 {
		t.Fatalf("patch = %d %s", code, body)
	}
	_, body := w.do(t, w.owner, "GET", path, "")
	var got service.TileView
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	if got.HealthHTTPPath != "/up" || got.ImageRef != "nginx:1" || got.ContainerPort != 80 {
		t.Errorf("after patch: %+v", got)
	}
	if code, body := w.do(t, w.owner, "PATCH", path, `{"health_http_status":2,"health_http_interval_s":30,"health_http_timeout_s":3,"health_http_retries":4,`+
		`"health_exec_cmd":"true","health_exec_interval_s":10,"health_exec_timeout_s":2,"health_exec_retries":5,"health_exec_start_period_s":7}`); code != 200 {
		t.Fatalf("health patch = %d %s", code, body)
	}
	_, body = w.do(t, w.owner, "GET", path, "")
	got = service.TileView{}
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	if got.HealthHTTPStatus != 2 || got.HealthHTTPIntervalS != 30 || got.HealthHTTPTimeoutS != 3 || got.HealthHTTPRetries != 4 ||
		got.HealthExecCmd != "true" || got.HealthExecIntervalS != 10 || got.HealthExecTimeoutS != 2 || got.HealthExecRetries != 5 ||
		got.HealthExecStartPeriodS != 7 || got.HealthHTTPPath != "/up" {
		t.Errorf("after health patch: %+v", got)
	}
	// the line-based columns go in structured or as the stored string, and
	// always come out structured
	if code, body := w.do(t, w.owner, "POST", "/orgs/acme/stacks/shop/envs/dev/tiles", `{"name":"db","kind":"image","image_ref":"postgres:16"}`); code != 201 {
		t.Fatalf("create db = %d %s", code, body)
	}
	for _, in := range []string{
		`{"published_ports":[{"host":8080,"container":80,"protocol":"tcp"}],"depends_on":[{"tile":"db","condition":"healthy"}],"env_json":{"A":"1"}}`,
		`{"published_ports":"8080:80","depends_on":"db:healthy","env_json":"{\"A\":\"1\"}"}`,
	} {
		if code, body := w.do(t, w.owner, "PATCH", path, in); code != 200 {
			t.Fatalf("patch %s = %d %s", in, code, body)
		}
		_, body = w.do(t, w.owner, "GET", path, "")
		got = service.TileView{}
		if err := json.Unmarshal([]byte(body), &got); err != nil {
			t.Fatal(err)
		}
		if len(got.PublishedPorts) != 1 || got.PublishedPorts[0].Host != 8080 || got.PublishedPorts[0].Container != 80 ||
			len(got.DependsOn) != 1 || got.DependsOn[0].Condition != "healthy" || got.EnvJSON["A"] != "1" {
			t.Errorf("after %s: %s", in, body)
		}
	}
	// port sources go in as the stored lines and come out as written; one
	// that does not parse is a 400
	if code, body := w.do(t, w.owner, "PATCH", path, `{"published_allow":"203.0.113.0/24\n198.51.100.7"}`); code != 200 || !strings.Contains(body, `"published_allow":"203.0.113.0/24\n198.51.100.7"`) {
		t.Errorf("published_allow patch = %d %s", code, body)
	}
	if code, body := w.do(t, w.owner, "PATCH", path, `{"published_allow":"office"}`); code != 400 || !strings.Contains(body, "published_allow") {
		t.Errorf("bad published_allow = %d %s", code, body)
	}
	// clearing a list to nothing is refused; anyone is the way to open it
	if code, body := w.do(t, w.owner, "PATCH", path, `{"published_allow":""}`); code != 400 || !strings.Contains(body, "published_allow") || !strings.Contains(body, "anyone") {
		t.Errorf("empty published_allow = %d %s", code, body)
	}
	if code, body := w.do(t, w.owner, "PATCH", path, `{"published_allow":"anyone"}`); code != 200 || !strings.Contains(body, `"published_allow":"anyone"`) {
		t.Errorf("anyone published_allow = %d %s", code, body)
	}
	var e middleware.APIError
	code, body := w.do(t, w.owner, "PATCH", path, `{"kind":"git"}`)
	if err := json.Unmarshal([]byte(body), &e); err != nil || code != 400 || e.Status != 400 || e.Error == "" {
		t.Errorf("kind patch = %d %s, want a 400 APIError", code, body)
	}
	if code, body := w.do(t, w.owner, "PATCH", path, `{"name":"api2"}`); code != 200 || !strings.Contains(body, `"slug":"api2"`) {
		t.Errorf("rename by patch = %d %s", code, body)
	}
}

// Container work answers 202 with the job, and the job polls under its org.
func TestDeployIsAccepted(t *testing.T) {
	w := newWorld(t)
	code, body := w.do(t, w.owner, "POST", "/orgs/acme/stacks/shop/envs/dev/tiles/api/deploy", "")
	var j service.Job
	if err := json.Unmarshal([]byte(body), &j); err != nil || code != 202 || j.ID == "" {
		t.Fatalf("deploy = %d %s", code, body)
	}
	if code, body := w.do(t, w.owner, "GET", "/orgs/acme/jobs/"+j.ID+"/log?offset=0", ""); code != 200 ||
		!strings.Contains(body, `"next"`) {
		t.Errorf("poll = %d %s", code, body)
	}
	if code, _ := w.do(t, w.owner, "GET", "/orgs/acme/jobs/"+j.ID+"/log?offset=abc", ""); code != 400 {
		t.Errorf("offset typo = %d, want 400 (B24)", code)
	}
	// the job lists at org, stack and env level hold it
	for _, p := range []string{"/orgs/acme", "/orgs/acme/stacks/shop", "/orgs/acme/stacks/shop/envs/dev"} {
		if code, body := w.do(t, w.owner, "GET", p+"/jobs", ""); code != 200 || !strings.Contains(body, j.ID) {
			t.Errorf("%s/jobs = %d %s, want job %s", p, code, body, j.ID)
		}
	}
}

// The env's events stream opens with a traffic event (no sample yet: an
// empty list, never null) and runs until the client leaves.
func TestEnvEvents(t *testing.T) {
	stream.PollEvery = 10 * time.Millisecond
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		if code, body := w.do(t, w.owner, "GET", "/orgs/acme/stacks/shop/envs/dev/traffic", ""); code != 200 ||
			body != "[]\n" {
			t.Fatalf("traffic = %d %q", code, body)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		req := httptest.NewRequest("GET", "/api/v1/orgs/acme/stacks/shop/envs/dev/events", nil).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer "+w.owner)
		rec := httptest.NewRecorder()
		done := make(chan struct{})
		go func() {
			defer close(done)
			w.h.ServeHTTP(rec, req)
		}()
		synctest.Wait() // the stream has sent its first events and sleeps
		time.Sleep(50 * time.Millisecond)
		select {
		case <-done:
			t.Error("the stream ended by itself, it should run until the client leaves")
		default:
		}
		cancel()
		<-done
		if rec.Code != 200 || !strings.HasPrefix(rec.Body.String(), "event: traffic\ndata: []\n\n") {
			t.Errorf("events = %d %q", rec.Code, rec.Body.String())
		}
	})
}

// A job's events read end to end: updates as its log grows, then one end
// event with the finished job.
func TestJobEvents(t *testing.T) {
	stream.PollEvery = 10 * time.Millisecond
	w := newWorld(t)
	_, body := w.do(t, w.owner, "POST", "/orgs/acme/stacks/shop/envs/dev/tiles/api/deploy", "")
	var j service.Job
	if err := json.Unmarshal([]byte(body), &j); err != nil {
		t.Fatal(err)
	}
	code, body := w.do(t, w.owner, "GET", "/orgs/acme/jobs/"+j.ID+"/events", "")
	if code != 200 {
		t.Fatalf("events = %d %s", code, body)
	}
	i := strings.Index(body, "event: end\ndata: ")
	if i < 0 {
		t.Fatalf("no end event in %q", body)
	}
	var end v1.JobLogOut
	if err := json.Unmarshal([]byte(strings.TrimSpace(body[i+len("event: end\ndata: "):])), &end); err != nil {
		t.Fatal(err)
	}
	if end.Job.ID != j.ID || !end.End || end.Job.FinishedAt == nil {
		t.Errorf("end event = %+v", end)
	}
	if !strings.Contains(body, "event: update") {
		t.Errorf("no update before the end: %q", body)
	}
}

// CLI login: the approving account gets a code, the CLI swaps it once for
// the account's key, bound to no org; an org's key may not ask (B36), and a
// used code is refused.
func TestCLILogin(t *testing.T) {
	w := newWorld(t)
	if code, _ := w.do(t, w.owner, "POST", "/me/cli-codes", `{"name":"laptop"}`); code != 403 {
		t.Errorf("org key asking for a CLI code = %d, want 403", code)
	}
	u := w.env.User(t, "cli@x", false)
	w.env.Member(t, w.acme, u, "member")
	code, body := w.do(t, w.env.APIKey(t, u, ""), "POST", "/me/cli-codes", `{"name":"laptop"}`)
	var c v1.CodeIn
	if err := json.Unmarshal([]byte(body), &c); err != nil || code != 201 || c.Code == "" {
		t.Fatalf("code = %d %s", code, body)
	}
	code, body = w.do(t, "", "POST", "/auth/exchange", `{"code":"`+c.Code+`"}`)
	var k v1.KeyOut
	if err := json.Unmarshal([]byte(body), &k); err != nil || code != 201 || k.Token == "" {
		t.Fatalf("exchange = %d %s", code, body)
	}
	if k.Key.OrgID != nil {
		t.Errorf("key org = %v, want none", *k.Key.OrgID)
	}
	for path, want := range map[string]int{"/me": 200, "/orgs/acme": 200, "/orgs/other": 404, "/admin/users": 403} {
		if code, _ := w.do(t, k.Token, "GET", path, ""); code != want {
			t.Errorf("new key on %s = %d, want %d", path, code, want)
		}
	}
	if code, body := w.do(t, k.Token, "GET", "/admin/users", ""); !strings.Contains(body, "stackr admin account") {
		t.Errorf("admin refusal = %d %s, want it to say why", code, body)
	}
	if code, body := w.do(t, "", "POST", "/auth/exchange", `{"code":"`+c.Code+`"}`); code != 400 {
		t.Errorf("used code = %d %s, want 400", code, body)
	}
}

// A domain read never carries its basic-auth password, and writing the read
// back keeps the stored one.
func TestDomainPasswordRoundTrip(t *testing.T) {
	w := newWorld(t)
	const tile = "/orgs/acme/stacks/shop/envs/dev/tiles/api"
	code, body := w.do(t, w.owner, "POST", tile+"/domains",
		`{"host":"a.example.com","proxy":{"basic_auth":{"user":"u","password":"s3cret"}}}`)
	var d service.Domain
	if err := json.Unmarshal([]byte(body), &d); err != nil || code != 201 || strings.Contains(body, "s3cret") {
		t.Fatalf("attach = %d %s", code, body)
	}
	if code, body := w.do(t, w.owner, "PUT", tile+"/domains/"+d.ID,
		`{"host":"a.example.com","proxy":`+d.ProxyJSON+`}`); code != 200 || strings.Contains(body, "s3cret") {
		t.Fatalf("update = %d %s", code, body)
	}
	stored, err := w.env.Store.Domains.Get(context.Background(), d.ID)
	if err != nil || !strings.Contains(stored.ProxyJSON, `"password":"s3cret"`) {
		t.Errorf("stored after round trip = %s %v", stored.ProxyJSON, err)
	}
}

// A stack cannot point its config repo at another org's connector.
func TestConfigRepoConnectorIsOrgs(t *testing.T) {
	w := newWorld(t)
	theirs, ours := w.env.Connector(t, w.other, "x"), w.env.Connector(t, w.acme, "x")
	const path = "/orgs/acme/stacks/shop/config-repo"
	body := `{"connector_id":"%s","repo":"https://github.com/acme/cfg.git","branch":"main","path":"stackr.yml"}`
	if code, b := w.do(t, w.owner, "PUT", path, strings.Replace(body, "%s", theirs, 1)); code != 404 {
		t.Errorf("other org's connector = %d %s, want 404", code, b)
	}
	if code, b := w.do(t, w.owner, "PUT", path, strings.Replace(body, "%s", ours, 1)); code != 200 {
		t.Errorf("own connector = %d %s", code, b)
	}
}

func TestUpgradeWorkersConflictLocationIdentifiesTheExistingRollout(t *testing.T) {
	w := newWorld(t)
	id := w.env.JobWith(t, "worker-rollout", "running", "{}")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/upgrade/workers", nil)
	req.Header.Set("Authorization", "Bearer "+w.admin)
	rec := httptest.NewRecorder()
	w.h.ServeHTTP(rec, req)
	location := rec.Header().Get("Location")
	var body middleware.APIError
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil ||
		rec.Code != http.StatusConflict || body.Code != "conflict" ||
		body.Error != "A worker rollout is already running." || location != "/api/v1/admin/jobs/"+id {
		t.Fatalf("response = %d %s, location %q (decode: %v)", rec.Code, rec.Body.String(), location, err)
	}
	ctx := context.Background()
	j, err := w.env.Store.Jobs.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	j.State, j.FinishedAt = "done", &now
	if err := w.env.Store.Jobs.Update(ctx, j); err != nil {
		t.Fatal(err)
	}
	w.env.JobWith(t, "worker-rollout", "running", "{}")
	status, out := w.do(t, w.admin, http.MethodGet, strings.TrimPrefix(location, "/api/v1"), "")
	if err := json.Unmarshal([]byte(out), &j); err != nil || status != http.StatusOK || j.ID != id || j.State != "done" {
		t.Fatalf("job from conflict = %d %s (decode: %v)", status, out, err)
	}
}
