package web_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"

	"github.com/FyrmForge/stackr/internal/api/stream/wire"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
	"github.com/FyrmForge/stackr/internal/web/webtest"
)

const logURL = "/acme/shop/dev/-/tiles/api/logs/stream"

// logSite is a site whose tile has one replica, its log fed by the test.
type logSite struct {
	*webtest.Site
	id      string
	lines   chan string
	since   atomic.Int64 // unix nanos the last follow asked for, 0 = the tail
	stopped atomic.Int64
}

func newLogSite(t *testing.T) *logSite {
	t.Helper()
	s := &logSite{Site: webtest.New(t), lines: make(chan string, 4000)}
	s.Replica(s.Tile.ID, "10.0.0.2")
	s.id = "c-" + s.Tile.ID
	s.Docker.StreamFn = func(ctx context.Context, _ string) (<-chan string, func(), error) {
		s.since.Store(0)
		if at, ok := servicetest.LogsSince(ctx); ok {
			s.since.Store(at.UnixNano())
		}
		return s.lines, func() { s.stopped.Add(1) }, nil
	}
	return s
}

type logFrame struct {
	Op, Event, Data, Last string
	ID                    int
}

func logFrames(t *testing.T, k *webtest.Socket, id int) (all []logFrame) {
	t.Helper()
	for _, f := range k.Frames() {
		var g logFrame
		if err := json.Unmarshal([]byte(f), &g); err != nil {
			t.Fatal(err)
		}
		if g.ID == id {
			all = append(all, g)
		}
	}
	return all
}

// got is what view id holds: its events by name, the rows' data and the last id.
func got(t *testing.T, k *webtest.Socket, id int) (events []string, data, last string) {
	t.Helper()
	for _, f := range logFrames(t, k, id) {
		if f.Op == "event" {
			events = append(events, f.Event)
			if f.Event == "line" {
				data, last = data+f.Data, f.Last
			}
		}
	}
	return events, data, last
}

func subLast(id int, url, last string) string {
	b, _ := json.Marshal(wire.In{Op: "sub", ID: uint64(id), URL: url, Last: last})
	return string(b)
}

func tick() {
	synctest.Wait()
	time.Sleep(100 * time.Millisecond)
	synctest.Wait()
}

func logStamp(sec int) time.Time { return time.Date(2026, 12, 25, 10, 0, sec, 0, time.UTC) }

func logText(mark string, sec int, msg string) string {
	return mark + " " + logStamp(sec).Format(time.RFC3339Nano) + " " + msg
}

