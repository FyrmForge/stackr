package stream

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v5"
)

// hamr puts a 30 s deadline on every request that does not send
// Accept: text/event-stream (stkr and curl do not). A stream must outlive it
// and end only when the client leaves.
func TestStreamsOutliveRequestDeadline(t *testing.T) {
	oldP, oldH := PollEvery, Heartbeat
	PollEvery, Heartbeat = 10*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { PollEvery, Heartbeat = oldP, oldH })

	poll := func(_ context.Context, off int64) (any, int64, bool, error) { return off, off + 1, false, nil }
	routes := map[string]func(c *echo.Context) error{
		"watch": func(c *echo.Context) error {
			return Watch(c, func(context.Context) ([]Msg, error) { return []Msg{{"x", 1}}, nil })
		},
		"poll":   func(c *echo.Context) error { return Poll(c, poll) },
		"pollas": func(c *echo.Context) error { return PollAs(c, "x", poll) },
		"lines": func(c *echo.Context) error {
			ch := make(chan string)
			go func() {
				for {
					select {
					case ch <- "l":
						time.Sleep(10 * time.Millisecond)
					case <-time.After(time.Second):
						return
					}
				}
			}()
			return Lines(c, ch, func() {})
		},
	}
	done := make(chan string, len(routes))
	e := echo.NewWithConfig(echo.Config{Router: echo.NewRouter(echo.RouterConfig{AutoHandleHEAD: true})})
	e.Use(func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			ctx, cancel := context.WithTimeout(c.Request().Context(), 50*time.Millisecond)
			defer cancel()
			c.SetRequest(c.Request().WithContext(ctx))
			allow(c)
			err := next(c)
			done <- c.Request().URL.Path
			return err
		}
	})
	for name, h := range routes {
		e.GET("/"+name, h)
	}
	srv := httptest.NewServer(e)
	defer func() { srv.CloseClientConnections(); srv.Close() }()
	for name := range routes {
		t.Run(name, func(t *testing.T) {
			ctx, leave := context.WithCancel(context.Background())
			defer leave()
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/"+name, nil)
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = res.Body.Close() }()
			var lateEvents int
			start := time.Now()
			sc := bufio.NewScanner(res.Body)
			for time.Since(start) < 400*time.Millisecond {
				if !sc.Scan() {
					t.Fatalf("stream ended after %s, past the 50ms deadline: %v", time.Since(start), sc.Err())
				}
				if strings.HasPrefix(sc.Text(), "event:") && time.Since(start) > 150*time.Millisecond {
					lateEvents++
				}
			}
			if lateEvents == 0 {
				t.Fatal("no events after the deadline")
			}
			leave()
			select {
			case p := <-done:
				if p != "/"+name {
					t.Fatalf("handler %s finished, want %s", p, name)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("handler kept running after the client left")
			}
		})
	}
}
