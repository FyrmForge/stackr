package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/dockerfake"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// shellFake is w1's daemon with the calls a test wants to steer.
type shellFake struct {
	*dockerfake.Fake
	list   func(context.Context) error
	run    func(context.Context) error
	remove func() error
	pull   func()
	exec   func(context.Context) error
	tty    func(context.Context) (io.ReadWriteCloser, func(uint, uint) error, func() (int, error), error)
}

func (f *shellFake) List(ctx context.Context, labels map[string]string) ([]docker.Container, error) {
	if f.list != nil {
		if err := f.list(ctx); err != nil {
			return nil, err
		}
	}
	return f.Fake.List(ctx, labels)
}

func (f *shellFake) Run(ctx context.Context, s docker.ContainerSpec) (string, error) {
	if f.run != nil {
		if err := f.run(ctx); err != nil {
			return "", err
		}
	}
	return f.Fake.Run(ctx, s)
}

func (f *shellFake) StopRemove(ctx context.Context, id string) error {
	if f.remove != nil {
		if err := f.remove(); err != nil {
			_ = f.Fake.StopRemove(ctx, id) // the call still shows in Calls
			return err
		}
	}
	return f.Fake.StopRemove(ctx, id)
}

func (f *shellFake) Pull(ctx context.Context, ref, auth string, out io.Writer) error {
	if f.pull != nil {
		f.pull()
	}
	return f.Fake.Pull(ctx, ref, auth, out)
}

func (f *shellFake) Exec(ctx context.Context, id string, cmd []string) (string, error) {
	if f.exec != nil {
		if err := f.exec(ctx); err != nil {
			return "", err
		}
	}
	return f.Fake.Exec(ctx, id, cmd)
}

func (f *shellFake) ExecTTY(ctx context.Context, id string, cmd []string) (io.ReadWriteCloser, func(uint, uint) error, func() (int, error), error) {
	if f.tty != nil {
		return f.tty(ctx)
	}
	return f.Fake.ExecTTY(ctx, id, cmd)
}

func steer(w *world) *shellFake {
	f := &shellFake{Fake: w.fake}
	w.orch.docker.(*DockerRouter).Set("w1", f)
	return f
}

// open runs NodeShell on w1 under ctx, with a ticket taken before it.
func openCtx(t *testing.T, w *world, by *Principal, ctx context.Context, recheck func() error) (*NodeShellSession, error) {
	t.Helper()
	tk, err := w.orch.NodeShellTicket(context.Background(), by, "sess-1", "w1", adminPW, pwMeta)
	must(t, err)
	if recheck == nil {
		recheck = func() error { return nil }
	}
	return w.orch.NodeShell(ctx, by, "sess-1", "w1", tk, pwMeta, io.Discard, recheck)
}

func rows(t *testing.T, w *world) (refused, open, closed int) {
	t.Helper()
	return shellRefusedRows(t, w), len(events(t, w, securitylog.NodeShellOpen)), len(events(t, w, securitylog.NodeShellClose))
}

// The pull can take minutes: the switch and the 24 hour hold are read again
// right before the shell starts.
func TestNodeShellChecksAgainAfterRecheck(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, reason string
		change       func(w *world, by *Principal) error
	}{
		{"switched off", ShellOff, func(w *world, _ *Principal) error {
			return w.orch.settings.Set(context.Background(), "node_shell", "false")
		}},
		{"password set", ShellCoolingOff, func(w *world, by *Principal) error {
			return w.orch.SetPassword(context.Background(), by.User.ID, adminPW)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			w, by := shellDockerWorld(t)
			sess, err := openCtx(t, w, by, context.Background(), func() error { return c.change(w, by) })
			if sess != nil || !refusedAs(err, c.reason) {
				t.Fatalf("sess = %v, err = %v; want reason %q", sess, err, c.reason)
			}
			var sr ShellRefusal
			if errors.As(err, &sr) {
				if _, nested := sr.Err.(ShellRefusal); nested {
					t.Errorf("the refusal wraps another refusal: %v", sr.Err)
				}
			}
			if n := callCount(w, "ExecTTY", ""); n != 0 {
				t.Errorf("ExecTTY calls = %d, want 0", n)
			}
			if n := callCount(w, "StopRemove", "stackr-shell-"); n != 1 {
				t.Errorf("removals = %d, want 1", n)
			}
			if refused, open, closed := rows(t, w); refused != 0 || open != 1 || closed != 1 || closeRows(t, w, c.reason) != 1 {
				t.Errorf("rows = %d refused, %d open, %d close; want open and close with %q", refused, open, closed, c.reason)
			}
		})
	}
}

// lateConn says when it was closed.
type lateConn struct {
	net.Conn
	closed chan struct{}
}

func (c lateConn) Close() error { close(c.closed); return c.Conn.Close() }

