package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/FyrmForge/hamr/pkg/server"
	"github.com/spf13/cobra"

	"github.com/FyrmForge/stackr/internal/api"
	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
)

// cli runs the CLI in a temp config, piped (no terminal), returning the
// exit code, stdout and stderr.
func cli(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, errw bytes.Buffer
	code := run(context.Background(), args, strings.NewReader(""), &out, &errw, false)
	return code, out.String(), errw.String()
}

func useServer(t *testing.T, server string) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.json")
	t.Setenv("STACKR_CONFIG", p)
	b, _ := json.Marshal(config{Server: server, Key: "k", Org: "acme"})
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// recorder is a fake server that records each request and answers {}.
type recorder struct {
	mu   sync.Mutex
	reqs []string // "METHOD path body"
}

func (r *recorder) serve(t *testing.T) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.reqs = append(r.reqs, req.Method+" "+req.URL.RequestURI()+" "+string(b))
		r.mu.Unlock()
		_, _ = io.WriteString(w, `{"tile":{}}`)
	}))
	t.Cleanup(srv.Close)
	useServer(t, srv.URL)
}

// Every API operation has a CLI verb or a written reason not to, and no
// verb names an operation the API lacks.
func TestEveryRouteHasAVerb(t *testing.T) {
	b, err := os.ReadFile("../../docs/openapi.json")
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Paths map[string]map[string]struct {
			OperationID string `json:"operationId"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(b, &spec); err != nil {
		t.Fatal(err)
	}
	ops := map[string]bool{}
	for _, p := range spec.Paths {
		for _, o := range p {
			ops[o.OperationID] = true
		}
	}
	covered := map[string]bool{}
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		for _, op := range strings.Split(c.Annotations["op"], ",") {
			if op == "" {
				continue
			}
			if !ops[op] {
				t.Errorf("%s names op %s, which the API does not have", c.CommandPath(), op)
			}
			covered[op] = true
		}
		for _, s := range c.Commands() {
			walk(s)
		}
	}
	walk((&app{}).root())
	var missing []string
	for op := range ops {
		if !covered[op] && skipped[op] == "" {
			missing = append(missing, op)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Errorf("no CLI verb and no reason for: %s", strings.Join(missing, " "))
	}
	for op := range skipped {
		if !ops[op] {
			t.Errorf("skip list names %s, which the API does not have", op)
		}
	}
}

// B1, B21, B22: a set sends only the flags given, and nothing given is a
// usage error with no request at all.
func TestSetSendsOnlyWhatWasGiven(t *testing.T) {
	r := &recorder{}
	r.serve(t)
	if code, _, errw := cli(t, "tile", "set", "api", "--stack", "shop", "--env", "dev", "--port", "8080"); code != 0 {
		t.Fatalf("set = %d %s", code, errw)
	}
	want := `PATCH /api/v1/orgs/acme/stacks/shop/envs/dev/tiles/api {"container_port":8080}`
	if len(r.reqs) != 1 || r.reqs[0] != want {
		t.Errorf("sent %q, want exactly %q", r.reqs, want)
	}
	r.reqs = nil
	code, _, errw := cli(t, "tile", "set", "api", "--stack", "shop", "--env", "dev")
	if code != 2 || !strings.Contains(errw, "nothing to set") || len(r.reqs) != 0 {
		t.Errorf("empty set = %d %q, sent %q; want exit 2 and no request", code, errw, r.reqs)
	}
	// A given empty value is sent: clearing is a deliberate act.
	r.reqs = nil
	cli(t, "tile", "set", "api", "--stack", "shop", "--env", "dev", "--command", "")
	if len(r.reqs) != 1 || !strings.HasSuffix(r.reqs[0], ` {"command":""}`) {
		t.Errorf("clear sent %q", r.reqs)
	}
}

// -y skips the prompt and nothing more; without it a non-interactive run
// refuses and says what it would have done.
func TestYesIsNotForce(t *testing.T) {
	r := &recorder{}
	r.serve(t)
	code, _, errw := cli(t, "env", "rm", "--stack", "shop", "--env", "dev")
	if code != 3 || !strings.Contains(errw, "refusing without --yes (non-interactive): Remove environment dev") ||
		len(r.reqs) != 0 {
		t.Errorf("no -y = %d %q, sent %q", code, errw, r.reqs)
	}
	if code, _, errw := cli(t, "env", "rm", "--stack", "shop", "--env", "dev", "-y"); code != 0 {
		t.Fatalf("-y = %d %s", code, errw)
	}
	if len(r.reqs) != 1 || r.reqs[0] != "DELETE /api/v1/orgs/acme/stacks/shop/envs/dev " {
		t.Errorf("-y sent %q, want a bare DELETE", r.reqs)
	}
	r.reqs = nil
	if code, _, errw := cli(t, "tile", "rm", "api", "--stack", "shop", "--env", "dev", "-y", "--no-wait"); code != 0 {
		t.Fatalf("tile rm -y = %d %s", code, errw)
	}
	if len(r.reqs) != 1 || r.reqs[0] != "DELETE /api/v1/orgs/acme/stacks/shop/envs/dev/tiles/api " {
		t.Errorf("tile rm sent %q, want a bare DELETE of the tile", r.reqs)
	}
}

// stack rm and env rm take their scope as the argument; --cascade posts a
// teardown confirmed by the slug.
func TestRmTakesTheScope(t *testing.T) {
	r := &recorder{}
	r.serve(t)
	for _, c := range []struct{ args, want string }{
		{"stack rm shop -y", "DELETE /api/v1/orgs/acme/stacks/shop "},
		{"env rm dev --stack shop -y", "DELETE /api/v1/orgs/acme/stacks/shop/envs/dev "},
		{"stack rm shop --cascade -y --no-wait", `POST /api/v1/orgs/acme/stacks/shop/teardown {"confirm":"shop"}`},
	} {
		r.reqs = nil
		if code, _, errw := cli(t, strings.Fields(c.args)...); code != 0 {
			t.Errorf("%s = %d %s", c.args, code, errw)
			continue
		}
		if len(r.reqs) == 0 || r.reqs[len(r.reqs)-1] != c.want {
			t.Errorf("%s sent %q, want %q", c.args, r.reqs, c.want)
		}
	}
	if code, _, _ := cli(t, "stack", "rm", "shop", "--stack", "mart", "-y"); code != 2 {
		t.Errorf("two stacks = %d, want 2", code)
	}
}

// tile domain add takes a host or --auto, never both; env create's branch
// flag is --branch.
func TestDomainAutoAndBranch(t *testing.T) {
	r := &recorder{}
	r.serve(t)
	tile := "/api/v1/orgs/acme/stacks/shop/envs/dev/tiles/api"
	for _, c := range []struct{ args, want string }{
		{"tile domain add --auto --stack shop --env dev --tile api", "POST " + tile + `/domains?wait=true {"auto":true}`},
		{"tile domain add a.io --no-wait --stack shop --env dev --tile api", "POST " + tile + `/domains {"host":"a.io"}`},
		{"tile domain add a.io --stack shop --env dev --tile api", "POST " + tile + `/domains?wait=true {"host":"a.io"}`},
		{"env create qa --stack shop --branch main", `POST /api/v1/orgs/acme/stacks/shop/envs {"auto":false,"color":"","from_branch":"main","from_kind":"","name":"qa","type":"static"}`},
	} {
		r.reqs = nil
		if code, _, errw := cli(t, strings.Fields(c.args)...); code != 0 {
			t.Errorf("%s = %d %s", c.args, code, errw)
			continue
		}
		if len(r.reqs) == 0 || r.reqs[len(r.reqs)-1] != c.want {
			t.Errorf("%s sent %q, want %q", c.args, r.reqs, c.want)
		}
	}
	for _, args := range []string{"tile domain add --stack shop --env dev --tile api", "tile domain add a.io --auto --stack shop --env dev --tile api"} {
		if code, _, _ := cli(t, strings.Fields(args)...); code != 2 {
			t.Errorf("%s = %d, want 2", args, code)
		}
	}
}

func TestUsageExitsTwo(t *testing.T) {
	useServer(t, "http://127.0.0.1:1")
	for _, args := range [][]string{
		{"bogus"},
		{"tile", "bogus"},
		{"tile", "set", "--nope"},
		{"key", "add"},
		{"invites", "add", "--help"},
		{"org", "bogus", "--help"},
	} {
		if code, _, _ := cli(t, args...); code != 2 {
			t.Errorf("%v = %d, want 2", args, code)
		}
	}
	if code, out, _ := cli(t); code != 0 || !strings.Contains(out, "Usage:") {
		t.Errorf("bare stackr = %d, want help and 0", code)
	}
	code, _, errw := cli(t, "--json", "bogus")
	var e map[string]any
	if json.Unmarshal([]byte(errw), &e) != nil || code != 2 || e["code"] != float64(2) {
		t.Errorf("--json error = %q", errw)
	}
}

// A stkr login key is the account's: with two orgs, login keeps the key
// and asks which one, and org use moves between them on the same key.
func TestAccountKeyLogin(t *testing.T) {
	env := servicetest.New(t)
	srv, err := server.New(server.WithDevMode(true), server.WithGzipConfig(api.Gzip))
	if err != nil {
		t.Fatal(err)
	}
	api.RegisterRoutes(srv, &api.Deps{Orch: env.Orch, Access: middleware.NewAccess(env.Orch), CSRFCookie: "csrf"})
	ts := httptest.NewServer(srv.Echo())
	t.Cleanup(ts.Close)
	u := env.User(t, "o@x", false)
	env.Member(t, env.Org(t, "acme"), u, "member")
	env.Member(t, env.Org(t, "beta"), u, "viewer")
	t.Setenv("STACKR_CONFIG", filepath.Join(t.TempDir(), "config.json"))

	if code, out, errw := cli(t, "login", ts.URL, "--with-key", env.APIKey(t, u, "")); code != 0 || !strings.Contains(out, "which org") {
		t.Fatalf("login with two orgs = %d %s", code, errw)
	}
	for _, slug := range []string{"acme", "beta"} {
		if code, _, errw := cli(t, "org", "use", slug); code != 0 {
			t.Fatalf("org use %s = %d %s", slug, code, errw)
		}
		if code, out, errw := cli(t, "org", "get"); code != 0 || !strings.Contains(out, slug) {
			t.Errorf("org get in %s = %d %s %s", slug, code, out, errw)
		}
	}
	// an org that does not exist, or one the user is not in, is refused and
	// the current org stays
	env.Org(t, "gamma")
	for _, slug := range []string{"nosuchorg", "gamma"} {
		if code, _, errw := cli(t, "org", "use", slug); code == 0 || !strings.Contains(errw, "no org") {
			t.Errorf("org use %s = %d %s", slug, code, errw)
		}
	}
	if code, out, errw := cli(t, "org", "get"); code != 0 || !strings.Contains(out, "beta") {
		t.Errorf("org get after refused uses = %d %s %s", code, out, errw)
	}
}

// End to end against a real server: log in with a key, deploy, follow
// the job's events over real HTTP to its end.
func TestDeployFollows(t *testing.T) {
	env := servicetest.New(t)
	srv, err := server.New(server.WithDevMode(true), server.WithGzipConfig(api.Gzip))
	if err != nil {
		t.Fatal(err)
	}
	api.RegisterRoutes(srv, &api.Deps{Orch: env.Orch, Access: middleware.NewAccess(env.Orch), CSRFCookie: "csrf"})
	ts := httptest.NewServer(srv.Echo())
	t.Cleanup(ts.Close)
	org := env.Org(t, "acme")
	u := env.User(t, "o@x", false)
	env.Member(t, org, u, "owner")
	key := env.APIKey(t, u, org)
	env.Healthy(env.Tile(t, org).Env)
	t.Setenv("STACKR_CONFIG", filepath.Join(t.TempDir(), "config.json"))

	// An empty key ($KEY unset) is refused, not a browser login that waits.
	if code, _, errw := cli(t, "login", ts.URL, "--with-key", ""); code != 2 || !strings.Contains(errw, "--with-key is empty") {
		t.Fatalf("login with an empty key = %d %s", code, errw)
	}
	if code, _, errw := cli(t, "login", ts.URL, "--with-key", key); code != 0 {
		t.Fatalf("login = %d %s", code, errw)
	}
	code, out, errw := cli(t, "deploy", "api", "--stack", "shop", "--env", "dev")
	if code != 0 || !strings.Contains(out, "deploy: done") {
		t.Fatalf("deploy = %d\n%s\n%s", code, out, errw)
	}
	code, out, _ = cli(t, "--json", "tile", "ls", "--stack", "shop", "--env", "dev")
	if code != 0 || !strings.Contains(out, `"slug": "api"`) {
		t.Errorf("tile ls --json = %d %s", code, out)
	}
	if code, _, errw := cli(t, "rollback", "--stack", "shop", "--env", "dev"); code != 2 ||
		!strings.Contains(errw, "--tag is required") {
		t.Errorf("rollback without --tag = %d %s", code, errw)
	}
}

// Step 3b: the run verbs reach their routes.
func TestRunVerbsRoutes(t *testing.T) {
	r := &recorder{}
	r.serve(t)
	at := []string{"--stack", "shop", "--env", "dev"}
	const p = "/api/v1/orgs/acme/stacks/shop/envs/dev/tiles/nightly"
	for args, want := range map[string]string{
		"pause":         "POST " + p + `/pause {"paused":true}`,
		"resume":        "POST " + p + `/pause {"paused":false}`,
		"runs --run r1": "GET " + p + "/runs/r1 ",
		"stop --run r1": "DELETE " + p + "/runs/r1 ",
		"run":           "POST " + p + "/run ",
	} {
		r.reqs = nil
		f := strings.Fields(args)
		cli(t, append(append([]string{"tile", f[0], "nightly"}, f[1:]...), at...)...)
		if len(r.reqs) != 1 || r.reqs[0] != want {
			t.Errorf("tile %s sent %q, want %q", args, r.reqs, want)
		}
	}
}

// DECIDE 159: the first arg is the tile only where the verb's Use puts it
// there; "domain add <host>" takes --tile.
func TestTileArgOnlyWhereUseNamesIt(t *testing.T) {
	r := &recorder{}
	r.serve(t)
	at := []string{"--stack", "shop", "--env", "dev", "--tile", "api", "-y"}
	const p = "/api/v1/orgs/acme/stacks/shop/envs/dev/tiles/"
	for args, want := range map[string]string{
		"domain add a.example.com":           "POST " + p + "api/domains?wait=true ",
		"domain caddy a.example.com":         "GET " + p + "api/domains ",
		"domain rm a.example.com":            "GET " + p + "api/domains ",
		"get web":                            "GET " + p + "web ",
		"rename web www":                     "PATCH " + p + `web {"name":"www"}`,
		"domain ls web":                      "GET " + p + "web/domains ",
		"set web --port 8080":                "PATCH " + p + "web ",
		"domain set a.example.com --path /x": "GET " + p + "api/domains ",
		"access --slice db --access read":    "PUT " + p + "api/slice-access ",
	} {
		r.reqs = nil
		cli(t, append(append([]string{"tile"}, strings.Fields(args)...), at...)...)
		if len(r.reqs) == 0 || !strings.HasPrefix(r.reqs[0], want) {
			t.Errorf("tile %s sent %q, want first %q", args, r.reqs, want)
		}
	}
}

// Step 7a: the domain noun reaches the org, stack and admin routes; rm
// lists first, then deletes.
func TestDomainResourceRoutes(t *testing.T) {
	r := &recorder{}
	r.serve(t)
	const org = "/api/v1/orgs/acme"
	stackBody := `{"acme_email":"","host":"shop.io","include_env_on_default":false}`
	for _, c := range []struct{ args, want string }{
		{
			"ls",
			"GET /api/v1/admin/domain-resources ",
		},
		{
			"ls --org acme",
			"GET " + org + "/domain-resources ",
		},
		{
			"add --level instance --host example.com",
			`POST /api/v1/admin/domain-resources {"acme_email":"","host":"example.com","include_env_on_default":false}`,
		},
		{
			"add --level org --owner acme --host acme.io --include-env --acme-email ops@acme.io",
			"POST " + org + `/domain-resources {"acme_email":"ops@acme.io","host":"acme.io","include_env_on_default":true}`,
		},
		{
			"add --level stack --owner acme/shop --host shop.io",
			"POST " + org + "/stacks/shop/domain-resources " + stackBody,
		},
		{
			"add --host acme.io",
			"POST " + org + `/domain-resources {"acme_email":"","host":"acme.io","include_env_on_default":false}`,
		},
		{
			"add --owner acme/shop --host shop.io",
			"POST " + org + "/stacks/shop/domain-resources " + stackBody,
		},
		{
			"add shop.io --level stack --owner shop",
			"POST " + org + "/stacks/shop/domain-resources " + stackBody,
		},
		{
			"add --level stack --owner shop --host shop.io",
			"POST " + org + "/stacks/shop/domain-resources " + stackBody,
		},
		{
			"rm r1 --org acme -y",
			"DELETE " + org + "/domain-resources/r1 ",
		},
		{
			"rm r1 -y",
			"DELETE /api/v1/admin/domain-resources/r1 ",
		},
		{
			"rename r1 new.io --org acme -y",
			"PATCH " + org + `/domain-resources/r1 {"host":"new.io"}`,
		},
		{
			"rename r1 new.io -y",
			`PATCH /api/v1/admin/domain-resources/r1 {"host":"new.io"}`,
		},
	} {
		r.reqs = nil
		if code, _, errw := cli(t, append([]string{"domain"}, strings.Fields(c.args)...)...); code != 0 {
			t.Errorf("domain %s = %d %s", c.args, code, errw)
			continue
		}
		if len(r.reqs) == 0 || r.reqs[len(r.reqs)-1] != c.want {
			t.Errorf("domain %s sent %q, want last %q", c.args, r.reqs, c.want)
		}
	}
	r.reqs = nil
	if code, _, _ := cli(t, "domain", "add", "--level", "env", "--host", "x.io"); code != 2 || len(r.reqs) != 0 {
		t.Errorf("--level env = %d, sent %q; want exit 2 and no request", code, r.reqs)
	}
}

// domain ls: one row per resource, the owner whichever id is set; the
// header on a terminal only, like every table.
func TestDomainLsTable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `[
			{"id":"r1","level":"instance","org_id":null,"stack_id":null,"host":"example.com",
			 "include_env_on_default":false,"acme_email":"","declared":false},
			{"id":"r2","level":"stack","org_id":null,"stack_id":"s1","host":"shop.io",
			 "include_env_on_default":true,"acme_email":"ops@shop.io","declared":true}
		]`)
	}))
	t.Cleanup(srv.Close)
	useServer(t, srv.URL)
	header := []string{
		"ID",
		"LEVEL",
		"OWNER",
		"HOST",
		"INCLUDE-ENV",
		"ACME",
		"DECLARED",
	}
	rows := [][]string{
		{
			"r1",
			"instance",
			"(none)",
			"example.com",
			"false",
			"(none)",
			"false",
		},
		{
			"r2",
			"stack",
			"s1",
			"shop.io",
			"true",
			"ops@shop.io",
			"true",
		},
	}
	args := []string{
		"domain",
		"ls",
		"--org",
		"acme",
	}
	for _, tty := range []bool{true, false} {
		var out, errw bytes.Buffer
		code := run(context.Background(), args, strings.NewReader(""), &out, &errw, tty)
		if code != 0 {
			t.Fatalf("domain ls (tty %v) = %d %s", tty, code, errw.String())
		}
		want := rows
		if tty {
			want = append([][]string{header}, rows...)
		}
		lines := strings.Split(strings.TrimSpace(out.String()), "\n")
		if len(lines) != len(want) {
			t.Fatalf("domain ls (tty %v) =\n%s", tty, out.String())
		}
		for i, l := range lines {
			if got := strings.Fields(l); !slices.Equal(got, want[i]) {
				t.Errorf("domain ls (tty %v) line %d = %q, want %q", tty, i, got, want[i])
			}
		}
	}
}

// Step 7b task 6: the operated and slice verbs send the whole list or map;
// a verb given nothing to send fails with no request.
func TestSliceVerbsRoutes(t *testing.T) {
	r := &recorder{}
	r.serve(t)
	at := []string{"--stack", "shop", "--env", "dev"}
	const env = "/api/v1/orgs/acme/stacks/shop/envs/dev"
	for _, c := range []struct {
		args []string
		want string
	}{
		{
			[]string{"tile", "access", "api", "--slice", "db", "--access", "read"},
			"PUT " + env + `/tiles/api/slice-access {"access":"read","slice":"db"}`,
		},
		{
			[]string{"tile", "access", "api", "--slice", "db", "--rm"},
			"PUT " + env + `/tiles/api/slice-access {"access":"default","slice":"db"}`,
		},
		{
			[]string{"slice", "add", "db", "--from", "infra:dev:pg", "--access", "read"},
			"POST " + env + `/slices {"default_access":"read","name":"db","provision_from":"infra:dev:pg"}`,
		},
		{
			[]string{"slice", "add", "db", "--from", "infra:dev:pg", "--extensions", "citext,pgcrypto"},
			"POST " + env + `/slices {"default_access":"","extensions":["citext","pgcrypto"],"name":"db","provision_from":"infra:dev:pg"}`,
		},
		{
			[]string{"slice", "extensions", "get", "db"},
			"GET " + env + "/tiles/db/slice-extensions ",
		},
		{
			[]string{"slice", "extensions", "set", "db", "citext", "--no-wait"},
			"PUT " + env + `/tiles/db/slice-extensions {"extensions":["citext"]}`,
		},
		{
			[]string{"operated", "extensions", "get", "pg"},
			"GET " + env + "/tiles/pg/extensions ",
		},
		{
			[]string{"operated", "extensions", "set", "pg", "pgcrypto", "--preload", "pg_cron,pg_stat_statements", "--no-wait"},
			"PUT " + env + `/tiles/pg/extensions {"extensions":["pgcrypto"],"preload":["pg_cron","pg_stat_statements"]}`,
		},
		{
			[]string{"operated", "extensions", "set", "pg", "--image", "reg/pg:17", "--no-wait"},
			"PUT " + env + `/tiles/pg/extensions {"image":"reg/pg:17"}`,
		},
		{
			[]string{"slice", "get", "db"},
			"GET " + env + "/tiles/db/slice ",
		},
		{
			[]string{"slice", "bindings", "db"},
			"GET " + env + "/tiles/db/bindings ",
		},
		{
			[]string{"slice", "branch", "db", "--to-env", "prod", "--expires", "3d", "--no-wait"},
			"POST " + env + `/tiles/db/branch {"env":"prod","expires":"3d"}`,
		},
		{
			[]string{"slice", "branch", "db", "--no-wait"},
			"POST " + env + `/tiles/db/branch {}`,
		},
		{
			[]string{"slice", "on-remove", "db", "drop", "-y"},
			"PUT " + env + `/tiles/db/on-remove {"on_remove":"drop"}`,
		},
	} {
		r.reqs = nil
		if code, _, errw := cli(t, append(c.args, at...)...); code != 0 {
			t.Errorf("%s = %d %s", c.args, code, errw)
		}
		if len(r.reqs) != 1 || r.reqs[0] != c.want {
			t.Errorf("%s sent %q, want %q", c.args, r.reqs, c.want)
		}
	}
	for _, args := range [][]string{
		{"operated", "allow", "pg"},
		{"operated", "env-pairs", "pg"},
		{"operated", "env-pairs", "pg", "--clear", "dev=dev"},
		{"operated", "env-pairs", "pg", "dev"},
		{"slice", "add", "db"},
		{"tile", "access", "api", "--slice", "db"},
		{"slice", "on-remove", "db", "drop"},
	} {
		r.reqs = nil
		if code, _, _ := cli(t, append(args, at...)...); code == 0 || len(r.reqs) != 0 {
			t.Errorf("%s = %d, sent %q; want an error and no request", args, code, r.reqs)
		}
	}
	r.reqs = nil
	both := []string{"tile", "access", "api", "--slice", "db", "--rm", "--access", "read"}
	if code, _, errw := cli(t, append(both, at...)...); code != 2 || len(r.reqs) != 0 {
		t.Errorf("--rm with --access = %d %q, sent %q; want exit 2 and no request", code, errw, r.reqs)
	}
}

// Against a real server: --add and --rm read the allow list and send it
// whole; a pattern that is not there is a usage error.
func TestAllowEditsTheWholeList(t *testing.T) {
	env := servicetest.New(t)
	srv, err := server.New(server.WithDevMode(true), server.WithGzipConfig(api.Gzip))
	if err != nil {
		t.Fatal(err)
	}
	api.RegisterRoutes(srv, &api.Deps{Orch: env.Orch, Access: middleware.NewAccess(env.Orch), CSRFCookie: "csrf"})
	ts := httptest.NewServer(srv.Echo())
	t.Cleanup(ts.Close)
	org := env.Org(t, "acme")
	u := env.User(t, "o@x", false)
	env.Member(t, org, u, "owner")
	key := env.APIKey(t, u, org)
	tl := env.Tile(t, org)
	pg, err := env.Orch.CreateOperatedTile(context.Background(), service.Tile{EnvironmentID: tl.Env, Name: "pg"}, "postgres", 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("STACKR_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	if code, _, errw := cli(t, "login", ts.URL, "--with-key", key); code != 0 {
		t.Fatalf("login = %d %s", code, errw)
	}
	at := []string{"--stack", "shop", "--env", "dev"}
	allow := func() []string {
		t.Helper()
		ms, err := env.Orch.OperatedInstances(context.Background(), tl.Env)
		if err != nil || len(ms) != 1 || ms[0].TileID != pg.ID {
			t.Fatalf("instances = %v, %v", ms, err)
		}
		return ms[0].Allow
	}
	for _, c := range []struct {
		args []string
		want []string
	}{
		{[]string{"--add", "acme:shop:*"}, []string{"acme:shop:*"}},
		{[]string{"--add", "acme:blog:*", "--add", "acme:shop:*"}, []string{"acme:shop:*", "acme:blog:*"}},
		{[]string{"--rm", "acme:shop:*"}, []string{"acme:blog:*"}},
	} {
		if code, _, errw := cli(t, append(append([]string{"operated", "allow", "pg"}, c.args...), at...)...); code != 0 {
			t.Fatalf("allow %s = %d %s", c.args, code, errw)
		}
		if got := allow(); !slices.Equal(got, c.want) {
			t.Errorf("allow %s = %v, want %v", c.args, got, c.want)
		}
	}
	if code, _, errw := cli(t, append([]string{"operated", "allow", "pg", "--rm", "acme:shop:*"}, at...)...); code != 2 ||
		!strings.Contains(errw, "not in the allow list") {
		t.Errorf("rm a missing pattern = %d %s", code, errw)
	}
	code, out, errw := cli(t, append([]string{"slice", "add", "db", "--from", "shop:dev:pg"}, at...)...)
	if code != 0 || !strings.Contains(out, "shop:dev:pg") {
		t.Fatalf("slice add = %d %s %s", code, out, errw)
	}
	if code, _, errw := cli(t, append([]string{"slice", "bindings", "db"}, at...)...); code != 0 || !strings.Contains(errw, "(none)") {
		t.Errorf("slice bindings = %d %s", code, errw)
	}
}

// tile exec prints the output and exits with the X-Exit-Code trailer.
func TestReleaseGetShowsPins(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/releases") {
			_, _ = io.WriteString(w, `[{"id":"r12","number":12}]`)
			return
		}
		_, _ = io.WriteString(w, `{"release":{"id":"r12","number":12,"created_by":"push"},"pins":{"api":{"slug":"api","repo":"postgres:16-alpine","digest":"sha256:ab"},"_config":{"slug":"_config","repo":"https://x/y","branch":"main","commit_sha":"c1"}}}`)
	}))
	t.Cleanup(srv.Close)
	useServer(t, srv.URL)
	code, out, _ := cli(t, "release", "get", "12", "--stack", "shop")
	if code != 0 || !strings.Contains(out, "number\t12") || !strings.Contains(out, "api\tpostgres:16-alpine") {
		t.Errorf("release get = %d %q, want the release and its pins", code, out)
	}
}

// release ls shows each release's source, where it runs and its state, and
// --env reads the list as that env sees it.
func TestReleaseLsStateAndEnv(t *testing.T) {
	var query string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.RawQuery
		_, _ = io.WriteString(w, `[{"id":"r3","number":3,"commit":"b653b0c","message":"depends_on","source":"push","runs_in":"prod","state":"waiting"}]`)
	}))
	t.Cleanup(srv.Close)
	useServer(t, srv.URL)
	code, out, _ := cli(t, "release", "ls", "--stack", "shop", "--env", "prod")
	if code != 0 || query != "env=prod" || !strings.Contains(out, "push") || !strings.Contains(out, "waiting") {
		t.Errorf("release ls = %d %q query %q", code, out, query)
	}
}

func TestEnvTrafficNamesAndRates(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `[{"from":"a","to":"b","from_name":"api","to_name":"infra/staging/pg-db","bps":695995.3}]`)
	}))
	t.Cleanup(srv.Close)
	useServer(t, srv.URL)
	code, out, _ := cli(t, "env", "traffic", "--stack", "shop", "--env", "dev")
	if code != 0 || !strings.Contains(out, "api\tinfra/staging/pg-db\t679.7 KB/s") {
		t.Errorf("traffic = %d %q, want the names and a rate", code, out)
	}
}

func TestTileExecExitCode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Trailer", "X-Exit-Code")
		_, _ = io.WriteString(w, "out\nerr\n")
		w.Header().Set("X-Exit-Code", "3")
	}))
	t.Cleanup(srv.Close)
	useServer(t, srv.URL)
	code, out, errw := cli(t, "tile", "exec", "api", "--stack", "shop", "--env", "dev", "--container", "c1", "--", "sh")
	if code != 3 || out != "out\nerr\n" || errw != "" {
		t.Errorf("exec = %d %q %q, want 3, the output, nothing on stderr", code, out, errw)
	}
}

// tile exec sends the caller's stdin only with -i; without it the body is empty
// (EOF at once), so a command that reads stdin cannot hang; --timeout is passed on.
func TestTileExecStdinOnlyWithFlag(t *testing.T) {
	var body, query string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body, query = string(b), r.URL.RawQuery
		w.Header().Set("Trailer", "X-Exit-Code")
		w.Header().Set("X-Exit-Code", "0")
	}))
	t.Cleanup(srv.Close)
	useServer(t, srv.URL)
	at := []string{"--stack", "shop", "--env", "dev", "--container", "c1"}
	for _, tc := range []struct {
		flags []string
		want  string
	}{{nil, ""}, {[]string{"-i", "--timeout", "5m"}, "piped"}} {
		args := append(append([]string{"tile", "exec", "api"}, at...), tc.flags...)
		var out, errw bytes.Buffer
		if code := run(context.Background(), append(args, "--", "cat"), strings.NewReader("piped"), &out, &errw, false); code != 0 {
			t.Fatalf("exec %v = %d %s", tc.flags, code, errw.String())
		}
		if body != tc.want {
			t.Errorf("exec %v sent body %q, want %q", tc.flags, body, tc.want)
		}
	}
	if !strings.Contains(query, "timeout=5m") {
		t.Errorf("query %q lacks timeout=5m", query)
	}
}

// An invite with no --role asks for member, the panel's default too; a shared flag var
// once let `members set` wipe the default and the body carried none.
func TestInviteDefaultRole(t *testing.T) {
	var r recorder
	r.serve(t)
	if code, _, errw := cli(t, "org", "invites", "add", "--email", "a@acme.test"); code != 0 {
		t.Fatalf("invites add = %d %s", code, errw)
	}
	if len(r.reqs) == 0 || !strings.Contains(r.reqs[len(r.reqs)-1], `"role":"member"`) {
		t.Errorf("invite sent %v, want role member", r.reqs)
	}
}

// config-repo bare only shows the binding; it once unbound, the empty --repo
// meaning "none". Unbinding takes --unbind and a yes; stray flags are usage.
func TestConfigRepoBareShows(t *testing.T) {
	puts := func(r *recorder) (n int, last string) {
		for _, q := range r.reqs {
			if strings.HasPrefix(q, "PUT ") {
				n, last = n+1, q
			}
		}
		return n, last
	}
	for _, base := range [][]string{{"org", "config-repo"}, {"stack", "config-repo", "--stack", "shop"}} {
		run := func(extra ...string) (int, *recorder, string) {
			var r recorder
			r.serve(t)
			code, _, errw := cli(t, append(append([]string{}, base...), extra...)...)
			return code, &r, errw
		}
		if code, r, errw := run(); code != 0 {
			t.Errorf("%v bare = %d %s", base, code, errw)
		} else if n, _ := puts(r); n != 0 {
			t.Errorf("%v bare wrote: %v", base, r.reqs)
		}
		if code, r, _ := run("--unbind"); code == 0 {
			t.Errorf("%v --unbind without a yes went through", base)
		} else if n, _ := puts(r); n != 0 {
			t.Errorf("%v --unbind without a yes wrote: %v", base, r.reqs)
		}
		if code, r, errw := run("--unbind", "-y"); code != 0 {
			t.Errorf("%v --unbind -y = %d %s", base, code, errw)
		} else if n, last := puts(r); n != 1 || !strings.Contains(last, `"repo":""`) {
			t.Errorf("%v --unbind -y sent %v", base, r.reqs)
		}
		for _, bad := range [][]string{{"--branch", "dev"}, {"--repo", ""}, {"--repo", "o/r", "--unbind"}} {
			if code, r, _ := run(bad...); code == 0 || len(r.reqs) != 0 {
				t.Errorf("%v %v = %d %v, want a usage error and no call", base, bad, code, r.reqs)
			}
		}
		if code, r, errw := run("--repo", "o/r"); code != 0 {
			t.Errorf("%v --repo = %d %s", base, code, errw)
		} else if n, last := puts(r); n != 1 || !strings.Contains(last, `"repo":"o/r"`) {
			t.Errorf("%v --repo sent %v", base, r.reqs)
		}
	}
}

// promote and rollback print the plan, then ask: no yes (or --dry-run) and
// nothing deploys; -y queues it; a blocked plan never gets the question.
func TestPromoteAsks(t *testing.T) {
	serve := func(canDeploy bool) *recorder {
		var r recorder
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			r.mu.Lock()
			r.reqs = append(r.reqs, req.Method+" "+req.URL.Path)
			r.mu.Unlock()
			switch {
			case strings.HasSuffix(req.URL.Path, "/releases"):
				_, _ = io.WriteString(w, `[{"id":"r7","number":7}]`)
			case strings.Contains(req.URL.Path, "/plan/"):
				_, _ = fmt.Fprintf(w, `{"can_deploy":%t,"plan":{"changes":[{"kind":"image","tile":"api"}]}}`, canDeploy)
			default:
				_, _ = io.WriteString(w, `{"id":"j1","state":"queued"}`)
			}
		}))
		t.Cleanup(srv.Close)
		useServer(t, srv.URL)
		return &r
	}
	posted := func(r *recorder) bool {
		for _, q := range r.reqs {
			if strings.HasPrefix(q, "POST ") {
				return true
			}
		}
		return false
	}
	for _, verb := range [][]string{
		{"promote", "7", "--stack", "shop", "--env", "prod", "--no-wait"},
		{"rollback", "--tag", "7", "--stack", "shop", "--env", "prod", "--no-wait"},
	} {
		r := serve(true)
		if code, _, errw := cli(t, verb...); code == 0 || posted(r) || !strings.Contains(errw, "refusing without --yes") {
			t.Errorf("%s without a yes = %d %q, posted %v", verb[0], code, errw, posted(r))
		}
		r = serve(true)
		if code, _, _ := cli(t, append(verb, "--dry-run")...); code != 0 || posted(r) {
			t.Errorf("%s --dry-run = %d, posted %v", verb[0], code, posted(r))
		}
		r = serve(true)
		if code, _, errw := cli(t, append([]string{"-y"}, verb...)...); code != 0 || !posted(r) {
			t.Errorf("%s -y = %d %s, posted %v", verb[0], code, errw, posted(r))
		}
		r = serve(false)
		if code, _, errw := cli(t, append([]string{"-y"}, verb...)...); code == 0 || posted(r) || !strings.Contains(errw, "blocked") {
			t.Errorf("%s blocked = %d %q, posted %v", verb[0], code, errw, posted(r))
		}
	}
}

// A pin move the blocker already quotes is not printed again as an impact.
func TestPromoteDryRunSaysPinMoveOnce(t *testing.T) {
	fake(t, map[string]string{
		"/releases": `[{"id":"r7","number":7}]`,
		"/plan/r7": `{"can_deploy":false,"plan":{"changes":[{"kind":"pin","new":"eu","impact":"moves shop/prod"}],` +
			`"blockers":["pin eu moves shop/prod; confirm that move on the Placement tab"]}}`,
	})
	_, _, errw := cli(t, "promote", "7", "--stack", "shop", "--env", "prod", "--dry-run")
	if n := strings.Count(errw, "moves shop/prod"); n != 1 {
		t.Errorf("pin move said %d times:\n%s", n, errw)
	}
}

// fake is a recorder that answers by the longest matching path suffix (""
// answers the rest) and records the query too.
func fake(t *testing.T, answers map[string]string) *recorder {
	t.Helper()
	r := &recorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.reqs = append(r.reqs, req.Method+" "+req.URL.RequestURI()+" "+string(b))
		r.mu.Unlock()
		best := ""
		for suffix := range answers {
			if strings.HasSuffix(req.URL.Path, suffix) && len(suffix) > len(best) {
				best = suffix
			}
		}
		_, _ = io.WriteString(w, answers[best])
	}))
	t.Cleanup(srv.Close)
	useServer(t, srv.URL)
	return r
}

// writes is the requests of r that are not reads.
func writes(r *recorder) []string {
	var out []string
	for _, q := range r.reqs {
		if !strings.HasPrefix(q, "GET ") {
			out = append(out, q)
		}
	}
	return out
}

// env-pairs and allow --set replace a whole map or list: they print what
// changes, then ask; -y sends it.
func TestReplaceShowsDiffAndAsks(t *testing.T) {
	const env = "/api/v1/orgs/acme/stacks/shop/envs/dev"
	answers := map[string]string{
		"/tiles/pg": `{"id":"t1","slug":"pg"}`,
		"/operated": `[{"tile_id":"t1","allow":["acme:old:*"],"env_pairs":{"staging":"dev"}}]`,
	}
	at := []string{"--stack", "shop", "--env", "dev"}
	for _, c := range []struct {
		args       []string
		diff, want string
	}{
		{
			[]string{"operated", "env-pairs", "pg", "staging=dev", "prod=prod"},
			"prod\t(none)\tprod",
			"PUT " + env + `/tiles/pg/env-pairs {"env_pairs":{"prod":"prod","staging":"dev"}}`,
		},
		{
			[]string{"operated", "env-pairs", "pg", "--clear"},
			"staging\tdev\t(none)",
			"PUT " + env + `/tiles/pg/env-pairs {"env_pairs":{}}`,
		},
		{
			[]string{"operated", "allow", "pg", "--set", "acme:shop:*"},
			"remove\tacme:old:*\nadd\tacme:shop:*",
			"PUT " + env + `/tiles/pg/allow {"allow":["acme:shop:*"]}`,
		},
		{
			[]string{"operated", "allow", "pg", "--set", ""},
			"remove\tacme:old:*",
			"PUT " + env + `/tiles/pg/allow {"allow":[]}`,
		},
	} {
		args := slices.Concat(c.args, at)
		r := fake(t, answers)
		code, out, errw := cli(t, args...)
		if code == 0 || !strings.Contains(out, c.diff) || !strings.Contains(errw, "of pg?") || len(writes(r)) != 0 {
			t.Errorf("%s without a yes = %d %q %q, wrote %q", c.args, code, out, errw, writes(r))
		}
		r = fake(t, answers)
		if code, _, errw := cli(t, append(args, "-y")...); code != 0 || len(writes(r)) != 1 || writes(r)[0] != c.want {
			t.Errorf("%s -y = %d %s, wrote %q, want %q", c.args, code, errw, writes(r), c.want)
		}
	}
}

// The rm verbs look the object up first: the question names it, the
// DELETE goes by its id, and a wrong one fails before the question.
func TestRmNamesWhatItRemoves(t *testing.T) {
	const org = "/api/v1/orgs/acme"
	answers := map[string]string{
		"/backup-dests": `[{"id":"d1","name":"s3-eu"}]`,
		"/credentials":  `[{"id":"c1","name":"ghcr"}]`,
		"/members":      `[{"user_id":"u1","email":"u@x.io"}]`,
		"/invites":      `[{"id":"i1","email":"new@x.io"}]`,
		"/volumes":      `[{"id":"v1","slug":"pgdata","scope_kind":"org"}]`,
		"/me/keys":      `[{"id":"k1","name":"ci"},{"id":"k2","name":"dup"},{"id":"k3","name":"dup"}]`,
	}
	for _, c := range []struct{ args, name, want string }{
		{"key rm ci", "ci", "DELETE /api/v1/me/keys/k1 "},
		{"key rm k2", "dup", "DELETE /api/v1/me/keys/k2 "},
		{"dest rm s3-eu", "s3-eu", "DELETE " + org + "/backup-dests/d1 "},
		{"org creds rm ghcr", "ghcr", "DELETE " + org + "/credentials/c1 "},
		{"org members rm u1", "u@x.io", "DELETE " + org + "/members/u1 "},
		{"org invites rm i1", "new@x.io", "DELETE " + org + "/invites/i1 "},
		{"volume rm pgdata", "pgdata (org)", "DELETE " + org + "/volumes/v1 "},
	} {
		r := fake(t, answers)
		code, _, errw := cli(t, strings.Fields(c.args)...)
		if code == 0 || !strings.Contains(errw, " "+c.name+" ") && !strings.Contains(errw, " "+c.name+"?") || len(writes(r)) != 0 {
			t.Errorf("%s without a yes = %d %q, wrote %q", c.args, code, errw, writes(r))
		}
		r = fake(t, answers)
		if code, _, errw := cli(t, append(strings.Fields(c.args), "-y")...); code != 0 || len(writes(r)) != 1 || writes(r)[0] != c.want {
			t.Errorf("%s -y = %d %s, wrote %q, want %q", c.args, code, errw, writes(r), c.want)
		}
	}
	for _, args := range []string{"dest rm nope -y", "org creds rm nope -y", "org members rm nope -y", "key rm nope -y"} {
		r := fake(t, answers)
		if code, _, errw := cli(t, strings.Fields(args)...); code == 0 || !strings.Contains(errw, `"nope"`) || len(writes(r)) != 0 {
			t.Errorf("%s = %d %q, wrote %q", args, code, errw, writes(r))
		}
	}
	r := fake(t, answers)
	if code, _, errw := cli(t, "key", "rm", "dup", "-y"); code == 0 || !strings.Contains(errw, `2 keys match "dup"`) || len(writes(r)) != 0 {
		t.Errorf("ambiguous key rm = %d %q, wrote %q", code, errw, writes(r))
	}
}

// A bare 404 names what was missing, under the org or a /me or /admin scope.
func TestNotFoundNamesTheObject(t *testing.T) {
	for path, want := range map[string]string{
		"/me/keys/x":                       `no key "x"`,
		"/admin/nodes/n1/drain":            `no node "n1"`,
		"/admin/users/u1":                  `no user "u1"`,
		"/orgs/acme/stacks/shop/envs/dev":  `no env "dev" in shop`,
		"/orgs/acme/stacks/shop/tiles/x/y": `no tile "x" in shop`,
	} {
		if got := notFound(path); got != want {
			t.Errorf("notFound(%s) = %q, want %q", path, got, want)
		}
	}
}

// org approve prints the plan, then asks; a blocked plan never gets the
// question.
func TestOrgApproveAsks(t *testing.T) {
	plan := func(blockers string) map[string]string {
		return map[string]string{
			"/plans/p1": `{"id":"p1","status":"pending","plan":"{\"changes\":[{\"kind\":\"org\",\"new\":\"Acme\"}],\"blockers\":` + blockers + `}"}`,
			"":          `{"id":"j1","state":"queued"}`,
		}
	}
	r := fake(t, plan("[]"))
	code, out, errw := cli(t, "org", "approve", "p1", "--no-wait")
	if code == 0 || !strings.Contains(out, "Acme") || !strings.Contains(errw, "Apply config plan p1?") || len(writes(r)) != 0 {
		t.Errorf("approve without a yes = %d %q %q, wrote %q", code, out, errw, writes(r))
	}
	r = fake(t, plan("[]"))
	if code, _, errw := cli(t, "org", "approve", "p1", "--no-wait", "-y"); code != 0 || len(writes(r)) != 1 {
		t.Errorf("approve -y = %d %s, wrote %q", code, errw, writes(r))
	}
	r = fake(t, plan(`[\"no\"]`))
	if code, _, errw := cli(t, "org", "approve", "p1", "--no-wait", "-y"); code == 0 || !strings.Contains(errw, "blocked") || len(writes(r)) != 0 {
		t.Errorf("blocked approve = %d %q, wrote %q", code, errw, writes(r))
	}
}

// After a write, the handle the next command needs: a rename's slug, a new
// key's id, an invite's link. org create is one call.
func TestWritesPrintTheNextHandle(t *testing.T) {
	r := fake(t, map[string]string{"": `{"id":"x1","slug":"shop-v2","token":"tok","key":{"id":"k1"}}`})
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"stack", "rename", "Shop v2", "--stack", "shop"}, "slug: shop-v2"},
		{[]string{"tile", "rename", "api", "API v2", "--stack", "shop", "--env", "dev"}, "slug: shop-v2"},
		{[]string{"key", "add", "ci"}, "key id: k1"},
		{[]string{"org", "invites", "add"}, "/invite/x1"},
	} {
		if code, out, errw := cli(t, c.args...); code != 0 || !strings.Contains(out, c.want) {
			t.Errorf("%s = %d %q %q, want %q", c.args, code, out, errw, c.want)
		}
	}
	r.reqs = nil
	if code, _, errw := cli(t, "org", "create", "Shop v2"); code != 0 ||
		len(r.reqs) != 1 || r.reqs[0] != `POST /api/v1/orgs {"name":"Shop v2"}` {
		t.Errorf("org create = %d %s, sent %q", code, errw, r.reqs)
	}
}

