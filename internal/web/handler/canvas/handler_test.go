package canvas_test

import (
	"context"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/FyrmForge/hamr/pkg/server"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
	"github.com/FyrmForge/stackr/internal/web"
	"github.com/FyrmForge/stackr/internal/web/handler/canvas"
	"github.com/FyrmForge/stackr/internal/web/webtest"
)

func get(t *testing.T, s *webtest.Site, path string) string {
	t.Helper()
	rec := s.Do(t, "GET", path, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d %s", path, rec.Code, rec.Body)
	}
	return rec.Body.String()
}

// Every level renders its canvas with the cards the service decided.
func TestCanvasLevels(t *testing.T) {
	s := webtest.New(t)
	stagingOf(t, s) // two envs: the stack page is its own canvas
	for path, want := range map[string]string{
		"/":              `node-id="org:` + s.Org + `"`,
		"/acme":          `node-id="stack:` + s.Tile.Stack + `"`,
		"/acme/shop":     `node-id="env:` + s.Tile.Env + `"`,
		"/acme/shop/dev": `node-id="` + s.Tile.ID + `"`,
	} {
		body := get(t, s, path)
		if !strings.Contains(body, "<graph-canvas") || !strings.Contains(body, want) {
			t.Errorf("%s: no canvas with %s in\n%s", path, want, body)
		}
	}
	if body := get(
		t,
		s,
		"/acme/shop/dev?system=0",
	); !strings.Contains(body, `hx-post="/acme/shop/dev/-/positions?system=0"`) {
		t.Error("the show params are not kept on the helper routes")
	}
}

// The env page loads the DNS banner on arrival; the stack page has no such slot.
func TestEnvPageLoadsDNSBanner(t *testing.T) {
	s := webtest.New(t)
	stagingOf(t, s)
	if body := get(t, s, "/acme/shop/dev"); !strings.Contains(body, `hx-get="/acme/shop/dev/-/dns-banner"`) {
		t.Error("the env page does not load the DNS banner")
	}
	if body := get(t, s, "/acme/shop"); strings.Contains(body, "/-/dns-banner") {
		t.Error("the stack page loads a DNS banner")
	}
}

// Home is the caller's own canvas: anonymous goes to the login page.
func TestCanvasHomeNeedsLogin(t *testing.T) {
	env := servicetest.New(t)
	srv, err := server.New(server.WithDevMode(true))
	if err != nil {
		t.Fatal(err)
	}
	web.RegisterRoutes(srv, &web.Deps{Orch: env.Orch, Access: middleware.NewAccess(env.Orch), DevMode: true})
	rec := httptest.NewRecorder()
	srv.Echo().ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != http.StatusSeeOther && rec.Code != http.StatusFound ||
		rec.Header().Get("Location") != "/login" {
		t.Errorf("anonymous / = %d %s", rec.Code, rec.Header().Get("Location"))
	}
}

// A drop saves; notes round-trip and answer the canvas.
func TestCanvasPositionsAndNotes(t *testing.T) {
	s := webtest.New(t)
	rec := s.Do(t, "POST", "/acme/-/positions", url.Values{
		"node_id": {"stack:" + s.Tile.Stack},
		"x":       {"440"},
		"y":       {"88"},
	})
	if rec.Code != http.StatusNoContent {
		t.Fatalf("positions = %d %s", rec.Code, rec.Body)
	}
	if body := get(t, s, "/acme"); !strings.Contains(body, `x="440" y="88"`) {
		t.Error("the drop did not stick")
	}
	if rec := s.Do(t, "POST", "/acme/-/positions", url.Values{
		"node_id": {"stack:nope"},
		"x":       {"1"},
		"y":       {"1"},
	}); rec.Code != http.StatusNotFound {
		t.Errorf("unknown card = %d", rec.Code)
	}
	rec = s.Do(t, "POST", "/acme/-/notes", url.Values{
		"kind": {"note"},
		"text": {"hello there"},
		"w":    {"160"},
		"h":    {"80"},
	})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "hello there</textarea>") {
		t.Fatalf("note = %d %s", rec.Code, rec.Body)
	}
	id := regexp.MustCompile(`node-id="note:([^"]+)"`).FindStringSubmatch(rec.Body.String())[1]
	rec = s.Do(t, "POST", "/acme/-/notes/delete", url.Values{"id": {id}})
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "note:"+id) {
		t.Errorf("delete note = %d, still drawn: %v", rec.Code, strings.Contains(rec.Body.String(), id))
	}
	if rec := s.Do(t, "POST", "/acme/-/reset", nil); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), "<graph-canvas") {
		t.Errorf("reset = %d", rec.Code)
	}
}

