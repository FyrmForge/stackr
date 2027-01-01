package admin

import (
	"context"
	"errors"
	"time"

	"github.com/a-h/templ"
	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/api/stream/wire"
	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
	comp "github.com/FyrmForge/stackr/internal/ui/components"
	ui "github.com/FyrmForge/stackr/internal/ui/drawer/admin"
	"github.com/FyrmForge/stackr/internal/web/connpanel"
)

// catalogBase is where the connector lists' actions hang.
const catalogBase = ui.Base + "/catalogs"

// mountCatalogs is the Catalogs section's stream and actions. Every one is
// connector.admin, so the route's Require is the whole gate.
func (h *handler) mountCatalogs(g *echo.Group, a *middleware.Access) {
	admin := a.Require("connector.admin")
	stream.GET(g, catalogBase+"/live", wire.Flip, h.catalogsLive, admin)
	g.POST(catalogBase, h.act("catalogs", func(c *echo.Context) (string, *service.Job, error) {
		_, err := h.orch.AddCatalogList(c.Request().Context(), middleware.Principal(c), c.FormValue("url"))
		return "List added.", nil, atURL(err)
	}), admin)
	g.POST(catalogBase+"/:list/url", h.act("catalogs", func(c *echo.Context) (string, *service.Job, error) {
		_, err := h.orch.SetCatalogListURL(c.Request().Context(), middleware.Principal(c), c.Param("list"), c.FormValue("url"))
		return "Address saved.", nil, gone(atURL(err))
	}), admin)
	g.POST(catalogBase+"/:list/on", h.act("catalogs", h.switchCatalog(true)), admin)
	g.POST(catalogBase+"/:list/off", h.act("catalogs", h.switchCatalog(false)), admin)
	g.POST(catalogBase+"/:list/refresh", h.act("catalogs", func(c *echo.Context) (string, *service.Job, error) {
		l, err := h.orch.RefreshCatalogList(c.Request().Context(), middleware.Principal(c), c.Param("list"))
		if err != nil || l.Error != "" {
			// a failed read is the row's error, not a refusal of the request
			return "", nil, gone(err)
		}
		return "List read again.", nil, nil
	}), admin)
	g.POST(catalogBase+"/:list/remove", h.act("catalogs", func(c *echo.Context) (string, *service.Job, error) {
		return "List removed.", nil, gone(h.orch.RemoveCatalogList(c.Request().Context(), middleware.Principal(c), c.Param("list")))
	}), admin)
}

// atURL puts a taken name or address under the address field, where the other
// refusals of a list show.
func atURL(err error) error {
	if no, ok := errs.IsConflict(err); ok {
		return errs.Invalidf("url", "%s", no.Msg)
	}
	return err
}

// gone answers an action on a list that was removed in another tab: the
// section is drawn again without it, with the reason.
func gone(err error) error {
	if errors.Is(err, errs.ErrNotFound) {
		return errs.Conflictf("That list is not there any more.")
	}
	return err
}

// switchCatalog switches a list on or off.
func (h *handler) switchCatalog(on bool) func(*echo.Context) (string, *service.Job, error) {
	return func(c *echo.Context) (string, *service.Job, error) {
		if _, err := h.orch.EnableCatalogList(c.Request().Context(), middleware.Principal(c), c.Param("list"), on); err != nil {
			return "", nil, gone(err)
		}
		if on {
			return "List switched on.", nil, nil
		}
		return "List switched off.", nil, nil
	}
}

// catalogsEvery is how often the Catalogs section's stream re-reads the lists.
var catalogsEvery = 2 * time.Second

// GET <base>/catalogs/live?was=<mark>: sends "catalogs" when the lists move
// from the mark the open section drew, so the section draws again.
func (h *handler) catalogsLive(c *echo.Context) error {
	p := middleware.Principal(c)
	return stream.Watch(c, stream.Flips("catalogs", catalogsEvery, c.QueryParam("was"), func(ctx context.Context) (string, error) {
		ls, err := h.orch.CatalogLists(ctx, p)
		return connpanel.CatalogMark(ls), err
	}))
}

// catalogsTab is the lists and the add form. A refused post is drawn again
// as typed, in the form that posted it.
func (h *handler) catalogsTab(c *echo.Context) (templ.Component, error) {
	ls, err := h.orch.CatalogLists(c.Request().Context(), middleware.Principal(c))
	if err != nil {
		return nil, err
	}
	v := ui.CatalogsView{
		Stream: catalogBase + "/live?was=" + stream.Mark(connpanel.CatalogMark(ls)),
		Live:   ui.Href("catalogs"),
		Add:    ui.CatalogForm{ID: "cat-add", Action: catalogBase},
	}
	if p := refill(c, catalogBase); p != nil {
		v.Add.Refused, v.Add.Open, v.Add.Value = true, true, p.Get("url")
	}
	for _, l := range ls {
		r := ui.CatalogRow{
			ID: l.ID, Name: l.Name, Read: l.Age, Error: l.Error, Builtin: l.Builtin, Enabled: l.Enabled, Entries: l.Entries,
			Refresh: catalogBase + "/" + l.ID + "/refresh",
		}
		if l.Enabled {
			r.Switch, r.SwitchLabel = catalogBase+"/"+l.ID+"/off", "Switch off"
		} else {
			r.Switch, r.SwitchLabel = catalogBase+"/"+l.ID+"/on", "Switch on"
		}
		if !l.Builtin {
			r.Address = l.URL
			f := ui.CatalogForm{ID: "cat-" + l.ID, Action: catalogBase + "/" + l.ID + "/url", Value: l.URL}
			if p := refill(c, f.Action); p != nil {
				f.Refused, f.Open, f.Value = true, true, p.Get("url")
			}
			r.Edit = &f
			r.Remove = comp.ConfirmView{
				Button:  "Remove",
				Title:   "Remove " + l.Name + "?",
				Warning: "Its entries leave the search. Installed connectors keep running.",
				Action:  catalogBase + "/" + l.ID + "/remove",
				Target:  ui.Target,
				Quiet:   true,
			}
		}
		v.Lists = append(v.Lists, r)
	}
	return ui.Catalogs(v), nil
}
