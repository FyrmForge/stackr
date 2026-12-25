package admin

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/FyrmForge/hamr/pkg/auth"
	hctx "github.com/FyrmForge/hamr/pkg/ctx"
	"github.com/FyrmForge/hamr/pkg/respond"
	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
	ui "github.com/FyrmForge/stackr/internal/ui/drawer/admin"
	"github.com/FyrmForge/stackr/internal/web/render"
)

// mountNodeShell is the node shell's status row and its password ask. Both
// verbs are node.shell, admin only.
func (h *handler) mountNodeShell(g *echo.Group, a *middleware.Access) {
	m := a.Require("node.shell")
	g.GET(nodesBase+"/:node/shell", h.nodeShellRow, m)
	g.POST(nodesBase+"/:node/shell", h.nodeShellOpen, m)
	g.GET(nodesBase+"/:node/terminal", h.nodeShellSocket, m)
}

// shellView is the status row for d. A node that cannot take a shell shows
// its reason in place of the button; otherwise the dialog opens, with errMsg
// on its password field when open is set.
func (h *handler) shellView(c *echo.Context, d service.NodeDetail, errMsg string, open bool) (ui.NodeShellView, error) {
	v := ui.NodeShellView{ID: d.ID, Name: d.Name, Action: nodesBase + "/" + d.ID + "/shell"}
	st, err := h.orch.NodeShellState(c.Request().Context(), middleware.Principal(c).User.ID, d.ID)
	if err != nil {
		return v, err
	}
	if st.Reason == "" {
		v.Error, v.Open = errMsg, open
		return v, nil
	}
	msg, ok := render.Refused(st.Err)
	if !ok {
		return v, st.Err
	}
	v.State, v.Settings = msg, st.Reason == service.ShellOff
	return v, nil
}

// nodeShellRow is GET /-/admin/nodes/:node/shell: the status row alone, read
// again when a terminal ends.
func (h *handler) nodeShellRow(c *echo.Context) error {
	d, err := h.orch.NodeDetail(c.Request().Context(), c.Param("node"))
	if err != nil {
		return middleware.HTTPError(err)
	}
	v, err := h.shellView(c, d, "", false)
	if err != nil {
		return middleware.HTTPError(err)
	}
	return respond.HTML(c, http.StatusOK, ui.NodeShellRow(v))
}

// nodeShellOpen is POST /-/admin/nodes/:node/shell. A refusal answers the row
// with its text (422); a right password answers the row and a terminal with
// a one-time ticket. The answer is never cached.
func (h *handler) nodeShellOpen(c *echo.Context) error {
	c.Response().Header().Set("Cache-Control", "no-store")
	ctx := c.Request().Context()
	d, err := h.orch.NodeDetail(ctx, c.Param("node"))
	if err != nil {
		return middleware.HTTPError(err)
	}
	tk, err := h.orch.NodeShellTicket(ctx, middleware.Principal(c), sessionID(c), d.ID, c.FormValue("password"),
		service.RequestMeta{IP: c.RealIP(), UserAgent: c.Request().UserAgent()})
	if err != nil {
		msg, ok := render.Refused(err)
		if !ok {
			return middleware.HTTPError(err)
		}
		v, verr := h.shellView(c, d, msg, true)
		if verr != nil {
			return middleware.HTTPError(verr)
		}
		return respond.HTML(c, http.StatusUnprocessableEntity, ui.NodeShellRow(v))
	}
	v := ui.NodeShellView{
		ID: d.ID, Name: d.Name, Action: nodesBase + "/" + d.ID + "/shell",
		Socket: nodesBase + "/" + d.ID + "/terminal", Ticket: tk,
	}
	return respond.HTML(c, http.StatusOK, ui.NodeShellAnswer(v))
}

// sessionID is the browser session a ticket is bound to.
func sessionID(c *echo.Context) string {
	s, _ := hctx.GetAs[*auth.Session](c, hctx.SessionKey)
	if s == nil {
		return ""
	}
	return s.ID
}

// nodeShellSocket is GET /-/admin/nodes/:node/terminal, the shell's socket.
// The origin and the access are checked before the upgrade; the shell opens
// on the first frame, and anything after the upgrade ends with an exit frame.
func (h *handler) nodeShellSocket(c *echo.Context) error {
	if err := stream.CheckBrowser(c, h.cookieSecure); err != nil {
		return err
	}
	g, release, err := stream.Open(c)
	if err != nil {
		return err
	}
	defer release()
	// Open runs after the upgrade and must not touch c: it gets copies.
	by, sid, node := middleware.Principal(c), sessionID(c), c.Param("node")
	meta := service.RequestMeta{IP: c.RealIP(), UserAgent: c.Request().UserAgent()}
	return stream.Terminal(c, stream.TermOptions{
		Idle: 15 * time.Minute,
		Open: func(ctx context.Context, first stream.TermOpen, out io.Writer) (*stream.TermSession, error) {
			s, err := h.orch.NodeShell(ctx, by, sid, node, first.Ticket, meta, out, g.Recheck)
			if err != nil {
				return nil, shellOpenErr(node, err)
			}
			return &stream.TermSession{Conn: s.Conn, Resize: s.Resize, Finish: s.Finish, Closed: s.Closed}, nil
		},
	})
}

// shellOpenErr is the text the terminal shows for a shell that did not open:
// an access end as the guard named it, a refusal's own words, or one plain
// sentence for anything else, whose own text goes to the log only.
func shellOpenErr(node string, err error) error {
	if errors.Is(err, stream.ErrRevoked) || errors.Is(err, stream.ErrUnverified) {
		return err
	}
	if msg, ok := render.Refused(err); ok {
		return errs.Refused{Msg: msg}
	}
	slog.Error("node shell: open", "node", node, "err", err.Error())
	return errs.Refused{Msg: "The shell could not start on this node."}
}
