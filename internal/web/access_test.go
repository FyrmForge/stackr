package web_test

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/web/webtest"
)

// endsOnRevoke opens path for session and switches its user off: the stream
// must end.
func endsOnRevoke(t *testing.T, s *webtest.Site, user, session, path string) {
	t.Helper()
	_, done := openStream(t, s, session, path)
	if err := s.Orch.DisableUser(context.Background(), user); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s is still open 5 s after the revoke", path)
	}
}

// The connector dialog stream and the placement move events follow
// the user's rights.
func TestWebStreamsEndOnRevoke(t *testing.T) {
	for _, path := range []string{"/-/admin/connectors/none/tailscale/live", "/acme/-/placement/move/events"} {
		s := webtest.New(t)
		s.User(t, "root@x", true)
		user := s.User(t, "gone@x", true)
		s.Member(t, s.Org, user, "owner")
		endsOnRevoke(t, s, user, s.Session(t, user), path)
	}
}

// A role taken with no signal and the session kept: the next check ends it,
// through the real gate.
func TestWebStreamEndsOnDemoteWithSessionKept(t *testing.T) {
	s := webtest.New(t)
	s.User(t, "root@x", true)
	user := s.User(t, "gone@x", true)
	session := s.Session(t, user)
	rec, done := openStream(t, s, session, "/-/admin/connectors/live")
	if _, err := s.Store.DB().Exec("UPDATE users SET role = 'user' WHERE id = ?", user); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(16 * time.Second):
		t.Fatalf("still open 16 s after the demote: %d", rec.Code)
	}
}

// The move events used to end on the first failed session read. Now they
// wait for a good check like every stream.
func TestMoveEventsOutliveASessionReadError(t *testing.T) {
	s := webtest.New(t)
	user := s.User(t, "stays@x", false)
	s.Member(t, s.Org, user, "owner")
	_, done := openStream(t, s, s.Session(t, user), "/acme/-/placement/move/events")
	if _, err := s.Store.DB().Exec("ALTER TABLE sessions RENAME TO sessions_away"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
		t.Fatal("one failed session read ended the stream")
	case <-time.After(12 * time.Second): // one failed check is in there
	}
}

// openStream starts path and waits until it is surely streaming.
func openStream(t *testing.T, s *webtest.Site, session, path string) (*httptest.ResponseRecorder, chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
	req.Header.Set("HX-Request", "true")
	req.AddCookie(&http.Cookie{Name: s.Orch.Sessions().CookieName(), Value: session})
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { defer close(done); s.Handler().ServeHTTP(rec, req) }()
	t.Cleanup(func() { cancel(); <-done })
	select {
	case <-done:
		t.Fatalf("%s ended by itself: %d %s", path, rec.Code, rec.Body.String())
	case <-time.After(time.Second):
	}
	return rec, done
}

// A logout that failed is shown, and the cookie stays: the session is alive.
func TestFailedLogoutIsShown(t *testing.T) {
	s := webtest.New(t)
	if _, err := s.Store.DB().Exec(
		"CREATE TRIGGER keep_sessions BEFORE DELETE ON sessions BEGIN SELECT RAISE(ABORT, 'no'); END"); err != nil {
		t.Fatal(err)
	}
	rec := s.Do(t, http.MethodPost, "/logout", nil)
	var flash string
	for _, c := range rec.Result().Cookies() {
		if c.Name == s.Orch.Sessions().CookieName() {
			t.Errorf("the session cookie was touched: %v", c)
		}
		if c.Name == "hamr_flash" {
			b, _ := base64.URLEncoding.DecodeString(c.Value)
			flash = string(b)
		}
	}
	if !strings.Contains(flash, "Logout failed") {
		t.Errorf("flash = %q, want the failure", flash)
	}
	if to := rec.Header().Get("HX-Redirect") + rec.Header().Get("Location"); strings.Contains(to, "/login") {
		t.Errorf("sent to %q as if logged out (%d)", to, rec.Code)
	}
}
