package canvas

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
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

// reviewState is what the review can change on by itself, as text: the Move
// and promote of the release and the deploy that holds it.
func (h *handler) reviewState(ctx context.Context, cd card, e service.Environment, release string) (string, error) {
	st, err := h.orch.PromoteMoveStatus(ctx, e.ID, release)
	if err != nil {
		return "", err
	}
	s := "none"
	if st != nil {
		s = fmt.Sprintf("%+v", *st)
	}
	if run := h.rolloutRunning(ctx, cd, e, nil, release); run != nil {
		s += fmt.Sprintf("|%+v", *run)
	}
	// a promote without moves flips it too: the newest promote or deploy of
	// the env in any state, and the release the env runs
	js, err := h.orch.ScopeJobs(ctx, cd.s.Org.ID, cd.s.Stack.ID, e.ID, 10)
	if err != nil {
		return "", err
	}
	for _, j := range js { // newest first
		if j.Kind == "promote" || j.Kind == "deploy" {
			s += "|" + j.ID + ":" + j.State
			break
		}
	}
	es, err := h.orch.Ladder(ctx, cd.s.Stack.ID)
	if err != nil {
		return "", err
	}
	for _, en := range es {
		if en.ID == e.ID && en.ReleaseID != nil {
			s += "|runs:" + *en.ReleaseID
		}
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
		js, err := h.orch.ScopeJobs(ctx, cd.s.Org.ID, cd.s.Stack.ID, e.ID, 50)
		if err != nil {
			continue
		}
		for _, j := range js { // newest first
			if j.Kind != "promote" || j.ReleaseID == nil {
				continue
			}
			rel := *j.ReleaseID
			live := j.State == "queued" || j.State == "waiting" || j.State == "running"
			if !live && e.ReleaseID != nil && *e.ReleaseID == rel {
				break // the env runs it: nothing to say
			}
			st, err := h.orch.PromoteMoveStatus(ctx, e.ID, rel)
			if err != nil || st == nil || (!live && st.State != service.PromoteFailed) {
				break
			}
			envBase := "/" + cd.s.Org.Slug + "/" + cd.s.Stack.Slug + "/" + e.Slug
			href := func(base, id string) string {
				if !logs || id == "" {
					return ""
				}
				return base + "/-/jobs/" + id
			}
			rv := h.runView(ctx, st, e, rel, envBase, href)
			if live {
				for _, l := range rv.Lines {
					out = append(out, comp.LiveLine{Text: l.Text, Link: "Job log", Href: l.Href})
				}
			} else if rv.Failed != "" {
				l := comp.LiveLine{Text: rv.Failed}
				if review {
					l.Link, l.Href = "Open", base+"?tab=releases&env="+e.ID+"&plan="+rel
				}
				out = append(out, l)
			}
			// the line can still change by itself: a running move, a copy back that ends
			if (live && len(rv.Lines) > 0) || (!live && rv.Held) {
				streams = append(streams, h.reviewStreamURL(ctx, cd, e, rel))
			}
			break
		}
	}
	return out, streams
}

