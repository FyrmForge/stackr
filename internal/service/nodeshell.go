package service

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/FyrmForge/stackr/internal/installspec"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// A node shell is a helper in the host's namespaces; its heartbeat keeps it alive.

const (
	shellRole     = "node-shell"
	labelShellID  = "stackr.shell-id"
	shellPrefix   = "stackr-shell-"
	shellBeatFile = "/tmp/stackr-shell-beat"
	shellDevImage = "stackr-node-shell:dev"
	shellLife     = 8 * time.Hour
	shellMisses   = 3                // touches failed in a row = a dead line
	shellExitWait = 2 * time.Second  // reading the exit code of a shell that ended itself
	shellRetry    = 10 * time.Second // between the tries at a helper that will not come off
	// The helper rm's the beat file every 5 seconds: a miss is a round the panel
	// did not touch it (every 30 seconds). 18 misses in a row stop it, up to 100
	// seconds after the last touch, and 5760 rounds is the 8 hour life.
	shellBeatLoop = `touch ` + shellBeatFile + `; missed=0; rounds=0; while [ $rounds -lt 5760 ] && [ $missed -lt 18 ]; do rounds=$((rounds+1)); if rm ` + shellBeatFile + ` 2>/dev/null; then missed=0; else missed=$((missed+1)); fi; sleep 5; done`
)

// Refusal and end reasons, as the security log shows them.
const (
	ShellLink         = "link expired"
	ShellStartFailed  = "start failed"
	ShellImageFailed  = "image failed"
	ShellLogFailed    = "log failed"
	ShellClientLeft   = "client gone"
	ShellAccessEnded  = "access refused"
	ShellPanelRestart = "panel restart"
	ShellMaxTime      = "max time"
	ShellUnreadable   = "setting not readable"
	ShellUnreachable  = "node unreachable"
	ShellPanic        = "panel error"
	ShellLineLost     = "line lost" // "exit" with no exit code to read
	// ShellExited is passed when the shell ended by itself (exit code readable).
	ShellExited = "exit"
)

// shellCmd joins the host's other namespaces: the helper already shares its pids.
var shellCmd = []string{"nsenter", "-t", "1", "-m", "-u", "-i", "-n", "--",
	"/usr/bin/env", "-i", "HOME=/root", "TERM=xterm-256color", "/bin/sh", "-l", "-c",
	`cd "$HOME" 2>/dev/null || cd /; command -v bash >/dev/null 2>&1 && exec bash -l; exec sh -l`}

// shellPace is how often an open shell is checked; zero means defaultPace (tests shorten it).
type shellPace struct{ beat, exec, check, max, grace, sweep, start, attach, retry, db time.Duration }

// sweep, start and attach bound a Docker line that accepts and then says
// nothing; the image pull has its own budget. db bounds one audit write or
// settings read, which a panel backup can hold up.
var defaultPace = shellPace{beat: 30 * time.Second, exec: 10 * time.Second, check: 10 * time.Second, max: shellLife, grace: 10 * time.Second,
	sweep: 10 * time.Second, start: time.Minute, attach: 15 * time.Second, retry: shellRetry, db: 10 * time.Second}

// shellSet holds the ids this panel is starting or has open; the sweep skips them.
type shellSet struct {
	sync.Map
	pace shellPace
}

func (s *shellSet) timing() shellPace {
	p, d := s.pace, defaultPace
	return shellPace{
		beat: cmp.Or(p.beat, d.beat), exec: cmp.Or(p.exec, d.exec), check: cmp.Or(p.check, d.check), max: cmp.Or(p.max, d.max), grace: cmp.Or(p.grace, d.grace),
		sweep: cmp.Or(p.sweep, d.sweep), start: cmp.Or(p.start, d.start), attach: cmp.Or(p.attach, d.attach),
		retry: cmp.Or(p.retry, d.retry), db: cmp.Or(p.db, d.db),
	}
}

