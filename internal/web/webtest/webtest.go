// Package webtest is the site under test: a server with every web route,
// an org "acme" with shop/dev/api seeded, and its owner's browser session.
package webtest

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/FyrmForge/hamr/pkg/email"
	"github.com/FyrmForge/hamr/pkg/server"
	"github.com/coder/websocket"
	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/api/stream/wire"
	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
	"github.com/FyrmForge/stackr/internal/web"
)

type Site struct {
	*servicetest.Env
	Org     string
	Tile    servicetest.Tile
	Mail    *Mail // the outbound mail the site sent, none of it goes anywhere
	e       *echo.Echo
	h       http.Handler
	session string
}

func New(t *testing.T) *Site {
	t.Helper()
	return NewWith(t, nil)
}

// NewWith is New over service options (servicetest.Git's, say) and config
// edits.
func NewWith(t *testing.T, opts []service.Option, edit ...func(*service.Config)) *Site {
	t.Helper()
	env := servicetest.NewWith(t, opts, edit...)
	// the site past the server wizard, as on any install with an org
	if err := env.Orch.FinishServerSetup(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	srv, err := server.New(server.WithDevMode(true))
	if err != nil {
		t.Fatal(err)
	}
	mail := &Mail{}
	web.RegisterRoutes(srv, &web.Deps{Orch: env.Orch, Access: middleware.NewAccess(env.Orch), DevMode: true, EmailSender: mail})
	org := env.Org(t, "acme")
	owner := env.User(t, "owner@acme.test", false)
	env.Member(t, org, owner, "owner")
	return &Site{
		Env:     env,
		Org:     org,
		Tile:    env.Tile(t, org),
		Mail:    mail,
		e:       srv.Echo(),
		h:       srv.Echo(),
		session: env.Session(t, owner),
	}
}

// Do sends a request as the owner, CSRF token included; form, if any, is
// the urlencoded body.
func (s *Site) Do(t *testing.T, method, path string, form url.Values) *httptest.ResponseRecorder {
	return s.DoCtx(context.Background(), t, method, path, form)
}

// DoCtx is Do under ctx, for streams: cancel it to end the response.
func (s *Site) DoCtx(
	ctx context.Context,
	t *testing.T,
	method, path string,
	form url.Values,
) *httptest.ResponseRecorder {
	t.Helper()
	return s.send(ctx, s.session, method, path, form)
}

// streamWindow is the fake time a stream runs after the action: about five polls at the tests' 10 ms beat.
const streamWindow = 50 * time.Millisecond

// Stream reads the event stream at path as the owner and returns what it
// sent. act, if not nil, runs once the stream has sent its first events and
// sleeps, so it starts while the stream is asleep; the stream then runs streamWindow more
// before it is cancelled; it is an error if it ended sooner. Call it inside a synctest bubble.
func (s *Site) Stream(t *testing.T, path string, act func()) string {
	t.Helper()
	return s.StreamAs(t, s.session, path, act)
}

// StreamAs is Stream under another session ("" = a visitor).
func (s *Site) StreamAs(t *testing.T, session, path string, act func()) string {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var rec *httptest.ResponseRecorder
	done := make(chan struct{})
	go func() {
		defer close(done)
		rec = s.send(ctx, session, "GET", path, nil)
	}()
	synctest.Wait()
	if act != nil {
		act()
	}
	time.Sleep(streamWindow)
	select {
	case <-done:
		t.Errorf("stream %s ended by itself, it should run until cancelled", path)
	default:
	}
	cancel()
	<-done
	return rec.Body.String()
}

// As is Do with another session; "" = a visitor.
func (s *Site) As(t *testing.T, session, method, path string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	return s.send(context.Background(), session, method, path, form)
}

// Handler is the site, for a request the helpers do not shape.
func (s *Site) Handler() http.Handler { return s.h }

// Listen serves the site on a real port. The end of the test waits for every
// handler: the server does not wait for sockets, and a stream left running
// reads the pace variables the next test sets.
func (s *Site) Listen(t *testing.T) *httptest.Server {
	var wg sync.WaitGroup
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wg.Add(1)
		defer wg.Done()
		s.h.ServeHTTP(w, r)
	}))
	t.Cleanup(func() {
		srv.Close()
		wg.Wait()
	})
	return srv
}

func (s *Site) send(ctx context.Context, session, method, path string, form url.Values) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(form.Encode())).WithContext(ctx)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	req.Header.Set("HX-Request", "true")
	req.Header.Set("X-CSRF-Token", "tok")
	req.AddCookie(&http.Cookie{Name: "__Host-csrf", Value: "tok"})
	if session != "" {
		req.AddCookie(&http.Cookie{Name: s.Orch.Sessions().CookieName(), Value: session})
	}
	rec := httptest.NewRecorder()
	s.h.ServeHTTP(rec, req)
	return rec
}

// DoNoCSRF is Do without the CSRF token.
func (s *Site) DoNoCSRF(t *testing.T, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	req.AddCookie(&http.Cookie{Name: s.Orch.Sessions().CookieName(), Value: s.session})
	rec := httptest.NewRecorder()
	s.h.ServeHTTP(rec, req)
	return rec
}

// CookieHeader is the owner's Cookie header, for a request the helpers do not shape.
func (s *Site) CookieHeader() string {
	return s.Orch.Sessions().CookieName() + "=" + s.session
}

// Socket is the live socket over an in memory frame pair: Send queues what
// the browser sends, Frames is what the server sent so far.
type Socket struct {
	in  chan string
	mu  sync.Mutex
	out []string
}

// Socket is SocketAs as the owner.
func (s *Site) Socket(t *testing.T) *Socket {
	t.Helper()
	return s.SocketAs(t, s.session)
}

// SocketAs runs the live socket's subscriptions as session ("" = a visitor)
// without a listener. Call it inside a synctest bubble, and CloseIn at the end.
func (s *Site) SocketAs(t *testing.T, session string) *Socket {
	t.Helper()
	k := &Socket{in: make(chan string, 16)}
	hs := httptest.NewRequest(http.MethodGet, "/-/live/ui?v=1", nil)
	if session != "" {
		hs.AddCookie(&http.Cookie{Name: s.Orch.Sessions().CookieName(), Value: session})
	}
	go stream.ServeMux(k, s.e, hs, func(wire.Kind) bool { return true })
	return k
}

// Send queues one frame from the browser.
func (k *Socket) Send(frame string) { k.in <- frame }

// CloseIn is the browser going away: the socket closes normally.
func (k *Socket) CloseIn() { close(k.in) }

// Frames is every frame the server has sent, in order.
func (k *Socket) Frames() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return slices.Clone(k.out)
}

func (k *Socket) Read(ctx context.Context) ([]byte, error) {
	select {
	case b, ok := <-k.in:
		if !ok {
			return nil, io.EOF
		}
		return []byte(b), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (k *Socket) Write(_ context.Context, b []byte) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.out = append(k.out, string(b))
	return nil
}

func (k *Socket) Close(websocket.StatusCode, string) error { return nil }

// Mail is the site's outbound mail: it keeps what was sent.
type Mail struct {
	mu   sync.Mutex
	sent int
}

func (m *Mail) Send(context.Context, email.Message) (*email.Result, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sent++
	return &email.Result{}, nil
}

// Sent is how many messages were sent.
func (m *Mail) Sent() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sent
}

// RestorePace puts back each pace variable the test changes, when it ends.
func RestorePace(t *testing.T, ps ...*time.Duration) {
	t.Helper()
	for _, p := range ps {
		old := *p
		t.Cleanup(func() { *p = old })
	}
}