// A Docker line that accepts and then says nothing does not hold the open.
func TestNodeShellSilentDocker(t *testing.T) {
	t.Parallel()
	hang := func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }
	pace := shellPace{beat: time.Hour, check: time.Hour, max: time.Hour, grace: time.Hour,
		sweep: 500 * time.Millisecond, start: 500 * time.Millisecond, attach: 500 * time.Millisecond}
	// inTime is within for an open
	inTime := func(t *testing.T, open func() (*NodeShellSession, error)) (*NodeShellSession, error) {
		t.Helper()
		type res struct {
			s   *NodeShellSession
			err error
		}
		got := make(chan res, 1)
		go func() { s, err := open(); got <- res{s, err} }()
		select {
		case r := <-got:
			return r.s, r.err
		case <-time.After(5 * time.Second):
			t.Fatal("NodeShell never returned")
			return nil, nil
		}
	}
	setup := func(t *testing.T) (*world, *Principal, *shellFake) {
		w, by := shellDockerWorld(t, withShellPace(pace))
		return w, by, steer(w)
	}

	t.Run("attach waits for ctx", func(t *testing.T) {
		t.Parallel()
		w, by, _ := setup(t)
		w.fake.TTYHang = true
		_, err := inTime(t, func() (*NodeShellSession, error) { return openCtx(t, w, by, context.Background(), nil) })
		if !refusedAs(err, ShellStartFailed) {
			t.Fatalf("err = %v, want %q", err, ShellStartFailed)
		}
		if r, o, c := rows(t, w); r != 0 || o != 1 || c != 1 || callCount(w, "StopRemove", "stackr-shell-") != 1 {
			t.Errorf("rows = %d refused, %d open, %d close", r, o, c)
		}
	})

	t.Run("attach ignores ctx and answers late", func(t *testing.T) {
		t.Parallel()
		w, by, f := setup(t)
		release := make(chan struct{})
		client, server := net.Pipe()
		t.Cleanup(func() { _ = server.Close() })
		late := lateConn{client, make(chan struct{})}
		f.tty = func(context.Context) (io.ReadWriteCloser, func(uint, uint) error, func() (int, error), error) {
			<-release
			return late, nil, nil, nil
		}
		_, err := inTime(t, func() (*NodeShellSession, error) { return openCtx(t, w, by, context.Background(), nil) })
		close(release)
		if !refusedAs(err, ShellStartFailed) {
			t.Fatalf("err = %v, want %q", err, ShellStartFailed)
		}
		select {
		case <-late.closed:
		case <-time.After(5 * time.Second):
			t.Error("the late conn was not closed")
		}
		if r, o, c := rows(t, w); r != 0 || o != 1 || c != 1 || callCount(w, "StopRemove", "stackr-shell-") != 1 {
			t.Errorf("rows = %d refused, %d open, %d close", r, o, c)
		}
	})

	t.Run("client leaves during the attach", func(t *testing.T) {
		t.Parallel()
		w, by, f := setup(t)
		ctx, cancel := context.WithCancel(context.Background())
		f.tty = func(c context.Context) (io.ReadWriteCloser, func(uint, uint) error, func() (int, error), error) {
			cancel()
			return nil, nil, nil, hang(c)
		}
		_, err := inTime(t, func() (*NodeShellSession, error) { return openCtx(t, w, by, ctx, nil) })
		if err == nil {
			t.Fatal("a session for a client that left")
		}
		if r, o, _ := rows(t, w); r != 0 || o != 1 || closeRows(t, w, ShellClientLeft) != 1 {
			t.Errorf("refused = %d, open = %d; want the close row to say client left", r, o)
		}
	})

	t.Run("start says nothing", func(t *testing.T) {
		t.Parallel()
		w, by, f := setup(t)
		f.run = hang
		_, err := inTime(t, func() (*NodeShellSession, error) { return openCtx(t, w, by, context.Background(), nil) })
		if !refusedAs(err, ShellStartFailed) {
			t.Fatalf("err = %v, want %q", err, ShellStartFailed)
		}
	})

	t.Run("sweep says nothing", func(t *testing.T) {
		t.Parallel()
		w, by, f := setup(t)
		f.list = hang
		sess, err := inTime(t, func() (*NodeShellSession, error) { return openCtx(t, w, by, context.Background(), nil) })
		must(t, err)
		sess.Finish("test")
	})
}

// A backup holds the main connection for its whole run: the heartbeat and the
// switch check must go on.
func TestNodeShellWatchesWhileTheDatabaseIsHeld(t *testing.T) {
	t.Parallel()
	w, by := shellDockerWorld(t, withShellPace(shellPace{beat: 100 * time.Millisecond, check: 5 * time.Millisecond, max: time.Hour, grace: time.Hour}))
	sess, err := openShell(t, w, by, "w1", nil, nil)
	must(t, err)
	held, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- w.orch.store.Tx(context.Background(), func(store.Tx) error { close(held); <-release; return nil })
	}()
	<-held
	// long enough for the check tick to have run many times
	time.Sleep(50 * time.Millisecond)
	before := callCount(w, "Exec", "stackr-shell-")
	deadline := time.Now().Add(2 * time.Second)
	for callCount(w, "Exec", "stackr-shell-") < before+5 {
		if time.Now().After(deadline) {
			t.Errorf("heartbeats stopped while the database was held")
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case r := <-sess.Closed:
		t.Errorf("closed = %q", r)
	default:
	}
	close(release)
	must(t, <-done)
	sess.Finish("test")
}

// within fails the test, rather than hanging it, when f does not return.
func within(t *testing.T, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal(what + " never returned")
	}
}

// holdMain keeps the main database connection, as a panel backup does.
func holdMain(t *testing.T, w *world) (release func()) {
	t.Helper()
	held, let := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- w.orch.store.Tx(context.Background(), func(store.Tx) error { close(held); <-let; return nil })
	}()
	<-held
	release = sync.OnceFunc(func() { close(let); must(t, <-done) })
	t.Cleanup(release)
	return release
}

// A close row that cannot be written does not hold Finish, and boot writes it.
func TestNodeShellFinishDoesNotWaitForTheDatabase(t *testing.T) {
	t.Parallel()
	w, by := shellDockerWorld(t, withShellPace(shellPace{db: 2 * time.Second}))
	sess, err := openShell(t, w, by, "w1", nil, nil)
	must(t, err)
	release := holdMain(t, w)
	began := time.Now()
	sess.Finish("test")
	// it returns before the database gives up on both tries (4s)
	if el := time.Since(began); el > 3500*time.Millisecond {
		t.Errorf("Finish took %v with the database held", el)
	}
	time.Sleep(time.Until(began.Add(5 * time.Second))) // both tries are over
	release()
	if n := len(events(t, w, securitylog.NodeShellClose)); n != 0 {
		t.Fatalf("close rows = %d, want the write to have timed out", n)
	}
	must(t, w.orch.reconcileShells(context.Background()))
	if n := len(events(t, w, securitylog.NodeShellClose)); n != 1 {
		t.Errorf("close rows after boot = %d, want 1", n)
	}
}

// A backup that lets go between the two tries costs nothing: the row has the
// real reason, and boot adds none.
func TestNodeShellCloseRowIsTriedTwice(t *testing.T) {
	t.Parallel()
	w, by := shellDockerWorld(t, withShellPace(shellPace{db: 2 * time.Second}))
	sess, err := openShell(t, w, by, "w1", nil, nil)
	must(t, err)
	release := holdMain(t, w)
	time.AfterFunc(3*time.Second, release)
	sess.Finish("revoked")
	time.Sleep(2 * time.Second) // Finish is back at 2s, the second try ends by 4s
	release()
	must(t, w.orch.reconcileShells(context.Background()))
	if n := len(events(t, w, securitylog.NodeShellClose)); n != 1 || closeRows(t, w, "revoked") != 1 {
		t.Errorf("close rows = %d, want one with the real reason", n)
	}
}

