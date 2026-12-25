package stream

import (
	"log/slog"
	"runtime/debug"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/FyrmForge/stackr/internal/api/stream/wire"
)

// The log side of a socket's sink. A log source is never held back: rows wait
// here, the oldest go when there are too many, and one flusher per socket
// queues a batch per view when the socket has room.
const (
	flushEvery = 100 * time.Millisecond
	maxRows    = 1000
	// encoded size of a view's rows, leaving room in a 1 MiB frame for the
	// envelope and the gap row
	maxRowBytes = 1<<20 - 4<<10
	// rows of one batch, so that a slow link gets it within writeLimit; a
	// larger single row goes alone
	maxBatchBytes = 256 << 10
	// all views of one socket together, so that no user can pile up memory
	maxSocketLogBytes = 8 << 20
)

type logRow struct {
	html, id string
	size     int // as encoded in the frame
}

// logBuf is guarded by mux.mu.
type logBuf struct {
	rows    []logRow
	size    int
	dropped int
	reset   bool // a "reset" goes before the next batch
	gap     func(int) HTML
}

func (b *logBuf) pending() bool { return b.reset || b.dropped > 0 || len(b.rows) > 0 }

// buffer makes s a log sub.
func (s *sub) buffer(reset bool, gap func(int) HTML) {
	m := s.m
	m.mu.Lock()
	defer m.mu.Unlock()
	s.log = &logBuf{reset: reset, gap: gap}
	if !m.flushing {
		m.flushing = true
		m.wg.Add(1) // safe: the calling handler is still counted
		go m.flush()
	}
}

// line keeps one row for the next batch. It never waits.
func (s *sub) line(l Line) error {
	html := eventData.Replace(string(l.HTML))
	enc, err := wire.Encode(html)
	if err != nil {
		return err
	}
	s.m.mu.Lock()
	defer s.m.mu.Unlock()
	if err := s.refusal(); err != nil {
		return err
	}
	b, size := s.log, len(enc)-2
	if size > maxRowBytes { // no frame could carry it
		b.dropped++
		return nil
	}
	b.rows = append(b.rows, logRow{html, l.ID, size})
	b.size += size
	for len(b.rows) > maxRows || b.size > maxRowBytes {
		b.dropOldest()
	}
	s.m.trimLogs()
	return nil
}

func (b *logBuf) dropOldest() {
	b.size -= b.rows[0].size
	b.rows[0] = logRow{}
	b.rows = b.rows[1:]
	b.dropped++
}

// trimLogs keeps the views of the socket within their shared budget: the
// biggest one loses its oldest rows. Called with mu held.
func (m *mux) trimLogs() {
	for {
		total := 0
		var big *logBuf
		for _, s := range m.subs {
			if s.log != nil {
				total += s.log.size
				if big == nil || s.log.size > big.size {
					big = s.log
				}
			}
		}
		if total <= maxSocketLogBytes {
			return
		}
		big.dropOldest()
	}
}

// flushRows queues what s holds if the socket has room, and reports whether
// nothing is left to wait for. Called with mu held, so that taking the rows
// and queuing them is one step and "end" cannot overtake them.
func (s *sub) flushRows() bool {
	b := s.log
	if s.refusal() != nil {
		return true
	}
	if b.reset {
		if !s.offer("reset", "null", "") {
			return false
		}
		b.reset = false
	}
	if !b.pending() {
		return true
	}
	n, size := 0, 0
	for n < len(b.rows) && (n == 0 || size+b.rows[n].size <= maxBatchBytes) {
		size += b.rows[n].size
		n++
	}
	// before the batch is built: a full queue must not cost an encode a tick
	if s.m.events >= maxEvents || s.m.bytes+size > maxBytes {
		return false
	}
	var data strings.Builder
	last := ""
	if b.dropped > 0 {
		data.WriteString(string(b.gap(b.dropped)))
	}
	for _, r := range b.rows[:n] {
		data.WriteString(r.html)
		last = r.id
	}
	if !s.offer("line", data.String(), last) {
		return false
	}
	clear(b.rows[:n])
	b.rows, b.size, b.dropped = b.rows[n:], b.size-size, 0
	return len(b.rows) == 0
}

// offer queues one event frame if it fits now. Called with mu held.
func (s *sub) offer(name, data, last string) bool {
	m := s.m
	f, err := wire.Encode(wire.EventFrame{Op: "event", ID: s.id, Kind: s.kind, Event: name, Data: data, Last: last})
	if err != nil {
		return true // plain strings and numbers
	}
	if m.events >= maxEvents || m.bytes+len(f) > maxBytes {
		return false
	}
	m.push(frame{id: s.id, b: f, event: true})
	return true
}

// drain sends the last rows of a source that ended, waiting for room.
func (s *sub) drain() {
	m := s.m
	m.mu.Lock()
	defer m.mu.Unlock()
	for !s.flushRows() {
		wake := m.wake
		m.mu.Unlock()
		select {
		case <-wake:
		case <-s.ctx.Done():
		}
		m.mu.Lock()
	}
}

// flush sends a batch per log view each tick. The map's random order is the
// turn taking.
func (m *mux) flush() {
	defer m.wg.Done()
	// outside echo's Recover, and gap is the caller's code
	defer func() {
		if r := recover(); r != nil {
			slog.Error("stream: log flush panicked", "panic", r, "stack", string(debug.Stack()))
			m.end(websocket.StatusInternalError, "log flush failed")
		}
	}()
	tick := time.NewTicker(flushEvery)
	defer tick.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-tick.C:
			m.flushAll()
		}
	}
}

func (m *mux) flushAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.subs {
		if s.log != nil && s.log.pending() {
			s.flushRows()
		}
	}
}