// The stream sends every footer at connect, then only the ones that move:
// a failed deploy of a tile that never ran turns the env card footer to "Deploy failed".
func TestCanvasEventsSwapFooter(t *testing.T) {
	stream.PollEvery, canvas.Every = 10*time.Millisecond, 0
	synctest.Test(t, func(t *testing.T) {
		s := webtest.New(t)
		stagingOf(t, s)
		events := html.UnescapeString(
			regexp.MustCompile(`sse-connect="([^"]+)"`).FindStringSubmatch(get(t, s, "/acme/shop"))[1],
		)
		body := s.Stream(t, events, func() { s.FailedJob(t, s.Tile.ID) })
		name := "event: footer:env:" + s.Tile.Env + "\n"
		if strings.Count(body, name) != 2 || strings.Contains(body, "event: graph") {
			t.Fatalf("want the env footer at connect and once more on change, no graph event:\n%s", body)
		}
		last := body[strings.LastIndex(body, name):]
		if !strings.Contains(last, `sse-swap="footer:env:`+s.Tile.Env+`"`) || !strings.Contains(last, ">Deploy failed<") {
			t.Errorf("second footer is not the error one:\n%s", last)
		}
	})
}

// A card added under the page swaps the whole canvas.
func TestCanvasEventsSwapGraph(t *testing.T) {
	stream.PollEvery, canvas.Every = 10*time.Millisecond, 0
	synctest.Test(t, func(t *testing.T) {
		s := webtest.New(t)
		events := html.UnescapeString(regexp.MustCompile(`sse-connect="([^"]+)"`).FindStringSubmatch(get(t, s, "/acme"))[1])
		body := s.Stream(t, events, func() { _, _ = s.Orch.CreateStack(context.Background(), s.Org, "blog", "") })
		if !strings.Contains(body, "event: graph\ndata: <graph-canvas") ||
			!strings.Contains(body, `href="/acme/blog"`) ||
			!strings.Contains(body, ">blog</div>") {
			t.Fatalf("no graph event with the new stack:\n%s", body)
		}
	})
}

// The env canvas draws a lanes layer and its one stream carries the
// footers and the rendered lanes ("traffic", HTML, not JSON).
func TestEnvEventsCarryLanes(t *testing.T) {
	stream.PollEvery, canvas.Every = 10*time.Millisecond, 0
	synctest.Test(t, func(t *testing.T) {
		s := webtest.New(t)
		page := get(t, s, "/acme/shop/dev")
		if !strings.Contains(page, `id="graph-lanes"`) ||
			!strings.Contains(page, `sse-connect="/acme/shop/dev/-/events?n=`) {
			t.Fatalf("env page has no lanes layer or stream under /-/:\n%s", page)
		}
		events := html.UnescapeString(regexp.MustCompile(`sse-connect="([^"]+)"`).FindStringSubmatch(page)[1])
		body := s.Stream(t, events, nil)
		if !strings.Contains(body, "event: traffic\ndata: <svg data-lanes id=\"graph-lanes\"") ||
			!strings.Contains(body, "event: footer:"+s.Tile.ID) {
			t.Fatalf("env events:\n%s", body)
		}
		if strings.Contains(get(t, s, "/acme/shop/dev?traffic=0"), `id="graph-lanes"`) {
			t.Error("traffic=0 still draws lanes")
		}
	})
}

// Env nodes wear session C's cards: the body opens the tile drawer under
// /-/, and the footer is the card's own (the stream re-sends it).
func TestEnvCardsAreTileCards(t *testing.T) {
	s := webtest.New(t)
	body := get(t, s, "/acme/shop/dev")
	for _, want := range []string{
		`hx-get="/acme/shop/dev/-/tiles/api?tab=status"`,
		`hx-push-url="?drawer=` + s.Tile.ID + `&amp;tab=status"`,
		`sse-swap="footer:` + s.Tile.ID + `"`,
		`hx-get="/acme/shop/dev/-/new-tile"`,
		`class="env-compare`,
		`hx-get="/acme/shop/dev" hx-target="#main"`, // the pill links siblings, not /acme/shop/dev/dev
	} {
		if !strings.Contains(body, want) {
			t.Errorf("env page lacks %s", want)
		}
	}
}

