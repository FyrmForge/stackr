package web_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/FyrmForge/hamr/pkg/server"
	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service/servicetest"
	"github.com/FyrmForge/stackr/internal/web"
	"github.com/FyrmForge/stackr/internal/web/webtest"
)

// The panel's checkboxes draw their tick from a data: SVG background in
// output.css, so the policy has to allow data: images or the tick is blocked.
func TestCSPAllowsDataImages(t *testing.T) {
	env := servicetest.New(t)
	srv, err := server.New(server.WithDevMode(true))
	if err != nil {
		t.Fatal(err)
	}
	web.RegisterRoutes(srv, &web.Deps{Orch: env.Orch, Access: middleware.NewAccess(env.Orch), DevMode: true})
	rec := httptest.NewRecorder()
	srv.Echo().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/login", nil))
	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "img-src 'self' data: https://avatars.githubusercontent.com;") {
		t.Errorf("CSP = %q, want img-src 'self' data: https://avatars.githubusercontent.com", csp)
	}
}

// Outside dev no script runs inline; the policy pins base and form targets,
// and an https panel sends HSTS.
func TestCSPNoInlineScripts(t *testing.T) {
	env := servicetest.New(t)
	srv, err := server.New()
	if err != nil {
		t.Fatal(err)
	}
	web.RegisterRoutes(srv, &web.Deps{Orch: env.Orch, Access: middleware.NewAccess(env.Orch), BaseURL: "https://panel.example.com"})
	rec := httptest.NewRecorder()
	srv.Echo().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/login", nil))
	csp := rec.Header().Get("Content-Security-Policy")
	if strings.Contains(csp, "script-src 'self' 'unsafe-inline'") || !strings.Contains(csp, "base-uri 'self'") || !strings.Contains(csp, "form-action 'self'") {
		t.Errorf("CSP = %q", csp)
	}
	// The GitHub connector's setup posts a browser form to github.com.
	if !strings.Contains(csp, "form-action 'self' https://github.com;") {
		t.Errorf("CSP blocks the GitHub connector's form post: %q", csp)
	}
	if rec.Header().Get("Strict-Transport-Security") == "" {
		t.Error("no HSTS on an https panel")
	}
}

func TestCSPGitHubWeb(t *testing.T) {
	env := servicetest.New(t)
	srv, err := server.New()
	if err != nil {
		t.Fatal(err)
	}
	web.RegisterRoutes(srv, &web.Deps{Orch: env.Orch, Access: middleware.NewAccess(env.Orch), BaseURL: "https://panel.example.com", GitHubWeb: "https://github.stackr.test:8443"})
	rec := httptest.NewRecorder()
	srv.Echo().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/login", nil))
	if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "form-action 'self' https://github.stackr.test:8443;") {
		t.Errorf("CSP = %q", csp)
	}
}

func TestCSPGitHubAvatars(t *testing.T) {
	env := servicetest.New(t)
	srv, err := server.New()
	if err != nil {
		t.Fatal(err)
	}
	web.RegisterRoutes(srv, &web.Deps{Orch: env.Orch, Access: middleware.NewAccess(env.Orch), BaseURL: "https://panel.example.com", GitHubAvatars: "https://avatars.stackr.test:8443"})
	rec := httptest.NewRecorder()
	srv.Echo().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/login", nil))
	if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "img-src 'self' data: https://avatars.stackr.test:8443;") {
		t.Errorf("CSP = %q", csp)
	}
}

// Cookies are Secure for an https BASE_URL whoever terminates TLS, and only
// for that. The session cookie takes the same helper; CSRF is checked on the wire.
func TestCookiesSecureFollowBaseURL(t *testing.T) {
	for _, c := range []struct {
		base   string
		secure bool
	}{{"https://panel.example.com", true}, {"http://localhost:8080", false}, {"", true}, {"::not a url", true}} {
		if got := web.CookieSecure(c.base); got != c.secure {
			t.Errorf("CookieSecure(%q) = %v, want %v", c.base, got, c.secure)
		}
		env := servicetest.New(t)
		srv, err := server.New()
		if err != nil {
			t.Fatal(err)
		}
		web.RegisterRoutes(srv, &web.Deps{Orch: env.Orch, Access: middleware.NewAccess(env.Orch), BaseURL: c.base})
		rec := httptest.NewRecorder()
		srv.Echo().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/login", nil))
		seen := false
		for _, ck := range rec.Result().Cookies() {
			seen = true
			if ck.Secure != c.secure {
				t.Errorf("base %q: cookie %s Secure = %v, want %v", c.base, ck.Name, ck.Secure, c.secure)
			}
		}
		if !seen {
			t.Errorf("base %q: no cookie set on /login", c.base)
		}
	}
}