// NodeShellSession is an open shell; Closed gets one reason when the panel ends it.
type NodeShellSession struct {
	Conn   io.ReadWriteCloser
	Resize func(cols, rows uint) error
	Finish func(reason string) int
	Closed <-chan string
}

type shellRun struct {
	o                *Orchestrator
	by               *Principal
	meta             RequestMeta
	nodeID, nodeName string
	id, name         string
	start            time.Time
	conn             *hangUp
	exit             func() (int, error)
	closed           chan string
	done             chan struct{}
	once             sync.Once
	code             int
}

// NodeShell starts a root shell for a ticket from NodeShellTicket. recheck (the
// access check) and progress are required. A refusal writes one refused row;
// a started shell gets its close row from Finish.
func (o *Orchestrator) NodeShell(ctx context.Context, by *Principal, sessionID, nodeID, ticket string, meta RequestMeta, progress io.Writer, recheck func() error) (*NodeShellSession, error) {
	if by == nil || by.KeyID != "" || sessionID == "" {
		return nil, errs.ErrRefused
	}
	p := o.shellLive.timing()
	// each read gets its own short ctx: why() below reads the request's
	nctx, nstop := context.WithTimeout(ctx, p.db)
	n, err := o.store.Nodes.Get(nctx, nodeID)
	nstop()
	if err != nil {
		return nil, err
	}
	if err := o.takeTicket(ticket, sessionID, by.User.ID, nodeID); err != nil {
		return nil, o.refuse(ctx, by, nodeID, n.Name, ShellLink, meta, err)
	}
	gone := errs.Refused{Msg: "The shell was cancelled."}
	// past the ticket, a ctx that ended overrides the step's own reason: a plain
	// cancel is the panel stopping or else the client leaving, any other cause
	// is the panel taking access
	why := func(reason string, err error) (string, error) {
		if ctx.Err() == nil {
			return reason, err
		}
		c := context.Cause(ctx)
		if !errors.Is(c, context.Canceled) {
			return ShellAccessEnded, c
		}
		if strings.HasPrefix(c.Error(), ShellPanelRestart) { // stream.ErrStopped, not importable here
			return ShellPanelRestart, gone
		}
		select {
		case <-o.stopNodes:
			return ShellPanelRestart, gone
		default:
		}
		return ShellClientLeft, gone
	}
	refused := func(reason string, err error) error {
		reason, err = why(reason, err)
		return o.refuse(ctx, by, nodeID, n.Name, reason, meta, err)
	}
	r, err := o.shellRefusal(ctx, by.User.ID, nodeID)
	switch {
	case err != nil:
		slog.Error("node shell: checks", "node", n.Name, "err", err.Error())
		return nil, refused(ShellStartFailed, errs.Refused{Msg: "The shell could not start on this node."})
	case r.Reason != "":
		return nil, refused(r.Reason, r.Err)
	}
	o.sweepShells(ctx, nodeID)

	var b [8]byte
	_, _ = rand.Read(b[:])
	id := hex.EncodeToString(b[:])
	s := &shellRun{o: o, by: by, meta: meta, nodeID: nodeID, nodeName: n.Name, id: id, name: shellPrefix + id,
		closed: make(chan string, 1), done: make(chan struct{})}
	o.shellLive.Store(id, true)
	handed := false // true once the shell is past its own cleanup
	defer func() {
		switch {
		case handed:
		case s.start.IsZero(): // no opened row yet
			s.remove()
		default: // a panic on the way out; the pump recovers it
			s.Finish(ShellPanic)
		}
	}()

	ran := false // false = the image is what failed
	run := func(ref string) error {
		rctx, stop := context.WithTimeout(docker.WithNode(ctx, nodeID), p.start)
		defer stop()
		_, err := o.docker.Run(rctx, docker.ContainerSpec{
			Name: s.name, Image: ref, Entrypoint: []string{"sh", "-c", shellBeatLoop}, Restart: "no",
			Labels:     map[string]string{installspec.LabelRole: shellRole, docker.LabelSystem: shellRole, labelShellID: id},
			Privileged: true, PidHost: true, DisableNetwork: true,
		})
		ran = !errors.Is(err, docker.ErrNotFound)
		return err
	}
	var imgErr error
	cctx, cstop := context.WithTimeout(ctx, p.db)
	ctl, cerr := o.controllerID(cctx)
	cstop()
	switch {
	case !o.cfg.installedPanel():
		imgErr = run(shellDevImage)
	case cerr != nil:
		imgErr = cerr
	case ctl == nodeID: // the controller runs its own image: no registry
		ictx, stop := context.WithTimeout(ctx, p.start)
		ref, err := o.controllerStackrImage(ictx)
		stop()
		if err != nil {
			imgErr = err
		} else {
			imgErr = run(ref)
		}
	default:
		imgErr = o.dh.withImage(ctx, nodeID, progress, func(_ context.Context, ref string) error { return run(ref) })
	}
	if imgErr = cmp.Or(imgErr, ctx.Err()); imgErr != nil {
		reason, msg := ShellStartFailed, "The shell could not start on this node."
		if !ran {
			reason, msg = ShellImageFailed, "The shell image could not be fetched. Try again."
		}
		reason, err := why(reason, errs.Refused{Msg: msg})
		slog.Error("node shell: "+reason, "node", n.Name, "err", imgErr.Error())
		return nil, o.refuse(ctx, by, nodeID, n.Name, reason, meta, err)
	}

	if err := o.shellRow(ctx, securitylog.NodeShellOpen, by, nodeID, id+", "+n.Name, meta); err != nil {
		slog.Error("audit", "action", securitylog.NodeShellOpen, "error", err.Error())
		reason, werr := why(ShellLogFailed, errs.Refused{Msg: "The shell could not be logged, so nothing started."})
		s.remove()
		handed = true
		if errors.Is(err, context.DeadlineExceeded) { // the log is held: a second row would wait as long
			return nil, ShellRefusal{Reason: reason, Err: werr}
		}
		return nil, o.refuse(ctx, by, nodeID, n.Name, reason, meta, werr)
	}
	s.start = time.Now()
	// past the opened row, every end writes a close row
	closeAs := func(reason string, err error) (*NodeShellSession, error) {
		s.Finish(reason)
		handed = true
		return nil, err
	}
	abort := func(reason string, err error) (*NodeShellSession, error) { return closeAs(why(reason, err)) }
	// a refusal stands even when it also ended the ctx
	if err := recheck(); err != nil {
		if errors.Is(err, context.Canceled) {
			return abort(ShellClientLeft, gone)
		}
		return closeAs(ShellAccessEnded, err)
	}
	// the pull can take minutes: the switch and the hold may have changed
	r, err = o.shellRefusal(ctx, by.User.ID, nodeID)
	switch {
	case err != nil:
		return abort(ShellStartFailed, err)
	case r.Reason != "":
		return abort(r.Reason, r) // the close row carries the reason
	}
	actx, stop := context.WithTimeout(docker.WithNode(ctx, nodeID), p.attach)
	defer stop()
	conn, resize, exit, err := o.attachShell(actx, s.name)
	if err != nil {
		slog.Error("node shell: exec", "node", n.Name, "err", err.Error())
		return abort(ShellStartFailed, ShellRefusal{Reason: ShellStartFailed, Err: errs.Refused{Msg: "The shell could not start on this node."}})
	}
	s.conn, s.exit = &hangUp{ReadWriteCloser: conn, closed: s.closed}, exit
	handed = true
	o.detach(ctx, func(c context.Context) { s.watch(c, p) })
	return &NodeShellSession{Conn: s.conn, Resize: s.conn.resizer(resize), Finish: s.Finish, Closed: s.closed}, nil
}

