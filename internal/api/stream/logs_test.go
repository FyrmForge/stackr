package stream

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/api/stream/wire"
)

// logPanel serves /t/logs?n=: the source of view n is src[n]; stopped gets n
// when its follow is let go.
func logPanel(check func(*echo.Context), src map[string]chan Line, stopped chan string) *echo.Echo {
	e := echo.New()
	e.Use(func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error { check(c); return next(c) }
	})
	e.Use(Allow)
	GET(e.Group("/t"), "/logs", wire.Logs, func(c *echo.Context) error {
		n := c.QueryParam("n")
		return LinesID(c, src[n], func() { stopped <- n }, c.QueryParam("reset") != "",
			func(d int) HTML { return HTML("gap " + strconv.Itoa(d) + ";") })
	})
	return e
}

func sources(n ...string) (map[string]chan Line, chan string) {
	src := map[string]chan Line{}
	for _, k := range n {
		src[k] = make(chan Line, 20000)
	}
	return src, make(chan string, 8)
}

// count reads a line batch: the rows in it and what its gap row says.
func count(t *testing.T, data string) (rows, dropped int) {
	t.Helper()
	for _, p := range strings.Split(strings.TrimSuffix(data, ";"), ";") {
		if d, ok := strings.CutPrefix(p, "gap "); ok {
			n, err := strconv.Atoi(d)
			if err != nil {
				t.Fatal(err)
			}
			dropped += n
		} else if p != "" {
			rows++
		}
	}
	return rows, dropped
}

func TestLogsFlood(t *testing.T) {
	for _, tc := range []struct {
		name string
		n    int
		pad  int
	}{{"many lines", 10000, 0}, {"many bytes", 2000, 4 << 10}} {
		t.Run(tc.name, func(t *testing.T) {
			bubble(t, func(t *testing.T) {
				src, stopped := sources("a")
				p, _, _ := dial(t, logPanel(allow, src, stopped), nil)
				p.sub(t, 1, "/t/logs?n=a")
				p.want(t, "open 1 logs")
				start := time.Now()
				for i := range tc.n {
					src["a"] <- Line{HTML: HTML(fmt.Sprintf("%d%s;", i, strings.Repeat(`"`, tc.pad))), ID: strconv.Itoa(i)}
				}
				// a batch is bounded in bytes, so the rows may come in several
				rows, dropped, last := 0, 0, ""
				for n := 0; rows+dropped < tc.n; n++ {
					select {
					case b := <-p.out:
						if after := time.Since(start); n == 0 && after != 100*time.Millisecond {
							t.Errorf("first batch after %s, want 100ms", after)
						}
						if len(b) > 1<<20 {
							t.Errorf("frame of %d bytes", len(b))
						}
						var g got
						if err := json.Unmarshal(b, &g); err != nil {
							t.Fatal(err)
						}
						if n == 0 && !strings.HasPrefix(g.Data, "gap ") {
							t.Errorf("no gap row first: %.40q", g.Data)
						}
						r, d := count(t, g.Data)
						rows, dropped, last = rows+r, dropped+d, g.Last
					case <-time.After(time.Second):
						t.Fatal("no batch")
					}
				}
				if rows > 1000 || rows+dropped != tc.n || dropped == 0 {
					t.Errorf("%d rows, %d dropped of %d", rows, dropped, tc.n)
				}
				if last != strconv.Itoa(tc.n-1) {
					t.Errorf("last %q", last)
				}
				p.quiet(t)
			})
		})
	}
}

func TestLogsShortRunThenEnd(t *testing.T) {
	bubble(t, func(t *testing.T) {
		src, stopped := sources("a")
		p, _, _ := dial(t, logPanel(allow, src, stopped), nil)
		for _, l := range []string{"1;", "2\r\n;", "3;"} {
			src["a"] <- Line{HTML: HTML(l)}
		}
		close(src["a"])
		p.sub(t, 1, "/t/logs?n=a&reset=1")
		p.want(t, "open 1 logs", "event 1 reset null", "event 1 line 1;2\n;3;", "event 1 end null", "closed 1 0")
	})
}

