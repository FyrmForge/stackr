package middleware_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/hamr/pkg/ctx"
	"github.com/labstack/echo/v5"

	"github.com/FyrmForge/stackr/internal/authz"
	"github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/service"
)

// A node that is down is a 503 that does not name the node (it is org-wide
// info); the detail rides along for the admin-only API body.
func TestHTTPErrorNodeDown(t *testing.T) {
	down := &service.NodeDownError{Name: "h3", LastSeen: time.Now().Add(-14 * time.Minute)}
	err := middleware.HTTPError(fmt.Errorf("deploy: %w", down))
	var he *echo.HTTPError
	if !errors.As(err, &he) || he.Code != http.StatusServiceUnavailable {
		t.Fatalf("HTTPError = %v; want a 503", err)
	}
	if got := fmt.Sprint(he.Message); got != middleware.NodeOfflineMsg || strings.Contains(got, "h3") {
		t.Errorf("message = %q", got)
	}
	if !errors.Is(he, down) {
		t.Errorf("wrapped = %v, want the node-down error", he)
	}
}

// A worker too old is a 409 whose body names the node for an admin only, from
// the error itself even when HTTPError dropped the wrap.
func TestJSONErrorsNodeOldNamesNodeForAdminsOnly(t *testing.T) {
	for _, tc := range []struct {
		name  string
		admin bool
		old   *service.NodeOldError
		want  string
	}{
		{"member", false, &service.NodeOldError{Name: "h3"}, "this node's worker is too old for this; an admin must upgrade it"},
		{"admin", true, &service.NodeOldError{Name: "h3"}, "worker h3 is too old for this; upgrade it from the Update tab"},
		{"gate member", false, &service.NodeOldError{Name: "h3", Runs: "v1", Panel: "v2"}, "this node's worker is too old for this; an admin must upgrade it"},
		{"gate admin", true, &service.NodeOldError{Name: "h3", Runs: "v1", Panel: "v2"}, "h3 runs stackr v1, too old for this panel (v2); upgrade it from the Update tab."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := fmt.Errorf("provision: %w", tc.old)
			e := echo.New()
			e.GET("/", func(c *echo.Context) error {
				p := &service.Principal{Access: authz.User{ID: "u1", Admin: tc.admin, Active: true}}
				ctx.Set[any](c, ctx.SubjectKey, p)
				return middleware.JSONErrors()(func(*echo.Context) error { return old })(c)
			})
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
			var body middleware.APIError
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if rec.Code != http.StatusConflict || body.Error != tc.want || body.Code != "conflict" {
				t.Fatalf("%d %+v, want 409 conflict saying %q", rec.Code, body, tc.want)
			}
			if !tc.admin && strings.Contains(body.Error, "h3") {
				t.Error("a member learned the node's name")
			}
		})
	}
}

// On a web page the error reaches the error page as an HTTPError: an admin's
// carries the full sentence, a member's stays as it is (nameless).
func TestOldNodeDetailWebAdminOnly(t *testing.T) {
	for _, admin := range []bool{false, true} {
		e := echo.New()
		var got error
		e.GET("/", func(c *echo.Context) error {
			ctx.Set[any](c, ctx.SubjectKey, &service.Principal{Access: authz.User{ID: "u1", Admin: admin, Active: true}})
			got = middleware.OldNodeDetail(func(*echo.Context) error {
				return middleware.HTTPError(&service.NodeOldError{Name: "h3", Runs: "v1", Panel: "v2"})
			})(c)
			return nil
		})
		e.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
		var he *echo.HTTPError
		if !errors.As(got, &he) {
			t.Fatalf("admin=%v: %v", admin, got)
		}
		named := strings.Contains(fmt.Sprint(he.Message), "h3 runs stackr v1")
		if named != admin || (!admin && strings.Contains(fmt.Sprint(he.Message), "h3")) {
			t.Errorf("admin=%v message %q", admin, he.Message)
		}
	}
}
