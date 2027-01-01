package connpanel

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/FyrmForge/hamr/pkg/respond"
	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/ui/connectors"
)

// The add dialog's catalog search: the results come from the lists' copies
// (never the network), the lists are read once when the dialog draws, and a
// pick sends the list id and the entry's name: the server resolves the image.

// builtinList is the id of the built-in list. Only an own list shows its host.
const builtinList = "default"

// Picker is the add dialog's first screen at this level: the kinds given and,
// with catalog set (the viewer may install and search), the search and the
// install row last.
func (p Panel) Picker(c *echo.Context, kinds []connectors.Kind, catalog bool) (connectors.PickerView, error) {
	v := connectors.PickerView{Kinds: kinds}
	if !catalog {
		return v, nil
	}
	cv, err := p.catalogView(c, "")
	if err != nil {
		return v, err
	}
	v.Catalog = &cv
	install := p.InstallKind(c)
	v.Install = &install
	return v, nil
}

// catalogView is the search block for q, the results as the cache has them.
func (p Panel) catalogView(c *echo.Context, q string) (connectors.CatalogView, error) {
	ctx, by, org := c.Request().Context(), middleware.Principal(c), p.Org(c)
	base := p.Base(c)
	// The marks come before the data they guard: a change made while the data
	// is read then moves the marks the streams compare with, and is sent.
	var lists []service.CatalogList
	if org == nil {
		var err error
		if lists, err = p.Orch.CatalogLists(ctx, by); err != nil {
			return connectors.CatalogView{}, err
		}
	}
	var orgMark string
	if org != nil { // an org's mark is its search with no words: what the stream watches
		ms, err := p.Orch.SearchCatalog(ctx, by, org, "")
		if err != nil {
			return connectors.CatalogView{}, err
		}
		orgMark = orgCatalogMark(ms)
	}
	join := p.joinLive(c)
	s, err := p.Orch.SearchCatalog(ctx, by, org, q)
	if err != nil {
		return connectors.CatalogView{}, err
	}
	v := connectors.CatalogView{
		Search: base + "/catalog/results", Refresh: base + "/catalog/refresh", Pick: base + "/catalog/pick", Q: q,
	}
	if org == nil {
		v.Catalogs = p.CatalogsURL
		on := false
		for _, l := range lists {
			on = on || l.Enabled
			if l.Enabled && l.Error != "" {
				v.Notes = append(v.Notes, connectors.CatalogNote{Text: staleNote(l), Try: base + "/catalog/retry?" + url.Values{"list": {l.ID}}.Encode()})
			}
		}
		v.Off = !on
		if p.CatalogsLive != "" {
			v.Live = p.CatalogsLive + "?was=" + stream.Mark(CatalogMark(lists))
		}
	} else {
		for _, n := range s.Notes {
			v.Notes = append(v.Notes, connectors.CatalogNote{Text: n})
		}
		v.Live = base + "/catalog/live?was=" + stream.Mark(orgMark)
	}
	// Tailscale being removed is kept as it is: muted, and the picker draws again when the list moves
	removing := false
	if org == nil {
		if t, err := p.Orch.TailscaleStatus(ctx, by); err == nil {
			removing = t.Removing
		}
	}
	for _, r := range s.Results {
		row := connectors.CatalogRow{
			ListID: r.ListID, Name: r.Name, Label: r.Label, Hint: r.Hint,
			Meta: catalogMeta(r), Fits: r.Fits, Installed: r.Installed, Why: r.Why,
		}
		if removing && r.Name == service.TailscaleAlias && r.ListID == builtinList {
			row.Fits, row.Installed, row.Why = false, false, "Being removed. You can add it when that is done."
			v.Stream, v.Again = join.Stream, base+"/new?pick=1"
		}
		v.Rows = append(v.Rows, row)
	}
	return v, nil
}

// CatalogMark is what the lists show, as text: the section's stream and the
// picker's send when it moves.
func CatalogMark(ls []service.CatalogList) string {
	var b strings.Builder
	for _, l := range ls {
		var fetched string
		if l.FetchedAt != nil {
			fetched = l.FetchedAt.UTC().Format(time.RFC3339Nano)
		}
		fmt.Fprintf(&b, "%s|%s|%s|%t|%t|%d|%s|%s|%s\n", l.ID, l.Name, l.URL, l.Builtin, l.Enabled, l.Entries, l.Age, l.Error, fetched)
	}
	return b.String()
}

// orgCatalogMark is what an org's search shows, as text, with no list address:
// the results and the notes, the stream's change is a change of them.
func orgCatalogMark(s service.CatalogSearch) string {
	var b strings.Builder
	for _, r := range s.Results {
		fmt.Fprintf(&b, "%s|%s|%s|%s|%s|%s|%s|%t|%t|%s\n", r.ListID, r.List, r.Name, r.Label, r.Hint, r.Publisher, r.Version, r.Fits, r.Installed, r.Why)
	}
	for _, n := range s.Notes {
		b.WriteString(n + "\n")
	}
	return b.String()
}

// orgCatalogEvery is how often an org's picker stream re-reads its search.
var orgCatalogEvery = 2 * time.Second