// The password row has the same bound.
func TestPasswordRowDoesNotWaitForTheDatabase(t *testing.T) {
	t.Parallel()
	w, by := shellWorld(t, withShellPace(shellPace{db: 100 * time.Millisecond}))
	holdMain(t, w)
	within(t, "logPassword", func() { w.orch.logPassword(context.Background(), by.User.ID, "test", pwMeta) })
}

// A settings read that hangs is a failed read: two of them end the shell.
func TestNodeShellStuckSettingsRead(t *testing.T) {
	t.Parallel()
	w, by := shellDockerWorld(t, withShellPace(shellPace{beat: time.Hour, check: 5 * time.Millisecond, max: time.Hour, grace: time.Hour, db: 500 * time.Millisecond}))
	tx, err := w.orch.readDB.Beginx() // the one read connection
	must(t, err)
	release := sync.OnceFunc(func() { _ = tx.Rollback() })
	t.Cleanup(release)
	sess, err := openShell(t, w, by, "w1", nil, nil)
	must(t, err)
	defer sess.Finish("test")
	select {
	case r := <-sess.Closed:
		if r != ShellUnreadable {
			t.Errorf("closed = %q, want %q", r, ShellUnreadable)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the shell stayed open on a stuck read")
	}
	release()
}

// The sweep bounds itself, whoever calls it.
func TestNodeShellSweepBoundsItself(t *testing.T) {
	t.Parallel()
	w, _ := shellDockerWorld(t, withShellPace(shellPace{sweep: 50 * time.Millisecond}))
	steer(w).list = func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }
	within(t, "sweepShells", func() { w.orch.sweepShells(context.Background(), "w1") })
}

// Three heartbeats in a row that fail end the shell: the
// line to the node is dead. A good one starts the count again.
func TestNodeShellDeadLine(t *testing.T) {
	t.Parallel()
	bad := errors.New("no route")
	for _, c := range []struct {
		name string
		beat time.Duration
		exec func(ctx context.Context, n int32) error
		ends bool
	}{
		{"every touch fails", 20 * time.Millisecond, func(context.Context, int32) error { return bad }, true},
		// slow enough that a stalled test does not count a running touch
		{"every third touch works", 200 * time.Millisecond, func(_ context.Context, n int32) error {
			if n%3 == 0 {
				return nil
			}
			return bad
		}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			w, by := shellDockerWorld(t, withShellPace(shellPace{beat: c.beat, check: time.Hour, max: time.Hour, grace: time.Hour}))
			var n atomic.Int32
			enough := make(chan struct{})
			steer(w).exec = func(ctx context.Context) error {
				i := n.Add(1)
				if i == 8 {
					close(enough)
				}
				return c.exec(ctx, i)
			}
			sess, err := openShell(t, w, by, "w1", nil, nil)
			must(t, err)
			defer sess.Finish("test")
			if !c.ends {
				select {
				case r := <-sess.Closed:
					t.Errorf("closed = %q after %d touches", r, n.Load())
				case <-enough:
				case <-time.After(10 * time.Second):
					t.Fatalf("touches = %d, want 8", n.Load())
				}
				return
			}
			select {
			case r := <-sess.Closed:
				if r != "node unreachable" {
					t.Errorf("closed = %q, want node unreachable", r)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the shell stayed open on a dead line")
			}
		})
	}
}

// A touch is a miss once its deadline passes, whether or not Docker ever
// returns, and a success that comes after it does not count.
func TestNodeShellLateTouchIsAMiss(t *testing.T) {
	t.Parallel()
	for name, after := range map[string]time.Duration{"never returns": 0, "succeeds late": 15 * time.Second} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{})
				var n atomic.Int32
				f := &shellFake{Fake: dockerfake.New()}
				f.exec = func(context.Context) error { // ignores ctx
					n.Add(1)
					if after == 0 {
						<-release
					}
					time.Sleep(after)
					return nil
				}
				s := &shellRun{o: &Orchestrator{docker: f}, nodeID: "w1", name: "stackr-shell-l1",
					closed: make(chan string, 1), done: make(chan struct{})}
				p := shellPace{beat: 30 * time.Second, exec: 10 * time.Second, check: 24 * time.Hour, max: time.Hour, grace: 24 * time.Hour}
				began := time.Now()
				go s.watch(context.Background(), p)
				r := <-s.closed
				if got := time.Since(began); r != ShellUnreachable || got != 3*p.beat+p.exec || n.Load() != 3 {
					t.Errorf("closed = %q after %v and %d touches; want the third miss", r, got, n.Load())
				}
				close(s.done)
				close(release)
				time.Sleep(time.Minute) // the late ones return
			})
		})
	}
}

// panicConn is a socket whose hang up says it ran, then blows up.
type panicConn struct {
	net.Conn
	hung chan struct{}
}

func (c panicConn) Close() error { close(c.hung); panic("boom") }