func TestLiveLogsResume(t *testing.T) {
	cursor := func(src string, sec, n int) string {
		return fmt.Sprintf("%s|%d|%d", src, logStamp(sec).UnixNano(), n)
	}
	for _, tc := range []struct {
		name     string
		last     func(src string) string
		lines    []string
		reset    bool
		want     []string // texts the rows carry
		not      []string
		wantLast func(src string) string
	}{
		{
			name: "same container", last: func(src string) string { return cursor(src, 5, 1) },
			lines: []string{
				logText("O", 5, "alpha"), logText("O", 5, "bravo"),
				logText("O", 7, "charlie"), logText("E", 6, "delta"),
			},
			want: []string{"bravo", "charlie", "delta"}, not: []string{"alpha"},
			wantLast: func(src string) string { return cursor(src, 7, 1) },
		},
		{
			name: "only the counted ones are skipped", last: func(src string) string { return cursor(src, 5, 1) },
			lines: []string{
				logText("O", 5, "alpha"), logText("O", 7, "charlie"), logText("E", 7, "echo"),
			},
			want: []string{"charlie", "echo"}, not: []string{"alpha"},
			wantLast: func(src string) string { return cursor(src, 7, 2) },
		},
		{
			name: "first visit", last: func(string) string { return "" },
			lines: []string{logText("O", 5, "alpha"), logText("E", 5, "bravo")}, reset: true,
			want:     []string{"alpha", "bravo"},
			wantLast: func(src string) string { return cursor(src, 5, 2) },
		},
		{
			name: "another container", last: func(string) string { return cursor("gone", 5, 1) },
			lines: []string{logText("O", 5, "alpha")}, reset: true, want: []string{"alpha"},
			wantLast: func(src string) string { return cursor(src, 5, 1) },
		},
		{
			name: "no timestamp", last: func(string) string { return "-" },
			lines: []string{"O alpha"}, reset: true, want: []string{"alpha"},
			wantLast: func(string) string { return "-" },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newLogSite(t)
				for _, l := range tc.lines {
					s.lines <- l
				}
				k := s.Socket(t)
				defer endSocket(k)
				last := tc.last(s.id)
				k.Send(subLast(1, logURL, last))
				tick()
				events, data, got := got(t, k, 1)
				want := []string{"line"}
				if tc.reset {
					want = []string{"reset", "line"}
				}
				if !slices.Equal(events, want) {
					t.Errorf("events %q, want %q", events, want)
				}
				for _, w := range tc.want {
					if strings.Count(data, w) != 1 {
						t.Errorf("%q not once in %s", w, data)
					}
				}
				for _, w := range tc.not {
					if strings.Contains(data, w) {
						t.Errorf("%q sent again: %s", w, data)
					}
				}
				if w := tc.wantLast(s.id); got != w {
					t.Errorf("last %q, want %q", got, w)
				}
				if since := s.since.Load(); (since == 0) != tc.reset || (!tc.reset && since != logStamp(5).UnixNano()) {
					t.Errorf("asked the log since %d", since)
				}
				// a resume is bounded, the first visit keeps the page's tail
				var tail int
				s.Docker.Locked(func() { tail = s.Docker.StreamTail })
				if want := map[bool]int{true: 200, false: 5000}[tc.reset]; tail != want {
					t.Errorf("asked a tail of %d, want %d", tail, want)
				}
			})
		})
	}
}

func TestLiveLogsResumeOverflowAndLongLine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newLogSite(t)
		for i := range 1500 {
			s.lines <- logText("O", 6, "row-"+strconv.Itoa(i))
		}
		k := s.Socket(t)
		defer endSocket(k)
		k.Send(subLast(1, logURL, fmt.Sprintf("%s|%d|1", s.id, logStamp(5).UnixNano())))
		tick()
		_, data, _ := got(t, k, 1)
		if !strings.Contains(data, "500 lines skipped.") || strings.Contains(data, "row-499<") || !strings.Contains(data, "row-500<") {
			t.Errorf("no gap row or the wrong rows kept: %d rows, %d left unread, %.100s", strings.Count(data, "data-level"), len(s.lines), data)
		}
		s.lines <- logText("O", 7, strings.Repeat("a", 1<<20))
		tick()
		frames := logFrames(t, k, 1)
		long := frames[len(frames)-1].Data
		if !strings.Contains(long, "(line cut)") || len(long) > 70<<10 || strings.Contains(long, "\n") {
			t.Errorf("long line: %d bytes, cut mark %v", len(long), strings.Contains(long, "(line cut)"))
		}
	})
}

// A run log has no ids to resume from: a resubscribe empties the pane.
func TestLiveLogsRunLogResets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := webtest.New(t)
		ctx := context.Background()
		_, err := s.Store.DB().Exec("PRAGMA foreign_keys = OFF")
		must(t, err)
		run, _ := s.Store.Runs.Get(ctx, "none")
		run.ID, run.TileID, run.Status, run.Trigger = "run-1", s.Tile.ID, "ok", "manual"
		must(t, s.Store.Runs.Create(ctx, run))
		k := s.Socket(t)
		defer endSocket(k)
		k.Send(subLast(1, logURL+"?run=run-1", "anything"))
		time.Sleep(time.Second)
		events, _, _ := got(t, k, 1)
		if !slices.Equal(events, []string{"reset", "end"}) || closedStatus(t, k.Frames(), 1) != 0 {
			t.Errorf("frames %q", k.Frames())
		}
	})
}

