package dialog

import (
	"context"
	"strings"
	"testing"

	c "github.com/FyrmForge/stackr/internal/ui/components"
)

// Each step shows its own fields and carries the rest as hidden inputs; the
// review lists what was typed and, for an app, offers Deploy now. The confirms
// build (Delete and Rollback are type-the-name, so they must say what is kept).
func TestCreateTileSteps(t *testing.T) {
	render := func(v CreateTileView) string {
		var b strings.Builder
		v.Action = "/x"
		if err := CreateTile(v).Render(context.Background(), &b); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	for name, tc := range map[string]struct {
		v    CreateTileView
		want []string
		not  []string
	}{
		"what":         {CreateTileView{Step: 1, Errors: map[string]string{"name": "taken"}}, []string{`name="what"`, `value="app" checked`, "taken"}, []string{`id="image_ref"`}},
		"image":        {CreateTileView{Step: 2}, []string{`id="image_ref"`, `value="service" checked`}, []string{`id="git_url"`}},
		"repo":         {CreateTileView{Step: 2, From: "repo", Hosts: "github.com"}, []string{`id="git_url"`, "github.com"}, []string{`id="image_ref"`}},
		"cron":         {CreateTileView{Step: 2, Runs: "cron"}, []string{`id="schedule"`}, nil},
		"cron git":     {CreateTileView{Step: 2, Runs: "cron", From: "repo"}, []string{`id="schedule"`, `id="git_url"`}, nil},
		"function":     {CreateTileView{Step: 2, Runs: "function"}, []string{`name="trigger"`}, nil},
		"database":     {CreateTileView{Step: 2, What: "database"}, []string{`name="engine"`}, []string{`name="dump"`}},
		"slice":        {CreateTileView{Step: 2, What: "slice"}, []string{`name="provision_from"`}, nil},
		"basics":       {CreateTileView{Step: 3}, []string{`id="port"`, `name="volumes"`, `name="env"`, `name="auto_domain"`}, nil},
		"basics cron":  {CreateTileView{Step: 3, Runs: "cron"}, []string{`name="volumes"`}, []string{`id="port"`}},
		"review":       {CreateTileView{Step: 4, Name: "web", Image: "nginx:1", Env: "A=1\nB=2"}, []string{"Deploy now", "nginx:1", "2 variables"}, nil},
		"db review":    {CreateTileView{What: "database", Engine: "postgres", Seed: true, Step: 3}, []string{"Deploy now", `name="dump"`}, nil},
		"slice review": {CreateTileView{What: "slice", Step: 3}, nil, []string{"Deploy now"}},
		"error step":   {CreateTileView{Runs: "cron", Errors: map[string]string{"schedule": "bad"}}, []string{`id="schedule"`, "bad"}, nil},
	} {
		got := render(tc.v)
		for _, w := range tc.want {
			if !strings.Contains(got, w) {
				t.Errorf("%s: no %s in\n%s", name, w, got)
			}
		}
		for _, w := range tc.not {
			if strings.Contains(got, w) {
				t.Errorf("%s: has %s in\n%s", name, w, got)
			}
		}
	}
	// the answers of the steps not shown ride along
	if got := render(CreateTileView{Step: 4, Name: "web", Image: "nginx:1", Port: "80"}); !strings.Contains(got, `name="image_ref" value="nginx:1"`) || !strings.Contains(got, `name="port" value="80"`) {
		t.Errorf("review dropped an answer:\n%s", got)
	}
}

func TestConfirmsBuild(t *testing.T) {
	for _, v := range []c.ConfirmView{
		Stop("api", "/s", "#d"),
		Delete("api", "/d", "#d"),
		Rollback("dev", "release 3", "/rb", "#d"),
	} {
		if err := c.Confirm(v).Render(context.Background(), &strings.Builder{}); err != nil {
			t.Fatal(err)
		}
	}
}

// Without scripts the browser sends the review step itself: only a multipart
// post carries the dump's content, not just its file name.
func TestCreateTilePostsFilesWithoutScripts(t *testing.T) {
	var b strings.Builder
	if err := CreateTile(CreateTileView{Action: "/tiles"}).Render(context.Background(), &b); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{` method="post"`, ` action="/tiles"`, ` enctype="multipart/form-data"`} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("missing %q", want)
		}
	}
}

// Without scripts the browser sends the stack dialog as a GET, which would
// put the repository in the URL: the config step's GET leaves it out.
func TestCreateStackPostsWithoutScripts(t *testing.T) {
	var b strings.Builder
	if err := CreateStack(CreateStackView{Action: "/stacks"}).Render(context.Background(), &b); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{` method="post"`, ` action="/stacks"`, ` hx-params="not repo"`} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("missing %q", want)
		}
	}
}
