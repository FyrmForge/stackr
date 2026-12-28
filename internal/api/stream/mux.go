package stream

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"runtime/debug"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/api/stream/wire"
)

const (
	maxSubs = 64 // running handlers per socket: far above what a page opens

	// Event frames held per socket, the one being written included, so that
	// a slow tab costs little memory and its producers wait instead.
	maxEvents = 16
	maxBytes  = 2 << 20
	// One event may be bigger when it is alone in the queue: a canvas is about
	// 2.3 KB per app.
	maxEvent = 8 << 20

	// Answers (open, closed) never wait, so a browser that asks and does not
	// read is dropped instead of growing the queue.
	maxControl = 256

	writeLimit = 30 * time.Second // then the peer counts as gone
)

// FrameConn is one socket, in whole text frames. Close must unblock a pending
// Read and Write.
type FrameConn interface {
	Read(ctx context.Context) ([]byte, error)
	Write(ctx context.Context, b []byte) error
	Close(code websocket.StatusCode, reason string) error
}

var active atomic.Int64

// Active is the number of subscriptions whose handler has not returned, over
// all sockets.
func Active() int { return int(active.Load()) }

var (
	socketsMu sync.Mutex
	sockets   = map[*context.CancelFunc]struct{}{}
)

// register has Stop cancel a socket, at once if Stop already ran. Until
// forgotten it is one WaitStopped waits for.
func register(cancel context.CancelFunc) (forget func()) {
	socketsMu.Lock()
	defer socketsMu.Unlock()
	if stopped() {
		cancel()
	}
	sockets[&cancel] = struct{}{}
	return func() {
		socketsMu.Lock()
		defer socketsMu.Unlock()
		delete(sockets, &cancel)
	}
}

func cancelSockets() {
	socketsMu.Lock()
	defer socketsMu.Unlock()
	for cancel := range sockets {
		(*cancel)()
	}
}

// WaitStopped stops every stream and waits, bounded, for the sockets and
// terminals to end: they are hijacked, so the server's shutdown does not.
func WaitStopped() {
	Stop()
	waitSockets(cleanupWait + closeWait) // a terminal's cleanup, then its close
}

func waitSockets(limit time.Duration) {
	for end := time.Now().Add(limit); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		socketsMu.Lock()
		n := len(sockets)
		socketsMu.Unlock()
		if n == 0 {
			return
		}
	}
	slog.Warn("stream: sockets still open at shutdown")
}

// ServeMux runs the subscriptions of one socket through e until the socket or
// the server ends. kinds says which stream kinds the socket carries, and e
// must use Allow. It returns once every handler has.
func ServeMux(conn FrameConn, e *echo.Echo, handshake *http.Request, kinds func(wire.Kind) bool) {
	// Not the handshake's context: none of its values may reach a handler.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer register(cancel)()
	newMux(conn, e, handshake, kinds).serve(ctx)
}

type frame struct {
	id    uint64
	b     []byte
	event bool
}

// closeCause is why a socket ends from our side.
type closeCause struct {
	code   websocket.StatusCode
	reason string
}

func (c closeCause) Error() string { return c.reason }

type mux struct {
	conn      FrameConn
	e         *echo.Echo
	handshake *http.Request
	kinds     func(wire.Kind) bool

	ctx    context.Context
	cancel context.CancelCauseFunc
	wg     sync.WaitGroup
	lastID uint64 // the reader's alone

	// mu is never held across anything that blocks or calls out.
	mu       sync.Mutex
	wake     chan struct{} // closed and replaced when the queue changes
	q        []frame
	events   int // held event frames: queued or being written
	bytes    int // and their size
	answers  int // held open and closed frames
	subs     map[uint64]*sub
	flushing bool // the log flusher: started by the first log sub
	waiting  *sub // the log sub first in line for room, see flushRows
}

func newMux(conn FrameConn, e *echo.Echo, handshake *http.Request, kinds func(wire.Kind) bool) *mux {
	return &mux{conn: conn, e: e, handshake: handshake, kinds: kinds, subs: map[uint64]*sub{}}
}

