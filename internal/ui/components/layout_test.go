package components

import (
	"context"
	"strings"
	"testing"

	"github.com/a-h/templ"
)

// Signed-in pages load the live socket after sse.min.js and before main.js,
// and carry its stream paths on <body>; the out of date bar sits outside #main,
// hidden, with its line and Reload.
func TestLayoutLiveSocketAndStaleBar(t *testing.T) {
	render := func(s Shell) string {
		var b strings.Builder
		if err := Layout(s, templ.NopComponent).Render(context.Background(), &b); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}

	got := render(Shell{User: "me@x", LiveWS: "/-/events /connectors/live"})
	// the URLs carry a content hash, so match the name's prefix
	sse := strings.Index(got, "js/vendor/sse.min.")
	live := strings.Index(got, "js/elements/live-socket.")
	mainJS := strings.Index(got, "js/main.")
	if sse < 0 || live < sse || mainJS < live {
		t.Errorf("script order: sse.min.js %d, live-socket.js %d, main.js %d", sse, live, mainJS)
	}
	if !strings.Contains(got, `data-live-ws="/-/events /connectors/live"`) {
		t.Error("body lacks the live socket paths")
	}
	if off := render(Shell{User: "me@x"}); !strings.Contains(off, `data-live-ws=""`) {
		t.Error("switch off: body must carry an empty data-live-ws")
	}

	bar := strings.Index(got, `id="stale-page"`)
	if bar < 0 {
		t.Fatal("no stale-page bar on a signed-in page")
	}
	tag := got[bar : bar+strings.Index(got[bar:], ">")]
	if !strings.Contains(tag, " hidden") {
		t.Errorf("stale-page starts visible: %s", tag)
	}
	// the hidden element carries no display class: a flex class would override the hidden attribute
	if strings.Contains(tag, "class=") {
		t.Error("stale-page carries a class that can override hidden")
	}
	if strings.Index(got, `role="status"`) > bar {
		t.Error("the bar's live region must wrap the bar, so its text is announced when shown")
	}
	if end := strings.Index(got, "</main>"); bar < end {
		t.Error("the bar sits inside #main, so a navigation would drop it")
	}
	if !strings.Contains(got[bar:], "This page is out of date.") || !strings.Contains(got[bar:], "data-reload") || !strings.Contains(got[bar:], ">Reload</button>") {
		t.Error("the bar lacks its line or its Reload button")
	}
	if signedOut := render(Shell{}); strings.Contains(signedOut, "stale-page") {
		t.Error("a signed-out page drew the bar")
	}
}
