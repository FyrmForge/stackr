package v1

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
)

const eventStream = "text/event-stream"

// JobEvents follows a job: an "update" event each time its log grows, an
// "end" event with the finished job. Each carries a JobLogOut whose Log is
// the new part only.
func (h *H) JobEvents() Endpoint {
	return Streamed(eventStream, func(c *echo.Context) error {
		id := c.Param("job")
		return stream.Poll(c, func(ctx context.Context, offset int64) (any, int64, bool, error) {
			j, l, err := h.Orch.PollJobEvents(ctx, id, max(offset, 0))
			return JobLogOut{j, string(l.Chunk), l.Next, l.End}, l.Next, l.End, err
		})
	})
}

// EnvEvents is the env canvas's live stream. Today one event: "traffic",
// the env's lanes ([]Edge) after each 5 s sample.
func (h *H) EnvEvents() Endpoint {
	return Streamed(eventStream, func(c *echo.Context) error {
		env := envID(c)
		last, edges := int64(-1), []service.Edge{}
		return stream.PollAs(c, "traffic", func(ctx context.Context, _ int64) (any, int64, bool, error) {
			// the lanes are re-read only when a sample landed
			if seq := h.Orch.TrafficSeq(); seq != last {
				es, err := list(h.Orch.Traffic(ctx, env))
				if err != nil {
					return nil, 0, false, err
				}
				last, edges = seq, es
			}
			return edges, last, false, nil
		})
	})
}

// LogStream follows one replica's log (?container=, ?tail=), or with
// ?run= a cron or function run's log until the run ends: a "line" event
// per line.
func (h *H) LogStream() Endpoint {
	return Streamed(eventStream, func(c *echo.Context) error {
		tail := 100
		if err := echo.QueryParamsBinder(c).Int("tail", &tail).BindError(); err != nil {
			return err
		}
		g, release, err := stream.Open(c)
		if err != nil {
			return err
		}
		defer release()
		ctx := g.Context()
		follow := func() (<-chan string, func(), error) {
			return h.Orch.FollowLogs(ctx, tileID(c), c.QueryParam("container"), tail)
		}
		if run := c.QueryParam("run"); run != "" {
			follow = func() (<-chan string, func(), error) { return h.Orch.FollowRunLog(ctx, tileID(c), run, tail) }
		}
		lines, stop, err := follow()
		if err != nil {
			return cmp.Or(g.Refused(), err)
		}
		return stream.Lines(c, lines, stop)
	}).Q("container", "run", "tail")
}

// execLimit is how long an exec may run: under the 60 s a proxy in front
// typically cuts a quiet response at, so the user gets a message, not a 502.
// ?timeout= (a Go duration) raises it up to execMax.
const (
	execLimit = 50 * time.Second
	execMax   = time.Hour
)

// Exec runs ?cmd= (repeated, one argv word each) in one replica
// (?container=): the request body is its stdin, the response its output
// (stdout and stderr interleaved) and the X-Exit-Code trailer its exit.
func (h *H) Exec() Endpoint {
	return Streamed("application/octet-stream", func(c *echo.Context) error {
		limit := execLimit
		if err := echo.QueryParamsBinder(c).Duration("timeout", &limit).BindError(); err != nil || limit <= 0 || limit > execMax {
			return errs.Invalidf("timeout", "timeout must be a duration up to %s", execMax)
		}
		g, release, err := stream.Open(c)
		if err != nil {
			return err
		}
		defer release()
		// a body read stuck on stdin is freed too
		in := http.NewResponseController(c.Response())
		g.OnCut(func(error) { _ = in.SetReadDeadline(time.Now()) })
		ctx, cancel := context.WithTimeout(g.Context(), limit)
		defer cancel()
		out, wait, err := h.Orch.Terminal(
			ctx,
			tileID(c),
			c.QueryParam("container"),
			c.QueryParams()["cmd"],
			c.Request().Body,
		)
		if err != nil {
			return cmp.Or(g.Refused(), err)
		}
		c.Response().Header().Set("Trailer", "X-Exit-Code")
		_ = stream.Pipe(c, "application/octet-stream", out)
		code := 0
		timedOut := g.Live() && errors.Is(ctx.Err(), context.DeadlineExceeded)
		if timedOut {
			// The status is sent; the message and exit 124 (timeout(1)'s) say why.
			_, _ = fmt.Fprintf(c.Response(), "\nthe command ran past %g s and was stopped\n", limit.Seconds())
		}
		if !g.Live() {
			// closing the attach does not kill the command: do not wait on it
			go func() { _ = wait() }()
		} else if err := wait(); err != nil {
			code = 1
			if n, ok := service.ExitCode(err); ok {
				code = n
			}
		}
		if timedOut {
			code = 124
		}
		if !g.Live() {
			code = 1 // a command cut off never reports success
		}
		c.Response().Header().Set("X-Exit-Code", strconv.Itoa(code))
		return nil
	}).Q("cmd", "container", "timeout").Raw("application/octet-stream").Describe(
		"The request body is the command's stdin (optional); the response is its stdout and stderr interleaved, " +
			"and its exit code arrives in the X-Exit-Code HTTP trailer. cmd repeats, one argv word each. A command past timeout (a Go duration, default 50s, max 1h) is stopped: the output ends with a message and the exit code is 124.")
}

