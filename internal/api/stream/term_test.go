package stream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/labstack/echo/v5"
)

const bound = 5 * time.Second // the promise: an ended access is gone within this

const readyText = `{"type":"ready"}`

// memShell is a shell on an in memory pty: the test holds the far end.
type memShell struct {
	TermSession
	far    net.Conn
	closed chan string

	slow    time.Duration // how long Finish takes
	mu      sync.Mutex
	reasons []string
	sizes   [][2]uint
}

func newMemShell() *memShell {
	near, far := net.Pipe()
	m := &memShell{far: far, closed: make(chan string, 1)}
	m.TermSession = TermSession{
		Conn:   near,
		Closed: m.closed,
		Resize: func(cols, rows uint) error {
			m.mu.Lock()
			defer m.mu.Unlock()
			m.sizes = append(m.sizes, [2]uint{cols, rows})
			return nil
		},
		Finish: func(reason string) int {
			time.Sleep(m.slow)
			m.mu.Lock()
			defer m.mu.Unlock()
			m.reasons = append(m.reasons, reason)
			_ = near.Close()
			return 7
		},
	}
	return m
}

func (m *memShell) finished() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.reasons)
}

func (m *memShell) resized() [][2]uint {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.sizes)
}

// termRig serves one terminal on a plain echo group, over a real listener.
type termRig struct {
	cred     *cred
	url      string
	client   *http.Client // nil: the default client
	guards   chan *Guard
	returned chan error
}

func newTermRig(t *testing.T, opts func() TermOptions) *termRig {
	t.Helper()
	r, h := termHandler(opts)
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	r.url = "ws" + strings.TrimPrefix(srv.URL, "http") + "/web/term"
	return r
}

// pipeTermRig is newTermRig over in-memory pipes. A synctest bubble moves its
// clock only once every goroutine in it waits, and a real socket never counts
// as waiting, so the bubble's tests dial pipes.
func pipeTermRig(t *testing.T, opts func() TermOptions) *termRig {
	t.Helper()
	r, h := termHandler(opts)
	ln := &pipeListener{conns: make(chan net.Conn), done: make(chan struct{})}
	srv := &http.Server{Handler: h}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	r.client = &http.Client{Transport: &http.Transport{DialContext: ln.dial}}
	r.url = "ws://pipe/web/term"
	return r
}

// pipeListener hands the server the far end of each pipe a client dials.
type pipeListener struct {
	conns chan net.Conn
	done  chan struct{}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error   { close(l.done); return nil }
func (l *pipeListener) Addr() net.Addr { return pipeAddr{} }

func (l *pipeListener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	c, s := net.Pipe()
	select {
	case l.conns <- s:
		return c, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "pipe" }

// termHandler is the route the rigs serve: one terminal on /web/term.
func termHandler(opts func() TermOptions) (*termRig, http.Handler) {
	r := &termRig{cred: newCred(), guards: make(chan *Guard, 256), returned: make(chan error, 256)}
	e := echo.New()
	e.Group("/web").GET("/term", func(c *echo.Context) error {
		SetRights(c, r.cred.rights(""))
		g, release, err := Open(c)
		if err != nil {
			return err
		}
		defer release()
		r.guards <- g
		err = Terminal(c, opts())
		r.returned <- err
		return err
	})
	return r, e
}

// sessionRig is a rig over one shell opened before the upgrade.
func sessionRig(t *testing.T, idle time.Duration) (*termRig, *memShell) {
	t.Helper()
	m := newMemShell()
	return newTermRig(t, func() TermOptions { return TermOptions{Session: &m.TermSession, Idle: idle} }), m
}

func (r *termRig) dial(t *testing.T) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), bound)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, r.url, &websocket.DialOptions{HTTPClient: r.client})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ws.CloseNow() })
	return ws
}

func (r *termRig) done(t *testing.T) {
	t.Helper()
	select {
	case err := <-r.returned:
		_ = err // only that it returned
	case <-time.After(bound):
		t.Fatal("the handler did not return")
	}
}

type termGot struct {
	out    string         // terminal bytes before the exit frame
	ready  bool           // the ready frame came
	exit   map[string]any // nil: none
	status websocket.StatusCode
	why    string // the close frame's reason
}

// drain reads to the end of the socket.
func drain(t *testing.T, ws *websocket.Conn) (got termGot) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*bound)
	defer cancel()
	for {
		typ, b, err := ws.Read(ctx)
		if err != nil {
			var ce websocket.CloseError
			if errors.As(err, &ce) {
				got.status, got.why = ce.Code, ce.Reason
			} else if ctx.Err() != nil {
				t.Fatal("the socket never closed")
			}
			return got
		}
		if got.exit != nil {
			t.Errorf("a frame after the exit frame: %v %q", typ, b)
		}
		if typ == websocket.MessageBinary {
			got.out += string(b)
			continue
		}
		if string(b) == readyText && !got.ready {
			got.ready = true
			continue
		}
		if err := json.Unmarshal(b, &got.exit); err != nil || got.exit["type"] != "exit" {
			t.Errorf("text frame %q, want an exit frame", b)
		}
		if _, ok := got.exit["code"]; !ok {
			t.Errorf("exit frame %q has no code", b)
		}
	}
}

