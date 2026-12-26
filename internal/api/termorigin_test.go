package api_test

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service"
)

// A browser carries its cookie from any site, so a socket without a key needs
// the panel's own Origin. stkr carries a key and sends none.
func TestSocketOriginByCredential(t *testing.T) {
	w := newWorld(t)
	w.env.Docker.Containers = []service.Container{{
		ID: "c-1", State: "running",
		Labels: map[string]string{"stackr.tile": w.tile.ID, "stackr.role": "replica"},
	}}
	user := w.env.User(t, "browser@x", false)
	w.env.Member(t, w.acme, user, "owner")
	cookie := &http.Cookie{Name: w.env.Orch.Sessions().CookieName(), Value: w.env.Session(t, user)}

	const tile = "/api/v1/orgs/acme/stacks/shop/envs/dev/tiles/api"
	for _, path := range []string{tile + "/terminal", tile + "/forward?port=x", tile + "/slice-forward?port=x"} {
		for _, tc := range []struct {
			name, origin string
			auth         string // the Authorization header; "" sends the cookie alone
			refused      bool
		}{
			{"cookie, no origin", "", "", true},
			{"cookie, other host", "http://evil.example", "", true},
			{"cookie, wrong scheme", "https://example.com", "", true},
			{"cookie, own origin", "http://example.com", "", false},
			{"cookie and a basic header", "", "Basic dXNlcjpwYXNz", true},
			{"cookie and a lower case bearer", "", "bearer " + w.owner, true},
			{"key, no origin", "", "Bearer " + w.owner, false},
		} {
			r := httptest.NewRequest(http.MethodGet, "http://example.com"+path, nil)
			r.Header.Set("Upgrade", "websocket")
			r.Header.Set("Connection", "Upgrade")
			r.Header.Set("Sec-WebSocket-Version", "13")
			r.Header.Set("Sec-WebSocket-Key", base64.StdEncoding.EncodeToString([]byte("the sample nonce")))
			if tc.origin != "" {
				r.Header.Set("Origin", tc.origin)
			}
			if tc.auth != "" {
				r.Header.Set("Authorization", tc.auth)
			}
			if !strings.HasPrefix(tc.auth, "Bearer ") {
				r.AddCookie(cookie)
			}
			rec := httptest.NewRecorder()
			w.h.ServeHTTP(rec, r)
			// past the origin rule the request fails later, on the port or the upgrade
			if got := rec.Code == http.StatusForbidden; got != tc.refused {
				t.Errorf("%s %s: %d %s", path, tc.name, rec.Code, rec.Body)
			}
		}
	}
}
