package docker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// ttyDaemon attaches a shell that says "hi" and then ends the line: a reset
// when reset is set, else a plain close. Every inspect answers running().
func ttyDaemon(t *testing.T, running func() bool, reset bool, inspects *atomic.Int32) io.ReadWriteCloser {
	t.Helper()
	end := make(chan struct{})
	d := daemonAt(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/start") {
			_, _ = io.Copy(io.Discard, r.Body)
			conn, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			_, _ = conn.Write([]byte("HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.raw-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n4242\nhi"))
			<-end
			if reset {
				_ = conn.(*net.TCPConn).SetLinger(0)
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Api-Version", "1.45")
		if strings.HasSuffix(r.URL.Path, "/json") {
			inspects.Add(1)
			_, _ = fmt.Fprintf(w, `{"ID":"e","Running":%t}`, running())
			return
		}
		_, _ = w.Write([]byte(`{"Id":"e"}`))
	})
	conn, _, _, err := d.ExecTTY(context.Background(), "c", []string{"sh"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(conn, make([]byte, 2)); err != nil {
		t.Fatal(err)
	}
	close(end)
	return conn
}

// A shell that has ended ends its line with io.EOF, or a reset when the daemon
// closed it with keys unread. Either is io.EOF once the exec is over. With the
// shell still running the line is lost: a reset keeps its error, a plain close
// is io.ErrUnexpectedEOF. A real exit may be marked a second late, so either
// waits up to 2 s before it is called lost.
func TestExecTTYEnd(t *testing.T) {
	never := func(time.Time) bool { return false }
	always := func(time.Time) bool { return true }
	lateExit := func(start time.Time) bool { return time.Since(start) < time.Second }
	for _, tc := range []struct {
		name    string
		reset   bool
		running func(start time.Time) bool
		want    error
	}{
		{"reset, exited", true, never, io.EOF},
		{"reset, running", true, always, syscall.ECONNRESET},
		{"reset, exits late", true, lateExit, io.EOF},
		{"close, exited", false, never, io.EOF},
		{"close, running", false, always, io.ErrUnexpectedEOF},
		{"close, exits late", false, lateExit, io.EOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var inspects atomic.Int32
			start := time.Now()
			conn := ttyDaemon(t, func() bool { return tc.running(start) }, tc.reset, &inspects)
			if _, err := conn.Read(make([]byte, 8)); !errors.Is(err, tc.want) {
				t.Errorf("read = %v, want %v", err, tc.want)
			}
		})
	}
}

// The pump and the terminal's finish both close: one look at the exec.
func TestExecTTYCloseOnce(t *testing.T) {
	var inspects atomic.Int32
	conn := ttyDaemon(t, func() bool { return false }, true, &inspects)
	first, second := conn.Close(), conn.Close()
	if first != second {
		t.Errorf("close = %v, then %v", first, second)
	}
	if n := inspects.Load(); n != 1 {
		t.Errorf("inspects = %d, want 1", n)
	}
}

// answerJSON writes a daemon JSON answer; every answer carries the API version.
func answerJSON(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Api-Version", "1.45")
	_, _ = w.Write([]byte(body))
}

// rawConn hijacks an attach into a raw stream and hands the connection to f.
func rawConn(w http.ResponseWriter, r *http.Request, f func(net.Conn)) {
	_, _ = io.Copy(io.Discard, r.Body)
	conn, _, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()
	_, _ = conn.Write([]byte("HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.raw-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n"))
	f(conn)
}

// fakeShell is a terminal daemon. The shell is exec "e": its attach runs shell
// on the hijacked connection, its inspect answers status for the n-th call. The
// hang-up, exec "k", exits 0 at once and its create body goes to kills.
func fakeShell(t *testing.T, shell func(net.Conn), status func(n int32) (int, bool), kills chan<- string) *Client {
	t.Helper()
	var inspects atomic.Int32
	return daemonAt(t, func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(path, "/exec"):
			body, _ := io.ReadAll(r.Body)
			id := "e"
			if strings.Contains(string(body), "kill -HUP") {
				id = "k"
				select {
				case kills <- string(body):
				default:
				}
			}
			answerJSON(w, `{"Id":"`+id+`"}`)
		case strings.HasSuffix(path, "/start") && strings.Contains(path, "/exec/k/"):
			rawConn(w, r, func(net.Conn) {})
		case strings.HasSuffix(path, "/start"):
			rawConn(w, r, shell)
		case strings.HasSuffix(path, "/json") && strings.Contains(path, "/exec/k/"):
			answerJSON(w, `{"ID":"k","Running":false}`)
		case strings.HasSuffix(path, "/json"):
			code, running := status(inspects.Add(1))
			if code != http.StatusOK {
				w.WriteHeader(code)
				return
			}
			answerJSON(w, fmt.Sprintf(`{"ID":"e","Running":%t}`, running))
		default:
			answerJSON(w, `{}`)
		}
	})
}

