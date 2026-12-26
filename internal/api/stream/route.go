package stream

import (
	"context"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"

	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/api/stream/wire"
)

// routes records the kind of each stream route by its full pattern. Only
// these routes can be subscribed to from a socket.
var (
	routesMu sync.Mutex
	routes   = map[string]wire.Kind{}
)

// GET registers a stream route of kind and records it for the socket guard.
// Registering a pattern under a second kind panics.
func GET(g *echo.Group, p string, kind wire.Kind, h echo.HandlerFunc, m ...echo.MiddlewareFunc) echo.RouteInfo {
	if _, ok := wire.For(kind); !ok {
		panic("stream: no contract for kind " + string(kind))
	}
	ri := g.GET(p, h, m...)
	routesMu.Lock()
	defer routesMu.Unlock()
	if old, ok := routes[ri.Path]; ok && old != kind {
		panic("stream: " + ri.Path + " is " + string(old) + ", not " + string(kind))
	}
	routes[ri.Path] = kind
	return ri
}

// KindOf reports the kind of the matched stream route, if the request's route
// is one.
func KindOf(c *echo.Context) (wire.Kind, bool) { return Recorded(c.Path()) }

// Recorded reports the kind of the stream route with this pattern, if it is one.
func Recorded(pattern string) (wire.Kind, bool) {
	routesMu.Lock()
	defer routesMu.Unlock()
	k, ok := routes[pattern]
	return k, ok
}

type subKey struct{}

// WithSub marks ctx as a socket's subscription. kinds says which kinds that
// socket carries.
func WithSub(ctx context.Context, kinds func(wire.Kind) bool) context.Context {
	return context.WithValue(ctx, subKey{}, kinds)
}

// Allow is the socket guard, global middleware. A marked request is refused
// with 404 unless it is a GET of a recorded stream route whose kind the socket
// carries. Requests without the mark pass untouched.
func Allow(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) error {
		kinds, marked := c.Request().Context().Value(subKey{}).(func(wire.Kind) bool)
		if !marked {
			return next(c)
		}
		k, ok := KindOf(c)
		if c.Request().Method != http.MethodGet || !ok || !kinds(k) {
			return echo.NewHTTPError(http.StatusNotFound, "not a stream")
		}
		return next(c)
	}
}

// SubURL checks the text of a subscription URL before it is dispatched: a
// plain absolute path with no escapes, dot segments, host or fragment. The
// query passes as it is.
func SubURL(raw string) (*url.URL, bool) {
	if len(raw) > 2048 || !strings.HasPrefix(raw, "/") {
		return nil, false
	}
	p, _, _ := strings.Cut(raw, "?")
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return nil, false
		}
	}
	if strings.Contains(p, "//") || strings.ContainsAny(p, `\%`) || path.Clean(p) != p || strings.Contains(raw, "#") {
		return nil, false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil {
		return nil, false
	}
	return u, true
}
