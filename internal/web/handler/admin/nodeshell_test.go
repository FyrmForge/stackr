package admin_test

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/FyrmForge/hamr/pkg/auth"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/web/webtest"
)

const shellPW = "correct horse battery"

// shellAdmin is an admin with a real password and no password row in the log,
// so the cooling off rule does not hold the shell.
func shellAdmin(t *testing.T, s *webtest.Site) string {
	t.Helper()
	uid := s.User(t, "root@x.test", true)
	hash, err := auth.HashPassword(shellPW)
	if err != nil {
		t.Fatal(err)
	}
	u, err := s.Store.Users.Get(t.Context(), uid)
	if err != nil {
		t.Fatal(err)
	}
	u.PasswordHash = hash
	if err := s.Store.Users.Update(t.Context(), u); err != nil {
		t.Fatal(err)
	}
	return s.Session(t, uid)
}

// setShell writes the node shell switch through the Nodes section form.
func setShell(t *testing.T, s *webtest.Site, root, on string) {
	t.Helper()
	if rec := s.As(t, root, "POST", "/-/admin/settings/nodes", url.Values{"node_shell": {on}}); rec.Code != http.StatusOK {
		t.Fatalf("switch = %d\n%s", rec.Code, rec.Body)
	}
}

// rawPost posts as session (or as the bearer token when set), with the CSRF
// token the webtest helpers send.
func rawPost(t *testing.T, s *webtest.Site, session, token, path string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("POST", path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	req.Header.Set("X-CSRF-Token", "tok")
	req.AddCookie(&http.Cookie{Name: "__Host-csrf", Value: "tok"})
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if session != "" {
		req.AddCookie(&http.Cookie{Name: s.Orch.Sessions().CookieName(), Value: session})
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec
}

// The Shell tab at rest shows the Open shell button, the hint and no terminal.
// The Shell button sits in the node list only while the switch is on.
// Fails first: the shell tab and route do not exist yet (no such tab in the drawer).
func TestNodeShellTabAtRest(t *testing.T) {
	s := webtest.New(t)
	root := shellAdmin(t, s)
	id := s.Worker(t, "w1", "fp")
	base := "/-/admin/nodes/" + id

	setShell(t, s, root, "true")
	body := s.As(t, root, "GET", base+"?tab=shell", nil).Body.String()
	for _, want := range []string{
		`id="node-shell-state-` + id + `"`, "Root shell on this node.", ">Open shell</button>",
		"Long jobs: use systemd-run.", `id="node-shell-term"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("shell tab lacks %q\n%s", want, body)
		}
	}
	if strings.Contains(body, "<term-pane") {
		t.Errorf("shell tab at rest has a terminal\n%s", body)
	}
	if n := strings.Count(body, `id="node-shell"`); n != 1 {
		t.Errorf("node-shell id appears %d times, want 1", n)
	}
	if list := s.As(t, root, "GET", "/-/admin/nodes", nil).Body.String(); !strings.Contains(list, `aria-label="Shell on w1"`) {
		t.Errorf("node list lacks the Shell button\n%s", list)
	}

	setShell(t, s, root, "false")
	body = s.As(t, root, "GET", base+"?tab=shell", nil).Body.String()
	if !strings.Contains(body, "Node shells are off.") || !strings.Contains(body, ">Settings</a>") || strings.Contains(body, ">Open shell</button>") || strings.Contains(body, "systemd-run") {
		t.Errorf("switch off: tab says\n%s", body)
	}
	if list := s.As(t, root, "GET", "/-/admin/nodes", nil).Body.String(); strings.Contains(list, `aria-label="Shell on`) {
		t.Errorf("switch off: node list still has a Shell button")
	}
}

// An offline node says so and offers no Open shell button.
// Fails first: the status row does not exist yet.
func TestNodeShellTabOffline(t *testing.T) {
	s := webtest.New(t)
	root := shellAdmin(t, s)
	id := s.Worker(t, "w1", "fp")
	setShell(t, s, root, "true")
	n, err := s.Store.Nodes.Get(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	n.Status = "offline"
	if err := s.Store.Nodes.Update(t.Context(), n); err != nil {
		t.Fatal(err)
	}
	body := s.As(t, root, "GET", "/-/admin/nodes/"+id+"?tab=shell", nil).Body.String()
	if !strings.Contains(body, `id="node-shell-state-`+id+`"`) || !strings.Contains(body, "The node is offline.") || strings.Contains(body, ">Open shell</button>") {
		t.Errorf("offline tab says\n%s", body)
	}
}

// The POST without the CSRF token is refused, and the row GET answers the row alone.
// Fails first: the route does not exist yet.
func TestNodeShellPostNeedsCSRF(t *testing.T) {
	s := webtest.New(t)
	root := shellAdmin(t, s)
	id := s.Worker(t, "w1", "fp")
	setShell(t, s, root, "true")
	req := httptest.NewRequest("POST", "/-/admin/nodes/"+id+"/shell", strings.NewReader(url.Values{"password": {shellPW}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(&http.Cookie{Name: s.Orch.Sessions().CookieName(), Value: root})
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden && rec.Code != http.StatusBadRequest {
		t.Errorf("post without CSRF = %d, want refused", rec.Code)
	}
}

// A wrong password is a 422 with the field error in the dialog, and no terminal.
// The right password answers a terminal with a ticket, no query in its url,
// and a no-store header.
// Fails first: the POST route does not exist yet.
func TestNodeShellOpen(t *testing.T) {
	s := webtest.New(t)
	root := shellAdmin(t, s)
	id := s.Worker(t, "w1", "fp")
	setShell(t, s, root, "true")
	path := "/-/admin/nodes/" + id + "/shell"

	rec := s.As(t, root, "POST", path, url.Values{"password": {"wrong"}})
	body := rec.Body.String()
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(body, "error-node-shell-dialog-password") || !strings.Contains(body, "<confirm-dialog open") || strings.Contains(body, "<term-pane") {
		t.Fatalf("wrong password = %d\n%s", rec.Code, body)
	}

	rec = s.As(t, root, "POST", path, url.Values{"password": {shellPW}})
	body = rec.Body.String()
	m := regexp.MustCompile(`<term-pane url="([^"]+)" ticket="([^"]+)"`).FindStringSubmatch(body)
	if rec.Code != http.StatusOK || m == nil {
		t.Fatalf("right password = %d, no term-pane\n%s", rec.Code, body)
	}
	if m[1] != "/-/admin/nodes/"+id+"/terminal" || strings.Contains(m[1], "?") {
		t.Errorf("terminal url = %q", m[1])
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
}

// A refusal while a shell is open must not touch the terminal: the answer
// carries no terminal slot, so the page keeps the running one.
// Fails first: the POST route does not exist yet.
func TestNodeShellRefusalKeepsTerminal(t *testing.T) {
	s := webtest.New(t)
	root := shellAdmin(t, s)
	id := s.Worker(t, "w1", "fp")
	setShell(t, s, root, "true")
	rec := s.As(t, root, "POST", "/-/admin/nodes/"+id+"/shell", url.Values{"password": {"wrong"}})
	if strings.Contains(rec.Body.String(), `id="node-shell-term"`) {
		t.Errorf("refusal answers a terminal slot\n%s", rec.Body)
	}
}

// Owners and bearer keys get no shell: 403 for the owner, 401 for a key,
// on the tab and on the POST.
// Fails first: the routes do not exist yet.
func TestNodeShellRefusesOwnerAndKeys(t *testing.T) {
	s := webtest.New(t)
	root := shellAdmin(t, s)
	id := s.Worker(t, "w1", "fp")
	setShell(t, s, root, "true")
	path := "/-/admin/nodes/" + id + "/shell"

	if rec := s.Do(t, "GET", path, nil); rec.Code != http.StatusForbidden {
		t.Errorf("owner GET = %d, want 403", rec.Code)
	}
	if rec := s.Do(t, "POST", path, url.Values{"password": {shellPW}}); rec.Code != http.StatusForbidden {
		t.Errorf("owner POST = %d, want 403", rec.Code)
	}
	token := s.APIKey(t, s.User(t, "robot@x.test", true), "")
	if rec := rawPost(t, s, "", token, path, url.Values{"password": {shellPW}}); rec.Code != http.StatusUnauthorized {
		t.Errorf("key POST = %d, want 401", rec.Code)
	}
	req := httptest.NewRequest("GET", path, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("key GET = %d, want 401", rec.Code)
	}
}

// Neither the password nor the ticket reaches the log output.
// Fails first: the POST route does not exist yet.
func TestNodeShellSecretsStayOutOfLogs(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(prev)

	s := webtest.New(t)
	root := shellAdmin(t, s)
	id := s.Worker(t, "w1", "fp")
	setShell(t, s, root, "true")
	rec := s.As(t, root, "POST", "/-/admin/nodes/"+id+"/shell", url.Values{"password": {shellPW}})
	m := regexp.MustCompile(`ticket="([^"]+)"`).FindStringSubmatch(rec.Body.String())
	if m == nil {
		t.Fatalf("no ticket\n%s", rec.Body)
	}
	if out := buf.String(); strings.Contains(out, shellPW) || strings.Contains(out, m[1]) {
		t.Errorf("log output holds the password or the ticket:\n%s", out)
	}
}

// htmx must never put a page holding a ticket into localStorage.
func TestNodeShellTabKeepsNoHistory(t *testing.T) {
	s := webtest.New(t)
	root := shellAdmin(t, s)
	id := s.Worker(t, "w1", "fp")
	setShell(t, s, root, "true")
	body := s.As(t, root, "GET", "/-/admin/nodes/"+id+"?tab=shell", nil).Body.String()
	if !strings.Contains(body, `hx-history="false"`) {
		t.Errorf("the Shell tab lets htmx keep the page:\n%s", body)
	}
}

// The web routes hand the caller's address and agent to the rows.
func TestNodeShellRowsCarryTheWebCaller(t *testing.T) {
	s := webtest.New(t)
	root := shellAdmin(t, s)
	other := s.User(t, "two@x.test", false)
	setShell(t, s, root, "true")
	if rec := s.As(t, root, "POST", "/-/admin/users/"+other+"/admin?admin=true", url.Values{}); rec.Code != http.StatusOK {
		t.Fatalf("make admin = %d\n%s", rec.Code, rec.Body)
	}
	for _, action := range []string{"node.shell_setting", "user.admin"} {
		es, err := s.Orch.SecurityLog(t.Context(), service.SecurityFilter{Action: action})
		if err != nil {
			t.Fatal(err)
		}
		if len(es) != 1 || es[0].IP == "" {
			t.Errorf("%s rows = %+v, want one with an address", action, es)
		}
	}
}
