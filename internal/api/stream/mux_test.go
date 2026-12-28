package stream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/labstack/echo/v5"
	echomw "github.com/labstack/echo/v5/middleware"

	"github.com/FyrmForge/stackr/internal/api/stream/wire"
)

var errPipe = errors.New("pipe closed")

// pipe is the socket in memory. A test that does not read out is a browser
// that stopped reading. As with the real library, cancelling the ctx of a
// read or write kills the connection, and no close code can follow.
type pipe struct {
	in, out chan []byte
	closed  chan struct{}
	once    sync.Once
	code    atomic.Int64
}

func newPipe() *pipe {
	return &pipe{in: make(chan []byte), out: make(chan []byte), closed: make(chan struct{})}
}

func (p *pipe) kill(code websocket.StatusCode) {
	p.once.Do(func() { p.code.Store(int64(code)); close(p.closed) })
}

func (p *pipe) Read(ctx context.Context) ([]byte, error) {
	select {
	case b := <-p.in:
		return b, nil
	case <-p.closed:
		return nil, errPipe
	case <-ctx.Done():
		p.kill(-1)
		return nil, ctx.Err()
	}
}

func (p *pipe) Write(ctx context.Context, b []byte) error {
	select {
	case p.out <- b:
		return nil
	case <-p.closed:
		return errPipe
	case <-ctx.Done():
		p.kill(-1)
		return ctx.Err()
	}
}

func (p *pipe) Close(code websocket.StatusCode, _ string) error {
	p.kill(code)
	return nil
}

func (p *pipe) send(t *testing.T, s string) {
	t.Helper()
	select {
	case p.in <- []byte(s):
	case <-p.closed:
		t.Fatal("socket closed, cannot send " + s)
	case <-time.After(10 * time.Second):
		t.Fatal("reader stuck on " + s)
	}
}

func (p *pipe) sub(t *testing.T, id int, url string) {
	t.Helper()
	p.send(t, fmt.Sprintf(`{"op":"sub","id":%d,"url":%q}`, id, url))
}

func (p *pipe) unsub(t *testing.T, id int) {
	t.Helper()
	p.send(t, fmt.Sprintf(`{"op":"unsub","id":%d}`, id))
}

type got struct {
	Op     string
	ID     int
	Kind   string
	Event  string
	Data   string
	Last   string
	Status int
}

func (g got) String() string {
	switch g.Op {
	case "open":
		return fmt.Sprintf("open %d %s", g.ID, g.Kind)
	case "closed":
		return fmt.Sprintf("closed %d %d", g.ID, g.Status)
	}
	return fmt.Sprintf("event %d %s %s", g.ID, g.Event, g.Data)
}

func (p *pipe) recv(t *testing.T) got {
	t.Helper()
	select {
	case b := <-p.out:
		var g got
		if err := json.Unmarshal(b, &g); err != nil {
			t.Fatal(err)
		}
		return g
	case <-time.After(10 * time.Second):
		t.Fatal("no frame")
		return got{}
	}
}

func (p *pipe) want(t *testing.T, frames ...string) {
	t.Helper()
	for _, w := range frames {
		if g := p.recv(t).String(); g != w {
			t.Fatalf("frame %q, want %q", g, w)
		}
	}
}

// drain reads until the socket has been quiet for three polls.
func (p *pipe) drain(t *testing.T) (all []got) {
	t.Helper()
	for {
		select {
		case b := <-p.out:
			var g got
			if err := json.Unmarshal(b, &g); err != nil {
				t.Fatal(err)
			}
			all = append(all, g)
		case <-time.After(3 * PollEvery):
			return all
		}
	}
}

func (p *pipe) quiet(t *testing.T) {
	t.Helper()
	select {
	case b := <-p.out:
		t.Fatalf("frame %.200s, want none", b)
	case <-time.After(3 * time.Second):
	}
}

// panel serves h at /t/canvas and /t/flip with a check that always passes.
func panel(h echo.HandlerFunc, m ...echo.MiddlewareFunc) *echo.Echo {
	return panelOf(allow, h, m...)
}

// panelOf is panel with its own stored check, put in place by check before m.
func panelOf(check func(*echo.Context), h echo.HandlerFunc, m ...echo.MiddlewareFunc) *echo.Echo {
	e := echo.New()
	e.Use(func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error { check(c); return next(c) }
	})
	e.Use(m...)
	e.Use(Allow)
	g := e.Group("/t")
	GET(g, "/canvas", wire.Canvas, h)
	GET(g, "/flip", wire.Flip, h)
	return e
}

// canvasOf sends "<n> <version>" as graph whenever version moves.
func canvasOf(version *atomic.Int64, pad int) echo.HandlerFunc {
	return func(c *echo.Context) error {
		n, sent := c.QueryParam("n"), int64(-1)
		return Watch(c, func(context.Context) ([]Msg, error) {
			v := version.Load()
			if v == sent {
				return nil, nil
			}
			sent = v
			return []Msg{{Name: "graph", Body: HTML(fmt.Sprintf("%s %d%s", n, v, strings.Repeat("x", pad)))}}, nil
		})
	}
}

func anyKind(wire.Kind) bool { return true }

