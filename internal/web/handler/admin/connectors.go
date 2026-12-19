package admin

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/FyrmForge/hamr/pkg/respond"
	"github.com/a-h/templ"
	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
	comp "github.com/FyrmForge/stackr/internal/ui/components"
	"github.com/FyrmForge/stackr/internal/ui/connectors"
	ui "github.com/FyrmForge/stackr/internal/ui/drawer/admin"
	"github.com/FyrmForge/stackr/internal/web/connpanel"
)

// connBase is where the server connectors' actions hang.
const connBase = ui.Base + "/connectors"

// mountConnectors is the Connectors tab's actions. Every one is
// connector.admin, so the route's Require is the whole gate.
func (h *handler) mountConnectors(g *echo.Group, a *middleware.Access) {
	admin := a.Require("connector.admin")
	g.GET(connBase+"/new", h.newConnector, admin)
	// Remove: refused because it is used, the usages, linked, in the dialog
	g.POST(connBase+"/:connector/delete", func(c *echo.Context) error {
		err := h.orch.DeleteServerConnector(c.Request().Context(), c.Param("connector"))
		if done, rerr := connpanel.RemoveRefused(c, err); done {
			return rerr
		}
		return h.answer(c, "connectors", "Connector removed.", extra{}, err)
	}, admin, h.panel().Alive)
	// Remove of the Tailscale install that has no connection yet: the list's row for it
	g.POST(connBase+"/tailscale/uninstall", func(c *echo.Context) error {
		_, err := h.orch.RemoveTailscale(c.Request().Context(), middleware.Principal(c), false)
		return h.answer(c, "connectors", "Connector removed.", extra{}, err)
	}, admin)
	// Dismiss of the note left after a Tailscale removal
	g.POST(connBase+"/tailscale/leftover/dismiss", func(c *echo.Context) error {
		if err := h.orch.DismissTailscaleLeftover(c.Request().Context(), middleware.Principal(c), c.FormValue("note")); err != nil {
			return middleware.HTTPError(err)
		}
		return c.NoContent(http.StatusOK)
	}, admin)
	h.panel().Mount(g, connBase, admin, nil)
	h.panel().MountInstall(g, connBase, admin)
	h.panel().MountTailscale(g, connBase, admin, a.Require("serverdefaults.set"))
	h.panel().MountDNS(g, dnsBase, admin)
}

// dnsBase is where the server DNS connectors' actions hang.
const dnsBase = ui.Base + "/dns"

// refresh is the tab, whose list a closing dialog swaps in.
func refresh(*echo.Context) string { return ui.Href("connectors") }

// panel is the server level of the connectors.
func (h *handler) panel() connpanel.Panel {
	return connpanel.Panel{
		Orch:    h.orch,
		Org:     func(*echo.Context) *string { return nil },
		Base:    func(*echo.Context) string { return connBase },
		DNSBase: func(*echo.Context) string { return dnsBase },
		Delete: func(c *echo.Context, k service.Connector) comp.ConfirmView {
			title, warn := h.orch.ConnectorRemoveWords(c.Request().Context(), k)
			yes := ""
			if title == service.PanelRemovalWarning {
				yes = "Remove anyway"
			}
			return comp.ConfirmView{
				Button:  "Remove",
				Title:   title,
				Yes:     yes,
				Warning: warn,
				Action:  connBase + "/" + k.ID + "/delete",
				Target:  ui.Target,
			}
		},
		Back:    func(*echo.Context) string { return connBase + "/new?pick=1" },
		Refresh: refresh,
		Live:    h.connectorsStream,
	}
}

// GET /-/admin/connectors/new: the add dialog on its kind picker. Its Back
// (?pick=1) answers only the picker, into the open dialog.
func (h *handler) newConnector(c *echo.Context) error {
	live := h.connectorsStream(c) // before the reads below: what changes after it draws the picker anew
	kinds := h.panel().Kinds(c, "")
	if t, err := h.orch.TailscaleStatus(c.Request().Context(), middleware.Principal(c)); err == nil && t.Installable {
		kinds = append(kinds, connectors.Kind{Name: "Tailscale", Hint: "Serves private sites over your tailnet or Headscale.", URL: connBase + "/tailscale", Post: true})
	} else if err == nil && t.Installed && (t.Removing || t.Working) {
		// the old one is still going: the dialog says so and draws again when the list changes
		kinds = append(kinds, connectors.Kind{Name: "Tailscale", Hint: "Being removed. You can add it when that is done.", Disabled: true, Stream: live, Again: connBase + "/new?pick=1"})
	} else if err == nil && !t.Installed {
		// not bound and not installable means no image in this build
		kinds = append(kinds, connectors.Kind{Name: "Tailscale", Hint: "Not available in this build.", Disabled: true})
	}
	kinds = append(kinds, h.panel().InstallKind(c))
	if c.QueryParam("pick") != "" {
		return respond.HTML(c, http.StatusOK, connectors.Picker(kinds))
	}
	return respond.HTML(c, http.StatusOK, connectors.Modal("Add a connector", refresh(c), connectors.Picker(kinds)))
}

