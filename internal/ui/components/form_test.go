package components

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/a-h/templ"
)

// The form skips the browser's bubbles; a password field gets the show
// toggle and its autocomplete token.
func TestFormNovalidatePasswordToggle(t *testing.T) {
	var b strings.Builder
	body := Field(FieldView{Name: "password", Label: "Password", Type: "password", Autocomplete: "new-password"})
	if err := Form("f", "/x").Render(templ.WithChildren(context.Background(), body), &b); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{" novalidate", "<password-toggle", `autocomplete="new-password"`} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("missing %q in %s", want, b.String())
		}
	}
}

// Without scripts the browser submits a form as its own method: a bare
// hx-post form would send its fields, passwords included, in the URL.
func TestFormPostsWithoutScripts(t *testing.T) {
	var b strings.Builder
	if err := Form("f", "/x").Render(context.Background(), &b); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{` method="post"`, ` action="/x"`} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("missing %q in %s", want, b.String())
		}
	}
}

// A field with an error is marked invalid and described by the error; a
// clean one is not. Two refused fields both show their reason.
func TestFieldInvalidAria(t *testing.T) {
	r := &Refused{Field: "cpu", Msg: "too many", More: map[string]string{"cpu": "too many", "mem": "too much"}}
	ctx := WithRefused(context.Background(), r)
	for name, want := range map[string]string{"cpu": "too many", "mem": "too much"} {
		var b strings.Builder
		if err := Field(FieldView{Name: name, Label: name}).Render(ctx, &b); err != nil {
			t.Fatal(err)
		}
		for _, w := range []string{`aria-invalid="true"`, `aria-describedby="error-` + name + `"`, want} {
			if !strings.Contains(b.String(), w) {
				t.Errorf("%s: missing %q in %s", name, w, b.String())
			}
		}
	}
	var b strings.Builder
	if err := Field(FieldView{Name: "ok", Label: "ok"}).Render(ctx, &b); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(b.String(), "aria-invalid") {
		t.Errorf("clean field marked invalid: %s", b.String())
	}
}

// A hand-written form that holds a password input must post natively too:
// without scripts a GET would put the password in the URL. Scans the .templ
// sources, so it sees only literal inputs in the form's own markup.
func TestSecretFormsHaveMethodPost(t *testing.T) {
	err := filepath.WalkDir("../..", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".templ") {
			return err
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		s := string(src)
		for i := 0; ; {
			start := strings.Index(s[i:], "<form")
			if start < 0 {
				break
			}
			start += i
			end := strings.Index(s[start:], "</form>")
			if end < 0 {
				break
			}
			body := s[start : start+end]
			open := body[:strings.Index(body, ">")+1]
			if (strings.Contains(body, `type="password"`) || strings.Contains(body, `Type: "password"`) || strings.Contains(body, `name="env"`)) && !strings.Contains(open, `method="post"`) {
				t.Errorf("%s: secret form without method=\"post\": %s", path, open)
			}
			i = start + end + len("</form>")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// The changes waiting for Apply can hold a typed secret.
func TestPendingFooterPostsWithoutScripts(t *testing.T) {
	var b strings.Builder
	if err := PendingFooter(PendingView{Action: "/apply"}).Render(context.Background(), &b); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), ` method="post" action="/apply"`) {
		t.Errorf("pending form without a native post: %s", b.String())
	}
}