// A rename moves the directory links on the old slug; others stay.
func TestRenameMovesLinks(t *testing.T) {
	fake(t, map[string]string{"": `{"slug":"api-v2"}`})
	p := os.Getenv("STACKR_CONFIG")
	var cfg config
	b, _ := os.ReadFile(p)
	_ = json.Unmarshal(b, &cfg)
	cfg.Links = map[string]link{
		"/a": {Stack: "shop", Env: "dev", Tile: "api"},
		"/b": {Stack: "shop", Env: "prd", Tile: "api"},
		"/c": {Stack: "shop"},
	}
	b, _ = json.Marshal(cfg)
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, errw := cli(t, "tile", "rename", "api", "API v2", "--stack", "shop", "--env", "dev"); code != 0 {
		t.Fatalf("rename = %d %s", code, errw)
	}
	b, _ = os.ReadFile(p)
	cfg = config{}
	_ = json.Unmarshal(b, &cfg)
	want := map[string]link{
		"/a": {Stack: "shop", Env: "dev", Tile: "api-v2"},
		"/b": {Stack: "shop", Env: "prd", Tile: "api"},
		"/c": {Stack: "shop"},
	}
	if !maps.Equal(cfg.Links, want) {
		t.Errorf("links = %+v, want %+v", cfg.Links, want)
	}
}