// A fresh load of ?drawer=<tile id>&tab= on the env page comes with the
// drawer open, its route loading the asked tab.
func TestEnvFreshLoadOpensTileDrawer(t *testing.T) {
	s := webtest.New(t)
	load := func(path string) string { return s.DoNoCSRF(t, "GET", path).Body.String() } // no HX-Request: a full load
	body := load("/acme/shop/dev?drawer=" + s.Tile.ID + "&tab=logs")
	if !regexp.MustCompile(`<side-drawer open tab="logs"`).MatchString(body) ||
		!strings.Contains(body, `hx-get="/acme/shop/dev/-/tiles/api?tab=logs" hx-trigger="load"`) {
		t.Errorf("drawer not open on the tile's logs:\n%s", body)
	}
	// ?open= rides along to the settings row it names (a problem's link)
	body = load("/acme/shop/dev?drawer=" + s.Tile.ID + "&tab=settings&open=storage")
	if !strings.Contains(body, `hx-get="/acme/shop/dev/-/tiles/api?tab=settings&amp;open=storage"`) {
		t.Errorf("open=storage did not reach the tile's settings:\n%s", body)
	}
	if body := load("/acme/shop/dev?drawer=nope"); strings.Contains(body, "<side-drawer open") {
		t.Error("an unknown id opened the drawer")
	}
}

// A drill-down card's footer carries its domains as v0 did: a stack card
// on the org canvas counts them, an env card on the stack canvas names
// the first; both are links themselves, so the host is text.
func TestDrillCardExposure(t *testing.T) {
	n := service.GraphNode{ID: "x", Kind: "stack", Status: "running", Domains: []string{"a.dev", "b.dev"}}
	if f := canvas.Exposed(n, service.CanvasOrg, ""); f.Domains != 2 || f.Domain != "" || !f.Nav || f.Status != "running" {
		t.Errorf("org level = %+v, want a count of 2, no host", f)
	}
	n.Kind = "env"
	if f := canvas.Exposed(n, service.CanvasStack, ""); f.Domain != "a.dev" || f.More != 1 || f.Domains != 0 || !f.Nav {
		t.Errorf("stack level = %+v, want a.dev +1", f)
	}
}

// An env or stack page whose subject is renamed follows to the new URL; one
// whose subject is deleted says so with a way up (item 55).
func TestCanvasEventsFollowRenameAndDelete(t *testing.T) {
	stream.PollEvery, canvas.Every = 10*time.Millisecond, 0
	bg := context.Background()
	for _, tc := range []struct {
		page, want string
		add        func(*testing.T, *webtest.Site) string // makes the empty subject to delete, returns its id
		act        func(*webtest.Site, string)
	}{
		{"/acme/shop/dev", `hx-get="/acme/shop/staging"`, nil, func(s *webtest.Site, _ string) { _, _, _ = s.Orch.RenameEnv(bg, s.Tile.Env, "staging") }},
		{"/acme/shop", `hx-get="/acme/store"`, nil, func(s *webtest.Site, _ string) { _, _, _ = s.Orch.RenameStack(bg, s.Tile.Stack, "store") }},
		{"/acme/shop/staging", "This environment was deleted.", func(t *testing.T, s *webtest.Site) string { return stagingOf(t, s).ID }, func(s *webtest.Site, id string) { _ = s.Orch.DeleteEnv(bg, id) }},
		{"/acme/blog", "This stack was deleted.", func(_ *testing.T, s *webtest.Site) string {
			st, _ := s.Orch.CreateStack(bg, s.Org, "blog", "")
			return st.ID
		}, func(s *webtest.Site, id string) { _ = s.Orch.DeleteStack(bg, id) }},
	} {
		t.Run(tc.page, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := webtest.New(t)
				if tc.page == "/acme/shop" {
					stagingOf(t, s) // one env would open the stack's page as that env's
				}
				id := ""
				if tc.add != nil {
					id = tc.add(t, s)
				}
				events := html.UnescapeString(regexp.MustCompile(`sse-connect="([^"]+)"`).FindStringSubmatch(get(t, s, tc.page))[1])
				body := s.Stream(t, events, func() { tc.act(s, id) })
				if !strings.Contains(body, "event: graph\n") || !strings.Contains(body, tc.want) {
					t.Errorf("%s: want %q in\n%s", tc.page, tc.want, body)
				}
			})
		})
	}
}