// bubble runs f on the fake clock with the poll interval fixed: other tests
// of the package leave it changed.
func bubble(t *testing.T, f func(t *testing.T)) {
	t.Helper()
	old := PollEvery
	PollEvery = 500 * time.Millisecond
	t.Cleanup(func() { PollEvery = old })
	synctest.Test(t, f)
}

// dial serves one socket; hangup is the server stopping it. Both the socket
// and every handler have ended when the test returns.
func dial(t *testing.T, e *echo.Echo, hs *http.Request) (p *pipe, m *mux, hangup func()) {
	t.Helper()
	if hs == nil {
		hs = httptest.NewRequest("GET", "/-/live/ui", nil)
	}
	p = newPipe()
	m = newMux(p, e, hs, anyKind)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { m.serve(ctx); close(done) }()
	hangup = func() { cancel(); <-done }
	t.Cleanup(hangup)
	return p, m, hangup
}

func running(t *testing.T, want int) {
	t.Helper()
	synctest.Wait()
	if n := Active(); n != want {
		t.Fatalf("Active() = %d, want %d", n, want)
	}
}

func held(m *mux) (events, bytes int) {
	synctest.Wait()
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.events, m.bytes
}

func TestMuxOpenAndEvents(t *testing.T) {
	bubble(t, func(t *testing.T) {
		var v atomic.Int64
		p, _, _ := dial(t, panel(canvasOf(&v, 0)), nil)
		p.sub(t, 1, "/t/canvas?n=a")
		p.want(t, "open 1 canvas", "event 1 graph a 0")
		p.sub(t, 2, "/t/canvas?n=b")
		p.want(t, "open 2 canvas", "event 2 graph b 0")
		v.Store(1)
		two := []string{p.recv(t).String(), p.recv(t).String()}
		slices.Sort(two)
		if !slices.Equal(two, []string{"event 1 graph a 1", "event 2 graph b 1"}) {
			t.Fatal(two)
		}
		running(t, 2)
	})
}

// data is what a browser would see as e.data; last is the SSE id.
func TestMuxData(t *testing.T) {
	bubble(t, func(t *testing.T) {
		p, _, _ := dial(t, panel(func(c *echo.Context) error {
			start(c)
			if c.QueryParam("n") == "json" {
				_ = event(c, "connectors", map[string]string{"a": "<"})
				return event(c, "connectors", nil)
			}
			if err := eventID(c, "footer:x", "7", HTML("<a>\r\nb\rc\n")); err != nil {
				return err
			}
			return event(c, "connectors", map[string]string{"a": "<"})
		}), nil)
		p.sub(t, 1, "/t/canvas")
		p.want(t, "open 1 canvas")
		if g := p.recv(t); g.Data != "<a>\nb\nc\n" || g.Last != "7" {
			t.Fatalf("data %q last %q", g.Data, g.Last)
		}
		p.want(t, "closed 1 500") // connectors is not a canvas event
		p.sub(t, 2, "/t/flip")
		p.want(t, "open 2 flip", "closed 2 500") // footer:x is not a flip event
		p.sub(t, 3, "/t/flip?n=json")
		p.want(t, "open 3 flip", `event 3 connectors {"a":"\u003c"}`, "event 3 connectors null", "closed 3 0")
	})
}

func TestMuxUnsub(t *testing.T) {
	bubble(t, func(t *testing.T) {
		var v atomic.Int64
		p, _, _ := dial(t, panel(canvasOf(&v, 0)), nil)
		p.sub(t, 1, "/t/canvas?n=a")
		p.want(t, "open 1 canvas", "event 1 graph a 0")
		p.unsub(t, 1)
		p.unsub(t, 99)
		v.Store(1)
		p.quiet(t)
		running(t, 0)
	})
}

func TestMuxClosedStatus(t *testing.T) {
	for _, tc := range []struct {
		name string
		h    echo.HandlerFunc
		want int
	}{
		{"refused", func(c *echo.Context) error { return echo.NewHTTPError(403, "no") }, 403},
		{"plain answer", func(c *echo.Context) error { return c.String(200, "hi") }, 200},
		{"nothing written", func(c *echo.Context) error { return nil }, 200},
		{"redirect", func(c *echo.Context) error { return c.Redirect(303, "/login") }, 303},
		{"ended", func(c *echo.Context) error {
			n := 0
			return Watch(c, func(context.Context) ([]Msg, error) {
				if n++; n > 1 {
					return nil, ErrEnd
				}
				return nil, nil
			})
		}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bubble(t, func(t *testing.T) {
				p, _, _ := dial(t, panel(tc.h), nil)
				p.sub(t, 1, "/t/canvas")
				if tc.want == 0 {
					p.want(t, "open 1 canvas")
				}
				p.want(t, fmt.Sprintf("closed 1 %d", tc.want))
				running(t, 0)
			})
		})
	}
}

