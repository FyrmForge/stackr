// Package stream is the API's long responses: server-sent events for job
// and log follows, a raw pipe for exec. Transport only; the handlers pass
// in the verb.
package stream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/labstack/echo/v5"
)

// Heartbeat keeps idle proxies from closing a quiet stream.
var Heartbeat = 15 * time.Second

// PollEvery is how often a job follow re-reads the job.
var PollEvery = 500 * time.Millisecond

// detach keeps the stream's own work running past request-context errors so
// it can finish its last write; gone reports that the client left or access
// ended, which ends the loop. The context ends with the guard.
// ponytail: a stream lives until its end or a failed write; a server-wide
// cap on open streams if they pile up.
func detach(c *echo.Context, g *Guard) (ctx context.Context, gone func() bool) {
	if s := sinkOf(c); s != nil {
		g.OnCut(func(cause error) { s.cut(errors.Is(cause, ErrRevoked)) })
	}
	req := c.Request().Context()
	return g.Context(), func() bool { return errors.Is(req.Err(), context.Canceled) || stopped() || !g.Live() }
}

// cutWrites frees a write stuck on a slow reader when the stream is cut.
func cutWrites(c *echo.Context, g *Guard) {
	rc := http.NewResponseController(c.Response())
	g.OnCut(func(error) { _ = rc.SetWriteDeadline(time.Now()) })
}

// pause waits one poll, or less when access ends.
func pause(g *Guard) {
	select {
	case <-time.After(PollEvery):
	case <-g.Context().Done():
	}
}

var (
	stopping = make(chan struct{})
	stopOnce sync.Once
)

// Stop ends every open stream at its next poll. The server calls it on
// shutdown, which otherwise waits its whole timeout on the browsers
// holding one open.
func Stop() {
	stopOnce.Do(func() { close(stopping) })
	cancelSockets()
}

func stopped() bool {
	select {
	case <-stopping:
		return true
	default:
		return false
	}
}

// head reports a HEAD request: echo runs the GET handler for it and drops
// the writes, so a helper sends its headers and returns, never looping.
func head(c *echo.Context) bool { return c.Request().Method == http.MethodHead }

func start(c *echo.Context) {
	h := c.Response().Header()
	h.Set(echo.HeaderContentType, "text/event-stream")
	h.Set(echo.HeaderCacheControl, "no-cache")
	h.Set("X-Accel-Buffering", "no")
	c.Response().WriteHeader(http.StatusOK)
	if s := sinkOf(c); s != nil {
		kind, _ := KindOf(c)
		s.open(kind)
		return
	}
	flush(c)
}

// HTML is an event body sent as is, one data: line per line: the web's
// streams send rendered templ for htmx to swap. Everything else is JSON.
type HTML string

// dataLines turns every line end of an HTML body (a carriage return counts as
// one in SSE, as does a line feed) into a new data: line, so a body can never
// end the frame or start another field.
var dataLines = strings.NewReplacer("\r\n", "\ndata: ", "\r", "\ndata: ", "\n", "\ndata: ")

func event(c *echo.Context, name string, v any) error { return eventID(c, name, "", v) }

// eventID is event with an SSE id: line, so a reconnecting client sends it
// back as Last-Event-ID.
func eventID(c *echo.Context, name, id string, v any) error {
	if s := sinkOf(c); s != nil {
		return s.event(name, id, v)
	}
	b, err := json.Marshal(v)
	if h, ok := v.(HTML); ok {
		b, err = []byte(dataLines.Replace(string(h))), nil
	}
	if err != nil {
		return err
	}
	if id != "" {
		id = "id: " + id + "\n"
	}
	if _, err := fmt.Fprintf(c.Response(), "%sevent: %s\ndata: %s\n\n", id, name, b); err != nil {
		return err
	}
	flush(c)
	return nil
}

// failed ends a stream that broke after its first byte with an "error"
// event shaped like the API's error body (error, status, code), since the
// 200 is long sent.
func failed(c *echo.Context, err error) error {
	if s := sinkOf(c); s != nil {
		s.fail("stream: failed", "kind", s.kind, "err", err)
		return nil
	}
	return event(c, "error", map[string]any{"error": err.Error(), "status": http.StatusInternalServerError, "code": "internal"})
}

func ping(c *echo.Context) error {
	if sinkOf(c) != nil {
		return nil // the socket has its own
	}
	if _, err := io.WriteString(c.Response(), ": ping\n\n"); err != nil {
		return err
	}
	flush(c)
	return nil
}

// Poll follows something read by offset: poll returns what to send, the
// next offset and whether it has ended. An "update" event goes out whenever
// the offset or a payload's PollState changes, and once more at the end ("end"). Each update carries
// its offset as the SSE id; a client back with Last-Event-ID resumes there.
func Poll(c *echo.Context, poll func(ctx context.Context, offset int64) (v any, next int64, end bool, err error)) error {
	return pollAs(c, "update", true, poll)
}

