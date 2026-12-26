package stream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/labstack/echo/v5"
)

// allow stores a check that always passes, for tests of the helpers alone.
func allow(c *echo.Context) {
	SetRights(c, Rights{Read: func(context.Context) (any, error) { return nil, nil }})
}

// cred is a fake credential: what a read answers, and its change signal.
type cred struct {
	mu      sync.Mutex
	err     error
	hang    chan struct{} // non-nil: a read waits for it, or for its ctx
	deaf    bool          // the hanging read ignores its ctx
	changed chan struct{}
	reads   []time.Time
	stopped int // hanging reads ended by their ctx
}

func newCred() *cred { return &cred{changed: make(chan struct{})} }

func (f *cred) set(err error, hang chan struct{}) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err, f.hang = err, hang
}

func (f *cred) signal() {
	f.mu.Lock()
	defer f.mu.Unlock()
	close(f.changed)
	f.changed = make(chan struct{})
}

func (f *cred) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.reads)
}

func (f *cred) ended() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stopped
}

func (f *cred) rights(key string) Rights {
	return Rights{
		Key: key,
		Changes: func() (func() <-chan struct{}, func()) {
			return func() <-chan struct{} {
				f.mu.Lock()
				defer f.mu.Unlock()
				return f.changed
			}, func() {}
		},
		Read: func(ctx context.Context) (any, error) {
			f.mu.Lock()
			f.reads = append(f.reads, time.Now())
			err, hang, deaf := f.err, f.hang, f.deaf
			f.mu.Unlock()
			if hang != nil {
				end := ctx.Done()
				if deaf {
					end = nil
				}
				select {
				case <-hang:
				case <-end:
					f.mu.Lock()
					f.stopped++
					f.mu.Unlock()
					return nil, ctx.Err()
				}
			}
			return nil, err
		},
	}
}

func open(t *testing.T, r Rights) *Guard {
	t.Helper()
	g, err := watch(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(g.release)
	return g
}

// cutAt waits for the cut and says how long after from it came.
func cutAt(t *testing.T, g *Guard, from time.Time, cause error) time.Duration {
	t.Helper()
	select {
	case <-g.Context().Done():
	case <-time.After(time.Minute):
		t.Fatal("the stream was never cut")
	}
	if got := context.Cause(g.Context()); !errors.Is(got, cause) {
		t.Fatalf("cause = %v, want %v", got, cause)
	}
	return time.Since(from)
}

func TestGuardRefusalRevokes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newCred()
		g := open(t, f.rights("a"))
		start := time.Now()
		f.set(fmt.Errorf("%w: gone", ErrRevoked), nil)
		if d := cutAt(t, g, start, ErrRevoked); d != CheckEvery {
			t.Errorf("cut after %s, want the next tick", d)
		}
	})
}

// Failed checks cut exactly maxAge after the start of the last good one; so
// does a check that never returns.
func TestGuardFailedChecksCutAtMaxAge(t *testing.T) {
	for _, name := range []string{"errors", "hangs", "hangs deaf to ctx"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newCred()
				release := make(chan struct{})
				defer close(release)
				g := open(t, f.rights("a"))
				good := time.Now()
				switch name {
				case "errors":
					f.set(errors.New("database is busy"), nil)
				default:
					f.deaf = name == "hangs deaf to ctx"
					f.set(nil, release)
				}
				if d := cutAt(t, g, good, ErrUnverified); d != maxAge {
					t.Errorf("cut after %s, want %s", d, maxAge)
				}
			})
		})
	}
}

// A signal drops the running check and starts a fresh one; with no good
// answer 5 s after the signal the stream is cut. A second signal does not
// move that.
func TestGuardSignalDuringCheck(t *testing.T) {
	for _, second := range []bool{false, true} {
		t.Run(fmt.Sprint("second signal ", second), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newCred()
				release := make(chan struct{})
				defer close(release)
				g := open(t, f.rights("a"))
				f.set(nil, release)
				time.Sleep(CheckEvery + 2*time.Second) // a tick's check is running
				n := f.count()
				at := time.Now()
				f.signal()
				synctest.Wait()
				if f.count() != n+1 || f.ended() != 1 {
					t.Fatalf("reads %d (was %d), cancelled %d: want the old one cancelled and a new one", f.count(), n, f.ended())
				}
				if second {
					time.Sleep(4 * time.Second)
					f.signal()
				}
				if d := cutAt(t, g, at, ErrUnverified); d != signalWithin {
					t.Errorf("cut %s after the signal, want %s", d, signalWithin)
				}
			})
		})
	}
}

