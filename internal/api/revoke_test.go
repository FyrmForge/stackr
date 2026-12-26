package api_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/service"
)

const tilePath = "/api/v1/orgs/acme/stacks/shop/envs/dev/tiles/"

// revoked is a world served on a real socket, with a user to switch off and
// a signal for when a handler returns: the end of its cleanup.
type revoked struct {
	*world
	url, user, key string
	done           chan struct{}
}

func newRevoked(t *testing.T) *revoked {
	t.Helper()
	w := newWorld(t)
	w.env.Docker.Containers = []service.Container{{
		ID: "c-1", State: "running",
		Labels: map[string]string{"stackr.tile": w.tile.ID, "stackr.role": "replica"},
	}}
	r := &revoked{world: w, done: make(chan struct{}, 8)}
	r.user = w.env.User(t, "gone@x", false)
	w.env.Member(t, w.acme, r.user, "owner")
	r.key = w.env.APIKey(t, r.user, w.acme)
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		defer func() { r.done <- struct{}{} }()
		w.h.ServeHTTP(rw, req)
	}))
	t.Cleanup(func() { srv.CloseClientConnections(); go srv.Close() })
	r.url = srv.URL
	return r
}

func (r *revoked) dial(t *testing.T, path string) *websocket.Conn {
	t.Helper()
	ws, _, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(r.url, "http")+path,
		&websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + r.key}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ws.CloseNow() })
	return ws
}

// request starts a stream and leaves its body unread.
func (r *revoked) request(t *testing.T, method, path string, body io.Reader, header ...string) <-chan *http.Response {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, method, r.url+path, body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+r.key)
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	res := make(chan *http.Response, 1)
	go func() {
		rs, err := http.DefaultClient.Do(req)
		if err != nil {
			rs = nil
		} else {
			t.Cleanup(func() { _ = rs.Body.Close() })
		}
		res <- rs
	}()
	return res
}

func (r *revoked) disable(t *testing.T) time.Time {
	t.Helper()
	if err := r.env.Orch.DisableUser(context.Background(), r.user); err != nil {
		t.Fatal(err)
	}
	return time.Now()
}

func (r *revoked) cleaned(t *testing.T, from time.Time) {
	t.Helper()
	select {
	case <-r.done:
	case <-time.After(time.Until(from.Add(5 * time.Second))):
		t.Fatal("the handler had not cleaned up 5 s after the revoke")
	}
}

// ended says the far end of a shell or tile connection is closed: not one
// more byte gets through.
func ended(t *testing.T, far net.Conn, from time.Time) {
	t.Helper()
	_ = far.SetDeadline(from.Add(5 * time.Second))
	for {
		_, err := far.Write([]byte("x"))
		if err == nil {
			time.Sleep(10 * time.Millisecond)
			continue
		}
		if ne, ok := err.(net.Error); ok && ne.Timeout() {
			t.Fatal("still open 5 s after the revoke")
		}
		return
	}
}

// The client reads nothing, so the output pump is stuck in a socket write.
func TestTerminalRevokedOutputBlocked(t *testing.T) {
	r := newRevoked(t)
	r.dial(t, tilePath+"api/terminal")
	shell := r.env.Docker.TTYServer
	moved := make(chan struct{}, 1)
	go func() {
		chunk := make([]byte, 64<<10)
		for {
			if _, err := shell.Write(chunk); err != nil {
				return
			}
			select {
			case moved <- struct{}{}:
			default:
			}
		}
	}()
	for stuck := false; !stuck; {
		select {
		case <-moved:
		case <-time.After(300 * time.Millisecond):
			stuck = true
		}
	}
	at := r.disable(t)
	ended(t, shell, at)
	r.cleaned(t, at)
}

// The shell reads nothing, so the input pump is stuck writing to it.
func TestTerminalRevokedInputBlocked(t *testing.T) {
	r := newRevoked(t)
	ws := r.dial(t, tilePath+"api/terminal")
	shell := r.env.Docker.TTYServer
	if _, b, err := ws.Read(context.Background()); err != nil || string(b) != `{"type":"ready"}` {
		t.Fatalf("first frame = %q, %v; want ready", b, err)
	}
	if err := ws.Write(context.Background(), websocket.MessageBinary, []byte("rm -rf /\r")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	at := r.disable(t)
	if _, b, err := ws.Read(context.Background()); err != nil || !strings.Contains(string(b), `"reason":"revoked"`) {
		t.Fatalf("exit frame = %q, %v; want reason revoked", b, err)
	}
	_, _, err := ws.Read(context.Background())
	if websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Errorf("close = %v, want 1008", err)
	}
	r.cleaned(t, at)
	if n, err := shell.Read(make([]byte, 64)); n != 0 || err == nil {
		t.Errorf("the held keys reached the shell after the revoke: %d bytes, %v", n, err)
	}
}

