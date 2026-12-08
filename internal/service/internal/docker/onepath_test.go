package docker_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Every container is created in docker/containers.go and every network join
// is in docker/networks.go, so the router's gate sees them all. Out of scope:
// the `docker run` calls of cmd/stackr-install and the buildx builder, which
// do not go through the Docker API client.
func TestContainerCreateAndNetworkConnectHaveOneHome(t *testing.T) {
	root := "../../../.."
	var bad []string
	for _, top := range []string{"internal", "cmd"} {
		_ = filepath.WalkDir(filepath.Join(root, top), func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return nil
			}
			b, _ := os.ReadFile(p)
			base := filepath.Base(p)
			dir := filepath.Base(filepath.Dir(p))
			if dir == "dockerfake" || dir == "fakehost" {
				return nil
			}
			if strings.Contains(string(b), "cli.ContainerCreate(") && !(dir == "docker" && base == "containers.go") {
				bad = append(bad, p+": ContainerCreate")
			}
			if strings.Contains(string(b), "cli.NetworkConnect(") && !(dir == "docker" && base == "networks.go") {
				bad = append(bad, p+": NetworkConnect")
			}
			return nil
		})
	}
	if len(bad) > 0 {
		t.Fatalf("create and connect belong in the docker package's containers.go and networks.go: %v", bad)
	}
}
