package components

import (
	"context"
	"strings"
	"testing"
)

func renderReview(t *testing.T, v ReviewView) string {
	t.Helper()
	var b strings.Builder
	if err := Review(v).Render(context.Background(), &b); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

var sampleRows = PlanView{Changes: []ChangeView{
	{Kind: "create", Tile: "pg", New: "operated", Details: []DetailView{{"Engine", "postgres"}, {"Major", "18"}, {"Volumes", "pgdata, new"}}},
	{Kind: "update", Tile: "web", Field: "image", Old: "1.4", New: "1.5"},
	{Kind: "create", Tile: "bazarr", New: "service", Details: []DetailView{{"Image", "shop-bazarr:2"}}},
	{Kind: "delete", Tile: "old"},
}}

// The review reads as one flat card: counts, rows with their summary, the
// first create row open, and the one button in the footer.
func TestReviewRows(t *testing.T) {
	if a, c, r := PlanCounts(sampleRows.Changes); a != 2 || c != 1 || r != 1 {
		t.Errorf("counts = %d %d %d", a, c, r)
	}
	body := renderReview(t, ReviewView{Back: "/b", Title: "Release 12 for prod", Chip: "Waiting", Tone: "accent", Plan: sampleRows, Button: "Promote to prod", Action: "/go"})
	for _, want := range []string{"2 to add", "1 to change", "1 to remove", "postgres 18", "image 1.4 to 1.5", "service, shop-bazarr:2", "pgdata, new",
		`<details class="group" data-keep-open open>`, `hx-post="/go"`, ">Promote to prod<", "Nothing is deployed until you press it.", ">Waiting<", `hx-get="/b"`} {
		if !strings.Contains(body, want) {
			t.Errorf("review lacks %q:\n%s", want, body)
		}
	}
	if strings.Count(body, `class="panel`) != 1 || strings.Contains(body, "<confirm-dialog") {
		t.Errorf("not one flat card:\n%s", body)
	}
	if strings.Contains(body, `every 3s`) {
		t.Errorf("an idle review polls:\n%s", body)
	}
}

// An admin's promote approves the access in their name; anyone else is told
// a server admin must. Neither stops the button.
func TestReviewAccess(t *testing.T) {
	a := &ReviewAccess{Tiles: []AccessTile{{"bazarr", []string{"share media@192.168.1.102", "device /dev/dri"}}, {"radarr", []string{"share media@192.168.1.102"}}}}
	v := ReviewView{Plan: sampleRows, Button: "Promote to prod", Action: "/go", Access: a}
	body := renderReview(t, v)
	for _, want := range []string{"2 tiles need elevated access", "A server admin must approve. Promote deploys the rest.", "device /dev/dri", `hx-post="/go"`} {
		if !strings.Contains(body, want) {
			t.Errorf("member lacks %q:\n%s", want, body)
		}
	}
	a.Admin = true
	if body = renderReview(t, v); !strings.Contains(body, "2 tiles get elevated access") || !strings.Contains(body, "Promoting approves this in your name.") {
		t.Errorf("admin:\n%s", body)
	}
	if strings.Contains(body, "disabled") {
		t.Errorf("access stops the button:\n%s", body)
	}
}

// A missing secret is a hard block fixed in place: the button is off with
// the reason, the value is a password field that posts to the re-plan.
func TestReviewMissingSecret(t *testing.T) {
	p := sampleRows
	p.Gaps = []GapView{{Kind: "secret", Label: "gate.password", Field: "gate.password", Post: "/fill"}}
	body := renderReview(t, ReviewView{Plan: p, Button: "Promote to prod", Action: "/go"})
	for _, want := range []string{"Cannot promote yet", "One secret is missing.", `type="password"`, `autocomplete="new-password"`, `hx-history="false"`, `hx-post="/fill"`, "Save and re-plan", "disabled", "Set gate.password first."} {
		if !strings.Contains(body, want) {
			t.Errorf("review lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, `hx-post="/go"`) {
		t.Errorf("a blocked review can promote:\n%s", body)
	}
}

// A running deploy blocks, names its release and its log, and the view
// follows it.
func TestReviewRunning(t *testing.T) {
	body := renderReview(t, ReviewView{Plan: sampleRows, Button: "Promote to prod", Action: "/go", Live: "/live", Stream: "/stream",
		Running: &ReviewRunning{Text: "Release 11 is deploying to prod. Wait for it.", Href: "/jobs/1"}})
	for _, want := range []string{"Release 11 is deploying to prod. Wait for it.", `href="/jobs/1"`, `hx-get="/live"`, `sse-connect="/stream"`, `hx-trigger="sse:review"`} {
		if !strings.Contains(body, want) {
			t.Errorf("review lacks %q:\n%s", want, body)
		}
	}
	for _, not := range []string{"banner-danger", "Cannot promote yet", "<button", "to change", "image"} {
		if strings.Contains(body, not) {
			t.Errorf("running review has %q:\n%s", not, body)
		}
	}
	if strings.Contains(body, "every ") {
		t.Errorf("review polls:\n%s", body)
	}
}

// A rollback is the same view with its own button, in danger.
func TestReviewRollback(t *testing.T) {
	body := renderReview(t, ReviewView{Plan: sampleRows, Title: "Roll back prod to release 10", Chip: "Rollback", Tone: "warn", Button: "Roll back prod", Danger: true, Action: "/go"})
	if !strings.Contains(body, "btn-danger") || !strings.Contains(body, ">Roll back prod<") || strings.Contains(body, "Promote") {
		t.Errorf("rollback:\n%s", body)
	}
}

// The stop chip is always in the bar, hidden while nothing failed.
func TestStopChip(t *testing.T) {
	var b strings.Builder
	_ = StopChip(false, false).Render(context.Background(), &b)
	if !strings.Contains(b.String(), `id="env-stop-chip"`) || !strings.Contains(b.String(), "hidden") {
		t.Errorf("chip = %s", b.String())
	}
}

// The review leads with the commit (hash, message), then who and when; the
// summary line always names all three counts; a blocked plan keeps the
// plain, disabled "Promote to prod" with a short hint.
func TestReviewHeadlineSummaryAndBlocked(t *testing.T) {
	v := ReviewView{Title: "Release 15 for prod", Commit: "0d1e1e9aaaa", Message: "fix login", By: "git push", Button: "Promote to prod", Action: "/go",
		Plan: PlanView{Blockers: []string{"auth.vulpe.dev is an external route."}, Fix: map[string]BlockerFix{"auth.vulpe.dev is an external route.": {Hint: "Remove the route first."}}}}
	body := renderReview(t, v)
	for _, want := range []string{">0d1e1e9<", "fix login", "pushed by git push", "What changes:", "0 to add, 0 to change, 0 to remove", ">Promote to prod<", "disabled", "Remove the route first."} {
		if !strings.Contains(body, want) {
			t.Errorf("review lacks %q:\n%s", want, body)
		}
	}
	if strings.Index(body, "fix login") > strings.Index(body, "pushed by") || strings.Contains(body, "Promote anyway") {
		t.Errorf("message must lead, no override:\n%s", body)
	}
}

// The moves are plain lines, no "Cannot promote yet" for them, and the one
// button carries the paths it shows; no screen text polls.
func TestReviewMoves(t *testing.T) {
	m := &ReviewMoves{Owner: true, Paths: []string{"shop/prod", "shop/qa"},
		Lines:    []string{"shop/prod moves from default to eu-prod. All 3 apps stop for about 20 s.", "shop/qa moves from default to eu-prod."},
		Warnings: []string{"prod mounts /srv/media, which is not copied"}}
	body := renderReview(t, ReviewView{Plan: sampleRows, Button: "Move and promote", Action: "/go", Include: "[name=move]", Moves: m})
	for _, want := range []string{"shop/prod moves from default to eu-prod. All 3 apps stop for about 20 s.", "shop/qa moves from default to eu-prod.", "which is not copied",
		`name="move" value="shop/prod"`, `name="move" value="shop/qa"`, ">Move and promote<", `hx-post="/go"`, `hx-include="[name=move]"`} {
		if !strings.Contains(body, want) {
			t.Errorf("review lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "Cannot promote yet") || strings.Contains(body, "every ") || strings.Contains(body, "Placement tab") {
		t.Errorf("dead end or poll left:\n%s", body)
	}
	m.Owner, m.NotOwner = false, "An organization owner has to promote this, it moves shop/prod to eu-prod."
	body = renderReview(t, ReviewView{Plan: sampleRows, Button: "Move and promote", Moves: m})
	if !strings.Contains(body, "An organization owner has to promote this") || strings.Contains(body, `name="move"`) || strings.Contains(body, "hx-post") {
		t.Errorf("not an owner:\n%s", body)
	}
}

// Running shows one line per step with its log and no button; failed offers
// the button again; held leaves only the link out.
func TestReviewRunStates(t *testing.T) {
	base := ReviewView{Plan: sampleRows, Button: "Move and promote", Action: "/go"}
	v := base
	v.Run = &ReviewRun{Live: true, Lines: []ReviewRunLine{{Text: "Moving shop/prod to eu-prod, step 2 of 5", Href: "/j/1"}}}
	body := renderReview(t, v)
	if !strings.Contains(body, "Moving shop/prod to eu-prod, step 2 of 5") || !strings.Contains(body, `href="/j/1"`) || strings.Contains(body, ">Move and promote<") {
		t.Errorf("running:\n%s", body)
	}
	v = base
	v.Run = &ReviewRun{Failed: "shop/prod did not move to eu-prod, so nothing was promoted. It still runs on default."}
	if body = renderReview(t, v); !strings.Contains(body, "so nothing was promoted") || !strings.Contains(body, ">Move and promote<") {
		t.Errorf("failed:\n%s", body)
	}
	v.Run = &ReviewRun{Failed: "stopped", Held: true, Open: "/acme/shop/prod/-/placement", Label: "Open Runs on"}
	if body = renderReview(t, v); !strings.Contains(body, "Open Runs on") || !strings.Contains(body, "disabled") {
		t.Errorf("held:\n%s", body)
	}
	v.Run = &ReviewRun{Done: "prod runs release 7 on eu-prod."}
	if body = renderReview(t, v); !strings.Contains(body, "prod runs release 7 on eu-prod.") {
		t.Errorf("done:\n%s", body)
	}
}

// A viewer who cannot press the button gets none, the sentence stays; a
// running job hides the plan; a release the env runs offers nothing.
func TestReviewLiveGaps(t *testing.T) {
	m := &ReviewMoves{Owner: false, NotOwner: "An organization owner has to promote this."}
	body := renderReview(t, ReviewView{Plan: sampleRows, Button: "Move and promote", Action: "", Moves: m})
	if strings.Contains(body, "<button") || !strings.Contains(body, "An organization owner has to promote this.") {
		t.Errorf("member:\n%s", body)
	}
	body = renderReview(t, ReviewView{Plan: sampleRows, Button: "Move and promote", Action: "/go",
		Run: &ReviewRun{Live: true, Lines: []ReviewRunLine{{Text: "Moving shop/dev to default, step 4 of 5"}}}})
	if !strings.Contains(body, "step 4 of 5") || strings.Contains(body, "to change") || strings.Contains(body, "image") {
		t.Errorf("running shows the plan:\n%s", body)
	}
	body = renderReview(t, ReviewView{Plan: PlanView{}, Button: "Promote to prod", Action: "/go", Current: "prod runs release 12."})
	if !strings.Contains(body, "prod runs release 12.") || strings.Contains(body, "Promote to prod") || strings.Contains(body, "Nothing is deployed until") || strings.Contains(body, "What changes:") || !strings.Contains(body, "Nothing changes.") {
		t.Errorf("current:\n%s", body)
	}
	body = renderReview(t, ReviewView{Plan: PlanView{}, Action: "/go", Current: "x", Run: &ReviewRun{Done: "prod runs release 12 on eu-prod."}})
	if strings.Count(body, "runs release 12") != 1 {
		t.Errorf("said twice:\n%s", body)
	}
}

// The list's lines sit in an element that is always there; each Move and
// promote they show brings its stream, and nothing moving brings none.
func TestReleasesLinesStream(t *testing.T) {
	draw := func(v ReleasesView) string {
		var b strings.Builder
		if err := Releases(v).Render(context.Background(), &b); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	body := draw(ReleasesView{Live: "/d?tab=releases", Lines: []LiveLine{{Text: "Moving shop/dev to eu-prod, step 4 of 5", Link: "Job log", Href: "/j"}},
		LineStreams: []string{"/a/s/dev/-/releases/r1/live?was=abc"}})
	for _, want := range []string{`id="rel-lines"`, "step 4 of 5", `sse-connect="/a/s/dev/-/releases/r1/live?was=abc"`, `hx-trigger="sse:review"`, `hx-select="#rel-lines"`, `hx-target="#rel-lines"`, `hx-swap="morph"`, `hx-get="/d?tab=releases"`} {
		if !strings.Contains(body, want) {
			t.Errorf("list lacks %q:\n%s", want, body)
		}
	}
	body = draw(ReleasesView{Live: "/d?tab=releases"})
	if !strings.Contains(body, `id="rel-lines"`) || strings.Contains(body, "sse:review") {
		t.Errorf("idle list:\n%s", body)
	}
}
