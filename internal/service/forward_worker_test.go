package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/installspec"
	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/dockerfake"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/s3"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/service/internal/workerclient"
	"github.com/FyrmForge/stackr/internal/worker"
)

const (
	wCID  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" // the tile's container on the worker
	wCID2 = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" // after a redeploy
)

// wrig is a tile whose env runs on worker w1, with a real worker handler
// (tunnel route and all) behind the panel's client. The container's address
// is one the panel could never reach: only the worker's dial gets to `to`.
type wrig struct {
	w     *world
	tile  Tile
	dials atomic.Int32 // dials the worker made
	asked atomic.Value // the container ids it inspected, newest last ([]string)
	mu    sync.Mutex
	fail  bool   // the worker's dial fails
	run   bool   // the worker says the container runs
	to    string // where its good dials go
}

// A worker's Docker socket: GET /containers/<id>/json for the live ids.
func (r *wrig) docker(t *testing.T, tileID string) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "wd")
	must(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")
	ln, err := net.Listen("unix", sock)
	must(t, err)
	var seen []string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /containers/{id}/json", func(w http.ResponseWriter, q *http.Request) {
		id := q.PathValue("id")
		r.mu.Lock()
		seen = append(seen, id)
		r.asked.Store(append([]string(nil), seen...))
		run := r.run
		r.mu.Unlock()
		if id != wCID && id != wCID2 {
			http.NotFound(w, q)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Id":              id,
			"State":           map[string]any{"Running": run},
			"Config":          map[string]any{"Labels": map[string]string{"stackr.tile": tileID}},
			"HostConfig":      map[string]any{"NetworkMode": "default"},
			"NetworkSettings": map[string]any{"Networks": map[string]any{"n": map[string]string{"IPAddress": "10.1.2.3"}}},
		})
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return sock
}

func newWrig(t *testing.T, to string, opts ...Option) *wrig {
	t.Helper()
	ctx := context.Background()
	r := &wrig{w: newWorld(t, opts...), run: true, to: to}
	w := r.w
	must(t, w.st.Nodes.Create(ctx, store.Node{
		ID: "w1", Name: "w1", Slug: "w1", Role: node.Worker, Tags: "[]", RangeCIDR: "10.209.0.0/16",
		WGAddress: "10.207.255.2", Status: node.StatusOnline, CreatedAt: time.Now(),
	}))
	w.orch.docker.(*DockerRouter).Set("w1", w.fake) // one fake daemon stands for both nodes
	env := uuid.NewString()
	must(t, w.st.Environments.Create(ctx, store.Environment{
		ID: env, StackID: w.stack, Name: "edge", Slug: "edge", Type: "static", Settings: "{}", Network: "n",
		FromKind: "branch", FromBranch: "main", CreatedAt: time.Now(), NodeID: "w1",
	}))
	var err error
	r.tile, err = w.orch.CreateTile(ctx, Tile{
		StackID: w.stack, EnvironmentID: env, Name: "api", Kind: tile.Image, ImageRef: "nginx:1", ContainerPort: 80,
	})
	must(t, err)
	r.redeploy(wCID)
	ts := httptest.NewTLSServer(worker.New(worker.Config{
		StateDir: t.TempDir(), DockerSock: r.docker(t, r.tile.ID), Addr: "10.0.0.1:9000",
		Tunnel: worker.TunnelConfig{Dial: func(ctx context.Context, _ netip.AddrPort) (net.Conn, error) {
			r.dials.Add(1)
			r.mu.Lock()
			fail := r.fail
			r.mu.Unlock()
			if fail {
				return nil, net.ErrClosed
			}
			return (&net.Dialer{}).DialContext(ctx, "tcp", r.to)
		}},
	}).Handler())
	t.Cleanup(ts.Close)
	r.useWorker(ts)
	return r
}

// redeploy makes id the tile's one container, as a new deploy does.
func (r *wrig) redeploy(id string) {
	r.w.fake.Containers = []docker.Container{{
		ID: id, Name: "api-" + id[:4], State: "running",
		Labels: map[string]string{tile.LabelTile: r.tile.ID, tile.LabelRole: "replica"},
	}}
	r.w.fake.Details[id] = docker.Detail{Running: true, Networks: map[string]string{"n": "10.1.2.3"}}
}

// useWorker points the panel's client for w1 at ts.
func (r *wrig) useWorker(ts *httptest.Server) {
	c := workerclient.New(ts.Listener.Addr().String(), ts.Client().Transport.(*http.Transport).TLSClientConfig)
	cl := r.w.orch.cluster
	cl.mu.Lock()
	cl.ext["w1"] = c
	cl.mu.Unlock()
}