// A stalled reader makes nothing wait: the source drains, the queue stays in
// bounds, and the quiet view is not starved by the flooding one.
func TestLogsStalledReaderAndQuietView(t *testing.T) {
	bubble(t, func(t *testing.T) {
		src, stopped := sources("loud", "quiet")
		p, m, _ := dial(t, logPanel(allow, src, stopped), nil)
		p.sub(t, 1, "/t/logs?n=loud")
		p.want(t, "open 1 logs")
		p.sub(t, 2, "/t/logs?n=quiet")
		p.want(t, "open 2 logs")
		big := HTML(strings.Repeat("x", 4<<10) + ";")
		for range 20 {
			for range 1000 {
				src["loud"] <- Line{HTML: big}
			}
			time.Sleep(100 * time.Millisecond)
		}
		synctest.Wait()
		if len(src["loud"]) != 0 {
			t.Fatal("the source waits for the reader")
		}
		if ev, b := held(m); ev > maxEvents || b > maxBytes {
			t.Fatalf("held %d frames, %d bytes", ev, b)
		}
		src["quiet"] <- Line{HTML: "q;"}
		// the loud view keeps producing while the reader reads, so the quiet
		// line has to come behind the loud batch in line, not after a stop
		for range 4 * maxEvents {
			for range 50 {
				src["loud"] <- Line{HTML: big}
			}
			if g := p.recv(t); g.ID == 2 {
				return
			}
		}
		t.Fatal("the quiet view's line never came")
	})
}

// slowRead lets 20 ms pass and reads at most one frame: a reader that frees
// room a frame at a time.
func slowRead(t *testing.T, p *pipe) (got, bool) {
	time.Sleep(150 * time.Millisecond)
	synctest.Wait()
	select {
	case b := <-p.out:
		var g got
		if err := json.Unmarshal(b, &g); err != nil {
			t.Fatal(err)
		}
		return g, true
	default:
		return got{}, false
	}
}

// Rows of the starvation tests, one to a batch. 15 small frames fill the
// queue so that each one read frees room for a small batch, not for a big one.
var (
	bigSmall = HTML(strings.Repeat("y", 132<<10) + ";")
	bigBig   = HTML(strings.Repeat("x", 250<<10) + ";")
)

// flooded is a socket whose queue three small views have filled; feed keeps
// them producing. View 1 is n and still quiet.
func flooded(t *testing.T, n string) (p *pipe, src map[string]chan Line, feed func()) {
	t.Helper()
	src, stopped := sources(n, "s1", "s2", "s3")
	p, m, _ := dial(t, logPanel(allow, src, stopped), nil)
	for i, v := range []string{n, "s1", "s2", "s3"} {
		p.sub(t, i+1, "/t/logs?n="+v)
		p.want(t, fmt.Sprintf("open %d logs", i+1))
	}
	feed = func() {
		for _, v := range []string{"s1", "s2", "s3"} {
			for range 3 {
				src[v] <- Line{HTML: bigSmall}
			}
		}
	}
	for range 3 * maxEvents {
		feed()
		time.Sleep(flushEvery)
	}
	if _, b := held(m); b <= maxBytes-len(bigSmall) {
		t.Fatalf("holds %d bytes, want the queue full", b)
	}
	return p, src, feed
}

// A slow reader must not keep a big batch from the room it waits for: small
// views that flood the socket queue behind it.
func TestLogsBigBatchNotStarved(t *testing.T) {
	bubble(t, func(t *testing.T) {
		p, src, feed := flooded(t, "big")
		served := 0
		for range 100 {
			src["big"] <- Line{HTML: bigBig}
			feed()
			if g, ok := slowRead(t, p); ok && g.ID == 1 {
				if served++; served == 3 {
					return
				}
			}
		}
		t.Fatalf("the big view got %d batches through, want it to keep coming", served)
	})
}

// Deterministic form of the starvation: a big batch waits for room, and the
// small batch that would fit in what is free must wait its turn.
func TestLogsWaiterFirstInLine(t *testing.T) {
	m := newMux(newPipe(), echo.New(), httptest.NewRequest("GET", "/", nil), anyKind)
	m.wake = make(chan struct{})
	view := func(id uint64, n, size int) *sub {
		s := &sub{m: m, id: id, ctx: context.Background(), openSent: true, kind: wire.Logs, log: &logBuf{}}
		for range n {
			s.log.rows = append(s.log.rows, logRow{html: strings.Repeat("x", size), size: size})
			s.log.size += size
		}
		m.subs[id] = s
		return s
	}
	big, small := view(1, 4, 60<<10), view(2, 1, 1<<10)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.bytes = maxBytes - 100<<10 // room for the small batch only
	if big.flushRows() {
		t.Fatal("the big batch queued without room")
	}
	if small.flushRows() {
		t.Fatal("the small batch took the room the big one waits for")
	}
	m.bytes = 0 // the reader frees room
	if !big.flushRows() {
		t.Fatal("the big batch still waits with room")
	}
	if len(m.q) != 1 {
		t.Fatalf("%d frames queued, want the big batch alone", len(m.q))
	}
}

// The last rows and the end of a source that finished get through a flooded
// socket too.
func TestLogsEndNotStarved(t *testing.T) {
	bubble(t, func(t *testing.T) {
		p, src, feed := flooded(t, "ended")
		for range 3 {
			src["ended"] <- Line{HTML: bigBig}
		}
		close(src["ended"])
		rows := 0
		for range 100 {
			feed()
			g, ok := slowRead(t, p)
			if !ok || g.ID != 1 {
				continue
			}
			if g.Event == "end" {
				if rows != 3 {
					t.Fatalf("end after %d of 3 rows", rows)
				}
				return
			}
			rows++
		}
		t.Fatalf("the end of the finished source never came, %d of 3 rows did", rows)
	})
}

