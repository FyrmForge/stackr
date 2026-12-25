package stream

import (
	"net"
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
	// Browsers keep Secure cookies on plain http for loopback, so dev signs in there.
	schemeOK := u.Scheme == want || (u.Scheme == "http" && loopback(u.Hostname()))
	if !schemeOK || !strings.EqualFold(u.Host, r.Host) {
		return refused
	}
	return nil
}

func loopback(host string) bool {
	return strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback()
}
