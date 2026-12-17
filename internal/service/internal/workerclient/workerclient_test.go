package workerclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/FyrmForge/stackr/internal/worker"
)

type rec struct {
	mu    sync.Mutex
	calls []string
}

func (r *rec) Run(_ context.Context, _ []byte, name string, args ...string) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, name+" "+strings.Join(args, " "))
	return nil, nil
}

func TestClientRoundTrip(t *testing.T) {
	dir, _ := os.MkdirTemp("", "wc")
	defer func() { _ = os.RemoveAll(dir) }()
	sock := filepath.Join(dir, "d.sock")
	ln, _ := net.Listen("unix", sock)
	d := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"ServerVersion":"29.1","DockerRootDir":"`+dir+`"}`)
	})}
	go func() { _ = d.Serve(ln) }()
	defer func() { _ = d.Close() }()

	r := &rec{}
	ts := httptest.NewTLSServer(worker.New(worker.Config{DockerSock: sock, StateDir: t.TempDir(), Runner: r}).Handler())
	defer ts.Close()
	c := New(ts.Listener.Addr().String(), ts.Client().Transport.(*http.Transport).TLSClientConfig)
	ctx := context.Background()

	f, err := c.Facts(ctx)
	if err != nil || f.Docker != "29.1" {
		t.Fatalf("%+v %v", f, err)
	}
	if err := c.ApplyIPTables(ctx, "*nat\nCOMMIT\n"); err != nil {
		t.Fatal(err)
	}
	st := worker.State{Chains: "*filter\nCOMMIT\n"}
	if err := c.PutState(ctx, st); err != nil {
		t.Fatal(err)
	}
	got, err := c.GetState(ctx)
	if err != nil || got.Chains != st.Chains {
		t.Fatalf("%+v %v", got, err)
	}
	if err := c.Replay(ctx); err != nil {
		t.Fatal(err)
	}
	restores := 0 // the rest are the probes that look for a move's open door
	for _, c := range r.calls {
		if strings.HasPrefix(c, "iptables-restore") {
			restores++
		}
	}
	if restores != 2 {
		t.Fatalf("%v", r.calls)
	}
	if err := c.ApplyWG(ctx, []byte("{}")); err == nil || !strings.Contains(err.Error(), "501") {
		t.Fatalf("want 501, got %v", err)
	}
	if o := c.DockerOptions(); o.Host != "tcp://"+ts.Listener.Addr().String() || o.HTTPClient == nil {
		t.Fatalf("%+v", o)
	}
}

// A worker with the route answers (here: it does not run that install); one
// without it answers with Docker's 404 and no marker.
func TestClientConnectorRoute(t *testing.T) {
	dir, _ := os.MkdirTemp("", "wc")
	defer func() { _ = os.RemoveAll(dir) }()
	sock := filepath.Join(dir, "d.sock")
	ln, _ := net.Listen("unix", sock)
	d := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, `[]`) })}
	go func() { _ = d.Serve(ln) }()
	defer func() { _ = d.Close() }()
	const id = "11111111-2222-3333-4444-555555555555"

	ts := httptest.NewTLSServer(worker.New(worker.Config{DockerSock: sock, StateDir: t.TempDir()}).Handler())
	defer ts.Close()
	c := New(ts.Listener.Addr().String(), ts.Client().Transport.(*http.Transport).TLSClientConfig)
	if st, _, err := c.Connector(context.Background(), id, "GET", "/healthz", nil); err != ErrConnectorUnreachable || st != http.StatusNotFound {
		t.Fatalf("not hosted: %d %v", st, err)
	}

	old := httptest.NewTLSServer(http.NotFoundHandler())
	defer old.Close()
	oc := New(old.Listener.Addr().String(), old.Client().Transport.(*http.Transport).TLSClientConfig)
	if _, _, err := oc.Connector(context.Background(), id, "GET", "/healthz", nil); err != ErrConnectorRoute {
		t.Fatalf("old worker: %v", err)
	}
}

// An older worker has no listen route: the client says so, the caller falls back.
func TestClientConnectorListenOldWorker(t *testing.T) {
	old := httptest.NewTLSServer(http.NotFoundHandler())
	defer old.Close()
	c := New(old.Listener.Addr().String(), old.Client().Transport.(*http.Transport).TLSClientConfig)
	if _, err := c.ConnectorListen(context.Background(), "11111111-2222-3333-4444-555555555555"); err != ErrConnectorRoute {
		t.Fatalf("old worker: %v", err)
	}
	if _, err := c.ConnectorListen(context.Background(), "../x"); err == nil {
		t.Fatal("a bad id was sent")
	}
}

// A path with dot segments is never sent, and a redirect is never followed
// (a 307 would carry the method and body to another route).
func TestClientConnectorNoDetour(t *testing.T) {
	const id = "11111111-2222-3333-4444-555555555555"
	var hits []string
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits = append(hits, r.Method+" "+r.URL.Path)
		if strings.HasPrefix(r.URL.Path, worker.ConnectorRoute) {
			w.Header().Set(worker.ConnectorHeader, "1")
			http.Redirect(w, r, "/containers/create", http.StatusTemporaryRedirect)
		}
	}))
	defer ts.Close()
	c := New(ts.Listener.Addr().String(), ts.Client().Transport.(*http.Transport).TLSClientConfig)
	for _, p := range []string{"/../../containers/create", "/a/../b", "//x", "/x?y", "x"} {
		if _, _, err := c.Connector(context.Background(), id, "POST", p, []byte("{}")); err == nil {
			t.Errorf("%q was sent", p)
		}
	}
	if _, _, err := c.Connector(context.Background(), "../x", "POST", "/ok", nil); err == nil {
		t.Error("a bad id was sent")
	}
	if len(hits) != 0 {
		t.Fatalf("requests went out: %v", hits)
	}
	st, _, err := c.Connector(context.Background(), id, "POST", "/ok", []byte("{}"))
	if err != nil || st != http.StatusTemporaryRedirect || len(hits) != 1 {
		t.Fatalf("redirect: %d %v, hits %v", st, err, hits)
	}
}

func TestIsNotFoundReadsTheStatusNotTheText(t *testing.T) {
	t.Parallel()
	if !IsNotFound(fmt.Errorf("wrapped: %w", &StatusError{Code: http.StatusNotFound})) {
		t.Error("a wrapped 404 is not found")
	}
	if IsNotFound(&StatusError{Code: 500, msg: "worker 404 /x: 500"}) || IsNotFound(errors.New("404")) || IsNotFound(nil) {
		t.Error("only a 404 status counts")
	}
}
