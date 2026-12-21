package canvas_test

import (
	"context"
	"html"
	"regexp"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/web/handler/canvas"
	"github.com/FyrmForge/stackr/internal/web/webtest"
)

// An online tile's card says when an address is closed, over the canvas
// stream: the footer comes again when the hold begins and when it goes, and
// none of it redraws the canvas.
func TestCardHeldLive(t *testing.T) {
	stream.PollEvery, canvas.Every = 10*time.Millisecond, 0
	synctest.Test(t, func(t *testing.T) {
		s := webtest.New(t)
		s.Replica(s.Tile.ID, "10.0.0.5")
		ctx := context.Background()
		page := ""
		if page = get(t, s, "/acme/shop/dev"); !strings.Contains(page, ">Online<") {
			t.Fatalf("the tile is not online:\n%.300s", page)
		}
		events := html.UnescapeString(regexp.MustCompile(`sse-connect="([^"]+)"`).FindStringSubmatch(page)[1])
		var id string
		body := s.Stream(t, events, func() {
			d, err := s.Orch.AttachDomain(ctx, s.Tile.ID, service.DomainSpec{Host: "mon.acme.dev", Extras: service.DomainExtras{ForwardAuth: &service.ForwardAuth{URL: "http://192.168.1.103:9091/verify"}}})
			if err != nil {
				t.Error(err)
			}
			id = d.ID
		})
		// the first domain also moves the canvas's edges, so the card may come in a
		// graph event instead of a footer; either way it says so
		if !strings.Contains(body, ">Online, 1 address closed<") {
			t.Fatalf("the hold never reached the card:\n%.2000s", body)
		}
		body = s.Stream(t, events, func() {
			if err := s.Orch.DetachDomain(ctx, id); err != nil {
				t.Error(err)
			}
		})
		held := strings.LastIndex(body, ">Online, 1 address closed<")
		back := regexp.MustCompile(`footer:` + s.Tile.ID + `"[^\n]*?text-rw-success[^\n]*?>Online<`)
		if held < 0 || !back.MatchString(body[held:]) {
			t.Errorf("the card did not go back to Online when the hold went:\n%.2000s", body)
		}
	})
}