// A folded stack page (one env) leaves the env canvas for the stack's own
// page when a second env appears or the sole env is deleted.
func TestFoldedStreamMovesToStack(t *testing.T) {
	stream.PollEvery, canvas.Every = 10*time.Millisecond, 0
	bg := context.Background()
	for name, act := range map[string]func(*testing.T, *webtest.Site){
		"second env":    func(t *testing.T, s *webtest.Site) { stagingOf(t, s) },
		"env renamed":   func(t *testing.T, s *webtest.Site) { _, _, _ = s.Orch.RenameEnv(bg, s.Tile.Env, "staging") },
		"stack renamed": func(t *testing.T, s *webtest.Site) { _, _, _ = s.Orch.RenameStack(bg, s.Tile.Stack, "store") },
		"stack deleted": func(t *testing.T, s *webtest.Site) {
			_, _ = s.Orch.DeleteTile(bg, s.Tile.ID)
			synctest.Wait() // the tile job ends with no fake time passing, so no poll sees a half deleted stack
			if err := s.Orch.DeleteEnv(bg, s.Tile.Env); err != nil {
				t.Fatalf("delete env: %v", err)
			}
			if err := s.Orch.DeleteStack(bg, s.Tile.Stack); err != nil {
				t.Fatalf("delete stack: %v", err)
			}
		},
		"deleted": func(t *testing.T, s *webtest.Site) { // the env's tile goes first, a job
			bg := context.Background()
			_, _ = s.Orch.DeleteTile(bg, s.Tile.ID)
			for range 50 {
				if s.Orch.DeleteEnv(bg, s.Tile.Env) == nil {
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := webtest.New(t)
				events := html.UnescapeString(regexp.MustCompile(`sse-connect="([^"]+)"`).FindStringSubmatch(get(t, s, "/acme/shop"))[1])
				if !strings.Contains(events, "fold=1") {
					t.Fatalf("%s: events url %q is not marked folded", name, events)
				}
				body := s.Stream(t, events, func() { act(t, s) })
				want, gone := `hx-get="/acme/shop"`, false
				switch name {
				case "stack renamed":
					want = `hx-get="/acme/store"`
				case "stack deleted":
					want, gone = "This stack was deleted.", true
				}
				if !strings.Contains(body, want) || strings.Contains(body, "was deleted") != gone {
					t.Errorf("%s: want %s in\n%s", name, want, body)
				}
				if gone && strings.Contains(body, `hx-get="/acme/shop"`) {
					t.Errorf("%s: moved to the deleted stack in\n%s", name, body)
				}
				if strings.Contains(body, "/staging") || strings.Contains(body, "/acme/store/dev") {
					t.Errorf("%s: moved to an env address in\n%s", name, body)
				}
			})
		})
	}
}

// A stack with one env and no config repo opens straight into that env, at
// the stack's own address; the top bar keeps the stack's settings and its
// add-env dialog. A second env, or a drawer link, gives the stack canvas.
func TestStackOpensIntoSoleEnv(t *testing.T) {
	s := webtest.New(t)
	body := get(t, s, "/acme/shop")
	for _, w := range []string{
		`node-id="` + s.Tile.ID + `"`,
		`href="/acme/shop?drawer=stack:` + s.Tile.Stack + `&amp;tab=settings"`,
		`hx-get="/acme/shop/-/new-env"`,
		`hx-get="/acme/shop/dev/-/new-tile"`,
	} {
		if !strings.Contains(body, w) {
			t.Errorf("no %s in\n%s", w, body)
		}
	}
	if strings.Contains(body, `node-id="env:`) {
		t.Error("the folded page also draws the env card")
	}
	stagingOf(t, s)
	if body := get(t, s, "/acme/shop"); !strings.Contains(body, `node-id="env:`+s.Tile.Env+`"`) {
		t.Error("two envs: the stack canvas")
	}
}