// ForwardPortHeader carries the port the tunnel reached back on the upgrade
// response, so a client that asked for the default learns what it got.
const ForwardPortHeader = "X-Stackr-Port"

// Forward tunnels a websocket to a TCP port in one replica
// (?container=, ?port=), the server half of `stkr forward`: one socket
// per local connection, binary frames are the bytes. The dial comes first
// so every failure is an HTTP status.
func (h *H) Forward() Endpoint {
	return h.forward(func(c *echo.Context, port int) (net.Conn, int, error) {
		return h.Orch.DialTile(rc(c), tileID(c), c.QueryParam("container"), port)
	})
}

// SliceForward is Forward to the postgres instance a slice tile lives on:
// the slice has no container of its own. The port is the engine's.
func (h *H) SliceForward() Endpoint {
	return h.forward(func(c *echo.Context, _ int) (net.Conn, int, error) {
		return h.Orch.DialSlice(rc(c), tileID(c))
	})
}

func (h *H) forward(dial func(c *echo.Context, port int) (net.Conn, int, error)) Endpoint {
	return Streamed("websocket", func(c *echo.Context) error {
		if err := stream.Check(c); err != nil {
			return err
		}
		port := 0
		if err := echo.QueryParamsBinder(c).Int("port", &port).BindError(); err != nil {
			return errs.Invalidf("port", "invalid port")
		}
		g, release, err := stream.Open(c)
		if err != nil {
			return err
		}
		defer release()
		// the dial ends with the client or with the access
		dctx, stop := context.WithCancel(rc(c))
		defer stop()
		defer context.AfterFunc(g.Context(), stop)()
		c.SetRequest(c.Request().WithContext(dctx))
		conn, port, err := dial(c, port)
		if err != nil {
			return cmp.Or(g.Refused(), err)
		}
		defer func() { _ = conn.Close() }()
		g.OnCut(func(error) { g.Go(func() { _ = conn.Close() }) })
		if err := g.Refused(); err != nil {
			return err
		}
		c.Response().Header().Set(ForwardPortHeader, strconv.Itoa(port))
		ws, ctx, done, err := stream.Socket(c)
		if err != nil {
			return nil // Accept already wrote the error response
		}
		defer done()
		// a failed ping ends ctx; closing conn unblocks the copy below
		go func() { <-ctx.Done(); _ = conn.Close() }()
		started := time.Now()
		slog.Info("port-forward opened", "user", who(c), "tile", tileID(c), "port", port)
		defer func() {
			slog.Info("port-forward closed", "user", who(c), "tile", tileID(c), "port", port,
				"duration", time.Since(started).Round(time.Second))
		}()
		// Half-close, not first one wins: a client that finishes sending
		// (curl, psql) sends a text {"type":"eof"} frame and must still get
		// the reply, so the tile's side is CloseWrite'n and the copy back
		// runs until it closes. A read error means the client is gone.
		ws.SetReadLimit(1 << 20)
		go func() {
			for {
				typ, b, err := ws.Read(ctx)
				if err != nil {
					_ = conn.Close()
					return
				}
				if !g.Live() {
					continue // read on: the close handshake is answered here
				}
				if typ == websocket.MessageBinary {
					if _, err := conn.Write(b); err != nil {
						return
					}
					continue
				}
				var m struct{ Type string }
				if json.Unmarshal(b, &m) == nil && m.Type == "eof" {
					if t, ok := conn.(interface{ CloseWrite() error }); ok {
						_ = t.CloseWrite()
					}
					// keep reading: pongs are only processed inside Read
					for {
						if _, _, err := ws.Read(ctx); err != nil {
							_ = conn.Close()
							return
						}
					}
				}
			}
		}()
		_, _ = io.Copy(websocket.NetConn(ctx, ws, websocket.MessageBinary), liveReader{conn, g})
		if g.Live() { // else the guard closes it, with its reason
			_ = ws.Close(websocket.StatusNormalClosure, "") // the tile ended: a clean end, not a dropped line
		}
		return nil
	}).Q("container", "port").Describe(
		"A websocket upgrade: each socket is one TCP connection to the port in one replica; binary frames are the bytes " +
			"both ways, a text frame {\"type\":\"eof\"} half-closes the client's side. The port reached comes back in the " +
			"X-Stackr-Port response header.")
}

