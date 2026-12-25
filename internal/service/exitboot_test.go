package service

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/dockerfake"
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
