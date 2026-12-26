package stream

import (
	"io"
	"testing"
)

type nopPTY struct{ io.ReadWriteCloser }

func (nopPTY) Close() error { return nil }

// A terminal that never got its socket because the panel is stopping is
// audited as that, not as the client leaving.
func TestAbandonWhileStopping(t *testing.T) {
	old := stopping
	stopping = make(chan struct{})
	close(stopping)
	defer func() { stopping = old }()
	var reason string
	p := &pump{cancelOpen: func(error) {}, s: &TermSession{
		Conn: nopPTY{}, Finish: func(r string) int { reason = r; return 0 },
	}}
	p.abandon(nil)
	if reason != "panel restart" {
		t.Errorf("reason %q", reason)
	}
}
