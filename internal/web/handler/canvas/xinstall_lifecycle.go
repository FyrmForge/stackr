package canvas

import (
	"context"
	"net/http"
	"strconv"

	"github.com/FyrmForge/hamr/pkg/respond"
	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/ui/connectors"
	xui "github.com/FyrmForge/stackr/internal/ui/drawer/xinstall"
	"github.com/FyrmForge/stackr/internal/web/connpanel"
	"github.com/FyrmForge/stackr/internal/web/render"
)

// GET <base>/remove-plan
func (h *handler) xRemovePlan(c *echo.Context) error {
	x, err := h.xinst(c)
	if err != nil {
		return middleware.HTTPError(err)
	}
	return h.xRemovalReview(c, x, http.StatusOK, "")
}

func (h *handler) xRemovalReview(c *echo.Context, x xinst, status int, msg string) error {
	plan, err := h.orch.PlanConnectorRemoval(c.Request().Context(), x.p, x.org, x.id)
	if err != nil {
		var ok bool
		if msg, ok = render.Refusal(err); !ok {
			return middleware.HTTPError(err)
		}
	}
	v := xui.RemovalReviewView{
		Action: x.base + "/lifecycle/remove", Revision: plan.Revision, Error: msg,
		Accounts: plan.Accounts, CutsOffPanel: plan.CutsOffPanel, Warnings: plan.Warnings, Steps: connpanel.LifecycleSteps(plan.Steps),
	}
	for _, p := range plan.Permissions {
		v.Permissions = append(v.Permissions, connectors.Perm{Name: p.Name, Words: p.Words, Reason: p.Reason, Dangerous: p.Dangerous})
	}
	return respond.HTML(c, status, connectors.Modal("Remove "+x.v.Label, "", xui.RemovalReview(v)))
}

// POST <base>/lifecycle/remove
func (h *handler) xRemoveStart(c *echo.Context) error {
	x, err := h.xinst(c)
	if err != nil {
		return middleware.HTTPError(err)
	}
	form, err := c.FormValues()
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "bad form")
	}
	run, err := h.orch.StartConnectorRemoval(c.Request().Context(), x.p, x.org, x.id, service.ConnectorRemovalIn{
		Revision: form.Get("revision"), Approved: form["approved"],
	})
	if err != nil {
		msg, ok := render.Refusal(err)
		if !ok {
			return middleware.HTTPError(err)
		}
		c.Response().Header().Set("HX-Retarget", "#"+xui.ModalID)
		c.Response().Header().Set("HX-Reswap", "innerHTML")
		return h.xRemovalReview(c, x, http.StatusUnprocessableEntity, msg)
	}
	return h.xLifecycleResult(c, x, run, nil)
}

// POST <base>/lifecycle/retry
func (h *handler) xRetryLifecycle(c *echo.Context) error {
	return h.xRecoverLifecycle(func(ctx context.Context, p *service.Principal, org *string, id string, in service.ConnectorRecoveryIn) (service.ConnectorLifecycleView, error) {
		return h.orch.RetryConnectorLifecycle(ctx, p, org, id, in.RunID, in.Generation)
	})(c)
}

type lifecycleAction func(context.Context, *service.Principal, *string, string, service.ConnectorRecoveryIn) (service.ConnectorLifecycleView, error)

// POST <base>/lifecycle/{confirm-step,resume,force-remove}
func (h *handler) xRecoverLifecycle(action lifecycleAction) echo.HandlerFunc {
	return func(c *echo.Context) error {
		x, err := h.xinst(c)
		if err != nil {
			return middleware.HTTPError(err)
		}
		gen, err := strconv.ParseInt(c.FormValue("generation"), 10, 64)
		if err != nil {
			return echo.NewHTTPError(http.StatusBadRequest, "bad lifecycle generation")
		}
		req := service.ConnectorRecoveryIn{
			RunID: c.FormValue("run_id"), JobID: c.FormValue("job_id"), Generation: gen, Evidence: c.FormValue("evidence"),
		}
		run, err := action(c.Request().Context(), x.p, x.org, x.id, req)
		return h.xLifecycleResult(c, x, run, err)
	}
}

func (h *handler) xLifecycleResult(c *echo.Context, x xinst, run service.ConnectorLifecycleView, actionErr error) error {
	status, msg := http.StatusOK, ""
	if actionErr != nil {
		var ok bool
		if msg, ok = render.Refusal(actionErr); !ok {
			return middleware.HTTPError(actionErr)
		}
		status = http.StatusUnprocessableEntity
	}
	cur, err := h.orch.ConnectorInstallOf(c.Request().Context(), x.p, x.org, x.id)
	if err != nil {
		if actionErr == nil && run.Stage == "remove" && lostAccess(err) {
			return respond.Redirect(c, x.list)
		}
		return middleware.HTTPError(err)
	}
	x.v = cur
	return h.xshow(c, status, x, "status", "", msg)
}
