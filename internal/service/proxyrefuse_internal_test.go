package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

type refuseRig struct {
	o     *Orchestrator
	cfg   json.RawMessage
	syncs atomic.Int32
	seen  []domain.Held
}

func domRow(id, host, raw string) store.Domain {
	return store.Domain{ID: id, Host: host, ContainerPort: 80, HTTPS: true, RawCaddy: raw, ProxyJSON: "{}"}
}

// build makes the config of one tile with the given rows, the way
// proxyConfigs does: refused rows in, route traces out.
func (r *refuseRig) build(t *testing.T, rows ...store.Domain) {
	t.Helper()
	trace := map[string][]domain.RouteRow{}
	in := domain.Install{AdminListen: "0.0.0.0:2019", Refused: r.o.refused.snapshot()}
	in.Routes = func(_, server string, rows []domain.RouteRow) { trace[server] = rows }
	r.seen = nil
	in.OnTile = func(_ string, err error) { r.seen = append(r.seen, domain.HeldRows(err)...) }
	tl := domain.TileRoute{TileID: "t1", Upstreams: []string{"app1"}, Domains: rows}
	cfg, err := domain.Build(in, []domain.TileRoute{tl}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.cfg = cfg
	r.o.refused.remember(cfg, trace)
}

func newRefuseRig() *refuseRig {
	r := &refuseRig{o: &Orchestrator{}}
	r.o.sync = &domain.Syncer{
		Build: func(context.Context) (json.RawMessage, error) { r.syncs.Add(1); return nil, nil },
		Push:  func(context.Context, json.RawMessage) error { return nil },
	}
	return r
}

// caddyAnswer is what Caddy says when the route at which of server is bad.
func caddyAnswer(t *testing.T, cfg json.RawMessage, bad, kind string) error {
	t.Helper()
	var c struct {
		Apps struct {
			HTTP struct {
				Servers map[string]struct {
					Routes []json.RawMessage `json:"routes"`
				} `json:"servers"`
			} `json:"http"`
		} `json:"apps"`
	}
	if err := json.Unmarshal(cfg, &c); err != nil {
		t.Fatal(err)
	}
	for name, s := range c.Apps.HTTP.Servers {
		for i, r := range s.Routes {
			if bytes.Contains(r, []byte(bad)) {
				return fmt.Errorf("caddy POST /load: 400 Bad Request: {\"error\":\"loading config: loading new config: loading http app module: provision http: server %s: setting up route %s: route %d: x\"}", name, kind, i)
			}
		}
	}
	return nil
}

// A route Caddy refuses is replaced and the push repeated, the row is held
// by the next build, and the others are served meanwhile.
func TestRefusedHandlerIsHeldAndTheRestLands(t *testing.T) {
	r := newRefuseRig()
	good := domRow("g", "good.example.com", "")
	bad := domRow("b", "bad.example.com", `{"match":[{"host":["bad.example.com"]}],"handle":[{"handler":"nonesuch"}]}`)
	r.build(t, good, bad)
	var pushed []json.RawMessage
	push := r.o.repairPush(func(_ context.Context, _ string, cfg json.RawMessage) error {
		if err := caddyAnswer(t, cfg, "nonesuch", "handlers"); err != nil {
			return err
		}
		pushed = append(pushed, cfg)
		return nil
	})
	if err := push(context.Background(), "ctl", r.cfg); err != nil {
		t.Fatal(err)
	}
	if len(pushed) != 1 || strings.Contains(string(pushed[0]), "nonesuch") || !strings.Contains(string(pushed[0]), "good.example.com") || !strings.Contains(string(pushed[0]), "bad.example.com") {
		t.Fatalf("pushed %d: %s", len(pushed), pushed)
	}
	if _, ok := r.o.refused.snapshot()["b"]; !ok || len(r.o.refused.snapshot()) != 1 {
		t.Fatalf("refused = %v", r.o.refused.snapshot())
	}
	for i := 0; r.syncs.Load() == 0 && i < 100; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if r.syncs.Load() == 0 {
		t.Error("no sync asked for, so no problem would be raised")
	}
	// the next build holds it by itself and names it
	r.build(t, good, bad)
	if len(r.seen) != 1 || r.seen[0].Addr != "bad.example.com" || strings.Contains(string(r.cfg), "nonesuch") {
		t.Fatalf("held = %+v, config has the handler: %v", r.seen, strings.Contains(string(r.cfg), "nonesuch"))
	}
	// edited, it is tried again
	bad.RawCaddy = `{"match":[{"host":["bad.example.com"]}],"handle":[{"handler":"static_response"}]}`
	r.build(t, good, bad)
	if len(r.seen) != 0 {
		t.Errorf("an edited row is still held: %+v", r.seen)
	}
}

// A matcher Caddy refuses leaves its route out; an error that names no route
// of ours, or none at all, is returned as it is, and the tries are bounded.
func TestRefusedMatcherAndUnattributable(t *testing.T) {
	r := newRefuseRig()
	bad := domRow("b", "bad.example.com", `{"match":[{"host":["xn--z.example.net"]}],"handle":[{"handler":"static_response"}]}`)
	r.build(t, domRow("g", "good.example.com", ""), bad)
	calls := 0
	push := r.o.repairPush(func(_ context.Context, _ string, cfg json.RawMessage) error {
		calls++
		return caddyAnswer(t, cfg, "xn--z", "matchers")
	})
	if err := push(context.Background(), "ctl", r.cfg); err != nil || calls < 2 {
		t.Fatalf("calls %d: %v", calls, err)
	}
	calls = 0
	nope := errors.New("caddy POST /load: 502 Bad Gateway: no route named")
	push = r.o.repairPush(func(context.Context, string, json.RawMessage) error { calls++; return nope })
	if err := push(context.Background(), "ctl", r.cfg); err != nope || calls != 1 {
		t.Fatalf("calls %d: %v", calls, err)
	}
	// the catch-all 404 at the end belongs to no row: never repaired
	calls = 0
	push = r.o.repairPush(func(_ context.Context, _ string, cfg json.RawMessage) error {
		calls++
		return caddyAnswer(t, cfg, `"status_code":404`, "handlers")
	})
	if err := push(context.Background(), "ctl", r.cfg); err == nil || calls != 1 {
		t.Fatalf("calls %d: %v", calls, err)
	}
	// a config that stays bad is tried a bounded number of times
	r2 := newRefuseRig()
	rows := []store.Domain{}
	for i := 0; i < 20; i++ {
		rows = append(rows, domRow(fmt.Sprint("b", i), fmt.Sprintf("b%d.example.com", i), `{"handle":[{"handler":"nonesuch"}]}`))
	}
	r2.build(t, rows...)
	calls = 0
	push = r2.o.repairPush(func(_ context.Context, _ string, cfg json.RawMessage) error {
		calls++
		return caddyAnswer(t, cfg, "nonesuch", "handlers")
	})
	if err := push(context.Background(), "ctl", r2.cfg); err == nil || calls != maxRepairs+1 {
		t.Fatalf("calls %d: %v", calls, err)
	}
}

// The words of Caddy's own answers (read from a real one) name the server and
// the route.
func TestRefusedRouteReadsCaddysOwnWords(t *testing.T) {
	for _, c := range []struct {
		answer, server, kind string
		route                int
	}{
		{`{"error":"loading config: loading new config: loading http app module: provision http: server http: setting up route matchers: route 1: loading matcher modules: module name 'host': provision http.matchers.host: converting hostname 'xn--z.example.net' to ASCII: idna: invalid label \"z\""}`, "http", "matchers", 1},
		{`{"error":"loading config: loading new config: loading http app module: provision http: server https: setting up route handlers: route 12: loading handler modules: position 0: loading module 'nonesuch': unknown module: http.handlers.nonesuch"}`, "https", "handlers", 12},
	} {
		m := refusedRoute.FindStringSubmatch("caddy POST /load: 400 Bad Request: " + c.answer)
		if m == nil || m[1] != c.server || m[2] != c.kind || m[3] != fmt.Sprint(c.route) {
			t.Errorf("%s: %q", c.answer, m)
		}
	}
}
