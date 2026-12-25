package admin_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FyrmForge/hamr/pkg/auth"
	"github.com/coder/websocket"

	"github.com/FyrmForge/stackr/internal/installspec"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/web/webtest"
)

const shellPW = "correct horse battery"

// shellAdmin is an admin with a real password and no password row in the log,
// so the cooling off rule does not hold the shell.
func shellAdmin(t *testing.T, s *webtest.Site) string {
	t.Helper()
	_, session := shellAdminUser(t, s)
	return session
}

// setShell writes the node shell switch through the Nodes section form.
func setShell(t *testing.T, s *webtest.Site, root, on string) {
	t.Helper()
	if rec := s.As(t, root, "POST", "/-/admin/settings/nodes", url.Values{"node_shell": {on}, "password": {shellPW}}); rec.Code != http.StatusOK {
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
	s := shellSite(t)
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
	s := shellSite(t)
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
	s := shellSite(t)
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
	s := shellSite(t)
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
	s := shellSite(t)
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
	s := shellSite(t)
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

	s := shellSite(t)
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
	s := shellSite(t)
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
	s := shellSite(t)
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

// shellAdminUser is shellAdmin that also returns the user's id.
func shellAdminUser(t *testing.T, s *webtest.Site) (string, string) {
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
	return uid, s.Session(t, uid)
}

// ctlNode is the controller's node: the one node the socket tests can shell
// on, since a worker the fake cannot reach is refused as offline.
func ctlNode(t *testing.T, s *webtest.Site) string {
	t.Helper()
	n, err := s.Store.Nodes.GetByRole(t.Context(), "controller")
	if err != nil {
		t.Fatal(err)
	}
	return n.ID
}

// shellServer serves the site over a real listener, for the websocket.
func shellServer(t *testing.T, s *webtest.Site) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	return srv
}

// dialShell opens the node's terminal socket as session. nil origins sends no
// Origin header at all.
func dialShell(t *testing.T, srv *httptest.Server, s *webtest.Site, session, node string, origins []string) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	hdr := http.Header{}
	hdr.Set("Cookie", s.Orch.Sessions().CookieName()+"="+session)
	for _, o := range origins {
		hdr.Add("Origin", o)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	u := "ws" + strings.TrimPrefix(srv.URL, "http") + "/-/admin/nodes/" + node + "/terminal"
	ws, resp, err := websocket.Dial(ctx, u, &websocket.DialOptions{HTTPHeader: hdr})
	if err == nil {
		t.Cleanup(func() { _ = ws.CloseNow() })
	}
	return ws, resp, err
}

// shellTicket opens the password dialog's answer and returns the ticket.
func shellTicket(t *testing.T, s *webtest.Site, root, node string) string {
	t.Helper()
	rec := s.As(t, root, "POST", "/-/admin/nodes/"+node+"/shell", url.Values{"password": {shellPW}})
	m := regexp.MustCompile(`ticket="([^"]+)"`).FindStringSubmatch(rec.Body.String())
	if m == nil {
		t.Fatalf("no ticket = %d\n%s", rec.Code, rec.Body)
	}
	return m[1]
}

// openFrame is the browser's first frame for a ticket.
func openFrame(t *testing.T, tk string) []byte {
	t.Helper()
	b, err := json.Marshal(map[string]string{"type": "open", "ticket": tk})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func writeFrame(t *testing.T, ws *websocket.Conn, typ websocket.MessageType, b []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := ws.Write(ctx, typ, b); err != nil {
		t.Fatal(err)
	}
}

// syncBuf is a log sink that may be read while goroutines still write to it.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// shellTTY is the far end of the fake's pty, once the shell has started.
func shellTTY(t *testing.T, s *webtest.Site) net.Conn {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var far net.Conn
		s.Docker.Locked(func() { far = s.Docker.TTYServer })
		if far != nil {
			return far
		}
		if time.Now().After(deadline) {
			t.Fatal("the shell never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// readOutput reads terminal bytes until want has come back.
func readOutput(t *testing.T, ws *websocket.Conn, want string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var got strings.Builder
	for !strings.Contains(got.String(), want) {
		typ, b, err := ws.Read(ctx)
		if err != nil {
			t.Fatalf("read output = %v, got %q, want %q", err, got.String(), want)
		}
		if typ == websocket.MessageBinary {
			got.Write(b)
		}
	}
}

// readExit reads to the exit frame and returns its reason ("" when none).
func readExit(t *testing.T, ws *websocket.Conn) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	for {
		typ, b, err := ws.Read(ctx)
		if err != nil {
			t.Fatalf("no exit frame: %v", err)
		}
		if typ != websocket.MessageText {
			continue
		}
		var m struct{ Type, Reason string }
		if json.Unmarshal(b, &m) == nil && m.Type == "exit" {
			return m.Reason
		}
	}
}

// shellRows counts the security rows of one action.
func shellRows(t *testing.T, s *webtest.Site, action string) int {
	t.Helper()
	es, err := s.Orch.SecurityLog(t.Context(), service.SecurityFilter{Action: action})
	if err != nil {
		t.Fatal(err)
	}
	return len(es)
}

// waitRows waits for the rows of one action to reach n: the close row is
// written after the socket ends.
func waitRows(t *testing.T, s *webtest.Site, action string, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for shellRows(t, s, action) != n && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if got := shellRows(t, s, action); got != n {
		t.Errorf("%s rows = %d, want %d", action, got, n)
	}
}

// shellSite is webtest.New with the fake daemon listing what it runs, as a
// daemon does, so a helper that is removed drops out of a List.
func shellSite(t *testing.T) *webtest.Site {
	t.Helper()
	s := webtest.New(t)
	s.Docker.ListRuns = true
	return s
}

// shellHelpers counts the shell helpers the fake daemon lists.
func shellHelpers(t *testing.T, s *webtest.Site) int {
	t.Helper()
	cs, err := s.Docker.List(t.Context(), map[string]string{installspec.LabelRole: "node-shell"})
	if err != nil {
		t.Fatal(err)
	}
	return len(cs)
}

// Origin, cookie and verb are checked before the upgrade: a refused origin is
// an HTTP 403 and no socket.
// Fails first: the terminal route does not exist yet (404).
func TestNodeShellSocketRefusedBeforeUpgrade(t *testing.T) {
	s := shellSite(t)
	root := shellAdmin(t, s)
	id := ctlNode(t, s)
	setShell(t, s, root, "true")
	srv := shellServer(t, s)
	host := strings.TrimPrefix(srv.URL, "http://")
	for name, origins := range map[string][]string{
		"missing": nil,
		"null":    {"null"},
		"host":    {"http://other.test"},
		"scheme":  {"ftp://" + host},
		"doubled": {srv.URL, srv.URL},
	} {
		_, resp, err := dialShell(t, srv, s, root, id, origins)
		if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s origin: err = %v, want a 403 before the upgrade", name, err)
		}
	}
}

// A bearer key is a 401 and the owner a 403, as on the tab and the POST.
// Fails first: the terminal route does not exist yet (404).
func TestNodeShellSocketRefusesKeysAndOwner(t *testing.T) {
	s := shellSite(t)
	root := shellAdmin(t, s)
	id := ctlNode(t, s)
	setShell(t, s, root, "true")
	path := "/-/admin/nodes/" + id + "/terminal"
	if rec := s.Do(t, "GET", path, nil); rec.Code != http.StatusForbidden {
		t.Errorf("owner = %d, want 403", rec.Code)
	}
	token := s.APIKey(t, s.User(t, "robot@x.test", true), "")
	req := httptest.NewRequest("GET", path, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Origin", "http://example.com")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("key = %d, want 401", rec.Code)
	}
}

// The socket answers no gzip: a refusal carries no Content-Encoding.
// Fails first: the terminal route does not exist yet (404).
func TestNodeShellSocketNotGzipped(t *testing.T) {
	s := shellSite(t)
	root := shellAdmin(t, s)
	id := ctlNode(t, s)
	setShell(t, s, root, "true")
	req := httptest.NewRequest("GET", "/-/admin/nodes/"+id+"/terminal", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", base64.StdEncoding.EncodeToString(make([]byte, 16)))
	req.Header.Set("Origin", "null")
	req.AddCookie(&http.Cookie{Name: s.Orch.Sessions().CookieName(), Value: root})
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || rec.Header().Get("Content-Encoding") != "" {
		t.Errorf("refusal = %d, encoding %q; want 403 unencoded", rec.Code, rec.Header().Get("Content-Encoding"))
	}
}

// A right ticket opens the shell: bytes go both ways, one open row and one
// close row, and the ticket is in no log output.
// Fails first: the terminal route does not exist yet (404).
func TestNodeShellSocketPumpsBytes(t *testing.T) {
	var buf syncBuf // the pump logs from its own goroutines
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(prev)

	s := shellSite(t)
	root := shellAdmin(t, s)
	id := ctlNode(t, s)
	setShell(t, s, root, "true")
	tk := shellTicket(t, s, root, id)
	srv := shellServer(t, s)
	ws, _, err := dialShell(t, srv, s, root, id, []string{srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	writeFrame(t, ws, websocket.MessageText, openFrame(t, tk))
	far := shellTTY(t, s)
	if n := shellHelpers(t, s); n != 1 {
		t.Errorf("live shell: helpers = %d, want 1", n)
	}
	writeFrame(t, ws, websocket.MessageBinary, []byte("hi"))
	in := make([]byte, 2)
	_ = far.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(far, in); err != nil || string(in) != "hi" {
		t.Errorf("shell got %q, %v; want hi", in, err)
	}
	if _, err := far.Write([]byte("out")); err != nil {
		t.Fatal(err)
	}
	readOutput(t, ws, "out")
	_ = ws.Close(websocket.StatusNormalClosure, "")
	waitRows(t, s, "node.shell_open", 1)
	waitRows(t, s, "node.shell_close", 1)
	if out := buf.String(); strings.Contains(out, tk) || strings.Contains(out, shellPW) {
		t.Errorf("log output holds the ticket or the password:\n%s", out)
	}
}

// A bad, used or another node's ticket: an exit frame with the reason after
// the upgrade, and a refused row.
// Fails first: the terminal route does not exist yet (404).
func TestNodeShellSocketBadTickets(t *testing.T) {
	const why = "This shell link has expired. Open it again."
	s := shellSite(t)
	root := shellAdmin(t, s)
	id := ctlNode(t, s)
	other := s.Worker(t, "w1", "fp")
	setShell(t, s, root, "true")
	srv := shellServer(t, s)

	ws, _, err := dialShell(t, srv, s, root, id, []string{srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	writeFrame(t, ws, websocket.MessageText, openFrame(t, "bad-ticket"))
	if got := readExit(t, ws); got != why {
		t.Errorf("bad ticket reason = %q, want %q", got, why)
	}

	used := shellTicket(t, s, root, id)
	ws, _, err = dialShell(t, srv, s, root, id, []string{srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	writeFrame(t, ws, websocket.MessageText, openFrame(t, used))
	shellTTY(t, s)
	_ = ws.Close(websocket.StatusNormalClosure, "")
	waitRows(t, s, "node.shell_close", 1)
	ws, _, err = dialShell(t, srv, s, root, id, []string{srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	writeFrame(t, ws, websocket.MessageText, openFrame(t, used))
	if got := readExit(t, ws); got != why {
		t.Errorf("used ticket reason = %q, want %q", got, why)
	}

	tk := shellTicket(t, s, root, id)
	ws, _, err = dialShell(t, srv, s, root, other, []string{srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	writeFrame(t, ws, websocket.MessageText, openFrame(t, tk))
	if got := readExit(t, ws); got != why {
		t.Errorf("other node reason = %q, want %q", got, why)
	}
	if n := shellRows(t, s, "node.shell_refused"); n < 3 {
		t.Errorf("refused rows = %d, want at least 3", n)
	}
	if n := shellRows(t, s, "node.shell_open"); n != 1 {
		t.Errorf("open rows = %d, want 1", n)
	}
}

// No first frame within 5 seconds ends the socket with a reason.
// Fails first: the terminal route does not exist yet (404).
func TestNodeShellSocketNoFirstFrame(t *testing.T) {
	s := shellSite(t)
	root := shellAdmin(t, s)
	id := ctlNode(t, s)
	setShell(t, s, root, "true")
	srv := shellServer(t, s)
	ws, _, err := dialShell(t, srv, s, root, id, []string{srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	if got := readExit(t, ws); got != "the terminal was not asked to open in time" {
		t.Errorf("reason = %q", got)
	}
}

// Demoted after the upgrade, before the open frame: an exit frame with the
// revoked reason, and no shell, helper or row.
// Fails first: the terminal route does not exist yet (404).
func TestNodeShellSocketDemotedBeforeOpen(t *testing.T) {
	s := shellSite(t)
	uid, root := shellAdminUser(t, s)
	s.User(t, "second@x.test", true) // the last admin cannot be demoted
	id := ctlNode(t, s)
	setShell(t, s, root, "true")
	tk := shellTicket(t, s, root, id)
	srv := shellServer(t, s)
	ws, _, err := dialShell(t, srv, s, root, id, []string{srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Orch.SetAdmin(t.Context(), uid, false); err != nil {
		t.Fatal(err)
	}
	writeFrame(t, ws, websocket.MessageText, openFrame(t, tk))
	if got := readExit(t, ws); got != "revoked" {
		t.Errorf("reason = %q, want revoked", got)
	}
	if n := shellRows(t, s, "node.shell_open"); n != 0 || shellHelpers(t, s) != 0 {
		t.Errorf("open rows %d, helpers %d; want none", n, shellHelpers(t, s))
	}
}

// Demoted while open: the exit frame says revoked, the helper is gone and the
// close row pairs the open row.
// Fails first: the terminal route does not exist yet (404).
func TestNodeShellSocketRevokedWhileOpen(t *testing.T) {
	s := shellSite(t)
	uid, root := shellAdminUser(t, s)
	s.User(t, "second@x.test", true) // the last admin cannot be demoted
	id := ctlNode(t, s)
	setShell(t, s, root, "true")
	tk := shellTicket(t, s, root, id)
	srv := shellServer(t, s)
	ws, _, err := dialShell(t, srv, s, root, id, []string{srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	writeFrame(t, ws, websocket.MessageText, openFrame(t, tk))
	shellTTY(t, s)
	if err := s.Orch.SetAdmin(t.Context(), uid, false); err != nil {
		t.Fatal(err)
	}
	if got := readExit(t, ws); got != "revoked" {
		t.Errorf("reason = %q, want revoked", got)
	}
	waitRows(t, s, "node.shell_open", 1)
	waitRows(t, s, "node.shell_close", 1)
	if n := shellHelpers(t, s); n != 0 {
		t.Errorf("helpers left = %d", n)
	}
}

// Switching node shells off closes an open shell with its own reason.
// Fails first: the terminal route does not exist yet (404).
func TestNodeShellSocketSettingOff(t *testing.T) {
	s := shellSite(t)
	root := shellAdmin(t, s)
	id := ctlNode(t, s)
	setShell(t, s, root, "true")
	tk := shellTicket(t, s, root, id)
	srv := shellServer(t, s)
	ws, _, err := dialShell(t, srv, s, root, id, []string{srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	writeFrame(t, ws, websocket.MessageText, openFrame(t, tk))
	shellTTY(t, s)
	setShell(t, s, root, "false")
	if got := readExit(t, ws); got != "setting off" {
		t.Errorf("reason = %q, want setting off", got)
	}
}

// A start that fails inside Docker shows one plain sentence, never its text.
// Fails first: the terminal route does not exist yet (404).
func TestNodeShellSocketUnknownErrorIsPlain(t *testing.T) {
	s := shellSite(t)
	root := shellAdmin(t, s)
	id := ctlNode(t, s)
	setShell(t, s, root, "true")
	tk := shellTicket(t, s, root, id)
	s.Docker.Edit(func() { s.Docker.Err = map[string]error{"Run": errors.New("open /var/lib/stackr/secret: denied")} })
	srv := shellServer(t, s)
	ws, _, err := dialShell(t, srv, s, root, id, []string{srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	writeFrame(t, ws, websocket.MessageText, openFrame(t, tk))
	got := readExit(t, ws)
	if strings.Contains(got, "secret") || strings.Contains(got, "/var") || got == "" {
		t.Errorf("reason = %q, want one plain sentence", got)
	}
}

// The switch goes off between the first check and the open row: the second
// check refuses, so the shell writes its open row, a close row and a refused row.
// Fails first: the second check writes the close row with no refused row.
func TestNodeShellSwitchOffAfterFirstCheck(t *testing.T) {
	s := shellSite(t)
	root := shellAdmin(t, s)
	id := ctlNode(t, s)
	setShell(t, s, root, "true")
	tk := shellTicket(t, s, root, id)
	srv := shellServer(t, s)
	ws, _, err := dialShell(t, srv, s, root, id, []string{srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	// the sweep runs after the first check and before the helper starts
	var once sync.Once
	s.Docker.Edit(func() {
		s.Docker.OnList = func() { once.Do(func() { setShell(t, s, root, "false") }) }
	})
	writeFrame(t, ws, websocket.MessageText, openFrame(t, tk))
	if got := readExit(t, ws); got == "" {
		t.Error("no exit frame")
	}
	waitRows(t, s, "node.shell_open", 1)
	waitRows(t, s, "node.shell_close", 1)
	waitRows(t, s, "node.shell_refused", 1)
}

// A session that ends after the open row, with no change signal, is caught by
// the recheck before any exec: ExecTTY is never called and the exit says revoked.
// Fails first: none, the recheck is the guard (cut it with -overlay to see it fail).
func TestNodeShellSessionEndsWithoutSignal(t *testing.T) {
	s := shellSite(t)
	uid, root := shellAdminUser(t, s)
	s.User(t, "second@x.test", true) // the last admin cannot be demoted
	id := ctlNode(t, s)
	setShell(t, s, root, "true")
	tk := shellTicket(t, s, root, id)
	srv := shellServer(t, s)
	ws, _, err := dialShell(t, srv, s, root, id, []string{srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	// the sweep runs before the helper starts and the open row: the row goes
	// here, with no change signal to the stream
	var once sync.Once
	s.Docker.Edit(func() {
		s.Docker.OnList = func() {
			once.Do(func() {
				if _, err := s.Store.DB().ExecContext(context.Background(), "DELETE FROM sessions WHERE subject_id = ?", uid); err != nil {
					t.Error(err)
				}
			})
		}
	})
	writeFrame(t, ws, websocket.MessageText, openFrame(t, tk))
	if got := readExit(t, ws); got != "revoked" {
		t.Errorf("reason = %q, want revoked", got)
	}
	for _, c := range s.Docker.Calls() {
		if c.Method == "ExecTTY" {
			t.Errorf("ExecTTY ran after the session ended")
		}
	}
	waitRows(t, s, "node.shell_open", 1)
	waitRows(t, s, "node.shell_close", 1)
	if n := shellHelpers(t, s); n != 0 {
		t.Errorf("helpers left = %d", n)
	}
}
