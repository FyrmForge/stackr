package stream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/labstack/echo/v5"
)

// ErrStopped is the cause of Open's ctx when the panel is stopping.
var ErrStopped = fmt.Errorf("panel restart: %w", context.Canceled)

// TermOptions says how one terminal socket gets its shell. Exactly one of
// Session and Open is set.
type TermOptions struct {
	// Session was opened before the upgrade (the tile terminal).
	Session *TermSession
	// Open opens it after the upgrade, on the client's first frame (the node
	// shell). out writes to the terminal before the shell exists. ctx ends
	// when the client leaves, access ends or the server stops; after that the
	// echo context must not be touched. An error's text is shown to the user
	// as it is, so return only errors fit to show.
	Open func(ctx context.Context, first TermOpen, out io.Writer) (*TermSession, error)
	Idle time.Duration // 0 = none
}

// TermSession is one open shell.
type TermSession struct {
	// Conn is the pty. The pump closes it ahead of Finish, so input stuck in a
	// write stops at once: a second Close must be harmless. Read gives io.EOF
	// when the shell ends; any other error, and a write that fails, is a lost
	// line.
	Conn   io.ReadWriteCloser
	Resize func(cols, rows uint) error
	// Finish closes the pty, writes the audit line and gives the exit code.
	// Safe to call twice, the first call wins.
	Finish func(reason string) int
	// Closed, optional, is the service ending the session, with a reason. It
	// needs a buffer of 1 and is sent before the pty is closed.
	Closed <-chan string
}

// TermOpen is the first frame of a terminal that opens after the upgrade.
type TermOpen struct {
	Type   string `json:"type"`
	Ticket string `json:"ticket"`
}

type termExit struct {
	Type   string `json:"type"`
	Code   int    `json:"code"`
	Reason string `json:"reason,omitempty"`
}

var openWait = 5 * time.Second // for the open frame; tests shorten it

// SetupWait is how long a handler may take to open its shell; tests shorten it.
var SetupWait = 15 * time.Second

// Setup bounds what a handler does before Terminal: ctx ends after SetupWait,
// when the client leaves, when access ends or when the panel stops. ready, once
// the shell is there, lifts the first two; release must be deferred.
func Setup(c *echo.Context, g *Guard) (ctx context.Context, ready func(), release func()) {
	ctx, cancel := context.WithCancelCause(g.Context())
	timer := time.AfterFunc(SetupWait, func() {
		cancel(echo.NewHTTPError(http.StatusGatewayTimeout, "the shell did not start in time"))
	})
	watch := context.AfterFunc(c.Request().Context(), func() { cancel(context.Canceled) })
	forget := register(func() { cancel(echo.NewHTTPError(http.StatusServiceUnavailable, "panel restart")) })
	ready = func() { timer.Stop(); watch() }
	release = func() { ready(); cancel(context.Canceled); forget() }
	return ctx, ready, release
}

// lostWait is what the read side gets to report a shell's exit once a write
// to it has failed. It is longer than the 2 s ExecTTY's Read may spend asking
// Docker whether the shell exited, so a real exit is not called a lost line.
const lostWait = 2500 * time.Millisecond

// termEnd is why a terminal ends and what goes out last.
type termEnd struct {
	finish string // Finish's reason
	reason string // the exit frame's
	status websocket.StatusCode
	close  string // the close frame's: short, it has 123 bytes at most
	guard  bool   // the guard closes the socket
	silent bool   // nobody to tell
	cause  error  // for an Open still running, nil = a plain cancel
}

type pump struct {
	g       *Guard
	ws      *websocket.Conn
	io      context.Context // every read and write; ends when the client goes, and ending it drops the connection
	hangup  context.CancelFunc
	writes  sync.Mutex    // held over each write of terminal bytes
	over    atomic.Bool   // no more terminal bytes, either way
	exited  chan struct{} // the pty read ended
	lost    chan struct{} // the pty is gone without its shell's exit
	lose    func()        // closes lost, once
	sized   chan struct{} // a new size is in cols, rows
	sending atomic.Bool   // output is on its way to the client
	sent    chan struct{} // the last frames are out
	active  atomic.Int64  // when a terminal byte last moved
	idle    time.Duration

	mu         sync.Mutex
	s          *TermSession
	cols, rows uint // the last size asked for before there was a shell

	// main's alone
	closed     *string
	failed     string // why Open gave no session
	cancelOpen context.CancelCauseFunc
}