func TestMuxBroken(t *testing.T) {
	watch := func(msg Msg) echo.HandlerFunc {
		return func(c *echo.Context) error {
			return Watch(c, func(context.Context) ([]Msg, error) { return []Msg{msg}, nil })
		}
	}
	for _, tc := range []struct {
		name, route string
		h           echo.HandlerFunc
	}{
		{"undeclared event", "canvas", watch(Msg{Name: "nope", Body: HTML("x")})},
		{"wrong body class", "canvas", watch(Msg{Name: "graph", Body: "x"})},
		{"frame over the bound", "canvas", watch(Msg{Name: "graph", Body: HTML(strings.Repeat("x", maxEvent))})},
		{"failing poll", "canvas", func(c *echo.Context) error {
			n := 0
			return Watch(c, func(context.Context) ([]Msg, error) {
				if n++; n > 1 {
					return nil, errors.New("boom")
				}
				return nil, nil
			})
		}},
		{"body that cannot be encoded", "flip", func(c *echo.Context) error {
			start(c)
			return event(c, "connectors", func() {})
		}},
		{"panic after open", "canvas", func(c *echo.Context) error {
			start(c)
			panic("boom")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bubble(t, func(t *testing.T) {
				p, _, _ := dial(t, panel(tc.h), nil)
				p.sub(t, 1, "/t/"+tc.route)
				p.want(t, "open 1 "+tc.route, "closed 1 500")
				running(t, 0)
			})
		})
	}
}

// A canvas of a thousand apps is over the queue's bytes in one frame: it goes
// out once the queue is empty, and the sub lives on.
func TestMuxBigFrame(t *testing.T) {
	bubble(t, func(t *testing.T) {
		body := strings.Repeat("x", maxBytes+1)
		n := 0
		p, m, _ := dial(t, panel(func(c *echo.Context) error {
			return Watch(c, func(context.Context) ([]Msg, error) {
				if n++; n > 2 {
					return nil, nil
				}
				return []Msg{{Name: "footer:1", Body: HTML("f")}, {Name: "graph", Body: HTML(body)}}, nil
			})
		}), nil)
		p.sub(t, 1, "/t/canvas")
		p.want(t, "open 1 canvas")
		time.Sleep(5 * time.Second) // the browser does not read: one big frame is held, never two
		if _, b := held(m); b > maxEvent {
			t.Errorf("holds %d bytes", b)
		}
		for i := range 4 {
			g := p.recv(t)
			if want := []int{1, len(body)}[i%2]; g.Op != "event" || len(g.Data) != want {
				t.Fatalf("frame %d = %s, %d bytes, want an event of %d", i, g.Op, len(g.Data), want)
			}
		}
	})
}

// The server's Recover answers a panic itself before the stream opened.
func TestMuxPanicUnderRecover(t *testing.T) {
	bubble(t, func(t *testing.T) {
		p, _, _ := dial(t, panel(func(*echo.Context) error { panic("boom") }, echomw.Recover()), nil)
		p.sub(t, 1, "/t/canvas")
		p.want(t, "closed 1 500")
	})
}

func TestMuxPanicLeavesOthers(t *testing.T) {
	bubble(t, func(t *testing.T) {
		var v atomic.Int64
		ok := canvasOf(&v, 0)
		p, _, _ := dial(t, panel(func(c *echo.Context) error {
			if c.QueryParam("n") == "bad" {
				panic("boom")
			}
			return ok(c)
		}), nil)
		p.sub(t, 1, "/t/canvas?n=a")
		p.want(t, "open 1 canvas", "event 1 graph a 0")
		p.sub(t, 2, "/t/canvas?n=bad")
		p.want(t, "closed 2 500")
		v.Store(1)
		p.want(t, "event 1 graph a 1")
		running(t, 1)
	})
}

// A panic is logged even when nobody waits for the sub any more.
func TestMuxPanicAfterUnsubIsLogged(t *testing.T) {
	var log bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	bubble(t, func(t *testing.T) {
		p, _, hangup := dial(t, panel(func(c *echo.Context) error {
			start(c)
			<-c.Request().Context().Done()
			panic("late boom")
		}), nil)
		p.sub(t, 1, "/t/canvas")
		p.want(t, "open 1 canvas")
		p.unsub(t, 1)
		p.quiet(t)
		hangup()
	})
	if !strings.Contains(log.String(), "late boom") || !strings.Contains(log.String(), "stack=") {
		t.Fatalf("log %q", log.String())
	}
}

// Stop reaches a socket served by ServeMux.
func TestServeMuxStops(t *testing.T) {
	bubble(t, func(t *testing.T) {
		var v atomic.Int64
		p, done := newPipe(), make(chan struct{})
		e := panel(canvasOf(&v, 0))
		go func() {
			ServeMux(p, e, httptest.NewRequest("GET", "/-/live/ui", nil), anyKind)
			close(done)
		}()
		p.sub(t, 1, "/t/canvas?n=a")
		p.want(t, "open 1 canvas", "event 1 graph a 0")
		cancelSockets()
		<-done
		if c := websocket.StatusCode(p.code.Load()); c != websocket.StatusGoingAway {
			t.Fatalf("close code %d, want 1001", c)
		}
		running(t, 0)
		socketsMu.Lock()
		defer socketsMu.Unlock()
		if len(sockets) != 0 {
			t.Fatalf("%d sockets still registered", len(sockets))
		}
	})
}

