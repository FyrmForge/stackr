package tile_test

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/web/handler/tile"
	"github.com/FyrmForge/stackr/internal/web/webtest"
)

const fwdURL = "http://192.168.1.103:9091/verify"

// held is the tile's closed addresses as the drawer asks for them.
func held(t *testing.T, s *webtest.Site) []service.HeldAddress {
	t.Helper()
	ts, err := s.Orch.Tiles(context.Background(), s.Tile.Env)
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range ts {
		if tl.ID == s.Tile.ID {
			hs, err := s.Orch.HeldAddresses(context.Background(), tl)
			if err != nil {
				t.Fatal(err)
			}
			return hs
		}
	}
	t.Fatal("tile not found")
	return nil
}

// hold attaches an open address and a forward auth one the proxy cannot serve
// before a server admin approves it; only the second is held.
func hold(t *testing.T, s *webtest.Site) service.Domain {
	t.Helper()
	ctx := context.Background()
	if _, err := s.Orch.AttachDomain(ctx, s.Tile.ID, service.DomainSpec{Host: "open.acme.dev"}); err != nil {
		t.Fatal(err)
	}
	d, err := s.Orch.AttachDomain(ctx, s.Tile.ID, service.DomainSpec{Host: "mon.acme.dev", Extras: service.DomainExtras{ForwardAuth: &service.ForwardAuth{URL: fwdURL}}})
	if err != nil {
		t.Fatal(err)
	}
	if hs := held(t, s); len(hs) != 1 || hs[0].Addr != "mon.acme.dev" || !hs[0].NeedsApproval {
		t.Fatalf("held = %+v, want mon.acme.dev waiting for an approval", hs)
	}
	return d
}

// The closed address shows in the header on every tab, and the Status tab
// marks it closed with the proxy's sentence under it, never as a link.
func TestHeldShowsInHeaderAndStatus(t *testing.T) {
	s := webtest.New(t)
	for _, tab := range []string{"status", "settings"} {
		if body := s.Do(t, "GET", drawer+"?tab="+tab, nil).Body.String(); strings.Contains(body, "address closed") {
			t.Errorf("%s: a chip with nothing held", tab)
		}
	}
	hold(t, s)
	for _, tab := range []string{"status", "settings", "jobs"} {
		if body := s.Do(t, "GET", drawer+"?tab="+tab, nil).Body.String(); !strings.Contains(body, ">1 address closed<") {
			t.Errorf("%s: no header chip\n%s", tab, body)
		}
	}
	body := s.Do(t, "GET", drawer+"?tab=status", nil).Body.String()
	for _, want := range []string{">closed<", "needs a server admin&#39;s approval", `href="https://open.acme.dev"`} {
		if !strings.Contains(body, want) {
			t.Errorf("status lacks %q\n%s", want, body)
		}
	}
	if strings.Contains(body, `href="https://mon.acme.dev"`) {
		t.Error("the closed address is still a link")
	}
}