// The web is session only: a viewer's API key on a web POST is a 401, so the
// key mint and the CLI login approval cannot be reached with one.
func TestWebRefusesKeys(t *testing.T) {
	s := webtest.New(t)
	u := s.User(t, "viewer@acme.test", false)
	s.Member(t, s.Org, u, "viewer")
	key := s.APIKey(t, u, s.Org)
	for _, path := range []string{"/acme/-/drawer/keys", "/cli/authorize"} {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("name=x&port=1&state=s"))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("X-CSRF-Token", "tok")
		req.AddCookie(&http.Cookie{Name: "__Host-csrf", Value: "tok"})
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("POST %s with a key = %d, want 401", path, rec.Code)
		}
	}
}

// A real browser sends Sec-Fetch-Site, and echo decides on it before the
// token: a cross-site POST is refused even with a valid session, cookie and
// token; same-origin goes through.
func TestCSRFSecFetchSite(t *testing.T) {
	s := webtest.New(t)
	u := s.User(t, "fetch@acme.test", false)
	s.Member(t, s.Org, u, "owner")
	sess := s.Session(t, u)
	for site, want := range map[string]bool{"cross-site": false, "same-origin": true} {
		req := httptest.NewRequest(http.MethodPost, "/acme/-/drawer/keys", strings.NewReader("name=laptop"))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Sec-Fetch-Site", site)
		req.Header.Set("X-CSRF-Token", "tok")
		req.AddCookie(&http.Cookie{Name: "__Host-csrf", Value: "tok"})
		req.AddCookie(&http.Cookie{Name: s.Orch.Sessions().CookieName(), Value: sess})
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if got := rec.Code != http.StatusForbidden; got != want {
			t.Errorf("POST with Sec-Fetch-Site %s = %d, passes = %v, want %v", site, rec.Code, got, want)
		}
	}
}

// Only a bare https origin (http in dev mode) is let into the CSP.
func TestAvatarOriginValidated(t *testing.T) {
	for set, want := range map[string]string{
		"https://avatars.stackr.test:8443/": "https://avatars.stackr.test:8443",
		"http://a.test":                     "https://avatars.githubusercontent.com",
		"https://a.test/x":                  "https://avatars.githubusercontent.com",
		"https://a.test; script-src *":      "https://avatars.githubusercontent.com",
		"javascript:alert(1)":               "https://avatars.githubusercontent.com",
		"":                                  "https://avatars.githubusercontent.com",
	} {
		if got := web.AvatarOrigin(set, false); got != want {
			t.Errorf("AvatarOrigin(%q) = %q, want %q", set, got, want)
		}
	}
	if got := web.AvatarOrigin("http://a.test:9", true); got != "http://a.test:9" {
		t.Errorf("dev http = %q", got)
	}
}

// During an upgrade's trial a password reset would be undone by a rollback,
// so the hold covers the reset routes while sign in stays open.
func TestUpgradeHoldCoversReset(t *testing.T) {
	e := echo.New()
	hold := middleware.UpgradeHold(func() bool { return true }, web.UpgradeHoldExempt...)(func(*echo.Context) error { return nil })
	for path, refused := range map[string]bool{
		"/login":                   false,
		"/login/validate/email":    false,
		"/logout":                  false,
		"/login/forgot":            true,
		"/login/forgot/validate/x": true,
		"/login/reset/abc":         true,
	} {
		c := e.NewContext(httptest.NewRequest(http.MethodPost, path, nil), httptest.NewRecorder())
		var he *echo.HTTPError
		if got := errors.As(hold(c), &he) && he.Code == http.StatusServiceUnavailable; got != refused {
			t.Errorf("POST %s held = %v, want %v", path, got, refused)
		}
	}
}
