package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

const opReviewJSON = `{"name":"tinykv","label":"TinyKV","description":"A small key value store.","version":"1.0.0",` +
	`"image":"docker.io/example/tinykv:1.0.0","pinned":"docker.io/example/tinykv@sha256:aa","digest":"sha256:aa",` +
	`"port":6390,"volumes":["/data"],"env":[{"name":"TZ","value":"UTC"}],"restart":"unless-stopped",` +
	`"start":null,"actions":[` +
	`{"name":"ready","script":"exec tinykv-ping\n","timeout_seconds":5,"password":""},` +
	`{"name":"grant_ensure","command":["tinykv-op","grant-ensure"],"timeout_seconds":30,"password":"stdin"}],` +
	`"outputs":[{"name":"url","template":"tinykv://{user}:{password}@{host}:{port}/{slot}","secret":true}],` +
	`"slices":{"noun":"database","numbered":true,"first":1,"last":63},"warnings":["The action restored puts the password on a command line, where other programs on the machine can read it."],` +
	`"source":"cli","hash":"abc123","yaml":"contract: 1\nname: tinykv\n","current_revision":0,"changes":[]}`

// opsrv answers the review and import calls, and records every request.
func opsrv(t *testing.T, removeStatus int, removeBody string) *recorder {
	t.Helper()
	r := &recorder{}
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		mu.Lock()
		r.reqs = append(r.reqs, req.Method+" "+req.URL.RequestURI()+" "+string(b))
		mu.Unlock()
		switch {
		case req.Method == http.MethodPost && req.URL.Path == "/api/v1/admin/operators/review":
			_, _ = io.WriteString(w, opReviewJSON)
		case req.Method == http.MethodPost && req.URL.Path == "/api/v1/admin/operators":
			_, _ = io.WriteString(w, `{"name":"tinykv","label":"TinyKV","version":"1.0.0","revision":1,"all_orgs":false,"org_ids":[]}`)
		case req.Method == http.MethodGet && req.URL.Path == "/api/v1/admin/operators/tinykv":
			shown := ""
			if req.URL.RawQuery == "revision=1" {
				shown = `,"shown":` + opReviewJSON
			}
			_, _ = io.WriteString(w, `{"name":"tinykv","label":"TinyKV","version":"1.0.0","revision":1,"all_orgs":false,"org_ids":["o1"],"org_slugs":["acme"],`+
				`"current":`+opReviewJSON+shown+
				`,"revisions":[{"id":"r1","number":1,"version":"1.0.0","digest":"sha256:aa","source":"cli","approved_by":"u1","approved_by_name":"Dana","uses":1,"current":true}],`+
				`"users":[{"path":"acme:shop:dev:pg","revision":1}]}`)
		case req.Method == http.MethodDelete:
			w.WriteHeader(removeStatus)
			_, _ = io.WriteString(w, removeBody)
		default:
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(srv.Close)
	useServer(t, srv.URL)
	return r
}

func opFile(t *testing.T, text string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "tinykv.yml")
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// Import shows the whole review as text, asks, and imports what was reviewed.
func TestOperatorImportConfirmYes(t *testing.T) {
	r := opsrv(t, http.StatusNoContent, "")
	var out, errw strings.Builder
	code := run(context.Background(), []string{"server", "operators", "import", opFile(t, "contract: 1\n")},
		strings.NewReader("y\n"), &out, &errw, true)
	if code != 0 {
		t.Fatalf("import = %d %s", code, errw.String())
	}
	for _, s := range []string{
		"TinyKV 1.0.0 (tinykv)", "image: docker.io/example/tinykv:1.0.0", "pinned to: docker.io/example/tinykv@sha256:aa",
		"env:", "TZ=UTC", "ready (script, 5 s):", "exec tinykv-ping", "grant_ensure (command, 30 s, password in stdin):",
		"tinykv-op grant-ensure", "output url: tinykv://{user}:{password}@{host}:{port}/{slot} (secret)",
		"slices: database, slots 1 to 63", "warning: The action restored", "hash: abc123", "from the CLI",
	} {
		if !strings.Contains(out.String()+errw.String(), s) {
			t.Errorf("review lacks %q:\n%s%s", s, out.String(), errw.String())
		}
	}
	if strings.Contains(out.String(), "file:") || strings.Contains(out.String(), "contract: 1") {
		t.Errorf("review prints the file a second time:\n%s", out.String())
	}
	if strings.HasPrefix(strings.TrimSpace(out.String()), "{") {
		t.Errorf("review printed as JSON:\n%s", out.String())
	}
	if len(r.reqs) != 2 {
		t.Fatalf("requests = %q", r.reqs)
	}
	if !strings.HasPrefix(r.reqs[0], "POST /api/v1/admin/operators/review ") || !strings.Contains(r.reqs[0], `"yaml":"contract: 1\n"`) || !strings.Contains(r.reqs[0], `"source":"cli"`) {
		t.Fatalf("review request = %s", r.reqs[0])
	}
	if !strings.HasPrefix(r.reqs[1], "POST /api/v1/admin/operators ") || !strings.Contains(r.reqs[1], `"hash":"abc123"`) ||
		!strings.Contains(r.reqs[1], `"digest":"sha256:aa"`) || !strings.Contains(r.reqs[1], `"update":false`) {
		t.Fatalf("import request = %s", r.reqs[1])
	}
}

// Answering no stops before anything is imported.
func TestOperatorImportConfirmNo(t *testing.T) {
	r := opsrv(t, http.StatusNoContent, "")
	var out, errw strings.Builder
	code := run(context.Background(), []string{"server", "operators", "import", opFile(t, "contract: 1\n")},
		strings.NewReader("n\n"), &out, &errw, true)
	if code == 0 {
		t.Fatalf("import answered no = 0")
	}
	for _, q := range r.reqs {
		if strings.HasPrefix(q, "POST /api/v1/admin/operators ") {
			t.Fatalf("import sent after no: %s", q)
		}
	}
}

// A link is sent to the server, which reads it; the CLI does not fetch it.
func TestOperatorImportLinkIsSent(t *testing.T) {
	r := opsrv(t, http.StatusNoContent, "")
	var out, errw strings.Builder
	code := run(context.Background(), []string{"server", "operators", "import", "https://example.com/tinykv.yml", "--yes"},
		strings.NewReader(""), &out, &errw, false)
	if code != 0 {
		t.Fatalf("import by link = %d %s", code, errw.String())
	}
	if want := `POST /api/v1/admin/operators/review {"link":"https://example.com/tinykv.yml"}`; r.reqs[0] != want {
		t.Fatalf("review request = %s, want %s", r.reqs[0], want)
	}
}

// An update sends back the revision the review said runs now.
func TestOperatorUpdateSendsCurrentRevision(t *testing.T) {
	review := strings.Replace(opReviewJSON, `"current_revision":0`, `"current_revision":2`, 1)
	r := &recorder{}
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		mu.Lock()
		r.reqs = append(r.reqs, req.Method+" "+req.URL.RequestURI()+" "+string(b))
		mu.Unlock()
		if req.URL.Path == "/api/v1/admin/operators/review" {
			_, _ = io.WriteString(w, review)
			return
		}
		_, _ = io.WriteString(w, `{"name":"tinykv","label":"TinyKV","version":"1.0.0","revision":3,"all_orgs":false,"org_ids":[]}`)
	}))
	t.Cleanup(srv.Close)
	useServer(t, srv.URL)
	var out, errw strings.Builder
	code := run(context.Background(), []string{"server", "operators", "update", opFile(t, "contract: 1\n")},
		strings.NewReader("y\n"), &out, &errw, true)
	if code != 0 {
		t.Fatalf("update = %d %s", code, errw.String())
	}
	if len(r.reqs) != 2 || !strings.Contains(r.reqs[1], `"current_revision":2`) || !strings.Contains(r.reqs[1], `"update":true`) {
		t.Fatalf("update request = %q", r.reqs)
	}
}

