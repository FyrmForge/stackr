package render_test

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/FyrmForge/hamr/pkg/server"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
	"github.com/FyrmForge/stackr/internal/web"
)

// STACKR_LIVE=sse (web.Deps.LiveSSE) empties <body data-live-ws>; the zero
// value keeps the live socket paths on the page.
func TestLiveSocketSwitch(t *testing.T) {
	for _, tt := range []struct {
		name string
		sse  bool
		want string
	}{
		{"socket on", false, `data-live-ws="/events /live /logs/stream"`},
		{"sse", true, `data-live-ws=""`},
	} {
		env := servicetest.New(t)
		srv, err := server.New(server.WithDevMode(true))
		if err != nil {
			t.Fatal(err)
		}
		web.RegisterRoutes(srv, &web.Deps{Orch: env.Orch, Access: middleware.NewAccess(env.Orch), DevMode: true, LiveSSE: tt.sse})
		acme := env.Org(t, "acme")
		owner := env.User(t, "owner@x", false)
		env.Member(t, acme, owner, "owner")
		env.Tile(t, acme)

		req := httptest.NewRequest(http.MethodGet, "/acme/shop/dev", nil)
		req.AddCookie(&http.Cookie{Name: env.Orch.Sessions().CookieName(), Value: env.Session(t, owner)})
		rec := httptest.NewRecorder()
		srv.Echo().ServeHTTP(rec, req)
		if !strings.Contains(rec.Body.String(), tt.want) {
			t.Errorf("%s: body lacks %s", tt.name, tt.want)
		}
	}
}

// Every stream route is on the socket list, so a new kind cannot stay on a
// plain EventSource by forgetting the list: the browser matches a stream's
// path against these endings.
func TestEveryStreamRidesTheSocket(t *testing.T) {
	env := servicetest.New(t)
	srv, err := server.New(server.WithDevMode(true))
	if err != nil {
		t.Fatal(err)
	}
	web.RegisterRoutes(srv, &web.Deps{Orch: env.Orch, Access: middleware.NewAccess(env.Orch), DevMode: true})
	acme := env.Org(t, "acme")
	owner := env.User(t, "owner@x", false)
	env.Member(t, acme, owner, "owner")
	env.Tile(t, acme)

	req := httptest.NewRequest(http.MethodGet, "/acme/shop/dev", nil)
	req.AddCookie(&http.Cookie{Name: env.Orch.Sessions().CookieName(), Value: env.Session(t, owner)})
	rec := httptest.NewRecorder()
	srv.Echo().ServeHTTP(rec, req)
	m := regexp.MustCompile(`data-live-ws="([^"]*)"`).FindStringSubmatch(rec.Body.String())
	if m == nil {
		t.Fatal("the page has no data-live-ws")
	}
	list := strings.Fields(m[1])
	streams := 0
	for _, r := range srv.Echo().Router().Routes() {
		if _, ok := stream.Recorded(r.Path); !ok {
			continue
		}
		streams++
		if !slices.ContainsFunc(list, func(p string) bool { return strings.HasSuffix(r.Path, p) }) {
			t.Errorf("stream %s is not on the socket list %q", r.Path, m[1])
		}
	}
	if streams == 0 {
		t.Fatal("no stream routes were recorded")
	}
}
