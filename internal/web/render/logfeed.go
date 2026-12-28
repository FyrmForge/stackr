package render

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/ui/components"
)

// maxLogLine is how much of one line a view gets.
const maxLogLine = 64 << 10

// LogView splits docker's stream mark and RFC 3339 timestamp off a line when
// there is one, and cuts a very long line; NewLogLine reads the level.
func LogView(l string) components.LogLineView {
	cut := len(l) > maxLogLine
	if cut {
		n := maxLogLine
		for n > 0 && !utf8.RuneStart(l[n]) {
			n--
		}
		l = l[:n]
	}
	rest := l
	for _, mark := range []string{"O ", "E "} { // docker's stdout / stderr mark
		if s, ok := strings.CutPrefix(l, mark); ok {
			rest = s
		}
	}
	at, text := time.Time{}, l
	if ts, msg, ok := strings.Cut(rest, " "); ok {
		if t, err := time.Parse(time.RFC3339Nano, ts); err == nil {
			at, text = t, msg
		}
	}
	v := components.NewLogLine(at, text)
	v.Cut = cut
	return v
}

// The gap rows are rendered ahead: a socket asks for one under its lock.
var oneGap, manyGap = gapRow(1), gapRow(gapMark)

const gapMark = 987654321

func gapRow(n int) stream.HTML {
	h, _ := Event(context.Background(), components.LogGap(n))
	return h
}

// LogGap is the row that stands for n dropped lines.
func LogGap(n int) stream.HTML {
	if n == 1 {
		return oneGap
	}
	return stream.HTML(strings.Replace(string(manyGap), strconv.Itoa(gapMark), strconv.Itoa(n), 1))
}

// LogFeed makes one view's rows. A container line's id is "container|newest
// timestamp|lines sent with it", so a viewer that comes back gets what is new.
// The newest, not the line's own: stdout and stderr arrive slightly out of
// order, and an older id would send lines twice.
// ponytail: a line older than the newest that was still on its way when the
// viewer dropped is not sent again.
type LogFeed struct {
	last    string // what the viewer sent back
	src     string // the container followed; "" for a run log, which cannot resume
	resumed bool
	at      time.Time // the newest stamp sent
	sent    int       // lines sent stamped at
	from    time.Time // where the viewer left off
	skip    int       // lines stamped from that it has
}

// NewLogFeed takes the viewer's Last-Event-ID, "" on its first visit.
func NewLogFeed(last string) *LogFeed { return &LogFeed{last: last} }

// Since is told which container is followed and answers from when to read;
// zero for the usual tail.
func (f *LogFeed) Since(container string) time.Time {
	f.src = container
	p := strings.Split(f.last, "|")
	if len(p) != 3 || p[0] != container {
		return time.Time{}
	}
	ns, err1 := strconv.ParseInt(p[1], 10, 64)
	n, err2 := strconv.Atoi(p[2])
	if err1 != nil || err2 != nil || ns <= 0 || n <= 0 {
		return time.Time{}
	}
	f.resumed, f.at, f.sent, f.skip = true, time.Unix(0, ns), n, n
	f.from = f.at
	return f.at
}

// Reset says the rows do not continue what the viewer holds.
func (f *LogFeed) Reset() bool { return !f.resumed }

// id is the id of the next line to send, or false for one the viewer has.
func (f *LogFeed) id(at time.Time) (string, bool) {
	// "-" is an id no resume takes: what the viewer holds cannot be continued
	if f.src == "" || at.IsZero() {
		return "-", true
	}
	if f.skip > 0 && at.Equal(f.from) {
		f.skip--
		return "", false
	}
	switch {
	case at.After(f.at):
		f.at, f.sent = at, 1
	case at.Equal(f.at):
		f.sent++
	}
	return f.src + "|" + strconv.FormatInt(f.at.UnixNano(), 10) + "|" + strconv.Itoa(f.sent), true
}

// Rows renders lines until they end or done closes.
func (f *LogFeed) Rows(ctx context.Context, lines <-chan string, done <-chan struct{}) <-chan stream.Line {
	out := make(chan stream.Line)
	go func() {
		defer close(out)
		// outside echo's Recover; a panic of one line is row's to catch
		defer func() {
			if r := recover(); r != nil {
				slog.Error("render: log view panicked", "panic", r, "stack", string(debug.Stack()))
			}
		}()
		first, gap, logged := f.resumed, false, false
		for {
			select {
			case l, ok := <-lines:
				if !ok {
					return
				}
				b, id, err := f.row(ctx, l, &first, &gap)
				if ctx.Err() != nil {
					return // the viewer left: no fault of the line
				}
				if err != nil && !logged {
					logged = true // once a view, a container can print many
					slog.Error("render: log line skipped", "err", err)
				}
				if err != nil || id == "" {
					continue
				}
				gap = false
				select {
				case out <- stream.Line{HTML: b, ID: id}:
				case <-done:
					return
				}
			case <-done:
				return
			}
		}
	}()
	return out
}

// row renders one line; id "" is a line the viewer has. A panic is the line's
// error: this is outside echo's Recover, and it parses what a container
// printed. gap stays set until a row carries it.
func (f *LogFeed) row(ctx context.Context, l string, first, gap *bool) (b stream.HTML, id string, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v\n%s", r, debug.Stack())
		}
	}()
	v := LogView(l)
	// A resume starts with the line the viewer left off at. A newer one first
	// means the bounded tail or a rotation cut some off.
	*gap = *gap || *first && v.Time.After(f.from)
	*first = false
	// counted even if it fails to render: docker sends it again on a resume
	id, news := f.id(v.Time)
	if !news {
		return "", "", nil
	}
	b, err = Event(ctx, components.LogLine(v))
	if err == nil && *gap {
		var missing stream.HTML
		missing, err = Event(ctx, components.LogMissing())
		b = missing + b
	}
	return b, id, err
}
