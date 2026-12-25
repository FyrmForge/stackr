package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/installspec"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
)

// shellDockerWorld is shellWorld with w1's Docker answered by the fake, as a
// worker's client is in production.
func shellDockerWorld(t *testing.T, opts ...Option) (*world, *Principal) {
	t.Helper()
	w, by := shellWorld(t, opts...)
	r, ok := w.orch.docker.(*DockerRouter)
	if !ok {
		t.Fatal("the world has no docker router")
	}
	r.Set("w1", w.fake)
	return w, by
}

// installPanel makes the world an installed panel: the helper image comes
// from the registry (dh.image is stubbed) and the controller runs its proxy.
func installPanel() Option {
	return withSetup(func(o *Orchestrator) {
		o.cfg.Version = "0.8.2"
		o.cfg.PanelSpec = func(string) ContainerSpec { return ContainerSpec{} }
		o.dh.image = func(context.Context) (string, error) { return "stackr:v1", nil }
	})
}

// withShellPace shortens the shell's checks; the test's pace, not defaultPace.
func withShellPace(p shellPace) Option {
	return withSetup(func(o *Orchestrator) { o.shellLive.pace = p })
}

// openShell takes a ticket for node and opens its shell.
func openShell(t *testing.T, w *world, by *Principal, node string, progress io.Writer, recheck func() error) (*NodeShellSession, error) {
	t.Helper()
	ctx := context.Background()
	tk, err := w.orch.NodeShellTicket(ctx, by, "sess-1", node, adminPW, pwMeta)
	must(t, err)
	if progress == nil {
		progress = io.Discard
	}
	if recheck == nil {
		recheck = func() error { return nil }
	}
	return w.orch.NodeShell(ctx, by, "sess-1", node, tk, pwMeta, progress, recheck)
}

// callCount counts the fake's calls of one method whose first argument has prefix.
func callCount(w *world, method, prefix string) int {
	n := 0
	for _, c := range w.fake.Calls() {
		if c.Method == method && len(c.Args) > 0 && strings.HasPrefix(c.Args[0], prefix) {
			n++
		}
	}
	return n
}

// closeRows counts node.shell_close rows whose detail has part.
func closeRows(t *testing.T, w *world, part string) int {
	t.Helper()
	n := 0
	for _, e := range events(t, w, securitylog.NodeShellClose) {
		if strings.Contains(e.Detail, part) {
			n++
		}
	}
	return n
}

// blockingConn is a socket whose hang up does not return until released.
type blockingConn struct {
	net.Conn
	onClose func()
	entered chan struct{}
	release chan struct{}
}

func (b *blockingConn) Close() error {
	b.onClose()
	close(b.entered)
	<-b.release
	return nil
}

// Each step of the open, in the order the design gives it: the helper, the
// opened row, the shell with the exact command.
// Fails first: NodeShell does not exist yet (compile error).
func TestNodeShellOpensTheHelperAndTheShell(t *testing.T) {
	t.Parallel()
	w, by := shellDockerWorld(t)
	sess, err := openShell(t, w, by, "w1", nil, nil)
	must(t, err)
	defer sess.Finish("test")
	if len(w.fake.Specs) != 1 {
		t.Fatalf("Run calls = %d, want 1", len(w.fake.Specs))
	}
	s := w.fake.Specs[0]
	id := s.Labels["stackr.shell-id"]
	if !s.Privileged || !s.PidHost || !s.DisableNetwork || s.HostNetwork || s.Restart != "no" || len(s.Volumes) != 0 || len(s.Mounts) != 0 {
		t.Errorf("spec = %+v, want privileged, pid host, no network, no restart, no volumes", s)
	}
	if s.Name != "stackr-shell-"+id || id == "" {
		t.Errorf("name %q, id %q", s.Name, id)
	}
	if s.Labels[installspec.LabelRole] != "node-shell" || s.Labels[docker.LabelSystem] != "node-shell" || s.Labels["stackr.shell-deadline"] == "" {
		t.Errorf("labels = %v", s.Labels)
	}
	var argv string
	for _, c := range w.fake.Calls() {
		if c.Method == "ExecTTY" {
			argv = strings.Join(c.Args[1:], " ")
		}
	}
	const want = "nsenter -t 1 -m -u -i -n -- /usr/bin/env -i HOME=/root TERM=xterm-256color /bin/sh -l -c"
	if !strings.HasPrefix(argv, want) || strings.Contains(argv, " -p ") {
		t.Errorf("exec argv = %q, want the nsenter shell with no -p", argv)
	}
	if es := events(t, w, securitylog.NodeShellOpen); len(es) != 1 || es[0].Detail != id+", w1" {
		t.Errorf("opened rows = %+v, want one with %q", es, id+", w1")
	}
}

