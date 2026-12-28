package stream

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"sync"
	"time"

	"github.com/labstack/echo/v5"
)

// An open stream follows the user's rights: the middleware stores one check in
// the request, and one watcher per stream runs it again while the stream is
// open. A stream never runs longer than maxAge on access not checked again.
const (
	checkTimeout = 5 * time.Second
	retryAfter   = 2 * time.Second
	maxAge       = 20 * time.Second // from the start of the last good check
	signalWithin = 5 * time.Second  // a good check after an access change, or cut
	cleanupWait  = 5 * time.Second
)

// CheckEvery is how often an open stream asks again whether its access still
// holds, without any signal. Tests make it short.
var CheckEvery = 10 * time.Second

// closeWait is how long a last message may take before the pipe is cut.
const closeWait = time.Second

var (
	// ErrRevoked is the cause when the check said no. A check returns an
	// error that wraps it; any other error is a failed check.
	ErrRevoked = errors.New("access ended")
	// ErrUnverified is the cause when no good answer came in time. It is not
	// a sign out: the client may connect again.
	ErrUnverified = errors.New("access could not be checked")
)

// Rights is the stored check. It holds plain values only, never the request.
type Rights struct {
	// Key names the credential: reads for it at the same moment are one.
	Key string
	// Changes subscribes to "this user's access changed": next is the channel
	// that closes on the next change.
	Changes func() (next func() <-chan struct{}, done func())
	// Read checks the credential and loads who it is now.
	Read func(context.Context) (who any, err error)
	// May judges who against the route and whatever Also added.
	May []func(ctx context.Context, who any) error
}

const (
	rightsKey   = "stream.rights"
	guardKey    = "stream.guard"
	lastWordKey = "stream.lastword"
)

// SetRights stores the check, the middleware's (and a test's) one way in. A
// second gate on a route adds its rule, it never replaces the first.
func SetRights(c *echo.Context, r Rights) {
	if old, ok := c.Get(rightsKey).(Rights); ok {
		old.May = append(old.May, r.May...)
		r = old
	}
	c.Set(rightsKey, r)
}

// Also adds a handler's own rule to the stored check. Call it before the
// stream starts.
func Also(c *echo.Context, check func(ctx context.Context, who any) error) {
	if r, ok := c.Get(rightsKey).(Rights); ok {
		r.May = append(r.May[:len(r.May):len(r.May)], check)
		c.Set(rightsKey, r)
	}
}

// OnRevoked is what a Watch sends last when access ends. It must hold nothing
// the viewer may no longer see.
func OnRevoked(c *echo.Context, last func() []Msg) { c.Set(lastWordKey, last) }

// Recheck is the open guard's Recheck, as the answer for a request with no
// byte sent yet.
func Recheck(c *echo.Context) error {
	g, ok := c.Get(guardKey).(*Guard)
	if !ok {
		return echo.NewHTTPError(http.StatusInternalServerError, "this stream has no access check")
	}
	if err := g.Recheck(); err != nil {
		return refusal(err)
	}
	return nil
}

// Guard is one stream's watcher.
type Guard struct {
	ctx      context.Context
	cancel   context.CancelCauseFunc
	rights   Rights
	quit     chan struct{}
	exited   chan struct{}
	cleanups sync.WaitGroup
	hooking  sync.WaitGroup // hooks running now

	mu       sync.Mutex
	cause    error
	released bool
	hooks    []func(cause error)
}

// Open is the request's guard: the first caller checks fresh and starts the
// watcher, later callers share it. release must be deferred; after it nothing
// touches the request. Without a stored check it refuses.
func Open(c *echo.Context) (g *Guard, release func(), err error) {
	if g, ok := c.Get(guardKey).(*Guard); ok {
		return g, func() {}, g.Refused()
	}
	r, ok := c.Get(rightsKey).(Rights)
	if !ok || r.Read == nil {
		return nil, nil, echo.NewHTTPError(http.StatusInternalServerError, "this stream has no access check")
	}
	g, err = watch(context.WithoutCancel(c.Request().Context()), r)
	if err != nil {
		return nil, nil, refusal(err)
	}
	c.Set(guardKey, g)
	leave := func() bool { return true }
	if s := sinkOf(c); s != nil {
		// The socket let go: end what the handler waits on. Not a cut, so
		// there is no cause.
		leave = context.AfterFunc(s.ctx, func() { g.cancel(context.Canceled) })
	}
	return g, sync.OnceFunc(func() {
		leave()
		c.Set(guardKey, nil)
		g.release()
	}), nil
}

