package web_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/FyrmForge/hamr/pkg/server"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/api/stream/wire"
	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
	"github.com/FyrmForge/stackr/internal/web"
	"github.com/FyrmForge/stackr/internal/web/handler/tile"
	"github.com/FyrmForge/stackr/internal/web/render"
	"github.com/FyrmForge/stackr/internal/web/webtest"
)

// The points a metrics stream sends are the service's JSON, and the body the
// socket checks is the wire's type: both must be the same bytes and the same
// shape.
func TestPointsMatchWireShape(t *testing.T) {
	at := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	series := service.Series{"cpu": {{T: at, V: 0.5}}, "mem": nil}
	for _, body := range []any{
		series,
		service.Series{},
		service.TileMetricsOut{Tile: series, Replicas: map[string]service.Series{"r1": series}},
		service.TileMetricsOut{},
	} {
		want, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		converted := render.WirePoints(body)
		ev, ok := mustContract(t).Event("points")
		if !ok || !slicesHas(ev.Types, reflect.TypeOf(converted)) {
			t.Fatalf("%T is not a declared points body", converted)
		}
		got, err := json.Marshal(converted)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("points JSON\n%s\nwant\n%s", got, want)
		}
		dec := json.NewDecoder(bytes.NewReader(want))
		dec.DisallowUnknownFields()
		if err := dec.Decode(reflect.New(reflect.TypeOf(converted)).Interface()); err != nil {
			t.Errorf("%s does not decode as the wire shape: %v", want, err)
		}
	}
}

func mustContract(t *testing.T) wire.Contract {
	t.Helper()
	c, ok := wire.For(wire.Metrics)
	if !ok {
		t.Fatal("no contract for metrics")
	}
	return c
}

func slicesHas(ts []reflect.Type, t reflect.Type) bool {
	for _, x := range ts {
		if x == t {
			return true
		}
	}
	return false
}

// Every events, live or log route of the web server is a stream, so a socket can
// subscribe to it and the browser's contract covers it.
func TestEveryLiveRouteIsMarked(t *testing.T) {
	env := servicetest.New(t)
	srv, err := server.New(server.WithDevMode(true))
	if err != nil {
		t.Fatal(err)
	}
	web.RegisterRoutes(srv, &web.Deps{Orch: env.Orch, Access: middleware.NewAccess(env.Orch), DevMode: true})
	for _, r := range srv.Echo().Router().Routes() {
		if r.Method != http.MethodGet || !(strings.HasSuffix(r.Path, "/events") || strings.HasSuffix(r.Path, "/live") ||
			strings.HasSuffix(r.Path, "/logs/stream")) {
			continue
		}
		if _, ok := stream.Recorded(r.Path); !ok {
			t.Errorf("GET %s is not a stream: register it with stream.GET", r.Path)
		}
	}
}

// checkKind reads a socket's frames for one kind: it must open, every event
// must be one the kind declares, and each want name must have come.
func checkKind(t *testing.T, kind wire.Kind, frames []string, want ...string) {
	t.Helper()
	ct, _ := wire.For(kind)
	opened := false
	var got []string
	for _, f := range frames {
		var m struct {
			Op     string    `json:"op"`
			Kind   wire.Kind `json:"kind"`
			Event  string    `json:"event"`
			Status int       `json:"status"`
		}
		if err := json.Unmarshal([]byte(f), &m); err != nil {
			t.Fatalf("frame %s: %v", f, err)
		}
		switch m.Op {
		case "open":
			opened = m.Kind == kind
		case "event":
			if _, ok := ct.Event(m.Event); !ok {
				t.Errorf("%s sent event %q, which its contract does not declare", kind, m.Event)
			}
			got = append(got, m.Event)
		case "closed":
			if m.Status == http.StatusInternalServerError {
				t.Errorf("%s ended with 500: its handler broke the contract", kind)
			}
		}
	}
	if !opened {
		t.Fatalf("%s did not open: %v", kind, frames)
	}
	for _, w := range want {
		if !slices.Contains(got, w) {
			t.Errorf("%s sent %v, want %q among them", kind, got, w)
		}
	}
}

// TestLiveKinds runs the real handler of each kind through a socket.
// Not driven here: metrics (points only come after a sampler round), the
// instance, slice and outside connector drawers (each needs a Postgres or
// connector install fixture), the node address block and the tunnel.
func TestLiveKinds(t *testing.T) {
	stream.PollEvery = 10 * time.Millisecond
	prev := tile.LiveEvery
	tile.LiveEvery = 0
	defer func() { tile.LiveEvery = prev }()
	for _, tc := range []struct {
		name  string
		kind  wire.Kind
		admin bool
		url   func(s *webtest.Site, t *testing.T) string
		want  []string
	}{
		{"canvas", wire.Canvas, false, func(*webtest.Site, *testing.T) string { return "/acme/shop/dev/-/events" }, nil},
		{"connectors", wire.Flip, true, func(*webtest.Site, *testing.T) string {
			return "/-/admin/connectors/live?was=" + stream.Mark("old")
		}, []string{"connectors"}},
		{"tsheld", wire.Flip, true, func(*webtest.Site, *testing.T) string {
			return "/-/admin/domains/live?was=" + stream.Mark("old")
		}, []string{"tsheld"}},
		{"cluster", wire.Cluster, true, func(*webtest.Site, *testing.T) string { return "/-/cluster/events?n=x" }, []string{"graph"}},
		{"problems", wire.Problems, true, func(*webtest.Site, *testing.T) string { return "/-/admin/problems/events" }, []string{"problems"}},
		{"overview", wire.Overview, true, func(*webtest.Site, *testing.T) string { return "/-/admin/overview/events" }, []string{"overview"}},
		{"address", wire.Address, true, func(*webtest.Site, *testing.T) string { return "/-/admin/address/events?n=x" }, []string{"changes"}},
		{"drawer", wire.Drawer, false, func(*webtest.Site, *testing.T) string {
			return "/acme/shop/dev/-/tiles/api/live?tab=status"
		}, []string{"actions", "status"}},
		{"job", wire.Job, false, func(s *webtest.Site, t *testing.T) string {
			return "/acme/-/jobs/" + s.QueuedJob(t, s.Org, s.Tile.ID) + "/events"
		}, []string{"update"}},
		{"move", wire.Move, false, func(*webtest.Site, *testing.T) string { return "/acme/-/placement/move/events?seen=x" }, []string{"placement"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := webtest.New(t)
				var session string
				if tc.admin {
					session = s.Session(t, s.User(t, "admin@acme.test", true))
				} else {
					lead := s.User(t, "lead@acme.test", false)
					s.Member(t, s.Org, lead, "owner")
					session = s.Session(t, lead)
				}
				k := s.SocketAs(t, session)
				defer endSocket(k)
				k.Send(sub(1, tc.url(s, t)))
				synctest.Wait()
				time.Sleep(50 * time.Millisecond)
				checkKind(t, tc.kind, k.Frames(), tc.want...)
			})
		})
	}
}