// hangUp is the shell's socket. The pump closes it before Finish, and a Docker
// line slow to close must not hold the helper's removal: Close starts the close,
// once, and returns. No signal goes to the shell, the removal ends it.
// A panic in Read, Write or Resize is offered on closed before the call returns,
// so the pump ends the shell as a panel error and not as a lost line.
type hangUp struct {
	io.ReadWriteCloser
	closed chan<- string
	once   sync.Once
}

func (h *hangUp) panicked() error {
	select {
	case h.closed <- ShellPanic:
	default:
	}
	return errors.New(ShellPanic)
}

func (h *hangUp) Read(b []byte) (n int, err error) {
	defer shellCaught(func() { n, err = 0, h.panicked() })
	return h.ReadWriteCloser.Read(b)
}

func (h *hangUp) Write(b []byte) (n int, err error) {
	defer shellCaught(func() { n, err = 0, h.panicked() })
	return h.ReadWriteCloser.Write(b)
}

func (h *hangUp) resizer(resize func(cols, rows uint) error) func(cols, rows uint) error {
	return func(cols, rows uint) (err error) {
		defer shellCaught(func() { err = h.panicked() })
		return resize(cols, rows)
	}
}

func (h *hangUp) Close() error {
	h.once.Do(func() {
		go func() {
			defer shellCaught(nil)
			_ = h.ReadWriteCloser.Close()
		}()
	})
	return nil
}

