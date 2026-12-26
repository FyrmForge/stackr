package web_test

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/service"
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
	checkOften(t)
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
	case <-time.After(5 * time.Second):
		t.Fatalf("still open after the demote: %d", rec.Code)
	}
}

// The move events used to end on the first failed session read. Now they
// wait for a good check like every stream.
func TestMoveEventsOutliveASessionReadError(t *testing.T) {
	checkOften(t)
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
	case <-time.After(time.Second): // a failed check is in there
	}
}

// A stream drawn with a right ends once the right is gone, though its route
// still lets the viewer in. One that lost nothing stays.
func TestWebStreamsEndWhenARightGoes(t *testing.T) {
	checkEvery(t, time.Hour) // only SetRole's signal may end the streams below
	s := webtest.New(t)
	ctx := context.Background()
	pg, err := s.Orch.CreateOperatedTile(ctx, service.Tile{EnvironmentID: s.Tile.Env, Name: "pg"}, "postgres", 0)
	if err != nil {
		t.Fatal(err)
	}
	user := func(email string, admin bool, role string) (string, string) {
		id := s.User(t, email, admin)
		s.Member(t, s.Org, id, role)
		return id, s.Session(t, id)
	}
	promoted, promotedSess := user("promoted@x", false, "owner")
	demoted, demotedSess := user("demoted@x", false, "owner")
	admin, adminSess := user("admin@x", true, "owner")
	member, memberSess := user("member@x", false, "member")
	// ends what is still open: a test request cannot be cancelled once its
	// request timeout has passed
	defer func() {
		for _, id := range []string{promoted, demoted, admin, member} {
			_ = s.Orch.DisableUser(ctx, id)
		}
	}()

	drawer := []string{"/acme/shop/dev/-/tiles/api/live", "/acme/shop/dev/-/instances/" + pg.Slug + "/live"}
	lose := map[string]<-chan struct{}{}
	open := func(who, session string, paths ...string) {
		for _, p := range paths {
			_, done := openStream(t, s, session, p)
			lose[who+" "+p] = done
		}
	}
	// a role change that keeps the session, signalled
	open("signalled", promotedSess, "/acme/-/events", drawer[1])
	if err := s.Orch.SetRole(ctx, s.Org, promoted, "member"); err != nil {
		t.Fatal(err)
	}
	for name, done := range lose {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Errorf("%s is still open 5 s after the role change", name)
		}
		delete(lose, name)
	}

	// rows changed with no signal: the next check
	checkOften(t)
	open("viewer now", demotedSess, append(drawer, "/acme/-/events", "/acme/shop/-/events", "/acme/shop/dev/-/events")...)
	open("admin no more", adminSess, drawer...)
	_, kept := openStream(t, s, memberSess, "/acme/shop/dev/-/events")
	for q, id := range map[string]string{
		"UPDATE org_members SET role = 'viewer' WHERE user_id = ?": demoted,
		"UPDATE users SET role = 'user' WHERE id = ?":              admin,
	} {
		if _, err := s.Store.DB().Exec(q, id); err != nil {
			t.Fatal(err)
		}
	}
	late := time.After(5 * time.Second)
	for name, done := range lose {
		select {
		case <-done:
		case <-late:
			t.Errorf("%s is still open after the right went", name)
			late = time.After(0)
		}
	}
	select {
	case <-kept:
		t.Error("the member lost nothing and the stream ended")
	default:
	}
}

// checkOften makes streams opened after it look at their access again quickly.
func checkOften(t *testing.T) { checkEvery(t, 200*time.Millisecond) }

// checkEvery sets how often streams opened after it look at their access.
func checkEvery(t *testing.T, d time.Duration) {
	was := stream.CheckEvery
	stream.CheckEvery = d
	t.Cleanup(func() { stream.CheckEvery = was })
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