// reviewStreamURL is the stream with the mark of the state the page draws.
func (h *handler) reviewStreamURL(ctx context.Context, cd card, e service.Environment, release string) string {
	u := "/" + cd.s.Org.Slug + "/" + cd.s.Stack.Slug + "/" + e.Slug + "/-/releases/" + release + "/live"
	if s, err := h.reviewState(ctx, cd, e, release); err == nil {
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
	st, err := h.orch.PromoteMoveStatus(ctx, e.ID, release)
	if err != nil {
		return err
	}
	if len(p.Plan.Moves) == 0 && st == nil {
		return nil
	}
	envBase := "/" + cd.s.Org.Slug + "/" + cd.s.Stack.Slug + "/" + e.Slug
	logs := can(c, cd.s, "deployment.read")
	jobHref := func(base, id string) string {
		if !logs || id == "" {
			return ""
		}
		return base + "/-/jobs/" + id
	}
	if len(p.Plan.Moves) > 0 {
		rv.Plan.Blockers = p.Rest
		owner := can(c, cd.s, "placement.write")
		m := &comp.ReviewMoves{Owner: owner}
		var who []string
		for _, mv := range p.Plan.Moves {
			l := moveLine(mv)
			m.Lines = append(m.Lines, l)
			m.Warnings = append(m.Warnings, mv.Warnings...)
			m.Paths = append(m.Paths, mv.Path)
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
	if st != nil {
		rv.Run = h.runView(ctx, st, e, release, envBase, jobHref)
	}
	return nil
}

// runView is the Move and promote in words, from the job rows alone.
func (h *handler) runView(ctx context.Context, st *service.PromoteMoveStatus, e service.Environment, release, envBase string, jobHref func(base, id string) string) *comp.ReviewRun {
	r := &comp.ReviewRun{}
	trim := func(s string) string { return strings.TrimRight(s, ". ") }
	switch st.State {
	case service.PromoteQueued, service.PromoteMoving:
		r.Live = true
		for _, en := range st.Envs {
			if en.State == "done" {
				continue
			}
			txt := "Waiting to move " + en.Path + " to " + en.Target
			if en.Step > 0 {
				txt = "Moving " + en.Path + " to " + en.Target + ", step " + strconv.Itoa(en.Step) + " of " + strconv.Itoa(en.Steps)
			}
			r.Lines = append(r.Lines, comp.ReviewRunLine{Text: txt, Href: jobHref(orgBase(envBase, en.EnvPath), en.JobID)})
		}
	case service.PromotePromoting:
		r.Live = true
		txt := "Promoting release " + strconv.Itoa(st.Number)
		if st.Parked {
			txt += ". It waits for host access to be approved"
		}
		r.Lines = append(r.Lines, comp.ReviewRunLine{Text: txt, Href: jobHref(envBase, st.JobID)})
	case service.PromoteFailed:
		var en, live *service.PromoteMoveEnv
		var moved []string
		for i := range st.Envs {
			x := &st.Envs[i]
			switch {
			case x.State == "done":
				moved = append(moved, x.Path+" already moved and runs on "+x.Target+".")
			case x.Path == st.Failed:
				en = x
			case x.State == service.RunsOnQueued || x.State == service.RunsOnMoving || x.State == service.RunsOnBack:
				live = x
			}
		}
		also := ""
		if len(moved) > 0 {
			also = " " + strings.Join(moved, " ")
		}
		switch {
		case en != nil && (en.State == service.RunsOnStopped || en.State == service.RunsOnBack):
			r.Held = true
			r.Failed = en.Path + " did not move to " + en.Target + ", so nothing was promoted. Its data is copying back, so it stays stopped until that is done."
			if reason := trim(en.Reason); reason != "" {
				r.Failed += " " + reason + "."
			}
			r.Failed += also
			r.Open, r.Label = "/"+en.EnvPath+"/-/placement", "Open Runs on"
		case en != nil && en.State == service.RunsOnStuck:
			r.Held = true
			r.Failed = en.Path + " did not move to " + en.Target + ", so nothing was promoted. The move did not finish." + also
			r.Open, r.Label = "/"+en.EnvPath+"/-/placement", "Open Runs on"
		case en != nil:
			r.Failed = en.Path + " did not move to " + en.Target + ", so nothing was promoted."
			if reason := trim(en.Reason); reason != "" {
				r.Failed += " " + reason + "."
			}
			if en.Still != "" {
				r.Failed += " It still runs on " + en.Still + "."
			}
			r.Failed += also
		case live != nil:
			r.Held = true // a resumed move is running: promote again when it is done
			r.Failed = live.Path + " is still moving to " + live.Target + ". Release " + strconv.Itoa(st.Number) + " was not promoted. Promote it again when the move is done." + also
		case st.MovesStopped && len(moved) > 0:
			r.Failed = "Release " + strconv.Itoa(st.Number) + " was not promoted, because a move was cut off." + also + " Promote it again."
		default:
			r.Failed = "Release " + strconv.Itoa(st.Number) + " did not deploy. " + trim(st.Reason) + "." + also
		}
	case service.PromoteDone:
		if v, err := h.orch.RunsOn(ctx, service.ScopeEnv, e.ID); err == nil && v.Name != "" {
			r.Done = e.Name + " runs release " + strconv.Itoa(st.Number) + " on " + v.Name + "."
		}
	}
	return r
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
// running for. One parked on an approval or a value keeps its review: that
// page says what it waits for.
func (h *handler) promoting(ctx context.Context, cd card) map[string]bool {
	out := map[string]bool{}
	js, err := h.orch.ScopeJobs(ctx, cd.s.Org.ID, cd.s.Stack.ID, "", 0, "queued", "running")
	if err != nil {
		return out
	}
	for _, j := range js {
		var p struct {
			EnvID     string `json:"env_id"`
			ReleaseID string `json:"release_id"`
		}
		if j.Kind == "promote" && json.Unmarshal([]byte(j.Payload), &p) == nil && p.EnvID != "" && p.ReleaseID != "" {
			out[p.EnvID+"|"+p.ReleaseID] = true
		}
	}
	return out
}