// GET <base>/catalog/live?was=<mark>: an org's picker stream, sends "catalogs"
// when its search (no words) moves from the mark the picker drew. The server
// has its own stream (CatalogsLive), so this answers nothing there.
func (p Panel) catalogLive(c *echo.Context) error {
	if p.Org(c) == nil {
		return middleware.HTTPError(errs.ErrNotFound)
	}
	by, org := middleware.Principal(c), p.Org(c)
	return stream.Watch(c, stream.Flips("catalogs", orgCatalogEvery, c.QueryParam("was"), func(ctx context.Context) (string, error) {
		s, err := p.Orch.SearchCatalog(ctx, by, org, "")
		return orgCatalogMark(s), err
	}))
}

// UpdateRow puts what the lists say about install in what it is: the list's
// warning, and the review of the version on offer unless held (an update runs).
// base is the level's base.
func UpdateRow(r *connectors.Row, in service.ConnectorInstallView, base string, held bool) {
	if in.Catalog == nil {
		return
	}
	r.UpdateWarn = in.Catalog.Warning
	if in.Catalog.UpdateImage != "" && !held {
		r.UpdateURL, r.UpdateTo = base+"/installs/"+in.ID+"/update/review", in.Catalog.Update
	}
}

// staleNote says a list could not be read and which copy is shown instead.
func staleNote(l service.CatalogList) string {
	used := "that came with stackr"
	if !l.BakedIn && l.FetchedAt != nil {
		used = "from " + l.Age
	}
	return fmt.Sprintf("%s could not be refreshed. Showing the copy %s. %s", l.Name, used, l.Error)
}

// listFrom is where an entry comes from: the list's name, with its host for an own list.
func listFrom(r service.CatalogResult) string {
	if r.ListID == builtinList || r.ListHost == "" {
		return r.List
	}
	return r.List + " (" + r.ListHost + ")"
}

// catalogMeta is the small line under a result: publisher, version, the list.
func catalogMeta(r service.CatalogResult) string {
	var parts []string
	if r.Publisher != "" {
		parts = append(parts, r.Publisher)
	}
	if r.Version != "" {
		parts = append(parts, r.Version)
	}
	return strings.Join(append(parts, "from "+listFrom(r)), ", ")
}

// GET <base>/catalog/results?q=: the results region for the words typed.
func (p Panel) catalogResults(c *echo.Context) error {
	v, err := p.catalogView(c, c.FormValue("q"))
	if err != nil {
		return middleware.HTTPError(err)
	}
	return respond.HTML(c, http.StatusOK, connectors.CatalogResults(v))
}

// GET <base>/catalog/refresh: the dialog opened, so the lists are read (the
// ones due). The answer is the event that makes the search field ask again.
func (p Panel) catalogRefresh(c *echo.Context) error {
	p.Orch.RefreshCatalogs(c.Request().Context(), middleware.Principal(c), p.Org(c))
	c.Response().Header().Set("HX-Trigger", "catalogs-read")
	return c.NoContent(http.StatusNoContent)
}

// POST <base>/catalog/retry?list=&q=: the server admin's retry of one list now.
func (p Panel) catalogTry(c *echo.Context) error {
	if p.Org(c) != nil {
		return middleware.HTTPError(errs.ErrNotFound)
	}
	if _, err := p.Orch.RefreshCatalogList(c.Request().Context(), middleware.Principal(c), c.FormValue("list")); err != nil {
		return middleware.HTTPError(err)
	}
	return p.catalogResults(c)
}

// POST <base>/catalog/pick (list, name): the review of the entry, its image
// resolved here. A refusal is in the dialog with Back, and Try again unless
// the list itself is the problem.
func (p Panel) catalogPick(c *echo.Context) error {
	ctx, by, org := c.Request().Context(), middleware.Principal(c), p.Org(c)
	list, name := strings.TrimSpace(c.FormValue("list")), strings.TrimSpace(c.FormValue("name"))
	from := list
	if name == service.TailscaleAlias && list == builtinList {
		list = "" // the server's own Tailscale image, the dev override first
	}
	pl, err := p.Orch.PlanConnectorInstall(ctx, by, service.ConnectorPlanIn{OrgID: org, Image: name, List: list, SupportsLifecycle: true})
	if err != nil {
		msg, ok := refusal(err)
		if !ok {
			return middleware.HTTPError(err)
		}
		retry := p.Base(c) + "/catalog/pick?" + url.Values{"list": {from}, "name": {name}}.Encode()
		if inv, ok := errs.IsInvalid(err); ok && inv.Field == "list" {
			retry = "" // the list itself is the problem: the same pick cannot work
		}
		return respond.HTML(c, http.StatusUnprocessableEntity, connectors.InstallFailed(msg, retry, p.Back(c)))
	}
	v := p.reviewView(c, pl, pl.Image, "", false, nil, posted{}, "")
	v.From = p.fromList(ctx, by, org, from, name)
	v.Back = p.Back(c)
	return respond.HTML(c, http.StatusOK, connectors.InstallReview(v))
}

// fromList is the "From" line of the review: the list the entry was picked from.
func (p Panel) fromList(ctx context.Context, by *service.Principal, org *string, list, name string) string {
	s, err := p.Orch.SearchCatalog(ctx, by, org, name)
	if err != nil {
		return ""
	}
	for _, r := range s.Results {
		if r.ListID == list && r.Name == name {
			return listFrom(r)
		}
	}
	return ""
}
