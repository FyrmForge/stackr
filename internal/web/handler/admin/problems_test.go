package admin_test

import (
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/service"

	"github.com/FyrmForge/stackr/internal/web/webtest"
)

// Retry and Dismiss take the key as a form value (keys hold | and dots) and
// are admin only. Overview answers its section; the banner answers a toast
// out of band. A key that is not open is refused in words, never silent.
func TestAdminProblemActions(t *testing.T) {
	s := webtest.New(t)
	key := "group.backup|d1|unreachable"
	for _, path := range []string{"/-/admin/problems/retry", "/-/admin/problems/dismiss"} {
		if rec := s.Do(t, "POST", path, url.Values{"key": {key}}); rec.Code != http.StatusForbidden {
			t.Errorf("owner %s = %d, want 403", path, rec.Code)
		}
		root := s.Session(t, s.User(t, "root"+strings.ReplaceAll(path, "/", "")+"@x.test", true))
		rec := s.As(t, root, "POST", path, url.Values{"key": {key}})
		if body := rec.Body.String(); rec.Code != http.StatusUnprocessableEntity || !strings.Contains(body, "That problem is gone.") || !strings.Contains(body, `id="admin-view"`) ||
			!strings.Contains(body, `<flash-toast id="flash" kind="error"`) || strings.Contains(body, "data-acted") || strings.Contains(body, `class="banner`) {
			t.Errorf("overview %s = %d %s", path, rec.Code, body)
		}
		rec = s.As(t, root, "POST", path, url.Values{"key": {key}, "banner": {"1"}})
		if body := rec.Body.String(); rec.Code != http.StatusUnprocessableEntity || !strings.Contains(body, `<flash-toast`) || !strings.Contains(body, `kind="error"`) || !strings.Contains(body, "That problem is gone.") {
			t.Errorf("banner %s = %d %s", path, rec.Code, body)
		}
	}
}

// panelRow seeds an open panel backup problem.
func panelRow(t *testing.T, s *webtest.Site, extra string) {
	t.Helper()
	row := `{"severity":"warning","message":"Panel backup failing.","since":"2026-12-14T10:00:00Z"` + extra + `}`
	if err := s.Store.Settings.Set(t.Context(), "problem.backup.panel", row); err != nil {
		t.Fatal(err)
	}
}

// The header region's stream sends the banner at connect and again when a
// problem opens, goes to Trying and clears; a non-admin is refused.
func TestProblemEvents(t *testing.T) {
	stream.PollEvery = 10 * time.Millisecond
	synctest.Test(t, func(t *testing.T) {
		s := webtest.New(t)
		root := s.Session(t, s.User(t, "root@x.test", true))
		if rec := s.Do(t, "GET", "/-/admin/problems/events", nil); rec.Code != http.StatusForbidden {
			t.Errorf("owner = %d, want 403", rec.Code)
		}
		body := s.StreamAs(t, root, "/-/admin/problems/events", func() {
			panelRow(t, s, "")
			time.Sleep(1500 * time.Millisecond)
			s.JobWith(t, "panel-backup", "running", `{"scheduled":true}`)
			time.Sleep(1500 * time.Millisecond)
			if err := s.Store.Settings.Delete(t.Context(), "problem.backup.panel"); err != nil {
				t.Fatal(err)
			}
			time.Sleep(1500 * time.Millisecond) // the shared snapshot is read once a second
		})
		if n := strings.Count(body, "event: problems\n"); n != 4 {
			t.Fatalf("%d events, want connect, open, trying, cleared:\n%s", n, body)
		}
		evs := strings.Split(body, "event: problems\n")[1:]
		badge := regexp.MustCompile(`<span id="badge-overview"[^>]*hx-swap-oob="true"[^>]*>(\d*)</span>`)
		b0, b1 := badge.FindStringSubmatch(evs[0]), badge.FindStringSubmatch(evs[1])
		if b0 == nil || b1 == nil || b0[1] == b1[1] {
			t.Errorf("the side menu's Overview badge is not swapped with the banner event: %v %v", b0, b1)
		}
		if strings.Contains(evs[0], "Panel backup") || !strings.Contains(evs[1], "Panel backup failing") ||
			!strings.Contains(evs[2], "Trying now") || !regexp.MustCompile(`<button[^>]*aria-label="Retry[^"]*"[^>]* aria-disabled="true"`).MatchString(evs[2]) || strings.Contains(evs[3], "Panel backup") {
			t.Errorf("events:\n%s", body)
		}
	})
}

