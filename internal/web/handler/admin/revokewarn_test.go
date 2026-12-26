package admin_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/web/webtest"
)

// The revoke confirm of a LAN grant says the open connections are cut now;
// a device grant keeps the words for a running container.
func TestAdminRevokeWarnByKind(t *testing.T) {
	s := webtest.New(t)
	ctx := context.Background()
	rootID := s.User(t, "root@x.test", true)
	root := s.Session(t, rootID)
	parkTwo(t, s)
	if _, _, err := s.Orch.UpdateTile(ctx, s.Tile.ID, func(t *service.Tile) error { t.Lan = "192.168.1.0/24:8123"; return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Orch.Deploy(ctx, s.Tile.ID); err != nil {
		t.Fatal(err)
	}
	var g service.HostGrant
	for range 500 {
		if g, _ = s.Orch.HostGrant(ctx, s.Tile.Stack); strings.Contains(strings.Join(g.Pending, " "), "lan:") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := s.Orch.ApproveHostGrant(ctx, s.Tile.Stack, rootID, g.Pending, nil); err != nil {
		t.Fatal(err)
	}
	body := s.As(t, root, "GET", "/-/admin/host-access", nil).Body.String()
	for _, w := range []string{"Open LAN connections are cut now. The running container keeps going; the next deploy waits again.", ">The running container keeps going; the next deploy waits again."} {
		if !strings.Contains(body, w) {
			t.Errorf("no %q in\n%s", w, body)
		}
	}
}
