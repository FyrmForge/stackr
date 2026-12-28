package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/service"
)

const termPath = "/orgs/acme/stacks/shop/envs/dev/tiles/api/terminal"

// The terminal answers its failures as HTTP before the upgrade: 401 with no
// key, 409 with no replica; with one it carries bytes both ways, resizes
// reach the exec and the shell's exit code is the last frame.
func TestTerminal(t *testing.T) {
	w := newWorld(t)
	if code, _ := w.do(t, "", "GET", termPath, ""); code != 401 {
		t.Errorf("no key = %d, want 401", code)
	}
	srv := httptest.NewServer(w.h)
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	h := http.Header{"Authorization": {"Bearer " + w.owner}}
	url := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1" + termPath
	if _, resp, _ := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: h}); resp == nil || resp.StatusCode != 409 {
		t.Errorf("no replica = %v, want 409", resp)
	}

	fake := w.env.Docker
	fake.Containers = []service.Container{{
		ID: "c-1", State: "running",
		Labels: map[string]string{"stackr.tile": w.tile.ID, "stackr.role": "replica"},
	}}
	fake.TTYExit = 3
	ws, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: h})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ws.CloseNow() }()
	shell := fake.TTYServer
	if _, b, err := ws.Read(ctx); err != nil || string(b) != `{"type":"ready"}` {
		t.Fatalf("first frame = %q, %v; want ready", b, err)
	}

	if err := ws.Write(ctx, websocket.MessageBinary, []byte("ls\r")); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 3)
	if _, err := io.ReadFull(shell, got); err != nil || string(got) != "ls\r" {
		t.Fatalf("shell got %q, %v", got, err)
	}
	go func() { _, _ = shell.Write([]byte("out")) }()
	if typ, b, err := ws.Read(ctx); err != nil || typ != websocket.MessageBinary || string(b) != "out" {
		t.Fatalf("client got %v %q, %v", typ, b, err)
	}

	if err := ws.Write(ctx, websocket.MessageText, []byte(`{"type":"resize","cols":120,"rows":40}`)); err != nil {
		t.Fatal(err)
	}
	for range 100 {
		if len(fake.ResizeLog()) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if r := fake.ResizeLog(); len(r) != 1 || r[0] != [2]uint{120, 40} {
		t.Errorf("resizes = %v, want [120 40]", r)
	}

	_ = shell.Close() // the shell exits
	typ, b, err := ws.Read(ctx)
	var m struct {
		Type string
		Code int
	}
	if err != nil || typ != websocket.MessageText || json.Unmarshal(b, &m) != nil || m.Type != "exit" || m.Code != 3 {
		t.Errorf("last frame = %v %q, %v; want exit 3", typ, b, err)
	}
}

// A plain GET (a cross-site link) or a cross-origin upgrade is refused before
// the exec is created: nothing runs in the tile.
func TestTerminalRefusesBeforeExec(t *testing.T) {
	w := newWorld(t)
	w.env.Docker.Containers = []service.Container{{
		ID: "c-1", State: "running",
		Labels: map[string]string{"stackr.tile": w.tile.ID, "stackr.role": "replica"},
	}}
	if code, _ := w.do(t, w.owner, "GET", termPath+"?shell=reboot", ""); code != 426 {
		t.Errorf("plain GET = %d, want 426", code)
	}
	srv := httptest.NewServer(w.h)
	defer srv.Close()
	req, _ := http.NewRequest("GET", srv.URL+"/api/v1"+termPath+"?shell=reboot", nil)
	req.Header.Set("Authorization", "Bearer "+w.owner)
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Origin", "https://evil.example")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Errorf("cross-origin = %d, want 403", resp.StatusCode)
	}
	for _, c := range w.env.Docker.Calls() {
		if strings.HasPrefix(c.String(), "ExecTTY") {
			t.Errorf("exec ran: %s", c)
		}
	}
}