func TestOperatorShowText(t *testing.T) {
	r := opsrv(t, http.StatusNoContent, "")
	var out, errw strings.Builder
	code := run(context.Background(), []string{"server", "operators", "show", "tinykv", "--revision", "1"}, strings.NewReader(""), &out, &errw, false)
	if code != 0 {
		t.Fatalf("show = %d %s", code, errw.String())
	}
	if len(r.reqs) != 1 || r.reqs[0] != "GET /api/v1/admin/operators/tinykv?revision=1 " {
		t.Fatalf("requests = %q", r.reqs)
	}
	for _, s := range []string{
		"tinykv (TinyKV) 1.0.0, revision 1", "shared with orgs: acme", "revision 1: 1.0.0 from the CLI, approved by Dana, 1 in use, runs now",
		"used by acme:shop:dev:pg on revision 1", "ready (script, 5 s):", "exec tinykv-ping", "tinykv-op grant-ensure",
		"output url: tinykv://{user}:{password}@{host}:{port}/{slot} (secret)",
	} {
		if !strings.Contains(out.String(), s) {
			t.Errorf("show lacks %q:\n%s", s, out.String())
		}
	}
	if strings.Contains(out.String(), "file:") {
		t.Errorf("show prints the file a second time:\n%s", out.String())
	}
}

