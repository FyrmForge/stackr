package docker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/docker/docker/client"
)

// stubDocker puts a `docker` on PATH that runs script (a sh body).
func stubDocker(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func daemonAt(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, err := client.NewClientWithOpts(client.WithHost("tcp://"+srv.Listener.Addr().String()), client.WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatal(err)
	}
	return &Client{cli: c}
}

// The CLI has no record of the builder (its registry was lost), yet its
// buildkit container and state volume on the daemon still go.
func TestRemoveBuilderTakesDaemonObjects(t *testing.T) {
	stubDocker(t, `echo 'ERROR: no builder "x" found'; exit 1`)
	var mu sync.Mutex
	var deleted []string
	d := daemonAt(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			mu.Lock()
			deleted = append(deleted, r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:])
			mu.Unlock()
		}
		w.WriteHeader(http.StatusNoContent)
	})
	if err := d.RemoveBuilder(context.Background(), "stackr-builder-o1"); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(deleted, ",")
	if got != "buildx_buildkit_stackr-builder-o10,buildx_buildkit_stackr-builder-o10_state" {
		t.Errorf("deleted %s", got)
	}
}

// A hung `buildx stop` is killed at the timeout instead of holding buildsMu.
func TestBuildIdleStopIsBounded(t *testing.T) {
	stubDocker(t, `case "$2" in stop) sleep 20;; *) exit 1;; esac`)
	old := idleStopTimeout
	idleStopTimeout = 200 * time.Millisecond
	t.Cleanup(func() { idleStopTimeout = old })
	d := &Client{}
	start := time.Now()
	_, _ = d.Build(context.Background(), "b", t.TempDir(), "Dockerfile", "t", nil, nil, &strings.Builder{})
	if el := time.Since(start); el > 5*time.Second {
		t.Errorf("Build held up %v by a hung stop", el)
	}
	if !buildsMu.TryLock() {
		t.Fatal("buildsMu still held")
	}
	buildsMu.Unlock()
}

func TestBuildNetworkNoneOnlyWhenSet(t *testing.T) {
	for _, tc := range []struct {
		none bool
		want string
	}{{false, "no"}, {true, "yes"}} {
		out := filepath.Join(t.TempDir(), "args")
		stubDocker(t, `echo "$@" >> `+out+`; exit 1`)
		ctx := context.Background()
		if tc.none {
			ctx = WithNoNetwork(ctx)
		}
		_, _ = (&Client{}).Build(ctx, "b", t.TempDir(), "Dockerfile", "t", nil, nil, &strings.Builder{})
		b, _ := os.ReadFile(out)
		got := "no"
		if strings.Contains(string(b), "--network none") {
			got = "yes"
		}
		if got != tc.want {
			t.Errorf("none=%v: --network none = %s, args %q", tc.none, got, b)
		}
	}
}

func TestPruneSharesBuilderWithBuild(t *testing.T) {
	log := filepath.Join(t.TempDir(), "commands")
	t.Setenv("COMMANDS", log)
	stubDocker(t, `echo "$@" >> "$COMMANDS"
case "$2" in
  inspect) test "$3" = --bootstrap ;;
  prune) printf 'ID\tRECLAIMABLE\tSIZE\tLAST ACCESSED\nabc* \ttrue \t7MB\t8 days ago\nTotal: 7MB\n' ;;
esac`)
	d := daemonAt(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "missing") {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"State":{"Status":"exited"}}`))
	})
	ctx := t.Context()
	if _, _, err := d.BuildCachePrune(ctx, "missing", time.Hour); err != nil {
		t.Fatal(err)
	}
	finish := d.useBuilder(ctx, "busy")
	n, size, err := d.BuildCachePrune(ctx, "busy", time.Hour)
	before, _ := os.ReadFile(log)
	finish()
	after, _ := os.ReadFile(log)
	want := "buildx inspect --bootstrap busy\nbuildx prune --builder busy --force --filter until=1h0m0s\n"
	if err != nil || n != 1 || size != "7MB" || string(before) != want || string(after) != want+"buildx stop busy\n" {
		t.Fatalf("prune = %d, %q, %v, before = %q, after = %q", n, size, err, before, after)
	}
}