func TestFits(t *testing.T) {
	type points struct{ N int }
	c := wire.Contract{Events: []wire.Event{
		{Name: "footer:*", Body: wire.HTML},
		{Name: "points", Body: wire.JSON, Types: []string{fmt.Sprintf("%T", points{})}},
		{Name: "moved", Body: wire.Trigger},
		{Name: "end", Body: wire.End},
	}}
	for _, tc := range []struct {
		name string
		body any
		want bool
	}{
		{"footer:1", HTML("x"), true},
		{"footer:1", "x", false},
		{"footer:", HTML("x"), false},
		{"points", points{}, true},
		{"points", map[string]int{}, false},
		{"points", HTML("x"), false},
		{"points", nil, false},
		{"moved", 3, true},
		{"end", nil, true},
		{"other", HTML("x"), false},
	} {
		if got := fits(c, tc.name, tc.body); got != tc.want {
			t.Errorf("fits(%s, %T) = %v", tc.name, tc.body, got)
		}
	}
}

// A browser that stops reading holds at most the bound, and on reading again
// gets frames in order with each sub's newest state last.
func TestMuxStalledReader(t *testing.T) {
	for _, tc := range []struct {
		name      string
		subs, pad int
		events    int
	}{
		{"by count", 20, 0, maxEvents},
		{"by bytes", 5, 700 << 10, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bubble(t, func(t *testing.T) {
				var v atomic.Int64
				p, m, _ := dial(t, panel(canvasOf(&v, tc.pad)), nil)
				for i := 1; i <= tc.subs; i++ {
					p.sub(t, i, fmt.Sprintf("/t/canvas?n=%d", i))
				}
				for i := range 5 {
					v.Store(int64(i))
					time.Sleep(time.Second)
					if n, b := held(m); n > tc.events || b > maxBytes {
						t.Fatalf("holds %d frames, %d bytes", n, b)
					}
				}
				if n, _ := held(m); n != tc.events {
					t.Fatalf("holds %d frames, want %d", n, tc.events)
				}
				last := map[int]string{}
				seen := map[int]int{}
				for _, g := range p.drain(t) {
					if g.Op != "event" {
						continue
					}
					var n, ver int
					if _, err := fmt.Sscanf(g.Data, "%d %d", &n, &ver); err != nil || n != g.ID {
						t.Fatalf("frame %.40s under id %d", g.Data, g.ID)
					}
					if ver < seen[g.ID] {
						t.Fatalf("sub %d went back from %d to %d", g.ID, seen[g.ID], ver)
					}
					seen[g.ID] = ver
					last[g.ID] = strings.TrimRight(g.Data, "x")
				}
				for i := 1; i <= tc.subs; i++ {
					if want := fmt.Sprintf("%d 4", i); last[i] != want {
						t.Errorf("sub %d ends at %q, want %q", i, last[i], want)
					}
				}
				if n, b := held(m); n != 0 || b != 0 {
					t.Errorf("still holds %d frames, %d bytes", n, b)
				}
			})
		})
	}
}

// The frame being written counts as held until its write is done.
func TestMuxInFlightCounts(t *testing.T) {
	bubble(t, func(t *testing.T) {
		p, m, _ := dial(t, panel(func(c *echo.Context) error {
			start(c)
			for event(c, "graph", HTML("x")) == nil {
			}
			return nil
		}), nil)
		p.sub(t, 1, "/t/canvas")
		p.want(t, "open 1 canvas")
		synctest.Wait() // the writer now holds an event frame
		m.mu.Lock()
		events, queued := m.events, len(m.q)
		m.mu.Unlock()
		if events != maxEvents || queued != maxEvents-1 {
			t.Fatalf("held %d with %d queued", events, queued)
		}
	})
}

func TestMuxFullQueue(t *testing.T) {
	bubble(t, func(t *testing.T) {
		var v atomic.Int64
		p, m, hangup := dial(t, panel(canvasOf(&v, 0)), nil)
		for i := 1; i <= 20; i++ {
			p.sub(t, i, "/t/canvas?n=a")
		}
		time.Sleep(time.Second)
		if n, _ := held(m); n != maxEvents {
			t.Fatalf("holds %d", n)
		}
		for i := 11; i <= 20; i++ {
			p.unsub(t, i) // the reader never waits on the queue
		}
		time.Sleep(time.Second)
		running(t, 10)
		hangup() // every waiting producer returns, or this never does
		running(t, 0)
	})
}

func TestMuxSecondSocket(t *testing.T) {
	bubble(t, func(t *testing.T) {
		var v atomic.Int64
		e := panel(canvasOf(&v, 0))
		stuck, _, _ := dial(t, e, nil)
		for i := 1; i <= 20; i++ {
			stuck.sub(t, i, "/t/canvas?n=a")
		}
		p, _, _ := dial(t, e, nil)
		p.sub(t, 1, "/t/canvas?n=b")
		p.want(t, "open 1 canvas", "event 1 graph b 0")
		for i := 1; i <= 10; i++ {
			v.Store(int64(i))
			from := time.Now()
			p.want(t, fmt.Sprintf("event 1 graph b %d", i))
			if d := time.Since(from); d > PollEvery {
				t.Fatalf("frame took %s", d)
			}
		}
	})
}

func TestMuxWriteLimit(t *testing.T) {
	bubble(t, func(t *testing.T) {
		var v atomic.Int64
		p, _, _ := dial(t, panel(canvasOf(&v, 0)), nil)
		p.sub(t, 1, "/t/canvas?n=a")
		p.sub(t, 2, "/t/canvas?n=b")
		time.Sleep(writeLimit - time.Second)
		running(t, 2)
		time.Sleep(3 * time.Second)
		running(t, 0)
		select {
		case <-p.closed:
		default:
			t.Fatal("socket still open")
		}
	})
}