// A panic in one of a shell's goroutines ends that shell with its close row,
// never the panel.
func TestNodeShellPanicEndsTheShellOnly(t *testing.T) {
	t.Parallel()
	boom := func(context.Context) error { panic("boom") }
	tty := func(conn io.ReadWriteCloser, exit func() (int, error)) func(context.Context) (io.ReadWriteCloser, func(uint, uint) error, func() (int, error), error) {
		return func(context.Context) (io.ReadWriteCloser, func(uint, uint) error, func() (int, error), error) {
			return conn, nil, exit, nil
		}
	}
	quiet := shellPace{beat: time.Hour, check: time.Hour, max: time.Hour, grace: time.Hour, retry: 20 * time.Millisecond}
	open := func(t *testing.T, p shellPace) (*world, *Principal, *shellFake) {
		w, by := shellDockerWorld(t, withShellPace(p))
		return w, by, steer(w)
	}

	t.Run("attach", func(t *testing.T) {
		t.Parallel()
		w, by, f := open(t, quiet)
		f.tty = func(context.Context) (io.ReadWriteCloser, func(uint, uint) error, func() (int, error), error) {
			panic("boom")
		}
		if _, err := openShell(t, w, by, "w1", nil, nil); !refusedAs(err, ShellStartFailed) {
			t.Fatalf("err = %v, want %q", err, ShellStartFailed)
		}
		if n := closeRows(t, w, ShellStartFailed); n != 1 {
			t.Errorf("close rows = %d, want 1", n)
		}
	})

	t.Run("heartbeat", func(t *testing.T) {
		t.Parallel()
		p := quiet
		p.beat = 200 * time.Millisecond // a starved touch must not count as three misses
		w, by, f := open(t, p)
		f.exec = boom
		sess, err := openShell(t, w, by, "w1", nil, nil)
		must(t, err)
		select {
		case r := <-sess.Closed:
			if r != "panel error" {
				t.Errorf("closed = %q, want panel error", r)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the shell stayed open")
		}
		sess.Finish("late") // waits for the one in flight
		if n := closeRows(t, w, "panel error"); n != 1 {
			t.Errorf("close rows = %d, want 1", n)
		}
	})

	t.Run("exit read and hang up", func(t *testing.T) {
		t.Parallel()
		w, by, f := open(t, quiet)
		client, server := net.Pipe()
		t.Cleanup(func() { _ = client.Close(); _ = server.Close() })
		hung := make(chan struct{})
		f.tty = tty(panicConn{client, hung}, func() (int, error) { panic("boom") })
		sess, err := openShell(t, w, by, "w1", nil, nil)
		must(t, err)
		within(t, "Finish", func() { sess.Finish(ShellExited) })
		if n := closeRows(t, w, "exit unknown"); n != 1 {
			t.Errorf("close rows = %d, want 1", n)
		}
		within(t, "the hang up", func() { <-hung }) // it runs on its own
	})

	t.Run("removal", func(t *testing.T) {
		t.Parallel()
		w, by, f := open(t, quiet)
		sess, err := openShell(t, w, by, "w1", nil, nil)
		must(t, err)
		var done atomic.Bool
		f.remove = func() error {
			if !done.Swap(true) {
				panic("boom")
			}
			return nil
		}
		sess.Finish("test")
		if n := closeRows(t, w, "helper not removed"); n != 1 {
			t.Errorf("close rows = %d, want 1", n)
		}
		waitCalls(t, w, "StopRemove", 1) // the retry
	})

	t.Run("watch", func(t *testing.T) {
		t.Parallel()
		w, by, _ := open(t, quiet)
		client, server := net.Pipe()
		t.Cleanup(func() { _ = server.Close() })
		s := &shellRun{o: w.orch, by: by, meta: pwMeta, nodeID: "w1", nodeName: "w1", id: "w1p", name: "stackr-shell-w1p",
			start: time.Now(), conn: &hangUp{ReadWriteCloser: client}, exit: func() (int, error) { return 0, nil },
			closed: make(chan string, 1), done: make(chan struct{})}
		s.watch(context.Background(), shellPace{}) // a ticker with no interval panics
		if n := closeRows(t, w, "panel error"); n != 1 {
			t.Errorf("close rows = %d, want 1", n)
		}
	})

	t.Run("sweep", func(t *testing.T) {
		t.Parallel()
		w, _, f := open(t, quiet)
		f.list = boom
		w.orch.sweepShells(context.Background(), "w1")
	})
}

// A start cut short because the panel is stopping is not the client leaving.
func TestNodeShellPanelStopDuringTheOpen(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"pull", "start"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			w, by := shellDockerWorld(t, installPanel())
			ctx, cancel := context.WithCancel(context.Background())
			stop := func() {
				w.orch.stopOnce.Do(func() { // Close without losing the database
					close(w.orch.stopNodes)
					if w.orch.stopMesh != nil {
						w.orch.stopMesh()
					}
				})
				cancel()
			}
			f := steer(w)
			if step == "pull" {
				w.fake.PullFor = time.Minute
				f.pull = stop
			} else {
				f.run = func(context.Context) error { stop(); return context.Canceled }
			}
			_, err := openCtx(t, w, by, ctx, nil)
			if !refusedAs(err, ShellPanelRestart) {
				t.Fatalf("err = %v, want %q", err, ShellPanelRestart)
			}
		})
	}
}

// The terminal socket stops before the panel closes: its cause alone says so.
func TestNodeShellSocketStopDuringTheOpen(t *testing.T) {
	t.Parallel()
	w, by := shellDockerWorld(t, installPanel())
	w.fake.PullFor = time.Minute
	ctx, cancel := context.WithCancelCause(context.Background())
	steer(w).pull = func() { cancel(fmt.Errorf("panel restart: %w", context.Canceled)) } // stream.ErrStopped
	_, err := openCtx(t, w, by, ctx, nil)
	if !refusedAs(err, ShellPanelRestart) {
		t.Fatalf("err = %v, want %q", err, ShellPanelRestart)
	}
	if es := events(t, w, securitylog.NodeShellRefused); len(es) != 1 || es[0].Detail != "panel restart, w1" {
		t.Errorf("refused rows = %+v", es)
	}
}

// Close waits for a Finish in flight, so its row is written before the
// database goes.
func TestNodeShellCloseWaitsForFinish(t *testing.T) {
	t.Parallel()
	w, by := shellDockerWorld(t)
	f := steer(w)
	entered := make(chan struct{})
	var once sync.Once
	f.remove = func() error {
		once.Do(func() { close(entered) })
		time.Sleep(time.Second)
		return nil
	}
	sess, err := openShell(t, w, by, "w1", nil, nil)
	must(t, err)
	finished := make(chan struct{})
	go func() { sess.Finish("revoked"); close(finished) }()
	<-entered
	must(t, w.orch.Close())
	<-finished
	var n int
	must(t, w.st.DB().Get(&n, `SELECT count(*) FROM security_events WHERE action = ?`, securitylog.NodeShellClose))
	if n != 1 {
		t.Errorf("close rows = %d, want 1", n)
	}
}