// A rotated key keeps its id and rights; the stream opened with the old
// secret still ends.
func TestTerminalRevokedByKeyRotation(t *testing.T) {
	r := newRevoked(t)
	r.dial(t, tilePath+"api/terminal")
	shell := r.env.Docker.TTYServer
	ctx := context.Background()
	p, err := r.env.Orch.KeyPrincipal(ctx, r.key)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.env.Orch.RotateKey(ctx, p, p.KeyID); err != nil {
		t.Fatal(err)
	}
	at := time.Now()
	ended(t, shell, at)
	r.cleaned(t, at)
}

// The command floods and the client reads nothing: the response write is
// stuck.
func TestExecRevokedWriteBlocked(t *testing.T) {
	r := newRevoked(t)
	out := strings.Repeat("x", 64<<20)
	r.env.Docker.ExecFn = func([]string) string { return out }
	res := r.request(t, "POST", tilePath+"api/exec?cmd=yes&timeout=1h", nil)
	rs := <-res
	if rs == nil {
		t.Fatal("no response")
	}
	time.Sleep(300 * time.Millisecond)
	at := r.disable(t)
	r.cleaned(t, at)
	_, err := io.Copy(io.Discard, rs.Body)
	succeeded(t, rs, err)
}

// A quiet command: its context is cancelled and no success is reported.
func TestExecRevokedQuietCommand(t *testing.T) {
	r := newRevoked(t)
	r.env.Docker.ExecHang = true
	res := r.request(t, "POST", tilePath+"api/exec?cmd=sleep&timeout=1h", nil)
	time.Sleep(300 * time.Millisecond)
	at := r.disable(t)
	r.cleaned(t, at)
	rs := <-res
	if rs == nil {
		return // no answer at all: stkr reads that as a failure
	}
	b, err := io.ReadAll(rs.Body)
	succeeded(t, rs, err)
	if strings.Contains(string(b), "ran past") {
		t.Errorf("a revoked exec says it ran out of time: %q", b)
	}
}

// succeeded fails when stkr would read the answer as exit 0: a body that
// ends cleanly with no exit code, or 0.
func succeeded(t *testing.T, rs *http.Response, err error) {
	t.Helper()
	if code := rs.Trailer.Get("X-Exit-Code"); err == nil && (code == "" || code == "0") {
		t.Errorf("a revoked exec reads as success (exit %q)", code)
	}
}