func TestMuxSubLimit(t *testing.T) {
	bubble(t, func(t *testing.T) {
		var v atomic.Int64
		p, _, _ := dial(t, panel(canvasOf(&v, 0)), nil)
		for i := 1; i <= maxSubs; i++ {
			p.sub(t, i, "/t/canvas?n=a")
			p.recv(t)
			p.recv(t)
		}
		p.sub(t, maxSubs+1, "/t/canvas?n=a")
		p.want(t, fmt.Sprintf("closed %d 429", maxSubs+1))
		running(t, maxSubs)
		p.unsub(t, 1)
		time.Sleep(PollEvery) // a handler counts until it has returned
		running(t, maxSubs-1)
		p.sub(t, maxSubs+2, "/t/canvas?n=z")
		p.want(t, fmt.Sprintf("open %d canvas", maxSubs+2), fmt.Sprintf("event %d graph z 0", maxSubs+2))
	})
}

// Answers never wait for the queue, so a browser that only asks and never
// reads loses its socket.
func TestMuxControlFlood(t *testing.T) {
	bubble(t, func(t *testing.T) {
		p, m, _ := dial(t, panel(func(*echo.Context) error { return nil }), nil)
		for i := 1; i <= maxControl; i++ {
			p.sub(t, i, "bad")
		}
		synctest.Wait()
		if m.ctx.Err() != nil {
			t.Fatal("dropped at the bound")
		}
		p.sub(t, maxControl+1, "bad")
		<-p.closed
	})
}