// Every end after the ticket is the client leaving when it hung up, whichever
// step noticed.
func TestNodeShellHangUpIsClientLeft(t *testing.T) {
	t.Parallel()
	t.Run("in the checks", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		var armed atomic.Bool
		w, by := shellDockerWorld(t, WithSettingsStore(func(s store.SettingStore) store.SettingStore {
			return hookSettings{SettingStore: s, get: func(k string) {
				if k == "node_shell" && armed.Load() {
					cancel()
				}
			}}
		}))
		tk, err := w.orch.NodeShellTicket(context.Background(), by, "sess-1", "w1", adminPW, pwMeta)
		must(t, err)
		armed.Store(true)
		_, err = w.orch.NodeShell(ctx, by, "sess-1", "w1", tk, pwMeta, io.Discard, nil)
		if !refusedAs(err, ShellClientLeft) {
			t.Fatalf("err = %v, want %q", err, ShellClientLeft)
		}
		if r, o, _ := rows(t, w); r != 1 || o != 0 {
			t.Errorf("refused = %d, open = %d; want 1, 0", r, o)
		}
	})
	t.Run("as the helper starts", func(t *testing.T) {
		t.Parallel()
		w, by := shellDockerWorld(t)
		ctx, cancel := context.WithCancel(context.Background())
		steer(w).run = func(context.Context) error { cancel(); return nil }
		_, err := openCtx(t, w, by, ctx, nil)
		if !refusedAs(err, ShellClientLeft) {
			t.Fatalf("err = %v, want %q", err, ShellClientLeft)
		}
		if r, o, _ := rows(t, w); r != 1 || o != 0 {
			t.Errorf("refused = %d, open = %d; want 1, 0", r, o)
		}
	})
	t.Run("recheck fails for it", func(t *testing.T) {
		t.Parallel()
		w, by := shellDockerWorld(t)
		ctx, cancel := context.WithCancel(context.Background())
		_, err := openCtx(t, w, by, ctx, func() error { cancel(); return context.Canceled })
		if err == nil || closeRows(t, w, ShellClientLeft) != 1 {
			t.Errorf("err = %v; want a close row with client left", err)
		}
	})
}

type hookSettings struct {
	store.SettingStore
	get func(key string)
	set func(key string)
}

func (h hookSettings) Get(ctx context.Context, k string) (string, bool, error) {
	if h.get != nil {
		h.get(k)
	}
	return h.SettingStore.Get(ctx, k)
}

func (h hookSettings) Set(ctx context.Context, k, v string) error {
	err := h.SettingStore.Set(ctx, k, v)
	if h.set != nil {
		h.set(k)
	}
	return err
}

// A hang up right after the save does not lose the off row.
func TestNodeShellOffRowSurvivesHangUp(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	var armed atomic.Bool
	w, _ := shellDockerWorld(t, WithSettingsStore(func(s store.SettingStore) store.SettingStore {
		return hookSettings{SettingStore: s, set: func(k string) {
			if k == "node_shell" && armed.Load() {
				cancel()
			}
		}}
	}))
	armed.Store(true)
	_ = w.orch.setNodeShell(ctx, "false")
	if es := events(t, w, securitylog.NodeShellSetting); len(es) != 1 {
		t.Errorf("setting rows = %d, want 1", len(es))
	}
}

// Both rows say where the change came from.
func TestSettingAndAdminRowsCarryTheCaller(t *testing.T) {
	t.Parallel()
	w, by := shellWorld(t)
	ctx := WithPassword(WithMeta(WithActor(context.Background(), by.User.ID, ""), pwMeta), adminPW)
	must(t, w.orch.SetSetting(ctx, "node_shell", "false"))
	must(t, w.orch.SetSetting(ctx, "node_shell", "true"))
	other, err := w.orch.users.Register(ctx, "two@x.test", pwHash(t, adminPW), "Two")
	must(t, err)
	must(t, w.orch.SetAdmin(ctx, other.ID, true))
	got := append(events(t, w, securitylog.NodeShellSetting), events(t, w, securitylog.UserAdmin)...)
	if len(got) != 3 {
		t.Fatalf("rows = %+v, want 3", got)
	}
	for _, e := range got {
		if e.IP != pwMeta.IP || e.UserAgent != pwMeta.UserAgent {
			t.Errorf("%s row has ip %q agent %q", e.Action, e.IP, e.UserAgent)
		}
	}
}

// The close row's duration is the shell's, not the start's or the cleanup's.
func TestNodeShellDurationIsTheShell(t *testing.T) {
	t.Parallel()
	w, by := shellDockerWorld(t)
	f := steer(w)
	slow := func() { time.Sleep(700 * time.Millisecond) }
	f.run = func(context.Context) error { slow(); return nil }
	f.remove = func() error { slow(); return nil }
	sess, err := openShell(t, w, by, "w1", nil, nil)
	must(t, err)
	sess.Finish("test")
	if d := events(t, w, securitylog.NodeShellClose)[0].Detail; !strings.Contains(d, ", 0s, ") {
		t.Errorf("close detail = %q, want 0s", d)
	}
}

// An image that is gone and cannot be pulled again is the image's failure.
func TestNodeShellSecondPullFailsIsImageFailed(t *testing.T) {
	t.Parallel()
	asked := 0
	w, by := shellDockerWorld(t, installPanel(), withSetup(func(o *Orchestrator) {
		o.dh.image = func(context.Context) (string, error) {
			if asked++; asked > 1 {
				return "", errors.New("registry down")
			}
			return "stackr:v1", nil
		}
	}))
	w.fake.Err = map[string]error{"Run": docker.ErrNotFound}
	_, err := openShell(t, w, by, "w1", nil, nil)
	if !refusedAs(err, ShellImageFailed) {
		t.Fatalf("err = %v, want %q", err, ShellImageFailed)
	}
}

