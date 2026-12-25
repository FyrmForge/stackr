package render

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/FyrmForge/stackr/internal/api/stream"
)

// A resume that does not start where the viewer left off says so.
func TestLogFeedResumeSaysWhatIsMissing(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	line := func(d time.Duration, s string) string { return "O " + at.Add(d).Format(time.RFC3339Nano) + " " + s }
	for _, tc := range []struct {
		name  string
		last  string
		first string
		want  bool
	}{
		{"starts at the last line", "c|" + strconv.FormatInt(at.UnixNano(), 10) + "|1", line(0, "seen"), false},
		{"starts later", "c|" + strconv.FormatInt(at.UnixNano(), 10) + "|1", line(time.Second, "new"), true},
		{"first visit", "", line(time.Second, "new"), false},
	} {
		f := NewLogFeed(tc.last)
		f.Since("c")
		lines := make(chan string, 3)
		lines <- tc.first
		lines <- line(2*time.Second, "b")
		lines <- line(3*time.Second, "c")
		close(lines)
		var all []string
		for l := range f.Rows(context.Background(), lines, nil) {
			all = append(all, string(l.HTML))
		}
		got := strings.Join(all, "")
		if n := strings.Count(got, "Some lines may be missing"); (n == 1) != tc.want || n > 1 {
			t.Errorf("%s: marked %d times", tc.name, n)
		}
	}
}

// A panic in a view's goroutine ends the view, not the panel.
func TestLogFeedPanicEndsTheView(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		done := make(chan struct{})
		defer close(done)
		out := (*LogFeed)(nil).Rows(context.Background(), make(chan string), done)
		select {
		case _, ok := <-out:
			if ok {
				t.Fatal("a row")
			}
		case <-time.After(2 * stream.Heartbeat):
			t.Fatal("the view is still open")
		}
	})
}