// A user switched off while a terminal is open loses it: the shell ends and
// the socket closes.
func TestTerminalRevokedOnDisable(t *testing.T) {
	w := newWorld(t)
	w.env.Docker.Containers = []service.Container{{
		ID: "c-1", State: "running",
		Labels: map[string]string{"stackr.tile": w.tile.ID, "stackr.role": "replica"},
	}}
	user := w.env.User(t, "gone@x", false)
	w.env.Member(t, w.acme, user, "owner")
	key := w.env.APIKey(t, user, w.acme)

	srv := httptest.NewServer(w.h)
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/api/v1"+termPath,
		&websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + key}}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ws.CloseNow() }()
	if _, b, err := ws.Read(ctx); err != nil || string(b) != `{"type":"ready"}` {
		t.Fatalf("first frame = %q, %v; want ready", b, err)
	}
	shell := w.env.Docker.TTYServer

	if err := w.env.Orch.DisableUser(ctx, user); err != nil {
		t.Fatal(err)
	}
	revoked := time.Now()

	// the shell's side ends
	_ = shell.SetReadDeadline(revoked.Add(5 * time.Second))
	if _, err := shell.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("shell is still open 5 s after the revoke: %v", err)
	}
	rctx, rcancel := context.WithDeadline(ctx, revoked.Add(5*time.Second))
	defer rcancel()
	if typ, b, rerr := ws.Read(rctx); rerr != nil || typ != websocket.MessageText || !strings.Contains(string(b), `"reason":"revoked"`) {
		t.Fatalf("exit frame = %v %q, %v; want reason revoked", typ, b, rerr)
	}
	_, _, err = ws.Read(rctx)
	var ce websocket.CloseError
	if !errors.As(err, &ce) || ce.Code != websocket.StatusPolicyViolation || ce.Reason != "access ended" {
		t.Fatalf("socket close = %v, want 1008 access ended", err)
	}
}

// A shell that does not start within stream.SetupWait ends the request with a
// 504 that says so.
func TestTerminalSetupLimit(t *testing.T) {
	old := stream.SetupWait
	stream.SetupWait = 100 * time.Millisecond
	t.Cleanup(func() { stream.SetupWait = old })
	w := newWorld(t)
	w.env.Docker.Containers = []service.Container{{
		ID: "c-1", State: "running",
		Labels: map[string]string{"stackr.tile": w.tile.ID, "stackr.role": "replica"},
	}}
	w.env.Docker.TTYHang = true
	srv := httptest.NewServer(w.h)
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	h := http.Header{"Authorization": {"Bearer " + w.owner}}
	url := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1" + termPath
	_, resp, _ := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: h})
	if resp == nil {
		t.Fatal("no response to the upgrade")
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusGatewayTimeout || !strings.Contains(string(body), "the shell did not start in time") {
		t.Errorf("setup = %d %s, want 504 with the limit message", resp.StatusCode, body)
	}
}

// A client that leaves while its shell is still starting ends the setup: the
// handler returns instead of waiting for the shell.
func TestTerminalSetupClientLeaves(t *testing.T) {
	w := newWorld(t)
	w.env.Docker.Containers = []service.Container{{
		ID: "c-1", State: "running",
		Labels: map[string]string{"stackr.tile": w.tile.ID, "stackr.role": "replica"},
	}}
	w.env.Docker.TTYHang = true
	srv := httptest.NewServer(w.h)
	ctx, cancel := context.WithCancel(context.Background())
	h := http.Header{"Authorization": {"Bearer " + w.owner}}
	url := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1" + termPath
	go func() {
		defer cancel()
		for range 500 { // until the setup has asked for the shell, 5 s at most
			for _, c := range w.env.Docker.Calls() {
				if c.Method == "ExecTTY" {
					return
				}
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	_, _, _ = websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: h})
	closed := make(chan struct{})
	go func() {
		srv.Close() // waits for the handler
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the handler still waits for the shell after the client left")
	}
}