// Terminal runs a shell over a websocket: binary frames are the terminal's
// bytes both ways, a text {"type":"resize","cols":n,"rows":n} in resizes it,
// a text {"type":"ready"} goes out once the shell is attached, ahead of its
// output (input sent before it may be dropped), and the last frame out is text
// {"type":"exit","code":n,"reason":".."}. The caller has run its origin check.
func Terminal(c *echo.Context, o TermOptions) error {
	p := &pump{
		exited: make(chan struct{}), sent: make(chan struct{}), idle: o.Idle, s: o.Session, cancelOpen: func(error) {},
		lost: make(chan struct{}), sized: make(chan struct{}, 1),
	}
	p.lose = sync.OnceFunc(func() { close(p.lost) })
	g, release, err := Open(c)
	if err != nil {
		p.abandon(err)
		return err
	}
	defer release()
	p.g = g
	ws, ctx, done, err := socket(c, func() {
		// the guard is about to close: let the exit frame out first
		select {
		case <-p.sent:
		case <-time.After(closeWait * 2 / 3):
		}
	})
	if err != nil {
		p.abandon(g.Refused())
		return nil // Accept already wrote the error response
	}
	p.ws = ws
	p.io, p.hangup = context.WithCancel(ctx)
	defer p.hangup() // after done: it would drop the connection under a close
	defer done()
	ws.SetReadLimit(1 << 20)
	p.run(o)
	return nil
}

// abandon finishes a shell whose socket never opened; refused is why access
// said no, nil when the client is the one that failed.
func (p *pump) abandon(refused error) {
	if p.s == nil {
		return
	}
	reason := "client gone"
	if stopped() {
		reason = "panel restart"
	}
	var he *echo.HTTPError
	if errors.As(refused, &he) && he.Code == http.StatusForbidden {
		reason = "revoked"
	} else if refused != nil {
		reason = "unverified"
	}
	select {
	case <-p.finish(p.s, reason):
	case <-time.After(cleanupWait):
	}
}

func (p *pump) finish(s *TermSession, reason string) <-chan int {
	code, cancelOpen := make(chan int, 1), p.cancelOpen
	go func() {
		code <- shut(s, reason)
		cancelOpen(nil) // not before: the shell's exit lookup may use Open's ctx
	}()
	return code
}

// shut closes the pty and finishes the shell; a panic gives code 1.
func shut(s *TermSession, reason string) (code int) {
	code = 1
	defer recovered()
	_ = s.Conn.Close()
	return s.Finish(reason)
}

// recovered keeps a callback's panic from ending the panel: these goroutines
// are outside echo's Recover.
func recovered() {
	if r := recover(); r != nil {
		slog.Error("stream: terminal panicked", "panic", r, "stack", string(debug.Stack()))
	}
}

// caught is deferred where the pump calls the pty: a panic is a lost line.
func (p *pump) caught() {
	if r := recover(); r != nil {
		slog.Error("stream: terminal panicked", "panic", r, "stack", string(debug.Stack()))
		p.lose()
	}
}

// run is the one place a terminal ends: every other goroutine only signals.
func (p *pump) run(o TermOptions) {
	stop, stopped := context.WithCancel(context.Background())
	defer stopped()
	defer register(stopped)()

	var (
		first  chan *TermOpen
		openBy <-chan time.Time
		opened chan opening
		closed <-chan string
		idle   <-chan time.Time
		clock  *time.Timer
	)
	start := func(s *TermSession) {
		p.touch()
		p.mu.Lock()
		p.s = s
		p.mu.Unlock()
		closed = s.Closed
		if p.idle > 0 {
			clock = time.NewTimer(p.idle)
			idle = clock.C
		}
		go p.output(s)
	}
	if o.Session != nil {
		start(o.Session)
	} else {
		first, openBy = make(chan *TermOpen, 1), time.After(openWait)
	}
	go p.input(first)

	for {
		select {
		case <-p.g.Context().Done():
		case <-stop.Done():
		case <-p.io.Done():
		case <-p.exited:
		case <-p.lost:
		case <-idle:
			clock.Reset(max(p.idle-p.quiet(), time.Millisecond))
		case reason := <-closed:
			p.closed = &reason
		case <-openBy:
			p.failed = "the terminal was not asked to open in time"
		case f := <-first:
			first, openBy = nil, nil
			if f == nil {
				p.failed = "the first message did not open the terminal"
				break
			}
			var octx context.Context
			octx, p.cancelOpen = context.WithCancelCause(p.g.Context())
			opened = make(chan opening, 1)
			go func(ch chan<- opening) {
				r := opening{err: errors.New("the terminal could not be opened")}
				defer func() { ch <- r }()
				defer recovered()
				r.s, r.err = o.Open(octx, *f, p)
			}(opened)
		case r := <-opened:
			opened = nil
			switch {
			case r.err != nil:
				p.failed = r.err.Error()
				p.mu.Lock()
				p.s = r.s // one that came with the error is finished too
				p.mu.Unlock()
			case r.s == nil:
				p.failed = "the terminal could not be opened"
			default:
				start(r.s)
			}
		}
		if end := p.why(stop); end != nil {
			p.end(end, opened)
			return
		}
	}
}