// A failed Run removes the helper by name and writes one refused row, no open.
// Fails first: NodeShell does not exist yet (compile error).
func TestNodeShellRunFailsRemovesByName(t *testing.T) {
	t.Parallel()
	w, by := shellDockerWorld(t)
	w.fake.Err = map[string]error{"Run": errors.New("daemon says no")}
	_, err := openShell(t, w, by, "w1", nil, nil)
	if !refusedAs(err, ShellStartFailed) {
		t.Fatalf("err = %v, want reason %q", err, ShellStartFailed)
	}
	if n := shellRefusedRows(t, w); n != 1 {
		t.Errorf("refused rows = %d, want 1", n)
	}
	if n := len(events(t, w, securitylog.NodeShellOpen)); n != 0 {
		t.Errorf("opened rows = %d, want 0", n)
	}
	if n := callCount(w, "StopRemove", "stackr-shell-"); n != 1 {
		t.Errorf("removals = %d, want 1", n)
	}
}

// A failed ExecTTY writes the refused row and the close row that pairs the
// open row, and removes the helper.
// Fails first: NodeShell does not exist yet (compile error).
func TestNodeShellExecFailsPairsTheRows(t *testing.T) {
	t.Parallel()
	w, by := shellDockerWorld(t)
	w.fake.Err = map[string]error{"ExecTTY": errors.New("no sh")}
	_, err := openShell(t, w, by, "w1", nil, nil)
	if !refusedAs(err, ShellStartFailed) {
		t.Fatalf("err = %v, want reason %q", err, ShellStartFailed)
	}
	if n := shellRefusedRows(t, w); n != 1 {
		t.Errorf("refused rows = %d, want 1", n)
	}
	if n := closeRows(t, w, "start failed"); n != 1 {
		t.Errorf("close rows = %d, want 1", n)
	}
	if n := callCount(w, "StopRemove", "stackr-shell-"); n != 1 {
		t.Errorf("removals = %d, want 1", n)
	}
}

// The opened row cannot be written: the helper goes and no shell starts.
// Fails first: NodeShell does not exist yet (compile error).
func TestNodeShellOpenedRowMustWrite(t *testing.T) {
	t.Parallel()
	w, by := shellDockerWorld(t)
	_, err := w.orch.db.Exec(`CREATE TRIGGER no_open BEFORE INSERT ON security_events WHEN NEW.action = 'node.shell_open' BEGIN SELECT RAISE(ABORT, 'full'); END`)
	must(t, err)
	_, err = openShell(t, w, by, "w1", nil, nil)
	if !refusedAs(err, ShellLogFailed) {
		t.Fatalf("err = %v, want reason %q", err, ShellLogFailed)
	}
	if n := callCount(w, "StopRemove", "stackr-shell-"); n != 1 {
		t.Errorf("removals = %d, want 1", n)
	}
	for _, c := range w.fake.Calls() {
		if c.Method == "ExecTTY" {
			t.Error("a shell started without its opened row")
		}
	}
}

// Finish twice removes once, writes one close row and answers the same code.
// Fails first: NodeShell does not exist yet (compile error).
func TestNodeShellFinishTwice(t *testing.T) {
	t.Parallel()
	w, by := shellDockerWorld(t)
	w.fake.TTYExit = 3
	sess, err := openShell(t, w, by, "w1", nil, nil)
	must(t, err)
	a, b := sess.Finish(ShellExited), sess.Finish("second")
	if a != 3 || b != 3 {
		t.Errorf("codes = %d, %d; want 3, 3", a, b)
	}
	if n := callCount(w, "StopRemove", "stackr-shell-"); n != 1 {
		t.Errorf("removals = %d, want 1", n)
	}
	if n := closeRows(t, w, "exit 3, exit, "); n != 1 || closeRows(t, w, "second") != 0 {
		t.Errorf("close rows for the first finish = %d, want 1 and none for second", n)
	}
}