// why is the close frame's reason.
func wantEnd(t *testing.T, got termGot, code int, reason string, status websocket.StatusCode, why string) {
	t.Helper()
	want := map[string]any{"type": "exit", "code": float64(code)}
	if reason != "" {
		want["reason"] = reason
	}
	if fmt.Sprint(got.exit) != fmt.Sprint(want) || got.status != status || got.why != why {
		t.Errorf("end = %v close %d %q, want %v close %d %q", got.exit, got.status, got.why, want, status, why)
	}
}

func wantFinish(t *testing.T, m *memShell, reason string) {
	t.Helper()
	if got := m.finished(); !slices.Equal(got, []string{reason}) {
		t.Errorf("Finish calls = %q, want one with %q", got, reason)
	}
}

func send(t *testing.T, ws *websocket.Conn, typ websocket.MessageType, s string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), bound)
	defer cancel()
	if err := ws.Write(ctx, typ, []byte(s)); err != nil {
		t.Fatal(err)
	}
}

// ready proves the pump runs: a key reaches the shell.
func ready(t *testing.T, ws *websocket.Conn, m *memShell) {
	t.Helper()
	send(t, ws, websocket.MessageBinary, "x")
	_ = m.far.SetReadDeadline(time.Now().Add(bound))
	if _, err := io.ReadFull(m.far, make([]byte, 1)); err != nil {
		t.Fatalf("the key never reached the shell: %v", err)
	}
}

// Each row of the table: one Finish with its reason, the exit frame and the
// close code. In every row but "exit" the pty read is blocked at the time.
func TestTerminalEnds(t *testing.T) {
	revoke := func(r *termRig) {
		r.cred.set(fmt.Errorf("%w: gone", ErrRevoked), nil)
		r.cred.signal()
	}
	for _, tc := range []struct {
		name   string
		idle   time.Duration
		cause  func(r *termRig, m *memShell, g *Guard)
		finish string
		reason string
		status websocket.StatusCode
		why    string // the close frame's
	}{
		{
			"closed", 0, func(_ *termRig, m *memShell, _ *Guard) { m.closed <- "max time" },
			"max time", "max time", websocket.StatusPolicyViolation, "session ended",
		},
		{
			"closed beats revoked", 0, func(r *termRig, m *memShell, _ *Guard) { m.closed <- "max time"; revoke(r) },
			"max time", "max time", websocket.StatusPolicyViolation, "session ended",
		},
		{
			"revoked", 0, func(r *termRig, _ *memShell, _ *Guard) { revoke(r) },
			"revoked", "revoked", websocket.StatusPolicyViolation, "access ended",
		},
		{
			"unverified", 0, func(_ *termRig, _ *memShell, g *Guard) { g.cut(ErrUnverified, nil) },
			"unverified", "access could not be checked", websocket.StatusTryAgainLater, "access could not be checked",
		},
		{
			"exit", 0, func(_ *termRig, m *memShell, _ *Guard) { _ = m.far.Close() },
			"exit", "", websocket.StatusNormalClosure, "",
		},
		{
			"idle", 200 * time.Millisecond, func(*termRig, *memShell, *Guard) {},
			"idle", "idle", websocket.StatusNormalClosure, "idle",
		},
		{
			"server stops", 0, func(*termRig, *memShell, *Guard) { cancelSockets() },
			"panel restart", "panel restart", websocket.StatusGoingAway, "panel restart",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, m := sessionRig(t, tc.idle)
			ws := r.dial(t)
			ready(t, ws, m)
			g := <-r.guards
			// closed beats revoked: Closed is read before the guard is cut
			tc.cause(r, m, g)
			got := drain(t, ws)
			wantEnd(t, got, 7, tc.reason, tc.status, tc.why)
			r.done(t)
			wantFinish(t, m, tc.finish)
		})
	}
}

// A Finish slower than the guard's close still gets the exit frame out, with
// code 1, also when another cause was already being handled.
func TestTerminalSlowFinish(t *testing.T) {
	for _, closed := range []bool{false, true} {
		t.Run(fmt.Sprintf("closed=%v", closed), func(t *testing.T) {
			r, m := sessionRig(t, 0)
			m.slow = 2 * time.Second
			ws := r.dial(t)
			ready(t, ws, m)
			reason, why := "revoked", "access ended"
			if closed {
				reason, why = "max time", "session ended"
				m.closed <- reason
				time.Sleep(100 * time.Millisecond)
			}
			r.cred.set(ErrRevoked, nil)
			r.cred.signal()
			wantEnd(t, drain(t, ws), 1, reason, websocket.StatusPolicyViolation, why)
			r.done(t)
			wantFinish(t, m, reason)
		})
	}
}