// The request body never ends: the read of stdin is freed too.
func TestExecRevokedStdinBlocked(t *testing.T) {
	r := newRevoked(t)
	body, stdin := io.Pipe()
	t.Cleanup(func() { _ = stdin.Close() })
	r.request(t, "POST", tilePath+"api/exec?cmd=cat&timeout=1h", body)
	if _, err := stdin.Write([]byte("half")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	r.cleaned(t, r.disable(t))
}

// tileListener stands in for a tile and hands over the far end of the next
// forward.
func tileListener(t *testing.T) (int, <-chan net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	far := make(chan net.Conn, 1)
	go func() {
		if c, err := ln.Accept(); err == nil {
			far <- c
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port, far
}

func (r *revoked) forwardEnds(t *testing.T, path string, far <-chan net.Conn) {
	t.Helper()
	ws := r.dial(t, path)
	c := <-far
	t.Cleanup(func() { _ = c.Close() })
	at := r.disable(t)
	_ = c.SetReadDeadline(at.Add(5 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("the tile's side is still open 5 s after the revoke: %v", err)
	}
	ctx, cancel := context.WithDeadline(context.Background(), at.Add(5*time.Second))
	defer cancel()
	if _, _, err := ws.Read(ctx); websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Errorf("close = %v, want 1008", err)
	}
	r.cleaned(t, at)
}

func TestForwardRevoked(t *testing.T) {
	r := newRevoked(t)
	r.env.Docker.Containers = nil
	r.env.Replica(r.tile.ID, "127.0.0.1")
	port, far := tileListener(t)
	r.forwardEnds(t, tilePath+"api/forward?port="+strconv.Itoa(port), far)
}

// The tile never reads, so the copy into its socket is stuck in a write. A
// revoke still ends the handler: it returns only once conn is closed.
func TestForwardRevokedTileNotReading(t *testing.T) {
	r := newRevoked(t)
	r.env.Docker.Containers = nil
	r.env.Replica(r.tile.ID, "127.0.0.1")
	port, far := tileListener(t)
	ws := r.dial(t, tilePath+"api/forward?port="+strconv.Itoa(port))
	c := <-far
	t.Cleanup(func() { _ = c.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { // enough to fill both socket buffers: the write into c blocks
		chunk := make([]byte, 64<<10)
		for range 256 {
			if ws.Write(ctx, websocket.MessageBinary, chunk) != nil {
				return
			}
		}
	}()
	time.Sleep(500 * time.Millisecond)
	r.cleaned(t, r.disable(t))
}

func TestSliceForwardRevoked(t *testing.T) {
	r := newRevoked(t)
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	port, far := tileListener(t)
	inst, err := r.env.Store.Tiles.Get(ctx, r.tile.ID)
	must(err)
	inst.ContainerPort = port
	must(r.env.Store.Tiles.Update(ctx, inst))
	slice := inst
	slice.ID, slice.Name, slice.Slug, slice.Kind = "slice-1", "db", "db", "slice"
	must(r.env.Store.Tiles.Create(ctx, slice))
	// the rows' types live inside the service: take zero values and fill them
	m, _ := r.env.Store.OperatedInstances.GetByTile(ctx, "none")
	m.ID, m.TileID, m.Engine = "inst-1", inst.ID, "postgres"
	must(r.env.Store.OperatedInstances.Create(ctx, m))
	p, _ := r.env.Store.Provisions.GetByTile(ctx, "none")
	p.ID, p.TileID, p.InstanceID, p.DBName, p.DBUser = "prov-1", slice.ID, m.ID, "d", "u"
	p.CreatedAt = time.Now()
	must(r.env.Store.Provisions.Create(ctx, p))
	r.env.Docker.Containers = nil
	r.env.Replica(inst.ID, "127.0.0.1")
	r.forwardEnds(t, tilePath+"db/slice-forward", far)
}

func TestLogStreamRevoked(t *testing.T) {
	r := newRevoked(t)
	r.env.Docker.StreamHold = true
	r.env.Docker.StreamOut = []string{"hello"}
	rs := <-r.request(t, "GET", tilePath+"api/logs/stream", nil)
	if rs == nil {
		t.Fatal("no response")
	}
	if rs.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want the stream open", rs.StatusCode)
	}
	// the stream is really open: its first line is out before the revoke
	var got []byte
	for buf := make([]byte, 256); !strings.Contains(string(got), "hello"); {
		n, err := rs.Body.Read(buf)
		got = append(got, buf[:n]...)
		if err != nil {
			t.Fatalf("stream ended before its first line: %v: %q", err, got)
		}
	}
	at := r.disable(t)
	// the exact end: the server cuts the body (no clean chunked end), within 5 s
	end := make(chan error, 1)
	go func() { _, err := io.ReadAll(rs.Body); end <- err }()
	select {
	case err := <-end:
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("stream ended with %v, want the server's cut (unexpected EOF)", err)
		}
	case <-time.After(time.Until(at.Add(5 * time.Second))):
		t.Fatal("still open 5 s after the revoke")
	}
	r.cleaned(t, at)
}

// A role lowered with no signal and the key kept: the next check ends the
// terminal, through the real gate.
func TestTerminalRevokedByLowerRoleWithKeyKept(t *testing.T) {
	was := stream.CheckEvery
	stream.CheckEvery = 200 * time.Millisecond
	t.Cleanup(func() { stream.CheckEvery = was })
	r := newRevoked(t)
	r.dial(t, tilePath+"api/terminal")
	shell := r.env.Docker.TTYServer
	if _, err := r.env.Store.DB().Exec("UPDATE org_members SET role = 'viewer' WHERE user_id = ?", r.user); err != nil {
		t.Fatal(err)
	}
	_ = shell.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := shell.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("shell still open after the role went: %v", err)
	}
}