// params get masks a secret's value unless --reveal.
func TestParamsGetMasksSecrets(t *testing.T) {
	fake(t, map[string]string{"/params": `[{"collection":"c","name":"s","kind":"secret","value":""}]`})
	if code, out, errw := cli(t, "params", "get", "--level", "org"); code != 0 || !strings.Contains(out, "****") {
		t.Errorf("params get = %d %q %q, want the secret masked", code, out, errw)
	}
}

// params set names the tiles it redeploys.
func TestParamsSetNamesRedeploys(t *testing.T) {
	fake(t, map[string]string{"/params": `[{"env":"dev","tile":"web","job":"j1"}]`})
	code, _, errw := cli(t, "params", "set", "app.color=green", "--stack", "shop", "--env", "dev")
	if code != 0 || errw != "redeploying web (dev): stkr job log j1 --follow\n" {
		t.Errorf("params set = %d %q, want the redeploy named", code, errw)
	}
}

// tile status shows why the last job failed.
func TestTileStatusShowsJobError(t *testing.T) {
	fake(t, map[string]string{"/status": `{"word":"none","replicas":[],` +
		`"last_job":{"id":"j1","kind":"deploy","state":"failed","error":"worker: exited: fatal: no queue"}}`})
	code, out, _ := cli(t, "tile", "status", "worker", "--stack", "shop", "--env", "dev")
	if code != 0 || !strings.Contains(out, "deploy failed j1: worker: exited: fatal: no queue") {
		t.Errorf("tile status = %d %q, want the job's error", code, out)
	}
}