// A client that stops answering pings is gone.
func TestTerminalPingFails(t *testing.T) {
	old := PingEvery
	PingEvery = 100 * time.Millisecond
	t.Cleanup(func() { PingEvery = old })
	r, m := sessionRig(t, 0)
	r.dial(t) // never read, so no pong
	r.done(t)
	wantFinish(t, m, "client gone")
}

// A client that goes gets no frame, and its shell is finished.
func TestTerminalClientGone(t *testing.T) {
	r, m := sessionRig(t, 0)
	ws := r.dial(t)
	ready(t, ws, m)
	_ = ws.CloseNow()
	r.done(t)
	wantFinish(t, m, "client gone")
}

// stuckConn ignores Close: its read never returns.
type stuckConn struct{ hold chan struct{} }

func (s stuckConn) Read([]byte) (int, error)    { <-s.hold; return 0, io.EOF }
func (s stuckConn) Write(b []byte) (int, error) { return len(b), nil }
func (s stuckConn) Close() error                { return nil }

func TestTerminalStuckPtyRead(t *testing.T) {
	hold := make(chan struct{})
	t.Cleanup(func() { close(hold) })
	m := newMemShell()
	m.Conn = stuckConn{hold}
	r := newTermRig(t, func() TermOptions { return TermOptions{Session: &m.TermSession, Idle: 100 * time.Millisecond} })
	wantEnd(t, drain(t, r.dial(t)), 7, "idle", websocket.StatusNormalClosure, "idle")
	r.done(t)
	wantFinish(t, m, "idle")
}

// A service that ends a session as its shell exits keeps its reason.
func TestTerminalClosedWinsOverExit(t *testing.T) {
	var (
		mu sync.Mutex
		m  *memShell
	)
	r := newTermRig(t, func() TermOptions {
		mu.Lock()
		defer mu.Unlock()
		return TermOptions{Session: &m.TermSession}
	})
	for range 100 {
		mu.Lock()
		m = newMemShell()
		s := m
		mu.Unlock()
		ws := r.dial(t)
		ready(t, ws, s)
		s.closed <- "setting off"
		_ = s.far.Close()
		wantEnd(t, drain(t, ws), 7, "setting off", websocket.StatusPolicyViolation, "session ended")
		r.done(t)
		wantFinish(t, s, "setting off")
		if t.Failed() {
			return
		}
		<-r.guards
	}
}

// Bytes in either direction keep a shell open; pings and resizes do not.
func TestTerminalIdle(t *testing.T) {
	const idle, step = 200 * time.Millisecond, 20 * time.Millisecond
	for _, tc := range []struct {
		name  string
		tick  func(ws *websocket.Conn, m *memShell)
		keeps bool
	}{
		{"pings and resizes", func(ws *websocket.Conn, _ *memShell) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			_ = ws.Ping(ctx)
			_ = ws.Write(ctx, websocket.MessageText, []byte(`{"type":"resize","cols":80,"rows":24}`))
			_ = ws.Write(ctx, websocket.MessageBinary, nil)
		}, false},
		{"input", func(ws *websocket.Conn, _ *memShell) {
			_ = ws.Write(context.Background(), websocket.MessageBinary, []byte("k"))
		}, true},
		{"output", func(_ *websocket.Conn, m *memShell) { _, _ = m.far.Write([]byte("o")) }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := newMemShell()
				r := pipeTermRig(t, func() TermOptions { return TermOptions{Session: &m.TermSession, Idle: idle} })
				ws := r.dial(t)
				ready(t, ws, m)
				go func() { _, _ = io.Copy(io.Discard, m.far) }()
				ctx, cancel := context.WithTimeout(context.Background(), bound)
				defer cancel()
				ended := make(chan struct{})
				go func() { // a reader, so pings are answered
					defer close(ended)
					for {
						if _, _, err := ws.Read(ctx); err != nil {
							return
						}
					}
				}()
				over := time.After(5 * idle)
				for open := true; open; {
					select {
					case <-ended:
						if tc.keeps {
							t.Fatalf("closed while busy, Finish = %q", m.finished())
						}
						open = false
					case <-over:
						if !tc.keeps {
							t.Fatal("still open: something that is not a terminal byte kept it")
						}
						open = false
					case <-time.After(step):
						tc.tick(ws, m)
					}
				}
				if tc.keeps { // and quiet ends it
					select {
					case <-ended:
					case <-time.After(bound):
						t.Fatal("never idle")
					}
				}
				r.done(t)
				wantFinish(t, m, "idle")
			})
		})
	}
}

func openRig(
	t *testing.T,
	open func(ctx context.Context, first TermOpen, out io.Writer) (*TermSession, error),
) *termRig {
	t.Helper()
	return newTermRig(t, func() TermOptions { return TermOptions{Open: open} })
}

