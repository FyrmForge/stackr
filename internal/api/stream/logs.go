package stream

import (
	"maps"
	"slices"
	"strings"
	"time"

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
		b.size -= b.rows[0].size
		b.rows[0] = logRow{}
		b.rows = b.rows[1:]
		b.dropped++
	}
	return nil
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
	// before the batch is built: a full queue must not cost an encode a tick
	if s.m.events >= maxEvents || s.m.bytes+b.size > maxBytes {
		return false
	}
	var data strings.Builder
	last := ""
	if b.dropped > 0 {
		data.WriteString(string(b.gap(b.dropped)))
	}
	for _, r := range b.rows {
		data.WriteString(r.html)
		last = r.id
	}
	if !s.offer("line", data.String(), last) {
		return false
	}
	b.rows, b.size, b.dropped = nil, 0, 0
	return true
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

// flush sends a batch per log view each tick, in turn.
func (m *mux) flush() {
	defer m.wg.Done()
	tick := time.NewTicker(flushEvery)
	defer tick.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-tick.C:
		}
		m.mu.Lock()
		ids := slices.Sorted(maps.Keys(m.subs))
		from, _ := slices.BinarySearch(ids, m.turn+1)
		first := true
		for _, id := range slices.Concat(ids[from:], ids[:from]) {
			s := m.subs[id]
			if s.log == nil || !s.log.pending() || !s.flushRows() {
				continue
			}
			if first { // the next tick starts after it
				m.turn, first = id, false
			}
		}
		m.mu.Unlock()
	}
}
