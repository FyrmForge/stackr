package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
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
	labelShellEnd = "stackr.shell-deadline"
	shellPrefix   = "stackr-shell-"
	shellBeatFile = "/tmp/stackr-shell-beat"
	shellDevImage = "stackr-node-shell:dev"
	shellLife     = 8 * time.Hour
	shellSlack    = 10 * time.Minute // a helper's deadline label sits this far past its life
	shellLogBack  = 9 * time.Hour
	shellExecWait = 10 * time.Second // one heartbeat touch
	shellExitWait = 2 * time.Second  // reading the exit code of a shell that ended itself
	shellBeatLoop = `touch ` + shellBeatFile + `; end=$(( $(date +%s) + 28800 )); while [ $(date +%s) -lt $end ] && [ $(( $(date +%s) - $(stat -c %Y ` + shellBeatFile + `) )) -le 90 ]; do sleep 5; done`
)

// Refusal and end reasons, as the security log shows them.
const (
	ShellLink         = "link expired"
	ShellStartFailed  = "start failed"
	ShellImageFailed  = "image failed"
	ShellLogFailed    = "log failed"
	ShellClientLeft   = "client left"
	ShellAccessEnded  = "access refused"
	ShellPanelRestart = "panel restart"
	ShellMaxTime      = "max time"
	// ShellExited is passed when the shell ended by itself (exit code readable).
	ShellExited = "exit"
)

// shellCmd joins the host namespaces but not its pids, so ExecTTY sees the shell pid.
var shellCmd = []string{"nsenter", "-t", "1", "-m", "-u", "-i", "-n", "--",
	"/usr/bin/env", "-i", "HOME=/root", "TERM=xterm-256color", "/bin/sh", "-l", "-c",
	`cd "$HOME" 2>/dev/null || cd /; command -v bash >/dev/null 2>&1 && exec bash -l; exec sh -l`}

// shellPace is how often an open shell is checked; zero means defaultPace (tests shorten it).
type shellPace struct{ beat, check, max, grace time.Duration }

var defaultPace = shellPace{beat: 30 * time.Second, check: 10 * time.Second, max: shellLife, grace: 10 * time.Second}

// shellSet holds the ids this panel is starting or has open; the sweep skips them.
type shellSet struct {
	sync.Map
	pace shellPace
}

