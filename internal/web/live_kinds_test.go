package web_test

import (
	"context"
	"encoding/json"
	"net/http"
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
	envh "github.com/FyrmForge/stackr/internal/web/handler/env"
	"github.com/FyrmForge/stackr/internal/web/handler/tile"
	"github.com/FyrmForge/stackr/internal/web/webtest"
)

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
		if r.Method != http.MethodGet || (!strings.HasSuffix(r.Path, "/events") && !strings.HasSuffix(r.Path, "/live") &&
			!strings.HasSuffix(r.Path, "/logs/stream")) {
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

// TestLiveKinds runs the real handler of each kind through a socket: its first
// events, and for the rows with a change, the event that change sends.
// Not driven here: metrics and the tunnel, whose points come from a sampler
// round that reads worker metrics, caddy and Postgres (none in the test
// world), and the slice drawer, whose extensions need a slice provisioned from
// an operated Postgres that lists them.
func countOf(xs []string, v string) int {
	n := 0
	for _, x := range xs {
		if x == v {
			n++
		}
	}
	return n
}

func TestLiveKinds(t *testing.T) {
	webtest.RestorePace(t, &stream.PollEvery, &envh.LiveEvery)
	stream.PollEvery, envh.LiveEvery = 10*time.Millisecond, 0
	prev := tile.LiveEvery
	tile.LiveEvery = 0
	defer func() { tile.LiveEvery = prev }()
	var pgID, connID, nodeID string // made by a row's url, changed by its act
	for _, tc := range []struct {
		name  string
		kind  wire.Kind
		admin bool
		url   func(s *webtest.Site, t *testing.T) string
		want  []string
		act   func(s *webtest.Site, t *testing.T) // the change, once the first events are in
		after string                              // the event the change sends
	}{
		{"canvas", wire.Canvas, false, func(*webtest.Site, *testing.T) string { return "/acme/shop/dev/-/events" }, nil, nil, ""},
		{"connectors", wire.Flip, true, func(*webtest.Site, *testing.T) string {
			return "/-/admin/connectors/live?was=" + stream.Mark("old")
		}, []string{"connectors"}, nil, ""},
		{"tsheld", wire.Flip, true, func(*webtest.Site, *testing.T) string {
			return "/-/admin/domains/live?was=" + stream.Mark("old")
		}, []string{"tsheld"}, nil, ""},
		{"cluster", wire.Cluster, true, func(*webtest.Site, *testing.T) string { return "/-/cluster/events?n=x" }, []string{"graph"}, nil, ""},
		{"problems", wire.Problems, true, func(*webtest.Site, *testing.T) string { return "/-/admin/problems/events" }, []string{"problems"}, nil, ""},
		{"overview", wire.Overview, true, func(*webtest.Site, *testing.T) string { return "/-/admin/overview/events" }, []string{"overview"}, nil, ""},
		{"address", wire.Address, true, func(*webtest.Site, *testing.T) string { return "/-/admin/address/events?n=x" }, []string{"changes"}, nil, ""},
		{"drawer", wire.Drawer, false, func(*webtest.Site, *testing.T) string {
			return "/acme/shop/dev/-/tiles/api/live?tab=status"
		}, []string{"actions", "status"}, nil, ""},
		{"job", wire.Job, false, func(s *webtest.Site, t *testing.T) string {
			return "/acme/-/jobs/" + s.QueuedJob(t, s.Org, s.Tile.ID) + "/events"
		}, []string{"update"}, nil, ""},
		{"move", wire.Move, false, func(*webtest.Site, *testing.T) string { return "/acme/-/placement/move/events?seen=x" }, []string{"placement"}, nil, ""},
		{"instance", wire.Drawer, false, func(s *webtest.Site, t *testing.T) string {
			pg, err := s.Orch.CreateOperatedTile(context.Background(), service.Tile{EnvironmentID: s.Tile.Env, Name: "pg"}, "postgres", 0)
			must(t, err)
			pgID = pg.ID
			return "/acme/shop/dev/-/instances/" + pg.Slug + "/live?tab=status"
		}, []string{"actions", "overview"}, func(s *webtest.Site, _ *testing.T) { s.TileState(pgID, "exited") }, "word"},
		{"connector", wire.Drawer, false, func(s *webtest.Site, t *testing.T) string {
			connID = s.Install(t, servicetest.InstallSpec{Org: &s.Org})
			return "/acme/-/xconnectors/" + connID + "/live?tab=status"
		}, []string{"status"}, func(s *webtest.Site, t *testing.T) {
			s.InstallProblem(t, connID, "quota", "Quota is low.", time.Now())
		}, "word"},
		{"node address", wire.Address, true, func(s *webtest.Site, t *testing.T) string {
			nodeID = s.Worker(t, "h4", "fp")
			return "/-/admin/nodes/" + nodeID + "/address/events?n=x"
		}, []string{"address"}, func(s *webtest.Site, t *testing.T) {
			n, err := s.Store.Nodes.Get(context.Background(), nodeID)
			must(t, err)
			n.PublicIP = "198.51.100.8"
			must(t, s.Store.Nodes.Update(context.Background(), n))
		}, "address"},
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
				if tc.act == nil {
					return
				}
				before := countOf(lsEvents(t, k.Frames(), 1), tc.after)
				tc.act(s, t)
				synctest.Wait()
				time.Sleep(4 * time.Second) // a connector drawer polls every 3 s
				if n := countOf(lsEvents(t, k.Frames(), 1), tc.after) - before; n != 1 {
					t.Errorf("%s: the change sent %q %d times, want once: %q", tc.name, tc.after, n, k.Frames())
				}
			})
		})
	}
}
