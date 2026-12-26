package stream

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/labstack/echo/v5"
)

// warnings catches what is logged at warn or above.
func warnings(t *testing.T) *bytes.Buffer {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &buf
}

// errorLog stands for the panel's request log: a handler's error is an error.
func errorLog(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) error {
		err := next(c)
		if err != nil {
			slog.Error("handler", "err", err)
		}
		return err
	}
}

// A handler stuck opening its source is freed when the viewer leaves: it is
// not cut, nothing is logged and no closed frame is sent.
func TestMuxLeaveEndsGuard(t *testing.T) {
	open := func(c *echo.Context) error {
		g, release, err := Open(c)
		if err != nil {
			return err
		}
		defer release()
		<-g.Context().Done()
		if !g.Live() || g.Refused() != nil {
			t.Errorf("cut: %v", g.Cause())
		}
		_ = g.Recheck() // cannot answer any more, and says so to nobody
		if !g.Live() {
			t.Errorf("cut by a late Recheck: %v", g.Cause())
		}
		return nil
	}
	poll := func(after int) echo.HandlerFunc {
		return func(c *echo.Context) error {
			n := 0
			return PollAs(c, "graph", func(ctx context.Context, _ int64) (any, int64, bool, error) {
				if n++; n > after {
					<-ctx.Done()
					return nil, 0, false, ctx.Err()
				}
				return HTML("x"), int64(n), false, nil
			})
		}
	}
	for name, h := range map[string]echo.HandlerFunc{"open": open, "first poll": poll(0), "later poll": poll(1)} {
		for _, how := range []string{"unsub", "socket closed"} {
			t.Run(name+" "+how, func(t *testing.T) {
				logged := warnings(t)
				bubble(t, func(t *testing.T) {
					p, _, hangup := dial(t, panel(h, errorLog), nil)
					p.sub(t, 1, "/t/canvas")
					time.Sleep(2 * PollEvery)
					p.drain(t)
					running(t, 1)
					start := time.Now()
					if how == "unsub" {
						p.unsub(t, 1)
						p.quiet(t)
					} else {
						hangup()
					}
					running(t, 0)
					if how != "unsub" && time.Since(start) != 0 {
						t.Errorf("the socket ended after %s", time.Since(start))
					}
				})
				if logged.Len() > 0 {
					t.Errorf("logged: %s", logged)
				}
			})
		}
	}
}

// boom panics in the socket's Read or Write.
type boom struct {
	*pipe
	read bool
}

func (b boom) Read(ctx context.Context) ([]byte, error) {
	if b.read {
		panic("boom")
	}
	return b.pipe.Read(ctx)
}

func (b boom) Write(ctx context.Context, f []byte) error {
	if !b.read {
		panic("boom")
	}
	return b.pipe.Write(ctx, f)
}

func TestMuxSocketPanic(t *testing.T) {
	for _, read := range []bool{true, false} {
		t.Run(fmt.Sprintf("read %v", read), func(t *testing.T) {
			warnings(t)
			bubble(t, func(t *testing.T) {
				p := newPipe()
				m := newMux(boom{p, read}, echo.New(), httptest.NewRequest("GET", "/", nil), anyKind)
				done := make(chan struct{})
				go func() { m.serve(context.Background()); close(done) }()
				if !read {
					p.sub(t, 1, "/nothing") // answered, so something is written
				}
				<-done
				if code := websocket.StatusCode(p.code.Load()); code != websocket.StatusInternalError {
					t.Errorf("code %d", code)
				}
			})
		})
	}
}

// The last word of a revoked watch comes also when the revoke finds it waiting
// for queue room.
func TestMuxRevokeLastWordWhileWaiting(t *testing.T) {
	bubble(t, func(t *testing.T) {
		f := newCred()
		many := make([]Msg, 40)
		for i := range many {
			many[i] = Msg{Name: "graph", Body: HTML("x")}
		}
		p, m, _ := dial(t, panelOf(func(c *echo.Context) { SetRights(c, f.rights("")) },
			func(c *echo.Context) error {
				OnRevoked(c, func() []Msg { return []Msg{{Name: "footer:x", Body: HTML("gone")}} })
				return Watch(c, func(context.Context) ([]Msg, error) { return many, nil })
			}), nil)
		p.sub(t, 1, "/t/canvas")
		p.want(t, "open 1 canvas")
		if n, _ := held(m); n != maxEvents {
			t.Fatalf("holds %d, want the queue full", n)
		}
		f.set(fmt.Errorf("%w: gone", ErrRevoked), nil)
		f.signal()
		synctest.Wait()
		frames := p.drain(t)
		if n := len(frames); n < 2 || frames[n-2].String() != "event 1 footer:x gone" || frames[n-1].String() != "closed 1 0" {
			t.Fatalf("frames %v, want the last word then closed 0", frames)
		}
		running(t, 0)
	})
}

