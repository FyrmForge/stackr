package web_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/FyrmForge/stackr/internal/web/webtest"
)

// One user holds 40 live sockets, UI and logs together; a closed one makes room.
func TestLiveSocketsPerUserCapped(t *testing.T) {
	site := webtest.New(t)
	srv := httptest.NewServer(site.Handler())
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// open dials and says how the socket was closed, or -1 if it stays open
	open := func(path string) (*websocket.Conn, websocket.StatusCode) {
		h := http.Header{"Origin": {"http://" + host}, "Cookie": {site.CookieHeader()}}
		ws, _, err := websocket.Dial(ctx, "ws://"+host+path+"?v=1", &websocket.DialOptions{HTTPHeader: h})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ws.CloseNow() })
		// a refused sub is answered, so an accepted socket says something
		_ = ws.Write(ctx, websocket.MessageText, []byte(`{"op":"sub","id":1,"url":"bad"}`))
		if _, _, err := ws.Read(ctx); err != nil {
			return ws, websocket.CloseStatus(err)
		}
		return ws, -1
	}
	var held []*websocket.Conn
	for i := range 40 {
		ws, code := open([]string{"/-/live/ui", "/-/live/logs"}[i%2])
		if code != -1 {
			t.Fatalf("socket %d closed %d", i+1, code)
		}
		held = append(held, ws)
	}
	if _, code := open("/-/live/logs"); code != 4429 {
		t.Fatalf("socket 41: %d, want 4429", code)
	}
	_ = held[0].Close(websocket.StatusNormalClosure, "")
	for code := websocket.StatusCode(0); code != -1; _, code = open("/-/live/ui") {
		if ctx.Err() != nil {
			t.Fatal("the closed socket made no room")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