// serve runs until parent is cancelled (the server stops) or the socket ends.
func (m *mux) serve(parent context.Context) {
	m.wake = make(chan struct{})
	m.ctx, m.cancel = context.WithCancelCause(parent)
	// Reads have their own context: cancelling one drops the connection, and
	// the close code would never go out.
	reading, stopReading := context.WithCancel(context.Background())
	m.wg.Add(2)
	go m.read(reading)
	go m.write()
	<-m.ctx.Done()
	end := closeCause{websocket.StatusGoingAway, "server going away"}
	if c, ok := context.Cause(m.ctx).(closeCause); ok {
		end = c
	}
	_ = m.conn.Close(end.code, end.reason)
	stopReading()
	m.wg.Wait()
}

func (m *mux) end(code websocket.StatusCode, reason string) { m.cancel(closeCause{code, reason}) }

func (m *mux) flood() { m.end(websocket.StatusPolicyViolation, "too many unread answers") }

// recovered is deferred by the socket's own goroutines, which are outside
// echo's Recover: a panic ends this socket, not the panel.
func (m *mux) recovered(what string) {
	if r := recover(); r != nil {
		slog.Error("stream: "+what+" panicked", "panic", r, "stack", string(debug.Stack()))
		m.end(websocket.StatusInternalError, what+" failed")
	}
}

func (m *mux) read(ctx context.Context) {
	defer m.wg.Done()
	defer m.recovered("socket read")
	for m.ctx.Err() == nil {
		b, err := m.conn.Read(ctx)
		if err != nil {
			m.end(websocket.StatusNormalClosure, "")
			return
		}
		var in wire.In
		if err := json.Unmarshal(b, &in); err != nil {
			m.end(websocket.StatusPolicyViolation, "bad message")
			return
		}
		switch {
		case in.Op == "unsub":
			m.unsub(in.ID)
		case in.Op == "sub" && in.ID > m.lastID:
			m.lastID = in.ID
			m.subscribe(in)
		default:
			m.end(websocket.StatusPolicyViolation, "bad message")
			return
		}
	}
}

// beat tells the browser that a quiet socket is alive. It is not queued, so
// no limit counts it.
var beat = []byte(`{"op":"beat"}`)

func (m *mux) write() {
	defer m.wg.Done()
	defer m.recovered("socket write")
	every := Heartbeat
	quiet := time.NewTimer(every) // since the last write
	defer quiet.Stop()
	for {
		var f frame
		m.mu.Lock()
		for f.b == nil && len(m.q) == 0 && m.ctx.Err() == nil {
			wake := m.wake
			m.mu.Unlock()
			select {
			case <-wake:
			case <-m.ctx.Done():
			case <-quiet.C:
				f.b = beat
			}
			m.mu.Lock()
		}
		if m.ctx.Err() != nil {
			m.mu.Unlock()
			return
		}
		queued := f.b == nil
		if queued {
			f = m.q[0]
			m.q = slices.Delete(m.q, 0, 1) // still counted until written
		}
		m.mu.Unlock()

		ctx, cancel := context.WithTimeout(m.ctx, writeLimit)
		err := m.conn.Write(ctx, f.b)
		cancel()
		if err != nil {
			m.end(websocket.StatusNormalClosure, "write failed")
			return
		}
		quiet.Reset(every)
		if !queued {
			continue
		}
		m.mu.Lock()
		m.release(f)
		m.changed()
		m.mu.Unlock()
	}
}

// changed wakes whoever waits on the queue. Called with mu held, as are push,
// release, purge and control.
func (m *mux) changed() {
	close(m.wake)
	m.wake = make(chan struct{})
}

func (m *mux) push(f frame) {
	m.q = append(m.q, f)
	if f.event {
		m.events++
		m.bytes += len(f.b)
	} else {
		m.answers++
	}
	m.changed()
}

func (m *mux) release(f frame) {
	if f.event {
		m.events--
		m.bytes -= len(f.b)
	} else {
		m.answers--
	}
}

func (m *mux) purge(drop func(frame) bool) {
	m.q = slices.DeleteFunc(m.q, func(f frame) bool {
		if !drop(f) {
			return false
		}
		m.release(f)
		return true
	})
	m.changed()
}

// control queues an open or closed frame without waiting. It reports that too
// many are held: the caller then calls flood, outside mu.
func (m *mux) control(id uint64, v any) (full bool) {
	b, err := wire.Encode(v)
	if err != nil {
		return false // plain structs of strings and numbers
	}
	m.push(frame{id: id, b: b})
	return m.answers > maxControl
}

