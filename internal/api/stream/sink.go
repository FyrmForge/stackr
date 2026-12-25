package stream

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"reflect"
	"strings"

	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/api/stream/wire"
)

type sinkKey struct{}

// sinkOf is the socket subscription c runs for, or nil for a plain request.
func sinkOf(c *echo.Context) *sub {
	s, _ := c.Request().Context().Value(sinkKey{}).(*sub)
	return s
}

// sub is one subscription of a socket, and the sink its handler writes into.
// The fields after cancel are guarded by m.mu.
type sub struct {
	m      *mux
	id     uint64
	ctx    context.Context
	cancel context.CancelFunc

	kind     wire.Kind
	started  bool // the handler's stream began
	openSent bool // and the browser was told
	dropped  bool // unsubscribed: no frame of it may follow
	failed   bool
	isCut    bool
	revoked  bool
	final    bool // lastWord: events pass despite the cut

	log *logBuf // rows waiting for the next batch; nil unless a log
}

var (
	errRefused  = errors.New("stream: subscription takes no more events")
	errContract = errors.New("stream: event outside its contract")
	errTooBig   = errors.New("stream: frame too large")
)

// eventData is what a browser would see as e.data: SSE turns every line end of
// a body into a line feed.
var eventData = strings.NewReplacer("\r\n", "\n", "\r", "\n")

// fits reports whether the contract declares name with a body like v.
func fits(ct wire.Contract, name string, v any) bool {
	ev, ok := ct.Event(name)
	if !ok {
		return false
	}
	switch ev.Body {
	case wire.HTML:
		_, ok = v.(HTML)
	case wire.JSON:
		t := reflect.TypeOf(v)
		ok = false
		for _, want := range ev.Types {
			ok = ok || t == want
		}
	}
	return ok
}

// open tells the browser that the stream is running.
func (s *sub) open(kind wire.Kind) {
	s.m.mu.Lock()
	s.kind, s.started = kind, true
	full := false
	if !s.dropped && !s.isCut && !s.openSent {
		s.openSent = true
		full = s.m.control(s.id, wire.Open{Op: "open", ID: s.id, Kind: kind})
	}
	s.m.mu.Unlock()
	if full {
		s.m.flood()
	}
}

// refusal says why no event may be queued. Called with m.mu held.
func (s *sub) refusal() error {
	if s.dropped || s.failed || !s.openSent || (s.isCut && !s.final) || s.ctx.Err() != nil {
		return errRefused
	}
	return nil
}

// event queues one event, waiting while the socket's queue is full.
func (s *sub) event(name, last string, v any) error {
	m := s.m
	m.mu.Lock()
	err, kind := s.refusal(), s.kind
	m.mu.Unlock()
	if err != nil {
		return err
	}
	ct, _ := wire.For(kind)
	if !fits(ct, name, v) {
		s.fail("stream: event outside its contract", "kind", kind, "event", name)
		return errContract
	}
	var data string
	if h, ok := v.(HTML); ok {
		data = eventData.Replace(string(h))
	} else {
		b, err := json.Marshal(v)
		if err != nil {
			s.fail("stream: event body not encoded", "kind", kind, "event", name)
			return err
		}
		data = string(b)
	}
	b, err := wire.Encode(wire.EventFrame{Op: "event", ID: s.id, Kind: kind, Event: name, Data: data, Last: last})
	if err == nil && len(b) > maxBytes {
		err = errTooBig
	}
	if err != nil {
		s.fail("stream: event frame refused", "kind", kind, "event", name, "err", err)
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for {
		if err := s.refusal(); err != nil {
			return err
		}
		if m.events < maxEvents && m.bytes+len(b) <= maxBytes {
			m.push(frame{id: s.id, b: b, event: true})
			return nil
		}
		wake := m.wake
		m.mu.Unlock()
		select {
		case <-wake:
		case <-s.ctx.Done():
		}
		m.mu.Lock()
	}
}

// fail ends the sub with status 500. Once it was unsubscribed or cut, what
// its handler still runs into is of no interest.
func (s *sub) fail(msg string, args ...any) {
	if s.markFailed() {
		slog.Error(msg, args...)
	}
}

// markFailed reports whether this is what ends the sub.
func (s *sub) markFailed() bool {
	s.m.mu.Lock()
	defer s.m.mu.Unlock()
	first := !s.dropped && !s.isCut && !s.failed
	s.failed = s.failed || first
	return first
}

// cut is "access ended": queued events go at once and no more are taken. The
// sub closes with status 0 if revoked, 503 if access could not be checked.
// The first cause stays. The caller holds a lock of its own, so this never
// blocks on the socket and calls nothing outside it. It does not end the
// handler: that is the caller's cancel.
func (s *sub) cut(revoked bool) {
	s.m.mu.Lock()
	defer s.m.mu.Unlock()
	if s.isCut {
		return
	}
	s.isCut, s.revoked = true, revoked
	s.m.purge(func(f frame) bool { return f.id == s.id && f.event })
}

// lastWord lets a revoked sub's handler send its final events.
func (s *sub) lastWord() {
	s.m.mu.Lock()
	defer s.m.mu.Unlock()
	s.final = s.revoked
}