// connectorRows is the list's rows: every server connector, each summed up
// by its capabilities.
func (h *handler) connectorRows(c *echo.Context) ([]connectors.Row, error) {
	rows, err := h.panel().Rows(c)
	if err != nil {
		return nil, err
	}
	// an installed Tailscale with no connection is no row of the registered
	// connectors: it still shows, to connect or to remove
	if h.orch.TailscaleInstalling() {
		rows = append(rows, connectors.Row{ID: "tailscale", Kind: "Tailscale", Idle: "Installing", Busy: "Installing. This can take a minute."})
	} else if t, ok, terr := h.orch.TailscaleSetupRow(c.Request().Context(), middleware.Principal(c)); terr == nil && ok {
		install := connectors.Action{
			Label: "Installation", URL: "/-/xconnectors/" + t.InstallID, Drawer: true,
			Push: "/?" + url.Values{"drawer": {"xinstall:" + t.InstallID}}.Encode(),
		}
		r := connectors.Row{ID: "tailscale", Kind: "Tailscale", Idle: "Setup not finished", UpdateErr: t.Error}
		switch {
		case t.Lifecycle != nil:
			r.Idle, r.UpdateErr = t.Lifecycle.StatusText, t.Lifecycle.Error
			r.Actions = []connectors.Action{install}
		case t.Removing:
			r.Idle, r.UpdateErr, r.Busy = "Removing", "", "Removing. This can take a minute."
		case t.Joining:
			r.Idle, r.UpdateErr, r.Busy = "Joining", "", "Joining your tailnet. This can take a minute."
		default:
			r.Actions = []connectors.Action{{Label: "Finish setup", URL: connBase + "/new/" + service.ConnectorKindName(t.InstallID) + "?modal=1"}, install}
		}
		rows = append(rows, r)
	}
	return rows, nil
}

// connectorsEvery is how often the Connectors tab's stream re-reads the list.
var connectorsEvery = 2 * time.Second

// connectorState is what the list shows, as text: every row field, the
// sync failure and the removal note, and the side menu's badges (a problem
// that clears flips the stream too). The page takes its mark of it before it
// reads its rows, so a change after that is never lost.
func (h *handler) connectorState(c *echo.Context) (string, error) {
	rows, err := h.connectorRows(c)
	ps, _ := h.orch.Problems(c.Request().Context())
	return fmt.Sprintf("%+v|%s|%s|%v", rows, h.panel().Synced(c), strings.Join(h.orch.TailscaleLeftovers(c.Request().Context()), "\n"), badges(ps)), err
}

// connectorsStream is the stream's URL with the mark of the state the page is about to draw.
func (h *handler) connectorsStream(c *echo.Context) string {
	u := ui.Href("connectors/live")
	if s, err := h.connectorState(c); err == nil {
		u += "?was=" + stream.Mark(s)
	}
	return u
}

// GET <base>/connectors/live?was=<mark>: sends "connectors" when the list's
// state moves from the page's mark (or from the first read when the URL has
// none), so the open tab draws again.
func (h *handler) connectorsLive(c *echo.Context) error {
	return stream.Watch(c, stream.Flips("connectors", connectorsEvery, c.QueryParam("was"), func(context.Context) (string, error) {
		return h.connectorState(c)
	}))
}

// connectorsTab is the list.
func (h *handler) connectorsTab(c *echo.Context) (templ.Component, error) {
	// no title or help: the section heading says both
	v := connectors.ListView{
		Add:        connBase + "/new",
		Live:       ui.Href("connectors"),
		Stream:     h.connectorsStream(c),
		Synced:     h.panel().Synced(c),
		Leftovers:  h.orch.TailscaleLeftovers(c.Request().Context()),
		DismissURL: connBase + "/tailscale/leftover/dismiss",
	}
	var err error
	if v.Rows, err = h.connectorRows(c); err != nil {
		return nil, err
	}
	// the Managed DNS page links a domain's Change scope and records here
	open, err := h.panel().OpenDomain(c)
	if err == nil && open == nil {
		open, err = h.panel().OpenSettings(c) // a problem's link to a connection's dialog
	}
	return connectors.Tab(v, open), err
}
