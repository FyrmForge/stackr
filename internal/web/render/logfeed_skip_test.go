package render

import (
	"bytes"
	"context"
	"log/slog"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/FyrmForge/stackr/internal/ui/components"
)

// breaking panics in the render while on.
type breaking struct {
	context.Context
	on *atomic.Bool
}

func (b breaking) Value(k any) any {
	if b.on.Load() {
		panic("boom")
	}
	return b.Context.Value(k)
}

// A line that cannot be rendered is skipped, logged once, and counted in the
// cursor; the gap row it would have carried goes on the next one.
func TestRowsSkipsABrokenLine(t *testing.T) {
	var logged bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	synctest.Test(t, func(t *testing.T) {
		at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
		stamp := "O " + at.Format(time.RFC3339Nano) + " "
		f := NewLogFeed("c|" + strconv.FormatInt(at.Add(-time.Second).UnixNano(), 10) + "|1")
		f.Since("c")
		var on atomic.Bool
		lines, done := make(chan string), make(chan struct{})
		defer close(done)
		out := f.Rows(breaking{context.Background(), &on}, lines, done)

		on.Store(true)
		for _, l := range []string{"bad", "worse"} {
			lines <- stamp + l
			synctest.Wait()
		}
		on.Store(false)
		lines <- stamp + "good"
		row := <-out
		if !strings.Contains(string(row.HTML), "may be missing") || !strings.Contains(string(row.HTML), "good") {
			t.Errorf("row %q, want the gap row and the line", row.HTML)
		}
		if want := "c|" + strconv.FormatInt(at.UnixNano(), 10) + "|3"; row.ID != want {
			t.Errorf("id %q, want %q", row.ID, want)
		}
		lines <- stamp + "after"
		if row := <-out; strings.Contains(string(row.HTML), "may be missing") {
			t.Errorf("the gap row came twice: %q", row.HTML)
		}
	})
	if n := strings.Count(logged.String(), "log line skipped"); n != 1 {
		t.Errorf("logged %d times: %s", n, logged.String())
	}
}

// The gap row rendered ahead is the component's.
func TestLogGapMatchesTheComponent(t *testing.T) {
	for _, n := range []int{1, 2, 1234} {
		want, err := Event(context.Background(), components.LogGap(n))
		if err != nil {
			t.Fatal(err)
		}
		if got := LogGap(n); got != want {
			t.Errorf("LogGap(%d) = %q, want %q", n, got, want)
		}
	}
}