// login takes the key from STACKR_KEY, so it stays off argv.
func TestLoginReadsKeyFromEnv(t *testing.T) {
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		auth = req.Header.Get("Authorization")
		_, _ = io.WriteString(w, `[{"slug":"acme","id":"o1"}]`)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("STACKR_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	t.Setenv("STACKR_KEY", "sk-env")
	if code, _, errw := cli(t, "login", srv.URL); code != 0 || auth != "Bearer sk-env" {
		t.Errorf("login = %d %s, sent %q", code, errw, auth)
	}
}

// STACKR_KEY, STACKR_SERVER and STACKR_ORG alone authenticate: no login, no
// config file written.
func TestEnvAuthenticatesWithoutConfig(t *testing.T) {
	var auth, path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		auth, path = req.Header.Get("Authorization"), req.URL.Path
		_, _ = io.WriteString(w, `[]`)
	}))
	t.Cleanup(srv.Close)
	cfg := filepath.Join(t.TempDir(), "config.json")
	t.Setenv("STACKR_CONFIG", cfg)
	t.Setenv("STACKR_KEY", "sk-ci")
	t.Setenv("STACKR_SERVER", srv.URL)
	t.Setenv("STACKR_ORG", "acme")
	if code, _, errw := cli(t, "org", "members", "ls"); code != 0 || auth != "Bearer sk-ci" || path != "/api/v1/orgs/acme/members" {
		t.Errorf("members ls = %d %s, sent %q to %q", code, errw, auth, path)
	}
	if _, err := os.Stat(cfg); err == nil {
		t.Error("the config file was written")
	}
}

