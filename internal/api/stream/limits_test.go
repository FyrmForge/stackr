package stream

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/api/stream/wire"
)

// A quiet socket says it is alive every 15 s, and a write puts that off.
func TestMuxBeat(t *testing.T) {
	bubble(t, func(t *testing.T) {
		p, _, _ := dial(t, panel(func(*echo.Context) error { return nil }), nil)
		beatAt := func(start time.Time, want time.Duration) {
			t.Helper()
			select {
			case b := <-p.out:
				if string(b) != `{"op":"beat"}` || time.Since(start) != want {
					t.Fatalf("frame %s after %s, want a beat after %s", b, time.Since(start), want)
				}
			case <-time.After(time.Minute):
				t.Fatal("no beat")
			}
		}
		beatAt(time.Now(), 15*time.Second)
		beatAt(time.Now(), 15*time.Second)
		time.Sleep(10 * time.Second)
		p.sub(t, 1, "bad")
		p.want(t, "closed 1 404")
		beatAt(time.Now(), 15*time.Second)
	})
}

// A batch stays small enough for a slow link: the rest follows, in order and
// whole, and a row larger than a batch goes alone.
func TestLogsBatchBytes(t *testing.T) {
	bubble(t, func(t *testing.T) {
		src, stopped := sources("a")
		p, _, _ := dial(t, logPanel(allow, src, stopped), nil)
		p.sub(t, 1, "/t/logs?n=a")
		p.want(t, "open 1 logs")
		row := func(i, pad int) Line {
			return Line{HTML: HTML(strconv.Itoa(i) + " " + strings.Repeat("x", pad) + ";"), ID: strconv.Itoa(i)}
		}
		for i := range 10 {
			src["a"] <- row(i, 60<<10)
		}
		src["a"] <- row(10, 300<<10)
		close(src["a"])
		var seen []string
		for {
			g := p.recv(t)
			if g.Event == "end" {
				break
			}
			rows := strings.Split(strings.TrimSuffix(g.Data, ";"), ";")
			if len(g.Data) > 256<<10+len(rows) && len(rows) != 1 {
				t.Errorf("batch of %d rows, %d bytes", len(rows), len(g.Data))
			}
			for _, r := range rows {
				n, _, _ := strings.Cut(r, " ")
				seen = append(seen, n)
			}
			if g.Last != seen[len(seen)-1] {
				t.Errorf("last %q after row %s", g.Last, seen[len(seen)-1])
			}
		}
		if got := strings.Join(seen, ","); got != "0,1,2,3,4,5,6,7,8,9,10" {
			t.Errorf("rows %s", got)
		}
	})
}

// All views of a socket share one budget, taken from the biggest.
func TestLogsSocketBudget(t *testing.T) {
	bubble(t, func(t *testing.T) {
		names := []string{"0", "1", "2", "3", "4", "5", "6", "7", "8", "9", "10", "11"}
		src, _ := sources(names...)
		stopped := make(chan string, len(names))
		p, m, _ := dial(t, logPanel(allow, src, stopped), nil)
		for i, n := range names {
			p.sub(t, i+1, "/t/logs?n="+n)
			p.want(t, "open "+strconv.Itoa(i+1)+" logs")
		}
		big := HTML(strings.Repeat("x", 4<<10) + ";")
		for range 400 { // the reader reads nothing: the queue fills, then rows wait
			for _, n := range names {
				src[n] <- Line{HTML: big}
			}
		}
		synctest.Wait()
		m.mu.Lock()
		total, dropped := 0, 0
		for _, s := range m.subs {
			total += s.log.size
			dropped += s.log.dropped
		}
		m.mu.Unlock()
		if total > 8<<20 || dropped == 0 {
			t.Errorf("%d bytes waiting, %d rows dropped", total, dropped)
		}
	})
}

// A panic while a batch is built ends that socket, not the panel.
func TestLogsFlushPanic(t *testing.T) {
	bubble(t, func(t *testing.T) {
		src := make(chan Line, 2000)
		e := echo.New()
		e.Use(func(next echo.HandlerFunc) echo.HandlerFunc {
			return func(c *echo.Context) error { allow(c); return next(c) }
		})
		e.Use(Allow)
		GET(e.Group("/t"), "/logs", wire.Logs, func(c *echo.Context) error {
			return LinesID(c, src, func() {}, false, func(int) HTML { panic("boom") })
		})
		p, _, _ := dial(t, e, nil)
		p.sub(t, 1, "/t/logs")
		p.want(t, "open 1 logs")
		for range maxRows + 1 {
			src <- Line{HTML: "1;"}
		}
		select {
		case <-p.closed:
		case <-time.After(time.Second):
			t.Fatal("socket still open")
		}
		if c := websocket.StatusCode(p.code.Load()); c != websocket.StatusInternalError {
			t.Errorf("close code %d", c)
		}
	})
}

// An https page on a panel configured for http is told what to fix, once.
func TestCheckBrowserSchemeWarning(t *testing.T) {
	var log bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&log, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	schemeWarned = sync.Once{}
	for _, origin := range []string{"https://evil.example", "https://panel.example", "https://panel.example"} {
		r := httptest.NewRequest("GET", "http://panel.example/-/live/ui", nil)
		for k, v := range map[string]string{
			"Connection": "upgrade", "Upgrade": "websocket", "Origin": origin,
			"Sec-WebSocket-Version": "13", "Sec-WebSocket-Key": "AAAAAAAAAAAAAAAAAAAAAA==",
		} {
			r.Header.Set(k, v)
		}
		if CheckBrowser(echo.New().NewContext(r, httptest.NewRecorder()), false) == nil {
			t.Fatalf("%s accepted", origin)
		}
	}
	var line struct{ Msg string }
	if n := strings.Count(log.String(), "\n"); n != 1 {
		t.Fatalf("%d warnings: %s", n, log.String())
	}
	if err := json.Unmarshal(log.Bytes(), &line); err != nil || !strings.Contains(line.Msg, "BASE_URL") {
		t.Errorf("warning %q", line.Msg)
	}
}
