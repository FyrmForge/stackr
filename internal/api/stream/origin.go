package stream

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/labstack/echo/v5"
)

// CheckBrowser is Check for a socket a browser opens with its cookie. A
// browser always sends Origin, so a missing one is refused here, unlike Check.
// The scheme is the one the panel's cookies use (secure), since no proxy
// header is trusted for it.
func CheckBrowser(c *echo.Context, secure bool) error {
	if err := Check(c); err != nil {
		return err
	}
	r := c.Request()
	refused := echo.NewHTTPError(http.StatusForbidden, "cross-origin websocket refused")
	origins := r.Header.Values("Origin")
	if len(origins) != 1 || origins[0] == "" || origins[0] == "null" {
		return refused
	}
	o := origins[0]
	u, err := url.Parse(o)
	if err != nil || strings.ContainsAny(o, "?#") || u.Path != "" || u.User != nil || u.Opaque != "" || u.Host == "" {
		return refused
	}
	want := "http"
	if secure {
		want = "https"
	}
	if u.Scheme != want || !strings.EqualFold(u.Host, r.Host) {
		return refused
	}
	return nil
}