// job ls asks for the org's newest 20 unless told; --stack and --env narrow
// it, --admin lists every org's; env create leaves --from-kind
// to the server (branch for the first env, promote after) and asks nothing.
func TestListAndCreateDefaults(t *testing.T) {
	r := fake(t, nil)
	cli(t, "job", "ls")
	cli(t, "job", "ls", "--limit", "0", "--state", "failed")
	cli(t, "job", "ls", "--stack", "shop")
	cli(t, "job", "ls", "--stack", "shop", "--env", "dev")
	cli(t, "job", "ls", "--admin")
	want := []string{
		"GET /api/v1/orgs/acme/jobs?limit=20 ", "GET /api/v1/orgs/acme/jobs?limit=0&state=failed ",
		"GET /api/v1/orgs/acme/stacks/shop/jobs?limit=20 ", "GET /api/v1/orgs/acme/stacks/shop/envs/dev/jobs?limit=20 ",
		"GET /api/v1/admin/jobs?limit=20 ",
	}
	if !slices.Equal(r.reqs, want) {
		t.Errorf("job ls sent %q, want %q", r.reqs, want)
	}
	r = fake(t, nil)
	code, _, errw := cli(t, "env", "create", "prod", "--stack", "shop")
	if w := writes(r); code != 0 || len(r.reqs) != 1 || len(w) != 1 || !strings.Contains(w[0], `"from_kind":""`) {
		t.Errorf("env create = %d %q, sent %q", code, errw, r.reqs)
	}
}

