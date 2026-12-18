package canvas

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
	comp "github.com/FyrmForge/stackr/internal/ui/components"
	"github.com/FyrmForge/stackr/internal/web/render"
)

// promoteJob queues the promote of the review's button: with moves in the form
// it is a Move and promote, which the service checks against its own plan.
func (h *handler) promoteJob(c *echo.Context, envID, release string) (service.Job, error) {
	ctx, by, ticked := c.Request().Context(), middleware.Principal(c), render.ApproveOpts(c).Ticked
	form, _ := c.FormValues()
	if moves := form["move"]; len(moves) > 0 {
		return h.orch.PromoteMoving(ctx, by, envID, release, ticked, moves)
	}
	return h.orch.PromoteTicked(ctx, by, envID, release, ticked)
}

// ReviewEvery (tests set it) is how often the review's stream re-reads what it shows.
var ReviewEvery = 2 * time.Second

// reviewState is what the review can change on by itself, as text: the
// service's mark (Move and promote, newest promote or deploy, the release the
// env runs, the plan's moves) and the deploy that holds it.
func (h *handler) reviewState(ctx context.Context, cd card, e service.Environment, release string) (string, error) {
	s, err := h.orch.PromoteReviewMark(ctx, e.ID, release)
	if err != nil {
		return "", err
	}
	if run := h.rolloutRunning(ctx, cd, e, nil, release); run != nil {
		s += fmt.Sprintf("|%+v", *run)
	}
	return s, nil
}

// moveLines are the lines of the newest promote of each env of the list when
// it is a Move and promote: live while it runs, the failure (with a link to
// the review, for who may press its buttons) after it failed. A newer promote
// of the env, or the env running that release, ends the line. base is the
// list's own URL.
func (h *handler) moveLines(c *echo.Context, cd card, es []service.Environment, base string) ([]comp.LiveLine, []string) {
	ctx := c.Request().Context()
	logs, review := can(c, cd.s, "deployment.read"), can(c, cd.s, "env.write")
	var out []comp.LiveLine
	var streams []string
	for _, e := range es {
		if cd.kind == "env" && e.ID != cd.s.Env.ID {
			continue
		}
		pl, err := h.orch.PromoteMoveLine(ctx, e.ID)
		if err != nil || pl == nil {
			continue
		}
		envBase := "/" + cd.s.Org.Slug + "/" + cd.s.Stack.Slug + "/" + e.Slug
		rv := runOf(pl.Run, envBase, jobHref(logs))
		if pl.Live {
			for _, l := range rv.Lines {
				out = append(out, comp.LiveLine{Text: l.Text, Link: "Job log", Href: l.Href})
			}
		} else if rv.Failed != "" {
			l := comp.LiveLine{Text: rv.Failed}
			if review {
				l.Link, l.Href = "Open", base+"?tab=releases&env="+e.ID+"&plan="+pl.ReleaseID
			}
			out = append(out, l)
		}
		if pl.Watch { // the line can still change by itself: a running move, a copy back that ends
			streams = append(streams, h.reviewStreamURL(c, cd, e, pl.ReleaseID))
		}
	}
	return out, streams
}

// jobHref is the link to a job's log under base: "" when the viewer may not
// read deployments or there is no job.
func jobHref(logs bool) func(base, id string) string {
	return func(base, id string) string {
		if !logs || id == "" {
			return ""
		}
		return base + "/-/jobs/" + id
	}
}

// reviewStreamURL is the stream with the mark of the state the page draws.
func (h *handler) reviewStreamURL(c *echo.Context, cd card, e service.Environment, release string) string {
	u := "/" + cd.s.Org.Slug + "/" + cd.s.Stack.Slug + "/" + e.Slug + "/-/releases/" + release + "/live"
	if s, err := h.reviewState(c.Request().Context(), cd, e, release); err == nil {
		u += "?was=" + stream.Mark(s)
	}
	return u
}

