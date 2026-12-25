package api_test

import (
	"testing"
	"time"
)

// A revoke while the shell is still being set up stops the setup: no socket
// opens.
func TestTerminalRevokedDuringSetup(t *testing.T) {
	r := newRevoked(t)
	r.env.Docker.TTYHang = true
	h := r.request(t, "GET", tilePath+"api/terminal", nil, "Connection", "Upgrade", "Upgrade", "websocket",
		"Sec-WebSocket-Version", "13", "Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	time.Sleep(200 * time.Millisecond)
	at := r.disable(t)
	r.cleaned(t, at)
	if rs := <-h; rs == nil || rs.StatusCode != 403 {
		t.Errorf("setup cut = %+v, want 403", rs)
	}
}
