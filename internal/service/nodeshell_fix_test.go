package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/FyrmForge/stackr/internal/installspec"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/dockerfake"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/worker"
)

// shellFake is w1's daemon with the calls a test wants to steer.
type shellFake struct {
	*dockerfake.Fake
	list   func(context.Context) error
	run    func(context.Context) error
	remove func()
	pull   func()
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
		f.remove()
	}
	return f.Fake.StopRemove(ctx, id)
}

func (f *shellFake) Pull(ctx context.Context, ref, auth string, out io.Writer) error {
	if f.pull != nil {
		f.pull()
	}
	return f.Fake.Pull(ctx, ref, auth, out)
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
			if _, open, closed := rows(t, w); open != 1 || closed != 1 || closeRows(t, w, c.reason) != 1 {
				t.Errorf("open = %d, close = %d; want one of each with %q", open, closed, c.reason)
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
		sweep: 50 * time.Millisecond, start: 50 * time.Millisecond, attach: 50 * time.Millisecond}
	// within fails the test rather than hanging it
	within := func(t *testing.T, open func() (*NodeShellSession, error)) (*NodeShellSession, error) {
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
		_, err := within(t, func() (*NodeShellSession, error) { return openCtx(t, w, by, context.Background(), nil) })
		if !refusedAs(err, ShellStartFailed) {
			t.Fatalf("err = %v, want %q", err, ShellStartFailed)
		}
		if r, o, c := rows(t, w); r != 1 || o != 1 || c != 1 || callCount(w, "StopRemove", "stackr-shell-") != 1 {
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
		_, err := within(t, func() (*NodeShellSession, error) { return openCtx(t, w, by, context.Background(), nil) })
		close(release)
		if !refusedAs(err, ShellStartFailed) {
			t.Fatalf("err = %v, want %q", err, ShellStartFailed)
		}
		select {
		case <-late.closed:
		case <-time.After(5 * time.Second):
			t.Error("the late conn was not closed")
		}
		if r, o, c := rows(t, w); r != 1 || o != 1 || c != 1 || callCount(w, "StopRemove", "stackr-shell-") != 1 {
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
		_, err := within(t, func() (*NodeShellSession, error) { return openCtx(t, w, by, ctx, nil) })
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
		_, err := within(t, func() (*NodeShellSession, error) { return openCtx(t, w, by, context.Background(), nil) })
		if !refusedAs(err, ShellStartFailed) {
			t.Fatalf("err = %v, want %q", err, ShellStartFailed)
		}
	})

	t.Run("sweep says nothing", func(t *testing.T) {
		t.Parallel()
		w, by, f := setup(t)
		f.list = hang
		sess, err := within(t, func() (*NodeShellSession, error) { return openCtx(t, w, by, context.Background(), nil) })
		must(t, err)
		sess.Finish("test")
	})
}

// A backup holds the main connection for its whole run: the heartbeat and the
// switch check must go on.
func TestNodeShellWatchesWhileTheDatabaseIsHeld(t *testing.T) {
	t.Parallel()
	w, by := shellDockerWorld(t, withShellPace(shellPace{beat: 5 * time.Millisecond, check: 5 * time.Millisecond, max: time.Hour, grace: time.Hour}))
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

// Close waits for a Finish in flight, so its row is written before the
// database goes.
func TestNodeShellCloseWaitsForFinish(t *testing.T) {
	t.Parallel()
	w, by := shellDockerWorld(t)
	f := steer(w)
	entered := make(chan struct{})
	var once sync.Once
	f.remove = func() {
		once.Do(func() { close(entered) })
		time.Sleep(time.Second)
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
	f.remove = slow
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
	w, _ := secWorld(t)
	ctx := withServerFile(context.Background()) // the one way on without a password
	for _, v := range []string{"TRUE", "True", "1", "t", " true", "false ", "0"} {
		if err := w.orch.SetSetting(ctx, "node_shell", v); err == nil {
			t.Errorf("SetSetting(%q) passed", v)
		}
	}
	for _, v := range []string{"true", "false", ""} {
		must(t, w.orch.SetSetting(ctx, "node_shell", v))
	}
}

// The wiring: an open sweeps the node first.
func TestNodeShellOpenSweepsFirst(t *testing.T) {
	t.Parallel()
	w, by := shellDockerWorld(t)
	w.fake.Containers = append(w.fake.Containers, docker.Container{ID: "c-left", Name: "stackr-shell-left", State: "running",
		Labels: map[string]string{installspec.LabelRole: "node-shell", docker.LabelSystem: "node-shell", "stackr.shell-id": "left"}})
	sess, err := openShell(t, w, by, "w1", nil, nil)
	must(t, err)
	defer sess.Finish("test")
	if n := callCount(w, "StopRemove", "c-left"); n != 1 {
		t.Errorf("leftover removals = %d, want 1", n)
	}
}

// The wiring: boot closes what the last panel left open.
func TestNodeShellBootClosesTheOpenRows(t *testing.T) {
	t.Parallel()
	w, by := shellWorld(t)
	must(t, w.orch.shellRow(context.Background(), securitylog.NodeShellOpen, by, "w1", "lost1, w1", pwMeta))
	dir := w.orch.cfg.DataDir
	must(t, w.orch.Close())
	o, err := New(Config{DataDir: dir, SecretsKey: testKey, Conntrack: dir + "/nf_conntrack"},
		WithDocker(dockerfake.New()), WithVIP(vipStub{}), WithHostInterfaces(func() []worker.Iface { return nil }),
		WithProxy(func(context.Context, json.RawMessage) error { return nil }))
	must(t, err)
	t.Cleanup(func() { _ = o.Close() })
	es, err := o.SecurityLog(context.Background(), SecurityFilter{Action: securitylog.NodeShellClose})
	must(t, err)
	if len(es) != 1 || !strings.HasPrefix(es[0].Detail, "lost1, ") {
		t.Errorf("close rows = %+v, want one for lost1", es)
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

// The wiring: a row is written for a caller that already hung up.
func TestNodeShellRowSurvivesHangUp(t *testing.T) {
	t.Parallel()
	w, by := shellWorld(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	must(t, w.orch.shellRow(ctx, securitylog.NodeShellRefused, by, "w1", "x, w1", pwMeta))
	if n := shellRefusedRows(t, w); n != 1 {
		t.Errorf("rows = %d, want 1", n)
	}
}

// The helper gives up after 18 missed 5 second rounds in a row (90 seconds)
// or after 5760 rounds (8 hours). The loop runs for real, with its numbers cut
// down: 0.05 second rounds, 3 missed, 3 rounds for the cap.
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
			loop := strings.NewReplacer(shellBeatFile, beat, "sleep 5", "sleep 0.05", "-lt 18", "-lt 3", "-lt 5760", "-lt "+c.rounds).Replace(shellBeatLoop)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if c.touch { // the panel's touch, every 10 ms
				go func() {
					for ctx.Err() == nil {
						_ = os.WriteFile(beat, nil, 0o600)
						time.Sleep(10 * time.Millisecond)
					}
				}()
			}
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

// A helper that will not come off is tried again in the background, and the
// close row says so until it is gone. A removal that works the first time
// leaves the row as it is.
func TestNodeShellFinishRetriesARemoval(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		fail bool
	}{{"removal fails once", true}, {"removal works", false}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			w, by := shellDockerWorld(t, withShellPace(shellPace{retry: 20 * time.Millisecond}))
			sess, err := openShell(t, w, by, "w1", nil, nil)
			must(t, err)
			if c.fail {
				w.fake.Err = map[string]error{"StopRemove": errors.New("busy")}
			}
			sess.Finish("test")
			wantRows, want := 0, 1 // a removal that fails once is tried again
			if c.fail {
				wantRows, want = 1, 2
			}
			if got := closeRows(t, w, "helper not removed"); got != wantRows {
				t.Fatalf("close rows saying the helper is not removed = %d, want %d", got, wantRows)
			}
			if c.fail {
				w.fake.Edit(func() { delete(w.fake.Err, "StopRemove") }) // the retry works
			}
			deadline := time.Now().Add(5 * time.Second)
			for callCount(w, "StopRemove", "stackr-shell-") < want && time.Now().Before(deadline) {
				time.Sleep(5 * time.Millisecond)
			}
			time.Sleep(100 * time.Millisecond) // a further try would show here
			if n := callCount(w, "StopRemove", "stackr-shell-"); n != want {
				t.Errorf("removals = %d, want %d", n, want)
			}
		})
	}
}

// Boot closes an open row however old it is, and says the duration is at most
// that long.
func TestNodeShellReconcileClosesAnOldRow(t *testing.T) {
	t.Parallel()
	w, _ := shellWorld(t)
	ctx := context.Background()
	// security_events is append only, so the old row goes in by hand
	_, err := w.orch.db.Exec(`INSERT INTO security_events (id, at, action, target_kind, target_id, detail) VALUES ('old-row', ?, ?, 'node', 'w1', 'old2, w1')`,
		time.Now().Add(-20*time.Hour), securitylog.NodeShellOpen)
	must(t, err)
	must(t, w.orch.reconcileShells(ctx))
	if n := closeRows(t, w, "old2, at most 20h"); n != 1 {
		t.Errorf("close rows for the 20 hour old row = %d, want 1: %+v", n, events(t, w, securitylog.NodeShellClose))
	}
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
