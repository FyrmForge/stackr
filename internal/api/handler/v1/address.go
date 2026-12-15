package v1

import (
	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
)

// The verbs behind `stkr server address`: the public address changes the
// watch recorded, and what the node's Automatic switch does.

// AddressChanges (server admin) lists the address changes.
func (h *H) AddressChanges() Endpoint {
	return Get(func(c *echo.Context) ([]service.AddressChangeOut, error) {
		return list(h.Orch.ListAddressChanges(rc(c), middleware.Principal(c)))
	})
}

// MoveAddressNow (server admin) lets a change held for one source go.
func (h *H) MoveAddressNow() Endpoint {
	return Done(func(c *echo.Context, _ None) error {
		return h.Orch.MoveAddressNow(rc(c), middleware.Principal(c), c.Param("change"))
	})
}

// DismissAddressChange (server admin) drops a change; its records stay.
func (h *H) DismissAddressChange() Endpoint {
	return Done(func(c *echo.Context, _ None) error {
		return h.Orch.DismissAddressChange(rc(c), middleware.Principal(c), c.Param("change"))
	})
}

// NodeAddressPlan (server admin) is what switching a node to Automatic
// moves. Read only.
func (h *H) NodeAddressPlan() Endpoint {
	return Get(func(c *echo.Context) (service.AddressPlan, error) {
		return h.Orch.PlanAutomaticAddress(rc(c), middleware.Principal(c), c.Param("node"))
	})
}

// KeepNodeAddress (server admin) says a node's typed address is meant, so
// the "switch to Automatic" hint stays away for that value.
func (h *H) KeepNodeAddress() Endpoint {
	return Done(func(c *echo.Context, _ None) error {
		return h.Orch.KeepTypedAddress(rc(c), middleware.Principal(c), c.Param("node"))
	})
}