type opening struct {
	s   *TermSession
	err error
}

// why looks at every cause in the order that decides when several happen at
// once, nil while the terminal goes on.
func (p *pump) why(stop context.Context) *termEnd {
	if p.closed == nil && p.s != nil {
		select {
		case reason := <-p.s.Closed:
			p.closed = &reason
		default:
		}
	}
	cause := p.g.Cause()
	switch {
	case p.closed != nil:
		return &termEnd{finish: *p.closed, reason: *p.closed, status: websocket.StatusPolicyViolation, close: "session ended"}
	case errors.Is(cause, ErrRevoked):
		return &termEnd{finish: "revoked", reason: "revoked", guard: true}
	case cause != nil:
		return &termEnd{finish: "unverified", reason: ErrUnverified.Error(), guard: true}
	case isDone(p.exited):
		return &termEnd{finish: "exit", status: websocket.StatusNormalClosure}
	case isDone(p.lost):
		return &termEnd{finish: "line lost", reason: "line lost", status: websocket.StatusInternalError, close: "line lost"}
	// a shell that came with an error never started: it has no idle time
	case p.failed == "" && p.s != nil && p.idle > 0 && p.quiet() >= p.idle:
		return &termEnd{finish: "idle", reason: "idle", status: websocket.StatusNormalClosure, close: "idle"}
	case stop.Err() != nil:
		return &termEnd{cause: ErrStopped, finish: "panel restart", reason: "panel restart", status: websocket.StatusGoingAway, close: "panel restart"}
	case p.failed != "":
		return &termEnd{finish: "open failed", reason: p.failed, status: websocket.StatusPolicyViolation, close: "not opened"}
	case p.io.Err() != nil:
		return &termEnd{finish: "client gone", silent: true}
	}
	return nil
}

