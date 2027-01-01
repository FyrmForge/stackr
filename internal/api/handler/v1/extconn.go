package v1

import (
	"net/http"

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
	// ConnectorLifecycleRetryIn identifies the paused operation the caller reviewed.
	ConnectorLifecycleRetryIn struct {
		RunID      string `json:"run_id"`
		Generation int64  `json:"generation"`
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
		in.SupportsLifecycle = true
		return h.Orch.PlanConnectorInstall(rc(c), middleware.Principal(c), in)
	}).Describe("Stores nothing. The login, if any, is used for this read only. A bare word image is a connector name from the connector lists; list (id or name) narrows it to one list.")
}

func (h *H) InstallConnector(l Level) Endpoint {
	return JSON(201, func(c *echo.Context, in service.ConnectorInstallIn) (service.ConnectorInstallView, error) {
		in.OrgID = l.org(c)
		in.SupportsLifecycle = true
		return h.Orch.InstallConnector(rc(c), middleware.Principal(c), in)
	}).Idempotent().Describe("Send the reviewed image digest and approved permissions. For contract 1 the request waits for the connector to start and undoes the installation on failure. For contract 2 the response includes the lifecycle operation. Read the installation to follow progress. A bare word image is a connector name from the connector lists; list (id or name) narrows it to one list.")
}

func (h *H) PlanConnectorUpdate(l Level) Endpoint {
	return JSON(200, func(c *echo.Context, in service.ConnectorPlanIn) (service.ConnectorPlan, error) {
		in.SupportsLifecycle = true
		return h.Orch.PlanConnectorUpdate(rc(c), middleware.Principal(c), l.org(c), c.Param("install"), in)
	}).Describe("Stores nothing. The plan lists what changes against the running version.")
}

func (h *H) UpdateConnectorVersion(l Level) Endpoint {
	return JSON(200, func(c *echo.Context, in service.ConnectorUpdateIn) (service.ConnectorInstallView, error) {
		in.SupportsLifecycle = true
		return h.Orch.UpdateConnectorInstall(rc(c), middleware.Principal(c), l.org(c), c.Param("install"), in)
	}).Idempotent().Describe("Send the reviewed digest and approved permissions. A contract 2 upgrade also requires the reviewed settings revision and returns the lifecycle operation. Read the installation to follow progress and recovery options.")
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
	}).Describe("Removes a contract 1 install. Refused while any connection of its kind exists. For contract 2, use the removal plan and approved removal endpoints.")
}

func (h *H) PlanConnectorRemoval(l Level) Endpoint {
	return JSON(http.StatusOK, func(c *echo.Context, _ None) (service.ConnectorRemovalPlan, error) {
		return h.Orch.PlanConnectorRemoval(rc(c), middleware.Principal(c), l.org(c), c.Param("install"))
	}).Describe("Reviews the installed connector's removal steps, warnings, and required permissions without changing it.")
}

func (h *H) StartConnectorRemoval(l Level) Endpoint {
	return JSON(http.StatusAccepted, func(c *echo.Context, in service.ConnectorRemovalIn) (service.ConnectorLifecycleView, error) {
		return h.Orch.StartConnectorRemoval(rc(c), middleware.Principal(c), l.org(c), c.Param("install"), in)
	}).Idempotent().Describe("Starts contract 2 removal with the reviewed revision and approved permissions. Read the installation to follow progress while removal is in progress.")
}

func (h *H) RetryConnectorLifecycle(l Level) Endpoint {
	return JSON(http.StatusAccepted, func(c *echo.Context, in ConnectorLifecycleRetryIn) (service.ConnectorLifecycleView, error) {
		return h.Orch.RetryConnectorLifecycle(rc(c), middleware.Principal(c), l.org(c), c.Param("install"), in.RunID, in.Generation)
	}).Idempotent().Describe("Retries the current attempt when the operation allows it. Use the run ID and generation from the installation's lifecycle status.")
}

func (h *H) ConfirmConnectorLifecycleStep(l Level) Endpoint {
	return JSON(http.StatusAccepted, func(c *echo.Context, in service.ConnectorRecoveryIn) (service.ConnectorLifecycleView, error) {
		return h.Orch.ConfirmConnectorLifecycleStep(rc(c), middleware.Principal(c), l.org(c), c.Param("install"), in)
	}).Idempotent().Describe("Records a verified step as complete. Supply the reviewed run, generation and job, with a short redacted description of what you verified.")
}

func (h *H) ResumeConnectorLifecycle(l Level) Endpoint {
	return JSON(http.StatusAccepted, func(c *echo.Context, in service.ConnectorRecoveryIn) (service.ConnectorLifecycleView, error) {
		return h.Orch.ResumeConnectorLifecycle(rc(c), middleware.Principal(c), l.org(c), c.Param("install"), in)
	}).Idempotent().Describe("Starts a fresh runtime readiness attempt after external effects have been verified. Supply the reviewed run, generation and job, with a short redacted description.")
}

func (h *H) ForceConnectorRemoval(l Level) Endpoint {
	return JSON(http.StatusAccepted, func(c *echo.Context, in service.ConnectorRecoveryIn) (service.ConnectorLifecycleView, error) {
		return h.Orch.ForceConnectorRemoval(rc(c), middleware.Principal(c), l.org(c), c.Param("install"), in)
	}).Idempotent().Describe("Starts local teardown and abandons unfinished provider cleanup. Supply the reviewed run, generation and job, with a short redacted description confirming that you accept the remaining provider work.")
}