// A worker whose image is gone forgets the cache, pulls once more and opens.
// The progress line shows only when a pull really runs.
// Fails first: NodeShell does not exist yet (compile error).
func TestNodeShellImageGoneOnWorkerPullsOnce(t *testing.T) {
	t.Parallel()
	var hookWorld atomic.Pointer[world] // the hook runs once the world exists
	asked := 0
	w, by := shellDockerWorld(t, installPanel(), withSetup(func(o *Orchestrator) {
		o.dh.image = func(context.Context) (string, error) {
			asked++
			hookWorld.Load().fake.Edit(func() {
				if asked == 1 {
					hookWorld.Load().fake.Err["Run"] = docker.ErrNotFound
				} else {
					delete(hookWorld.Load().fake.Err, "Run")
				}
			})
			return "stackr:v1", nil
		}
	}))
	hookWorld.Store(w)
	w.fake.Err = map[string]error{}
	var progress bytes.Buffer
	sess, err := openShell(t, w, by, "w1", &progress, nil)
	must(t, err)
	defer sess.Finish("test")
	if asked != 2 || len(w.fake.Specs) != 2 {
		t.Errorf("image asked %d times, Run %d times; want 2 and 2", asked, len(w.fake.Specs))
	}
	if n := callCount(w, "Pull", "stackr:v1"); n != 2 {
		t.Errorf("pulls = %d, want 2", n)
	}
	if n := strings.Count(progress.String(), "Getting the image\r\n"); n != 2 {
		t.Errorf("progress lines = %d, want 2: %q", n, progress.String())
	}
}

// The controller runs its own image: no registry, no pull, even when the
// registry is down.
// Fails first: NodeShell does not exist yet (compile error).
func TestNodeShellControllerNoPull(t *testing.T) {
	t.Parallel()
	w, by := shellDockerWorld(t, installPanel())
	w.fake.Containers = append(w.fake.Containers, docker.Container{ID: "proxy", Name: installspec.ProxyName, State: "running", Image: "stackr:ctl"})
	w.fake.Err = map[string]error{"Pull": errors.New("registry down")}
	ctx := context.Background()
	ctl, err := w.orch.controllerID(ctx)
	must(t, err)
	img, err := w.orch.controllerStackrImage(ctx)
	must(t, err)
	sess, err := openShell(t, w, by, ctl, nil, nil)
	must(t, err)
	defer sess.Finish("test")
	if w.fake.Specs[0].Image != img {
		t.Errorf("image = %q, want the controller's %q", w.fake.Specs[0].Image, img)
	}
	if n := callCount(w, "Pull", ""); n != 0 {
		t.Errorf("pulls = %d, want 0", n)
	}
}

// A panel that is not installed (source build, fake host) runs the fixed dev
// image with no pull.
// Fails first: NodeShell does not exist yet (compile error).
func TestNodeShellFakeHostDevImage(t *testing.T) {
	t.Parallel()
	w, by := shellDockerWorld(t)
	sess, err := openShell(t, w, by, "w1", nil, nil)
	must(t, err)
	defer sess.Finish("test")
	if w.fake.Specs[0].Image != shellDevImage {
		t.Errorf("image = %q, want %q", w.fake.Specs[0].Image, shellDevImage)
	}
	if n := callCount(w, "Pull", ""); n != 0 {
		t.Errorf("pulls = %d, want 0", n)
	}
}