const openFrame = `{"type":"open","ticket":"t-1"}`

func TestTerminalOpens(t *testing.T) {
	m := newMemShell()
	proceed := make(chan struct{})
	r := openRig(t, func(ctx context.Context, first TermOpen, out io.Writer) (*TermSession, error) {
		if first.Ticket != "t-1" {
			return nil, errors.New("wrong ticket")
		}
		_, _ = io.WriteString(out, "Getting the image")
		<-proceed
		return &m.TermSession, ctx.Err()
	})
	ws := r.dial(t)
	send(t, ws, websocket.MessageText, openFrame)
	ctx, cancel := context.WithTimeout(context.Background(), bound)
	defer cancel()
	if typ, b, err := ws.Read(ctx); err != nil || typ != websocket.MessageBinary || string(b) != "Getting the image" {
		t.Fatalf("before the shell: %v %q %v", typ, b, err)
	}
	send(t, ws, websocket.MessageText, `{"type":"resize","cols":5000,"rows":900}`) // no shell yet
	send(t, ws, websocket.MessageText, `{"type":"later"}`)                         // unknown: ignored
	// the pong comes only once the resize is read; the Read below takes it
	go func() {
		defer close(proceed)
		if err := ws.Ping(ctx); err != nil {
			t.Error(err)
		}
	}()
	if typ, b, err := ws.Read(ctx); err != nil || typ != websocket.MessageText || string(b) != readyText {
		t.Fatalf("on the shell: %v %q %v", typ, b, err)
	}
	if got := m.resized(); !slices.Equal(got, [][2]uint{{5000, 900}}) {
		t.Errorf("resizes = %v, want the one sent while opening, applied before ready", got)
	}
	ready(t, ws, m)
	_ = m.far.Close()
	wantEnd(t, drain(t, ws), 7, "", websocket.StatusNormalClosure, "")
	r.done(t)
	wantFinish(t, m, "exit")
}

func TestTerminalOpenRefused(t *testing.T) {
	old := openWait
	openWait = 200 * time.Millisecond
	t.Cleanup(func() { openWait = old })
	for _, tc := range []struct {
		name   string
		typ    websocket.MessageType
		frame  string // "" sends nothing
		reason string
		called bool
	}{
		{"no frame", 0, "", "the terminal was not asked to open in time", false},
		{"resize first", websocket.MessageText, `{"type":"resize","cols":1,"rows":1}`, "the first message did not open the terminal", false},
		{"binary first", websocket.MessageBinary, openFrame, "the first message did not open the terminal", false},
		{"not json", websocket.MessageText, `{`, "the first message did not open the terminal", false},
		{"error", websocket.MessageText, openFrame, "that ticket was used, " + strings.Repeat("long ", 40), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			r := openRig(t, func(context.Context, TermOpen, io.Writer) (*TermSession, error) {
				called = true
				return nil, errors.New(tc.reason)
			})
			ws := r.dial(t)
			if tc.frame != "" {
				send(t, ws, tc.typ, tc.frame)
			}
			wantEnd(t, drain(t, ws), 1, tc.reason, websocket.StatusPolicyViolation, "not opened")
			r.done(t)
			if called != tc.called {
				t.Errorf("Open called = %v", called)
			}
		})
	}
}

// A shell that comes back with an error is finished too, and is not taken for
// an idle one.
func TestTerminalOpenErrorWithShell(t *testing.T) {
	m := newMemShell()
	r := newTermRig(t, func() TermOptions {
		return TermOptions{Idle: time.Minute, Open: func(context.Context, TermOpen, io.Writer) (*TermSession, error) {
			return &m.TermSession, errors.New("half open")
		}}
	})
	ws := r.dial(t)
	send(t, ws, websocket.MessageText, openFrame)
	wantEnd(t, drain(t, ws), 7, "half open", websocket.StatusPolicyViolation, "not opened")
	r.done(t)
	wantFinish(t, m, "open failed")
}

// The client leaving, access ending and the server stopping all end Open's
// ctx, and a shell it returns after that is still finished.
func TestTerminalEndsWhileOpening(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause func(r *termRig, ws *websocket.Conn)
		want  string
		frame string // the exit frame's reason, "" for no frame
	}{
		{"client leaves", func(_ *termRig, ws *websocket.Conn) { _ = ws.CloseNow() }, "client gone", ""},
		{"revoked", func(r *termRig, _ *websocket.Conn) {
			r.cred.set(ErrRevoked, nil)
			r.cred.signal()
		}, "revoked", "revoked"},
		{"server stops", func(*termRig, *websocket.Conn) { cancelSockets() }, "panel restart", "panel restart"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newMemShell()
			started := make(chan struct{})
			var why error
			r := openRig(t, func(ctx context.Context, _ TermOpen, out io.Writer) (*TermSession, error) {
				close(started)
				<-ctx.Done()
				why = context.Cause(ctx)
				if _, err := out.Write([]byte("late")); err == nil && tc.frame != "" {
					time.Sleep(100 * time.Millisecond)
				}
				return &m.TermSession, nil
			})
			ws := r.dial(t)
			send(t, ws, websocket.MessageText, openFrame)
			<-started
			tc.cause(r, ws)
			if tc.frame != "" {
				got := drain(t, ws)
				if got.exit["reason"] != tc.frame || got.exit["code"] != float64(1) {
					t.Errorf("exit = %v, want code 1, %q", got.exit, tc.frame)
				}
			}
			r.done(t)
			wantFinish(t, m, tc.want)
			if got := errors.Is(why, ErrStopped); got != (tc.want == "panel restart") {
				t.Errorf("Open's ctx ended with %v", why)
			}
		})
	}
}

