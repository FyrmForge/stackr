package web_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"

	"github.com/FyrmForge/hamr/pkg/server"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/api/stream/wire"
	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
	"github.com/FyrmForge/stackr/internal/web"
	"github.com/FyrmForge/stackr/internal/web/handler/canvas"
	"github.com/FyrmForge/stackr/internal/web/webtest"
)

// The handshake over a real listener, outside any bubble: the site's whole
// middleware chain sits between the dial and the socket.
func TestLiveSocketRealListener(t *testing.T) {
	site := webtest.New(t)
	srv := httptest.NewServer(site.Handler())
	defer srv.Close()
	base := "ws" + strings.TrimPrefix(srv.URL, "http")
	host := strings.TrimPrefix(srv.URL, "http://")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	dial := func(t *testing.T, url, origin string, signedIn bool) (*websocket.Conn, *http.Response, error) {
		h := http.Header{}
		if origin != "" {
			h.Set("Origin", origin)
		}
		if signedIn {
			h.Set("Cookie", site.CookieHeader())
		}
		return websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: h})
	}

	t.Run("refused origins", func(t *testing.T) {
		for _, origin := range []string{"", "http://" + host, "https://evil.example"} {
			_, resp, err := dial(t, base+"/-/live/ui?v=1", origin, true)
			if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
				t.Errorf("origin %q: err %v, resp %v, want 403", origin, err, resp)
			}
		}
	})

	t.Run("no session closes 4401", func(t *testing.T) {
		ws, _, err := dial(t, base+"/-/live/ui?v=1", "https://"+host, false)
		if err != nil {
			t.Fatalf("no session: handshake refused: %v", err)
		}
		defer func() { _ = ws.CloseNow() }()
		if _, _, err := ws.Read(ctx); websocket.CloseStatus(err) != 4401 {
			t.Errorf("close = %v, want 4401", err)
		}
	})

	t.Run("version 2 closes 4400", func(t *testing.T) {
		ws, _, err := dial(t, base+"/-/live/ui?v=2", "https://"+host, true)
		if err != nil {
			t.Fatalf("handshake refused: %v", err)
		}
		defer func() { _ = ws.CloseNow() }()
		if _, _, err := ws.Read(ctx); websocket.CloseStatus(err) != 4400 {
			t.Errorf("close = %v, want 4400", err)
		}
	})

	t.Run("one round", func(t *testing.T) {
		ws, _, err := dial(t, base+"/-/live/ui?v=1", "https://"+host, true)
		if err != nil {
			t.Fatalf("handshake refused: %v", err)
		}
		defer func() { _ = ws.CloseNow() }()
		sub := `{"op":"sub","id":1,"url":"/acme/shop/dev/-/events"}`
		if err := ws.Write(ctx, websocket.MessageText, []byte(sub)); err != nil {
			t.Fatal(err)
		}
		_, b, err := ws.Read(ctx)
		if err != nil || !strings.Contains(string(b), `"op":"open"`) {
			t.Fatalf("first frame %s, %v; want open", b, err)
		}
		if err := ws.Write(ctx, websocket.MessageText, []byte(`{"op":"unsub","id":1}`)); err != nil {
			t.Fatal(err)
		}
		_ = ws.Close(websocket.StatusNormalClosure, "")
	})
}

// endSocket closes the browser side and lets the poll loops, which sleep
// between reads, notice: a bubble cannot end with them still asleep.
func endSocket(k *webtest.Socket) {
	k.CloseIn()
	time.Sleep(time.Second)
}

// sseEvents reads an event stream body as name and data pairs.
func sseEvents(body string) []string {
	var out []string
	for _, block := range strings.Split(body, "\n\n") {
		var name string
		var data []string
		for _, line := range strings.Split(block, "\n") {
			switch {
			case strings.HasPrefix(line, "event: "):
				name = line[len("event: "):]
			case strings.HasPrefix(line, "data: "):
				data = append(data, line[len("data: "):])
			}
		}
		if name != "" {
			out = append(out, name+"\n"+strings.Join(data, "\n"))
		}
	}
	return out
}