// asks parks a deploy of the tile on its forward auth approval (nobody
// approves it) and returns once the request is on the list.
func asks(t *testing.T, s *webtest.Site) {
	t.Helper()
	ctx := context.Background()
	if _, err := s.Orch.Deploy(ctx, s.Tile.ID); err != nil {
		t.Fatal(err)
	}
	for range 500 {
		if g, err := s.Orch.HostGrant(ctx, s.Tile.Stack); err == nil && len(g.Pending) > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the deploy never asked for the approval")
}

// What the viewer can do about it: an admin deploys to approve, or reviews
// the request once it waits; a member is told who has to act.
func TestHeldWayToApprove(t *testing.T) {
	s := webtest.New(t)
	hold(t, s)
	admin := s.Session(t, s.User(t, "root@acme.test", true))
	mem := s.User(t, "mem2@acme.test", false)
	s.Member(t, s.Org, mem, "member")
	member := s.Session(t, mem)
	for _, tab := range []string{"status", "settings"} {
		url := drawer + "?tab=" + tab
		a := s.As(t, admin, "GET", url, nil).Body.String()
		for _, want := range []string{`hx-post="` + drawer + `/deploy"`, "Deploy to approve", "needs a server admin&#39;s approval"} {
			if !strings.Contains(a, want) {
				t.Errorf("admin %s lacks %q", tab, want)
			}
		}
		if strings.Contains(a, "Review") {
			t.Errorf("admin %s: Review with nothing waiting", tab)
		}
		m := s.As(t, member, "GET", url, nil).Body.String()
		if !strings.Contains(m, "needs a server admin&#39;s approval") || strings.Contains(m, "Deploy to approve") || strings.Contains(m, "host-access") {
			t.Errorf("member %s before a deploy:\n%s", tab, m)
		}
	}
	asks(t, s)
	for _, tab := range []string{"status", "settings"} {
		url := drawer + "?tab=" + tab
		a := s.As(t, admin, "GET", url, nil).Body.String()
		for _, want := range []string{`href="/-/admin/host-access"`, ">Review<", "Forward auth to 192.168.1.103:9091 (192.168.1.103) needs your approval."} {
			if !strings.Contains(a, want) {
				t.Errorf("admin %s waiting lacks %q", tab, want)
			}
		}
		if strings.Contains(a, "Deploy to approve") || strings.Contains(a, `hx-get="/-/admin/host-access"`) {
			t.Errorf("admin %s waiting: wrong way", tab)
		}
		m := s.As(t, member, "GET", url, nil).Body.String()
		if !strings.Contains(m, "needs a server admin&#39;s approval. It was asked for.") || strings.Contains(m, "host-access") || strings.Contains(m, "Deploy to approve") {
			t.Errorf("member %s waiting:\n%s", tab, m)
		}
	}
}

// The drawer's stream sends the chip and the closed address when a hold
// begins, and again, emptied, when it goes; at connect it sends them as they
// are, so a change between draw and connect is not lost.
func TestHeldLive(t *testing.T) {
	stream.PollEvery, tile.LiveEvery = 10*time.Millisecond, 0
	synctest.Test(t, func(t *testing.T) {
		s := webtest.New(t)
		var d service.Domain
		body := s.Stream(t, drawer+"/live?tab=status", func() { d = hold(t, s) })
		if n := strings.Count(body, "event: held\n"); n != 2 {
			t.Errorf("held sent %d times, want 2 (connect, then the hold):\n%s", n, body)
		}
		if !strings.Contains(body, "1 address closed") || !strings.Contains(body, ">closed<") {
			t.Errorf("the hold never reached the chip or the URLs:\n%s", body)
		}
		body = s.Stream(t, drawer+"/live?tab=status", func() {
			if err := s.Orch.DetachDomain(context.Background(), d.ID); err != nil {
				t.Error(err)
			}
		})
		if n := strings.Count(body, "event: held\n"); n != 2 || strings.Count(body, "event: urls\n") != 2 {
			t.Errorf("the removal was not sent (held %d):\n%s", n, body)
		}
		if hs := held(t, s); len(hs) != 0 {
			t.Errorf("still held: %+v", hs)
		}
	})
}

// A request waits for its own auth host only: a second held address behind
// another auth host that nobody asked for still offers Deploy to approve.
func TestHeldWaitsPerAddress(t *testing.T) {
	s := webtest.New(t)
	hold(t, s)
	asks(t, s)
	if _, err := s.Orch.AttachDomain(context.Background(), s.Tile.ID, service.DomainSpec{Host: "wiki.acme.dev", Extras: service.DomainExtras{ForwardAuth: &service.ForwardAuth{URL: "http://192.168.1.104:9091/verify"}}}); err != nil {
		t.Fatal(err)
	}
	admin := s.Session(t, s.User(t, "root@acme.test", true))
	mem := s.User(t, "mem@acme.test", false)
	s.Member(t, s.Org, mem, "member")
	member := s.Session(t, mem)
	for _, tab := range []string{"status", "settings"} {
		a := s.As(t, admin, "GET", drawer+"?tab="+tab, nil).Body.String()
		if strings.Count(a, ">Review<") != 1 || strings.Count(a, "Deploy to approve") != 1 ||
			!strings.Contains(a, "192.168.1.103:9091 (192.168.1.103) needs your approval.") ||
			!strings.Contains(a, "192.168.1.104:9091 (192.168.1.104) needs a server admin&#39;s approval. A deploy asks for it.") {
			t.Errorf("admin %s: one Review, one Deploy expected:\n%s", tab, a)
		}
		m := s.As(t, member, "GET", drawer+"?tab="+tab, nil).Body.String()
		if !strings.Contains(m, "(192.168.1.103) needs a server admin&#39;s approval. It was asked for.") ||
			!strings.Contains(m, "(192.168.1.104) needs a server admin&#39;s approval. A deploy asks for it.") {
			t.Errorf("member %s:\n%s", tab, m)
		}
	}
	// Settings: amber closed, no failed chip, and the heading is not a link
	body := s.As(t, admin, "GET", drawer+"?tab=settings", nil).Body.String()
	if strings.Contains(body, ">failed<") || strings.Contains(body, `href="https://mon.acme.dev"`) || strings.Count(body, ">closed<") != 2 {
		t.Errorf("settings rows are not closed-style:\n%s", body)
	}
}

// A host in a move between public and private says which step it is on and
// what it waits for, in the Settings address row and in the Status list, live
// from the stored cutover.
func TestMoveShowsInSettingsAndStatus(t *testing.T) {
	s := webtest.New(t)
	if _, err := s.Orch.AttachDomain(context.Background(), s.Tile.ID, service.DomainSpec{Host: "open.acme.dev"}); err != nil {
		t.Fatal(err)
	}
	for _, tab := range []string{"status", "settings"} {
		if body := s.Do(t, "GET", drawer+"?tab="+tab, nil).Body.String(); strings.Contains(body, "Going private") {
			t.Errorf("%s: a move with none stored", tab)
		}
	}
	s.Cutover(t, "open.acme.dev", "to_private", "records", "Waiting for the public DNS records to be removed.")
	for _, tab := range []string{"status", "settings"} {
		body := s.Do(t, "GET", drawer+"?tab="+tab, nil).Body.String()
		if !strings.Contains(body, "Going private, 2 of 4: waiting for the public DNS records to be removed.") {
			t.Errorf("%s lacks the move:\n%s", tab, body)
		}
	}
}
