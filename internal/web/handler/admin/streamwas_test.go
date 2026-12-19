package admin_test

import (
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/FyrmForge/stackr/internal/api/stream"
)

// streamURL is the first sse-connect on body that starts with prefix.
func streamURL(t *testing.T, body, prefix string) string {
	t.Helper()
	m := regexp.MustCompile(`sse-connect="(` + regexp.QuoteMeta(prefix) + `[^"]*)"`).FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("no stream %s in:\n%s", prefix, body)
	}
	return m[1]
}

// A stream the page opens with the mark of what it drew sends at once when the state moved after the
// draw (the first read is no silent base), and stays quiet when it did not.
func TestStreamsSendWhatChangedAfterTheDraw(t *testing.T) {
	old := stream.PollEvery
	stream.PollEvery = 10 * time.Millisecond
	t.Cleanup(func() { stream.PollEvery = old })
	synctest.Test(t, func(t *testing.T) {
		s, do, base := tsModal(t)
		root := s.Session(t, s.User(t, "second@x.test", true))
		const host = "panel.example.org"
		if code, body := do(http.MethodPost, "/-/admin/settings/domains", url.Values{"panel_domain": {host}}); code != http.StatusOK {
			t.Fatalf("save panel hostname: %d %s", code, body)
		}
		for _, c := range []struct {
			name, page, live, event string
			change                  func()
		}{
			{"connectors list", "/-/admin/connectors", "/-/admin/connectors/live", "connectors", func() {
				do("POST", base+"/rename", url.Values{"name": {"Renamed"}})
			}},
			{"domains tab", "/-/admin/domains", "/-/admin/domains/live", "tsheld", func() {
				reportPanelPreflight(t, s, host)
			}},
			{"tailscale dialog", base + "/settings", base + "/tailscale/live", "tsmodal", func() {
				do("POST", base+"/rename", url.Values{"name": {"Again"}})
			}},
		} {
			_, page := do("GET", c.page, nil)
			drawn := streamURL(t, page, c.live+"?was=")
			if body := s.StreamAs(t, root, drawn, nil); strings.Contains(body, "event: "+c.event) {
				t.Errorf("%s: sent with nothing changed:\n%s", c.name, body)
			}
			c.change()
			if body := s.StreamAs(t, root, drawn, nil); !strings.Contains(body, "event: "+c.event+"\n") {
				t.Errorf("%s: a change between draw and connect was lost:\n%s", c.name, body)
			}
			_, page = do("GET", c.page, nil)
			if body := s.StreamAs(t, root, streamURL(t, page, c.live+"?was="), nil); strings.Contains(body, "event: "+c.event) {
				t.Errorf("%s: sent for a page drawn after the change:\n%s", c.name, body)
			}
		}
	})
}
