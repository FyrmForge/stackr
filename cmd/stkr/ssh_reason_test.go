package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/coder/websocket"
)

// An exit frame with a reason says why on stderr and keeps its code.
func TestSSHSaysWhyItClosed(t *testing.T) {
	// a pty of our own: ssh puts stdin in raw mode
	pty, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Skip("no pty here:", err)
	}
	old := os.Stdin
	os.Stdin = pty
	t.Cleanup(func() { os.Stdin = old; _ = pty.Close() })
	// nobody types: at the end of its input ssh hangs up, maybe before the frame
	keys, typed := io.Pipe()
	t.Cleanup(func() { _ = typed.Close() })
	for _, tc := range []struct{ frame, want string }{
		{`{"type":"exit","code":3,"reason":"revoked"}`, "closed: revoked\n"},
		{`{"type":"exit","code":3}`, ""},
	} {
		closed := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(closed)
			ws, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			_ = ws.Write(r.Context(), websocket.MessageText, []byte(tc.frame))
			_ = ws.Close(websocket.StatusNormalClosure, "")
		}))
		useServer(t, srv.URL)
		var out, errw bytes.Buffer
		code := run(context.Background(), []string{"ssh", "api", "--stack", "shop", "--env", "dev"},
			keys, &out, &errw, true)
		<-closed // srv.Close does not wait for a hijacked connection
		srv.Close()
		if code != 3 || errw.String() != tc.want {
			t.Errorf("%s: exit %d, stderr %q; want 3, %q", tc.frame, code, errw.String(), tc.want)
		}
	}
}
