package service

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/domain"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/node"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
	"github.com/FyrmForge/stackr/internal/worker"
)

// A command edit on a controller tile while a worker with a site is offline:
// each edit is saved and queues its redeploy.
func TestUpdateTileWithAWorkerOffline(t *testing.T) {
	t.Parallel()
	r := newWrig(t, "127.0.0.1:1")
	w, ctx := r.w, context.Background()
	web := w.tile(t, "web", true)
	for host, id := range map[string]string{"api.example.com": r.tile.ID, "web.example.com": web.ID} {
		must(t, w.st.Domains.Create(ctx, store.Domain{ID: uuid.NewString(), TileID: id, Host: host, ContainerPort: 80, CreatedAt: time.Now()}))
	}
	n, err := w.st.Nodes.Get(ctx, "w1")
	must(t, err)
	n.Status = node.StatusOffline
	must(t, w.st.Nodes.Update(ctx, n))
	w.orch.docker.(*DockerRouter).Remove("w1") // as the refresh does
	for _, cmd := range []string{"one", "two"} {
		_, j, err := w.orch.UpdateTile(ctx, web.ID, func(tl *Tile) error { tl.Command = cmd; return nil })
		got, gerr := w.st.Tiles.Get(ctx, web.ID)
		must(t, gerr)
		if got.Command != cmd {
			t.Errorf("%s: row has %q", cmd, got.Command)
		}
		if err != nil || j == nil {
			t.Fatalf("%s: job %v, err %v", cmd, j, err)
		}
		w.wait(t, j.ID)
	}
	// The build from memory is no failure to the wiring either, and is retried.
	if _, err := w.orch.proxyConfigs(ctx); err != nil {
		t.Errorf("proxyConfigs: %v", err)
	}
	runs := w.orch.sync.Runs()
	must(t, w.orch.sync.Retry(ctx))
	if w.orch.sync.Runs() <= runs {
		t.Error("no retry while the worker is away")
	}
}

// A push that fails does not leave the saved edit half applied: the redeploy is
// still queued, and the push error is still the one returned.
func TestUpdateTileRunsEveryEffect(t *testing.T) {
	t.Parallel()
	w := newWorld(t, withSetup(func(o *Orchestrator) {
		o.sync = &domain.Syncer{
			BuildAll: func(context.Context) (map[string]json.RawMessage, error) {
				return nil, &NodeDownError{Name: "w1"}
			},
			PushNode: func(context.Context, string, json.RawMessage) error { return nil },
		}
	}))
	ctx := context.Background()
	web := w.tile(t, "web", true)
	_, j, err := w.orch.UpdateTile(ctx, web.ID, func(tl *Tile) error { tl.Command = "one"; return nil })
	got, gerr := w.st.Tiles.Get(ctx, web.ID)
	must(t, gerr)
	var down *NodeDownError
	if got.Command != "one" || j == nil || !errors.As(err, &down) {
		t.Fatalf("row %q, job %v, err %v", got.Command, j, err)
	}
	w.wait(t, j.ID)
}

