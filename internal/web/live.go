package web

import (
	"sync"

	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/api/stream/wire"
	"github.com/FyrmForge/stackr/internal/middleware"
)

// Close codes of the live socket (contract, 4.6).
const (
	closeVersion   = 4400 // a protocol version this server does not know
	closeSignedOut = 4401 // no session: the page goes to login
	closeTooMany   = 4429 // the user holds maxUserSockets already
)

// maxUserSockets bounds what one user can make the panel hold, UI and logs
// sockets together: a tab has one or two.
const maxUserSockets = 40

var (
	userSocketsMu sync.Mutex
	userSockets   = map[string]int{}
)

// takeSocket counts one more live socket of user, unless it has its fill.
func takeSocket(user string) (release func(), ok bool) {
	userSocketsMu.Lock()
	defer userSocketsMu.Unlock()
	if userSockets[user] >= maxUserSockets {
		return nil, false
	}
	userSockets[user]++
	return func() {
		userSocketsMu.Lock()
		defer userSocketsMu.Unlock()
		if userSockets[user]--; userSockets[user] == 0 {
			delete(userSockets, user)
		}
	}, true
}

// liveSocket is GET /-/live/ui?v=1, the one socket a page's streams ride, and
// /-/live/logs?v=1, the one its logs ride; kinds says which streams it takes.
// Auth is per subscription (each stream's own route); here only a signed in
// user may keep the socket open.
func liveSocket(e *echo.Echo, secure bool, kinds func(wire.Kind) bool) echo.HandlerFunc {
	return func(c *echo.Context) error {
		if err := stream.CheckBrowser(c, secure); err != nil {
			return err
		}
		conn, err := stream.Upgrade(c.Response(), c.Request())
		if err != nil {
			return nil // the upgrade has written its own failure
		}
		switch {
		case c.QueryParam("v") != "1":
			_ = conn.Close(closeVersion, "protocol version")
		case middleware.Principal(c) == nil:
			_ = conn.Close(closeSignedOut, "signed out")
		default:
			release, ok := takeSocket(middleware.Principal(c).Access.ID)
			if !ok {
				_ = conn.Close(closeTooMany, "too many live connections")
				return nil
			}
			defer release()
			stream.ServeMux(conn, e, c.Request(), kinds)
		}
		return nil
	}
}
