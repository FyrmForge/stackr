package env_test

import (
	"html"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/web/handler/env"
	"github.com/FyrmForge/stackr/internal/web/webtest"
)

// sseAddr is the address the drawer's stream connects to, as the html holds it.
func sseAddr(t *testing.T, page string) string {
	t.Helper()
	const attr = `sse-connect="`
	i := strings.Index(page, attr)
	if i < 0 {
		t.Fatalf("the drawer has no stream:\n%s", page)
	}
	addr, _, _ := strings.Cut(page[i+len(attr):], `"`)
	return html.UnescapeString(addr)
}

// An unchanged status sends no word: the stream starts from the word drawn.
func TestInstanceLiveNoWordWhenUnchanged(t *testing.T) {
	restorePace(t, &stream.PollEvery, &env.LiveEvery)
	stream.PollEvery, env.LiveEvery = 10*time.Millisecond, 0
	synctest.Test(t, func(t *testing.T) {
		for _, state := range []string{"running", "exited"} {
			s := webtest.New(t)
			pg := operated(t, s)
			s.TileState(pg.ID, state)
			addr := sseAddr(t, s.Do(t, "GET", "/acme/shop/dev/-/instances/"+pg.Slug, nil).Body.String())
			if body := s.Stream(t, addr, nil); strings.Contains(body, "event: word") {
				t.Errorf("%s: unchanged status sent word:\n%s", state, body)
			}
		}
	})
}

// A change between the draw and the stream's first read is sent once.
func TestInstanceLiveWordChangedSinceDraw(t *testing.T) {
	restorePace(t, &stream.PollEvery, &env.LiveEvery)
	stream.PollEvery, env.LiveEvery = 10*time.Millisecond, 0
	synctest.Test(t, func(t *testing.T) {
		s := webtest.New(t)
		pg := operated(t, s)
		s.TileState(pg.ID, "running")
		addr := sseAddr(t, s.Do(t, "GET", "/acme/shop/dev/-/instances/"+pg.Slug, nil).Body.String())
		s.TileState(pg.ID, "exited")
		if body := s.Stream(t, addr, nil); strings.Count(body, "event: word\n") != 1 {
			t.Errorf("word sent %d times, want once:\n%s", strings.Count(body, "event: word\n"), body)
		}
	})
}

// The header's Stop dialog names the database in the stream as it does in the drawn drawer.
func TestInstanceLiveStopTitle(t *testing.T) {
	restorePace(t, &stream.PollEvery, &env.LiveEvery)
	stream.PollEvery, env.LiveEvery = 10*time.Millisecond, 0
	synctest.Test(t, func(t *testing.T) {
		s := webtest.New(t)
		pg := operated(t, s)
		s.TileState(pg.ID, "running")
		page := s.Do(t, "GET", "/acme/shop/dev/-/instances/"+pg.Slug, nil).Body.String()
		const title = "Stop pg?"
		if !strings.Contains(page, title) {
			t.Fatalf("the drawn drawer lacks %q:\n%s", title, page)
		}
		body := s.Stream(t, sseAddr(t, page), nil)
		if !strings.Contains(body, "event: actions") || !strings.Contains(body, title) {
			t.Errorf("the actions event lacks %q:\n%s", title, body)
		}
	})
}

// restorePace puts back each pace variable the test changes, when it ends.
func restorePace(t *testing.T, ps ...*time.Duration) {
	t.Helper()
	for _, p := range ps {
		old := *p
		t.Cleanup(func() { *p = old })
	}
}