// socketEvents is sseEvents for what a socket sent: its event frames, and
// the status of any closed one, in order.
func socketEvents(t *testing.T, frames []string) []string {
	t.Helper()
	var out []string
	for _, f := range frames {
		var e wire.EventFrame
		if err := json.Unmarshal([]byte(f), &e); err != nil {
			t.Fatalf("frame %s: %v", f, err)
		}
		if e.Op == "event" {
			out = append(out, e.Event+"\n"+e.Data)
		}
	}
	return out
}

func sub(id int, url string) string {
	b, _ := json.Marshal(wire.In{Op: "sub", ID: uint64(id), URL: url})
	return string(b)
}

// closedStatus is the status of sub id's closed frame, or -1 if none came.
func closedStatus(t *testing.T, frames []string, id uint64) int {
	t.Helper()
	for _, f := range frames {
		var c wire.Closed
		if err := json.Unmarshal([]byte(f), &c); err != nil {
			t.Fatalf("frame %s: %v", f, err)
		}
		if c.Op == "closed" && c.ID == id {
			return c.Status
		}
	}
	return -1
}

func TestLiveSocketCanvasMatchesStream(t *testing.T) {
	stream.PollEvery, canvas.Every = 10*time.Millisecond, 0
	synctest.Test(t, func(t *testing.T) {
		s := webtest.New(t)
		const u = "/acme/shop/dev/-/events"
		want := sseEvents(s.Stream(t, u, nil))
		k := s.Socket(t)
		defer endSocket(k)
		k.Send(sub(1, u))
		synctest.Wait()
		time.Sleep(50 * time.Millisecond)
		got := socketEvents(t, k.Frames())
		if len(want) == 0 || !slices.Equal(got, want) {
			t.Errorf("socket events\n%q\nwant the stream's\n%q", got, want)
		}
	})
}

func TestLiveSocketConnectorsTrigger(t *testing.T) {
	stream.PollEvery = 10 * time.Millisecond
	synctest.Test(t, func(t *testing.T) {
		s := webtest.New(t)
		sess := s.Session(t, s.User(t, "admin@acme.test", true))
		// a mark of some other state: the first read sends at once
		u := "/-/admin/connectors/live?was=" + url.QueryEscape(stream.Mark("old"))
		want := sseEvents(s.StreamAs(t, sess, u, nil))
		k := s.SocketAs(t, sess)
		defer endSocket(k)
		k.Send(sub(1, u))
		synctest.Wait()
		time.Sleep(50 * time.Millisecond)
		got := socketEvents(t, k.Frames())
		if len(want) == 0 || !slices.Equal(got, want) || !strings.HasPrefix(got[0], "connectors\n") {
			t.Errorf("socket events %q, stream %q; want the connectors trigger", got, want)
		}
	})
}

func TestLiveSocketRefusesNonStreams(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := webtest.New(t)
		urls := []string{"/dev/send-test-email", service.ConnectorCallbackPath, "/api/v1/me", "/metrics", "/login", "/logout", "/-/live/ui?v=1"}
		k := s.Socket(t)
		defer endSocket(k)
		for i, u := range urls {
			k.Send(sub(i+1, u))
		}
		synctest.Wait()
		for i, u := range urls {
			if got := closedStatus(t, k.Frames(), uint64(i+1)); got != http.StatusNotFound {
				t.Errorf("%s: closed %d, want 404", u, got)
			}
		}
		if n := s.Mail.Sent(); n != 0 {
			t.Errorf("%d mails sent through a subscription", n)
		}
	})
}

func TestLiveSocketOtherOrgIsRefused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := webtest.New(t)
		globex := s.Env.Org(t, "globex")
		user := s.User(t, "other@globex.test", false)
		s.Member(t, globex, user, "owner")
		k := s.SocketAs(t, s.Session(t, user))
		defer endSocket(k)
		k.Send(sub(1, "/acme/-/events"))
		synctest.Wait()
		frames := k.Frames()
		if got := closedStatus(t, frames, 1); got != http.StatusNotFound {
			t.Errorf("closed %d, want the route's 404 for a non member", got)
		}
		if n := len(socketEvents(t, frames)); n != 0 {
			t.Errorf("%d events for another org", n)
		}
	})
}

