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
		if err := json.Unmarshal(b, &got.exit); err != nil || got.exit["type"] != "exit" {
			t.Errorf("text frame %q, want an exit frame", b)
		}
		if _, ok := got.exit["code"]; !ok {
			t.Errorf("exit frame %q has no code", b)
		}
	}
}

func wantEnd(t *testing.T, got termGot, code int, reason string, status websocket.StatusCode) {
	t.Helper()
	want := map[string]any{"type": "exit", "code": float64(code)}
	if reason != "" {
		want["reason"] = reason
	}
	if fmt.Sprint(got.exit) != fmt.Sprint(want) || got.status != status {
		t.Errorf("end = %v close %d %q, want %v close %d", got.exit, got.status, got.why, want, status)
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
	}{
		{
			"closed", 0, func(_ *termRig, m *memShell, _ *Guard) { m.closed <- "max time" },
			"max time", "max time", websocket.StatusPolicyViolation,
		},
		{
			"closed beats revoked", 0, func(r *termRig, m *memShell, _ *Guard) { m.closed <- "max time"; revoke(r) },
			"max time", "max time", websocket.StatusPolicyViolation,
		},
		{
			"revoked", 0, func(r *termRig, _ *memShell, _ *Guard) { revoke(r) },
			"revoked", "revoked", websocket.StatusPolicyViolation,
		},
		{
			"unverified", 0, func(_ *termRig, _ *memShell, g *Guard) { g.cut(ErrUnverified, nil) },
			"unverified", "access could not be checked", websocket.StatusTryAgainLater,
		},
		{
			"exit", 0, func(_ *termRig, m *memShell, _ *Guard) { _ = m.far.Close() },
			"exit", "", websocket.StatusNormalClosure,
		},
		{
			"idle", 200 * time.Millisecond, func(*termRig, *memShell, *Guard) {},
			"idle", "idle", websocket.StatusNormalClosure,
		},
		{
			"server stops", 0, func(*termRig, *memShell, *Guard) { cancelSockets() },
			"panel restart", "panel restart", websocket.StatusGoingAway,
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
			wantEnd(t, got, 7, tc.reason, tc.status)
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
			reason := "revoked"
			if closed {
				reason = "max time"
				m.closed <- reason
				time.Sleep(100 * time.Millisecond)
			}
			r.cred.set(ErrRevoked, nil)
			r.cred.signal()
			wantEnd(t, drain(t, ws), 1, reason, websocket.StatusPolicyViolation)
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
	wantEnd(t, drain(t, r.dial(t)), 7, "idle", websocket.StatusNormalClosure)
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
		wantEnd(t, drain(t, ws), 7, "setting off", websocket.StatusPolicyViolation)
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
	time.Sleep(50 * time.Millisecond)
	close(proceed)
	ready(t, ws, m)
	for range 100 {
		if len(m.resized()) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := m.resized(); !slices.Equal(got, [][2]uint{{5000, 900}}) {
		t.Errorf("resizes = %v, want the one sent while opening", got)
	}
	_ = m.far.Close()
	wantEnd(t, drain(t, ws), 7, "", websocket.StatusNormalClosure)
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
			wantEnd(t, drain(t, ws), 1, tc.reason, websocket.StatusPolicyViolation)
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
	wantEnd(t, drain(t, ws), 7, "half open", websocket.StatusPolicyViolation)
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
			r := openRig(t, func(ctx context.Context, _ TermOpen, out io.Writer) (*TermSession, error) {
				close(started)
				<-ctx.Done()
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
		wantEnd(t, drain(t, ws), 1, "revoked", websocket.StatusPolicyViolation)
		<-called
		returns(t, r)
	})
	t.Run("open", func(t *testing.T) {
		m := newMemShell()
		hold, started := make(chan struct{}), make(chan struct{})
		r := openRig(t, func(context.Context, TermOpen, io.Writer) (*TermSession, error) {
			close(started)
			<-hold
			return &m.TermSession, nil
		})
		ws := r.dial(t)
		send(t, ws, websocket.MessageText, openFrame)
		<-started
		revoke(r)
		wantEnd(t, drain(t, ws), 1, "revoked", websocket.StatusPolicyViolation)
		returns(t, r)
		close(hold)
		time.Sleep(100 * time.Millisecond)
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
				wantEnd(t, got, 7, "max time", websocket.StatusPolicyViolation)
			} else {
				wantEnd(t, got, 7, "", websocket.StatusNormalClosure)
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
	r := newTermRig(t, func() TermOptions { return TermOptions{Session: &m.TermSession} })
	ws := r.dial(t)
	send(t, ws, websocket.MessageBinary, "keys nobody reads") // Conn.Write blocks
	time.Sleep(100 * time.Millisecond)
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
		wantEnd(t, drain(t, ws), 1, "the terminal could not be opened", websocket.StatusPolicyViolation)
		r.done(t)
	})
	t.Run("finish", func(t *testing.T) {
		r, m := sessionRig(t, 0)
		m.Finish = func(string) int { panic("boom") }
		ws := r.dial(t)
		ready(t, ws, m)
		_ = m.far.Close()
		wantEnd(t, drain(t, ws), 1, "", websocket.StatusNormalClosure)
		r.done(t)
	})
}