// A client that reads nothing cannot hold a shell whose access ended.
func TestTerminalRevokedClientNotReading(t *testing.T) {
	r, m := sessionRig(t, 0)
	ws := r.dial(t)
	ready(t, ws, m)
	chunk := make([]byte, 32<<10)
	for range 4096 { // until the socket's buffers are full and the pump stops reading
		_ = m.far.SetWriteDeadline(time.Now().Add(300 * time.Millisecond))
		if _, err := m.far.Write(chunk); err != nil {
			break
		}
	}
	r.cred.set(ErrRevoked, nil)
	r.cred.signal()
	start := time.Now()
	r.done(t)
	if d := time.Since(start); d > bound {
		t.Errorf("handler returned after %s", d)
	}
	wantFinish(t, m, "revoked")
}

// A shell opened for a request that never becomes a socket is finished.
func TestTerminalNoSocket(t *testing.T) {
	t.Run("upgrade fails", func(t *testing.T) {
		r, m := sessionRig(t, 0)
		resp, err := http.Get("http" + strings.TrimPrefix(r.url, "ws"))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		r.done(t)
		wantFinish(t, m, "client gone")
	})
	t.Run("cut before the upgrade", func(t *testing.T) {
		m := newMemShell()
		e := echo.New()
		var status int
		e.GET("/t", func(c *echo.Context) error {
			allow(c)
			g, release, err := Open(c)
			if err != nil {
				return err
			}
			defer release()
			g.cut(ErrRevoked, nil)
			err = Terminal(c, TermOptions{Session: &m.TermSession})
			var he *echo.HTTPError
			if errors.As(err, &he) {
				status = he.Code
			}
			return err
		})
		e.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/t", nil))
		if status != http.StatusForbidden {
			t.Errorf("status = %d, want 403", status)
		}
		wantFinish(t, m, "revoked")
	})
}

// A Finish that hangs and an Open that ignores its ctx cannot hold the handler.
func TestTerminalHungCallbacks(t *testing.T) {
	const limit = 6 * time.Second
	revoke := func(r *termRig) { r.cred.set(ErrRevoked, nil); r.cred.signal() }
	returns := func(t *testing.T, r *termRig) {
		t.Helper()
		select {
		case err := <-r.returned:
			_ = err // only that it returned
		case <-time.After(limit):
			t.Fatal("the handler is held")
		}
	}
	t.Run("finish", func(t *testing.T) {
		r, m := sessionRig(t, 0)
		m.slow = time.Minute
		called := make(chan struct{}, 1)
		f := m.Finish
		m.Finish = func(s string) int { called <- struct{}{}; return f(s) }
		ws := r.dial(t)
		ready(t, ws, m)
		revoke(r)
		wantEnd(t, drain(t, ws), 1, "revoked", websocket.StatusPolicyViolation, "access ended")
		<-called
		returns(t, r)
	})
	t.Run("open", func(t *testing.T) {
		m := newMemShell()
		hold, started := make(chan struct{}), make(chan struct{})
		finished, f := make(chan struct{}), m.Finish
		m.Finish = func(s string) int { defer close(finished); return f(s) }
		r := openRig(t, func(context.Context, TermOpen, io.Writer) (*TermSession, error) {
			close(started)
			<-hold
			return &m.TermSession, nil
		})
		ws := r.dial(t)
		send(t, ws, websocket.MessageText, openFrame)
		<-started
		revoke(r)
		wantEnd(t, drain(t, ws), 1, "revoked", websocket.StatusPolicyViolation, "access ended")
		returns(t, r)
		close(hold)
		select {
		case <-finished:
		case <-time.After(bound):
			t.Fatal("the late shell was not finished")
		}
		wantFinish(t, m, "revoked")
	})
}