// Settings nobody can read end the shell under their own name.
func TestNodeShellUnreadableSetting(t *testing.T) {
	t.Parallel()
	w, by := shellDockerWorld(t, withShellPace(shellPace{beat: time.Hour, check: 5 * time.Millisecond, max: time.Hour, grace: time.Hour}))
	must(t, w.orch.readDB.Close())
	sess, err := openShell(t, w, by, "w1", nil, nil)
	must(t, err)
	defer sess.Finish("test")
	select {
	case r := <-sess.Closed:
		if r != "setting not readable" {
			t.Errorf("closed = %q", r)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the shell stayed open")
	}
}

// A slot taken in one window is not refunded into the next.
func TestPasswordSlotIsNotRefundedAcrossWindows(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o := &Orchestrator{}
		must(t, o.guardPassword(context.Background(), "u", "p", "password", pwMeta, func() error {
			time.Sleep(passwordWindow + time.Second)
			o.passwords.take("u") // the next window's first try
			return nil
		}))
		for range passwordSlots - 1 {
			o.passwords.take("u")
		}
		if ok, _, _ := o.passwords.take("u"); ok {
			t.Error("the new window got a slot back")
		}
	})
}

// Only true and false save: anything else would read as off.
func TestNodeShellSettingTakesTrueOrFalseOnly(t *testing.T) {
	t.Parallel()
	w, adm := secWorld(t)
	ctx := WithPassword(WithActor(context.Background(), adm.User.ID, ""), adminPW)
	for _, v := range []string{"TRUE", "True", "1", "t", " true", "false ", "0"} {
		if err := w.orch.SetSetting(ctx, "node_shell", v); err == nil {
			t.Errorf("SetSetting(%q) passed", v)
		}
	}
	for _, v := range []string{"true", "false", ""} {
		must(t, w.orch.SetSetting(ctx, "node_shell", v))
	}
}

// The wiring: a worker that connects is swept.
func TestNodeShellWorkerConnectSweeps(t *testing.T) {
	t.Parallel()
	o := newClusterPanel(t)
	var swept atomic.Bool
	workerNodeWrap(t, o, "w1", node.StatusJoined, worker0(), func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/containers/json") && strings.Contains(r.URL.RawQuery, "node-shell") {
				swept.Store(true)
			}
			h.ServeHTTP(rw, r)
		})
	})
	must(t, o.refreshNodeClients(context.Background()))
	deadline := time.Now().Add(5 * time.Second)
	for !swept.Load() {
		if time.Now().After(deadline) {
			t.Fatal("a connected worker was not swept")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The helper gives up after 18 missed 5 second rounds in a row (90 seconds)
// or after 5760 rounds (8 hours): the numbers in the loop that ships.
func TestNodeShellHelperNumbers(t *testing.T) {
	t.Parallel()
	num := func(pattern string) time.Duration {
		m := regexp.MustCompile(pattern).FindStringSubmatch(shellBeatLoop)
		if m == nil {
			t.Fatalf("no %q in the loop", pattern)
		}
		n, err := strconv.Atoi(m[1])
		must(t, err)
		return time.Duration(n)
	}
	round := num(`sleep (\d+);`) * time.Second
	if got := num(`\$missed -lt (\d+) `) * round; got != 90*time.Second {
		t.Errorf("gives up after %v without a touch, want 90s", got)
	}
	if got := num(`\$rounds -lt (\d+) `) * round; got != 8*time.Hour {
		t.Errorf("caps at %v, want 8h", got)
	}
	if shellLife != 8*time.Hour {
		t.Errorf("shellLife = %v, want 8h", shellLife)
	}
}

// The loop runs for real, with its numbers cut down: 0.05 second rounds, 3
// missed, 3 rounds for the cap.
func TestNodeShellHelperGivesUpAfter90Seconds(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		touch  bool
		rounds string
		ends   bool
	}{
		{"no touch gives up", false, "5760", true},
		{"touched but at the cap", true, "3", true},
		{"touched and under the cap", true, "5760", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			beat := filepath.Join(dir, "beat")
			round := "sleep 0.05"
			if c.touch { // the panel's touch, in the loop itself: a stall never misses one
				round += "; : > " + beat
			}
			loop := strings.NewReplacer(shellBeatFile, beat, "sleep 5", round, "-lt 18", "-lt 3", "-lt 5760", "-lt "+c.rounds).Replace(shellBeatLoop)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			err := exec.CommandContext(ctx, "sh", "-c", loop).Run()
			if ended := ctx.Err() == nil; ended != c.ends {
				t.Errorf("ended = %v (%v), want %v", ended, err, c.ends)
			}
		})
	}
}

// A ctx the panel ends with a cause (a revoke) is not the client leaving: the
// row must not put it on the person.
func TestNodeShellRevokeIsNotClientLeft(t *testing.T) {
	t.Parallel()
	revoked := errors.New("access revoked")
	t.Run("recheck", func(t *testing.T) {
		t.Parallel()
		w, by := shellDockerWorld(t)
		ctx, cancel := context.WithCancelCause(context.Background())
		_, err := openCtx(t, w, by, ctx, func() error { cancel(revoked); return revoked })
		if err != revoked {
			t.Errorf("err = %v, want the recheck's own", err)
		}
		if r, o, c := rows(t, w); r != 0 || o != 1 || c != 1 || closeRows(t, w, ShellAccessEnded) != 1 {
			t.Errorf("rows = %d refused, %d open, %d close; want the close row to say access refused", r, o, c)
		}
	})
	t.Run("during the pull", func(t *testing.T) {
		t.Parallel()
		w, by := shellDockerWorld(t, installPanel())
		w.fake.PullFor = time.Minute
		ctx, cancel := context.WithCancelCause(context.Background())
		steer(w).pull = func() { cancel(revoked) }
		_, err := openCtx(t, w, by, ctx, nil)
		if !refusedAs(err, ShellAccessEnded) || !errors.Is(err, revoked) {
			t.Fatalf("err = %v, want %q with the cause", err, ShellAccessEnded)
		}
		if es := events(t, w, securitylog.NodeShellRefused); len(es) != 1 || es[0].Detail != "access refused, w1" {
			t.Errorf("refused rows = %+v", es)
		}
	})
}

// removeFailsOnce makes the next helper removal fail, and only that one.
func removeFailsOnce(f *shellFake) {
	var done atomic.Bool
	f.remove = func() error {
		if done.Swap(true) {
			return nil
		}
		return errors.New("busy")
	}
}

