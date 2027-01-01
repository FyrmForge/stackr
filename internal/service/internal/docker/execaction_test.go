package docker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/pkg/stdcopy"
)

// actionDaemon answers one exec: create records its body, attach hijacks and
// writes the given frames (stdin is read to EOF first when asked for), inspect
// answers the exit code.
type actionDaemon struct {
	mu       sync.Mutex
	create   container.ExecOptions
	stdin    string
	starts   int
	stdout   []byte
	stderr   []byte
	exitCode int
	hang     chan struct{} // when set, the output is followed by a wait on it
}

func (a *actionDaemon) handler(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/exec"):
		a.mu.Lock()
		_ = json.NewDecoder(r.Body).Decode(&a.create)
		a.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"Id":"e1"}`)
	case strings.HasSuffix(r.URL.Path, "/start"):
		a.mu.Lock()
		a.starts++
		a.mu.Unlock()
		_, _ = io.Copy(io.Discard, r.Body)
		rawConn(w, r, func(conn net.Conn) {
			br := bufio.NewReadWriter(bufio.NewReader(conn), bufio.NewWriter(conn))
			if a.create.AttachStdin {
				in, _ := io.ReadAll(br)
				a.mu.Lock()
				a.stdin = string(in)
				a.mu.Unlock()
			}
			_, _ = stdcopy.NewStdWriter(conn, stdcopy.Stdout).Write(a.stdout)
			_, _ = stdcopy.NewStdWriter(conn, stdcopy.Stderr).Write(a.stderr)
			if a.hang != nil {
				<-a.hang
			}
		})
	case strings.HasSuffix(r.URL.Path, "/json"):
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(container.ExecInspect{Running: false, ExitCode: a.exitCode})
	default:
		http.NotFound(w, r)
	}
}

func actionClient(t *testing.T, a *actionDaemon) *Client {
	t.Helper()
	if a.hang != nil {
		t.Cleanup(func() { close(a.hang) }) // before srv.Close, or it waits on the hang
	}
	return daemonAt(t, a.handler)
}

func TestCapWriterKeepsTheHeadAndReportsTheCut(t *testing.T) {
	c := capWriter{max: 4}
	n, err := c.Write([]byte("ab"))
	if n != 2 || err != nil || c.truncated {
		t.Fatalf("under cap: n=%d err=%v truncated=%v", n, err, c.truncated)
	}
	n, err = c.Write([]byte("cdefg"))
	if n != 5 || err != nil {
		t.Fatalf("over cap must report the whole write: n=%d err=%v", n, err)
	}
	if string(c.buf) != "abcd" || !c.truncated {
		t.Fatalf("kept %q truncated=%v", c.buf, c.truncated)
	}
}

func TestExecActionCapsEachStreamAndDrainsPastTheCap(t *testing.T) {
	// Far more than either cap: a reader that stopped at the cap would leave
	// the command blocked on its pipe and the call would hang.
	out := bytes.Repeat([]byte("o"), 300<<10)
	errOut := append(bytes.Repeat([]byte("e"), 20<<10), []byte("tail")...)
	a := &actionDaemon{stdout: out, stderr: errOut, exitCode: 0}
	d := actionClient(t, a)

	res, err := d.ExecAction(context.Background(), "c", ActionSpec{Cmd: []string{"x"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Stdout) != actionStdoutCap || res.Stdout != string(out[:actionStdoutCap]) {
		t.Errorf("stdout kept %d bytes", len(res.Stdout))
	}
	if len(res.Stderr) != actionStderrCap || strings.Contains(res.Stderr, "tail") {
		t.Errorf("stderr kept %d bytes, the tail should be cut", len(res.Stderr))
	}
	if !res.Truncated {
		t.Error("truncated not set")
	}
	if res.ExecID != "e1" {
		t.Errorf("exec id %q", res.ExecID)
	}
}

func TestExecActionKeepsStreamsApartAndExitCodeIsResult(t *testing.T) {
	a := &actionDaemon{stdout: []byte("out\n"), stderr: []byte("refused\n"), exitCode: 20}
	d := actionClient(t, a)

	res, err := d.ExecAction(context.Background(), "c", ActionSpec{Cmd: []string{"x"}})
	if err != nil {
		t.Fatalf("a non-zero exit is not an error: %v", err)
	}
	if res.Code != 20 || res.Stdout != "out\n" || res.Stderr != "refused\n" || res.Truncated {
		t.Errorf("got %+v", res)
	}
}

func TestExecActionSendsEnvAndStdin(t *testing.T) {
	a := &actionDaemon{stdout: []byte("ok")}
	d := actionClient(t, a)

	_, err := d.ExecAction(context.Background(), "c", ActionSpec{
		Cmd:      []string{"x"},
		Env:      []string{"PASSWORD=hunter2"},
		Stdin:    "ADMIN_PASSWORD=hunter3\n",
		HasStdin: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.create.Env) != 1 || a.create.Env[0] != "PASSWORD=hunter2" {
		t.Errorf("env not sent: %v", a.create.Env)
	}
	if a.stdin != "ADMIN_PASSWORD=hunter3\n" {
		t.Errorf("stdin %q: the server must see EOF after it", a.stdin)
	}
}

func TestExecActionStartedFailureRunsNothing(t *testing.T) {
	a := &actionDaemon{}
	d := actionClient(t, a)
	boom := errors.New("ledger write failed")

	res, err := d.ExecAction(context.Background(), "c", ActionSpec{
		Cmd:     []string{"x"},
		Started: func(string) error { return boom },
	})
	if !errors.Is(err, boom) || errors.Is(err, ErrOutcomeUnknown) {
		t.Fatalf("want the Started error, plain: %v", err)
	}
	if res.ExecID != "e1" {
		t.Errorf("exec id %q", res.ExecID)
	}
	if a.starts != 0 {
		t.Errorf("%d starts after a failed Started", a.starts)
	}
}

func TestExecActionStartedRunsBeforeTheAttach(t *testing.T) {
	a := &actionDaemon{}
	d := actionClient(t, a)
	var got string
	_, err := d.ExecAction(context.Background(), "c", ActionSpec{
		Cmd: []string{"x"},
		Started: func(id string) error {
			a.mu.Lock()
			defer a.mu.Unlock()
			if a.starts != 0 {
				return errors.New("attached before Started")
			}
			got = id
			return nil
		},
	})
	if err != nil || got != "e1" {
		t.Fatalf("err=%v id=%q", err, got)
	}
}

func TestExecActionTimeoutMidStreamIsOutcomeUnknown(t *testing.T) {
	a := &actionDaemon{stdout: []byte("half"), hang: make(chan struct{})}
	d := actionClient(t, a)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	start := time.Now()
	res, err := d.ExecAction(ctx, "c", ActionSpec{Cmd: []string{"sleep"}})
	if !errors.Is(err, ErrOutcomeUnknown) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want outcome unknown wrapping the deadline: %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Errorf("returned after %s: the read did not end with ctx", time.Since(start))
	}
	if res.ExecID != "e1" {
		t.Errorf("exec id %q: the caller needs it to ask ExecRunning", res.ExecID)
	}
}

func TestExecActionDeadContextIsOutcomeUnknown(t *testing.T) {
	a := &actionDaemon{}
	d := actionClient(t, a)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// The create may fail first on a dead ctx: that is a plain error, not an
	// outcome. Either way nothing may claim success.
	_, err := d.ExecAction(ctx, "c", ActionSpec{Cmd: []string{"x"}})
	if err == nil {
		t.Fatal("a dead context must not succeed")
	}
}

func TestExecRunningAnswers(t *testing.T) {
	d := daemonAt(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/gone/"):
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"message":"No such exec instance"}`)
		case strings.Contains(r.URL.Path, "/broken/"):
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"message":"daemon sick"}`)
		case strings.Contains(r.URL.Path, "/running/"):
			_ = json.NewEncoder(w).Encode(container.ExecInspect{Running: true})
		default:
			_ = json.NewEncoder(w).Encode(container.ExecInspect{Running: false, ExitCode: 3})
		}
	})
	ctx := context.Background()
	if ok, err := d.ExecRunning(ctx, "running"); !ok || err != nil {
		t.Errorf("running: %v %v", ok, err)
	}
	if ok, err := d.ExecRunning(ctx, "done"); ok || err != nil {
		t.Errorf("done: %v %v", ok, err)
	}
	if ok, err := d.ExecRunning(ctx, "gone"); ok || err != nil {
		t.Errorf("unknown exec must be false, nil: %v %v", ok, err)
	}
	if _, err := d.ExecRunning(ctx, "broken"); err == nil {
		t.Error("a daemon failure must be an error, never false")
	}
}