// echo is a server that answers every line with "got " plus it.
func echoServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				b := make([]byte, 4)
				if _, err := io.ReadFull(c, b); err == nil {
					_, _ = c.Write(append([]byte("got "), b...))
				}
			}()
		}
	}()
	return ln.Addr().String()
}

func (r *wrig) dial(ctx context.Context) (net.Conn, error) {
	c, _, err := r.w.orch.DialTile(ctx, r.tile.ID, "", 0)
	return c, err
}

func (r *wrig) inspected() []string {
	v, _ := r.asked.Load().([]string)
	return v
}

// A tile on a worker is reached through that worker, which dials its own
// container: the container's address never leaves the worker.
func TestDialTileThroughWorker(t *testing.T) {
	t.Parallel()
	r := newWrig(t, echoServer(t))
	ctx := context.Background()
	conn, err := r.dial(ctx)
	must(t, err)
	_, _ = conn.Write([]byte("ping"))
	b, _ := io.ReadAll(conn)
	_ = conn.Close()
	if string(b) != "got ping" || r.dials.Load() != 1 {
		t.Fatalf("reply %q, worker dials %d", b, r.dials.Load())
	}
	// A redeploy: the next connection asks for the new container.
	r.redeploy(wCID2)
	conn, err = r.dial(ctx)
	must(t, err)
	_ = conn.Close()
	if got := r.inspected(); len(got) < 2 || got[len(got)-1] != wCID2 || got[0] != wCID {
		t.Fatalf("worker inspected %v, want %s then %s", got, wCID, wCID2)
	}
}

// A tile on the controller never touches a worker.
func TestDialTileOnControllerStaysDirect(t *testing.T) {
	t.Parallel()
	r := newWrig(t, echoServer(t))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	r.w.fake.Details["c-api"] = docker.Detail{Running: true, Networks: map[string]string{"n": "127.0.0.1"}}
	local := r.w.tile(t, "local", true) // w.env runs on the controller
	r.w.fake.Details["c-local"] = r.w.fake.Details["c-api"]
	conn, _, err := r.w.orch.DialTile(context.Background(), local.ID, "", ln.Addr().(*net.TCPAddr).Port)
	must(t, err)
	_ = conn.Close()
	if r.dials.Load() != 0 {
		t.Fatalf("the worker dialled %d times for a controller tile", r.dials.Load())
	}
}

// A failed-over primary is on the node it really runs on, not its env's.
func TestDialTileRerouted(t *testing.T) {
	t.Parallel()
	r := newWrig(t, echoServer(t), withSetup(func(o *Orchestrator) {
		o.tiles.Reroute = func(_ context.Context, t store.Tile) (string, bool) { return "w1", t.Slug == "local" }
	}))
	ctx := context.Background()
	local := r.w.tile(t, "local", true) // its env is on the controller
	r.w.fake.Containers = []docker.Container{{
		ID: wCID, Name: "c-local", State: "running",
		Labels: map[string]string{tile.LabelTile: local.ID, tile.LabelRole: "replica"},
	}}
	conn, _, err := r.w.orch.DialTile(ctx, local.ID, "", 0)
	must(t, err)
	_ = conn.Close()
	if r.dials.Load() != 1 {
		t.Fatalf("worker dials = %d, want 1 through the node the primary really runs on", r.dials.Load())
	}
}

func TestDialTileWorkerErrors(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		setup func(*testing.T, *wrig)
		want  string
	}{
		{"not running", func(_ *testing.T, r *wrig) { r.mu.Lock(); r.run = false; r.mu.Unlock() }, "api is not running"},
		{"port not reachable", func(_ *testing.T, r *wrig) { r.mu.Lock(); r.fail = true; r.mu.Unlock() }, "cannot reach api:80"},
		{"worker too old", func(t *testing.T, r *wrig) {
			old := httptest.NewTLSServer(http.NotFoundHandler()) // no tunnel route: Docker's 404, no marker
			t.Cleanup(old.Close)
			r.useWorker(old)
		}, "this node's worker is too old for this; an admin must upgrade it"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newWrig(t, echoServer(t))
			tc.setup(t, r)
			_, err := r.dial(context.Background())
			var c errs.Conflict
			if !errors.As(err, &c) || err.Error() != tc.want {
				t.Fatalf("err = %v, want a conflict saying %q", err, tc.want)
			}
		})
	}
}