// liveReader hands on nothing read after access ended.
type liveReader struct {
	r io.Reader
	g *stream.Guard
}

func (l liveReader) Read(p []byte) (int, error) {
	n, err := l.r.Read(p)
	if !l.g.Live() {
		return 0, l.g.Cause()
	}
	return n, err
}

// Terminal is an interactive shell in one replica over a websocket
// (?container=, ?shell=). Binary frames are the terminal's bytes both ways;
// a text frame {"type":"resize","cols":n,"rows":n} in resizes it; the last
// frame out is text {"type":"exit","code":n}. Everything that can fail
// (no replica, a system container, exec create) answers an HTTP status
// before the upgrade.
func (h *H) Terminal() Endpoint {
	return Streamed("websocket", func(c *echo.Context) error {
		if err := stream.Check(c); err != nil {
			return err
		}
		g, release, err := stream.Open(c)
		if err != nil {
			return err
		}
		defer release()
		conn, resize, end, err := h.Orch.Shell(g.Context(),
			who(c), tileID(c), c.QueryParam("container"), c.QueryParam("shell"))
		if err != nil {
			return cmp.Or(g.Refused(), err)
		}
		finish := sync.OnceValue(end)
		// from the guard itself: both pumps may be stuck
		g.OnCut(func(error) { g.Go(func() { finish() }) })
		if err := g.Refused(); err != nil {
			return err
		}
		ws, ctx, done, err := stream.Socket(c)
		if err != nil {
			finish()
			return nil
		}
		defer done()
		ws.SetReadLimit(1 << 20)
		out, gone := make(chan struct{}), make(chan struct{})
		go func() { // the shell's bytes to the client
			defer close(out)
			buf := make([]byte, 32<<10)
			for {
				n, err := conn.Read(buf)
				if !g.Live() {
					return
				}
				if n > 0 && ws.Write(ctx, websocket.MessageBinary, buf[:n]) != nil {
					return
				}
				if err != nil {
					return
				}
			}
		}()
		go func() { // the client's keys and resizes to the shell
			defer close(gone)
			for {
				typ, b, err := ws.Read(ctx)
				if err != nil {
					return
				}
				if !g.Live() {
					continue // read on: the close handshake is answered here
				}
				if typ == websocket.MessageBinary {
					if _, err := conn.Write(b); err != nil {
						return
					}
					continue
				}
				var m struct {
					Type       string
					Cols, Rows uint
				}
				if json.Unmarshal(b, &m) == nil && m.Type == "resize" && m.Cols > 0 && m.Rows > 0 {
					_ = resize(m.Cols, m.Rows)
				}
			}
		}()
		select {
		case <-g.Context().Done(): // done() waits for the guard's close
		case <-out: // the shell ended: tell the client how
			if !g.Live() {
				return nil
			}
			code := finish()
			msg, _ := json.Marshal(map[string]any{"type": "exit", "code": code})
			_ = ws.Write(ctx, websocket.MessageText, msg)
			_ = ws.Close(websocket.StatusNormalClosure, "")
		case <-gone:
			finish()
		}
		return nil
	}).Q("container", "shell").Describe(
		"A websocket upgrade: binary frames are the terminal's bytes both ways; a text frame " +
			"{\"type\":\"resize\",\"cols\":n,\"rows\":n} resizes it, and the last frame out is text {\"type\":\"exit\",\"code\":n}.")
}
