package docker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/pkg/stdcopy"
)

// What an action keeps of its output. The rest is read and dropped, so the
// command never blocks on a full pipe.
const (
	actionStdoutCap = 64 << 10
	actionStderrCap = 8 << 10
)

// ErrOutcomeUnknown: an action failed after its exec was started, so it may
// have run. Ask ExecRunning before trying again.
var ErrOutcomeUnknown = errors.New("docker: action outcome unknown")

// ActionSpec is one bounded command for ExecAction. Env and Stdin may hold
// passwords: they are never printed.
type ActionSpec struct {
	Cmd      []string
	Env      []string
	Stdin    string
	HasStdin bool
	// Started runs with the exec's id before the command starts. An error
	// from it aborts: nothing runs.
	Started func(execID string) error
}

// String leaves out Env and Stdin, which may be secrets.
func (s ActionSpec) String() string {
	return fmt.Sprintf("action %q (env: %d entries, stdin: hidden)", s.Cmd, len(s.Env))
}

// ActionResult is what an action's command did. A non-zero Code is a result,
// not an error.
type ActionResult struct {
	ExecID    string
	Code      int
	Stdout    string
	Stderr    string
	Truncated bool // output past its cap was dropped
}

// capWriter keeps the first max bytes written and drops the rest. It always
// reports the whole write, so the copy keeps draining the command.
type capWriter struct {
	buf       []byte
	max       int
	truncated bool
}

func (c *capWriter) Write(p []byte) (int, error) {
	keep := min(len(p), c.max-len(c.buf))
	c.buf = append(c.buf, p[:keep]...)
	c.truncated = c.truncated || keep < len(p)
	return len(p), nil
}

// ExecAction runs s.Cmd in container id and waits for its exit. Failures
// before the exec starts are plain errors; failures after it started wrap
// ErrOutcomeUnknown.
func (d *Client) ExecAction(ctx context.Context, id string, s ActionSpec) (ActionResult, error) {
	ex, err := d.cli.ContainerExecCreate(ctx, id, container.ExecOptions{
		Cmd:          s.Cmd,
		Env:          s.Env,
		AttachStdin:  s.HasStdin,
		AttachStdout: true,
		AttachStderr: true,
	})
	if err != nil {
		return ActionResult{}, wrap(err)
	}
	res := ActionResult{ExecID: ex.ID}
	if s.Started != nil {
		if err := s.Started(ex.ID); err != nil {
			return res, err
		}
	}
	// The attach is what starts the exec, so a failed attach may have started it.
	att, err := d.cli.ContainerExecAttach(ctx, ex.ID, container.ExecAttachOptions{})
	if err != nil {
		return res, fmt.Errorf("%w: attach: %w", ErrOutcomeUnknown, err)
	}
	defer att.Close()
	// A hijacked connection ignores ctx once attached: ctx's end closes it.
	stop := context.AfterFunc(ctx, att.Close)
	defer stop()
	if s.HasStdin {
		go func() {
			_, _ = io.Copy(att.Conn, strings.NewReader(s.Stdin))
			_ = att.CloseWrite() // EOF on stdin, output stays up
		}()
	}
	var out, errw capWriter
	out.max, errw.max = actionStdoutCap, actionStderrCap
	_, err = stdcopy.StdCopy(&out, &errw, att.Reader)
	res.Stdout, res.Stderr = string(out.buf), string(errw.buf)
	res.Truncated = out.truncated || errw.truncated
	if ctx.Err() != nil { // the close it caused reads as a broken stream
		err = ctx.Err()
	}
	if err != nil {
		return res, fmt.Errorf("%w: output: %w", ErrOutcomeUnknown, err)
	}
	code, err := d.actionExit(ctx, ex.ID)
	if err != nil {
		return res, fmt.Errorf("%w: exit: %w", ErrOutcomeUnknown, err)
	}
	res.Code = code
	return res, nil
}

// actionExit reads the exit code of a finished exec. The daemon can mark it
// finished a beat after the stream ends, so it polls briefly.
func (d *Client) actionExit(ctx context.Context, execID string) (int, error) {
	for range 100 {
		insp, err := d.inspectExec(ctx, execID)
		if err != nil {
			return 0, err
		}
		if !insp.Running {
			return insp.ExitCode, nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return 0, ErrStillRunning
}

// ExecRunning reports whether execID still runs. An exec docker no longer
// knows is not running.
func (d *Client) ExecRunning(ctx context.Context, execID string) (bool, error) {
	insp, err := d.cli.ContainerExecInspect(ctx, execID)
	if cerrdefs.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, wrap(err)
	}
	return insp.Running, nil
}

// ExecExit is execID's exit code. False while it runs, when docker no longer
// knows it, and when it never started (that one reads as exit 0).
func (d *Client) ExecExit(ctx context.Context, execID string) (int, bool, error) {
	insp, err := d.cli.ContainerExecInspect(ctx, execID)
	if cerrdefs.IsNotFound(err) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, wrap(err)
	}
	return insp.ExitCode, !insp.Running && insp.Pid > 0, nil
}