// A multi-line job error (psql output) keeps job ls one row per job; the
// whole error is job get's.
func TestJobLsErrorFirstLine(t *testing.T) {
	fake(t, map[string]string{"/orgs/acme/jobs": `[{"id":"j1","state":"failed","error":"  seed failed\npsql: ERROR: boom\n"}]`})
	_, out, _ := cli(t, "job", "ls")
	if strings.Count(out, "\n") != 1 || !strings.Contains(out, "\tseed failed\t") {
		t.Errorf("job ls = %q, want one row with the first error line", out)
	}
}

// env sync is promote's shape: the plan first, a refusal on blockers, a yes
// before the POST; --tile names the kept tiles and re-reads the plan with
// the rest dropped.
func TestEnvSyncAsks(t *testing.T) {
	serve := func(blockers string) *recorder {
		r := &recorder{}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			b, _ := io.ReadAll(req.Body)
			r.mu.Lock()
			r.reqs = append(r.reqs, req.Method+" "+req.URL.RequestURI()+" "+string(b))
			r.mu.Unlock()
			if !strings.Contains(req.URL.Path, "/sync-plan/") {
				_, _ = io.WriteString(w, `{"id":"j1","state":"queued"}`)
				return
			}
			dropB := strings.Contains(req.URL.Query().Get("drop"), "b")
			_, _ = fmt.Fprintf(w, `{"can_deploy":%t,"plan":{"sig":"s1","changes":[{"kind":"create","tile":"a"}],"blockers":%s,`+
				`"tiles":[{"slug":"a","kind":"image","tag":"new"},{"slug":"b","kind":"image","tag":"new","dropped":%t}]}}`,
				blockers == "[]", blockers, dropB)
		}))
		t.Cleanup(srv.Close)
		useServer(t, srv.URL)
		return r
	}
	at := []string{"env", "sync", "--from", "dev", "--stack", "shop", "--env", "staging", "--no-wait"}
	const plan = "GET /api/v1/orgs/acme/stacks/shop/envs/staging/sync-plan/dev"

	r := serve("[]")
	if code, _, errw := cli(t, slices.Concat([]string{"env", "sync", "--stack", "shop", "--env", "staging"})...); code == 0 || !strings.Contains(errw, "--from") || len(r.reqs) != 0 {
		t.Errorf("sync without --from = %d %q, sent %q", code, errw, r.reqs)
	}
	r = serve("[]")
	if code, _, _ := cli(t, slices.Concat(at, []string{"--dry-run"})...); code != 0 || len(writes(r)) != 0 {
		t.Errorf("sync --dry-run = %d, wrote %q", code, writes(r))
	}
	r = serve(`["tile x is in use"]`)
	if code, _, errw := cli(t, slices.Concat([]string{"-y"}, at)...); code == 0 || !strings.Contains(errw, "blocked") || len(writes(r)) != 0 {
		t.Errorf("sync blocked = %d %q, wrote %q", code, errw, writes(r))
	}
	r = serve("[]")
	if code, _, errw := cli(t, at...); code == 0 || !strings.Contains(errw, "refusing without --yes") || len(writes(r)) != 0 {
		t.Errorf("sync without a yes = %d %q, wrote %q", code, errw, writes(r))
	}
	r = serve("[]")
	if code, _, errw := cli(t, slices.Concat([]string{"-y"}, at)...); code != 0 || len(writes(r)) != 1 ||
		!strings.Contains(writes(r)[0], `/sync/dev {"keep":["a","b"],"sig":"s1"}`) {
		t.Errorf("sync -y = %d %q, wrote %q", code, errw, writes(r))
	}
	r = serve("[]")
	code, _, errw := cli(t, slices.Concat([]string{"-y"}, at, []string{"--tile", "a"})...)
	if w := writes(r); code != 0 || len(w) != 1 || !strings.Contains(w[0], `{"keep":["a"],"sig":"s1"}`) ||
		!slices.Contains(r.reqs, plan+"?drop=b ") {
		t.Errorf("sync --tile a = %d %q, sent %q", code, errw, r.reqs)
	}
	r = serve("[]")
	if code, _, errw := cli(t, slices.Concat([]string{"-y"}, at, []string{"--tile", "zz"})...); code == 0 || !strings.Contains(errw, "no changes for tile zz") || len(writes(r)) != 0 {
		t.Errorf("sync --tile zz = %d %q, wrote %q", code, errw, writes(r))
	}
}

// env sync's printer: an empty plan says so, a blocker-only plan prints no
// empty table, --tile values are trimmed, an unknown --from names the env,
// and the job's "plan:" log lines are not repeated under the table.
func TestEnvSyncOutput(t *testing.T) {
	var planBody string
	var logChunks []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case strings.HasSuffix(req.URL.Path, "/sync-plan/nope"):
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":"Not Found"}`)
		case strings.Contains(req.URL.Path, "/sync-plan/"):
			_, _ = io.WriteString(w, planBody)
		case req.Method == http.MethodPost:
			_, _ = io.WriteString(w, `{"id":"j1","state":"queued"}`)
		default: // the job's event stream
			for i, c := range logChunks {
				b, _ := json.Marshal(map[string]any{"job": map[string]any{"id": "j1", "state": "done"}, "log": c})
				name := "log"
				if i == len(logChunks)-1 {
					name = "end"
				}
				_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, b)
			}
		}
	}))
	t.Cleanup(srv.Close)
	useServer(t, srv.URL)
	at := []string{"env", "sync", "--from", "dev", "--stack", "shop", "--env", "staging"}

	planBody = `{"can_deploy":false,"plan":{"changes":[],"blockers":[]}}`
	if code, out, errw := cli(t, slices.Concat(at, []string{"--dry-run"})...); code != 0 ||
		!strings.Contains(errw+out, "nothing to sync") || strings.Contains(errw+out, "(none)") {
		t.Errorf("empty plan = %d %q %q", code, out, errw)
	}
	planBody = `{"can_deploy":false,"plan":{"changes":[],"blockers":["an environment cannot sync from itself"]}}`
	if _, out, errw := cli(t, slices.Concat(at, []string{"--dry-run"})...); strings.Contains(errw+out, "(none)") ||
		!strings.Contains(errw, "blocker: an environment cannot sync from itself") {
		t.Errorf("blocker-only plan = %q %q", out, errw)
	}

	planBody = `{"can_deploy":true,"plan":{"sig":"s1","changes":[{"kind":"create","tile":"a"}],"blockers":[],` +
		`"tiles":[{"slug":"a","kind":"image","tag":"new"},{"slug":"b","kind":"image","tag":"new"}]}}`
	if code, _, errw := cli(t, slices.Concat(at, []string{"--dry-run", "--tile", "a, b"})...); code != 0 {
		t.Errorf("--tile \"a, b\" = %d %q", code, errw)
	}

	// the plan line is split across two chunks; the other lines stay
	logChunks = []string{"plan: create a -> ima", "ge\nreleased a\n", "plan: delete b\nsync: done\n"}
	code, out, errw := cli(t, slices.Concat([]string{"-y"}, at)...)
	if code != 0 || strings.Contains(out, "plan:") || !strings.Contains(out, "released a\n") {
		t.Errorf("sync -y log = %d %q %q", code, out, errw)
	}

	if code, _, errw := cli(t, "env", "sync", "--from", "nope", "--stack", "shop", "--env", "staging"); code == 0 || !strings.Contains(errw, `no env "nope" in shop`) {
		t.Errorf("unknown --from = %d %q", code, errw)
	}
}

// An empty, unblocked plan prints that nothing changes and posts nothing.
func TestPromoteEmptyPlan(t *testing.T) {
	r := fake(t, map[string]string{
		"/releases": `[{"id":"r7","number":7}]`,
		"/plan/r7":  `{"can_deploy":true,"plan":{"changes":[]}}`,
	})
	code, _, errw := cli(t, "-y", "promote", "7", "--stack", "shop", "--env", "prod")
	if code != 0 || errw != "nothing to change: prod already runs release 7\n" || len(writes(r)) != 0 {
		t.Errorf("empty promote = %d %q, writes %v", code, errw, writes(r))
	}
}

