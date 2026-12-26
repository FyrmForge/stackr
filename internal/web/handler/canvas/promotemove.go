package canvas

import (
	"net/url"
	"strconv"
	"strings"

	"github.com/a-h/templ"
	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/hamr/pkg/respond"
	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
	comp "github.com/FyrmForge/stackr/internal/ui/components"
	placementui "github.com/FyrmForge/stackr/internal/ui/placement"
	"github.com/FyrmForge/stackr/internal/web/render"
)

func releaseMovePage(cd card, e service.Environment) string {
	return "/" + cd.s.Org.Slug + "/" + cd.s.Stack.Slug + "/" + e.Slug
}

func releaseMoveProgress(cd card, f *comp.DrawerView, e service.Environment, release int, moveID string) templ.Component {
	fragment := render.MoveStatusURL(releaseMovePage(cd, e)+"/-/placement", moveID)
	title := "Move and promote release " + strconv.Itoa(release) + " to " + e.Name
	return comp.ReleaseMoveProgress(f.Base+"?tab=releases", title, placementui.Load(fragment))
}

func (h *handler) reviewMoveAndPromote(c *echo.Context, cd card, f *comp.DrawerView, e service.Environment, release string, ordinary service.PromotePlan, status *service.MoveStatus, v *comp.ReviewView) error {
	if !ordinary.CanReviewMove && status == nil {
		return nil
	}
	page := releaseMovePage(cd, e)
	q := url.Values{"tab": {"releases"}, "env": {e.ID}, "plan": {release}}
	keepDNS := c.QueryParam("keep_dns") == "true"
	if keepDNS {
		q.Set("keep_dns", "true")
	}
	move := comp.ReviewMove{Refresh: f.Base + "?" + q.Encode()}
	var seen string
	if status != nil {
		seen = status.Move.ID
		move.Progress = render.MoveProgressURL(page, e.ID, seen)
		switch {
		case status.Cancelled:
			move.Result = "The move and promotion were cancelled."
		case status.Promotion.State == "applied":
			move.Result = "The release was promoted after the move."
		default:
			move.Result = "The move ended before the release was promoted."
		}
	}
	move.Stream = render.ReleaseMoveEvents(page+"/-/placement", release, seen)
	v.Move = &move
	if !ordinary.CanReviewMove || v.Action == "" {
		return nil
	}
	req := service.PromoteMoveReview{EnvID: e.ID, ReleaseID: release, KeepDNS: keepDNS}
	plan, err := h.orch.PlanPromoteMove(c.Request().Context(), middleware.Principal(c), req)
	if err != nil {
		if msg, ok := render.Refusal(err); ok {
			v.Plan.Blockers = []string{msg}
			return nil
		}
		return err
	}
	move.From, move.To, move.Destination = plan.Move.FromPlacement, plan.Move.ToPlacement, plan.Move.DestinationLabel
	move.Volumes, move.Stays = plan.Move.Volumes, strings.Join(plan.Move.Stays, ", ")
	for _, host := range plan.Move.DNS.Hand {
		move.ManualDNS = append(move.ManualDNS, host.Host)
	}
	for _, host := range plan.Move.DNS.Managed {
		move.ManagedDNS = append(move.ManagedDNS, host.Host)
	}
	if len(move.ManagedDNS) > 0 {
		move.DNSChoice = "Stackr updates DNS for"
		if plan.KeepDNS {
			move.DNSChoice = "Stackr leaves DNS as it is for"
		}
		q.Set("keep_dns", strconv.FormatBool(!plan.KeepDNS))
		move.DNSReview = f.Base + "?" + q.Encode()
	}
	gaps := v.Plan.Gaps
	v.Plan = planView(service.PromotePlan{Plan: plan.Release, CanDeploy: true})
	v.Plan.Gaps = gaps
	v.Plan.Ticks = true
	v.Plan.Title = "What changes"
	v.Access = nil
	v.Action = page + "/-/drawer/promote/" + url.PathEscape(release) + "/move?" +
		url.Values{"plan": {release}, "keep_dns": {strconv.FormatBool(plan.KeepDNS)}}.Encode()
	v.Values, err = templ.JSONString(map[string]string{
		"review": plan.Review, "destination_id": plan.DestinationID, "keep_dns": strconv.FormatBool(plan.KeepDNS),
	})
	if err != nil {
		return err
	}
	v.Button, v.Busy = "Move and promote", "Starting move and promote…"
	if v.Danger {
		v.Button = "Move and roll back"
	}
	return nil
}

// POST /:org/:stack/:env/-/drawer/promote/:release/move
func (h *handler) startMoveAndPromote(c *echo.Context, cd card) (string, error) {
	j, err := h.orch.StartPromoteMove(c.Request().Context(), middleware.Principal(c), service.PromoteMoveReview{
		EnvID: cd.s.Env.ID, ReleaseID: c.Param("release"), Review: c.FormValue("review"),
		DestinationID: c.FormValue("destination_id"), KeepDNS: c.FormValue("keep_dns") == "true",
		Ticked: render.ApproveOpts(c).Ticked,
	})
	if err != nil {
		return "", err
	}
	return "", respond.Redirect(c, render.MoveProgressURL(urlOf(cd.s), cd.s.Env.ID, j.OperationID))
}
