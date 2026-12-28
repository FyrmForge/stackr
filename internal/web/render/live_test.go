package render_test

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/FyrmForge/hamr/pkg/server"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
	"github.com/FyrmForge/stackr/internal/web"
)

// STACKR_LIVE=sse (web.Deps.LiveSSE) leaves data-live-ws off <body>; the zero
// value puts it on.
func TestLiveSocketSwitch(t *testing.T) {
	for _, tt := range []struct {
		name string
		sse  bool
		want bool
	}{
		{"socket on", false, true},
		{"sse", true, false},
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
		if got := strings.Contains(rec.Body.String(), " data-live-ws>"); got != tt.want {
			t.Errorf("%s: data-live-ws on body = %v, want %v", tt.name, got, tt.want)
		}
	}
}

// Every stream route ends in one of these, so a new kind cannot stay on a
// plain EventSource by forgetting the list: ui/ts/live-socket.ts matches a
// stream's path against WS_PATHS, and this list must match it.
var socketEndings = []string{"/events", "/live", "/logs/stream"}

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
	if !strings.Contains(rec.Body.String(), " data-live-ws>") {
		t.Fatal("the page has no data-live-ws")
	}
	streams := 0
	for _, r := range srv.Echo().Router().Routes() {
		if _, ok := stream.Recorded(r.Path); !ok {
			continue
		}
		streams++
		if !slices.ContainsFunc(socketEndings, func(p string) bool { return strings.HasSuffix(r.Path, p) }) {
			t.Errorf("stream %s does not end in a socket ending %q", r.Path, socketEndings)
		}
	}
	if streams == 0 {
		t.Fatal("no stream routes were recorded")
	}
}
