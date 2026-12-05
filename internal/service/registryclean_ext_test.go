package service

import (
	"context"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/dockerfake"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// The registry sweep keeps the digest of an installed connector, whatever its
// age: the run loop recreates the container from it.
func TestRegistryInUseKeepsInstalledConnector(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	orch, err := New(Config{DataDir: t.TempDir(), SecretsKey: testKey, Conntrack: "/nonexistent"}, WithDocker(dockerfake.New()))
	must(t, err)
	t.Cleanup(func() { _ = orch.Close() })
	_, err = orch.extconn.Create(ctx, store.ConnectorInstall{ID: "11111111-1111-1111-1111-111111111111", Name: "demo", Label: "Demo",
		Image: "localhost:5000/system/x", Digest: "sha256:keepme", Manifest: "{}", NodeID: "n", Port: 8080, MemoryMB: 64, CPULimit: 0.5, Subnet: "10.208.9.8/29"})
	must(t, err)
	used, err := orch.registryInUse(ctx)
	must(t, err)
	if !used["sha256:keepme"] {
		t.Errorf("in use = %v", used)
	}
}

// The sweep keeps the digest an update in flight still needs for its rollback.
func TestRegistryInUseKeepsAnUpdatesOldDigest(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	orch, err := New(Config{DataDir: t.TempDir(), SecretsKey: testKey, Conntrack: "/nonexistent"}, WithDocker(dockerfake.New()))
	must(t, err)
	t.Cleanup(func() { _ = orch.Close() })
	done := orch.xinst.keep("sha256:old")
	used, err := orch.registryInUse(ctx)
	must(t, err)
	if !used["sha256:old"] {
		t.Errorf("in use during the update = %v", used)
	}
	done()
	if used, err = orch.registryInUse(ctx); err != nil || used["sha256:old"] {
		t.Errorf("in use after it = %v, %v", used, err)
	}
}