// Removing an operator an instance runs is refused, and the reason names it.
func TestOperatorRemoveRefused(t *testing.T) {
	r := opsrv(t, http.StatusConflict, `{"error":"tinykv is still run by acme:shop:dev:pg. Remove those first."}`)
	var out, errw strings.Builder
	code := run(context.Background(), []string{"server", "operators", "remove", "tinykv"}, strings.NewReader("y\n"), &out, &errw, true)
	if code != 1 {
		t.Fatalf("remove = %d, want 1", code)
	}
	if !strings.Contains(errw.String(), "tinykv is still run by acme:shop:dev:pg. Remove those first.") {
		t.Fatalf("remove message = %q", errw.String())
	}
	if len(r.reqs) != 1 || r.reqs[0] != "DELETE /api/v1/admin/operators/tinykv " {
		t.Fatalf("requests = %q", r.reqs)
	}
}

// Text from a file or an admin never moves the cursor or reorders what is read:
// control characters and bidirectional marks go, line breaks and tabs stay.
func TestShowTextDropsUnprintable(t *testing.T) {
	got := showText("echo \x1b[31mred\x1b[0m\r\n\tnext\x07 a\u202eb\u200e\u2066c")
	if got != "echo [31mred[0m\n\tnext abc" {
		t.Fatalf("showText = %q", got)
	}
}

// The CLI review and show print slots, the note to users and quoted commands the
// way the panel does; slot 0 is a slot.
func TestOperatorFileText(t *testing.T) {
	var b strings.Builder
	a := &app{out: &b, errw: &b}
	a.sayOperatorFile(map[string]any{
		"name": "tinykv", "label": "TinyKV", "version": "1.0.0", "image": "docker.io/example/tinykv:1.0.0",
		"pinned": "docker.io/example/tinykv@sha256:aa", "port": 6390, "hash": "h", "source": "cli",
		"slices": map[string]any{"noun": "database", "note": "Slices are per tenant.", "numbered": true, "first": 0, "last": 0},
		"actions": []any{map[string]any{
			"name": "grant_ensure", "command": []any{"tool", "a b", "", `say "hi"`}, "timeout_seconds": 30, "password": "stdin",
		}},
	})
	for _, want := range []string{
		"  slices: database, slots 0 to 0", "  Note to users: Slices are per tenant.",
		`      tool "a b" "" "say \"hi\""`,
	} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("file text lacks %q:\n%s", want, b.String())
		}
	}
	b.Reset()
	a.sayOperatorFile(map[string]any{"name": "tinykv", "slices": map[string]any{"noun": "database"}})
	if !strings.Contains(b.String(), "  slices: database, no slot numbers") {
		t.Errorf("no numbers text:\n%s", b.String())
	}
}

// A refused file is worded as the file: a field is named as the API named it,
// never as a flag, and a refusal about the whole file is its reason alone.
func TestOperatorRefusalWording(t *testing.T) {
	tests := []struct {
		body, want string
	}{
		{`{"error":"volumes: list at least one volume","status":400,"field":"volumes"}`,
			"error: volumes: list at least one volume"},
		{`{"error":"yaml: Give the operator file or a link to it.","status":400,"field":"yaml"}`,
			"error: Give the operator file or a link to it."},
		{`{"error":"the YAML is wrong","status":400}`, "error: the YAML is wrong"},
	}
	for _, tc := range tests {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, tc.body)
		}))
		useServer(t, srv.URL)
		var out, errw strings.Builder
		code := run(context.Background(), []string{"server", "operators", "import", opFile(t, "name: tinykv\n")}, strings.NewReader(""), &out, &errw, false)
		srv.Close()
		if code == 0 {
			t.Fatalf("import of a refused file = 0")
		}
		got := strings.TrimSpace(errw.String())
		if got != tc.want || strings.Contains(got, "--") {
			t.Errorf("error = %q, want %q", got, tc.want)
		}
	}
}