// shellCaught keeps a panic in a shell's goroutine, which no echo Recover
// covers, from ending the panel; then ends that shell. Defer the call itself:
// wrapped in another func, recover sees nothing.
func shellCaught(then func()) {
	if r := recover(); r != nil {
		slog.Error("node shell: panic", "panic", r)
		if then != nil {
			then()
		}
	}
}

// broke ends a shell whose own goroutine panicked.
func (s *shellRun) broke() {
	select {
	case s.closed <- ShellPanic:
	default:
	}
	s.Finish(ShellPanic)
}

// attachShell is ExecTTY held to ctx even when the line ignores it; a shell
// that arrives late is closed. The conn does not depend on ctx afterwards.
func (o *Orchestrator) attachShell(ctx context.Context, name string) (io.ReadWriteCloser, func(cols, rows uint) error, func() (int, error), error) {
	type tty struct {
		conn   io.ReadWriteCloser
		resize func(cols, rows uint) error
		exit   func() (int, error)
		err    error
	}
	got := make(chan tty, 1)
	go func() {
		t := tty{err: errors.New("exec panicked")}
		defer func() { got <- t }()
		defer shellCaught(nil)
		t.conn, t.resize, t.exit, t.err = o.docker.ExecTTY(docker.WithoutHangUp(ctx), name, shellCmd)
	}()
	select {
	case t := <-got:
		// one that made it as ctx ended may already be closed under us
		if t.err != nil || ctx.Err() == nil {
			return t.conn, t.resize, t.exit, t.err
		}
		got <- t
	case <-ctx.Done():
	}
	go func() {
		defer shellCaught(nil)
		if t := <-got; t.err == nil {
			_ = t.conn.Close()
		}
	}()
	return nil, nil, nil, ctx.Err()
}

// shellRemove force removes a helper, bounded, and says whether it is gone. A
// shell's own cleanup passes a ctx cut loose from the request; a sweep passes its own.
func (o *Orchestrator) shellRemove(ctx context.Context, nodeID, ref, id string) (gone bool) {
	defer o.shellLive.Delete(id)
	defer shellCaught(nil) // a removal that panicked is not gone
	ctx, cancel := context.WithTimeout(docker.WithNode(ctx, nodeID), diskCleanWait)
	defer cancel()
	err := o.docker.StopRemove(docker.WithForceRemoval(ctx), ref)
	if err != nil && !errors.Is(err, docker.ErrNotFound) {
		slog.Error("node shell: helper not removed", "container", ref, "err", err.Error())
		return false
	}
	return true
}