func TestGuardCheckRevokeSignal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newCred()
		g := open(t, f.rights("a"))
		time.Sleep(500 * time.Millisecond)
		at := time.Now()
		f.set(ErrRevoked, nil)
		f.signal()
		if d := cutAt(t, g, at, ErrRevoked); d != 0 {
			t.Errorf("cut %s after the signal, want at once", d)
		}
	})
}

// A signal sent before the change is committed is not enough: the next tick
// still closes the stream.
func TestGuardEarlySignalStillCaughtByTick(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newCred()
		g := open(t, f.rights("a"))
		f.signal()
		synctest.Wait()
		if !g.Live() {
			t.Fatal("cut before the change")
		}
		start := time.Now()
		f.set(ErrRevoked, nil)
		if d := cutAt(t, g, start, ErrRevoked); d > CheckEvery {
			t.Errorf("cut after %s", d)
		}
	})
}

// Every tick reads fresh, and two streams of one credential checking at the
// same moment make one read.
func TestGuardReadsFreshAndShared(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newCred()
		hold := make(chan struct{})
		open(t, f.rights("a"))
		open(t, f.rights("a"))
		opened := f.count()
		f.set(nil, hold)
		time.Sleep(CheckEvery) // both tick
		synctest.Wait()
		if got := f.count() - opened; got != 1 {
			t.Errorf("reads at one tick = %d, want 1", got)
		}
		f.set(nil, nil)
		close(hold)
		synctest.Wait()
		time.Sleep(CheckEvery)
		synctest.Wait()
		if got := f.count() - opened; got < 2 {
			t.Errorf("reads after two ticks = %d: an answer was kept", got)
		}
	})
}

// A revoke between the middleware's load and the watcher's start, or during
// the first check: no guard, so nothing opens.
func TestGuardRefusesAtStart(t *testing.T) {
	f := newCred()
	f.set(ErrRevoked, nil)
	if g, err := watch(context.Background(), f.rights("a")); g != nil || !errors.Is(err, ErrRevoked) {
		t.Fatalf("watch = %v, %v; want refused", g, err)
	}

	f = newCred()
	r := f.rights("b")
	read := r.Read
	n := 0
	r.Read = func(ctx context.Context) (any, error) {
		if n++; n == 1 { // revoked and signalled while the first read runs
			f.set(ErrRevoked, nil)
			f.signal()
			return nil, nil
		}
		return read(ctx)
	}
	if g, err := watch(context.Background(), r); g != nil || !errors.Is(err, ErrRevoked) {
		t.Fatalf("watch = %v, %v; want refused by the second read", g, err)
	}
}

// A helper on a request nobody stored a check in refuses to start.
func TestGuardHelpersRefuseWithoutACheck(t *testing.T) {
	helpers := map[string]func(c *echo.Context) error{
		"watch": func(c *echo.Context) error {
			return Watch(c, func(context.Context) ([]Msg, error) { t.Error("polled"); return nil, ErrEnd })
		},
		"poll": func(c *echo.Context) error {
			return Poll(c, func(context.Context, int64) (any, int64, bool, error) { t.Error("polled"); return nil, 0, true, nil })
		},
		"lines": func(c *echo.Context) error { return Lines(c, make(chan string), func() {}) },
		"pipe":  func(c *echo.Context) error { return Pipe(c, "x", nil) },
		"socket": func(c *echo.Context) error {
			_, _, _, err := Socket(c)
			return err
		},
		"open": func(c *echo.Context) error {
			_, _, err := Open(c)
			return err
		},
	}
	for name, h := range helpers {
		rec := httptest.NewRecorder()
		c := echo.New().NewContext(httptest.NewRequest("GET", "/", nil), rec)
		if err := h(c); err == nil {
			t.Errorf("%s started without a check", name)
		}
	}
}

