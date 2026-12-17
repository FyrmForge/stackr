package components

import (
	"context"
	"strings"
	"testing"

	"github.com/a-h/templ"
)

func renderLive(t *testing.T, c templ.Component) string {
	t.Helper()
	var b strings.Builder
	if err := c.Render(context.Background(), &b); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestLiveTabPollsAndGuards(t *testing.T) {
	got := renderLive(t, LiveTab("/x?tab=a", "tab-a"))
	for _, want := range []string{`hx-get="/x?tab=a"`, `every 3s`, `hx-select="#tab-a"`, `hx-target="#tab-a"`, `hx-swap="morph"`, `data-poll-guard=`} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %s", want, got)
		}
	}
}

// An open dialog elsewhere on the page (a connection's settings) does not hold the banners:
// an action in it that clears a problem shows at once.
func TestBannersPoll(t *testing.T) {
	got := renderLive(t, Banners(Shell{BannersURL: "/-/banners", Upgrading: true}))
	for _, want := range []string{`id="banners"`, `hx-get="/-/banners"`, `id="upgrading"`, `dirty outside"`} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %s", want, got)
		}
	}
	if strings.Contains(renderLive(t, Banners(Shell{})), "hx-get") {
		t.Error("a shell with no BannersURL polls")
	}
}

// An idle job status never swaps the drawer: it only repaints when its tab is.
func TestJobStatusIdleDoesNotPoll(t *testing.T) {
	if strings.Contains(renderLive(t, JobStatus(JobStatusView{Kind: "deploy", State: "done", Refresh: "/d?tab=t"})), "hx-get") {
		t.Error("an idle job polls")
	}
}

func TestReleasesLive(t *testing.T) {
	if !strings.Contains(renderLive(t, Releases(ReleasesView{Live: "/d?tab=releases"})), `hx-select="#tab-releases"`) {
		t.Error("releases not live")
	}
	if !strings.Contains(renderLive(t, Review(ReviewView{Live: "/d?tab=releases&plan=x", Stream: "/s", Action: "/p"})), `hx-select="#tab-releases"`) {
		t.Error("the review is not live")
	}
}

// The Waiting poll does not stop for a focused or ticked box.
func TestWaitingPollGuardAllowsTicks(t *testing.T) {
	got := renderLive(t, Waiting(WaitingView{Live: "/-/waiting"}))
	if !strings.Contains(got, `data-poll-guard="rows"`) {
		t.Errorf("waiting guard: %s", got)
	}
}
