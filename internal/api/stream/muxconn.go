package stream

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/coder/websocket"
)

// maxFrame fits a subscription: a URL of 2048 bytes and a last id.
const maxFrame = 16 << 10

// closeLimit bounds Close. coder/websocket waits up to 5 s to write its close
// frame and 5 s for the peer's, then up to 15 s for its goroutines; a peer
// that never answers must not hold the socket's handler that long. The
// library finishes the close on its own.
const closeLimit = 3 * time.Second

// Conn is a browser's websocket as a FrameConn: text frames, no compression,
// pings every PingEvery.
type Conn struct {
	ws     *websocket.Conn
	cancel context.CancelFunc
}

var errBinary = errors.New("stream: binary frame")

// Upgrade accepts the handshake of r. Call CheckBrowser first: the Origin is
// judged there. A failed upgrade has written its response; the caller returns.
func Upgrade(w http.ResponseWriter, r *http.Request) (*Conn, error) {
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		return nil, err
	}
	ws.SetReadLimit(maxFrame)
	ctx, cancel := context.WithCancel(context.Background())
	go keepalive(ctx, cancel, ws, PingEvery)
	return &Conn{ws: ws, cancel: cancel}, nil
}

// Read returns the next text frame. A binary frame ends the socket as a normal
// close, the mux's answer to anything it cannot read.
func (c *Conn) Read(ctx context.Context) ([]byte, error) {
	typ, b, err := c.ws.Read(ctx)
	if err != nil {
		return nil, err
	}
	if typ != websocket.MessageText {
		return nil, errBinary
	}
	return b, nil
}

func (c *Conn) Write(ctx context.Context, b []byte) error {
	return c.ws.Write(ctx, websocket.MessageText, b)
}

// Close sends the close code and returns within closeLimit.
func (c *Conn) Close(code websocket.StatusCode, reason string) error {
	c.cancel()
	done := make(chan error, 1)
	go func() { done <- c.ws.Close(code, reason) }()
	t := time.NewTimer(closeLimit)
	defer t.Stop()
	select {
	case err := <-done:
		return err
	case <-t.C:
		return nil
	}
}
