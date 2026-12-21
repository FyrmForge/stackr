package components

import (
	"context"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/a-h/templ"
)

// Shell.NodeDown renders the offline banner under the top bar; empty
// renders none.
func TestNodeDownBanner(t *testing.T) {
	render := func(down string) string {
		var b strings.Builder
		s := Shell{Crumbs: []Link{{Label: "acme", Href: "/acme"}}, NodeDown: down}
		if err := Layout(s, templ.NopComponent).Render(context.Background(), &b); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	msg := "h3 is offline, last seen 14 min ago. Deploys here are refused until it is back."
	if got := render(msg); !strings.Contains(got, `id="node-down"`) || !strings.Contains(got, msg) {
		t.Errorf("no banner:\n%s", got)
	}
	if got := render(""); strings.Contains(got, "node-down") {
		t.Error("an empty NodeDown rendered a banner")
	}
}

// The problem banner draws the first three, then "and N more"; a critical
// one sets the danger tone. It shows on a page with no crumbs too.
func TestProblemBanner(t *testing.T) {
	var ps []Problem
	for i := range 5 {
		ps = append(ps, Problem{Critical: i == 0, Message: "problem " + string(rune('a'+i)), Href: "/-/admin/backups", LinkText: "Open backups"})
	}
	var b strings.Builder
	if err := Layout(Shell{User: "a@x.test", Admin: true, Problems: ps, ProblemsMore: "/-/admin/backups"}, templ.NopComponent).Render(context.Background(), &b); err != nil {
		t.Fatal(err)
	}
	got := b.String()
	_, banner, _ := strings.Cut(got, `id="problems"`)
	banner, _, _ = strings.Cut(banner, "</ul>")
	if !strings.Contains(got, `id="problems" role="alert"`) || !strings.Contains(banner, "bg-rw-danger/10") {
		t.Errorf("no danger banner:\n%s", got)
	}
	if n := strings.Count(banner, "Open backups"); n != 3 || !strings.Contains(banner, "and 2 more") || strings.Contains(banner, "problem d") {
		t.Errorf("%d lines:\n%s", n, banner)
	}
	b.Reset()
	if err := Layout(Shell{}, templ.NopComponent).Render(context.Background(), &b); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(b.String(), `id="problems"`) {
		t.Error("no problems rendered a banner")
	}
}

// A skipped job (its node was offline) reads as a muted word, not a failure.
func TestSkippedJobBadgeIsMuted(t *testing.T) {
	var b strings.Builder
	if err := JobBadge("skipped").Render(context.Background(), &b); err != nil {
		t.Fatal(err)
	}
	if got := b.String(); !strings.Contains(got, "skipped") || !strings.Contains(got, "text-rw-muted") {
		t.Errorf("badge = %s", got)
	}
}

func renderBanner(t *testing.T, ps []Problem) string {
	t.Helper()
	var b strings.Builder
	if err := Layout(Shell{User: "a@x.test", Admin: true, Problems: ps, ProblemsMore: "/-/admin/overview"}, templ.NopComponent).Render(context.Background(), &b); err != nil {
		t.Fatal(err)
	}
	_, banner, _ := strings.Cut(b.String(), `id="problems"`)
	return banner
}

// A group is a <details> with its members flat inside, Retry all and Dismiss
// beside it (never inside the summary); a member keeps its own Retry and Dismiss. The
// service flags decide every button.
func TestProblemBannerGroup(t *testing.T) {
	next := time.Date(2026, 12, 15, 3, 15, 0, 0, time.UTC)
	g := Problem{Key: "group.backup|d1|unreachable", Message: "2 backups failing: cannot reach s3.x.", CanRetry: true, CanDismiss: true,
		NextTry: next, Members: []Problem{
			{Key: "backup.schedule|v1", Name: "acme/web/prod data", CanRetry: true, CanDismiss: true, NextTry: next, Href: "/a", LinkText: "Open backups"},
			{Key: "backup.schedule|v2", Name: "acme/web/prod logs", Trying: true, CanRetry: true, CanDismiss: true},
		}}
	got := renderBanner(t, []Problem{g})
	for _, want := range []string{
		`<details`, `id="banner-problem-open-group.backup|d1|unreachable"`, `data-keep-open`, "Next try", "Trying now", "max-h-60",
		`hx-post="/-/admin/problems/retry"`, `hx-post="/-/admin/problems/dismiss"`,
		`aria-label="Retry all: 2 backups failing`, `aria-label="Dismiss: 2 backups failing`,
		`aria-label="Retry: acme/web/prod data"`, `aria-label="Dismiss: acme/web/prod data"`, `aria-label="Dismiss: acme/web/prod logs"`, "&#34;key&#34;:&#34;backup.schedule|v1&#34;",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if !regexp.MustCompile(`<button[^>]*aria-label="Retry: acme/web/prod logs"[^>]* aria-disabled="true"`).MatchString(got) ||
		regexp.MustCompile(`<button[^>]*aria-label="Retry: acme/web/prod data"[^>]* aria-disabled="true"`).MatchString(got) {
		t.Error("only the member that is trying has its Retry kept, disabled")
	}
	sum, _, _ := strings.Cut(strings.SplitN(got, "<summary", 2)[1], "</summary>")
	if strings.Contains(sum, "<button") {
		t.Errorf("button inside summary:\n%s", sum)
	}
	if n := strings.Count(got, `hx-post=`); n != 6 {
		t.Errorf("%d buttons, want Retry all, Dismiss, two member Retry, two member Dismiss", n)
	}

	off, _, _ := strings.Cut(renderBanner(t, []Problem{{Key: "node.h1", Message: "h1 is offline."}}), "</ul>")
	if strings.Contains(off, "<button") || strings.Contains(off, "<details") {
		t.Errorf("flags off still drew buttons:\n%s", off)
	}
}

// The problem region is the admin's even with nothing open, fed by its
// stream: no poll in it, and none of it inside the polled #banners.
func TestProblemRegionHasNoPoll(t *testing.T) {
	var b strings.Builder
	if err := Layout(Shell{User: "a@x.test", Admin: true, BannersURL: "/-/banners"}, templ.NopComponent).Render(context.Background(), &b); err != nil {
		t.Fatal(err)
	}
	got := b.String()
	_, region, ok := strings.Cut(got, `id="problem-region"`)
	if !ok {
		t.Fatalf("no region for an admin with no problems:\n%s", got)
	}
	region, _, _ = strings.Cut(region, `id="banners"`)
	if !strings.Contains(region, `data-stream="/-/admin/problems/events"`) || strings.Contains(region, `every`) {
		t.Errorf("region:\n%s", region)
	}
	b.Reset()
	_ = Layout(Shell{User: "u@x.test"}, templ.NopComponent).Render(context.Background(), &b)
	if strings.Contains(b.String(), "problem-region") {
		t.Error("a non-admin got the region")
	}
}

// Trying and Waiting come from the service flags: a word, and the Retry stays
// in place, disabled.
func TestProblemStatesHideRetry(t *testing.T) {
	for flag, word := range map[string]string{"trying": "Trying now", "waiting": "Waiting to run"} {
		p := Problem{Key: "backup.panel", Message: "Panel backup failing.", CanDismiss: true, Trying: flag == "trying", Waiting: flag == "waiting"}
		got := renderBanner(t, []Problem{p})
		off := regexp.MustCompile(`<button[^>]*aria-label="Retry[^"]*"[^>]* aria-disabled="true"`)
		if !strings.Contains(got, word) || !off.MatchString(got) || !strings.Contains(got, `aria-label="Dismiss`) {
			t.Errorf("%s:\n%s", flag, got)
		}
		g := Problem{Key: "group.x", Message: "2 failing.", CanDismiss: true, Trying: p.Trying, Waiting: p.Waiting, Members: []Problem{p, p}}
		if got := renderBanner(t, []Problem{g}); !strings.Contains(got, word) || !off.MatchString(got) {
			t.Errorf("group %s:\n%s", flag, got)
		}
	}
}

// Some members running: "3 of 34 trying now."; all: "Trying now."; the banner
// says "and 1 more problem"; its ids differ from Overview's.
func TestProblemGroupCountsAndMore(t *testing.T) {
	ms := []Problem{{Key: "a", Name: "a", Trying: true, CanRetry: true}, {Key: "b", Name: "b", Waiting: true, CanRetry: true}, {Key: "c", Name: "c", CanRetry: true}}
	g := Problem{Key: "group.x", Message: "3 backups failing.", CanRetry: true, Trying: true, Waiting: true, Members: ms}
	got := renderBanner(t, []Problem{g})
	for _, want := range []string{"1 of 3 trying now.", "1 of 3 waiting to run."} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	for i := range ms {
		ms[i].Trying = true
	}
	if got := renderBanner(t, []Problem{g}); !strings.Contains(got, "Trying now.") || strings.Contains(got, "of 3 trying") {
		t.Errorf("all members trying:\n%s", got)
	}
	var many []Problem
	for i := range 4 {
		many = append(many, Problem{Key: "p" + string(rune('a'+i)), Message: "m"})
	}
	if got := renderBanner(t, many); !strings.Contains(got, "and 1 more problem<") {
		t.Errorf("one more:\n%s", got)
	}
	if got := renderBanner(t, append(many, many[0], many[1])); !strings.Contains(got, "and 3 more problems<") {
		t.Errorf("many more:\n%s", got)
	}
	if strings.Contains(renderBanner(t, many), `id="problem-pa"`) {
		t.Error("the banner reuses Overview's row id")
	}
}