// A view that waits for room and then goes away does not hold back the rest.
func TestLogsWaiterUnsubLetsGo(t *testing.T) {
	bubble(t, func(t *testing.T) {
		src, stopped := sources("big", "s1")
		p, _, _ := dial(t, logPanel(allow, src, stopped), nil)
		p.sub(t, 1, "/t/logs?n=big")
		p.want(t, "open 1 logs")
		p.sub(t, 2, "/t/logs?n=s1")
		p.want(t, "open 2 logs")
		bigRow := HTML(strings.Repeat("x", 60<<10) + ";")
		for range 60 { // no reads: the big view waits for room
			src["big"] <- Line{HTML: bigRow}
			time.Sleep(100 * time.Millisecond)
		}
		synctest.Wait()
		p.unsub(t, 1)
		src["s1"] <- Line{HTML: "s;"}
		for range 300 {
			if g, ok := slowRead(t, p); ok && g.ID == 2 {
				return
			}
		}
		t.Fatal("the other view waits behind the one that went away")
	})
}

func TestLogsUnsubLetsGo(t *testing.T) {
	bubble(t, func(t *testing.T) {
		src, stopped := sources("a")
		p, _, _ := dial(t, logPanel(allow, src, stopped), nil)
		p.sub(t, 1, "/t/logs?n=a")
		p.want(t, "open 1 logs")
		src["a"] <- Line{HTML: "1;"}
		p.unsub(t, 1)
		start := time.Now()
		<-stopped
		if after := time.Since(start); after != 0 {
			t.Errorf("follow let go after %s", after)
		}
		p.quiet(t)
		running(t, 0)
	})
}

// Lines still pending when access ends are thrown away, also while the end of
// the source waits for room behind a stalled reader.
func TestLogsRevokeDropsPending(t *testing.T) {
	for _, ended := range []bool{false, true} {
		t.Run(fmt.Sprintf("source ended %v", ended), func(t *testing.T) {
			bubble(t, func(t *testing.T) {
				src, stopped := sources("a")
				cr := newCred()
				p, _, _ := dial(t, logPanel(func(c *echo.Context) { SetRights(c, cr.rights("")) }, src, stopped), nil)
				p.sub(t, 1, "/t/logs?n=a")
				p.want(t, "open 1 logs")
				if ended { // fill the queue so that the last batch has to wait
					big := HTML(strings.Repeat("x", 4<<10) + ";")
					for range 3 {
						for range 250 {
							src["a"] <- Line{HTML: big}
						}
						time.Sleep(100 * time.Millisecond)
					}
				}
				src["a"] <- Line{HTML: "secret;"}
				if ended {
					close(src["a"])
				}
				synctest.Wait()
				cr.set(ErrRevoked, nil)
				cr.signal()
				synctest.Wait()
				for _, g := range p.drain(t) {
					if strings.Contains(g.Data, "secret") {
						t.Errorf("sent after the revoke: %.80s", g)
					}
				}
				running(t, 0)
			})
		})
	}
}

// Without a socket each line carries its id, and reset leads.
func TestLinesIDStream(t *testing.T) {
	ch := make(chan Line, 1)
	ch <- Line{HTML: "<i>a</i>", ID: "c|1|1"}
	close(ch)
	rec := httptest.NewRecorder()
	c := echo.New().NewContext(httptest.NewRequest("GET", "/", nil).WithContext(context.Background()), rec)
	allow(c)
	if err := LinesID(c, ch, func() {}, true, nil); err != nil {
		t.Fatal(err)
	}
	want := "event: reset\ndata: null\n\nid: c|1|1\nevent: line\ndata: <i>a</i>\n\nevent: end\ndata: null\n\n"
	if rec.Body.String() != want {
		t.Errorf("body %q, want %q", rec.Body.String(), want)
	}
}

// The API's log follow is Lines with strings: these are its bytes.
func TestLinesStreamBytes(t *testing.T) {
	ch := make(chan string, 2)
	ch <- "a"
	ch <- "b"
	close(ch)
	rec := httptest.NewRecorder()
	c := echo.New().NewContext(httptest.NewRequest("GET", "/", nil), rec)
	allow(c)
	if err := Lines(c, ch, func() {}); err != nil {
		t.Fatal(err)
	}
	want := "event: line\ndata: \"a\"\n\nevent: line\ndata: \"b\"\n\nevent: end\ndata: null\n\n"
	if rec.Body.String() != want {
		t.Errorf("body %q, want %q", rec.Body.String(), want)
	}
}
