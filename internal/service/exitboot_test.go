package service

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/dockerfake"
	"github.com/FyrmForge/stackr/internal/service/internal/vip"
	"github.com/FyrmForge/stackr/internal/wgapply"
	"github.com/FyrmForge/stackr/internal/worker"
)

type quietRunner struct{}

func (quietRunner) Run(context.Context, []byte, string, ...string) ([]byte, error) { return nil, nil }

// Only the controller, and a saved mesh that holds: a boot applies, which
// lifts the block, and the empty spec leaves nothing saved.
func TestMeshBootLoneControllerAppliesSaved(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	rec := &wgapply.Recorder{}
	boot := func(cfg Config, opts ...Option) *Orchestrator {
		t.Helper()
		cfg.DataDir, cfg.SecretsKey, cfg.Conntrack = dir, testKey, dir+"/nf_conntrack"
		o, err := New(cfg, append([]Option{WithDocker(dockerfake.New()), WithVIP(vipStub{}),
			WithHostInterfaces(func() []worker.Iface { return nil }),
			WithProxy(func(context.Context, json.RawMessage) error { return nil })}, opts...)...)
		must(t, err)
		return o
	}
	must(t, boot(Config{}).Close())

	state := filepath.Join(dir, "keys")
	spec := worker.MeshSpec{Hold: true, Ladders: []worker.LadderSpec{{}}}
	spec.Ladders[0].Subject.Sources = []string{"10.208.7.0/24"}
	spec.Ladders[0].Subject.PrefBase = 10014
	b, err := json.Marshal(spec)
	must(t, err)
	must(t, os.MkdirAll(state, 0o700))
	must(t, os.WriteFile(filepath.Join(state, worker.MeshFile), b, 0o600))

	o := boot(Config{MeshWG: rec, MeshRunner: quietRunner{}}, withoutHostBoot())
	t.Cleanup(func() { _ = o.Close() })
	for range 500 {
		if has, err := worker.HasSavedMesh(state); err == nil && !has {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the saved mesh was never applied over")
}

// Every rebuild of the controller's chains empties the exit rules in them:
// they go back at once, not at the next 30 s round.
func TestControllerRebuildPutsExitRulesBack(t *testing.T) {
	t.Parallel()
	var calls []string
	var fail error
	tb := vip.New()
	tb.Restore = func(context.Context, string) error { calls = append(calls, "restore"); return fail }
	tb.Exec = func(context.Context, ...string) error { return nil }
	tb.Read = func(context.Context, ...string) (string, error) { return "", nil }
	exitsAfterRestore(tb, func(context.Context) error {
		calls = append(calls, "exits")
		return errors.New("busy") // left to the 30 s loop: the rebuild itself is good
	})
	must(t, tb.Rebuild(context.Background(), nil, vip.Base{}))
	if !slices.Equal(calls, []string{"restore", "exits"}) {
		t.Fatalf("calls = %v", calls)
	}
	calls, fail = nil, errors.New("no iptables")
	if err := tb.Rebuild(context.Background(), nil, vip.Base{}); err == nil || !slices.Equal(calls, []string{"restore"}) {
		t.Fatalf("a failed rebuild: %v, calls = %v", err, calls)
	}
}
