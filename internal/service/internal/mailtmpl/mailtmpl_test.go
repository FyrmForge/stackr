package mailtmpl

import (
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite golden files")

const (
	url  = "https://stackr.example.com"
	host = "stackr.example.com"
)

func golden(t *testing.T, name, got string) {
	t.Helper()
	p := filepath.Join("testdata", name)
	if *update {
		if err := os.WriteFile(p, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if string(want) != got {
		t.Errorf("%s differs; run with -update and review", name)
	}
}

func TestGolden(t *testing.T) {
	cases := map[string]Mail{
		"button": {
			Subject: "Sam Patel invited you to Acme on stackr", Preheader: "Accept the invite to join Acme.",
			Heading: "Join Acme on stackr", Paras: []string{"Sam Patel invited you to join Acme as a member.", "This invite expires on 16-12-2026."},
			Button: "Accept invite", URL: url + "/invite/9f3k2m7x",
			After: []string{"If you do not know Sam, ignore this email."}, Why: "You got this because Sam Patel invited this address to Acme.",
		},
		"plain": {
			Subject: "Test email from " + host, Preheader: "If you can read this, mail works.",
			Paras: []string{"This is a test email."}, Why: "You got this because someone sent a test email.",
		},
	}
	for name, m := range cases {
		h, tx, err := Render(m, url, host)
		if err != nil {
			t.Fatal(err)
		}
		golden(t, name+".html", h)
		golden(t, name+".txt", tx)
	}
	h, _, _ := Render(cases["plain"], url, host)
	if strings.Contains(h, "Button not working") {
		t.Error("link line without button")
	}
}

func TestEscapes(t *testing.T) {
	h, _, err := Render(Mail{Subject: `<script>x</script>`, Heading: `a "q" <script>alert(1)</script>`, Paras: []string{`<script>alert('x')</script> "hi"`}, Why: `<b>`}, url, host)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(h, "<script") || strings.Contains(h, "<b>") {
		t.Error("unescaped user text")
	}
	if !strings.Contains(h, "&lt;script&gt;") {
		t.Error("expected escaped script")
	}
}

func TestJavascriptURL(t *testing.T) {
	h, _, err := Render(Mail{Button: "Go", URL: "javascript:alert(1)"}, url, host)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(h, `href="javascript:`) {
		t.Error("javascript href emitted")
	}
}
