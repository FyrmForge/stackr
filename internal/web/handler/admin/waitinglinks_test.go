package admin_test

import (
	"net/http"
	"os"
	"regexp"
	"testing"

	"github.com/FyrmForge/stackr/internal/web/webtest"
)

// Every literal /-/admin/<section> link the Waiting page builds in
// service/waiting.go opens for an admin (an unknown section is a 404).
func TestWaitingAdminLinksAnswer(t *testing.T) {
	src, err := os.ReadFile("../../../service/waiting.go")
	if err != nil {
		t.Fatal(err)
	}
	links := regexp.MustCompile(`"(/-/admin/[a-z-]+)"`).FindAllStringSubmatch(string(src), -1)
	if len(links) == 0 {
		t.Fatal("no admin links found in waiting.go")
	}
	s := webtest.New(t)
	root := s.Session(t, s.User(t, "root@x.test", true))
	for _, m := range links {
		if rec := s.As(t, root, "GET", m[1], nil); rec.Code != http.StatusOK {
			t.Errorf("GET %s = %d, want 200", m[1], rec.Code)
		}
	}
}