// A client that stalls for a moment at the end loses neither output nor the
// exit frame: not when it types into a shell that has exited, and not when the
// exit frame waits behind a stuck write.
func TestTerminalSlowClient(t *testing.T) {
	const size, pause = 1 << 20, 2500 * time.Millisecond
	for _, tc := range []struct {
		name   string
		closed bool // the service ends it while output is stuck
	}{{"types after the exit", false}, {"stalls under the exit frame", true}} {
		t.Run(tc.name, func(t *testing.T) {
			r, m := sessionRig(t, 0)
			ws := r.dial(t)
			ws.SetReadLimit(1 << 20)
			chunk := make([]byte, size)
			if tc.closed {
				chunk = make([]byte, 32<<10)
				for range 4096 { // until the pump's write is stuck
					_ = m.far.SetWriteDeadline(time.Now().Add(300 * time.Millisecond))
					if _, err := m.far.Write(chunk); err != nil {
						break
					}
				}
				m.closed <- "max time"
			} else {
				go func() {
					_, _ = m.far.Write(chunk)
					_ = m.far.Close()
				}()
			}
			time.Sleep(pause)
			if !tc.closed {
				send(t, ws, websocket.MessageBinary, "q")
				time.Sleep(200 * time.Millisecond)
			}
			got := drain(t, ws)
			if tc.closed {
				wantEnd(t, got, 7, "max time", websocket.StatusPolicyViolation, "session ended")
			} else {
				wantEnd(t, got, 7, "", websocket.StatusNormalClosure, "")
				if len(got.out) != size {
					t.Errorf("got %d of %d bytes", len(got.out), size)
				}
			}
			r.done(t)
		})
	}
}

// Input stuck in the pty stops with the access, not when Finish gets to it.
func TestTerminalClosesPtyBeforeFinish(t *testing.T) {
	m := newMemShell()
	hold := make(chan struct{})
	t.Cleanup(func() { close(hold) })
	f := m.Finish
	m.Finish = func(s string) int { <-hold; return f(s) }
	writing := make(chan struct{})
	near := m.Conn
	m.Conn = faultyConn{ReadWriteCloser: near, write: func(b []byte) (int, error) {
		close(writing)
		return near.Write(b)
	}}
	r := newTermRig(t, func() TermOptions { return TermOptions{Session: &m.TermSession} })
	ws := r.dial(t)
	send(t, ws, websocket.MessageBinary, "keys nobody reads") // Conn.Write blocks
	<-writing
	r.cred.set(ErrRevoked, nil)
	r.cred.signal()
	drain(t, ws)
	_ = m.far.SetReadDeadline(time.Now().Add(time.Second))
	if n, err := m.far.Read(make([]byte, 64)); n != 0 || !errors.Is(err, io.EOF) {
		t.Errorf("after the cut the shell read %d bytes, %v; want a closed pty", n, err)
	}
}

// A panic in a callback is outside echo's Recover: it must not end the panel.
func TestTerminalCallbackPanics(t *testing.T) {
	t.Run("open", func(t *testing.T) {
		r := openRig(t, func(context.Context, TermOpen, io.Writer) (*TermSession, error) { panic("boom") })
		ws := r.dial(t)
		send(t, ws, websocket.MessageText, openFrame)
		wantEnd(t, drain(t, ws), 1, "the terminal could not be opened", websocket.StatusPolicyViolation, "not opened")
		r.done(t)
	})
	t.Run("finish", func(t *testing.T) {
		r, m := sessionRig(t, 0)
		m.Finish = func(string) int { panic("boom") }
		ws := r.dial(t)
		ready(t, ws, m)
		_ = m.far.Close()
		wantEnd(t, drain(t, ws), 1, "", websocket.StatusNormalClosure, "")
		r.done(t)
	})
}

// panicConn is a pty whose reads or writes panic.
type panicConn struct {
	io.ReadWriteCloser
	read, write bool
}

func (p panicConn) Read(b []byte) (int, error) {
	if p.read {
		panic("read")
	}
	return p.ReadWriteCloser.Read(b)
}

func (p panicConn) Write(b []byte) (int, error) {
	if p.write {
		panic("write")
	}
	return p.ReadWriteCloser.Write(b)
}

// A panic in the pump's Read, Write or Resize is a lost line, not a crash of
// the panel.
func TestTerminalPanicLosesLine(t *testing.T) {
	for _, tc := range []struct {
		name                string
		read, write, resize bool
	}{
		{"read", true, false, false},
		{"write", false, true, false},
		{"resize", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newMemShell()
			m.Conn = panicConn{ReadWriteCloser: m.Conn, read: tc.read, write: tc.write}
			if tc.resize {
				m.Resize = func(uint, uint) error { panic("resize") }
			}
			r := newTermRig(t, func() TermOptions { return TermOptions{Session: &m.TermSession} })
			ws := r.dial(t)
			if tc.resize {
				send(t, ws, websocket.MessageText, `{"type":"resize","cols":80,"rows":24}`)
			}
			if tc.write {
				send(t, ws, websocket.MessageBinary, "x")
			}
			wantEnd(t, drain(t, ws), 7, "line lost", websocket.StatusInternalError, "line lost")
			r.done(t)
			wantFinish(t, m, "line lost")
		})
	}
}