func (s *shellSet) timing() shellPace {
	if s.pace == (shellPace{}) {
		return defaultPace
	}
	return s.pace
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
	conn             io.ReadWriteCloser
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
	n, err := o.store.Nodes.Get(ctx, nodeID)
	if err != nil {
		return nil, err
	}
	if err := o.takeTicket(ticket, sessionID, by.User.ID, nodeID); err != nil {
		return nil, o.refuse(ctx, by, nodeID, n.Name, ShellLink, meta, err)
	}
	on, err := o.settings.Get(ctx, "node_shell")
	if err != nil {
		return nil, err
	}
	if !nodeShellOn(on) {
		return nil, o.refuse(ctx, by, nodeID, n.Name, ShellOff, meta, errs.Conflict{Msg: "Node shells are off."})
	}
	var down *NodeDownError
	if err := o.nodeUp(ctx, nodeID); errors.As(err, &down) {
		return nil, o.refuse(ctx, by, nodeID, n.Name, ShellOffline, meta, errs.Conflict{Msg: "The node is offline."})
	} else if err != nil {
		return nil, err
	}
	if err := o.gate(ctx, nodeID, true); err != nil {
		return nil, o.refuse(ctx, by, nodeID, n.Name, ShellTooOld, meta, err)
	}
	o.sweepShells(ctx, nodeID)

	var b [8]byte
	_, _ = rand.Read(b[:])
	id := hex.EncodeToString(b[:])
	s := &shellRun{o: o, by: by, meta: meta, nodeID: nodeID, nodeName: n.Name, id: id, name: shellPrefix + id,
		start: time.Now(), closed: make(chan string, 1), done: make(chan struct{})}
	o.shellLive.Store(id, true)
	handed := false // true once the shell is past its own cleanup
	defer func() {
		if !handed {
			o.shellRemove(nodeID, s.name, id)
		}
	}()

	deadline := strconv.FormatInt(time.Now().Add(shellLife+shellSlack).Unix(), 10)
	ran := false
	run := func(ref string) error {
		ran = true
		_, err := o.docker.Run(docker.WithNode(ctx, nodeID), docker.ContainerSpec{
			Name: s.name, Image: ref, Entrypoint: []string{"sh", "-c", shellBeatLoop}, Restart: "no",
			Labels:     map[string]string{installspec.LabelRole: shellRole, docker.LabelSystem: shellRole, labelShellID: id, labelShellEnd: deadline},
			Privileged: true, PidHost: true, DisableNetwork: true,
		})
		return err
	}
	var imgErr error
	switch ctl, cerr := o.controllerID(ctx); {
	case !o.cfg.installedPanel():
		imgErr = run(shellDevImage)
	case cerr != nil:
		imgErr = cerr
	case ctl == nodeID: // the controller runs its own image: no registry
		if ref, err := o.controllerStackrImage(ctx); err != nil {
			imgErr = err
		} else {
			imgErr = run(ref)
		}
	default:
		imgErr = o.dh.withImage(ctx, nodeID, progress, func(_ context.Context, ref string) error { return run(ref) })
	}
	if imgErr != nil {
		reason, msg := ShellStartFailed, "The shell could not start on this node."
		if !ran {
			reason, msg = ShellImageFailed, "The shell image could not be fetched. Try again."
		}
		if ctx.Err() != nil {
			reason, msg = ShellClientLeft, "The shell was cancelled."
		}
		slog.Error("node shell: "+reason, "node", n.Name, "err", imgErr.Error())
		return nil, o.refuse(ctx, by, nodeID, n.Name, reason, meta, errs.Refused{Msg: msg})
	}

	if err := o.shellRow(ctx, securitylog.NodeShellOpen, by, nodeID, id+", "+n.Name, meta); err != nil {
		slog.Error("audit", "action", securitylog.NodeShellOpen, "error", err.Error())
		return nil, o.refuse(ctx, by, nodeID, n.Name, ShellLogFailed, meta, errs.Refused{Msg: "The shell could not be logged, so nothing started."})
	}
	// past the opened row, every end writes a close row
	abort := func(reason string, err error) (*NodeShellSession, error) {
		o.shellRemove(nodeID, s.name, id)
		o.shellEnded(s, reason, 1, false)
		handed = true
		return nil, err
	}
	if err := recheck(); err != nil {
		return abort(ShellAccessEnded, err)
	}
	// a cancelled ctx is a dead client; the pid read must not hang on it
	conn, resize, exit, err := o.docker.ExecTTY(docker.WithNode(ctx, nodeID), s.name, shellCmd)
	if err != nil {
		slog.Error("node shell: exec", "node", n.Name, "err", err.Error())
		rerr := o.refuse(ctx, by, nodeID, n.Name, ShellStartFailed, meta, errs.Refused{Msg: "The shell could not start on this node."})
		return abort(ShellStartFailed, rerr)
	}
	if ctx.Err() != nil {
		go func() { _ = conn.Close() }()
		return abort(ShellClientLeft, errs.Refused{Msg: "The shell was cancelled."})
	}
	s.conn, s.exit = conn, exit
	handed = true
	p := o.shellLive.timing()
	o.detach(ctx, func(c context.Context) { s.watch(c, p) })
	return &NodeShellSession{Conn: conn, Resize: resize, Finish: s.Finish, Closed: s.closed}, nil
}

// shellRemove force removes a helper, bounded and cut loose from the request.
func (o *Orchestrator) shellRemove(nodeID, ref, id string) {
	ctx, cancel := context.WithTimeout(docker.WithNode(context.Background(), nodeID), diskCleanWait)
	defer cancel()
	if err := o.docker.StopRemove(docker.WithForceRemoval(ctx), ref); err != nil && !errors.Is(err, docker.ErrNotFound) {
		slog.Error("node shell: helper not removed", "container", ref, "err", err.Error())
	}
	o.shellLive.Delete(id)
}