// Stacked gates both hold: the second never replaces the first.
func TestGuardRightsStack(t *testing.T) {
	c := echo.New().NewContext(httptest.NewRequest("GET", "/", nil), httptest.NewRecorder())
	no := func(context.Context, any) error { return ErrRevoked }
	yes := func(context.Context, any) error { return nil }
	r := newCred().rights("a")
	r.May = []func(context.Context, any) error{no}
	SetRights(c, r)
	r.May = []func(context.Context, any) error{yes}
	SetRights(c, r)
	Also(c, yes)
	if _, _, err := Open(c); err == nil {
		t.Fatal("the first gate was lost")
	}
}

// A write stuck on a client that reads nothing is freed by the cut.
func TestGuardFreesBlockedWrites(t *testing.T) {
	big := strings.Repeat("x", 32<<20)
	streams := map[string]func(c *echo.Context) error{
		"watch": func(c *echo.Context) error {
			return Watch(c, func(context.Context) ([]Msg, error) { return []Msg{{"x", HTML(big)}}, nil })
		},
		"poll": func(c *echo.Context) error {
			return Poll(c, func(context.Context, int64) (any, int64, bool, error) { return HTML(big), 1, false, nil })
		},
		"lines": func(c *echo.Context) error {
			ch := make(chan HTML, 1)
			ch <- HTML(big)
			return Lines(c, ch, func() {})
		},
		"pipe": func(c *echo.Context) error {
			return Pipe(c, "application/octet-stream", io.NopCloser(strings.NewReader(big)))
		},
	}
	for name, h := range streams {
		t.Run(name, func(t *testing.T) {
			f := newCred()
			done := make(chan struct{})
			e := echo.New()
			e.GET("/", func(c *echo.Context) error {
				defer close(done)
				SetRights(c, f.rights(""))
				return h(c)
			})
			srv := httptest.NewServer(e)
			defer func() { srv.CloseClientConnections(); srv.Close() }()
			res, err := http.Get(srv.URL)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = res.Body.Close() }()
			select {
			case <-done:
				t.Fatal("the write never blocked")
			case <-time.After(300 * time.Millisecond):
			}
			f.set(ErrRevoked, nil)
			f.signal()
			select {
			case <-done:
			case <-time.After(20 * time.Second): // encoding 32 MiB is slow under -race
				t.Fatal("still stuck in the write after the cut")
			}
		})
	}
}

// Recheck answers from a read that began after the call, not from the one
// already running.
func TestGuardRecheckWaitsForAFreshRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newCred()
		release := make(chan struct{})
		defer close(release)
		c := echo.New().NewContext(httptest.NewRequest("GET", "/", nil), httptest.NewRecorder())
		SetRights(c, f.rights("a"))
		g, done, err := Open(c)
		if err != nil {
			t.Fatal(err)
		}
		defer done()
		if err := Recheck(c); err != nil {
			t.Fatalf("recheck of a good credential: %v", err)
		}
		f.set(nil, release)
		time.Sleep(CheckEvery) // a tick's check is running
		synctest.Wait()
		f.set(ErrRevoked, nil)
		if err := Recheck(c); err == nil || g.Live() {
			t.Fatalf("recheck = %v, live %v; want refused", err, g.Live())
		}
	})
}

// The guard's own Recheck needs no request: it answers after the request's
// context ended, and a released guard never says yes.
func TestGuardRecheckWithoutTheRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newCred()
		rctx, end := context.WithCancel(context.Background())
		c := echo.New().NewContext(httptest.NewRequest("GET", "/", nil).WithContext(rctx), httptest.NewRecorder())
		SetRights(c, f.rights("a"))
		g, done, err := Open(c)
		if err != nil {
			t.Fatal(err)
		}
		end()
		if err := g.Recheck(); err != nil {
			t.Fatalf("good credential, request over: %v", err)
		}
		f.set(ErrRevoked, nil)
		if err := g.Recheck(); !errors.Is(err, ErrRevoked) || g.Live() {
			t.Fatalf("recheck = %v, live %v; want ErrRevoked and cut", err, g.Live())
		}
		done()

		g, err = watch(context.Background(), newCred().rights("b"))
		if err != nil {
			t.Fatal(err)
		}
		g.release()
		if err := g.Recheck(); err == nil {
			t.Fatal("a released guard said yes")
		}
	})
}