// PollAs is Poll with the moving event named name, and no ids: its offset
// is a counter, not a place to resume from.
func PollAs(
	c *echo.Context,
	name string,
	poll func(ctx context.Context, offset int64) (v any, next int64, end bool, err error),
) error {
	return pollAs(c, name, false, poll)
}

func pollAs(
	c *echo.Context,
	name string,
	resumable bool,
	poll func(ctx context.Context, offset int64) (v any, next int64, end bool, err error),
) error {
	if head(c) {
		start(c)
		return nil
	}
	g, release, err := Open(c)
	if err != nil {
		return err
	}
	defer release()
	ctx, gone := detach(c, g)
	var from int64
	if resumable {
		from, _ = strconv.ParseInt(c.Request().Header.Get("Last-Event-ID"), 10, 64)
	}
	v, next, end, err := poll(ctx, max(from, 0))
	if !g.Live() {
		return g.Refused()
	}
	if err != nil {
		if ctx.Err() != nil && sinkOf(c) != nil {
			return nil // the socket let go under the poll
		}
		return err // before any byte: the JSON error path still applies
	}
	start(c)
	cutWrites(c, g)
	offset := int64(-1)
	lastWrite := time.Now()
	lastState := ""
	for {
		state := ""
		if value, ok := v.(interface{ PollState() string }); ok {
			state = value.PollState()
		}
		if !g.Live() {
			return nil
		}
		switch {
		case end:
			return event(c, "end", v)
		case next != offset || state != lastState:
			id := ""
			if resumable {
				id = strconv.FormatInt(next, 10)
			}
			if err := eventID(c, name, id, v); err != nil {
				return nil
			}
			offset, lastState, lastWrite = next, state, time.Now()
		case time.Since(lastWrite) > Heartbeat:
			if ping(c) != nil {
				return nil
			}
			lastWrite = time.Now()
		}
		if gone() {
			return nil
		}
		pause(g)
		if v, next, end, err = poll(ctx, offset); err != nil {
			if !g.Live() {
				return nil
			}
			return failed(c, err)
		}
	}
}

// Lines sends each line as a "line" event until the source closes or the
// client leaves; stop releases the source.
func Lines[T string | HTML](c *echo.Context, lines <-chan T, stop func()) error {
	return relay(c, lines, stop, func() (func(T) error, func()) {
		return func(l T) error { return event(c, "line", l) }, nil
	})
}

// Line is one rendered log row. ID is what a viewer coming back sends as
// Last-Event-ID.
type Line struct {
	HTML HTML
	ID   string
}

// LinesID is Lines for a log view that can resume. reset says first that the
// view must be emptied. On a socket the rows go in batches that never hold the
// source back; gap draws the row that stands for n dropped ones.
func LinesID(c *echo.Context, lines <-chan Line, stop func(), reset bool, gap func(n int) HTML) error {
	return relay(c, lines, stop, func() (func(Line) error, func()) {
		if s := sinkOf(c); s != nil {
			s.buffer(reset, gap)
			return s.line, s.drain
		}
		if reset {
			_ = event(c, "reset", nil)
		}
		return func(l Line) error { return eventID(c, "line", l.ID, l.HTML) }, nil
	})
}

// relay is the loop of Lines: begin runs once the stream is open and gives
// what takes a line and, if any, what runs before "end".
func relay[T any](c *echo.Context, lines <-chan T, stop func(), begin func() (send func(T) error, finish func())) error {
	defer stop()
	if head(c) {
		start(c)
		return nil
	}
	g, release, err := Open(c)
	if err != nil {
		return err
	}
	defer release()
	_, gone := detach(c, g)
	start(c)
	cutWrites(c, g)
	send, finish := begin()
	tick := time.NewTicker(Heartbeat)
	defer tick.Stop()
	// A cancelled request lets go of the source at once; a deadline does not.
	// A socket's subscription ends by that alone, not by the process channel.
	req := c.Request().Context()
	left, quit := req.Done(), stopping
	if sinkOf(c) != nil {
		quit = nil
	}
	for {
		select {
		case <-left:
			if errors.Is(req.Err(), context.Canceled) {
				return nil
			}
			left = nil
		case l, ok := <-lines:
			// cut, or left: then the source closed because of it
			if g.Context().Err() != nil {
				return nil
			}
			if !ok {
				if finish != nil {
					finish()
				}
				return event(c, "end", nil)
			}
			if send(l) != nil {
				return nil
			}
		case <-tick.C:
			if ping(c) != nil || gone() {
				return nil
			}
		case <-g.Context().Done():
			return nil
		case <-quit:
			return nil
		}
	}
}

