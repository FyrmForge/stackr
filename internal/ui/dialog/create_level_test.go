package dialog

import (
	"context"
	"strings"
	"testing"
)

func TestCreateLevel(t *testing.T) {
	var b strings.Builder
	_ = CreateLevel(CreateLevelView{
		Kind:   "env",
		Action: "/o/s/-/new-env",
		Name:   "prod",
		Errors: map[string]string{"name": "taken"},
	}).Render(context.Background(), &b)
	_ = CreateLevel(CreateLevelView{Kind: "stack", Action: "/o/-/new-stack"}).Render(context.Background(), &b)
	got := b.String()
	for _, w := range []string{
		`id="create-env"`,
		`hx-target="#create-env"`,
		"taken",
		`name="from"`,
		`id="create-stack"`,
	} {
		if !strings.Contains(got, w) {
			t.Errorf("no %s in\n%s", w, got)
		}
	}
	if strings.Count(got, `name="from"`) != 2 {
		t.Error("the stack form asks where releases come from")
	}
	b.Reset()
	_ = CreateLevel(CreateLevelView{Kind: "env", First: true}).Render(context.Background(), &b)
	if strings.Contains(b.String(), `value="promote"`) || strings.Contains(b.String(), "Releases come from") ||
		!strings.Contains(b.String(), `type="hidden" name="from" value="branch"`) {
		t.Error("the first env is asked where releases come from")
	}
	_ = DeleteOrg("acme", "/a", "#t") // a type-the-name confirm must say what is kept
}

// The new-stack dialog says what a stack is, then asks about the config
// repo: yes shows the binding fields, no the first environment.
func TestCreateStack(t *testing.T) {
	render := func(v CreateStackView) string {
		var b strings.Builder
		v.Action = "/o/-/new-stack"
		_ = CreateStack(v).Render(context.Background(), &b)
		return b.String()
	}
	no := render(CreateStackView{Env: "production", EnvBranch: "main"})
	for _, w := range []string{"A stack is one app", `id="env"`, `name="env_branch"`, `value="no" checked`} {
		if !strings.Contains(no, w) {
			t.Errorf("no %s in\n%s", w, no)
		}
	}
	yes := render(CreateStackView{Config: "yes", Name: "blog"})
	if !strings.Contains(yes, `name="repo"`) || strings.Contains(yes, `id="env"`) || !strings.Contains(yes, `value="yes" checked`) {
		t.Errorf("yes:\n%s", yes)
	}
	if got := render(CreateStackView{Errors: map[string]string{"env": "taken"}}); !strings.Contains(got, `<section data-step>`) || !strings.Contains(got, "taken") {
		t.Errorf("a refusal on the second step opens it:\n%s", got)
	}
}