// A panicking check is a failed check: retried, then the stream is cut.
func TestGuardPanickingCheckCuts(t *testing.T) {
	for name, set := range map[string]func(r *Rights, on *atomic.Bool){
		"read": func(r *Rights, on *atomic.Bool) {
			read := r.Read
			r.Read = func(ctx context.Context) (any, error) {
				if on.Load() {
					panic("nil leaf")
				}
				return read(ctx)
			}
		},
		"may": func(r *Rights, on *atomic.Bool) {
			r.May = append(r.May, func(context.Context, any) error {
				if on.Load() {
					panic("nil leaf")
				}
				return nil
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var on atomic.Bool
				r := newCred().rights("panic-" + name)
				set(&r, &on)
				g := open(t, r)
				start := time.Now()
				on.Store(true)
				if d := cutAt(t, g, start, ErrUnverified); d != maxAge {
					t.Errorf("cut after %s, want %s", d, maxAge)
				}
			})
		})
	}
}

func TestGuardReleaseTwice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := echo.New().NewContext(httptest.NewRequest("GET", "/", nil), httptest.NewRecorder())
		allow(c)
		_, release, err := Open(c)
		if err != nil {
			t.Fatal(err)
		}
		release()
		release()
	})
}

// A hook, before the cut or added after it, may ask the guard about itself.
// Not under synctest: a stuck mutex is not a durable block there.
func TestGuardHookMayAskTheGuard(t *testing.T) {
	f := newCred()
	g, err := watch(context.Background(), f.rights("hook"))
	if err != nil {
		t.Fatal(err)
	}
	var ran atomic.Int32
	hook := func(error) {
		if !g.Live() && g.Cause() != nil && g.Refused() != nil {
			ran.Add(1)
		}
	}
	g.OnCut(hook)
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.set(ErrRevoked, nil)
		_ = g.Recheck()
		g.OnCut(hook)
		g.release()
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a hook deadlocked the guard")
	}
	if n := ran.Load(); n != 2 {
		t.Errorf("%d hooks ran, want 2", n)
	}
}

func TestGuardWarnsOnceWhenUnverified(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var log strings.Builder
		was := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
		defer slog.SetDefault(was)
		f := newCred()
		g := open(t, f.rights("warn"))
		start := time.Now()
		f.set(errors.New("disk is gone"), nil)
		cutAt(t, g, start, ErrUnverified)
		synctest.Wait()
		if n := strings.Count(log.String(), "level=WARN"); n != 1 || !strings.Contains(log.String(), "disk is gone") {
			t.Errorf("want one warning with the last error, got:\n%s", log.String())
		}
	})
}

// release returns only after the hooks of a cut made outside the watcher.
func TestGuardReleaseWaitsForHooks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newCred()
		g, err := watch(context.Background(), f.rights("waits"))
		if err != nil {
			t.Fatal(err)
		}
		var done atomic.Bool
		g.OnCut(func(error) {
			time.Sleep(time.Second)
			done.Store(true)
		})
		f.set(ErrRevoked, nil)
		go func() { _ = g.Recheck() }()
		synctest.Wait() // the hook is running
		g.release()
		if !done.Load() {
			t.Error("released while a hook ran")
		}
	})
}

// A panicking hook cuts nothing more: the stream still ends and the hooks
// after it still run.
func TestGuardPanickingHookKeepsTheRest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newCred()
		g := open(t, f.rights("hook-panic"))
		var second atomic.Bool
		g.OnCut(func(error) { panic("nil leaf") })
		g.OnCut(func(error) { second.Store(true) })
		start := time.Now()
		f.set(fmt.Errorf("%w: gone", ErrRevoked), nil)
		cutAt(t, g, start, ErrRevoked)
		synctest.Wait()
		if !second.Load() {
			t.Error("the hook after a panicking one never ran")
		}
	})
}
