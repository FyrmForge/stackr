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
	in := domain.Install{AdminListen: "0.0.0.0:2019", Refused: r.o.refused.snapshot(), RefusedWhy: r.o.refused.whys()}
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

// refuseWhen is a Caddy that refuses the first route (servers in name order)
// that pred accepts, as the matcher or the handler of it.
func refuseWhen(t *testing.T, kind string, pred func(r map[string]any) bool, pushed *[]json.RawMessage) func(context.Context, string, json.RawMessage) error {
	return func(_ context.Context, _ string, cfg json.RawMessage) error {
		var c struct {
			Apps struct {
				HTTP struct {
					Servers map[string]struct {
						Routes []map[string]any `json:"routes"`
					} `json:"servers"`
				} `json:"http"`
			} `json:"apps"`
		}
		if err := json.Unmarshal(cfg, &c); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"http", "https"} {
			for i, r := range c.Apps.HTTP.Servers[name].Routes {
				if pred(r) {
					return fmt.Errorf("caddy POST /load: 400 Bad Request: {\"error\":\"server %s: setting up route %s: route %d: x\"}", name, kind, i)
				}
			}
		}
		*pushed = append(*pushed, cfg)
		return nil
	}
}

// When Caddy refuses one route of a row, all routes of the row go, replaced
// by its held 503, in every server, before anything else is built: no
// request reaches the app without its gates, the neighbours serve.
func TestRefusedRowGoesWholeNotRoute(t *testing.T) {
	has := func(r map[string]any, s string) bool { b, _ := json.Marshal(r); return strings.Contains(string(b), s) }
	for _, c := range []struct {
		name, kind string
		pred       func(r map[string]any) bool
	}{
		{"the guard", "matchers", func(r map[string]any) bool { return has(r, `"visitors"`) }},
		{"the app route", "handlers", func(r map[string]any) bool { return has(r, `"authentication"`) }},
		{"the host", "matchers", func(r map[string]any) bool { return has(r, `"bad.example.com"`) && !has(r, `"/open"`) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRefuseRig()
			bad := domRow("bad", "bad.example.com", "")
			bad.Path = "/admin"
			bad.ProxyJSON = `{"allow":["10.0.0.0/8"],"basic_auth":{"user":"u","password":"pw"}}`
			root := domRow("root", "bad.example.com", "")
			root.Path = "/open"
			r.build(t, domRow("good", "good.example.com", ""), root, bad)
			var pushed []json.RawMessage
			push := r.o.repairPush(refuseWhen(t, c.kind, c.pred, &pushed))
			if err := push(context.Background(), "ctl", r.cfg); err != nil || len(pushed) != 1 {
				t.Fatalf("%d pushed: %v", len(pushed), err)
			}
			var cfg struct {
				Apps struct {
					HTTP struct {
						Servers map[string]struct {
							Routes []map[string]any `json:"routes"`
						} `json:"servers"`
					} `json:"http"`
				} `json:"apps"`
			}
			if err := json.Unmarshal(pushed[0], &cfg); err != nil {
				t.Fatal(err)
			}
			for name, s := range cfg.Apps.HTTP.Servers {
				seenGood, seenRoot, seenSemi := false, false, false
				for _, rt := range s.Routes {
					seenSemi = seenSemi || has(rt, "path_regexp") && has(rt, "503") && has(rt, "bad.example.com")
					if has(rt, "/admin") && (has(rt, "authentication") || has(rt, "visitors") || has(rt, "reverse_proxy")) {
						t.Errorf("%s: a route of the refused row is left: %v", name, rt)
					}
					seenGood = seenGood || has(rt, "good.example.com") && has(rt, "reverse_proxy")
					seenRoot = seenRoot || has(rt, "/open") && has(rt, "reverse_proxy")
				}
				if !seenSemi && c.name != "the host" {
					t.Errorf("%s: /admin;x=1 is not held with the row", name)
				}
				if !seenGood || !seenRoot && c.name != "the host" {
					t.Errorf("%s: the neighbours are not served (good %v, root %v)", name, seenGood, seenRoot)
				}
			}
		})
	}
}