// An unsettled env (a stopped rollout, or a pointer on another release) has
// work with no plan rows: the CLI asks and posts the promote.
func TestPromoteUnsettledEmptyPlanPosts(t *testing.T) {
	r := fake(t, map[string]string{
		"/releases": `[{"id":"r7","number":7}]`,
		"/plan/r7":  `{"can_deploy":true,"plan":{"changes":[],"unsettled":true}}`,
	})
	code, _, errw := cli(t, "-y", "promote", "7", "--stack", "shop", "--env", "prod")
	if code != 0 || strings.Contains(errw, "nothing to change") || len(writes(r)) != 1 {
		t.Errorf("unsettled promote = %d %q, writes %v", code, errw, writes(r))
	}
}

// params get and rm suggest the closest name; rm sends no DELETE for a typo.
func TestParamsDidYouMean(t *testing.T) {
	r := fake(t, map[string]string{"/params": `[{"collection":"app","name":"mode","kind":"param","value":"x"}]`})
	if code, _, errw := cli(t, "params", "get", "app.mdoe", "--stack", "shop", "--env", "dev"); code == 0 || !strings.Contains(errw, "did you mean app.mode?") {
		t.Errorf("params get typo = %d %q", code, errw)
	}
	if code, _, errw := cli(t, "-y", "params", "rm", "app.mdoe", "--stack", "shop", "--env", "dev"); code == 0 ||
		!strings.Contains(errw, "did you mean app.mode?") || len(writes(r)) != 0 {
		t.Errorf("params rm typo = %d %q, writes %v", code, errw, writes(r))
	}
}

// params rm names the tiles it redeploys.
func TestParamsRmNamesRedeploys(t *testing.T) {
	fake(t, map[string]string{
		"/params":          `[{"collection":"app","name":"mode","kind":"param","value":"x"}]`,
		"/params/app/mode": `[{"env":"dev","tile":"web","job":"j1"}]`,
	})
	code, _, errw := cli(t, "-y", "params", "rm", "app.mode", "--stack", "shop", "--env", "dev")
	if code != 0 || errw != "redeploying web (dev): stkr job log j1 --follow\n" {
		t.Errorf("params rm = %d %q, want the redeploy named", code, errw)
	}
}

// A positional name's field error prints without its field prefix.
func TestBlankNameError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = io.WriteString(w, `{"error":"name: Give the stack a name.","field":"name"}`)
	}))
	t.Cleanup(srv.Close)
	useServer(t, srv.URL)
	if code, _, errw := cli(t, "stack", "create", ""); code == 0 || errw != "error: Give the stack a name.\n" {
		t.Errorf("stack create \"\" = %d %q", code, errw)
	}
}

// The journey verbs show an example in --help.
func TestPromoteHelpExample(t *testing.T) {
	if code, out, _ := cli(t, "promote", "--help"); code != 0 || !strings.Contains(out, "stkr promote 7") {
		t.Errorf("promote --help = %d %q, want an example", code, out)
	}
}

// ssh needs a terminal and refuses --json; neither reaches the server.
func TestSSHNeedsTerminal(t *testing.T) {
	r := &recorder{}
	r.serve(t)
	for _, args := range [][]string{
		{"ssh", "api", "--stack", "shop", "--env", "dev"},
		{"tile", "ssh", "api", "--stack", "shop", "--env", "dev", "--json"},
	} {
		code, _, errw := cli(t, args...)
		if code != 2 || !strings.Contains(errw, "ssh") || len(r.reqs) != 0 {
			t.Errorf("%v = %d %q, sent %q; want exit 2 and no request", args, code, errw, r.reqs)
		}
	}
	if _, _, errw := cli(t, "ssh", "api", "--stack", "shop", "--env", "dev"); !strings.Contains(errw, "stkr tile exec") {
		t.Errorf("no-tty message = %q, want the tile exec pointer", errw)
	}
}

// key add sends the ceiling and stack only when asked; key ls shows both.
func TestKeyAddRoleAndStack(t *testing.T) {
	r := fake(t, map[string]string{"/keys": `{"token":"tok","key":{"id":"k1"}}`, "/me/keys": `[{"id":"k1","name":"ci","level":"viewer","stack":"shop"}]`})
	if code, _, errw := cli(t, "key", "create", "ci", "--role", "viewer", "--stack", "shop"); code != 0 {
		t.Fatalf("key create = %d %s", code, errw)
	}
	if w := writes(r); len(w) != 1 || !strings.HasSuffix(w[0], `/keys {"level":"viewer","name":"ci","stack":"shop"}`) {
		t.Errorf("sent %q", w)
	}
	if code, out, _ := cli(t, "key", "ls"); code != 0 || !strings.Contains(out, "viewer") || !strings.Contains(out, "shop") {
		t.Errorf("key ls = %d %q", code, out)
	}
	r.reqs = nil
	cli(t, "key", "add", "plain")
	if w := writes(r); len(w) != 1 || strings.Contains(w[0], "level") {
		t.Errorf("plain add sent %q", w)
	}
}

// promote --remove ticks an optional row of the plan: the key is posted, a
// key outside the plan is refused before anything is sent.
func TestPromoteRemove(t *testing.T) {
	at := []string{"-y", "promote", "7", "--stack", "shop", "--env", "prod", "--no-wait"}
	answers := map[string]string{
		"/releases":   `[{"id":"r7","number":7}]`,
		"/plan/r7":    `{"can_deploy":true,"plan":{"changes":[{"kind":"param","tile":"app","field":"pw","key":"param:app.pw","optional":true}]}}`,
		"/promote/r7": `{"id":"j1","state":"queued"}`,
	}
	r := fake(t, answers)
	code, _, errw := cli(t, append(at, "--remove", "param:app.pw")...)
	if w := writes(r); code != 0 || len(w) != 1 || !strings.Contains(w[0], `{"ticked":["param:app.pw"]}`) ||
		!strings.Contains(errw, "param:app.pw") {
		t.Errorf("--remove = %d %q, writes %v", code, errw, w)
	}
	r = fake(t, answers)
	if code, _, _ = cli(t, append(at, "--remove", "param:nope")...); code == 0 || len(writes(r)) != 0 {
		t.Errorf("a key outside the plan = %d, writes %v", code, writes(r))
	}
}

// key rotate saves the new secret when the rotated key is the stored one
// (a 401 on /me says so for a --with-key login) and prints it otherwise.
func TestKeyRotate(t *testing.T) {
	var dead atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/rotate"):
			dead.Store(true)
			_, _ = io.WriteString(w, `{"token":"newtok","key":{"id":"k1"}}`)
		case r.URL.Path == "/api/v1/me/keys":
			_, _ = io.WriteString(w, `[{"id":"k1","name":"ci"}]`)
		case dead.Load():
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":"no"}`)
		default:
			_, _ = io.WriteString(w, `{}`)
		}
	}))
	t.Cleanup(srv.Close)
	useServer(t, srv.URL)
	code, out, errw := cli(t, "key", "rotate", "ci", "-y")
	if code != 0 || strings.Contains(out+errw, "newtok") || !strings.Contains(errw+out, "saved") {
		t.Fatalf("own key: %d %q %q", code, out, errw)
	}
	b, _ := os.ReadFile(os.Getenv("STACKR_CONFIG"))
	if !strings.Contains(string(b), `"newtok"`) {
		t.Errorf("config not updated: %s", b)
	}
	// the stored login is a different key (id k2): print, do not store
	cfg, _ := json.Marshal(config{Server: srv.URL, Key: "k", KeyID: "k2", Org: "acme"})
	_ = os.WriteFile(os.Getenv("STACKR_CONFIG"), cfg, 0o600)
	code, out, errw = cli(t, "key", "rotate", "ci", "-y")
	if code != 0 || !strings.Contains(out+errw, "newtok") {
		t.Fatalf("other key: %d %q %q", code, out, errw)
	}
	if b, _ := os.ReadFile(os.Getenv("STACKR_CONFIG")); strings.Contains(string(b), "newtok") {
		t.Errorf("config changed: %s", b)
	}
}

// tile restore and accept-restore wait on the job through the org's job
// events route and report its end; --no-wait only prints it.
func TestTileRestoreAndPromoteFollowTheirJob(t *testing.T) {
	var mu sync.Mutex
	var reqs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		reqs = append(reqs, req.Method+" "+req.URL.Path)
		mu.Unlock()
		switch {
		case strings.HasSuffix(req.URL.Path, "/events"):
			if a := req.Header.Get("Accept"); a != "text/event-stream" { // else the server cuts the stream at its timeout
				t.Errorf("events Accept = %q, want text/event-stream", a)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: end\ndata: {\"job\":{\"id\":\"j1\",\"state\":\"done\"},\"log\":\"replayed\\n\"}\n\n")
		case strings.HasSuffix(req.URL.Path, "/restore"):
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{"tile":{"slug":"pg-restored"},"job":{"id":"j1","kind":"restore-instance","state":"queued"}}`)
		default:
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{"id":"j1","kind":"promote-restore","state":"queued"}`)
		}
	}))
	t.Cleanup(srv.Close)
	useServer(t, srv.URL)
	at := []string{"--stack", "shop", "--env", "dev"}
	for _, args := range [][]string{
		{"operated", "restore", "pg", "--at", "latest"},
		{"operated", "accept-restore", "pg-restored", "--yes"},
	} {
		reqs = nil
		code, out, errw := cli(t, append(args, at...)...)
		if code != 0 || !strings.Contains(out, "replayed") || !strings.Contains(out, ": done") {
			t.Errorf("%v = %d out %q err %q", args, code, out, errw)
		}
		if got := reqs[len(reqs)-1]; got != "GET /api/v1/orgs/acme/jobs/j1/events" {
			t.Errorf("%v last request %q, want the org job's events", args, got)
		}
	}
}