// The node not answering is the existing offline refusal; a cancelled
// request is its own error, not "cannot reach".
func TestDialTileNodeDownAndCancel(t *testing.T) {
	t.Parallel()
	r := newWrig(t, echoServer(t))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := r.dial(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled = %v, want context.Canceled", err)
	}
	dead := httptest.NewTLSServer(http.NotFoundHandler())
	r.useWorker(dead)
	dead.Close() // the node no longer answers
	var nd *NodeDownError
	if _, err := r.dial(context.Background()); !errors.As(err, &nd) || nd.Name != "w1" {
		t.Errorf("node not answering = %v, want a NodeDownError for w1", err)
	}
	cl := r.w.orch.cluster
	cl.mu.Lock()
	delete(cl.ext, "w1")
	cl.mu.Unlock()
	if _, err := r.dial(context.Background()); !errors.As(err, &nd) {
		t.Errorf("no client = %v, want a NodeDownError", err)
	}
}

// A deadline on the caller's own ctx is that ctx's error, not "node offline":
// only the panel's own 10s setup limit means the node did not answer.
func TestDialTileCallerDeadline(t *testing.T) {
	t.Parallel()
	r := newWrig(t, echoServer(t))
	stop := make(chan struct{}) // the server does not always notice that the client left
	hang := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-stop }))
	t.Cleanup(hang.Close)
	t.Cleanup(func() { close(stop) }) // runs before hang.Close, which waits for the handler
	r.useWorker(hang)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_, err := r.dial(ctx)
	var nd *NodeDownError
	if !errors.Is(err, context.DeadlineExceeded) || errors.As(err, &nd) {
		t.Fatalf("err = %v, want the caller's deadline", err)
	}
}

// A controller tile with no address on the env network is refused and
// nothing is dialled: an empty address would dial the panel's own loopback.
func TestDialTileNoAddressDialsNothing(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	var got atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			got.Add(1)
			_ = c.Close()
		}
	}()
	w.fake.Details = map[string]docker.Detail{"c-api": {Running: true, Networks: map[string]string{"other": "10.9.9.9"}}}
	api := w.tile(t, "api", true)
	_, _, err = w.orch.DialTile(context.Background(), api.ID, "", ln.Addr().(*net.TCPAddr).Port)
	var c errs.Conflict
	if !errors.As(err, &c) || err.Error() != "api is not running" {
		t.Fatalf("err = %v, want api is not running", err)
	}
	time.Sleep(100 * time.Millisecond)
	if got.Load() != 0 {
		t.Fatalf("the panel dialled %d times", got.Load())
	}
}

// Every tunnel failure has one plain sentence, and S3 retries all of them but
// the ones a retry cannot fix.
func TestTunnelErrSentences(t *testing.T) {
	t.Parallel()
	r := newWrig(t, echoServer(t))
	o := r.w.orch
	cases := []struct {
		name  string
		err   error
		want  string
		retry bool
	}{
		{"too old", workerclient.ErrAgentTooOld, "this node's worker is too old for this; an admin must upgrade it", false},
		{"refused", workerclient.ErrTunnelRefused, "the node refused the connection to api", false},
		{"not running", workerclient.ErrContainerNotRunning, "api is not running", true},
		{"agent failed", workerclient.ErrAgentFailed, "the node could not open the connection to api, try again", true},
		{"unreachable port", workerclient.ErrContainerUnreachable, "cannot reach api:80", true},
		{"node unreachable", workerclient.ErrNodeUnreachable, "the node is offline, never seen", true},
		{"setup limit", context.DeadlineExceeded, "the node is offline, never seen", true},
		{"unknown", errors.New("odd"), "cannot reach api:80", true},
	}
	for _, tc := range cases {
		err := o.tunnelErr(context.Background(), r.tile, "w1", 80, fmt.Errorf("dial: %w", tc.err))
		if err.Error() != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, err, tc.want)
		}
		if got := (&s3.DialError{Err: err}).RetryableError(); got != tc.retry {
			t.Errorf("%s: retryable = %v, want %v", tc.name, got, tc.retry)
		}
	}
	// Not "cannot reach" and not "offline" for the two new ones.
	for _, tc := range cases[1:4] {
		if strings.Contains(o.tunnelErr(context.Background(), r.tile, "w1", 80, tc.err).Error(), "offline") {
			t.Errorf("%s reads as offline", tc.name)
		}
	}
	// The caller's own ctx ending is its error.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := o.tunnelErr(ctx, r.tile, "w1", 80, workerclient.ErrNodeUnreachable); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled = %v", err)
	}
}

