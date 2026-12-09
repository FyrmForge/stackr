package v1

import (
	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
)

// Installed connectors, at two levels: the server's (admin, /admin/...) and
// an org's (owner, /orgs/:org/...). The same handlers serve both; Level says
// which. A plan reads the image and stores nothing; the install sends back the
// digest it reviewed and the permissions the person approved.

type (
	// ConnectorLimitsIn is an install's new memory (MB) and CPU (cores).
	ConnectorLimitsIn struct {
		MemoryMB int     `json:"memory_mb"`
		CPU      float64 `json:"cpu"`
	}
	// ConnectorNodeIn is the node an install moves to.
	ConnectorNodeIn struct {
		NodeID string `json:"node_id"`
	}
)

func (h *H) ConnectorInstalls(l Level) Endpoint {
	return Get(func(c *echo.Context) ([]service.ConnectorInstallView, error) {
		return list(h.Orch.ConnectorInstalls(rc(c), middleware.Principal(c), l.org(c)))
	})
}

// ConnectorNodes are the nodes an install may run on; ?install= marks the one
// an install runs on.
func (h *H) ConnectorNodes(l Level) Endpoint {
	return Get(func(c *echo.Context) ([]service.ConnectorNodeOption, error) {
		return list(h.Orch.ConnectorNodes(rc(c), middleware.Principal(c), l.org(c), c.QueryParam("install")))
	}).Q("install")
}

func (h *H) ConnectorInstall(l Level) Endpoint {
	return Get(func(c *echo.Context) (service.ConnectorInstallView, error) {
		return h.Orch.ConnectorInstallOf(rc(c), middleware.Principal(c), l.org(c), c.Param("install"))
	})
}

// PlanConnectorInstall reads the image and answers with what the install
// screen shows. It is a POST only so the registry login stays out of the URL.
func (h *H) PlanConnectorInstall(l Level) Endpoint {
	return JSON(200, func(c *echo.Context, in service.ConnectorPlanIn) (service.ConnectorPlan, error) {
		in.OrgID = l.org(c)
		return h.Orch.PlanConnectorInstall(rc(c), middleware.Principal(c), in)
	}).Describe("Stores nothing. The login, if any, is used for this read only.")
}

func (h *H) InstallConnector(l Level) Endpoint {
	return JSON(201, func(c *echo.Context, in service.ConnectorInstallIn) (service.ConnectorInstallView, error) {
		in.OrgID = l.org(c)
		return h.Orch.InstallConnector(rc(c), middleware.Principal(c), in)
	}).Idempotent().Describe("Copies the image into the cluster registry, starts it and waits up to a minute for it to answer. Send the digest of the plan that was reviewed and the permissions approved. A failure undoes everything.")
}

func (h *H) PlanConnectorUpdate(l Level) Endpoint {
	return JSON(200, func(c *echo.Context, in service.ConnectorPlanIn) (service.ConnectorPlan, error) {
		return h.Orch.PlanConnectorUpdate(rc(c), middleware.Principal(c), l.org(c), c.Param("install"), in)
	}).Describe("Stores nothing. The plan lists what changes against the running version.")
}

func (h *H) UpdateConnectorVersion(l Level) Endpoint {
	return JSON(200, func(c *echo.Context, in service.ConnectorUpdateIn) (service.ConnectorInstallView, error) {
		return h.Orch.UpdateConnectorInstall(rc(c), middleware.Principal(c), l.org(c), c.Param("install"), in)
	}).Idempotent().Describe("The approved list must cover everything the new version asks, or the old one keeps running untouched. If the new one does not get healthy, the old one is put back.")
}

func (h *H) SetConnectorLimits(l Level) Endpoint {
	return JSON(200, func(c *echo.Context, in ConnectorLimitsIn) (service.ConnectorInstallView, error) {
		return h.Orch.SetConnectorLimits(rc(c), middleware.Principal(c), l.org(c), c.Param("install"), in.MemoryMB, in.CPU)
	})
}

func (h *H) MoveConnector(l Level) Endpoint {
	return JSON(200, func(c *echo.Context, in ConnectorNodeIn) (service.ConnectorInstallView, error) {
		return h.Orch.MoveConnector(rc(c), middleware.Principal(c), l.org(c), c.Param("install"), in.NodeID)
	})
}

func (h *H) RemoveConnectorInstall(l Level) Endpoint {
	return Done(func(c *echo.Context, _ None) error {
		return h.Orch.RemoveConnectorInstall(rc(c), middleware.Principal(c), l.org(c), c.Param("install"))
	}).Describe("Refused while any connection of its kind exists.")
}