// Overview's tab is fed by its own stream and polls nothing.
func TestOverviewHasNoPoll(t *testing.T) {
	s := webtest.New(t)
	root := s.Session(t, s.User(t, "root@x.test", true))
	body := s.As(t, root, "GET", "/-/admin/overview", nil).Body.String()
	if !strings.Contains(body, `data-stream="/-/admin/overview/events"`) || strings.Contains(body, `hx-trigger="every`) {
		t.Errorf("overview:\n%s", body)
	}
}

// A group whose key holds |: Dismiss through the router from the banner
// answers the region without it, and Overview no longer shows it.
func TestAdminDismissGroup(t *testing.T) {
	s := webtest.New(t)
	ctx := t.Context()
	for _, slug := range []string{"data-a", "data-b"} {
		vol := s.Volume(t, "env", s.Tile.Env, slug)
		sc, err := s.Orch.AddBackupSchedule(ctx, vol, service.ScheduleSpec{Cron: "0 3 * * *", Keep: 3, Mode: "live"})
		if err != nil {
			t.Fatal(err)
		}
		row := `{"severity":"warning","message":"Backup failing.","since":"2026-12-14T10:00:00Z","cause":"backup|d1|unreachable","cause_text":"cannot reach s3.x"}`
		if err := s.Store.Settings.Set(ctx, "problem.backup.schedule."+sc.ID, row); err != nil {
			t.Fatal(err)
		}
	}
	root := s.Session(t, s.User(t, "root@x.test", true))
	key := "group.backup|d1|unreachable"
	if body := s.As(t, root, "GET", "/-/admin/overview", nil).Body.String(); !strings.Contains(body, "cannot reach s3.x") || !strings.Contains(body, "2 backups failing") {
		t.Fatalf("group not shown:\n%s", body)
	}
	rec := s.As(t, root, "POST", "/-/admin/problems/dismiss", url.Values{"key": {key}, "banner": {"1"}})
	if body := rec.Body.String(); rec.Code != http.StatusOK || !strings.Contains(body, "Dismissed.") || strings.Contains(body, "cannot reach") || strings.Contains(body, "group.backup") {
		t.Fatalf("dismiss = %d %s", rec.Code, rec.Body)
	}
	if body := s.As(t, root, "GET", "/-/admin/overview", nil).Body.String(); strings.Contains(body, "cannot reach s3.x") {
		t.Errorf("overview still shows the group:\n%s", body)
	}
}

// The toast is the service's note: queued, already running, or gone.
func TestProblemRetryNotes(t *testing.T) {
	s := webtest.New(t)
	root := s.Session(t, s.User(t, "root@x.test", true))
	retry := func() string {
		rec := s.As(t, root, "POST", "/-/admin/problems/retry", url.Values{"key": {"backup.panel"}, "banner": {"1"}})
		return rec.Body.String()
	}
	panelRow(t, s, "")
	if body := retry(); !strings.Contains(body, "Retry queued.") {
		t.Errorf("first press:\n%s", body)
	}
	// the queued backup really runs and clears the row: let it, then seed again
	for range 500 {
		if _, ok, _ := s.Store.Settings.Get(t.Context(), "problem.backup.panel"); !ok {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	panelRow(t, s, "")
	s.JobWith(t, "panel-backup", "running", `{"scheduled":true}`)
	if body := retry(); !strings.Contains(body, "Already running.") {
		t.Errorf("second press:\n%s", body)
	}
	if err := s.Store.Settings.Delete(t.Context(), "problem.backup.panel"); err != nil {
		t.Fatal(err)
	}
	if body := retry(); !strings.Contains(body, "That problem is gone.") || !strings.Contains(body, `kind="error"`) {
		t.Errorf("gone:\n%s", body)
	}
}

// From Overview a success is the fresh section plus the toast, and no note of
// the section's own (it would sit off screen and be morphed away).
func TestOverviewAnswerIsAToast(t *testing.T) {
	s := webtest.New(t)
	root := s.Session(t, s.User(t, "root@x.test", true))
	panelRow(t, s, "")
	rec := s.As(t, root, "POST", "/-/admin/problems/dismiss", url.Values{"key": {"backup.panel"}})
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, `id="admin-view"`) || !strings.Contains(body, `<flash-toast id="flash" kind="success"`) ||
		!strings.Contains(body, "Dismissed.") || strings.Contains(body, `role="status" hx-history`) || strings.Contains(body, "data-acted") {
		t.Errorf("answer = %d\n%s", rec.Code, body)
	}
}