func refusal(cause error) error {
	if errors.Is(cause, ErrRevoked) {
		return echo.NewHTTPError(http.StatusForbidden, ErrRevoked.Error())
	}
	return echo.NewHTTPError(http.StatusServiceUnavailable, ErrUnverified.Error())
}

// watch takes the change channel first and then checks, so no change is
// missed, and only then hands out the guard.
func watch(parent context.Context, r Rights) (*Guard, error) {
	next, unsubscribe := func() <-chan struct{} { return nil }, func() {}
	if r.Changes != nil {
		next, unsubscribe = r.Changes()
	}
	g := &Guard{rights: r, quit: make(chan struct{}), exited: make(chan struct{})}
	g.ctx, g.cancel = context.WithCancelCause(parent)
	deadline, stop := context.WithTimeout(g.ctx, signalWithin)
	defer stop()
	for {
		changed := next()
		started, err := g.check(deadline, g.rights.Key, changed)
		select {
		case <-changed:
			if deadline.Err() == nil {
				continue // it changed under the check: check again
			}
			err = ErrUnverified
		default:
		}
		if err != nil {
			unsubscribe()
			g.cancel(err)
			return nil, err
		}
		go g.run(next, changed, started, unsubscribe)
		return g, nil
	}
}

func (g *Guard) run(next func() <-chan struct{}, changed <-chan struct{}, good time.Time, unsubscribe func()) {
	defer close(g.exited)
	defer unsubscribe()
	type result struct {
		seq     int
		started time.Time
		err     error
	}
	var (
		results       = make(chan result)
		seq           int
		running       bool
		lastErr                          = context.DeadlineExceeded // why the last check did not answer
		stopCheck     context.CancelFunc = func() {}
		retry, urgent <-chan time.Time
	)
	tick := time.NewTicker(CheckEvery)
	hard := time.NewTimer(maxAge - time.Since(good))
	defer func() { stopCheck(); tick.Stop(); hard.Stop() }()
	check := func() {
		stopCheck()
		seq++
		running, retry = true, nil
		ctx, cancel := context.WithTimeout(g.ctx, checkTimeout)
		stopCheck = cancel
		go func(n int, changed <-chan struct{}) {
			started, err := g.check(ctx, g.rights.Key, changed)
			select {
			case results <- result{n, started, err}:
			case <-g.quit:
			case <-g.ctx.Done():
			}
		}(seq, changed)
	}
	for {
		select {
		case <-g.quit:
			return
		case <-g.ctx.Done():
			return
		case <-hard.C:
			g.cut(ErrUnverified, lastErr)
		case <-urgent:
			g.cut(ErrUnverified, lastErr)
		case <-changed:
			// what was running read the old world: drop it
			changed = next()
			if urgent == nil {
				urgent = time.After(signalWithin)
			}
			check()
		case <-tick.C:
			if !running {
				check()
			}
		case <-retry:
			check()
		case res := <-results:
			if res.seq != seq {
				continue
			}
			running = false
			switch {
			case errors.Is(res.err, ErrRevoked):
				g.cut(ErrRevoked, res.err)
			case res.err != nil:
				lastErr = res.err
				retry = time.After(retryAfter)
			case time.Since(res.started) < maxAge:
				hard.Reset(maxAge - time.Since(res.started))
				urgent, lastErr = nil, context.DeadlineExceeded
			}
		}
	}
}

// check is one fresh read and judgement. It returns when ctx ends even if the
// read does not; started is when the read behind the answer began.
func (g *Guard) check(ctx context.Context, key string, changed <-chan struct{}) (time.Time, error) {
	type answer struct {
		started time.Time
		err     error
	}
	done := make(chan answer, 1)
	go func() {
		f := g.read(ctx, flightKey{key, changed})
		defer f.leave()
		select {
		case <-f.done:
		case <-ctx.Done():
			done <- answer{err: ctx.Err()}
			return
		}
		err := f.err
		for _, may := range g.rights.May {
			if err != nil {
				break
			}
			err = caught(func() error { return may(ctx, f.who) })
		}
		done <- answer{f.started, err}
	}()
	select {
	case a := <-done:
		return a.started, a.err
	case <-ctx.Done():
		return time.Time{}, ctx.Err()
	}
}

type flightKey struct {
	key     string
	changed <-chan struct{} // a read begun before a change is never joined after it
}

type flight struct {
	done    chan struct{}
	started time.Time
	who     any
	err     error
	cancel  context.CancelFunc
	waiters int // under flights
}

// leave cancels the read once nobody waits for it.
func (f *flight) leave() {
	flights.Lock()
	defer flights.Unlock()
	if f.waiters--; f.waiters == 0 {
		f.cancel()
	}
}