// waitCalls waits for n calls of method on a shell helper.
func waitCalls(t *testing.T, w *world, method string, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for callCount(w, method, "stackr-shell-") < n {
		if time.Now().After(deadline) {
			t.Fatalf("%s calls = %d, want %d", method, callCount(w, method, "stackr-shell-"), n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A helper that will not come off is tried again in the background, and the
// close row says so. A removal that works the first time leaves the row as it is.
func TestNodeShellFinishRetriesARemoval(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		fail bool
	}{{"removal fails once", true}, {"removal works", false}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			w, by := shellDockerWorld(t, withShellPace(shellPace{retry: 20 * time.Millisecond}))
			f := steer(w)
			sess, err := openShell(t, w, by, "w1", nil, nil)
			must(t, err)
			wantRows, want := 0, 1
			if c.fail {
				removeFailsOnce(f)
				wantRows, want = 1, 2
			}
			sess.Finish("test")
			if got := closeRows(t, w, "helper not removed"); got != wantRows {
				t.Fatalf("close rows saying the helper is not removed = %d, want %d", got, wantRows)
			}
			waitCalls(t, w, "StopRemove", want)
			time.Sleep(100 * time.Millisecond) // a further try would show here
			if n := callCount(w, "StopRemove", "stackr-shell-"); n != want {
				t.Errorf("removals = %d, want %d", n, want)
			}
		})
	}
}

// A shell that fails to start has its helper removed the same way: again, when
// the first try fails.
func TestNodeShellStartFailureRetriesARemoval(t *testing.T) {
	t.Parallel()
	w, by := shellDockerWorld(t, withShellPace(shellPace{retry: 20 * time.Millisecond}))
	removeFailsOnce(steer(w))
	_, err := w.orch.db.Exec(`CREATE TRIGGER no_open BEFORE INSERT ON security_events WHEN NEW.action = 'node.shell_open' BEGIN SELECT RAISE(ABORT, 'full'); END`)
	must(t, err)
	if _, err := openShell(t, w, by, "w1", nil, nil); !refusedAs(err, ShellLogFailed) {
		t.Fatalf("err = %v, want %q", err, ShellLogFailed)
	}
	waitCalls(t, w, "StopRemove", 2)
}

// The checks can fail to read with the client still there: one refused row
// with start failed, and the plain refusal, not the database error.
func TestNodeShellChecksReadFailIsStartFailed(t *testing.T) {
	t.Parallel()
	var armed atomic.Bool
	w, by := shellDockerWorld(t, WithSettingsStore(func(s store.SettingStore) store.SettingStore {
		return failingSettings{SettingStore: s, armed: &armed}
	}))
	tk, err := w.orch.NodeShellTicket(context.Background(), by, "sess-1", "w1", adminPW, pwMeta)
	must(t, err)
	armed.Store(true)
	_, err = w.orch.NodeShell(context.Background(), by, "sess-1", "w1", tk, pwMeta, io.Discard, nil)
	if !refusedAs(err, ShellStartFailed) || err.Error() != "The shell could not start on this node." {
		t.Fatalf("err = %v, want %q with the plain message", err, ShellStartFailed)
	}
	if n := shellRefusedRows(t, w); n != 1 {
		t.Errorf("refused rows = %d, want 1", n)
	}
	if n := len(events(t, w, securitylog.NodeShellOpen)); n != 0 {
		t.Errorf("open rows = %d, want 0", n)
	}
}

// failingSettings fails every read of the node shell switch once armed.
type failingSettings struct {
	store.SettingStore
	armed *atomic.Bool
}

func (f failingSettings) Get(ctx context.Context, k string) (string, bool, error) {
	if k == "node_shell" && f.armed.Load() {
		return "", false, errors.New("settings read failed")
	}
	return f.SettingStore.Get(ctx, k)
}

// boomIO is a socket whose Read and Write blow up.
type boomIO struct{ net.Conn }

func (boomIO) Read([]byte) (int, error)  { panic("boom") }
func (boomIO) Write([]byte) (int, error) { panic("boom") }

// A panic in the session's own Read, Write or Resize, which the pump calls,
// ends the shell as a panel error, not as a lost line.
func TestNodeShellSessionPanicIsPanelError(t *testing.T) {
	t.Parallel()
	for name, call := range map[string]func(*NodeShellSession) error{
		"read": func(s *NodeShellSession) error {
			n, err := s.Conn.Read(make([]byte, 1))
			if n != 0 || errors.Is(err, io.EOF) {
				return nil
			}
			return err
		},
		"write":  func(s *NodeShellSession) error { _, err := s.Conn.Write([]byte("x")); return err },
		"resize": func(s *NodeShellSession) error { return s.Resize(80, 24) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w, by := shellDockerWorld(t)
			client, server := net.Pipe()
			t.Cleanup(func() { _ = server.Close() })
			steer(w).tty = func(context.Context) (io.ReadWriteCloser, func(uint, uint) error, func() (int, error), error) {
				return boomIO{client}, func(uint, uint) error { panic("boom") }, nil, nil
			}
			sess, err := openShell(t, w, by, "w1", nil, nil)
			must(t, err)
			defer sess.Finish("late")
			func() {
				defer func() {
					if r := recover(); r != nil {
						t.Errorf("the panic got out: %v", r)
					}
				}()
				if call(sess) == nil {
					t.Error("no error from a call that panicked")
				}
			}()
			select {
			case r := <-sess.Closed:
				if r != ShellPanic {
					t.Errorf("closed = %q, want %q", r, ShellPanic)
				}
				sess.Finish(r)
			default:
				t.Fatal("Closed had no reason when the call returned")
			}
			if n := closeRows(t, w, "panel error"); n != 1 {
				t.Errorf("close rows = %d, want 1", n)
			}
		})
	}
}