// sweepShells removes the node's shell helpers this panel does not hold.
func (o *Orchestrator) sweepShells(ctx context.Context, nodeID string) {
	cs, err := o.docker.List(docker.WithNode(ctx, nodeID), map[string]string{installspec.LabelRole: shellRole})
	if err != nil {
		slog.Warn("node shell: sweep skipped", "node", nodeID, "err", err.Error())
		return
	}
	for _, c := range cs {
		id := c.Labels[labelShellID]
		if _, live := o.shellLive.Load(id); !live {
			o.shellRemove(nodeID, c.ID, id)
		}
	}
}

// reconcileShells closes, with exit unknown, every shell the last panel left open. Log only.
func (o *Orchestrator) reconcileShells(ctx context.Context) error {
	log := securitylog.New(o.store.SecurityEvents)
	since := time.Now().Add(-shellLogBack)
	opens, err := log.List(ctx, securitylog.Filter{Action: securitylog.NodeShellOpen, Since: since})
	if err != nil {
		return err
	}
	closes, err := log.List(ctx, securitylog.Filter{Action: securitylog.NodeShellClose, Since: since})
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
		detail := fmt.Sprintf("%s, %s, exit unknown, %s, %s", id, time.Since(r.At).Round(time.Second), ShellPanelRestart, name)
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
// goroutine. The exit is read only for ShellExited; the helper goes at once; the
// socket closes in its own goroutine.
func (s *shellRun) Finish(reason string) int {
	s.once.Do(func() {
		close(s.done)
		code, known := 1, false
		if reason == ShellExited {
			got := make(chan int, 1) // closed without a value when the exec cannot be read
			go func() {
				if c, err := s.exit(); err == nil {
					got <- c
				} else {
					close(got)
				}
			}()
			select {
			case c, ok := <-got:
				code, known = c, ok
			case <-time.After(shellExitWait):
			}
		}
		go func() { _ = s.conn.Close() }()
		s.o.shellRemove(s.nodeID, s.name, s.id)
		s.code = code
		s.o.shellEnded(s, reason, code, known)
	})
	return s.code
}

// shellEnded writes the close row for the opened row.
func (o *Orchestrator) shellEnded(s *shellRun, reason string, code int, known bool) {
	exit := "exit unknown"
	if known {
		exit = fmt.Sprintf("exit %d", code)
	}
	detail := fmt.Sprintf("%s, %s, %s, %s, %s", s.id, time.Since(s.start).Round(time.Second), exit, reason, s.nodeName)
	if err := o.shellRow(context.Background(), securitylog.NodeShellClose, s.by, s.nodeID, detail, s.meta); err != nil {
		slog.Error("audit", "action", securitylog.NodeShellClose, "error", err.Error())
	}
}

// watch heartbeats, checks the switch and the cap, and ends the shell when the panel stops.
func (s *shellRun) watch(ctx context.Context, p shellPace) {
	beat := time.NewTicker(p.beat)
	defer beat.Stop()
	check := time.NewTicker(p.check)
	defer check.Stop()
	limit := time.NewTimer(p.max)
	defer limit.Stop()
	var checkC, limitC <-chan time.Time = check.C, limit.C
	var grace <-chan time.Time
	var why string
	touching := make(chan struct{}) // closed when the last touch has returned
	close(touching)
	bad := 0
	// shut offers the reason once and gives the handler grace to Finish.
	shut := func(reason string) {
		select {
		case s.closed <- reason:
		default:
		}
		why, grace = reason, time.After(p.grace)
		checkC, limitC = nil, nil
	}
	for {
		select {
		case <-s.done:
			return
		case <-ctx.Done():
			shut(ShellPanelRestart)
			s.Finish(ShellPanelRestart)
			return
		case <-grace:
			s.Finish(why)
			return
		case <-beat.C:
			select {
			case <-touching: // one touch at a time: a stuck line never stacks them
				touching = make(chan struct{})
				go func(done chan struct{}) {
					defer close(done)
					tctx, cancel := context.WithTimeout(ctx, shellExecWait)
					defer cancel()
					if _, err := s.o.docker.Exec(docker.WithNode(tctx, s.nodeID), s.name, []string{"touch", shellBeatFile}); err != nil {
						slog.Warn("node shell: heartbeat", "container", s.name, "err", err.Error())
					}
				}(touching)
			default:
			}
		case <-checkC:
			on, err := s.o.settings.Get(ctx, "node_shell")
			switch {
			case err != nil:
				if bad++; bad >= 2 {
					shut(ShellOff)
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
