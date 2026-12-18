package placement

import (
	"context"
	"fmt"
	"time"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
	ui "github.com/FyrmForge/stackr/internal/ui/placement"
	"github.com/labstack/echo/v5"
)

// liveEvery is how often the tab's stream re-reads the box.
var liveEvery = time.Second

// runs is the Runs on box as the tab draws it.
func (h *handler) runs(c *echo.Context, kind string, r service.RunsOnView) ui.Runs {
	inherit := "Inherit (" + r.Inherit
	if r.InheritFrom != "" && r.InheritFrom != "default" {
		inherit += ", from " + r.InheritFrom
	}
	v := ui.Runs{
		State: r.State, Name: r.Name, Own: r.Own, Inherit: inherit + ")",
		Inherited: r.From != "", From: r.From,
		Target: r.Target, Reason: r.Reason, Still: r.Still, Down: r.Stopped, Since: r.Since, Newer: r.Newer, BackID: r.BackID,
		Waiting: r.Waiting, Step: r.Step, Steps: r.Steps, Done: r.Done, Total: r.Total,
	}
	if r.From == "default" {
		v.From = ""
	}
	// the log is the env's page, open to whoever may read deployments
	logs := can(c, "deployment.read")
	if logs && r.JobID != "" && r.EnvPath != "" {
		v.JobHref = "/" + r.EnvPath + "/-/jobs/" + r.JobID
	}
	if can(c, write) {
		v.Retry = base(c) + "/move/retry"
		if kind == service.ScopeEnv {
			v.OldCopy = base(c) + "/move/old-copy"
			v.Slug = middleware.ScopeOf(c).Env.Slug
		}
	}
	for _, e := range r.Envs {
		l := ui.RunsEnv{
			Path: e.Path, State: e.State, Target: e.Target, Reason: e.Reason, Still: e.Still, Down: e.Stopped,
			Waiting: e.Waiting, Step: e.Step, Steps: e.Steps, EnvID: e.EnvID, Open: "/" + e.EnvPath + "/-/placement",
		}
		if logs && e.JobID != "" {
			l.JobHref = "/" + e.EnvPath + "/-/jobs/" + e.JobID
		}
		v.Envs = append(v.Envs, l)
	}
	return v
}

// runsMark is everything the box shows, as text: the box itself and, for an
// org, its list of placements.
func runsMark(kind string, r service.RunsOnView, list []service.PlacementOffer) string {
	s := r.Mark()
	if kind == service.ScopeOrg {
		s += fmt.Sprintf("|%+v", list)
	}
	return s
}

// streamURL is the stream with the mark of the state the page is about to draw.
func streamURL(c *echo.Context, kind string, r service.RunsOnView, list []service.PlacementOffer) string {
	return base(c) + "/live?was=" + stream.Mark(runsMark(kind, r, list))
}

// state is the box's mark as the stream reads it now.
func (h *handler) state(c *echo.Context) (string, error) {
	kind, id := scopeOf(c)
	ctx := c.Request().Context()
	r, err := h.orch.RunsOn(ctx, kind, id)
	if err != nil {
		return "", err
	}
	var list []service.PlacementOffer
	if kind == service.ScopeOrg {
		if list, err = h.orch.OrgPlacements(ctx, middleware.ScopeOf(c).Org.ID); err != nil {
			return "", err
		}
	}
	return runsMark(kind, r, list), nil
}

// liveURL is the stream with the box's mark as it reads now.
func (h *handler) liveURL(c *echo.Context) string {
	u := base(c) + "/live"
	if s, err := h.state(c); err == nil {
		u += "?was=" + stream.Mark(s)
	}
	return u
}

// Live is GET <tab>/live?was=<mark>: sends "placement" when the box or the
// org's list changes from the page's mark, so the open tab draws it again.
func (h *handler) Live(c *echo.Context) error {
	return stream.Watch(c, stream.Flips("placement", liveEvery, c.QueryParam("was"), func(context.Context) (string, error) {
		return h.state(c)
	}))
}
