package stream

import (
	"context"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/labstack/echo/v5"
)

// Stop ends an open stream at its next poll, so shutdown never waits on it.
func TestStopEndsStreams(t *testing.T) {
	PollEvery = 10 * time.Millisecond
	t.Cleanup(func() { stopping, stopOnce = make(chan struct{}), sync.Once{} })
	e := echo.New()
	done := make(chan error, 2)
	go func() {
		c := e.NewContext(httptest.NewRequest("GET", "/", nil), httptest.NewRecorder())
		allow(c)
		done <- Watch(c, func(context.Context) ([]Msg, error) { return nil, nil })
	}()
	go func() {
		c := e.NewContext(httptest.NewRequest("GET", "/", nil), httptest.NewRecorder())
		allow(c)
		done <- Lines(c, make(chan string), func() {})
	}()
	time.Sleep(50 * time.Millisecond)
	Stop()
	for range 2 {
		select {
		case err := <-done:
			_ = err // ended by Stop: that it ended is the test
		case <-time.After(2 * time.Second):
			t.Fatal("a stream outlived Stop")
		}
	}
}

// A client back with Last-Event-ID resumes the poll at that offset.
func TestPollResumesFromLastEventID(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("Last-Event-ID", "7")
	c := echo.New().NewContext(r, httptest.NewRecorder())
	allow(c)
	got := int64(-1)
	_ = Poll(c, func(_ context.Context, off int64) (any, int64, bool, error) {
		got = off
		return "x", 9, true, nil
	})
	if got != 7 {
		t.Fatalf("polled from %d, want 7", got)
	}
}

type pollStateValue string

func (s pollStateValue) PollState() string { return string(s) }

func TestPollEmitsStateChangeAtSameOffset(t *testing.T) {
	old := PollEvery
	PollEvery = time.Millisecond
	t.Cleanup(func() { PollEvery = old })
	rec := httptest.NewRecorder()
	c := echo.New().NewContext(httptest.NewRequest("GET", "/", nil), rec)
	allow(c)
	states := []pollStateValue{"", "", "move paused", "move paused", ""}
	calls := 0
	err := Poll(c, func(_ context.Context, offset int64) (any, int64, bool, error) {
		if offset != 0 {
			t.Errorf("poll offset = %d, want 0", offset)
		}
		if calls == len(states) {
			return "done", 4, true, nil
		}
		state := states[calls]
		calls++
		return state, 0, false, nil
	})
	want := "id: 0\nevent: update\ndata: \"\"\n\n" +
		"id: 0\nevent: update\ndata: \"move paused\"\n\n" +
		"id: 0\nevent: update\ndata: \"\"\n\n"
	if err != nil || !strings.HasPrefix(rec.Body.String(), want) || !strings.Contains(rec.Body.String(), "event: end") {
		t.Fatalf("stream = %q, err = %v", rec.Body.String(), err)
	}
}
