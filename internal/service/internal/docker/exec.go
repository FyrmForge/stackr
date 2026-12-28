package docker

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/pkg/stdcopy"
)

// Logs is the one-shot tail, stdout and stderr interleaved into one buffer.
func (d *Client) Logs(ctx context.Context, id string, tail int) (string, error) {
	rc, err := d.logs(ctx, id, tail, false)
	if err != nil {
		return "", err
	}
	defer func() { _ = rc.Close() }()
	var buf bytes.Buffer
	_, err = stdcopy.StdCopy(&buf, &buf, rc) // no TTY: frames must be demuxed
	return buf.String(), err
}

func (d *Client) logs(ctx context.Context, id string, tail int, follow bool) (io.ReadCloser, error) {
	opts := container.LogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Follow:     follow,
		Timestamps: follow,
		Tail:       strconv.Itoa(tail),
	}
	if t, ok := LogsSinceFrom(ctx); ok {
		opts.Since = t.UTC().Format(time.RFC3339Nano)
		if tail < 0 {
			opts.Tail = "all"
		}
	}
	// Only the opening is bounded: a node may take the connection and never
	// answer. The body lives on under ctx until it is closed.
	ctx, cancel := context.WithCancel(ctx)
	late := time.AfterFunc(logsOpenWait, cancel)
	rc, err := d.cli.ContainerLogs(ctx, id, opts)
	if !late.Stop() {
		if err == nil {
			_ = rc.Close()
		}
		err = fmt.Errorf("%w: no answer within %s: %w", ErrUnreachable, logsOpenWait, context.DeadlineExceeded)
	}
	if err != nil {
		cancel()
		return nil, wrap(err)
	}
	return &logBody{rc, cancel}, nil
}

// logsOpenWait is how long docker may take to start answering a log read.
const logsOpenWait = 15 * time.Second

type logBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *logBody) Close() error {
	defer b.cancel()
	return b.ReadCloser.Close()
}

// StreamLogs follows with timestamps and emits one line per entry, prefixed
// "O " (stdout) or "E " (stderr). The channel closes when the container stops,
// ctx ends or stop is called.
func (d *Client) StreamLogs(ctx context.Context, id string, tail int) (<-chan string, func(), error) {
	rc, err := d.logs(ctx, id, tail, true)
	if err != nil {
		return nil, nil, err
	}
	outR, outW := io.Pipe()
	errR, errW := io.Pipe()
	go func() {
		_, err := stdcopy.StdCopy(outW, errW, rc)
		_ = outW.CloseWithError(err)
		_ = errW.CloseWithError(err)
	}()
	// a line can be 1 MiB: a follower that stops reading must not hold 64 of them
	ch := make(chan string, 8)
	var wg sync.WaitGroup
	done := make(chan struct{})
	scan := func(r io.Reader, mark string) {
		defer wg.Done()
		scanLines(r, func(l string) bool {
			select {
			case ch <- mark + l:
				return true
			case <-done:
				return false
			}
		})
	}
	wg.Add(2)
	go scan(outR, "O ")
	go scan(errR, "E ")
	go func() {
		wg.Wait()
		close(ch)
	}()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			// rc AND both read ends: closing rc alone leaves StdCopy blocked
			// mid-write and the sibling scanner mid-scan.
			close(done)
			_ = rc.Close()
			_ = outR.Close()
			_ = errR.Close()
		})
	}
	return ch, stop, nil
}

// maxLine is what is kept of one log line.
const maxLine = 1 << 20

// scanLines hands emit each line of r, without its line end, until r ends or
// emit says no. A longer line is cut and its rest skipped: giving up on it, as
// bufio.Scanner does, would leave the pipe undrained and freeze both streams.
func scanLines(r io.Reader, emit func(string) bool) {
	br := bufio.NewReaderSize(r, 64<<10)
	var line []byte
	for {
		part, err := br.ReadSlice('\n')
		line = append(line, part[:min(len(part), maxLine-len(line))]...)
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if len(line) > 0 && !emit(strings.TrimSuffix(strings.TrimSuffix(string(line), "\n"), "\r")) {
			return
		}
		if err != nil {
			return
		}
		line = line[:0]
	}
}

// Exec runs cmd and returns stdout+stderr interleaved; a non-zero exit is an
// ExitError.
func (d *Client) Exec(ctx context.Context, id string, cmd []string) (string, error) {
	execID, err := d.cli.ContainerExecCreate(ctx, id, container.ExecOptions{
		Cmd:          cmd,
		AttachStdout: true,
		AttachStderr: true,
	})
	if err != nil {
		return "", wrap(err)
	}
	att, err := d.cli.ContainerExecAttach(ctx, execID.ID, container.ExecAttachOptions{})
	if err != nil {
		return "", err
	}
	var buf bytes.Buffer
	err = copyUntilDone(ctx, &buf, att.Reader, att.Close)
	att.Close()
	if err != nil {
		return buf.String(), err
	}
	return buf.String(), d.execResult(ctx, execID.ID, buf.String())
}

