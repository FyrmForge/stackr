package connectors

import (
	"strings"
	"testing"
)

func reviewOf() ReviewView {
	return ReviewView{
		Post: "/x/apply", Total: 3, Label: "Hetzner DNS", Version: "1.2.0", Jobs: []string{"Manages DNS records."},
		Perms: []Perm{
			{Name: "addresses.read", Words: "Read your addresses", Reason: "Finds the names."},
			{Name: "secrets.read", Words: "Read your secrets", Reason: "To sign requests.", Dangerous: true},
		},
		Hosts: []Host{{Host: "dns.hetzner.com", Reason: "Reads zones."}},
		Image: "ghcr.io/acme/x@sha256:" + strings.Repeat("9", 64), Digest: "sha256:" + strings.Repeat("9", 64),
		Nodes:    []NodeChoice{{ID: "n1", Name: "ctrl", Picked: true}, {ID: "n2", Name: "w1", Why: "It is offline."}},
		NodeName: "ctrl", Memory: "128", CPU: "0.25", Editable: true, Button: "Install", Busy: "Installing. This can take a minute.", BusyButton: "Installing",
	}
}

func html(t *testing.T, v ReviewView) string {
	t.Helper()
	var b strings.Builder
	if err := InstallReview(v).Render(t.Context(), &b); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// A dangerous permission is marked, a node that cannot be picked is disabled
// with its reason, and the review is flat inside the one dialog.
func TestReviewMarksDangerAndDisabledNodes(t *testing.T) {
	b := html(t, reviewOf())
	for _, want := range []string{"Dangerous", `value="n2" data-label="w1" disabled`, "It is offline.", `value="n1" data-label="ctrl" checked`, "settings-read", `data-edit`} {
		if !strings.Contains(b, want) {
			t.Errorf("missing %q in:\n%s", want, b)
		}
	}
	if strings.Count(b, "Dangerous") != 1 {
		t.Errorf("only the dangerous permission is marked:\n%s", b)
	}
}

// An update keeps its limits: no pencil, no radio, no field for them.
func TestReviewWithoutPencils(t *testing.T) {
	v := reviewOf()
	v.Editable, v.Nodes = false, nil
	b := html(t, v)
	for _, no := range []string{"data-edit", `type="radio"`, `name="memory"`, `name="cpu"`} {
		if strings.Contains(b, no) {
			t.Errorf("unexpected %q", no)
		}
	}
}

// Text from a manifest is escaped.
func TestReviewEscapes(t *testing.T) {
	v := reviewOf()
	v.Label, v.Hint = "<script>x</script>", "<img src=x>"
	v.Perms[0].Reason = `"><svg onload=1>`
	v.Hosts[0].Host = "<b>h</b>"
	b := html(t, v)
	for _, no := range []string{"<script>x", "<img src=x>", "<svg onload", "<b>h"} {
		if strings.Contains(b, no) {
			t.Errorf("unescaped %q", no)
		}
	}
}

// A permission's name chip sits beside its words, never under them, however
// long the words are: the same row as the drawer's Settings tab.
func TestReviewPermissionChipBesideWords(t *testing.T) {
	v := reviewOf()
	v.Perms = []Perm{{Name: "addresses.read", Words: "Can see your addresses and which server serves each"}}
	b := html(t, v)
	if !strings.Contains(b, `flex items-start justify-between gap-2`) || !strings.Contains(b, `flex shrink-0 items-center gap-1`) {
		t.Errorf("the chip is not in its own column:\n%s", b)
	}
}

// The busy line shares the footer's one row with the busy button, so the
// footer is no taller while it runs.
func TestBusyLineIsOnTheFooterRow(t *testing.T) {
	b := html(t, reviewOf())
	i := strings.Index(b, "Installing. This can take a minute.")
	if i < 0 || strings.Contains(b[i:], "flex-col") || !strings.Contains(b[:i], `modal-foot hidden group-[.htmx-request]:flex`) {
		t.Errorf("the busy line is not on the footer row:\n%s", b)
	}
}

// A held number reads like the row at rest: the unit rides on the input.
func TestReviewNumberRowsCarryTheirUnit(t *testing.T) {
	b := html(t, reviewOf())
	for _, want := range []string{`data-unit=" MB"`, `data-unit=""`} {
		if !strings.Contains(b, want) {
			t.Errorf("missing %q in:\n%s", want, b)
		}
	}
}

// An update of the image alone says so, not "1.1.0 to 1.1.0".
func TestChangeSameVersionNewImage(t *testing.T) {
	var b strings.Builder
	if err := change(ChangeView{From: "1.1.0", To: "1.1.0"}).Render(t.Context(), &b); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), "Same version 1.1.0, new image.") || strings.Contains(b.String(), "1.1.0 to 1.1.0") {
		t.Errorf("got:\n%s", b.String())
	}
}

// The ask to reach stackr's private listener shows under where it may connect.
func TestReviewShowsStackrProxyAsk(t *testing.T) {
	v := reviewOf()
	if strings.Contains(html(t, v), "private listener") {
		t.Error("shown without the ask")
	}
	v.StackrProxy, v.Hosts = true, nil
	b := html(t, v)
	if !strings.Contains(b, "stackr's private listener") || strings.Contains(b, "It names no hosts.") {
		t.Errorf("ask not shown:\n%s", b)
	}
}
