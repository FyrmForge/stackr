package docker

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/pkg/stdcopy"
)

// A dump stream is stdout alone: a warning on stderr (pg_dumpall prints
// some) must not land inside the archive, where it restores as a syntax
// error. It is kept for the ExitError.
func TestDemuxKeepsStderrOutOfTheStream(t *testing.T) {
	var framed bytes.Buffer
	_, _ = stdcopy.NewStdWriter(&framed, stdcopy.Stdout).Write([]byte("SELECT 1;\n"))
	_, _ = stdcopy.NewStdWriter(&framed, stdcopy.Stderr).Write([]byte("pg_dumpall: warning\n"))
	_, _ = stdcopy.NewStdWriter(&framed, stdcopy.Stdout).Write([]byte("SELECT 2;\n"))

	var out bytes.Buffer
	var stderr strings.Builder
	if err := demux(&framed, &out, &stderr); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); got != "SELECT 1;\nSELECT 2;\n" {
		t.Errorf("stream = %q, want stdout only", got)
	}
	if got := stderr.String(); got != "pg_dumpall: warning\n" {
		t.Errorf("stderr = %q", got)
	}
}

// A user's exec (MergeStderr) sees stderr in order with stdout, and the
// ExitError still gets it.
func TestMergeStderrInterleaves(t *testing.T) {
	var framed bytes.Buffer
	_, _ = stdcopy.NewStdWriter(&framed, stdcopy.Stdout).Write([]byte("a\n"))
	_, _ = stdcopy.NewStdWriter(&framed, stdcopy.Stderr).Write([]byte("Did not find any relations.\n"))
	_, _ = stdcopy.NewStdWriter(&framed, stdcopy.Stdout).Write([]byte("b\n"))

	if MergeStderr(context.Background()).Value(mergeKey{}) == nil {
		t.Fatal("MergeStderr set nothing")
	}
	var out bytes.Buffer
	var stderr strings.Builder
	if err := demux(&framed, &out, io.MultiWriter(&stderr, &out)); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); got != "a\nDid not find any relations.\nb\n" {
		t.Errorf("stream = %q", got)
	}
	if stderr.String() != "Did not find any relations.\n" {
		t.Errorf("stderr = %q", stderr.String())
	}
}

// The wrapper's first line is the shell's pid; the rest of the stream stays
// for the terminal.
func TestReadPidLeavesTheStream(t *testing.T) {
	r := bufio.NewReader(strings.NewReader("42\r\n$ "))
	pid, err := readPid(r)
	if err != nil || pid != 42 {
		t.Fatalf("pid = %d, %v, want 42", pid, err)
	}
	if rest, _ := io.ReadAll(r); string(rest) != "$ " {
		t.Errorf("rest = %q", rest)
	}
}

// An image without sh answers the wrapper with the OCI error text.
func TestReadPidNoSh(t *testing.T) {
	r := bufio.NewReader(strings.NewReader("OCI runtime exec failed: exec: \"sh\": not found\r\n"))
	if _, err := readPid(r); err == nil || !strings.Contains(err.Error(), "no sh") {
		t.Fatalf("err = %v, want the no sh error", err)
	}
}

// A wedged exec (the connection never delivers) returns when ctx ends.
func TestCopyUntilDoneCancels(t *testing.T) {
	pr, pw := io.Pipe()
	defer func() { _ = pw.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	var buf bytes.Buffer
	done := make(chan error, 1)
	go func() { done <- copyUntilDone(ctx, &buf, pr, func() { _ = pr.Close() }) }()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("err = %v, want deadline exceeded", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("copy still blocked after ctx ended")
	}
}

// A terminal whose setup hangs before the shell's pid arrives returns when
// its ctx ends: the attach is closed under the read.
func TestExecTTYCancelDuringPID(t *testing.T) {
	d := daemonAt(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/start") {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Api-Version", "1.45")
			_, _ = w.Write([]byte(`{"Id":"e"}`))
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = conn.Write([]byte("HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.raw-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n"))
		_, _ = conn.Read(make([]byte, 1)) // no pid line, ever
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, _, _, err := d.ExecTTY(ctx, "c", []string{"sh"})
		done <- err
	}()
	time.Sleep(200 * time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("returned before the cancel: %v", err)
	default:
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a cut setup answered no error")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("still reading the pid after ctx ended")
	}
}

// A daemon that takes a resize and never answers must not hold the terminal's
// resize for ever: the call gives up on its own.
// Fails first: the resize waits on the daemon with no limit.
func TestExecTTYResizeGivesUp(t *testing.T) {
	release := make(chan struct{})
	d := daemonAt(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/resize"):
			<-release
		case strings.HasSuffix(r.URL.Path, "/start"):
			_, _ = io.Copy(io.Discard, r.Body)
			conn, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			_, _ = conn.Write([]byte("HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.raw-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n4242\n"))
			<-release
		default:
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Api-Version", "1.45")
			_, _ = w.Write([]byte(`{"Id":"e"}`))
		}
	})
	t.Cleanup(func() { close(release) }) // runs before the daemon's server closes
	conn, resize, _, err := d.ExecTTY(context.Background(), "c", []string{"sh"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	done := make(chan error, 1)
	go func() { done <- resize(80, 24) }()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a resize the daemon never answered reported success")
		}
	case <-time.After(8 * time.Second):
		t.Fatal("resize still waiting on a daemon that never answers")
	}
}