// remove takes the helper off, and keeps trying in the background when it will
// not go. It says whether the first try worked.
func (s *shellRun) remove() bool {
	gone := s.o.shellRemove(context.Background(), s.nodeID, s.name, s.id)
	if !gone {
		s.o.detach(context.Background(), s.retryRemove)
	}
	return gone
}

// retryRemove tries a helper's removal again, three times, until it is gone or
// the panel stops.
func (s *shellRun) retryRemove(ctx context.Context) {
	p := s.o.shellLive.timing()
	for range 3 {
		select {
		case <-ctx.Done():
			return
		case <-time.After(p.retry):
		}
		if s.o.shellRemove(ctx, s.nodeID, s.name, s.id) {
			return
		}
	}
}

// sweepShells removes the node's shell helpers this panel does not hold.
func (o *Orchestrator) sweepShells(ctx context.Context, nodeID string) {
	defer shellCaught(nil) // boot and a connecting worker run this detached
	ctx, cancel := context.WithTimeout(ctx, o.shellLive.timing().sweep)
	defer cancel()
	cs, err := o.docker.List(docker.WithNode(ctx, nodeID), map[string]string{installspec.LabelRole: shellRole})
	if err != nil {
		slog.Warn("node shell: sweep skipped", "node", nodeID, "err", err.Error())
		return
	}
	for _, c := range cs {
		id := c.Labels[labelShellID]
		if _, live := o.shellLive.Load(id); !live {
			o.shellRemove(ctx, nodeID, c.ID, id)
		}
	}
}

// reconcileShells closes, with exit unknown, every shell the last panel left open. Log only.
func (o *Orchestrator) reconcileShells(ctx context.Context) error {
	log := securitylog.New(o.store.SecurityEvents)
	opens, err := log.List(ctx, securitylog.Filter{Action: securitylog.NodeShellOpen})
	if err != nil {
		return err
	}
	closes, err := log.List(ctx, securitylog.Filter{Action: securitylog.NodeShellClose})
	if err != nil {
		return err
	}
	ended := map[string]bool{}
	for _, c := range closes {
		id, _, _ := strings.Cut(c.Detail, ", ")
		ended[id] = true
	}
	for _, r := range opens {
		id, name, _ := strings.Cut(r.Detail, ", ")
		if ended[id] {
			continue
		}
		detail := fmt.Sprintf("%s, at most %s, exit unknown, %s, %s", id, time.Since(r.At).Round(time.Second), ShellPanelRestart, name)
		if err := o.store.Tx(ctx, func(tx store.Tx) error {
			return audit(tx).Append(ctx, securitylog.Event{Action: securitylog.NodeShellClose, ActorID: r.ActorID, KeyID: r.KeyID,
				TargetKind: r.TargetKind, TargetID: r.TargetID, Detail: detail, IP: r.IP, UserAgent: r.UserAgent})
		}); err != nil {
			return err
		}
	}
	return nil
}

// Finish ends the shell and returns its exit code (1 when unknown). Safe from any
// goroutine. The exit is read only for ShellExited; the helper goes at once.
func (s *shellRun) Finish(reason string) int {
	s.once.Do(func() {
		took := time.Since(s.start)
		close(s.done)
		s.code = 1
		known := false
		if reason == ShellExited {
			got := make(chan int, 1) // closed without a value when the exec cannot be read
			go func() {
				defer shellCaught(func() { close(got) })
				if c, err := s.exit(); err == nil {
					got <- c
				} else {
					close(got)
				}
			}()
			select {
			case c, ok := <-got:
				if ok {
					s.code, known = c, true
				}
			case <-time.After(shellExitWait):
			}
			if !known {
				reason = ShellLineLost
			}
		}
		if s.conn != nil { // nil when the shell never attached
			_ = s.conn.Close() // a hangUp: returns at once
		}
		// a slow cleanup must not cost a normal exit its code: the pump gives
		// up on Finish at 5 seconds. Close still waits for the job.
		cleaned := make(chan struct{})
		s.o.detach(context.Background(), func(context.Context) { // not cut by the panel stopping
			defer close(cleaned)
			defer shellCaught(nil)
			gone := s.remove()
			s.o.shellEnded(s, reason, took, known, gone)
		})
		select {
		case <-cleaned:
		case <-time.After(shellExitWait):
		}
	})
	return s.code
}