// reviewLive is GET …/releases/:release/live?was=<mark>: sends "review" when
// the Move and promote or the deploy of the review's env changes.
func (h *handler) reviewLive(c *echo.Context) error {
	cd, _ := h.cardOf(c, "env")
	e, release := *cd.s.Env, c.Param("release")
	return stream.Watch(c, stream.Flips("review", ReviewEvery, c.QueryParam("was"), func(ctx context.Context) (string, error) {
		return h.reviewState(ctx, cd, e, release)
	}))
}

// moveReview fills the review with the moves the plan lists and the Move and
// promote of this release, if any. The moves are no blocker: they are what
// the one button agrees to.
func (h *handler) moveReview(c *echo.Context, cd card, rv *comp.ReviewView, p service.PromotePlan, e service.Environment, release string, back bool) error {
	ctx := c.Request().Context()
	run, err := h.orch.PromoteMoveView(ctx, e.ID, release)
	if err != nil {
		return err
	}
	if len(p.Plan.Moves) == 0 && run == nil {
		return nil
	}
	envBase := "/" + cd.s.Org.Slug + "/" + cd.s.Stack.Slug + "/" + e.Slug
	if len(p.Plan.Moves) > 0 {
		rv.Plan.Blockers = p.Rest
		owner := canStack(c, cd.s, "placement.write")
		m := &comp.ReviewMoves{Owner: owner}
		var who []string
		for _, mv := range p.Plan.Moves {
			l := moveLine(mv)
			m.Lines = append(m.Lines, l)
			m.Warnings = append(m.Warnings, mv.Warnings...)
			m.Paths = append(m.Paths, service.MoveRef(mv))
			who = append(who, mv.Path+" to "+mv.To)
		}
		m.NotOwner = "An organization owner has to promote this, it moves " + strings.Join(who, ", ") + "."
		rv.Moves = m
		rv.Button = "Move and promote"
		if back {
			rv.Button = "Move and roll back"
		}
		if !owner {
			rv.Action = ""
		} else if rv.Action != "" {
			rv.Action += "?tab=releases&env=" + e.ID + "&plan=" + release // the answer is this review again
			rv.Include = strings.TrimPrefix("[name=move],"+rv.Include, ",")
			rv.Include = strings.TrimSuffix(rv.Include, ",")
		}
	}
	if run != nil {
		rv.Run = runOf(*run, envBase, jobHref(can(c, cd.s, "deployment.read")))
	}
	return nil
}

// runOf maps the service's Move and promote in words to the review's run:
// the links to job logs and to Runs on are the handler's.
func runOf(r service.PromoteRun, envBase string, href func(base, id string) string) *comp.ReviewRun {
	out := &comp.ReviewRun{Live: r.Live, Failed: r.Failed, Done: r.Done, Held: r.Held}
	for _, l := range r.Lines {
		out.Lines = append(out.Lines, comp.ReviewRunLine{Text: l.Text, Href: href(orgBase(envBase, l.EnvPath), l.JobID)})
	}
	if r.OpenEnvPath != "" {
		out.Open, out.Label = "/"+r.OpenEnvPath+"/-/placement", "Open Runs on"
	}
	return out
}

// orgBase is the env page of another env of the same org: envPath is
// "org/stack/env"; "" falls back to the review's own env.
func orgBase(own, envPath string) string {
	if envPath == "" {
		return own
	}
	return "/" + envPath
}

// moveLine is one move in words. Tiles counts every tile row of the env,
// databases and crons too, so it says "everything", never "apps".
func moveLine(mv service.PlanMove) string {
	l := mv.Path + " moves from " + mv.From + " to " + mv.To + "."
	if mv.Tiles > 0 && mv.Downtime != "" {
		l += " Everything in it stops for " + mv.Downtime + "."
	}
	return l
}

// promoting is the env|release pairs a promote of this stack is queued or
// running for; a release being promoted has no review meanwhile.
func (h *handler) promoting(ctx context.Context, cd card) map[string]bool {
	out, _ := h.orch.PromotingNow(ctx, cd.s.Org.ID, cd.s.Stack.ID)
	return out
}

// placementStream is the Placement tab's stream with the mark of the box the
// row head sums up, so the head redraws when the box does.
func placementStream(base string, ro service.RunsOnView) string {
	return base + "/-/placement/live?was=" + stream.Mark(ro.Mark())
}