// Two views, one flooding: the quiet one's line is in the next batch, and an
// unsub lets go of Docker at once.
func TestLiveLogsTwoViewsAndUnsub(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newLogSite(t)
		k := s.Socket(t)
		defer endSocket(k)
		k.Send(sub(1, logURL))
		k.Send(sub(2, logURL))
		synctest.Wait()
		// both views read the one channel: each line lands in one of them
		for i := range 2000 {
			s.lines <- logText("O", 6, "flood-"+strconv.Itoa(i))
		}
		tick()
		s.lines <- logText("O", 7, "quiet")
		tick()
		_, a, _ := got(t, k, 1)
		_, b, _ := got(t, k, 2)
		if !strings.Contains(a+b, "quiet") {
			t.Error("the next batch misses the line")
		}
		k.Send(`{"op":"unsub","id":1}`)
		synctest.Wait()
		if n := s.stopped.Load(); n != 1 {
			t.Errorf("%d follows stopped right after the unsub, want 1", n)
		}
	})
}

func TestLiveLogsRemovedUserGetsNoPendingLines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newLogSite(t)
		victim := s.User(t, "victim@acme.test", false)
		s.Member(t, s.Org, victim, "member")
		k := s.SocketAs(t, s.Session(t, victim))
		defer endSocket(k)
		k.Send(sub(1, logURL))
		synctest.Wait()
		s.lines <- logText("O", 6, "secret")
		synctest.Wait() // held for the next batch
		must(t, s.Orch.RemoveMember(context.Background(), s.Org, victim))
		status, _ := waitClosed(t, k, time.Now(), 1, 5*time.Second)
		_, data, _ := got(t, k, 1)
		if status != 0 || strings.Contains(data, "secret") || s.stopped.Load() != 1 {
			t.Errorf("closed %d, stopped %d, data %s", status, s.stopped.Load(), data)
		}
	})
}

// The plain event stream carries the same ids, for the browser's own resume.
// Outside a bubble: there Lines also watches the process wide stop channel.
func TestLogStreamHasIDs(t *testing.T) {
	s := newLogSite(t)
	s.lines <- logText("O", 6, "alpha")
	close(s.lines)
	body := s.Do(t, http.MethodGet, logURL, nil).Body.String()
	want := fmt.Sprintf("event: reset\ndata: null\n\nid: %s|%d|1\nevent: line\ndata: <div", s.id, logStamp(6).UnixNano())
	if !strings.HasPrefix(body, want) || !strings.HasSuffix(body, "event: end\ndata: null\n\n") {
		t.Errorf("body %q, want prefix %q and an end", body, want)
	}
}

// Each socket takes its own side: no log on the UI one, nothing else on the
// logs one.
func TestLiveSocketsSplitLogs(t *testing.T) {
	site := newLogSite(t)
	srv := httptest.NewServer(site.Handler())
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, tc := range []struct{ socket, url, want string }{
		{"ui", logURL, `"status":404`},
		{"logs", "/acme/shop/dev/-/events", `"status":404`},
		{"logs", logURL, `"kind":"logs"`},
	} {
		h := http.Header{"Origin": {"https://" + host}, "Cookie": {site.CookieHeader()}}
		ws, _, err := websocket.Dial(ctx, "ws://"+host+"/-/live/"+tc.socket+"?v=1", &websocket.DialOptions{HTTPHeader: h})
		if err != nil {
			t.Fatal(err)
		}
		must(t, ws.Write(ctx, websocket.MessageText, []byte(sub(1, tc.url))))
		_, b, err := ws.Read(ctx)
		if err != nil || !strings.Contains(string(b), tc.want) {
			t.Errorf("%s socket, %s: %s, %v; want %s", tc.socket, tc.url, b, err, tc.want)
		}
		_ = ws.CloseNow()
	}
}
