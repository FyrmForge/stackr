package service

import (
	"context"
	"testing"
	"time"
)

// A connector log read from a time takes a bounded tail from it.
func TestConnectorLogsResumeTail(t *testing.T) {
	t.Parallel()
	w := newConnWorld(t)
	ctx := context.Background()
	in := w.install(t, "dns-one", "w1")
	w.up(t, w.wFake, in)
	ensure(t, w, in.ID)
	for _, tc := range []struct {
		since time.Time
		want  int
	}{{time.Time{}, 10}, {time.Unix(1, 0), 5000}} {
		_, stop, err := w.orch.ConnectorLogs(ctx, in.ID, 10, func(string) time.Time { return tc.since })
		must(t, err)
		stop()
		var got int
		w.wFake.Locked(func() { got = w.wFake.StreamTail })
		if got != tc.want {
			t.Errorf("since %v: tail %d, want %d", tc.since, got, tc.want)
		}
	}
}