// copyUntilDone demuxes r into buf and returns when it ends or ctx does: a
// hijacked connection ignores ctx once attached, so ctx's end closes it. The
// command itself may run on in the container; bound it there too.
func copyUntilDone(ctx context.Context, buf *bytes.Buffer, r io.Reader, closeConn func()) error {
	stop := context.AfterFunc(ctx, closeConn)
	defer stop()
	_, err := stdcopy.StdCopy(buf, buf, r)
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// execResult reads the exit of a finished exec. WithoutCancel: it has to run
// even when ctx is dead, or the exit is unreadable exactly when it matters.
func (d *Client) execResult(ctx context.Context, execID, stderr string) error {
	// The stream can end a beat before the daemon marks the exec finished (a
	// tar that ends before pg_basebackup exits, say): give it a few seconds.
	var insp container.ExecInspect
	var err error
	for range 100 {
		if insp, err = d.inspectExec(ctx, execID); err != nil {
			return err
		}
		if !insp.Running {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	// Running means no exit yet, so ExitCode 0 is not success.
	if insp.Running {
		return ErrStillRunning
	}
	if insp.ExitCode != 0 {
		return ExitError{Code: insp.ExitCode, Stderr: strings.TrimSpace(stderr)}
	}
	return nil
}

// inspectExec outlives ctx (the exit code of a cancelled exec still counts),
// bounded so a silent daemon cannot hold the caller.
func (d *Client) inspectExec(ctx context.Context, execID string) (container.ExecInspect, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return d.cli.ContainerExecInspect(ctx, execID)
}

type mergeKey struct{}

// MergeStderr makes an ExecStream under the returned context stream stderr
// into the output too (for a user's exec, which should see what the command
// said). Without it stderr is kept apart: a dump's stdout is data.
func MergeStderr(ctx context.Context) context.Context {
	return context.WithValue(ctx, mergeKey{}, true)
}

// ExecStream runs cmd with optional stdin and streams stdout; stderr is kept
// apart for the ExitError (and MergeStderr streams it too). The caller must call wait even on a stream it
// abandons: wait reports the exit and releases the exec.
func (d *Client) ExecStream(
	ctx context.Context,
	id string,
	cmd []string,
	stdin io.Reader,
) (io.Reader, func() error, error) {
	execID, err := d.cli.ContainerExecCreate(ctx, id, container.ExecOptions{
		Cmd:          cmd,
		AttachStdin:  stdin != nil,
		AttachStdout: true,
		AttachStderr: true,
	})
	if err != nil {
		return nil, nil, wrap(err)
	}
	att, err := d.cli.ContainerExecAttach(ctx, execID.ID, container.ExecAttachOptions{})
	if err != nil {
		return nil, nil, err
	}
	// A hijacked connection ignores ctx once attached: ctx's end closes it, so
	// the stream ends instead of hanging on a command that never does.
	stop := context.AfterFunc(ctx, att.Close)
	if stdin != nil {
		go func() {
			_, _ = io.Copy(att.Conn, stdin)
			_ = att.CloseWrite() // half-close: EOF on stdin, output stays up
		}()
	}
	pr, pw := io.Pipe()
	var stderr strings.Builder
	var errw io.Writer = &stderr
	if ctx.Value(mergeKey{}) != nil {
		errw = io.MultiWriter(&stderr, pw)
	}
	copyDone := make(chan struct{})
	go func() {
		err := demux(att.Reader, pw, errw)
		_ = pw.CloseWithError(err)
		close(copyDone)
	}()
	wait := func() error {
		// Read side FIRST: an abandoned stream leaves StdCopy blocked writing
		// into the pipe, and waiting on copyDone before unblocking it hangs.
		_ = pr.CloseWithError(io.ErrClosedPipe)
		<-copyDone
		stop()
		att.Close()
		return d.execResult(ctx, execID.ID, stderr.String())
	}
	return pr, wait, nil
}

type noHangUpKey struct{}

// WithoutHangUp makes ExecTTY's Close send no signal, for a container in the
// host's pid namespace: there a reused pid is another process of the host. The
// caller removes the container, which kills everything in it.
func WithoutHangUp(ctx context.Context) context.Context {
	return context.WithValue(ctx, noHangUpKey{}, true)
}

// ExecTTY runs cmd on a TTY and hands back the raw stream: no stdcopy
// demux, a TTY merges stdout and stderr. resize follows the user's window;
// exit reads the code once the stream has ended (WithoutCancel, as
// execResult); closing conn releases the exec and, if the command still
// runs, sends it SIGHUP (the closed attach stream alone leaves it behind).
// The panel has no host pid namespace, so the signal goes by a second exec
// in the container, to the pid a `sh -c 'echo $$; exec ...'` wrapper
// printed first.
func (d *Client) ExecTTY(
	ctx context.Context,
	id string,
	cmd []string,
) (conn io.ReadWriteCloser, resize func(cols, rows uint) error, exit func() (int, error), err error) {
	execID, err := d.cli.ContainerExecCreate(ctx, id, container.ExecOptions{
		Cmd:          append([]string{"sh", "-c", `echo $$; exec "$@"`, "sh"}, cmd...),
		Tty:          true,
		AttachStdin:  true,
		AttachStdout: true,
		AttachStderr: true,
	})
	if cerrdefs.IsConflict(err) { // the daemon's "container is not running"
		return nil, nil, nil, ErrNotRunning
	}
	if err != nil {
		return nil, nil, nil, wrap(err)
	}
	resize = func(cols, rows uint) error {
		// WithoutCancel keeps the resize alive past a cancelled setup; the limit
		// stops a daemon that never answers from holding the pump.
		rctx, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer stop()
		return d.cli.ContainerExecResize(rctx, execID.ID,
			container.ResizeOptions{Width: cols, Height: rows})
	}
	exit = func() (int, error) {
		// The daemon may mark the exec finished a beat after the stream ends.
		for range 20 {
			insp, err := d.inspectExec(ctx, execID.ID)
			if err != nil || !insp.Running {
				return insp.ExitCode, err
			}
			time.Sleep(50 * time.Millisecond)
		}
		return 0, ErrStillRunning
	}
	every := hupEvery
	hupTry := func(pid int) bool {
		ctx, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer stop()
		insp, err := d.cli.ContainerExecInspect(ctx, execID.ID)
		if err != nil || !insp.Running {
			return err == nil || cerrdefs.IsNotFound(err)
		}
		_, _ = d.Exec(ctx, id, []string{"sh", "-c", `kill -HUP "$1"`, "sh", strconv.Itoa(pid)})
		return false // sent is not gone: the next try looks
	}
	hup := func(pid int) {
		if ctx.Value(noHangUpKey{}) != nil {
			return
		}
		first := make(chan struct{})
		go func() { // a worker that restarts does not answer for a moment
			gone := hupTry(pid)
			close(first)
			for range 29 {
				if gone {
					return
				}
				time.Sleep(every)
				gone = hupTry(pid)
			}
		}()
		select { // a stopping panel ends right after: let the signal go out
		case <-first:
		case <-time.After(2 * time.Second):
		}
	}
	ended := func(limit time.Duration) bool { // the exec is over, within limit
		ctx, stop := context.WithTimeout(context.WithoutCancel(ctx), limit)
		defer stop()
		for {
			insp, err := d.cli.ContainerExecInspect(ctx, execID.ID)
			if err != nil || !insp.Running {
				return err == nil
			}
			select {
			case <-ctx.Done():
				return false
			case <-time.After(50 * time.Millisecond):
			}
		}
	}
	// The attach ignores ctx while it waits for the daemon, so one goroutine
	// owns the shell until ready takes it, and hangs up one that comes too late.
	var tty *ttyConn
	ready := make(chan error)
	go func() {
		att, err := d.cli.ContainerExecAttach(context.WithoutCancel(ctx), execID.ID, container.ExecAttachOptions{Tty: true})
		if err == nil {
			var pid int
			if pid, err = readPid(att.Reader); err != nil {
				att.Close()
			}
			tty = &ttyConn{Reader: att.Reader, conn: att.Conn, hup: func() { hup(pid) }, ended: ended}
		}
		select {
		case ready <- err:
		case <-ctx.Done():
			if err == nil {
				_ = tty.Close()
			}
		}
	}()
	select {
	case err := <-ready:
		if err != nil {
			return nil, nil, nil, err
		}
		return tty, resize, exit, nil
	case <-ctx.Done():
		return nil, nil, nil, ctx.Err()
	}
}

var hupEvery = 2 * time.Second // between tries to hang up; tests shorten it

// ttyConn reads through the attach's buffered reader (the pid line came off
// it) and hangs the shell up on Close, once: the pump and finish both close.
type ttyConn struct {
	io.Reader
	conn  io.WriteCloser
	hup   func()
	ended func(limit time.Duration) bool
	once  sync.Once
	err   error // Close's
}

// Read gives io.EOF for a shell that has ended however the line said so (the
// daemon resets one it closes with keys unread). A line lost while it runs is
// io.ErrUnexpectedEOF after a plain EOF, else the error as it is.
func (t *ttyConn) Read(b []byte) (int, error) {
	n, err := t.Reader.Read(b)
	if err == nil || errors.Is(err, net.ErrClosed) {
		return n, err
	}
	if t.ended(2 * time.Second) { // a real exit may be marked late
		return n, io.EOF
	}
	if err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	return n, err
}

func (t *ttyConn) Write(b []byte) (int, error) { return t.conn.Write(b) }
func (t *ttyConn) Close() error {
	t.once.Do(func() {
		t.err = t.conn.Close()
		t.hup()
	})
	return t.err
}

// readPid takes the wrapper's first line, the shell's pid in the container.
func readPid(r *bufio.Reader) (int, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return 0, err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		return 0, errors.New("the container has no sh")
	}
	return pid, nil
}

// demux splits an exec's frames: stdout to out, stderr to stderr.
func demux(src io.Reader, out, stderr io.Writer) error {
	_, err := stdcopy.StdCopy(out, stderr, src)
	return err
}

// IsExit reports whether err is a non-zero exit, and its code.
func IsExit(err error) (ExitError, bool) {
	var e ExitError
	return e, errors.As(err, &e)
}