// The shell's pid comes only after the caller gave up: ExecTTY returns at once,
// and the shell is still hung up.
func TestExecTTYPIDAfterCancelHangsUp(t *testing.T) {
	stop := make(chan struct{})
	attached := make(chan struct{}, 1)
	sendPid := make(chan struct{})
	kills := make(chan string, 4)
	d := fakeShell(t, func(c net.Conn) {
		attached <- struct{}{}
		select {
		case <-sendPid:
			_, _ = c.Write([]byte("4242\n"))
		case <-stop:
		}
		<-stop
	}, func(int32) (int, bool) { return http.StatusOK, true }, kills)
	t.Cleanup(func() { close(stop) }) // before the daemon closes
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, _, _, err := d.ExecTTY(ctx, "c", []string{"sh"})
		done <- err
	}()
	<-attached
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a cancelled terminal answered no error")
		}
	case <-time.After(time.Second):
		t.Fatal("ExecTTY still waiting after ctx ended")
	}
	close(sendPid)
	select {
	case body := <-kills:
		if !strings.Contains(body, "kill -HUP") || !strings.Contains(body, `"4242"`) {
			t.Errorf("hang-up exec = %s", body)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the shell was never hung up after its pid came")
	}
}

// The attach never answers: the terminal returns when its ctx ends.
func TestExecTTYAttachNeverAnswersGivesUp(t *testing.T) {
	stop := make(chan struct{})
	started := make(chan struct{}, 1)
	d := daemonAt(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/start") {
			answerJSON(w, `{"Id":"e"}`)
			return
		}
		started <- struct{}{}
		<-stop
	})
	t.Cleanup(func() { close(stop) }) // before the daemon closes
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, _, _, err := d.ExecTTY(ctx, "c", []string{"sh"})
		done <- err
	}()
	<-started
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a cancelled terminal answered no error")
		}
	case <-time.After(time.Second):
		t.Fatal("ExecTTY still waiting on the attach after ctx ended")
	}
}

// A daemon that never answers the hang-up does not hold Close.
func TestExecTTYCloseSilentDaemon(t *testing.T) {
	stop := make(chan struct{})
	d := fakeShell(t, func(c net.Conn) {
		_, _ = c.Write([]byte("4242\n"))
		<-stop
	}, func(int32) (int, bool) { <-stop; return http.StatusOK, false }, nil)
	t.Cleanup(func() { close(stop) }) // before the daemon closes
	conn, _, _, err := d.ExecTTY(context.Background(), "c", []string{"sh"})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_ = conn.Close()
	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("Close took %v", took)
	}
}

// The first hang-up inspects fail: Close returns at once and the hang-up is
// retried until the exec answers, and again while the shell ignores it.
func TestExecTTYCloseRetriesHangUp(t *testing.T) {
	old := hupEvery
	hupEvery = 10 * time.Millisecond
	t.Cleanup(func() { hupEvery = old })
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) }) // before the daemon closes
	kills := make(chan string, 4)
	d := fakeShell(t, func(c net.Conn) {
		_, _ = c.Write([]byte("4242\n"))
		<-stop
	}, func(n int32) (int, bool) {
		if n <= 2 {
			return http.StatusInternalServerError, false
		}
		return http.StatusOK, true
	}, kills)
	conn, _, _, err := d.ExecTTY(context.Background(), "c", []string{"sh"})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_ = conn.Close()
	if took := time.Since(start); took > time.Second {
		t.Errorf("Close took %v", took)
	}
	for range 2 {
		select {
		case body := <-kills:
			if !strings.Contains(body, `"4242"`) {
				t.Errorf("hang-up exec = %s", body)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("the hang-up was never retried")
		}
	}
}

// WithoutHangUp: Close looks at nothing and signals nothing.
func TestExecTTYWithoutHangUp(t *testing.T) {
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) }) // before the daemon closes
	kills := make(chan string, 4)
	var inspects atomic.Int32
	d := fakeShell(t, func(c net.Conn) {
		_, _ = c.Write([]byte("4242\n"))
		<-stop
	}, func(int32) (int, bool) {
		inspects.Add(1)
		return http.StatusOK, true
	}, kills)
	conn, _, _, err := d.ExecTTY(WithoutHangUp(context.Background()), "c", []string{"sh"})
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	time.Sleep(200 * time.Millisecond)
	if k, i := len(kills), inspects.Load(); k != 0 || i != 0 {
		t.Errorf("kills = %d, inspects = %d after Close, want none", k, i)
	}
}
