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
// is io.ErrUnexpectedEOF. A real exit may be marked a second late, so a plain
// close waits up to 2 s before it is called lost.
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
