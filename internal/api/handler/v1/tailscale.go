package v1

import (
	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
)

type (
	// HeadscaleAppliedIn is the hash of the records file the owner put in place.
	HeadscaleAppliedIn struct {
		Hash string `json:"hash"`
	}
	// TailscaleRemoveIn: force finishes without the connector's cleanup.
	TailscaleRemoveIn struct {
		InstallID string `json:"install_id"`
		Force     bool   `json:"force"`
	}
	// TailscaleRemoveOut says what is left to remove by hand.
	TailscaleRemoveOut struct {
		Note string `json:"note"`
	}
)

// TailscaleStatus is the connector screen's state. It reads the live status
// and keeps the Headscale warning in step.
func (h *H) TailscaleStatus() Endpoint {
	return Get(func(c *echo.Context) (service.TailscaleView, error) {
		return h.Orch.TailscaleStatus(rc(c), middleware.Principal(c))
	})
}

func (h *H) ApplyHeadscaleRecords() Endpoint {
	return Done(func(c *echo.Context, in HeadscaleAppliedIn) error {
		return h.Orch.ApplyHeadscaleRecords(rc(c), middleware.Principal(c), in.Hash)
	}).Describe("Send the hash shown with the records file. It is kept only while it is the current file's: a changed list answers 409.")
}

func (h *H) UninstallTailscale() Endpoint {
	return JSON(200, func(c *echo.Context, in TailscaleRemoveIn) (TailscaleRemoveOut, error) {
		note, err := h.Orch.UninstallTailscale(rc(c), middleware.Principal(c), in.InstallID, in.Force)
		return TailscaleRemoveOut{Note: note}, err
	}).Describe("Removes the connection, then the install. Send the install id: any other install is refused. Force only after a failed cleanup: its split DNS entries and the device must then be removed by hand.")
}

// ServerPlanConnectorInstall is PlanConnectorInstall at the server level,
// where the image "tailscale" means the one this server was built with.
func (h *H) ServerPlanConnectorInstall() Endpoint {
	return JSON(200, func(c *echo.Context, in service.ConnectorPlanIn) (service.ConnectorPlan, error) {
		var err error
		if in.Image, err = h.Orch.ResolveTailscaleImage(in.Image); err != nil {
			return service.ConnectorPlan{}, err
		}
		return h.Orch.PlanConnectorInstall(rc(c), middleware.Principal(c), in)
	}).Describe("Stores nothing. The login, if any, is used for this read only. The image \"tailscale\" is this server's own Tailscale connector.")
}

// ServerInstallConnector is InstallConnector at the server level, with the same "tailscale" image.
func (h *H) ServerInstallConnector() Endpoint {
	return JSON(201, func(c *echo.Context, in service.ConnectorInstallIn) (service.ConnectorInstallView, error) {
		var err error
		if in.Image, err = h.Orch.ResolveTailscaleImage(in.Image); err != nil {
			return service.ConnectorInstallView{}, err
		}
		return h.Orch.InstallConnector(rc(c), middleware.Principal(c), in)
	}).Idempotent().Describe("Copies the image into the cluster registry, starts it and waits up to a minute for it to answer. Send the digest of the plan that was reviewed and the permissions approved. A failure undoes everything.")
}