// db upgrade sends the major (and --check for a dry run, with no question
// asked), waits on the job and prints the dry run's answer; rollback-upgrade
// asks first. A move without --to is a usage error.
func TestOperatedUpgradeAndRollback(t *testing.T) {
	var mu sync.Mutex
	var reqs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		mu.Lock()
		reqs = append(reqs, req.Method+" "+req.URL.Path+" "+strings.TrimSpace(string(b)))
		mu.Unlock()
		switch {
		case strings.HasSuffix(req.URL.Path, "/events"):
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: end\ndata: {\"job\":{\"id\":\"j1\",\"state\":\"done\"},\"log\":\"ok\\n\"}\n\n")
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/version"):
			_, _ = io.WriteString(w, `{"major":17,"check":{"to":18,"ok":true,"detail":"postgres 18 can take this data"}}`)
		case req.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"id":"t1","slug":"pg"}`)
		default:
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{"id":"j1","kind":"pg-upgrade","state":"queued"}`)
		}
	}))
	t.Cleanup(srv.Close)
	useServer(t, srv.URL)
	at := []string{"--stack", "shop", "--env", "dev"}
	code, out, errw := cli(t, append([]string{"operated", "upgrade", "pg", "--to", "18", "--check"}, at...)...)
	if code != 0 || !strings.Contains(out, "can take this data") && !strings.Contains(errw, "can take this data") {
		t.Errorf("check = %d out %q err %q", code, out, errw)
	}
	if !slices.ContainsFunc(reqs, func(r string) bool { return strings.HasSuffix(r, `/upgrade {"check":true,"to":18}`) }) {
		t.Errorf("requests = %v", reqs)
	}
	if code, _, _ := cli(t, append([]string{"operated", "upgrade", "pg"}, at...)...); code != 2 {
		t.Errorf("no --to = %d, want a usage error", code)
	}
	reqs = nil
	if code, out, errw := cli(t, append([]string{"operated", "rollback-upgrade", "pg", "--yes"}, at...)...); code != 0 || !strings.Contains(out, "ok") {
		t.Errorf("rollback = %d out %q err %q", code, out, errw)
	}
	if !slices.ContainsFunc(reqs, func(r string) bool { return strings.Contains(r, "POST ") && strings.Contains(r, "/rollback-upgrade") }) {
		t.Errorf("requests = %v", reqs)
	}
}

// A plan with moves stops without --move and names the flag; -y never implies
// it; --move sends exactly the paths it printed, with the warning shown.
func TestPromoteMoves(t *testing.T) {
	answers := map[string]string{
		"/releases": `[{"id":"r7","number":7}]`,
		"/plan/r7": `{"can_deploy":false,"plan":{"changes":[],"blockers":["shop/prod moves to eu-prod"],"move_blockers":["shop/prod moves to eu-prod"],` +
			`"moves":[{"path":"shop/prod","mark":"abc123","from":"default","to":"eu-prod","downtime":"about 20 s","volumes":2,"bytes":1073741824,"warnings":["prod mounts /srv/media, which is not copied"]}]}}`,
		"/promote/r7":      `{"id":"j1","state":"queued"}`,
		"/promote-move/r7": `{"state":"promoting","envs":[{"path":"shop/prod","target":"eu-prod","state":"done"}]}`,
	}
	r := fake(t, answers)
	code, _, errw := cli(t, "-y", "promote", "7", "--stack", "shop", "--env", "prod", "--no-wait")
	if code == 0 || !strings.Contains(errw, "--move") || len(writes(r)) != 0 || strings.Contains(errw, "blocker:") {
		t.Errorf("-y without --move = %d %q, writes %v", code, errw, writes(r))
	}
	r = fake(t, answers)
	code, out, errw := cli(t, "-y", "promote", "7", "--stack", "shop", "--env", "prod", "--move", "--no-wait")
	if w := writes(r); code != 0 || len(w) != 1 || !strings.Contains(w[0], `"move":["shop/prod@abc123"]`) ||
		!strings.Contains(out, "stops for about 20 s") || !strings.Contains(errw, "not copied") {
		t.Errorf("--move = %d out %q err %q, writes %v", code, out, errw, w)
	}
}

// move --retry posts the retry; --start-old-copy asks for the slug, and -y
// does not answer it.
func TestMoveWaysOut(t *testing.T) {
	r := fake(t, map[string]string{
		"/move/retry":     `{"id":"j1","state":"queued"}`,
		"/move/copy-back": `{"held":true,"since":"2026-12-17T09:00:00Z"}`,
		"/move/old-copy":  `{"id":"j2","state":"queued"}`,
	})
	at := []string{"move", "--stack", "shop", "--env", "prod", "--no-wait"}
	if code, _, errw := cli(t, append(at, "--retry")...); code != 0 || len(writes(r)) != 1 {
		t.Errorf("--retry = %d %q, writes %v", code, errw, writes(r))
	}
	r = fake(t, map[string]string{"/move/copy-back": `{"held":true,"since":"2026-12-17T09:00:00Z"}`, "/move/old-copy": `{"id":"j2"}`})
	if code, _, _ := cli(t, append([]string{"-y"}, append(at, "--start-old-copy")...)...); code == 0 || len(writes(r)) != 0 {
		t.Errorf("-y answered the slug: %d, writes %v", code, writes(r))
	}
	r = fake(t, map[string]string{"/move/copy-back": `{"held":true,"since":"2026-12-17T09:00:00Z"}`, "/move/old-copy": `{"id":"j2"}`})
	if code, out, errw := cli(t, append(at, "--start-old-copy", "--confirm", "prod")...); code != 0 || len(writes(r)) != 1 ||
		!strings.Contains(out+errw, "2026-12-17") || !strings.Contains(writes(r)[0], `"confirm":"prod"`) {
		t.Errorf("--start-old-copy = %d %q %q, writes %v", code, out, errw, writes(r))
	}
}

// A move that failed after another finished says so, and the plain
// "run it again" way out.
func TestPromoteMovesPartialFailure(t *testing.T) {
	r := fake(t, map[string]string{
		"/releases": `[{"id":"r7","number":7}]`,
		"/plan/r7": `{"can_deploy":false,"plan":{"changes":[],"blockers":["x"],"move_blockers":["x"],` +
			`"moves":[{"path":"shop/dev","mark":"d1","from":"default","to":"eu-prod","downtime":"about 5 s","volumes":1,"bytes":1},{"path":"shop/prod","mark":"p1","from":"default","to":"eu-prod","downtime":"about 5 s","volumes":1,"bytes":1}]}}`,
		"/promote/r7": `{"id":"j1","state":"queued"}`,
		"/promote-move/r7": `{"state":"failed","failed":"shop/prod","reason":"The disk is full.","envs":[` +
			`{"path":"shop/dev","target":"eu-prod","state":"done"},{"path":"shop/prod","target":"eu-prod","state":"failed"}]}`,
	})
	code, _, errw := cli(t, "-y", "promote", "7", "--stack", "shop", "--env", "prod", "--move")
	if code == 0 || !strings.Contains(errw, "shop/prod did not move, so nothing was promoted: The disk is full.") ||
		!strings.Contains(errw, "shop/dev already moved and runs on eu-prod.") || len(writes(r)) != 1 {
		t.Errorf("partial failure = %d %q", code, errw)
	}
	fake(t, map[string]string{ // no env to name: the reason alone
		"/releases": `[{"id":"r7","number":7}]`,
		"/plan/r7": `{"can_deploy":false,"plan":{"changes":[],"blockers":["x"],"move_blockers":["x"],` +
			`"moves":[{"path":"shop/dev","mark":"d1","from":"default","to":"eu-prod","downtime":"about 5 s","volumes":1,"bytes":1}]}}`,
		"/promote/r7":      `{"id":"j1","state":"queued"}`,
		"/promote-move/r7": `{"state":"failed","reason":"The image is gone.","envs":[]}`,
	})
	if code, _, errw := cli(t, "-y", "promote", "7", "--stack", "shop", "--env", "prod", "--move"); code == 0 ||
		!strings.Contains(errw, "the promote failed: The image is gone.") || strings.Contains(errw, "(none)") {
		t.Errorf("failure without an env = %d %q", code, errw)
	}
}

// A copy back that stopped is not retried by promoting again: the way out
// is stkr move --retry.
func TestPromoteMovesStoppedCopyBackSaysMoveRetry(t *testing.T) {
	fake(t, map[string]string{
		"/releases": `[{"id":"r7","number":7}]`,
		"/plan/r7": `{"can_deploy":false,"plan":{"changes":[],"blockers":["x"],"move_blockers":["x"],` +
			`"moves":[{"path":"shop/prod","mark":"p1","from":"default","to":"eu-prod","downtime":"about 5 s","volumes":1,"bytes":1}]}}`,
		"/promote/r7":      `{"id":"j1","state":"queued"}`,
		"/promote-move/r7": `{"state":"failed","failed":"shop/prod","reason":"The node did not answer.","envs":[{"path":"shop/prod","target":"eu-prod","state":"stopped"}]}`,
	})
	code, _, errw := cli(t, "-y", "promote", "7", "--stack", "shop", "--env", "prod", "--move")
	if code == 0 || !strings.Contains(errw, "stkr move --stack shop --env prod --retry") || strings.Contains(errw, "same command again") {
		t.Errorf("stopped copy back = %d %q", code, errw)
	}
}

// A 404 from the move status (a newer promote of the env, or no move job) is
// no failure: the promote is followed by its job id.
func TestPromoteMovesFollowsTheJobWhenStatusIsGone(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		p := req.URL.Path
		switch {
		case strings.HasSuffix(p, "/releases"):
			_, _ = io.WriteString(w, `[{"id":"r7","number":7}]`)
		case strings.HasSuffix(p, "/plan/r7"):
			_, _ = io.WriteString(w, `{"can_deploy":false,"plan":{"changes":[],"blockers":["x"],"move_blockers":["x"],`+
				`"moves":[{"path":"shop/prod","mark":"abc123","from":"default","to":"eu-prod","downtime":"about 5 s","volumes":1,"bytes":1}]}}`)
		case strings.HasSuffix(p, "/promote-move/r7"):
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":"Not Found"}`)
		case strings.HasSuffix(p, "/events"):
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: end\ndata: {\"job\":{\"id\":\"j1\",\"state\":\"done\"},\"log\":\"promoted\\n\"}\n\n")
		default:
			_, _ = io.WriteString(w, `{"id":"j1","kind":"promote","state":"queued"}`)
		}
	}))
	t.Cleanup(srv.Close)
	useServer(t, srv.URL)
	code, out, errw := cli(t, "-y", "promote", "7", "--stack", "shop", "--env", "prod", "--move")
	if code != 0 || !strings.Contains(out, "promoted") {
		t.Errorf("promote = %d out %q err %q", code, out, errw)
	}
}