// Switching the setting off ends an open shell on the next tick.
// Fails first: NodeShell does not exist yet (compile error).
func TestNodeShellSettingOffClosesWhileOpen(t *testing.T) {
	t.Parallel()
	w, by := shellDockerWorld(t, withShellPace(shellPace{beat: time.Hour, check: 5 * time.Millisecond, max: time.Hour, grace: time.Hour}))
	sess, err := openShell(t, w, by, "w1", nil, nil)
	must(t, err)
	must(t, w.orch.settings.Set(context.Background(), "node_shell", "false"))
	select {
	case reason := <-sess.Closed:
		if reason != ShellOff {
			t.Errorf("closed = %q, want %q", reason, ShellOff)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the shell stayed open with the setting off")
	}
	sess.Finish(ShellOff)
}

// A close nobody answers is finished by the service after the grace.
// Fails first: NodeShell does not exist yet (compile error).
func TestNodeShellFinishesAnUnansweredClose(t *testing.T) {
	t.Parallel()
	w, by := shellDockerWorld(t, withShellPace(shellPace{beat: time.Hour, check: 5 * time.Millisecond, max: time.Hour, grace: 20 * time.Millisecond}))
	sess, err := openShell(t, w, by, "w1", nil, nil)
	must(t, err)
	must(t, w.orch.settings.Set(context.Background(), "node_shell", "false"))
	<-sess.Closed
	deadline := time.Now().Add(5 * time.Second)
	for closeRows(t, w, ShellOff) != 1 {
		if time.Now().After(deadline) {
			t.Fatal("no close row after the grace")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if n := callCount(w, "StopRemove", "stackr-shell-"); n != 1 {
		t.Errorf("removals = %d, want 1", n)
	}
}

// The cap ends a shell at its time, reason max time.
// Fails first: NodeShell does not exist yet (compile error).
func TestNodeShellMaxTime(t *testing.T) {
	t.Parallel()
	w, by := shellDockerWorld(t, withShellPace(shellPace{beat: time.Hour, check: time.Hour, max: 20 * time.Millisecond, grace: time.Hour}))
	sess, err := openShell(t, w, by, "w1", nil, nil)
	must(t, err)
	defer sess.Finish("test")
	select {
	case reason := <-sess.Closed:
		if reason != "max time" {
			t.Errorf("closed = %q, want max time", reason)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the cap never fired")
	}
}

// While open the panel touches the helper's heartbeat; after Finish it does not.
// Fails first: NodeShell does not exist yet (compile error).
func TestNodeShellHeartbeatStopsAtFinish(t *testing.T) {
	t.Parallel()
	w, by := shellDockerWorld(t, withShellPace(shellPace{beat: 5 * time.Millisecond, check: time.Hour, max: time.Hour, grace: time.Hour}))
	touches := func() int {
		n := 0
		for _, c := range w.fake.Calls() {
			if c.Method == "Exec" && len(c.Args) > 1 && c.Args[1] == "touch" {
				n++
			}
		}
		return n
	}
	sess, err := openShell(t, w, by, "w1", nil, nil)
	must(t, err)
	deadline := time.Now().Add(5 * time.Second)
	for touches() < 3 {
		if time.Now().After(deadline) {
			t.Fatalf("touches = %d while open, want 3", touches())
		}
		time.Sleep(5 * time.Millisecond)
	}
	sess.Finish("test")
	time.Sleep(50 * time.Millisecond) // one touch may already be on its way
	after := touches()
	time.Sleep(50 * time.Millisecond)
	if touches() != after {
		t.Errorf("touches went from %d to %d after Finish", after, touches())
	}
}

// A second open on the node leaves a shell that is still starting alone.
// Fails first: NodeShell does not exist yet (compile error).
func TestNodeShellSecondOpenLeavesTheFirst(t *testing.T) {
	t.Parallel()
	w, by := shellDockerWorld(t)
	w.orch.shellLive.Store("first", true)
	w.fake.Containers = append(w.fake.Containers, docker.Container{ID: "c-first", Name: "stackr-shell-first", State: "running",
		Labels: map[string]string{installspec.LabelRole: "node-shell", docker.LabelSystem: "node-shell", "stackr.shell-id": "first"}})
	sess, err := openShell(t, w, by, "w1", nil, nil)
	must(t, err)
	defer sess.Finish("test")
	if n := callCount(w, "StopRemove", "c-first"); n != 0 {
		t.Errorf("the starting shell was removed %d times", n)
	}
}

// The sweep removes stopped and unknown helpers, and never a container that
// lacks the node-shell role.
// Fails first: NodeShell does not exist yet (compile error).
func TestNodeShellSweepRemovesLeftovers(t *testing.T) {
	t.Parallel()
	w, _ := shellDockerWorld(t)
	shell := func(id, state string) docker.Container {
		return docker.Container{ID: "c-" + id, Name: "stackr-shell-" + id, State: state,
			Labels: map[string]string{installspec.LabelRole: "node-shell", docker.LabelSystem: "node-shell", "stackr.shell-id": id}}
	}
	w.fake.Containers = []docker.Container{
		shell("old", "exited"),
		shell("unknown", "running"),
		{ID: "c-tile", Name: "tile", State: "running", Labels: map[string]string{tile.LabelTile: "t1"}},
	}
	w.orch.sweepShells(context.Background(), "w1")
	if callCount(w, "StopRemove", "c-old") != 1 || callCount(w, "StopRemove", "c-unknown") != 1 {
		t.Errorf("leftovers not removed: %v", w.fake.Calls())
	}
	if callCount(w, "StopRemove", "c-tile") != 0 {
		t.Error("a container without the node-shell role was removed")
	}
}

// Boot writes the close row for every open shell the log has no close for,
// from the log alone, with no Docker call.
// Fails first: NodeShell does not exist yet (compile error).
func TestNodeShellBootReconcile(t *testing.T) {
	t.Parallel()
	w, by := shellDockerWorld(t)
	ctx := context.Background()
	must(t, w.orch.shellRow(ctx, securitylog.NodeShellOpen, by, "w1", "lost1, w1", pwMeta))
	must(t, w.orch.shellRow(ctx, securitylog.NodeShellOpen, by, "w1", "done2, w1", pwMeta))
	must(t, w.orch.shellRow(ctx, securitylog.NodeShellClose, by, "w1", "done2, 1m0s, exit 0, client left, w1", pwMeta))
	before := len(w.fake.Calls())
	must(t, w.orch.reconcileShells(ctx))
	if len(w.fake.Calls()) != before {
		t.Error("boot reconcile made a Docker call")
	}
	if n := closeRows(t, w, "lost1, "); n != 1 || !strings.Contains(events(t, w, securitylog.NodeShellClose)[0].Detail, "exit unknown, panel restart") {
		t.Errorf("no panel restart close row for lost1")
	}
	if n := closeRows(t, w, "done2, "); n != 1 {
		t.Errorf("close rows for done2 = %d, want its one row only", n)
	}
}

// A recheck that refuses leaves no helper and a paired log.
// Fails first: NodeShell does not exist yet (compile error).
func TestNodeShellRecheckRefusedLeavesNothing(t *testing.T) {
	t.Parallel()
	w, by := shellDockerWorld(t)
	_, err := openShell(t, w, by, "w1", nil, func() error { return errors.New("access revoked") })
	if err == nil {
		t.Fatal("a refused recheck opened a shell")
	}
	if n := callCount(w, "StopRemove", "stackr-shell-"); n != 1 {
		t.Errorf("removals = %d, want 1", n)
	}
	for _, c := range w.fake.Calls() {
		if c.Method == "ExecTTY" {
			t.Error("the shell started after a refused recheck")
		}
	}
	if len(events(t, w, securitylog.NodeShellOpen)) != 1 || closeRows(t, w, "access refused") != 1 {
		t.Error("the open row has no paired close row")
	}
}

// Panel stop ends the shell: the close row says panel restart, the helper goes.
// Fails first: shellRun does not exist yet (compile error).
func TestNodeShellPanelStopWritesTheCloseRow(t *testing.T) {
	t.Parallel()
	w, by := shellDockerWorld(t)
	client, server := net.Pipe()
	defer func() { _ = server.Close() }()
	s := &shellRun{o: w.orch, by: by, meta: pwMeta, nodeID: "w1", nodeName: "w1", id: "p1", name: "stackr-shell-p1",
		start: time.Now(), conn: client, exit: func() (int, error) { return 0, nil },
		closed: make(chan string, 1), done: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.watch(ctx, shellPace{beat: time.Hour, check: time.Hour, max: time.Hour, grace: time.Hour})
	if reason := <-s.closed; reason != ShellPanelRestart {
		t.Errorf("closed = %q, want %q", reason, ShellPanelRestart)
	}
	if callCount(w, "StopRemove", "stackr-shell-p1") != 1 || closeRows(t, w, ShellPanelRestart) != 1 {
		t.Error("panel stop did not remove the helper and write the close row")
	}
}

// A hang up that never returns does not hold Finish or the helper's removal.
// Fails first: shellRun.Finish does not remove before the close (behaviour, not compile).
func TestNodeShellFinishRemovesWhileCloseBlocks(t *testing.T) {
	t.Parallel()
	w, by := shellDockerWorld(t)
	conn := &blockingConn{onClose: func() {}, entered: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(func() { close(conn.release) })
	s := &shellRun{o: w.orch, by: by, meta: pwMeta, nodeID: "w1", nodeName: "w1", id: "b1", name: "stackr-shell-b1",
		start: time.Now(), conn: conn, exit: func() (int, error) { return 0, nil },
		closed: make(chan string, 1), done: make(chan struct{})}
	finished := make(chan struct{})
	go func() { s.Finish("revoked"); close(finished) }()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("Finish waited on the hang up")
	}
	if callCount(w, "StopRemove", "stackr-shell-b1") != 1 || closeRows(t, w, "revoked") != 1 {
		t.Error("the helper was not removed and the close row not written")
	}
}

// The exit code is read only when the shell ended by itself, and never waits
// more than 2 seconds on a dead exec. The helper goes in every case.
// Fails first: shellRun.Finish reads the exit for every reason (behaviour).
func TestNodeShellFinishExitRead(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, reason string
		exit         func() (int, error)
		code         int
		row          string
		maxWait      time.Duration
		read         bool
	}{
		{"exit blocks, ended by itself", ShellExited, func() (int, error) { select {} }, 1, "exit unknown", 3 * time.Second, true},
		{"exit blocks, revoked", "revoked", func() (int, error) { select {} }, 1, "exit unknown", time.Second, false},
		{"exit unreadable, ended by itself", ShellExited, func() (int, error) { return 0, errors.New("gone") }, 1, "exit unknown", time.Second, true},
		{"exit readable, ended by itself", ShellExited, func() (int, error) { return 5, nil }, 5, "exit 5", time.Second, true},
		{"exit readable, revoked", "revoked", func() (int, error) { return 5, nil }, 1, "exit unknown", time.Second, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			w, by := shellDockerWorld(t)
			var read atomic.Bool
			client, server := net.Pipe()
			t.Cleanup(func() { _ = server.Close() })
			s := &shellRun{o: w.orch, by: by, meta: pwMeta, nodeID: "w1", nodeName: "w1", id: "e1", name: "stackr-shell-e1",
				start: time.Now(), conn: client, exit: func() (int, error) { read.Store(true); return c.exit() },
				closed: make(chan string, 1), done: make(chan struct{})}
			began := time.Now()
			code := s.Finish(c.reason)
			if el := time.Since(began); el > c.maxWait {
				t.Errorf("Finish took %v, want at most %v", el, c.maxWait)
			}
			if code != c.code || read.Load() != c.read {
				t.Errorf("code = %d, read = %v; want %d, %v", code, read.Load(), c.code, c.read)
			}
			if callCount(w, "StopRemove", "stackr-shell-e1") != 1 || closeRows(t, w, c.row) != 1 {
				t.Errorf("helper removal or close row %q missing", c.row)
			}
		})
	}
}

// A ctx cancelled inside the recheck (the client leaves) leaves no helper, and
// the opened row is paired with a close row, no refused row, no session.
// Fails first: NodeShell does not cut the shell off a cancelled ctx (behaviour).
func TestNodeShellCancelInRecheckLeavesNothing(t *testing.T) {
	t.Parallel()
	w, by := shellDockerWorld(t)
	ctx, cancel := context.WithCancel(context.Background())
	tk, err := w.orch.NodeShellTicket(context.Background(), by, "sess-1", "w1", adminPW, pwMeta)
	must(t, err)
	sess, err := w.orch.NodeShell(ctx, by, "sess-1", "w1", tk, pwMeta, io.Discard, func() error { cancel(); return nil })
	if err == nil || sess != nil {
		t.Fatalf("sess = %v, err = %v; want no session", sess, err)
	}
	if callCount(w, "StopRemove", "stackr-shell-") != 1 || len(events(t, w, securitylog.NodeShellOpen)) != 1 || closeRows(t, w, ShellClientLeft) != 1 {
		t.Error("the open row is not paired with a close row, or the helper stayed")
	}
	if n := shellRefusedRows(t, w); n != 0 {
		t.Errorf("refused rows = %d, want 0 after the open", n)
	}
}

// A cancelled ctx during the run is the client leaving, whether or not the
// helper ran.
// Fails first: NodeShell reports start failed for a cancelled run (behaviour).
func TestNodeShellCancelledRunIsClientLeft(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	w, by := shellDockerWorld(t, installPanel(), withSetup(func(o *Orchestrator) {
		o.dh.image = func(context.Context) (string, error) { cancel(); return "stackr:v1", nil }
	}))
	w.fake.Err = map[string]error{"Run": errors.New("daemon says no")}
	tk, err := w.orch.NodeShellTicket(context.Background(), by, "sess-1", "w1", adminPW, pwMeta)
	must(t, err)
	_, err = w.orch.NodeShell(ctx, by, "sess-1", "w1", tk, pwMeta, io.Discard, nil)
	if !refusedAs(err, ShellClientLeft) {
		t.Fatalf("err = %v, want reason %q", err, ShellClientLeft)
	}
}

// A pull cut short by the client leaves nothing and writes a refused row.
// Fails first: NodeShell does not exist yet (compile error).
func TestNodeShellClientLeavesDuringPull(t *testing.T) {
	t.Parallel()
	w, by := shellDockerWorld(t, installPanel())
	w.fake.PullFor = time.Minute
	ctx, cancel := context.WithCancel(context.Background())
	steer(w).pull = cancel // the client leaves with the pull under way
	tk, err := w.orch.NodeShellTicket(context.Background(), by, "sess-1", "w1", adminPW, pwMeta)
	must(t, err)
	_, err = w.orch.NodeShell(ctx, by, "sess-1", "w1", tk, pwMeta, io.Discard, nil)
	if err == nil || !refusedAs(err, ShellClientLeft) {
		t.Fatalf("err = %v, want reason %q", err, ShellClientLeft)
	}
	if callCount(w, "Run", "") != 0 || len(w.fake.Containers) != 0 {
		t.Error("a helper was started after the client left")
	}
}

// Regression: an org owner who aims the tile terminal or logs at the helper
// (by id or name) is refused. Change nothing in the tile code.
// Fails first: NodeShell does not exist yet (compile error).
func TestNodeShellTileCannotReachTheHelper(t *testing.T) {
	t.Parallel()
	w, _ := shellDockerWorld(t)
	ctx := context.Background()
	tl := w.envTile(t, w.env, "api", "X")
	helper := docker.Container{ID: "c-helper", Name: "stackr-shell-h1", State: "running",
		Labels: map[string]string{installspec.LabelRole: "node-shell", docker.LabelSystem: "node-shell", "stackr.shell-id": "h1"}}
	w.fake.Containers = append(w.fake.Containers, helper)
	for _, ref := range []string{helper.ID, helper.Name} {
		if _, _, _, err := w.orch.Shell(ctx, "u", tl.ID, ref, ""); err == nil || !strings.Contains(err.Error(), "cannot be") {
			t.Errorf("Shell(%q) = %v, want refused", ref, err)
		}
		if _, err := w.orch.Logs(ctx, tl.ID, ref, 10); err == nil || !strings.Contains(err.Error(), "system container") {
			t.Errorf("Logs(%q) = %v, want refused", ref, err)
		}
	}
}

// A password change between the ticket and the socket holds the shell too.
func TestNodeShellHeldAfterTheTicket(t *testing.T) {
	t.Parallel()
	w, by := shellWorld(t)
	ctx := context.Background()
	tk, err := w.orch.NodeShellTicket(ctx, by, "sess-1", "w1", adminPW, pwMeta)
	must(t, err)
	must(t, w.orch.SetPassword(ctx, by.User.ID, adminPW))
	_, err = w.orch.NodeShell(ctx, by, "sess-1", "w1", tk, pwMeta, io.Discard, func() error { return nil })
	if !refusedAs(err, ShellCoolingOff) {
		t.Fatalf("err = %v, want cooling off", err)
	}
	if n := len(events(t, w, securitylog.NodeShellOpen)); n != 0 {
		t.Errorf("%d open rows, want none", n)
	}
}

// The pump closes the socket before Finish, and a hang up that stalls on the
// Docker line must not hold the helper's removal: Close returns at once and
// Finish removes the helper.
// Fails first: Close waits on the hang up (the socket is not wrapped yet).
func TestNodeShellHangUpDoesNotHoldTheRemoval(t *testing.T) {
	t.Parallel()
	w, by := shellDockerWorld(t)
	f := steer(w)
	conn := &blockingConn{onClose: func() {}, entered: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(func() { close(conn.release) })
	f.tty = func(context.Context) (io.ReadWriteCloser, func(uint, uint) error, func() (int, error), error) {
		return conn, func(uint, uint) error { return nil }, func() (int, error) { return 0, nil }, nil
	}
	sess, err := openShell(t, w, by, "w1", nil, nil)
	must(t, err)
	closed := make(chan struct{})
	go func() { _ = sess.Conn.Close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("Close waited on the hang up")
	}
	finished := make(chan struct{})
	go func() { sess.Finish("revoked"); close(finished) }()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("Finish waited on the hang up")
	}
	if n := callCount(w, "StopRemove", "stackr-shell-"); n != 1 {
		t.Errorf("StopRemove = %d, want 1", n)
	}
}
