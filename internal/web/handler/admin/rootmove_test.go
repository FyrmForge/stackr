package admin_test

import (
	"context"
	"net/url"
	"testing"

	"github.com/FyrmForge/stackr/internal/web/webtest"
)

// The settings page's yes for a root move names the move it was shown: after
// the root changed to another, the old yes moves nothing.
func TestRootMoveYesOfAnotherRootMovesNothing(t *testing.T) {
	s := webtest.New(t)
	ctx := context.Background()
	root := s.Session(t, s.User(t, "root@x.test", true))
	if err := s.Orch.SetSettings(ctx, map[string]string{"root_domain": "cur.test"}); err != nil {
		t.Fatal(err)
	}
	rec := s.As(t, root, "POST", "/-/admin/settings/domains", url.Values{"root_domain": {"new.test"}, "confirm_root": {"stale.test>new.test"}})
	if v, _ := s.Orch.Setting(ctx, "root_domain"); v != "cur.test" {
		t.Errorf("root_domain = %q after a yes for another root (status %d)", v, rec.Code)
	}
}