// A queue that others keep full does not hold the last word past closeWait.
func TestMuxRevokeLastWordGivesUp(t *testing.T) {
	bubble(t, func(t *testing.T) {
		f := newCred()
		many := make([]Msg, 40)
		for i := range many {
			many[i] = Msg{Name: "graph", Body: HTML("x")}
		}
		p, _, _ := dial(t, panelOf(func(c *echo.Context) {
			if c.QueryParam("n") == "gone" {
				SetRights(c, f.rights(""))
			} else {
				allow(c)
			}
		}, func(c *echo.Context) error {
			if c.QueryParam("n") != "gone" {
				return Watch(c, func(context.Context) ([]Msg, error) { return many, nil })
			}
			OnRevoked(c, func() []Msg { return []Msg{{Name: "footer:x", Body: HTML("gone")}} })
			return Watch(c, func(context.Context) ([]Msg, error) { return nil, nil })
		}), nil)
		p.sub(t, 1, "/t/canvas?n=gone")
		p.want(t, "open 1 canvas")
		p.sub(t, 2, "/t/canvas?n=full")
		running(t, 2)
		f.set(fmt.Errorf("%w: gone", ErrRevoked), nil)
		f.signal()
		time.Sleep(closeWait + PollEvery)
		running(t, 1)
	})
}

// A view that waits for room is let go with its rows, unsubscribed or ended.
func TestLogsWaiterNotKept(t *testing.T) {
	for _, how := range []string{"unsub", "handler returned"} {
		t.Run(how, func(t *testing.T) {
			bubble(t, func(t *testing.T) {
				src, stopped := sources("a")
				f := newCred()
				p, m, _ := dial(t, logPanel(func(c *echo.Context) { SetRights(c, f.rights("")) }, src, stopped), nil)
				p.sub(t, 1, "/t/logs?n=a")
				p.want(t, "open 1 logs")
				for range 3 * maxEvents {
					src["a"] <- Line{HTML: bigSmall}
					time.Sleep(flushEvery)
				}
				waiting := func() bool {
					synctest.Wait()
					m.mu.Lock()
					defer m.mu.Unlock()
					return m.waiting != nil
				}
				if !waiting() {
					t.Fatal("the view does not wait")
				}
				if how == "unsub" {
					p.unsub(t, 1)
				} else {
					f.set(fmt.Errorf("%w: gone", ErrRevoked), nil)
					f.signal()
					running(t, 0)
				}
				if waiting() {
					t.Fatal("the mux still holds the view")
				}
			})
		})
	}
}

// Shutdown waits for the sockets, for a bounded time, also for one registered
// after Stop.
func TestWaitSockets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		old := stopping
		t.Cleanup(func() { stopping = old })
		stopping = make(chan struct{})
		close(stopping)
		forget := register(func() {})
		time.AfterFunc(time.Second, forget)
		start := time.Now()
		waitSockets(5 * time.Second)
		if after := time.Since(start); after < time.Second || after > 2*time.Second {
			t.Errorf("waited %s, want until it left", after)
		}
		warnings(t)
		defer register(func() {})()
		start = time.Now()
		waitSockets(5 * time.Second)
		if after := time.Since(start); after != 5*time.Second {
			t.Errorf("waited %s for one that stays", after)
		}
	})
}

// Leaving ends the source too: the relay must not take that for its end and
// answer with an error.
func TestMuxLeaveEndsRelayQuietly(t *testing.T) {
	logged := warnings(t)
	bubble(t, func(t *testing.T) {
		p, _, _ := dial(t, panel(func(c *echo.Context) error {
			g, release, err := Open(c)
			if err != nil {
				return err
			}
			defer release()
			<-g.Context().Done()
			lines := make(chan Line)
			close(lines)
			return LinesID(c, lines, func() {}, false, nil)
		}, errorLog), nil)
		for id := 1; id <= 40; id++ { // select picks at random
			p.sub(t, id, "/t/canvas")
			synctest.Wait()
			p.unsub(t, id)
			p.drain(t)
			running(t, 0)
		}
	})
	if logged.Len() > 0 {
		t.Errorf("logged: %.300s", logged)
	}
}