func isDone(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// end finishes the shell once and sends the last frames. opened is non-nil
// while Open still runs.
func (p *pump) end(e *termEnd, opened <-chan opening) {
	p.over.Store(true)
	deadline := time.After(cleanupWait)
	var finished <-chan int
	code := 1 // no shell, or one that did not say in time
	if p.s != nil {
		finished = p.finish(p.s, e.finish)
	} else {
		p.cancelOpen(e.cause)
	}
	if !e.silent {
		wait, cut := time.NewTimer(cleanupWait), p.g.Context().Done()
		for waiting := finished != nil; waiting; {
			select {
			case code = <-finished:
				finished, waiting = nil, false
			case <-cut: // now or during the wait: the guard closes soon
				cut = nil
				wait.Reset(closeWait / 3)
			case <-wait.C:
				waiting = false
			}
		}
		p.last(e, code)
	}
	close(p.sent)
	if opened != nil { // then there was no shell to finish
		// a shell that arrives now is finished all the same
		late := make(chan int)
		go func() {
			defer close(late)
			if r := <-opened; r.s != nil {
				shut(r.s, e.finish)
			}
		}()
		finished = late
	}
	if finished != nil {
		select {
		case <-finished:
		case <-deadline:
		}
	}
}

// last sends the exit frame and, unless the guard does, closes. A client that
// does not take the frame is dropped: soon when the guard is waiting to close,
// else after cleanupWait, so a short stall loses nothing.
func (p *pump) last(e *termEnd, code int) {
	wait := cleanupWait
	if e.guard {
		wait = closeWait
	}
	drop := time.AfterFunc(wait, p.hangup)
	p.writes.Lock() // no bytes after this: over is set, Write looks inside the lock
	defer p.writes.Unlock()
	b, _ := json.Marshal(termExit{"exit", code, e.reason})
	_ = p.ws.Write(p.io, websocket.MessageText, b)
	drop.Stop() // the close has its own bounds, and dropping now loses output
	if !e.guard {
		_ = p.ws.Close(e.status, e.close)
	}
}

func (p *pump) touch()               { p.active.Store(time.Now().UnixNano()) }
func (p *pump) quiet() time.Duration { return time.Since(time.Unix(0, p.active.Load())) }

// Write writes terminal bytes, unless the terminal is over or access ended.
// It is also the terminal as Open writes to it.
func (p *pump) Write(b []byte) (int, error) {
	if err := p.send(websocket.MessageBinary, b); err != nil {
		return 0, err
	}
	return len(b), nil
}

// send writes one frame ahead of the exit frame.
func (p *pump) send(typ websocket.MessageType, b []byte) error {
	p.writes.Lock()
	defer p.writes.Unlock()
	if p.over.Load() || !p.g.Live() {
		return io.ErrClosedPipe
	}
	if typ == websocket.MessageBinary && len(b) > 0 {
		p.touch()
	}
	if err := p.ws.Write(p.io, typ, b); err != nil {
		p.hangup()
		return err
	}
	return nil
}

// output says the shell is ready and carries its bytes to the client.
func (p *pump) output(s *TermSession) {
	defer p.caught()
	select { // a size asked for so far is applied right here
	case <-p.sized:
	default:
	}
	p.resize(s)
	if p.send(websocket.MessageText, []byte(`{"type":"ready"}`)) != nil {
		return
	}
	go p.resizes(s) // from here on the only caller of Resize
	buf := make([]byte, 32<<10)
	for {
		n, err := s.Conn.Read(buf)
		if n > 0 {
			p.sending.Store(true)
			_, werr := p.Write(buf[:n])
			p.sending.Store(false)
			if werr != nil {
				return
			}
		}
		if errors.Is(err, io.EOF) {
			close(p.exited)
			return
		}
		if err != nil {
			p.lose()
			return
		}
	}
}

func (p *pump) resizes(s *TermSession) {
	defer p.caught()
	for {
		select {
		case <-p.sent:
			return
		case <-p.sized:
			p.resize(s)
		}
	}
}

// resize applies the newest size asked for.
func (p *pump) resize(s *TermSession) {
	p.mu.Lock()
	cols, rows := p.cols, p.rows
	p.mu.Unlock()
	if cols > 0 {
		_ = s.Resize(cols, rows)
	}
}

// unheard gives up on a shell that takes no input. A shell that just exited
// fails the write too, so the read side first gets lostWait to say so. Time
// spent sending to a slow client does not count: it has not read that far. Up
// to cleanupWait, or output that never lets up would keep a deaf shell open.
func (p *pump) unheard() {
	give := time.After(cleanupWait)
	for waited := 0; waited < 10; {
		select {
		case <-p.exited:
			return
		case <-p.sent:
			return
		case <-give:
			p.lose()
			return
		case <-time.After(lostWait / 10):
		}
		if !p.sending.Load() {
			waited++
		}
	}
	p.lose()
}

// input carries the client's keys and resizes to the shell. It reads until
// the connection ends, so the close handshake is answered.
func (p *pump) input(first chan<- *TermOpen) {
	defer p.caught()
	deaf := false // a write failed: more keys would run a broken command
	for {
		typ, b, err := p.ws.Read(p.io)
		if err != nil {
			p.hangup()
			return
		}
		if p.over.Load() || !p.g.Live() {
			continue
		}
		if first != nil {
			var f TermOpen
			if typ == websocket.MessageText && json.Unmarshal(b, &f) == nil && f.Type == "open" {
				first <- &f
			} else {
				first <- nil
			}
			first = nil
			continue
		}
		if typ == websocket.MessageBinary {
			p.mu.Lock()
			s := p.s
			p.mu.Unlock()
			if s != nil && len(b) > 0 && !deaf { // keys typed before the shell are dropped
				p.touch()
				if n, err := s.Conn.Write(b); err != nil || n < len(b) {
					deaf = true
					go p.unheard()
				}
			}
			continue
		}
		var m struct {
			Type       string
			Cols, Rows uint
		}
		if json.Unmarshal(b, &m) != nil || m.Type != "resize" || m.Cols == 0 || m.Rows == 0 {
			continue
		}
		p.mu.Lock()
		p.cols, p.rows = m.Cols, m.Rows
		p.mu.Unlock()
		select {
		case p.sized <- struct{}{}:
		default:
		}
	}
}