// An address the container no longer holds is not dialled for long: the
// conn is closed and the tile is "not running".
func TestDialTileAddressReused(t *testing.T) {
	t.Parallel()
	f := dockerfake.New()
	f.Details = map[string]docker.Detail{installspec.ProxyName: {}}
	flip := &flipInspect{Fake: f}
	w := newWorld(t, WithDocker(flip))
	w.fake = f
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	f.Details["c-api"] = docker.Detail{Running: true, Networks: map[string]string{"n": "127.0.0.1"}}
	api := w.tile(t, "api", true)
	port := ln.Addr().(*net.TCPAddr).Port
	conn, _, err := w.orch.DialTile(context.Background(), api.ID, "", port)
	must(t, err)
	_ = conn.Close()
	flip.swap.Store(true) // after the dial, the address is another container's
	if _, _, err := w.orch.DialTile(context.Background(), api.ID, "", port); err == nil || err.Error() != "api is not running" {
		t.Fatalf("err = %v, want api is not running", err)
	}
}

// flipInspect answers one Inspect as it is, then (after swap) the same
// container with another address on its second look.
type flipInspect struct {
	*dockerfake.Fake
	swap  atomic.Bool
	calls atomic.Int32
}

func (f *flipInspect) Inspect(ctx context.Context, id string) (docker.Detail, error) {
	d, err := f.Fake.Inspect(ctx, id)
	if f.swap.Load() && f.calls.Add(1)%2 == 0 {
		d.Networks = map[string]string{"n": "127.0.0.2"}
	}
	return d, err
}

// byNameInspect answers an Inspect by name as another container: the name
// moved between the list and the inspect.
type byNameInspect struct {
	*dockerfake.Fake
	name string
}

func (f *byNameInspect) Inspect(ctx context.Context, id string) (docker.Detail, error) {
	if id == f.name {
		return docker.Detail{Running: true, Networks: map[string]string{"n": "127.0.0.2"}}, nil
	}
	return f.Fake.Inspect(ctx, id)
}

// The address comes from the container the guard approved, inspected by its
// full id, never from a second lookup by the name the caller gave.
func TestDialTileInspectsByFullID(t *testing.T) {
	t.Parallel()
	f := dockerfake.New()
	f.Details = map[string]docker.Detail{installspec.ProxyName: {}}
	w := newWorld(t, WithDocker(&byNameInspect{Fake: f, name: "api"}))
	w.fake = f
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	tl := w.tile(t, "api", false)
	f.Containers = []docker.Container{{ID: "id-A", Name: "api", State: "running",
		Labels: map[string]string{tile.LabelTile: tl.ID, tile.LabelRole: "replica"}}}
	f.Details["id-A"] = docker.Detail{Running: true, Networks: map[string]string{"n": "127.0.0.1"}}
	conn, _, err := w.orch.DialTile(context.Background(), tl.ID, "api", ln.Addr().(*net.TCPAddr).Port)
	if err != nil {
		t.Fatalf("a name that moved to another container was believed: %v", err)
	}
	_ = conn.Close()
}

// hideFromGuard lists nothing for an unfiltered list: the tile leaf's guard
// finds the container already gone, as after a redeploy.
type hideFromGuard struct{ *dockerfake.Fake }

func (f *hideFromGuard) List(ctx context.Context, labels map[string]string) ([]docker.Container, error) {
	if labels == nil {
		return nil, nil
	}
	return f.Fake.List(ctx, labels)
}

// No container named and the replica gone between the lookup and the check is
// "not running" and worth another try; a named one stays not found.
func TestDialTileReplacedReplica(t *testing.T) {
	t.Parallel()
	f := dockerfake.New()
	f.Details = map[string]docker.Detail{installspec.ProxyName: {}}
	w := newWorld(t, WithDocker(&hideFromGuard{f}))
	w.fake = f
	tl := w.tile(t, "api", true)
	f.Details["c-api"] = docker.Detail{Running: true, Networks: map[string]string{"n": "127.0.0.1"}}
	_, _, err := w.orch.DialTile(context.Background(), tl.ID, "", 80)
	var c errs.Conflict
	if !errors.As(err, &c) || err.Error() != "api is not running" || !(&s3.DialError{Err: err}).RetryableError() {
		t.Errorf("unnamed = %v, want a retryable api is not running", err)
	}
	if _, _, err := w.orch.DialTile(context.Background(), tl.ID, "c-api", 80); !errors.Is(err, errs.ErrNotFound) {
		t.Errorf("named = %v, want not found", err)
	}
}