// shellEnded writes the close row for the opened row.
func (o *Orchestrator) shellEnded(s *shellRun, reason string, took time.Duration, known, gone bool) {
	exit := "exit unknown"
	if known {
		exit = fmt.Sprintf("exit %d", s.code)
	}
	detail := fmt.Sprintf("%s, %s, %s, %s, %s", s.id, took.Round(time.Second), exit, reason, s.nodeName)
	if !gone {
		detail += ", helper not removed"
	}
	for range 2 { // a backup may let go between the tries
		err := o.shellRow(context.Background(), securitylog.NodeShellClose, s.by, s.nodeID, detail, s.meta)
		if err == nil {
			return
		}
		slog.Error("audit", "action", securitylog.NodeShellClose, "error", err.Error())
	}
}

// touch is one heartbeat; it says on done whether the helper got it in time.
// A Docker call that ignores its deadline is left behind: three misses in a row
// end the shell, so a dead line strands at most three.
func (s *shellRun) touch(ctx context.Context, wait time.Duration, done chan<- bool) {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	got := make(chan bool, 1)
	go func() {
		defer shellCaught(s.broke)
		_, err := s.o.docker.Exec(docker.WithNode(ctx, s.nodeID), s.name, []string{"touch", shellBeatFile})
		if err != nil {
			slog.Warn("node shell: heartbeat", "container", s.name, "err", err.Error())
		}
		got <- err == nil
	}()
	select {
	case ok := <-got:
		done <- ok && ctx.Err() == nil
	case <-ctx.Done():
		done <- false
	}
}

// watch heartbeats, checks the switch and the cap, and ends the shell when the panel stops.
func (s *shellRun) watch(ctx context.Context, p shellPace) {
	defer shellCaught(s.broke)
	beat := time.NewTicker(p.beat)
	defer beat.Stop()
	check := time.NewTicker(p.check)
	defer check.Stop()
	limit := time.NewTimer(p.max)
	defer limit.Stop()
	checkC, limitC := check.C, limit.C
	var grace <-chan time.Time
	var why string
	bad := 0
	// shut offers the reason once and gives the handler grace to Finish.
	shut := func(reason string) {
		if why != "" {
			return
		}
		select {
		case s.closed <- reason:
		default:
		}
		why, grace = reason, time.After(p.grace)
		checkC, limitC = nil, nil
	}
	// only this goroutine counts: the touch sends its result back, always
	// before the next beat (p.exec is shorter than p.beat)
	touched := make(chan bool, 1)
	missed := 0
	for {
		select {
		case <-s.done:
			// Close waits for watch: hold on until Finish has handed its
			// cleanup to a job Close counts
			s.once.Do(func() {})
			return
		case <-ctx.Done():
			shut(ShellPanelRestart)
			s.Finish(ShellPanelRestart)
			return
		case <-grace:
			s.Finish(why)
			return
		case ok := <-touched:
			if ok {
				missed = 0
			} else if missed++; missed >= shellMisses {
				shut(ShellUnreachable)
			}
		case <-beat.C:
			go s.touch(ctx, p.exec, touched)
		case <-checkC:
			// o.reads: a panel backup holds the main connection for its whole run
			rctx, stop := context.WithTimeout(ctx, p.db)
			on, err := s.o.reads.settings.Get(rctx, "node_shell")
			stop()
			switch {
			case err != nil && ctx.Err() != nil: // the panel is stopping, not a bad read
			case err != nil:
				if bad++; bad >= 2 {
					shut(ShellUnreadable)
				}
			case !nodeShellOn(on):
				shut(ShellOff)
			default:
				bad = 0
			}
		case <-limitC:
			shut(ShellMaxTime)
		}
	}
}