// A panic after the opened row committed still closes it.
func TestNodeShellRecheckPanicClosesTheRow(t *testing.T) {
	t.Parallel()
	w, by := shellDockerWorld(t)
	func() {
		defer func() {
			if recover() == nil {
				t.Error("the panic was swallowed")
			}
		}()
		_, _ = openShell(t, w, by, "w1", nil, func() error { panic("boom") })
	}()
	if _, open, closed := rows(t, w); open != 1 || closed != 1 || closeRows(t, w, "panel error") != 1 {
		t.Errorf("rows = %d open, %d close; want one of each with panel error", open, closed)
	}
	if n := callCount(w, "StopRemove", "stackr-shell-"); n != 1 {
		t.Errorf("removals = %d, want 1", n)
	}
}

// A backup holds the main connection: nothing on the way to a shell waits for
// it, each step fails closed.
func TestNodeShellOpenDoesNotWaitForTheDatabase(t *testing.T) {
	t.Parallel()
	bg := context.Background()
	pace := withShellPace(shellPace{db: time.Second})
	t.Run("ticket, shell, status", func(t *testing.T) {
		t.Parallel()
		w, by := shellDockerWorld(t, pace)
		tk, err := w.orch.NodeShellTicket(bg, by, "sess-1", "w1", adminPW, pwMeta)
		must(t, err)
		release := holdMain(t, w)
		within(t, "NodeShellTicket", func() {
			if tk, err := w.orch.NodeShellTicket(bg, by, "sess-1", "w1", adminPW, pwMeta); err == nil || tk != "" {
				t.Errorf("a ticket with the database held: %v", err)
			}
		})
		within(t, "NodeShell", func() {
			if s, err := w.orch.NodeShell(bg, by, "sess-1", "w1", tk, pwMeta, io.Discard, func() error { return nil }); err == nil || s != nil {
				t.Errorf("a shell with the database held: %v", err)
			}
		})
		within(t, "NodeShellState", func() {
			if _, err := w.orch.NodeShellState(bg, by.User.ID, "w1"); err == nil {
				t.Error("the state read with the database held")
			}
		})
		release()
		if n := callCount(w, "Run", ""); n != 0 {
			t.Errorf("Run calls = %d, want 0", n)
		}
		sess, err := openShell(t, w, by, "w1", nil, nil)
		must(t, err)
		sess.Finish("test")
	})
	t.Run("switching on", func(t *testing.T) {
		t.Parallel()
		w, by := shellDockerWorld(t, pace)
		must(t, w.orch.settings.Set(bg, "node_shell", "false"))
		ctx := WithPassword(WithActor(bg, by.User.ID, ""), adminPW)
		release := holdMain(t, w)
		within(t, "SetSettings", func() {
			if err := w.orch.SetSettings(ctx, map[string]string{"node_shell": "true"}); err == nil {
				t.Error("switched on with the database held")
			}
		})
		within(t, "setNodeShell", func() {
			if err := w.orch.setNodeShell(ctx, "true"); err == nil {
				t.Error("written with the database held")
			}
		})
		release()
		if on, err := w.orch.NodeShellOn(bg); err != nil || on {
			t.Errorf("on = %v, %v; want the switch unchanged", on, err)
		}
		must(t, w.orch.SetSettings(ctx, map[string]string{"node_shell": "true"}))
		sess, err := openShell(t, w, by, "w1", nil, nil)
		must(t, err)
		sess.Finish("test")
	})
}

// The opened row times out: the helper comes off first, and the refusal row has
// only what is left of the same budget, not a second one.
func TestNodeShellOpenRowTimeoutRemovesTheHelperFirst(t *testing.T) {
	t.Parallel()
	w, by := shellDockerWorld(t, withShellPace(shellPace{db: 2 * time.Second}))
	f := steer(w)
	var release func()
	var held time.Time
	f.run = func(context.Context) error { release, held = holdMain(t, w), time.Now(); return nil }
	var removed time.Duration
	f.remove = func() error { removed = time.Since(held); return nil }
	sess, err := openShell(t, w, by, "w1", nil, nil)
	total := time.Since(held)
	release()
	if sess != nil || !refusedAs(err, ShellLogFailed) {
		t.Fatalf("sess = %v, err = %v; want reason %q", sess, err, ShellLogFailed)
	}
	if removed > 3500*time.Millisecond || total > 3500*time.Millisecond {
		t.Errorf("helper removed after %v, returned after %v; want about one db budget", removed, total)
	}
	if n := callCount(w, "ExecTTY", ""); n != 0 {
		t.Errorf("ExecTTY calls = %d, want 0", n)
	}
}

// A slow cleanup does not cost a normal exit its code: the pump gives up at 5
// seconds. The row is still written once, and Close waits for it.
func TestNodeShellSlowCleanupKeepsTheExitCode(t *testing.T) {
	t.Parallel()
	w, by := shellDockerWorld(t)
	f := steer(w)
	w.fake.TTYExit = 7
	sess, err := openShell(t, w, by, "w1", nil, nil)
	must(t, err)
	f.remove = func() error { time.Sleep(4 * time.Second); return nil }
	began := time.Now()
	code := sess.Finish(ShellExited)
	if el := time.Since(began); code != 7 || el > 3*time.Second {
		t.Errorf("Finish = %d after %v; want 7 in under 3s", code, el)
	}
	must(t, w.orch.Close())
	var details []string
	must(t, w.st.DB().Select(&details, `SELECT detail FROM security_events WHERE action = ?`, securitylog.NodeShellClose))
	if len(details) != 1 || !strings.Contains(details[0], "exit 7") {
		t.Errorf("close rows = %q, want one with exit 7", details)
	}
}

// The helper shares the host's pids: a hang up sent late could hit another
// process of the host, so the line is opened without one.
func TestNodeShellSendsNoHangUp(t *testing.T) {
	t.Parallel()
	w, by := shellDockerWorld(t)
	f := steer(w)
	asked := ""
	f.tty = func(ctx context.Context) (io.ReadWriteCloser, func(uint, uint) error, func() (int, error), error) {
		asked = fmt.Sprint(ctx) // names each value's key type
		return f.Fake.ExecTTY(ctx, "c", nil)
	}
	sess, err := openShell(t, w, by, "w1", nil, nil)
	must(t, err)
	sess.Finish(ShellClientLeft)
	if !strings.Contains(asked, "noHangUpKey") {
		t.Errorf("ctx = %s, want WithoutHangUp", asked)
	}
}