// faultyConn is a pty whose writes or whose end go wrong.
type faultyConn struct {
	io.ReadWriteCloser
	write func([]byte) (int, error) // nil: the real one
	end   error                     // what the read says in place of EOF
}

func (f faultyConn) Write(b []byte) (int, error) {
	if f.write != nil {
		return f.write(b)
	}
	return f.ReadWriteCloser.Write(b)
}

func (f faultyConn) Read(b []byte) (int, error) {
	n, err := f.ReadWriteCloser.Read(b)
	if f.end != nil && errors.Is(err, io.EOF) {
		err = f.end
	}
	return n, err
}

// A pty that takes no input, or whose read fails, is a lost line and not an
// exit. A shell that just exited fails the write too: then the exit wins.
func TestTerminalLineLost(t *testing.T) {
	broken := errors.New("broken pipe")
	for _, tc := range []struct {
		name  string
		write func(m *memShell, b []byte) (int, error) // nil: the real one
		end   error
		lost  bool
	}{
		{"write fails", func(*memShell, []byte) (int, error) { return 0, broken }, nil, true},
		{"short write", func(_ *memShell, b []byte) (int, error) { return len(b) - 1, nil }, nil, true},
		{"read fails", nil, broken, true},
		{"write fails as the shell exits", func(m *memShell, _ []byte) (int, error) {
			time.AfterFunc(500*time.Millisecond, func() { _ = m.far.Close() })
			return 0, broken
		}, nil, false},
		{"write fails, exit read 1.5 s later", func(m *memShell, _ []byte) (int, error) {
			time.AfterFunc(1500*time.Millisecond, func() { _ = m.far.Close() })
			return 0, broken
		}, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := newMemShell()
				writes := 0 // the input goroutine's alone until the end
				c := faultyConn{ReadWriteCloser: m.Conn, end: tc.end}
				if tc.write != nil {
					c.write = func(b []byte) (int, error) { writes++; return tc.write(m, b) }
				}
				m.Conn = c
				r := pipeTermRig(t, func() TermOptions { return TermOptions{Session: &m.TermSession} })
				ws := r.dial(t)
				got := make(chan termGot, 1)
				go func() { got <- drain(t, ws) }()
				if tc.write != nil {
					send(t, ws, websocket.MessageBinary, "rm -r /tmp/x")
					send(t, ws, websocket.MessageBinary, "more") // never reaches a broken pty
				} else {
					_ = m.far.Close()
				}
				if tc.lost {
					wantEnd(t, <-got, 7, "line lost", websocket.StatusInternalError, "line lost")
				} else {
					wantEnd(t, <-got, 7, "", websocket.StatusNormalClosure, "")
				}
				r.done(t)
				if tc.lost {
					wantFinish(t, m, "line lost")
				} else {
					wantFinish(t, m, "exit")
				}
				if tc.write != nil && writes != 1 {
					t.Errorf("writes = %d, want none after the one that failed", writes)
				}
			})
		})
	}
}

// A key typed while the last output of an exited shell is still on its way to
// a slow client is not a lost line, however slow the client. On the real clock:
// an end decided too early waits on the writes mutex, which would stall a
// bubble.
func TestTerminalExitUnreadKeepsOutput(t *testing.T) {
	m := newMemShell()
	r := pipeTermRig(t, func() TermOptions { return TermOptions{Session: &m.TermSession} })
	ws := r.dial(t)
	ctx, cancel := context.WithTimeout(context.Background(), bound)
	defer cancel()
	if _, b, err := ws.Read(ctx); err != nil || string(b) != readyText {
		t.Fatalf("first frame %q %v", b, err)
	}
	_, _ = m.far.Write([]byte("bye")) // taken by the pump, which now waits on the client
	_ = m.far.Close()
	send(t, ws, websocket.MessageBinary, "q")
	time.Sleep(3 * lostWait / 2) // the client's stall: past lostWait, under cleanupWait
	got := drain(t, ws)
	wantEnd(t, got, 7, "", websocket.StatusNormalClosure, "")
	if got.out != "bye" {
		t.Errorf("out = %q", got.out)
	}
	r.done(t)
	wantFinish(t, m, "exit")
}

