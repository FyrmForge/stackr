package tile_test

import (
	"context"
	"html"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/web/handler/tile"
	"github.com/FyrmForge/stackr/internal/web/webtest"
)

// The drawer opens one live stream, carrying the header's regions and, on the
// Status tab, that tab's; each is sent once at connect and again only when its
// markup changes.
func TestTileLiveStream(t *testing.T) {
	restorePace(t, &stream.PollEvery, &tile.LiveEvery)
	stream.PollEvery, tile.LiveEvery = 10*time.Millisecond, 0
	synctest.Test(t, func(t *testing.T) {
		s := webtest.New(t)
		page := s.Do(t, "GET", drawer+"?tab=status", nil).Body.String()
		if n := strings.Count(page, "sse-connect="); n != 1 {
			t.Errorf("the drawer holds %d streams, want 1", n)
		}
		for _, want := range []string{
			`sse-connect="` + drawer + `/live?tab=status&amp;was=none"`,
			`sse-swap="actions"`, `sse-swap="status"`, `sse-swap="lastjob"`, `sse-swap="urls"`, `sse-swap="access"`,
			`hx-trigger="sse:word"`,
		} {
			if !strings.Contains(page, want) {
				t.Errorf("status tab lacks %q", want)
			}
		}
		for tab, regions := range map[string][]string{
			"jobs":   {"actions"},
			"status": {"actions", "status", "lastjob", "urls", "access"},
		} {
			body := s.Stream(t, drawer+"/live?tab="+tab, nil)
			for _, region := range regions {
				if n := strings.Count(body, "event: "+region+"\n"); n != 1 {
					t.Errorf("%s: %s sent %d times, want once (it did not change):\n%s", tab, region, n, body)
				}
			}
			if strings.Contains(body, "event: word") {
				t.Errorf("%s: the status word did not change, yet word was sent", tab)
			}
		}
	})
}

// The Settings tab's domain list does not poll: the stream sends "domains" at
// connect and again whenever the rendered rows change (here a domain is added
// while it is open), and the list reads itself on that event.
func TestTileLiveStreamDomains(t *testing.T) {
	restorePace(t, &stream.PollEvery, &tile.LiveEvery)
	stream.PollEvery, tile.LiveEvery = 10*time.Millisecond, 0
	synctest.Test(t, func(t *testing.T) {
		s := webtest.New(t)
		page := s.Do(t, "GET", drawer+"?tab=settings", nil).Body.String()
		if !strings.Contains(page, `hx-trigger="sse:domains"`) || !strings.Contains(page, `data-poll-retry="sse:domains"`) {
			t.Error("the domain list does not read itself on the domains event")
		}
		if !strings.Contains(page, `data-poll-guard="region rows dirty-drawer"`) {
			t.Error("the domain list refresh does not wait while the drawer holds typed text")
		}
		if i := strings.Index(page, `id="live-domains"`); i < 0 || strings.Contains(page[i:min(len(page), i+600)], "every 4s") {
			t.Error("the domain list still polls")
		}
		body := s.Stream(t, drawer+"/live?tab=settings", func() {
			if _, err := s.Orch.AttachDomain(t.Context(), s.Tile.ID, service.DomainSpec{Host: "app.acme.dev"}); err != nil {
				t.Error(err)
			}
		})
		if n := strings.Count(body, "event: domains\n"); n != 2 {
			t.Errorf("domains sent %d times, want 2 (connect, then the added row):\n%s", n, body)
		}
		if body := s.Stream(t, drawer+"/live?tab=settings", nil); strings.Count(body, "event: domains\n") != 1 {
			t.Errorf("an unchanged list sent domains again:\n%s", body)
		}
		if body := s.Stream(t, drawer+"/live?tab=status", nil); strings.Contains(body, "event: domains") {
			t.Error("the Status tab got domains")
		}
	})
}

