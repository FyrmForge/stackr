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
)

// ttyDaemon attaches a shell that says "hi" and then resets the line, and
// answers every inspect with running.
func ttyDaemon(t *testing.T, running bool, inspects *atomic.Int32) io.ReadWriteCloser {
	t.Helper()
	reset := make(chan struct{})
	d := daemonAt(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/start") {
			_, _ = io.Copy(io.Discard, r.Body)
			conn, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			_, _ = conn.Write([]byte("HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.raw-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n4242\nhi"))
			<-reset
			_ = conn.(*net.TCPConn).SetLinger(0)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Api-Version", "1.45")
		if strings.HasSuffix(r.URL.Path, "/json") {
			inspects.Add(1)
			_, _ = fmt.Fprintf(w, `{"ID":"e","Running":%t}`, running)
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
	close(reset)
	return conn
}

// A reset from a shell that has ended is its end, io.EOF: the daemon resets a
// line it closes with typed keys unread. With the shell still running the line
// is lost, and the error says so.
func TestExecTTYReset(t *testing.T) {
	for _, running := range []bool{false, true} {
		t.Run(fmt.Sprintf("running=%t", running), func(t *testing.T) {
			var inspects atomic.Int32
			conn := ttyDaemon(t, running, &inspects)
			_, err := conn.Read(make([]byte, 8))
			if running && !errors.Is(err, syscall.ECONNRESET) || !running && err != io.EOF {
				t.Errorf("read = %v", err)
			}
		})
	}
}

// The pump and the terminal's finish both close: one look at the exec.
func TestExecTTYCloseOnce(t *testing.T) {
	var inspects atomic.Int32
	conn := ttyDaemon(t, false, &inspects)
	first, second := conn.Close(), conn.Close()
	if first != second {
		t.Errorf("close = %v, then %v", first, second)
	}
	if n := inspects.Load(); n != 1 {
		t.Errorf("inspects = %d, want 1", n)
	}
}