// ready goes out once the shell is attached, ahead of its first byte; what
// Open writes before there is a shell comes first.
func TestTerminalReadyBeforeOutput(t *testing.T) {
	for _, opens := range []bool{false, true} {
		t.Run(fmt.Sprintf("open=%v", opens), func(t *testing.T) {
			m := newMemShell()
			go func() { _, _ = m.far.Write([]byte("$ ")) }()
			r := newTermRig(t, func() TermOptions {
				if !opens {
					return TermOptions{Session: &m.TermSession}
				}
				return TermOptions{Open: func(_ context.Context, _ TermOpen, out io.Writer) (*TermSession, error) {
					_, _ = io.WriteString(out, "pulling")
					return &m.TermSession, nil
				}}
			})
			ws := r.dial(t)
			want := []string{readyText, "$ "}
			if opens {
				send(t, ws, websocket.MessageText, openFrame)
				want = append([]string{"pulling"}, want...)
			}
			ctx, cancel := context.WithTimeout(context.Background(), bound)
			defer cancel()
			var got []string
			for range want {
				_, b, err := ws.Read(ctx)
				if err != nil {
					t.Fatal(err)
				}
				got = append(got, string(b))
			}
			if !slices.Equal(got, want) {
				t.Errorf("frames = %q, want %q", got, want)
			}
		})
	}
}

// A resize still running when newer ones arrive is never overtaken: one call
// at a time, and the newest size lands last.
func TestTerminalResizesInOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMemShell()
		hold, proceed := make(chan struct{}), make(chan struct{})
		record := m.Resize
		m.Resize = func(cols, rows uint) error {
			if cols == 1 {
				<-hold // a slow daemon
			}
			return record(cols, rows)
		}
		r := pipeTermRig(t, func() TermOptions {
			return TermOptions{Open: func(context.Context, TermOpen, io.Writer) (*TermSession, error) {
				<-proceed
				return &m.TermSession, nil
			}}
		})
		ws := r.dial(t)
		got := make(chan termGot, 1)
		send(t, ws, websocket.MessageText, openFrame)
		send(t, ws, websocket.MessageText, `{"type":"resize","cols":1,"rows":1}`)
		go func() { got <- drain(t, ws) }()
		synctest.Wait()
		close(proceed)
		synctest.Wait() // the first resize hangs
		send(t, ws, websocket.MessageText, `{"type":"resize","cols":2,"rows":2}`)
		send(t, ws, websocket.MessageText, `{"type":"resize","cols":3,"rows":3}`)
		synctest.Wait()
		close(hold)
		synctest.Wait()
		if s := m.resized(); !slices.Equal(s, [][2]uint{{1, 1}, {3, 3}}) {
			t.Errorf("resizes = %v, want 1 then the newest, 3", s)
		}
		_ = m.far.Close()
		<-got
		r.done(t)
	})
}

// Output that never lets up does not keep a shell that takes no input alive:
// Ctrl-C would vanish for as long as it runs. On the real clock, as above.
func TestTerminalDeafUnderFlood(t *testing.T) {
	m := newMemShell()
	m.Conn = faultyConn{ReadWriteCloser: m.Conn, write: func([]byte) (int, error) {
		return 0, errors.New("broken pipe")
	}}
	r := pipeTermRig(t, func() TermOptions { return TermOptions{Session: &m.TermSession} })
	ws := r.dial(t)
	go func() {
		chunk := make([]byte, 1024)
		for {
			if _, err := m.far.Write(chunk); err != nil {
				return
			}
		}
	}()
	send(t, ws, websocket.MessageBinary, "\x03")
	ctx, cancel := context.WithTimeout(context.Background(), 3*cleanupWait)
	defer cancel()
	for {
		typ, b, err := ws.Read(ctx)
		if err != nil {
			t.Fatalf("no exit frame: %v", err)
		}
		if typ == websocket.MessageText && string(b) != readyText {
			if !strings.Contains(string(b), `"reason":"line lost"`) {
				t.Errorf("exit = %s", b)
			}
			break
		}
		time.Sleep(20 * time.Millisecond) // a client slower than the shell
	}
	_, _, err := ws.Read(ctx)
	if websocket.CloseStatus(err) != websocket.StatusInternalError {
		t.Errorf("close = %v, want 1011", err)
	}
	r.done(t)
	wantFinish(t, m, "line lost")
}

// A handler's ctx from Setup ends when the panel stops, with the cause a 503.
func TestSetupEndsOnStop(t *testing.T) {
	cred := newCred()
	cause := make(chan error, 1)
	setup := make(chan struct{})
	e := echo.New()
	e.GET("/setup", func(c *echo.Context) error {
		SetRights(c, cred.rights(""))
		g, release, err := Open(c)
		if err != nil {
			return err
		}
		defer release()
		ctx, _, done := Setup(c, g)
		defer done()
		close(setup)
		<-ctx.Done()
		cause <- context.Cause(ctx)
		return nil
	})
	srv := httptest.NewServer(e)
	defer srv.Close()
	go func() { _, _ = http.Get(srv.URL + "/setup") }()
	select {
	case <-setup:
	case <-time.After(bound):
		t.Fatal("the setup never started")
	}
	cancelSockets()
	select {
	case err := <-cause:
		var he *echo.HTTPError
		if !errors.As(err, &he) || he.Code != http.StatusServiceUnavailable {
			t.Errorf("cause = %v, want a 503", err)
		}
	case <-time.After(bound):
		t.Fatal("the setup ctx did not end on stop")
	}
}