func TestMuxBadMessages(t *testing.T) {
	for _, tc := range []struct{ name, msg string }{
		{"not json", "{"},
		{"unknown op", `{"op":"x","id":2}`},
		{"no op", `null`},
		{"wrong type", `{"op":"sub","id":"2","url":"/t/canvas"}`},
		{"negative id", `{"op":"unsub","id":-1}`},
		{"reused id", `{"op":"sub","id":5,"url":"/t/canvas"}`},
		{"falling id", `{"op":"sub","id":4,"url":"/t/canvas"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bubble(t, func(t *testing.T) {
				var v atomic.Int64
				p, _, _ := dial(t, panel(canvasOf(&v, 0)), nil)
				p.send(t, `{"op":"sub","id":5,"url":"/t/canvas?n=a","extra":{"a":1}}`)
				p.want(t, "open 5 canvas", "event 5 graph a 0")
				p.send(t, tc.msg)
				<-p.closed
				if c := websocket.StatusCode(p.code.Load()); c != websocket.StatusPolicyViolation {
					t.Fatalf("close code %d, want 1008", c)
				}
				time.Sleep(PollEvery)
				running(t, 0)
			})
		})
	}
}

func TestMuxServerStop(t *testing.T) {
	bubble(t, func(t *testing.T) {
		var v atomic.Int64
		var stops atomic.Int64
		canvas := canvasOf(&v, 0)
		p, _, hangup := dial(t, panel(func(c *echo.Context) error {
			if c.QueryParam("n") == "lines" {
				return Lines(c, make(chan string), func() { stops.Add(1) })
			}
			return canvas(c)
		}), nil)
		p.sub(t, 1, "/t/canvas?n=a")
		p.want(t, "open 1 canvas", "event 1 graph a 0")
		p.sub(t, 2, "/t/canvas?n=lines")
		p.want(t, "open 2 canvas")
		hangup()
		if c := websocket.StatusCode(p.code.Load()); c != websocket.StatusGoingAway {
			t.Fatalf("close code %d, want 1001", c)
		}
		if stops.Load() != 1 {
			t.Fatal("Lines did not release its source")
		}
		running(t, 0)
	})
}

// Stop itself closes a channel of the whole process, so only its socket half
// runs here, with the channel swapped for the "after Stop" case.
func TestStopCancelsSockets(t *testing.T) {
	var n int
	forget := register(func() { n++ })
	gone := register(func() { t.Error("cancelled after it left") })
	gone()
	cancelSockets()
	forget()
	if n != 1 {
		t.Fatalf("cancelled %d times", n)
	}
	old := stopping
	t.Cleanup(func() { stopping = old })
	stopping = make(chan struct{})
	close(stopping)
	register(func() { n++ })()
	if n != 2 {
		t.Fatal("a socket registered after Stop kept running")
	}
}

// cutter hands its sink to the test and sends until refused, then says its
// last word.
func cutter(sinks chan<- *sub, sends int) echo.HandlerFunc {
	return func(c *echo.Context) error {
		s := sinkOf(c)
		start(c)
		sinks <- s
		for range sends {
			if event(c, "graph", HTML("x")) != nil {
				break
			}
		}
		<-c.Request().Context().Done() // the guard card cancels; here the test unsubscribes or hangs up
		return nil
	}
}

func TestMuxCut(t *testing.T) {
	for _, tc := range []struct {
		name    string
		sends   int
		revoked bool
		want    []string
	}{
		{"revoked, queued", 3, true, []string{"open 1 canvas", "event 1 footer:x gone", "closed 1 0"}},
		{"unverified, queued", 3, false, []string{"open 1 canvas", "closed 1 503"}},
		{"revoked, producer waiting", 40, true, []string{"open 1 canvas", "event 1 footer:x gone", "closed 1 0"}},
		{"unverified, producer waiting", 40, false, []string{"open 1 canvas", "closed 1 503"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bubble(t, func(t *testing.T) {
				sinks, cuts := make(chan *sub, 1), make(chan struct{})
				p, m, _ := dial(t, panel(func(c *echo.Context) error {
					s := sinkOf(c)
					start(c)
					sinks <- s
					for range tc.sends {
						if event(c, "graph", HTML("x")) != nil {
							break
						}
					}
					<-cuts
					if event(c, "graph", HTML("late")) == nil && tc.sends > 0 && !tc.revoked {
						t.Error("event accepted after a cut")
					}
					s.lastWord()
					_ = event(c, "footer:x", HTML("gone"))
					return nil
				}), nil)
				p.sub(t, 1, "/t/canvas")
				s := <-sinks
				synctest.Wait()
				s.cut(tc.revoked)
				s.cut(!tc.revoked) // the first cause stays
				if n, _ := held(m); n != 0 {
					t.Fatalf("holds %d event frames after a cut", n)
				}
				close(cuts)
				p.want(t, tc.want...)
				p.quiet(t)
			})
		})
	}
}

// A cut before the stream opened sends no open, whatever the route answers.
func TestMuxCutBeforeOpen(t *testing.T) {
	for _, tc := range []struct {
		name    string
		revoked bool
		refuse  bool
		want    string
	}{
		{"revoked", true, false, "closed 1 0"},
		{"unverified", false, false, "closed 1 503"},
		{"route refuses too", false, true, "closed 1 503"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bubble(t, func(t *testing.T) {
				p, _, _ := dial(t, panel(func(c *echo.Context) error {
					sinkOf(c).cut(tc.revoked)
					if tc.refuse {
						return echo.NewHTTPError(403, "no")
					}
					start(c)
					_ = event(c, "graph", HTML("x"))
					return nil
				}), nil)
				p.sub(t, 1, "/t/canvas")
				p.want(t, tc.want)
				p.quiet(t)
			})
		})
	}
}

// Unsub drops what is queued, and no closed follows.
func TestMuxUnsubPurges(t *testing.T) {
	bubble(t, func(t *testing.T) {
		sinks := make(chan *sub, 1)
		p, m, _ := dial(t, panel(cutter(sinks, 40)), nil)
		p.sub(t, 1, "/t/canvas")
		<-sinks
		synctest.Wait() // the writer has taken open
		p.unsub(t, 1)
		if n, b := held(m); n != 0 || b != 0 {
			t.Fatalf("holds %d frames, %d bytes", n, b)
		}
		p.want(t, "open 1 canvas") // was already being written
		p.quiet(t)
		running(t, 0)
	})
}

func TestMuxInnerRequest(t *testing.T) {
	bubble(t, func(t *testing.T) {
		type key struct{}
		hs := httptest.NewRequest("GET", "/-/live/ui?v=1", nil)
		hs.Host, hs.RemoteAddr = "panel.example", "10.0.0.9:1234"
		for _, h := range []string{
			"Cookie", "X-Forwarded-For", "X-Forwarded-Proto", "X-Real-Ip", "Forwarded", "User-Agent",
			"Upgrade", "Connection", "Sec-WebSocket-Key", "Sec-WebSocket-Version", "HX-Request", "Authorization", "Origin",
		} {
			hs.Header.Set(h, "v-"+h)
		}
		hs.Header.Add("Cookie", "second")
		hs = hs.WithContext(context.WithValue(hs.Context(), key{}, "leak"))
		seen := make(chan *http.Request, 2)
		p, _, _ := dial(t, panel(func(c *echo.Context) error {
			seen <- c.Request()
			return nil
		}), hs)
		p.sub(t, 1, "/t/canvas?n=1")
		p.want(t, "closed 1 200")
		r := <-seen
		want := http.Header{
			"Accept":            {"text/event-stream"},
			"Cookie":            {"v-Cookie", "second"},
			"X-Forwarded-For":   {"v-X-Forwarded-For"},
			"X-Forwarded-Proto": {"v-X-Forwarded-Proto"},
			"X-Real-Ip":         {"v-X-Real-Ip"},
			"Forwarded":         {"v-Forwarded"},
			"User-Agent":        {"v-User-Agent"},
		}
		if !reflect.DeepEqual(r.Header, want) {
			t.Errorf("headers %v", r.Header)
		}
		if r.Method != "GET" || r.Host != hs.Host || r.RemoteAddr != hs.RemoteAddr ||
			r.RequestURI != "/t/canvas?n=1" || r.URL.String() != "/t/canvas?n=1" {
			t.Errorf("request %s %s %s %s %s", r.Method, r.Host, r.RemoteAddr, r.RequestURI, r.URL)
		}
		if r.Context().Value(key{}) != nil {
			t.Error("a value of the handshake context leaked in")
		}
		p.send(t, `{"op":"sub","id":2,"url":"/t/canvas","last":"abc"}`)
		p.want(t, "closed 2 200")
		if r := <-seen; r.Header.Get("Last-Event-ID") != "abc" {
			t.Errorf("Last-Event-ID %q", r.Header.Get("Last-Event-ID"))
		}
	})
}

func TestMuxRefusedURLs(t *testing.T) {
	bubble(t, func(t *testing.T) {
		var hits atomic.Int64
		ran := func(c *echo.Context) error { hits.Add(1); return nil }
		e := panel(ran)
		e.GET("/t/plain", ran)
		p, _, _ := dial(t, e, nil)
		for i, u := range []string{"//host/x", "/t/../t/canvas", "/t/%63anvas", "http://x/t/canvas", "/t/plain", "/nothing"} {
			p.sub(t, i+1, u)
			p.want(t, fmt.Sprintf("closed %d 404", i+1))
		}
		if hits.Load() != 0 {
			t.Fatalf("%d handlers ran", hits.Load())
		}
	})
}

// On the SSE path Lines still watches the process wide stop channel, which the
// fake clock cannot, so this one runs on the real clock.
func TestLinesCancelAndDeadline(t *testing.T) {
	run := func(ctx context.Context) (ended, stopped chan struct{}) {
		ended, stopped = make(chan struct{}), make(chan struct{})
		c := echo.New().NewContext(httptest.NewRequest("GET", "/", nil).WithContext(ctx), httptest.NewRecorder())
		allow(c)
		go func() {
			_ = Lines(c, make(chan string), func() { close(stopped) })
			close(ended)
		}()
		return ended, stopped
	}
	ctx, away := context.WithCancel(context.Background())
	ended, stopped := run(ctx)
	away()
	select {
	case <-ended:
		<-stopped
	case <-time.After(2 * time.Second):
		t.Fatal("Lines kept running for a cancelled request")
	}

	late, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	ch := make(chan string)
	ended = make(chan struct{})
	rec := httptest.NewRecorder()
	c := echo.New().NewContext(httptest.NewRequest("GET", "/", nil).WithContext(late), rec)
	allow(c)
	go func() { _ = Lines(c, ch, func() {}); close(ended) }()
	<-late.Done()
	select {
	case <-ended:
		t.Fatal("a deadline ended Lines")
	case <-time.After(50 * time.Millisecond):
	}
	ch <- "after"
	close(ch)
	<-ended
	if !strings.Contains(rec.Body.String(), `data: "after"`) {
		t.Fatalf("body %q", rec.Body.String())
	}
}

// awaitClosed reads frames until sub id's closed one, and says its status and
// how long after start it came. Other frames are skipped.
func awaitClosed(t *testing.T, p *pipe, start time.Time, id int) (status int, after time.Duration) {
	t.Helper()
	for range 60 {
		select {
		case b := <-p.out:
			var g got
			if err := json.Unmarshal(b, &g); err != nil {
				t.Fatal(err)
			}
			if g.Op == "closed" && g.ID == id {
				return g.Status, time.Since(start)
			}
		case <-time.After(time.Second):
		}
	}
	t.Fatalf("sub %d never closed", id)
	return 0, 0
}

// A revoke of one sub on a socket: its queued events are dropped, it closes
// with status 0, and the other sub goes on.
func TestMuxRevokeDropsOnlyThatSub(t *testing.T) {
	bubble(t, func(t *testing.T) {
		var v atomic.Int64
		bad, good := newCred(), newCred()
		p, m, _ := dial(t, panelOf(func(c *echo.Context) {
			if c.QueryParam("n") == "bad" {
				SetRights(c, bad.rights(""))
			} else {
				SetRights(c, good.rights(""))
			}
		}, canvasOf(&v, 0)), nil)
		p.sub(t, 1, "/t/canvas?n=bad")
		p.sub(t, 2, "/t/canvas?n=good")
		time.Sleep(time.Second) // nobody reads: the events queue up
		v.Store(1)
		time.Sleep(time.Second)
		if n, _ := held(m); n < 4 {
			t.Fatalf("holds %d event frames, want the queued ones", n)
		}
		bad.set(fmt.Errorf("%w: gone", ErrRevoked), nil)
		bad.signal()
		synctest.Wait()
		if n, _ := held(m); n != 2 {
			t.Fatalf("holds %d event frames after the revoke, want good's 2", n)
		}
		v.Store(2)
		frames := p.drain(t)
		var all []string
		for _, g := range frames {
			if g.Op == "event" && g.ID == 1 {
				t.Fatalf("event of the revoked sub: %s", g)
			}
			if g.Op == "closed" && g.ID == 1 && g.Status != 0 {
				t.Fatalf("closed %d, want 0", g.Status)
			}
			all = append(all, g.String())
		}
		if !slices.Contains(all, "event 2 graph good 2") {
			t.Fatalf("good sub stopped: %v", all)
		}
		if !slices.Contains(all, "closed 1 0") {
			t.Fatalf("no closed 1 0: %v", all)
		}
		running(t, 1)
	})
}

// A check that errors, or never answers, cuts the sub exactly 20 s after the
// start of the last good check: here the one at the 10 s tick.
func TestMuxUnverifiedCutsAtMaxAge(t *testing.T) {
	for _, name := range []string{"errors", "hangs", "hangs deaf to ctx"} {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(t *testing.T) {
				f := newCred()
				release := make(chan struct{})
				defer close(release)
				f.deaf = name == "hangs deaf to ctx"
				p, _, _ := dial(t, panelOf(func(c *echo.Context) { SetRights(c, f.rights("")) },
					canvasOf(new(atomic.Int64), 0)), nil)
				start := time.Now()
				p.sub(t, 1, "/t/canvas")
				p.want(t, "open 1 canvas")
				time.Sleep(12 * time.Second) // the 10 s tick was good
				if name == "errors" {
					f.set(errors.New("database is busy"), nil)
				} else {
					f.set(nil, release)
				}
				status, after := awaitClosed(t, p, start, 1)
				if status != 503 || after != 30*time.Second {
					t.Fatalf("closed %d after %s, want 503 after 30s (20 s from the 10 s check)", status, after)
				}
			})
		})
	}
}

// A revoke before the first frame: the route's refusal answers the sub, no
// open and no event. A check that cannot be made answers 503 the same way.
func TestMuxRefusedAtFirstCheck(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"revoked", fmt.Errorf("%w: gone", ErrRevoked), "closed 1 403"},
		{"unverified", errors.New("database is busy"), "closed 1 503"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bubble(t, func(t *testing.T) {
				var v atomic.Int64
				f := newCred()
				p, _, _ := dial(t, panelOf(func(c *echo.Context) {
					SetRights(c, f.rights(""))
					f.set(tc.err, nil) // between the middleware and the first frame
				}, canvasOf(&v, 0)), nil)
				p.sub(t, 1, "/t/canvas?n=a")
				p.want(t, tc.want)
				p.quiet(t)
				running(t, 0)
			})
		})
	}
}

// A Watch with OnRevoked sends its last events after a revoke, then closes 0.
func TestMuxRevokeLastWord(t *testing.T) {
	bubble(t, func(t *testing.T) {
		f := newCred()
		p, _, _ := dial(t, panelOf(func(c *echo.Context) { SetRights(c, f.rights("")) },
			func(c *echo.Context) error {
				OnRevoked(c, func() []Msg { return []Msg{{Name: "footer:x", Body: HTML("gone")}} })
				return Watch(c, func(context.Context) ([]Msg, error) { return nil, nil })
			}), nil)
		p.sub(t, 1, "/t/canvas")
		p.want(t, "open 1 canvas")
		f.set(fmt.Errorf("%w: gone", ErrRevoked), nil)
		f.signal()
		p.want(t, "event 1 footer:x gone", "closed 1 0")
		running(t, 0)
	})
}

// A revoke while the producer waits on a full queue: the producer returns and
// the queued events go.
func TestMuxRevokeWhileProducerWaits(t *testing.T) {
	bubble(t, func(t *testing.T) {
		f := newCred()
		many := make([]Msg, 40)
		for i := range many {
			many[i] = Msg{Name: "graph", Body: HTML("x")}
		}
		p, m, _ := dial(t, panelOf(func(c *echo.Context) { SetRights(c, f.rights("")) },
			func(c *echo.Context) error {
				return Watch(c, func(context.Context) ([]Msg, error) { return many, nil })
			}), nil)
		p.sub(t, 1, "/t/canvas")
		p.want(t, "open 1 canvas")
		synctest.Wait()
		if n, _ := held(m); n != maxEvents {
			t.Fatalf("holds %d, want the queue full", n)
		}
		f.set(fmt.Errorf("%w: gone", ErrRevoked), nil)
		f.signal()
		running(t, 0)
		// the one frame the writer already holds is being written: it goes
		if n, _ := held(m); n != 1 {
			t.Fatalf("holds %d event frames, want only the one being written", n)
		}
		frames := p.drain(t)
		if len(frames) < 2 || frames[len(frames)-1].String() != "closed 1 0" {
			t.Fatalf("frames %v, want the one in flight then closed 0", frames)
		}
	})
}

// Two subs on one socket with the same Rights.Key read once per change: the
// read takes time, so both checks overlap on the one signal.
func TestMuxSameKeyOneRead(t *testing.T) {
	bubble(t, func(t *testing.T) {
		f := newCred()
		r := f.rights("k")
		read := r.Read
		r.Read = func(ctx context.Context) (any, error) {
			time.Sleep(100 * time.Millisecond)
			return read(ctx)
		}
		p, _, _ := dial(t, panelOf(func(c *echo.Context) { SetRights(c, r) },
			canvasOf(new(atomic.Int64), 0)), nil)
		p.sub(t, 1, "/t/canvas?n=a")
		p.sub(t, 2, "/t/canvas?n=b")
		time.Sleep(200 * time.Millisecond) // the read takes 100 ms of fake time
		synctest.Wait()
		if n := f.count(); n != 1 {
			t.Fatalf("reads for two subs at the start = %d, want 1", n)
		}
		time.Sleep(time.Second)
		before := f.count()
		f.signal()
		time.Sleep(time.Second)
		if n := f.count() - before; n != 1 {
			t.Fatalf("reads for one change = %d, want 1", n)
		}
		if n := Active(); n != 2 {
			t.Fatalf("Active() = %d, want both subs live", n)
		}
		for _, g := range p.drain(t) {
			if g.Op == "closed" {
				t.Fatalf("a sub closed: %s", g)
			}
		}
	})
}