func TestLiveSocketDeletedSessionIs401(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := webtest.New(t)
		sess := s.Session(t, s.User(t, "gone@acme.test", false))
		if err := s.Orch.Logout(context.Background(), sess); err != nil {
			t.Fatal(err)
		}
		k := s.SocketAs(t, sess)
		defer endSocket(k)
		k.Send(sub(1, "/acme/-/events"))
		synctest.Wait()
		if got := closedStatus(t, k.Frames(), 1); got != http.StatusUnauthorized {
			t.Errorf("closed %d, want 401", got)
		}
	})
}

// An org whose setup is open answers its non members with the holding page.
func TestLiveSocketOpenSetupHoldsOthers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := webtest.New(t)
		maker := s.User(t, "maker@acme.test", true)
		sess := s.Session(t, maker)
		s.As(t, sess, "POST", "/setup", url.Values{"mode": {"ui"}})
		orgs, err := s.Orch.Orgs(context.Background(), maker)
		if err != nil || len(orgs) != 1 {
			t.Fatalf("orgs = %+v, %v", orgs, err)
		}
		helper := s.User(t, "helper@acme.test", false)
		s.Member(t, orgs[0].ID, helper, "member")
		k := s.SocketAs(t, s.Session(t, helper))
		defer endSocket(k)
		k.Send(sub(1, "/"+orgs[0].Slug+"/-/events"))
		synctest.Wait()
		if got := closedStatus(t, k.Frames(), 1); got != http.StatusOK {
			t.Errorf("closed %d, want 200 (the holding page)", got)
		}
	})
}

// STACKR_LIVE=sse: the route is not there.
func TestLiveSocketOffWithSSE(t *testing.T) {
	env := servicetest.New(t)
	srv, err := server.New(server.WithDevMode(true))
	if err != nil {
		t.Fatal(err)
	}
	web.RegisterRoutes(srv, &web.Deps{Orch: env.Orch, Access: middleware.NewAccess(env.Orch), DevMode: true, LiveSSE: true})
	acme := env.Org(t, "acme")
	owner := env.User(t, "owner@acme.test", false)
	env.Member(t, acme, owner, "owner")
	req := httptest.NewRequest(http.MethodGet, "/-/live/ui?v=1", nil)
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Connection", "Upgrade")
	req.AddCookie(&http.Cookie{Name: env.Orch.Sessions().CookieName(), Value: env.Session(t, owner)})
	rec := httptest.NewRecorder()
	srv.Echo().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("status %d, want 404 with STACKR_LIVE=sse", rec.Code)
	}
}

// The server wizard holds an admin's page requests; the socket itself must
// still open, as the wizard's own paths do.
func TestLiveSocketOpenDuringServerSetup(t *testing.T) {
	env := servicetest.New(t)
	srv, err := server.New(server.WithDevMode(true))
	if err != nil {
		t.Fatal(err)
	}
	web.RegisterRoutes(srv, &web.Deps{Orch: env.Orch, Access: middleware.NewAccess(env.Orch), DevMode: true})
	ts := httptest.NewServer(srv.Echo())
	defer ts.Close()
	admin := env.User(t, "admin@x.test", true)
	h := http.Header{"Origin": {"https://" + strings.TrimPrefix(ts.URL, "http://")}}
	h.Set("Cookie", env.Orch.Sessions().CookieName()+"="+env.Session(t, admin))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ws, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(ts.URL, "http")+"/-/live/ui?v=1", &websocket.DialOptions{HTTPHeader: h})
	if err != nil {
		t.Fatalf("handshake refused during server setup: %v (status %v)", err, resp)
	}
	_ = ws.CloseNow()
}