// The Jobs tab polls itself, the Runs tab and the empty Logs tab too.
func TestTilePolls(t *testing.T) {
	s := webtest.New(t)
	for tab, want := range map[string]string{
		"jobs": `hx-get="` + drawer + `?tab=jobs"`,
		"logs": `hx-trigger="every 3s"`,
	} {
		if body := s.Do(t, "GET", drawer+"?tab="+tab, nil).Body.String(); !strings.Contains(body, want) {
			t.Errorf("%s tab does not poll (%q):\n%s", tab, want, body)
		}
	}
	for tab, want := range map[string]string{
		"settings": `id="live-domains"`,
	} {
		if body := s.Do(t, "GET", drawer+"?tab="+tab, nil).Body.String(); !strings.Contains(body, want) || !strings.Contains(body, `hx-select="#live-domains"`) {
			t.Errorf("%s tab lacks the self-polling domains list", tab)
		}
	}
}

// A drawer whose tile is deleted while it is open ends its stream, so the
// page is told (the socket re-subscribes and gets the route's 404) instead of
// staying silent.
func TestTileLiveEndsWhenDeleted(t *testing.T) {
	restorePace(t, &stream.PollEvery, &tile.LiveEvery)
	stream.PollEvery, tile.LiveEvery = 10*time.Millisecond, 0
	synctest.Test(t, func(t *testing.T) {
		s := webtest.New(t)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.DoCtx(ctx, t, "GET", drawer+"/live?tab=jobs", nil)
		}()
		synctest.Wait()
		if err := s.Store.Tiles.Delete(ctx, s.Tile.ID); err != nil {
			t.Fatal(err)
		}
		time.Sleep(50 * time.Millisecond) // the fake clock runs the stream's next read
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Error("the stream of a deleted tile is still open")
		}
		cancel()
		<-done
	})
}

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

// The stream starts from the word the drawer drew, so an unchanged status
// sends no word: running, stopped, paused (a container) and a paused cron.
func TestTileLiveNoWordWhenUnchanged(t *testing.T) {
	restorePace(t, &stream.PollEvery, &tile.LiveEvery)
	stream.PollEvery, tile.LiveEvery = 10*time.Millisecond, 0
	synctest.Test(t, func(t *testing.T) {
		for _, state := range []string{"running", "exited", "paused"} {
			s := webtest.New(t)
			s.TileState(s.Tile.ID, state)
			addr := sseAddr(t, s.Do(t, "GET", drawer+"?tab=status", nil).Body.String())
			if body := s.Stream(t, addr, nil); strings.Contains(body, "event: word") {
				t.Errorf("%s: unchanged status sent word:\n%s", state, body)
			}
		}
		s := webtest.New(t)
		cron, err := s.Orch.CreateTile(t.Context(), service.Tile{
			StackID: s.Tile.Stack, EnvironmentID: s.Tile.Env, Name: "nightly", Kind: "cron",
			ImageRef: "busybox:1", Schedule: "0 3 * * *", Command: "echo hi",
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Orch.PauseTile(t.Context(), cron.ID, true); err != nil {
			t.Fatal(err)
		}
		addr := sseAddr(t, s.Do(t, "GET", "/acme/shop/dev/-/tiles/nightly", nil).Body.String())
		if body := s.Stream(t, addr, nil); strings.Contains(body, "event: word") {
			t.Errorf("paused cron: unchanged status sent word:\n%s", body)
		}
	})
}

// A change between the draw and the stream's first read is sent once.
func TestTileLiveWordChangedSinceDraw(t *testing.T) {
	restorePace(t, &stream.PollEvery, &tile.LiveEvery)
	stream.PollEvery, tile.LiveEvery = 10*time.Millisecond, 0
	synctest.Test(t, func(t *testing.T) {
		s := webtest.New(t)
		s.TileState(s.Tile.ID, "running")
		addr := sseAddr(t, s.Do(t, "GET", drawer+"?tab=status", nil).Body.String())
		s.TileState(s.Tile.ID, "exited")
		if body := s.Stream(t, addr, nil); strings.Count(body, "event: word\n") != 1 {
			t.Errorf("word sent %d times, want once:\n%s", strings.Count(body, "event: word\n"), body)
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
