package v1

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FyrmForge/hamr/pkg/ctx"
	"github.com/coder/websocket"
	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
)

// halfConn is a conn that is not a *net.TCPConn, like a worker's tunnel.
type halfConn struct {
	net.Conn
	closeWrite, closed atomic.Bool
}

func (h *halfConn) CloseWrite() error {
	h.closeWrite.Store(true)
	return h.Conn.(*net.TCPConn).CloseWrite()
}

func (h *halfConn) Close() error {
	h.closed.Store(true)
	return h.Conn.Close()
}

// forwardRig serves h.forward over a dial that hands out hc, the client end of
// a loopback pair whose far end is the returned server-side conn channel.
func forwardRig(t *testing.T) (ws func() *websocket.Conn, hc *halfConn, far <-chan net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	ch := make(chan net.Conn, 1)
	go func() {
		if c, err := ln.Accept(); err == nil {
			ch <- c
		}
	}()
	raw, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	hc = &halfConn{Conn: raw}
	h := &H{}
	ep := h.forward(func(*echo.Context, int) (net.Conn, int, error) { return hc, 80, nil })
	e := echo.New()
	e.GET("/", func(c *echo.Context) error {
		ctx.Set[any](c, ctx.SubjectKey, &service.Principal{})
		middleware.SetScope(c, service.Scope{Tile: &service.Tile{}})
		stream.SetRights(c, stream.Rights{Read: func(context.Context) (any, error) { return nil, nil }})
		return ep.Handle(c)
	})
	srv := httptest.NewServer(e)
	t.Cleanup(srv.Close)
	return func() *websocket.Conn {
		c, _, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(srv.URL, "http")+"/?port=80",
			&websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer k"}}}) // as stkr: no Origin
		if err != nil {
			t.Fatal(err)
		}
		return c
	}, hc, ch
}

// The client's eof half-closes any conn that can, not only a *net.TCPConn,
// and the reply still comes back.
func TestForwardHalfCloseNotTCPConn(t *testing.T) {
	dial, hc, far := forwardRig(t)
	ws := dial()
	c := <-far
	t.Cleanup(func() { _ = c.Close() })
	go func() {
		b, _ := io.ReadAll(c) // ends only on the half-close
		_, _ = c.Write(append([]byte("got:"), b...))
		_ = c.Close()
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = ws.Write(ctx, websocket.MessageBinary, []byte("ping"))
	_ = ws.Write(ctx, websocket.MessageText, []byte(`{"type":"eof"}`))
	b, err := io.ReadAll(websocket.NetConn(ctx, ws, websocket.MessageBinary))
	if err != nil || string(b) != "got:ping" {
		t.Fatalf("reply = %q, %v; want got:ping", b, err)
	}
	if !hc.closeWrite.Load() {
		t.Error("CloseWrite was not called")
	}
}

// After eof, a client that goes away ends the forward at once: the tile's
// side is closed, not left until the next failed ping.
func TestForwardClosesAfterEofWhenClientLeaves(t *testing.T) {
	dial, hc, far := forwardRig(t)
	ws := dial()
	c := <-far
	t.Cleanup(func() { _ = c.Close() }) // the tile never closes its end
	_ = ws.Write(context.Background(), websocket.MessageText, []byte(`{"type":"eof"}`))
	for !hc.closeWrite.Load() {
		time.Sleep(5 * time.Millisecond)
	}
	_ = ws.CloseNow()
	for range 200 {
		if hc.closed.Load() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the tile's conn stayed open after the client left")
}