// A worker that comes back is sent a fresh build, never the config its lane
// held from before.
func TestSyncWorkerBackGetsAFreshBuild(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	cfg, away := "", true // "" = no node yet: the boot's own sync makes no lane
	var sent []string
	o := newClusterPanel(t, withSetup(func(o *Orchestrator) {
		o.sync = &domain.Syncer{
			BuildAll: func(context.Context) (map[string]json.RawMessage, error) {
				mu.Lock()
				defer mu.Unlock()
				if cfg == "" {
					return nil, nil
				}
				return map[string]json.RawMessage{"w1": json.RawMessage(cfg)}, nil
			},
			PushNode: func(_ context.Context, _ string, c json.RawMessage) error {
				mu.Lock()
				defer mu.Unlock()
				if away {
					return errors.New("away")
				}
				sent = append(sent, string(c))
				return nil
			},
			Soft: func(string) bool { return true },
		}
	}))
	ctx := context.Background()
	must(t, o.sync.Sync(ctx)) // waits for a boot sync under way
	mu.Lock()
	cfg = `"old"`
	mu.Unlock()
	must(t, o.sync.Sync(ctx))
	for o.sync.Nodes()[0].Err == nil { // the lane holds "old" and is retrying it
		time.Sleep(time.Millisecond)
	}
	mu.Lock()
	cfg, away = `"new"`, false
	mu.Unlock()
	workerNodeWith(t, o, "w1", node.StatusOffline, worker.Config{})
	must(t, o.refreshNodeClients(ctx))
	for range 500 {
		mu.Lock()
		got := slices.Clone(sent)
		mu.Unlock()
		if len(got) > 0 {
			o.trustAsync.Wait()
			mu.Lock()
			defer mu.Unlock()
			if strings.Join(sent, " ") != `"new"` {
				t.Fatalf("sent %v", sent)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("nothing was pushed to the worker that came back")
}

// Only a call that never reached the worker says it is unreachable; its own
// error answer does not.
func TestOfflineWorkerTypedOnlyWhenNotReached(t *testing.T) {
	t.Parallel()
	unreachable := func(err error) bool {
		var u interface {
			error
			NodeUnreachable() bool
		}
		return errors.As(err, &u)
	}
	o := newClusterPanel(t)
	ctx := context.Background()
	_, srv, _ := workerNodeWrap(t, o, "w1", node.StatusOnline, worker.Config{}, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/containers/json") {
				http.Error(w, `{"message":"broken"}`, http.StatusInternalServerError)
				return
			}
			h.ServeHTTP(w, r)
		})
	})
	must(t, o.refreshNodeClients(ctx))
	_, err := o.docker.List(WithNode(ctx, "w1"), nil)
	if err == nil || unreachable(err) {
		t.Fatalf("an answer of the worker: %v", err)
	}
	srv.CloseClientConnections()
	must(t, srv.Listener.Close())
	_, err = o.docker.List(WithNode(ctx, "w1"), nil)
	if !unreachable(err) {
		t.Fatalf("a dead worker: %v", err)
	}
}

// A dial that times out reads as a deadline to the Docker SDK: it is still a
// node that was not reached, unless the caller's own ctx ran out.
func TestOfflineWorkerDialTimeout(t *testing.T) {
	t.Parallel()
	d, err := docker.NewRemote("tcp://10.0.0.1:7443", &http.Client{Transport: &http.Transport{
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			return nil, &net.OpError{Op: "dial", Net: "tcp", Err: context.DeadlineExceeded}
		},
	}})
	must(t, err)
	var nu *NodeUnreachableError
	if _, err = (workerDocker{d}).List(context.Background(), nil); !errors.As(err, &nu) || !DockerUnreachable(err) {
		t.Fatalf("a dial timeout: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err = (workerDocker{d}).List(ctx, nil); errors.As(err, &nu) {
		t.Fatalf("the caller gave up: %v", err)
	}
}

// hungTransport takes the request and never answers.
type hungTransport struct{}

func (hungTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	<-r.Context().Done()
	return nil, r.Context().Err()
}

// A listing that never answers is a node not reached after 30 s, while the
// caller's own context still runs. A caller that gives up first is not.
func TestOfflineWorkerHungListing(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		d, err := docker.NewRemote("tcp://10.0.0.1:7443", &http.Client{Transport: hungTransport{}})
		must(t, err)
		var nu *NodeUnreachableError
		ctx, cancel := context.WithTimeout(context.Background(), domain.Timeout)
		defer cancel()
		start := time.Now()
		_, err = (workerDocker{d}).List(ctx, nil)
		if !errors.As(err, &nu) || time.Since(start) != 30*time.Second {
			t.Fatalf("a listing that hangs: %v after %v", err, time.Since(start))
		}
		ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err = (workerDocker{d}).List(ctx, nil); errors.As(err, &nu) {
			t.Fatalf("the caller gave up: %v", err)
		}
	})
}
