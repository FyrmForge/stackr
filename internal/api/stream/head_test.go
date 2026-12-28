package stream

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/labstack/echo/v5"
)

// echo answers HEAD with the GET handler and drops its writes, so an endless
// stream must send its headers and return, not run to the request timeout.
func TestHeadReturnsAtOnce(t *testing.T) {
	endless := func(context.Context) ([]Msg, error) { return nil, nil }
	poll := func(context.Context, int64) (any, int64, bool, error) { return nil, 0, false, nil }
	routes := map[string]struct {
		h    echo.HandlerFunc
		want string
	}{
		"watch":  {func(c *echo.Context) error { return Watch(c, endless) }, "text/event-stream"},
		"poll":   {func(c *echo.Context) error { return Poll(c, poll) }, "text/event-stream"},
		"pollas": {func(c *echo.Context) error { return PollAs(c, "x", poll) }, "text/event-stream"},
		"lines": {func(c *echo.Context) error {
			return Lines(c, make(chan string), func() {})
		}, "text/event-stream"},
		"pipe": {func(c *echo.Context) error {
			pr, _ := io.Pipe() // never written: a Read would block forever
			return Pipe(c, "application/octet-stream", pr)
		}, "application/octet-stream"},
	}
	e := echo.NewWithConfig(echo.Config{Router: echo.NewRouter(echo.RouterConfig{AutoHandleHEAD: true})}) // as hamr's server
	for name, rt := range routes {
		e.GET("/"+name, func(c *echo.Context) error { allow(c); return rt.h(c) })
	}
	srv := httptest.NewServer(e)
	defer func() { srv.CloseClientConnections(); srv.Close() }()
	for name, rt := range routes {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			req, _ := http.NewRequestWithContext(ctx, http.MethodHead, srv.URL+"/"+name, nil)
			start := time.Now()
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("HEAD did not answer in 2s: %v", err)
			}
			_ = res.Body.Close()
			if res.StatusCode != 200 || res.Header.Get("Content-Type") != rt.want {
				t.Fatalf("got %d %q, want 200 %q", res.StatusCode, res.Header.Get("Content-Type"), rt.want)
			}
			if d := time.Since(start); d > time.Second {
				t.Fatalf("HEAD took %s", d)
			}
		})
	}
}
