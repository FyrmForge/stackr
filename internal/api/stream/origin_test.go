package stream

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/labstack/echo/v5"
)

// A browser socket is only accepted from its own origin, and only with exactly
// one Origin in the scheme the panel's cookies use.
func TestCheckBrowser(t *testing.T) {
	for _, tc := range []struct {
		name    string
		origins []string
		upgrade bool
		secure  bool
		want    int
	}{
		{"no origin", nil, true, true, http.StatusForbidden},
		{"two origins", []string{"https://panel.example", "https://panel.example"}, true, true, http.StatusForbidden},
		{"empty origin", []string{""}, true, true, http.StatusForbidden},
		{"null origin", []string{"null"}, true, true, http.StatusForbidden},
		{"with path", []string{"https://panel.example/x"}, true, true, http.StatusForbidden},
		{"trailing slash", []string{"https://panel.example/"}, true, true, http.StatusForbidden},
		{"with query", []string{"https://panel.example?x=1"}, true, true, http.StatusForbidden},
		{"empty query", []string{"https://panel.example?"}, true, true, http.StatusForbidden},
		{"fragment", []string{"https://panel.example#f"}, true, true, http.StatusForbidden},
		{"with user", []string{"https://u@panel.example"}, true, true, http.StatusForbidden},
		{"http against secure", []string{"http://panel.example"}, true, true, http.StatusForbidden},
		{"https against plain", []string{"https://panel.example"}, true, false, http.StatusForbidden},
		{"another host", []string{"https://evil.example"}, true, true, http.StatusForbidden},
		{"another port", []string{"https://panel.example:8443"}, true, true, http.StatusForbidden},
		{"right one secure", []string{"https://panel.example"}, true, true, 0},
		{"right one plain", []string{"http://panel.example"}, true, false, 0},
		{"wrong case host", []string{"https://PANEL.example"}, true, true, 0},
		{"no upgrade", []string{"https://panel.example"}, false, true, http.StatusUpgradeRequired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "https://panel.example/-/live/ui?v=1", nil)
			if tc.upgrade {
				r.Header.Set("Upgrade", "websocket")
				r.Header.Set("Connection", "Upgrade")
				r.Header.Set("Sec-WebSocket-Version", "13")
				r.Header.Set("Sec-WebSocket-Key", base64.StdEncoding.EncodeToString([]byte("the sample nonce")))
			}
			for _, o := range tc.origins {
				r.Header.Add("Origin", o)
			}
			err := CheckBrowser(echo.New().NewContext(r, httptest.NewRecorder()), tc.secure)
			got := 0
			if he, ok := err.(*echo.HTTPError); ok {
				got = he.Code
			}
			if got != tc.want {
				t.Errorf("status %d, want %d", got, tc.want)
			}
		})
	}
}

// Dev runs on plain http with Secure cookies, which browsers keep for loopback.
func TestCheckBrowserLoopback(t *testing.T) {
	for _, tc := range []struct {
		host, origin string
		ok           bool
	}{
		{"localhost:3000", "http://localhost:3000", true},
		{"127.0.0.1:3000", "http://127.0.0.1:3000", true},
		{"[::1]:3000", "http://[::1]:3000", true},
		{"localhost:3000", "https://localhost:3000", true},
		{"localhost:3000", "http://localhost:8080", false},
		{"localhost:3000", "http://127.0.0.1:3000", false},
		{"localhost:3000", "ws://localhost:3000", false},
		{"localhost.evil.example", "http://localhost.evil.example", false},
		{"192.168.1.5", "http://192.168.1.5", false},
	} {
		r := httptest.NewRequest(http.MethodGet, "http://x/-/live/ui?v=1", nil)
		r.Host = tc.host
		r.Header = http.Header{
			"Upgrade": {"websocket"}, "Connection": {"Upgrade"}, "Origin": {tc.origin},
			"Sec-Websocket-Version": {"13"}, "Sec-Websocket-Key": {base64.StdEncoding.EncodeToString([]byte("the sample nonce"))},
		}
		if err := CheckBrowser(echo.New().NewContext(r, httptest.NewRecorder()), true); (err == nil) != tc.ok {
			t.Errorf("host %s origin %s: %v, want ok %v", tc.host, tc.origin, err, tc.ok)
		}
	}
}