// Pipe copies r to the response as it comes, flushing each read.
func Pipe(c *echo.Context, contentType string, r io.Reader) error {
	if head(c) {
		c.Response().Header().Set(echo.HeaderContentType, contentType)
		c.Response().WriteHeader(http.StatusOK)
		return nil // r stays the caller's to close
	}
	g, release, err := Open(c)
	if err != nil {
		return err
	}
	defer release()
	c.Response().Header().Set(echo.HeaderContentType, contentType)
	c.Response().WriteHeader(http.StatusOK)
	cutWrites(c, g)
	if rd, ok := r.(io.Closer); ok {
		g.OnCut(func(error) { _ = rd.Close() })
	}
	buf := make([]byte, 32*1024)
	for {
		n, err := r.Read(buf)
		if !g.Live() {
			return nil
		}
		if n > 0 {
			if _, werr := c.Response().Write(buf[:n]); werr != nil {
				return nil
			}
			flush(c)
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return nil // the status is sent; the cut stream is the signal
		}
	}
}

// Msg is one named event of a Watch.
type Msg struct {
	Name string
	Body any
}

// ErrEnd is what a Watch poll returns to end the stream cleanly: whatever the
// last poll returned has been sent, nothing is added. From the first poll it
// is a 204.
var ErrEnd = errors.New("stream: end")

// Watch sends what poll returns, each PollEvery, until the client leaves
// or a write fails; a quiet stream gets the heartbeat. For streams with
// many event names (a canvas's "footer:<id>" and "graph").
//
// The poll's ctx ends when the client leaves (not at the server's request
// timeout, which is a deadline), so a read in flight for a gone viewer stops
// instead of finishing.
func Watch(c *echo.Context, poll func(ctx context.Context) ([]Msg, error)) error {
	if head(c) {
		start(c)
		return nil
	}
	g, release, err := Open(c)
	if err != nil {
		return err
	}
	defer release()
	ctx, gone := detach(c, g)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	req := c.Request().Context()
	go func() {
		select {
		case <-req.Done():
			if errors.Is(req.Err(), context.Canceled) {
				cancel()
			}
		case <-ctx.Done():
		}
	}()
	ms, err := poll(ctx)
	if !g.Live() {
		return g.Refused()
	}
	if err != nil {
		if gone() {
			return nil
		}
		// Nothing to follow: a 204 stops a bare EventSource. The htmx sse
		// extension (STACKR_LIVE=sse) opens a new one instead, at most every
		// 4 s, while the element stays on the page.
		if errors.Is(err, ErrEnd) {
			return c.NoContent(http.StatusNoContent)
		}
		return err
	}
	start(c)
	last, _ := c.Get(lastWordKey).(func() []Msg)
	rc := http.NewResponseController(c.Response())
	g.OnCut(func(cause error) {
		by := time.Now()
		if last != nil && errors.Is(cause, ErrRevoked) {
			by = by.Add(closeWait)
		}
		_ = rc.SetWriteDeadline(by)
	})
	// bye sends the last word of a stream whose access ended
	bye := func() error {
		if last != nil && errors.Is(g.Cause(), ErrRevoked) {
			if s := sinkOf(c); s != nil {
				s.lastWord()
				// no write deadline reaches a socket, and event waits for room
				defer time.AfterFunc(closeWait, s.cancel).Stop()
			}
			for _, m := range last() {
				if event(c, m.Name, m.Body) != nil {
					break
				}
			}
		}
		return nil
	}
	lastWrite := time.Now()
	for {
		if !g.Live() {
			return bye()
		}
		for _, m := range ms {
			if event(c, m.Name, m.Body) != nil {
				return bye() // access may have ended while it waited for room
			}
			lastWrite = time.Now()
		}
		if time.Since(lastWrite) > Heartbeat {
			if ping(c) != nil {
				return nil
			}
			lastWrite = time.Now()
		}
		if gone() {
			return bye()
		}
		pause(g)
		if !g.Live() {
			return bye()
		}
		if ms, err = poll(ctx); err != nil {
			if !g.Live() {
				return bye()
			}
			if gone() || errors.Is(err, ErrEnd) {
				return nil
			}
			return failed(c, err)
		}
	}
}

// flush pushes buffered bytes to the client; echo v5's c.Response() is a plain
// http.ResponseWriter, so the controller finds the Flusher through the wrappers.
func flush(c *echo.Context) { _ = http.NewResponseController(c.Response()).Flush() }

// Mark is the short name of a state's text: what a page gives its stream
// (?was=) for the state it drew. A hash, so the state itself never rides in a URL.
func Mark(state string) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(state))
	return strconv.FormatUint(h.Sum64(), 36)
}

// Flips polls read at most every `every` and sends one name event each time
// the state's Mark moves. The first read is compared with was, the mark of
// what the page drew, so a change between draw and connect is not lost; with
// no was (""), the first read is the base and nothing is sent for it. A failed
// read keeps the last state and is tried again at the next poll.
func Flips(name string, every time.Duration, was string, read func(ctx context.Context) (string, error)) func(context.Context) ([]Msg, error) {
	var last time.Time
	return func(ctx context.Context) ([]Msg, error) {
		if time.Since(last) < every {
			return nil, nil
		}
		last = time.Now()
		s, err := read(ctx)
		if err != nil {
			return nil, nil
		}
		now := Mark(s)
		moved := was != "" && now != was
		was = now
		if !moved {
			return nil, nil
		}
		return []Msg{{Name: name, Body: HTML("changed")}}, nil
	}
}
