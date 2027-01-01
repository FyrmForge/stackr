package v1

import (
	"strconv"

	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
)

// The connector lists: where connectors are offered from (/admin/catalogs,
// server admin) and the search over the copies the server holds (/admin/catalog
// and /orgs/:org/catalog). A list only points; the install review stays the gate.

type (
	// CatalogURLIn is a connector list's address.
	CatalogURLIn struct {
		URL string `json:"url"`
	}
	// CatalogPatchIn changes a list's address, whether it is on, or both. A
	// field left out stays as it is.
	CatalogPatchIn struct {
		URL     *string `json:"url,omitempty"`
		Enabled *bool   `json:"enabled,omitempty"`
	}
)

func (h *H) CatalogLists() Endpoint {
	return Get(func(c *echo.Context) ([]service.CatalogList, error) {
		return list(h.Orch.CatalogLists(rc(c), middleware.Principal(c)))
	})
}

func (h *H) AddCatalogList() Endpoint {
	return JSON(201, func(c *echo.Context, in CatalogURLIn) (service.CatalogList, error) {
		return h.Orch.AddCatalogList(rc(c), middleware.Principal(c), in.URL)
	}).Describe("Reads the list and checks it first. Nothing is saved when the read or the check fails.")
}

// PatchCatalogList changes the address, whether the list is on, or both, in
// one save. A refused address saves nothing.
func (h *H) PatchCatalogList() Endpoint {
	return JSON(200, func(c *echo.Context, in CatalogPatchIn) (service.CatalogList, error) {
		if in.URL == nil && in.Enabled == nil {
			return service.CatalogList{}, errs.Invalidf("body", "send url, enabled or both")
		}
		return h.Orch.UpdateCatalogList(rc(c), middleware.Principal(c), c.Param("list"), in.URL, in.Enabled)
	}).Describe("Send url, enabled or both. A new url is read and checked first; a refused one changes nothing.")
}

func (h *H) RefreshCatalogList() Endpoint {
	return JSON(200, func(c *echo.Context, _ None) (service.CatalogList, error) {
		return h.Orch.RefreshCatalogList(rc(c), middleware.Principal(c), c.Param("list"))
	}).Describe("Reads the list now, whatever its age. A failed read is in error and the last good copy stays.")
}

func (h *H) RemoveCatalogList() Endpoint {
	return Done(func(c *echo.Context, _ None) error {
		return h.Orch.RemoveCatalogList(rc(c), middleware.Principal(c), c.Param("list"))
	})
}

// SearchCatalogs finds connectors by the words in q, from the copies the lists
// hold. refresh=true reads the lists that are due first.
func (h *H) SearchCatalogs(l Level) Endpoint {
	return Get(func(c *echo.Context) (service.CatalogSearch, error) {
		by, org := middleware.Principal(c), l.org(c)
		if refresh, _ := strconv.ParseBool(c.QueryParam("refresh")); refresh {
			h.Orch.RefreshCatalogs(rc(c), by, org)
		}
		return h.Orch.SearchCatalog(rc(c), by, org, c.QueryParam("q"))
	}).Q("q", "refresh").Describe("Reads the copies the lists hold; never the network unless refresh is true.")
}
