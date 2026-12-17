package main

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"time"
)

// streamRig is a forwarder in front of a backend whose accepted connections go to onConn (after the PROXY header).
func streamRig(t *testing.T, cfg func(*Forwarder), onConn func(c net.Conn)) (f *Forwarder, front string) {
	t.Helper()
	backend, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	go func() {
		for {
			c, err := backend.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				if _, err := proxyHeaderRead(c); err != nil {
					return
				}
				onConn(c)
			}()
		}
	}()
	f = NewForwarder()
	f.SetTarget(backend.Addr().String())
	if cfg != nil {
		cfg(f)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go f.Serve(ln)
	return f, ln.Addr().String()
}

func proxyHeaderRead(c net.Conn) (int, error) {
	// a PROXY v2 header: 16 bytes, the last two the length of the rest
	h := make([]byte, 16)
	if _, err := io.ReadFull(c, h); err != nil {
		return 0, err
	}
	n := int(h[14])<<8 | int(h[15])
	_, err := io.ReadFull(c, make([]byte, n))
	return n, err
}

func alive(c net.Conn, within time.Duration) bool {
	end := time.Now().Add(within)
	for time.Now().Before(end) {
		_ = c.SetWriteDeadline(time.Now().Add(100 * time.Millisecond))
		if _, err := c.Write([]byte("x")); err != nil {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
	return true
}

// A client that keeps its send side open and silent after the upstream closed does not hold the stream: it is closed after the grace.
func TestForwarderClosesAHalfOpenClient(t *testing.T) {
	f, front := streamRig(t, func(f *Forwarder) { f.drain = 100 * time.Millisecond }, func(net.Conn) {}) // the upstream closes at once
	c, err := net.Dial("tcp", front)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetReadDeadline(time.Now().Add(time.Second))
	_, _ = io.ReadAll(c) // the end of the upstream's side reaches the client; it sends nothing and keeps its own side open
	for end := time.Now().Add(2 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		f.mu.Lock()
		n := len(f.conns)
		f.mu.Unlock()
		if n == 0 {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("%d connections still held 2 s after the upstream closed", n)
		}
	}
}

// Stopping the listener ends the streams in flight.
func TestForwarderCloseConnsEndsStreams(t *testing.T) {
	f, front := streamRig(t, nil, func(c net.Conn) { _, _ = io.Copy(io.Discard, c) })
	c, err := net.Dial("tcp", front)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if !alive(c, 300*time.Millisecond) {
		t.Fatal("the stream did not open")
	}
	f.CloseConns()
	if alive(c, 2*time.Second) {
		t.Fatal("the stream outlived CloseConns")
	}
}

func TestNetstackKeepaliveKnobs(t *testing.T) {
	t.Setenv("TS_NETSTACK_KEEPALIVE_IDLE", "")
	t.Setenv("TS_NETSTACK_KEEPALIVE_INTERVAL", "30s")
	setNetstackKeepalive()
	if os.Getenv("TS_NETSTACK_KEEPALIVE_IDLE") != "60s" || os.Getenv("TS_NETSTACK_KEEPALIVE_INTERVAL") != "30s" {
		t.Fatalf("idle=%q interval=%q", os.Getenv("TS_NETSTACK_KEEPALIVE_IDLE"), os.Getenv("TS_NETSTACK_KEEPALIVE_INTERVAL"))
	}
}

// A connection accepted just before the listener stopped registers after the close: it is ended at once, no upstream is dialled.
func TestForwarderRefusesAConnectionThatRegistersAfterTheClose(t *testing.T) {
	f := NewForwarder()
	dialled := false
	f.dial = func(context.Context, string) (net.Conn, error) { dialled = true; return nil, errors.New("no") }
	f.SetTarget("127.0.0.1:1")
	f.CloseConns()
	a, b := net.Pipe()
	defer func() { _ = b.Close() }()
	done := make(chan struct{})
	go func() { f.handle(a); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the late connection was not ended")
	}
	if dialled {
		t.Fatal("it dialled the upstream")
	}
}