// A raw row that matches its path by one path_regexp of its own is not a ; and
// \ copy: the repair gives it the plain hold of the row, not only the hold of
// the ; and \ spellings.
func TestRefusedRawRegexpRowGetsTheMainHold(t *testing.T) {
	r := newRefuseRig()
	raw := domRow("raw", "bad.example.com", `{"match":[{"host":["bad.example.com"],"path_regexp":{"pattern":"^/admin"}}],"handle":[{"handler":"static_response","body":"RAWBAD"}]}`)
	raw.Path = "/admin"
	root := domRow("root", "bad.example.com", "")
	root.Path = "/open"
	r.build(t, root, raw)
	var pushed []json.RawMessage
	push := r.o.repairPush(refuseWhen(t, "handlers", func(m map[string]any) bool {
		b, _ := json.Marshal(m)
		return strings.Contains(string(b), "RAWBAD")
	}, &pushed))
	if err := push(context.Background(), "ctl", r.cfg); err != nil || len(pushed) != 1 {
		t.Fatalf("%d pushed: %v", len(pushed), err)
	}
	var cfg struct {
		Apps struct {
			HTTP struct {
				Servers map[string]struct {
					Routes []map[string]any `json:"routes"`
				} `json:"servers"`
			} `json:"http"`
		} `json:"apps"`
	}
	if err := json.Unmarshal(pushed[0], &cfg); err != nil {
		t.Fatal(err)
	}
	for name, s := range cfg.Apps.HTTP.Servers {
		plain := false
		for _, rt := range s.Routes {
			b, _ := json.Marshal(rt)
			j := string(b)
			plain = plain || strings.Contains(j, `"/admin/*"`) && strings.Contains(j, "503")
		}
		if !plain {
			t.Errorf("%s: the refused raw row has no plain hold of /admin", name)
		}
		semi := false
		for _, rt := range s.Routes {
			b, _ := json.Marshal(rt)
			semi = semi || strings.Contains(string(b), "503") && strings.Contains(string(b), "path_regexp") && strings.Contains(string(b), `"/admin/*"`)
		}
		if !semi {
			t.Errorf("%s: the refused raw row does not hold /admin;x=1", name)
		}
	}
}

// The repair of an ordinary row with no gate holds its own path only: it had no
// copy for the ; and \ spellings in the build, and /v2/api/items;p=2 belongs to
// the root row of the host.
func TestRefusedUngatedRowHoldsItsPathOnly(t *testing.T) {
	r := newRefuseRig()
	api := domRow("api", "bad.example.com", "")
	api.Path = "/api"
	root := domRow("root", "bad.example.com", "")
	r.build(t, root, api)
	var pushed []json.RawMessage
	push := r.o.repairPush(refuseWhen(t, "handlers", func(m map[string]any) bool {
		b, _ := json.Marshal(m)
		return strings.Contains(string(b), "reverse_proxy") && strings.Contains(string(b), `"/api"`)
	}, &pushed))
	if err := push(context.Background(), "ctl", r.cfg); err != nil || len(pushed) != 1 {
		t.Fatalf("%d pushed: %v", len(pushed), err)
	}
	if strings.Contains(string(pushed[0]), "path_regexp") {
		t.Errorf("the repair of an ungated row added a ; and \\ matcher: %s", pushed[0])
	}
	if !strings.Contains(string(pushed[0]), `"/api/*"`) || !strings.Contains(string(pushed[0]), "503") {
		t.Errorf("the row is not held at /api: %s", pushed[0])
	}
}

// A raw row whose regexp happens to be the text of a ; and \ copy is still a
// raw route, not a copy: it gets the plain hold of its row.
func TestRefusedRawRowWithTheCopyPatternGetsThePlainHold(t *testing.T) {
	r := newRefuseRig()
	pat, _ := json.Marshal(`(?is)^(?:.*[/\\])?;*admin(?:;[^/\\]*)?(?:[/\\].*)?$`)
	raw := domRow("raw", "bad.example.com", `{"match":[{"host":["bad.example.com"],"path_regexp":{"pattern":`+string(pat)+`}}],"handle":[{"handler":"static_response","body":"RAWBAD"}]}`)
	raw.Path = "/admin"
	r.build(t, domRow("root", "bad.example.com", ""), raw)
	var pushed []json.RawMessage
	push := r.o.repairPush(refuseWhen(t, "handlers", func(m map[string]any) bool {
		b, _ := json.Marshal(m)
		return strings.Contains(string(b), "RAWBAD")
	}, &pushed))
	if err := push(context.Background(), "ctl", r.cfg); err != nil || len(pushed) != 1 {
		t.Fatalf("%d pushed: %v", len(pushed), err)
	}
	if !strings.Contains(string(pushed[0]), `"/admin/*"`) {
		t.Errorf("the raw row has no plain hold of /admin: %s", pushed[0])
	}
}