var flights = struct {
	sync.Mutex
	m map[flightKey]*flight
}{m: map[flightKey]*flight{}}

// read starts the credential read, or joins the one running for it. Nothing
// is kept once it has answered.
func (g *Guard) read(ctx context.Context, k flightKey) *flight {
	flights.Lock()
	defer flights.Unlock()
	if f := flights.m[k]; f != nil && f.waiters > 0 && time.Since(f.started) < checkTimeout {
		f.waiters++
		return f
	}
	f := &flight{done: make(chan struct{}), started: time.Now(), waiters: 1}
	if k.key != "" {
		flights.m[k] = f
	}
	read := g.rights.Read
	// its own clock: one waiter leaving does not cancel it for the others
	own, cancel := context.WithTimeout(context.WithoutCancel(ctx), checkTimeout)
	f.cancel = cancel
	go func() {
		defer cancel()
		f.err = caught(func() (err error) {
			f.who, err = read(own)
			return err
		})
		flights.Lock()
		if flights.m[k] == f {
			delete(flights.m, k)
		}
		flights.Unlock()
		close(f.done)
	}()
	return f
}

// caught runs f, one part of a check. A panic in it is a failed check like
// any other, so the stream is cut and the panel lives.
func caught(f func() error) (err error) {
	defer func() {
		if p := recover(); p != nil {
			slog.Error("stream access check panicked", "panic", p, "stack", string(debug.Stack()))
			err = fmt.Errorf("access check panicked: %v", p)
		}
	}()
	return f()
}

// Context ends, with the cause, when access ends.
func (g *Guard) Context() context.Context { return g.ctx }

// Live says bytes may still move.
func (g *Guard) Live() bool { return g.Cause() == nil }

// Cause is ErrRevoked or ErrUnverified once the stream is cut, else nil.
func (g *Guard) Cause() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.cause
}

// Refused is the HTTP answer for a stream cut before its first byte, nil
// while it is live.
func (g *Guard) Refused() error {
	if c := g.Cause(); c != nil {
		return refusal(c)
	}
	return nil
}

// Recheck runs a check that starts now and waits for it: nil means the user
// still has access. Anything else cuts the stream and is its cause. It never
// touches the request.
func (g *Guard) Recheck() error {
	ctx, cancel := context.WithTimeout(g.ctx, checkTimeout)
	defer cancel()
	// no key: never an answer from a read that began before this call
	_, err := g.check(ctx, "", nil)
	if err == nil {
		return g.Cause()
	}
	cause := ErrUnverified
	if errors.Is(err, ErrRevoked) {
		cause = ErrRevoked
	}
	g.cut(cause, err)
	if c := g.Cause(); c != nil {
		return c
	}
	return cause // released: nothing left to cut
}

// OnCut runs f when the stream is cut, at once if it already was. f must not
// block; slow work goes through Go.
func (g *Guard) OnCut(f func(cause error)) {
	g.mu.Lock()
	cause, open := g.cause, !g.released
	if cause == nil {
		g.hooks = append(g.hooks, f)
		g.mu.Unlock()
		return
	}
	if open { // release waits for this one too
		g.hooking.Add(1)
		defer g.hooking.Done()
	}
	g.mu.Unlock()
	_ = caught(func() error { f(cause); return nil }) // unlocked: f may ask the guard
}

// Go runs cleanup that release waits for, up to cleanupWait. Call it from an
// OnCut hook only.
func (g *Guard) Go(f func()) { g.cleanups.Go(f) }

func (g *Guard) cut(cause, last error) {
	g.mu.Lock()
	// an ended ctx without a cause is a viewer that left: nothing to refuse
	if g.cause != nil || g.released || g.ctx.Err() != nil {
		g.mu.Unlock()
		return
	}
	g.cause = cause // before the cancel: whoever it wakes sees why
	g.cancel(cause)
	hooks := g.hooks
	g.hooking.Add(1) // release waits for the hooks
	defer g.hooking.Done()
	g.mu.Unlock()
	if errors.Is(cause, ErrUnverified) {
		slog.Warn("stream cut: access could not be checked", "err", last)
	}
	for _, f := range hooks {
		_ = caught(func() error { f(cause); return nil }) // a panic does not stop the rest
	}
}

func (g *Guard) release() {
	g.mu.Lock()
	g.released = true
	g.mu.Unlock()
	close(g.quit)
	<-g.exited
	g.hooking.Wait()
	g.cancel(context.Canceled)
	done := make(chan struct{})
	go func() { g.cleanups.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(cleanupWait):
	}
}