func (m *mux) closed(id uint64, status int) (full bool) {
	return m.control(id, wire.Closed{Op: "closed", ID: id, Status: status})
}

func (m *mux) refuse(id uint64, status int) {
	m.mu.Lock()
	full := m.closed(id, status)
	m.mu.Unlock()
	if full {
		m.flood()
	}
}

func (m *mux) unsub(id uint64) {
	m.mu.Lock()
	s := m.subs[id]
	if s != nil {
		s.dropped = true
		m.unwait(s)
	}
	// Also a finished sub whose closed is still queued.
	m.purge(func(f frame) bool { return f.id == id })
	m.mu.Unlock()
	if s != nil {
		s.cancel()
	}
}

// unwait lets go of a sub that waits for room, and so of its rows. Called
// with mu held.
func (m *mux) unwait(s *sub) {
	if m.waiting == s {
		m.waiting = nil
	}
}

// The handshake headers a subscription's request carries.
var copied = []string{"Cookie", "X-Forwarded-For", "X-Forwarded-Proto", "X-Real-Ip", "Forwarded", "User-Agent"}

func (m *mux) subscribe(in wire.In) {
	u, ok := SubURL(in.URL)
	if !ok {
		m.refuse(in.ID, http.StatusNotFound)
		return
	}
	m.mu.Lock()
	if len(m.subs) >= maxSubs {
		m.mu.Unlock()
		m.refuse(in.ID, http.StatusTooManyRequests)
		return
	}
	s := &sub{m: m, id: in.ID}
	s.ctx, s.cancel = context.WithCancel(m.ctx)
	m.subs[s.id] = s
	m.mu.Unlock()

	h := http.Header{"Accept": {"text/event-stream"}}
	for _, k := range copied {
		if v := m.handshake.Header.Values(k); len(v) > 0 {
			h[k] = slices.Clone(v)
		}
	}
	if in.Last != "" {
		h.Set("Last-Event-ID", in.Last)
	}
	req := (&http.Request{
		Method: http.MethodGet, URL: u, RequestURI: in.URL,
		Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: h, Body: http.NoBody,
		Host: m.handshake.Host, RemoteAddr: m.handshake.RemoteAddr,
	}).WithContext(context.WithValue(WithSub(s.ctx, m.kinds), sinkKey{}, s))

	n := active.Add(1)
	slog.Debug("stream: sub open", "active", n)
	m.wg.Add(1)
	go m.run(s, req)
}

// run is one subscription's handler, from the router to the closed frame.
func (m *mux) run(s *sub, req *http.Request) {
	defer m.wg.Done()
	w := &discard{header: http.Header{}}
	func() {
		defer func() {
			if r := recover(); r != nil {
				// Logged even for a sub nobody waits for any more.
				slog.Error("stream: subscription panicked", "panic", r, "stack", string(debug.Stack()))
				s.markFailed()
			}
		}()
		m.e.ServeHTTP(w, req)
	}()
	s.cancel()
	n := active.Add(-1)
	slog.Debug("stream: sub closed", "active", n)

	m.mu.Lock()
	delete(m.subs, s.id)
	m.unwait(s)
	status := 0
	switch {
	case s.isCut && !s.revoked:
		status = http.StatusServiceUnavailable
	case s.isCut:
	case s.failed:
		status = http.StatusInternalServerError
	case !s.started && w.status == 0:
		status = http.StatusOK // as net/http answers a handler that wrote nothing
	case !s.started:
		status = w.status
	}
	full := false
	if !s.dropped && m.ctx.Err() == nil {
		full = m.closed(s.id, status)
	}
	m.mu.Unlock()
	if full {
		m.flood()
	}
}

// discard is the response of a subscription's request: the status is kept, the
// body goes nowhere. No Unwrap and no Hijack, so nothing gets past it.
type discard struct {
	header http.Header
	status int
}

func (d *discard) Header() http.Header { return d.header }

func (d *discard) WriteHeader(status int) {
	if d.status == 0 {
		d.status = status
	}
}

func (d *discard) Write(b []byte) (int, error) {
	d.WriteHeader(http.StatusOK)
	return len(b), nil
}

// Flush is here because echo's Response panics over a writer without it.
func (d *discard) Flush() {}
