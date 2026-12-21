package admin

import (
	"strings"
	"testing"
	"time"

	c "github.com/FyrmForge/stackr/internal/ui/components"
)

// Overview draws a group like the banner does (one shared row), with the
// section as the answer's target; no flags, no buttons.
func TestOverviewProblemGroup(t *testing.T) {
	got := render(t, Overview(OverviewView{Problems: []c.Problem{
		{Key: "group.backup|d|tls", Message: "2 backups failing: bad certificate.", CanRetry: true, CanDismiss: true,
			Members: []c.Problem{{Key: "backup.schedule|a", Name: "a", CanRetry: true, CanDismiss: true}, {Key: "backup.schedule|b", Name: "b"}}},
		{Key: "node.h1", Message: "h1 is offline.", Area: "Nodes", Href: Base + "/nodes", LinkText: "Open nodes", Swap: true},
	}}))
	for _, want := range []string{`<details`, `data-keep-open`, `hx-post="/-/admin/problems/retry"`,
		`hx-post="/-/admin/problems/dismiss"`, `hx-target="#admin-view"`, `hx-swap="morph:outerHTML"`, `aria-label="Retry all: `, `aria-label="Retry: a"`, `aria-label="Dismiss: a"`,
		`hx-get="` + Base + `/nodes"`} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, `aria-label="Retry: b"`) || strings.Count(got, "hx-post=") != 4 {
		t.Errorf("flags not followed:\n%s", got)
	}
}

// A raw error (long, no cause) is two lines with its whole text in the title;
// Since stays outside the clamp.
func TestOverviewRawErrorIsClamped(t *testing.T) {
	msg := "Backup of volume m4 failing: " + strings.Repeat("upload: operation error S3: PutObject, exceeded maximum number of attempts ", 3)
	got := render(t, Overview(OverviewView{Problems: []c.Problem{{Key: "backup.schedule.x", Message: msg, Since: time.Now(), CanDismiss: true}}}))
	_, clamp, ok := strings.Cut(got, `class="line-clamp-2 break-words text-rw-text" title="`)
	if !ok || !strings.Contains(clamp, "operation error S3") {
		t.Fatalf("no clamped message with a title:\n%s", got)
	}
	inner, _, _ := strings.Cut(clamp, "</span>")
	if strings.Contains(inner, "Since") {
		t.Errorf("Since is inside the clamp:\n%s", inner)
	}
	if !strings.Contains(clamp, "Since") {
		t.Errorf("no Since after the clamp:\n%s", clamp)
	}
}
