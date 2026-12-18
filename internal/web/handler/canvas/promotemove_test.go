package canvas

import (
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service"
)

func TestMoveLineSaysEverythingNotApps(t *testing.T) {
	l := moveLine(service.PlanMove{Path: "shop/prod", From: "default", To: "eu-prod", Tiles: 3, Downtime: "about 20 s"})
	if l != "shop/prod moves from default to eu-prod. Everything in it stops for about 20 s." || strings.Contains(l, "apps") {
		t.Errorf("line = %q", l)
	}
	if l := moveLine(service.PlanMove{Path: "shop/prod", From: "a", To: "b", Downtime: "about 5 s"}); strings.Contains(l, "stops") {
		t.Errorf("an env with no tiles stops nothing: %q", l)
	}
}

// The service's words get the handler's links: a job log only for a viewer
// who may read it, and Runs on for the env that waits on a way out.
func TestRunOfMapsLinks(t *testing.T) {
	run := service.PromoteRun{Live: true, Held: true, OpenEnvPath: "a/b/c",
		Lines: []service.PromoteRunLine{{Text: "x", EnvPath: "a/b/d", JobID: "j1"}, {Text: "y", JobID: "j2"}}}
	r := runOf(run, "/a/b/c", jobHref(true))
	if r.Lines[0].Href != "/a/b/d/-/jobs/j1" || r.Lines[1].Href != "/a/b/c/-/jobs/j2" || r.Open != "/a/b/c/-/placement" || !r.Held {
		t.Errorf("run = %+v", r)
	}
	if r = runOf(run, "/a/b/c", jobHref(false)); r.Lines[0].Href != "" {
		t.Errorf("link for a viewer who may not read logs: %+v", r.Lines)
	}
}
