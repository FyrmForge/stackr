package dockerfake

import (
	"context"
	"errors"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
)

func TestVolumeDeviceAndFirstOptsWin(t *testing.T) {
	ctx, f := context.Background(), &Fake{}
	if found, dev, _ := f.VolumeDevice(ctx, "v"); found || dev != "" {
		t.Fatalf("missing: %v %q", found, dev)
	}
	_ = f.CreateVolume(ctx, "plain", "local", nil, nil)
	if found, dev, _ := f.VolumeDevice(ctx, "plain"); !found || dev != "" {
		t.Fatalf("plain: %v %q", found, dev)
	}
	_ = f.CreateVolume(ctx, "b", "local", docker.BindOpts("/mnt/d/b"), nil)
	_ = f.CreateVolume(ctx, "b", "local", docker.BindOpts("/mnt/other"), nil)
	if found, dev, _ := f.VolumeDevice(ctx, "b"); !found || dev != "/mnt/d/b" {
		t.Fatalf("bound: %v %q", found, dev)
	}
	if len(f.Created) != 3 || f.Created[2].Opts["device"] != "/mnt/other" {
		t.Fatalf("every call is recorded: %+v", f.Created)
	}
	_ = f.RemoveVolume(ctx, "b")
	if found, _, _ := f.VolumeDevice(ctx, "b"); found {
		t.Fatal("removed volume still found")
	}
}

// A failed Run or Create leaves no container and uses no scripted id.
func TestFailedRunLeavesNothing(t *testing.T) {
	ctx := context.Background()
	f := &Fake{ListRuns: true, RunIDs: []string{"a"}, Err: map[string]error{"Run": errors.New("boom")}}
	if id, err := f.Run(ctx, docker.ContainerSpec{Name: "n"}); err == nil || id != "" {
		t.Fatalf("run: %q %v", id, err)
	}
	if _, err := f.Inspect(ctx, "a"); !errors.Is(err, docker.ErrNotFound) {
		t.Errorf("inspect: %v", err)
	}
	if cs, _ := f.List(ctx, nil); len(cs) != 0 || len(f.RunIDs) != 1 {
		t.Errorf("listed %v, ids left %v", cs, f.RunIDs)
	}
}

// A name and an id are one container: removing by either hides both.
func TestRemoveByNameOrID(t *testing.T) {
	ctx := context.Background()
	for _, by := range []string{"id", "name"} {
		f := &Fake{
			Containers: []docker.Container{{ID: "c1", Name: "web"}},
			Details:    map[string]docker.Detail{"c1": {Image: "img"}},
		}
		if d, err := f.Inspect(ctx, "web"); err != nil || d.Image != "img" {
			t.Fatalf("inspect by name: %+v %v", d, err)
		}
		_ = f.StopRemove(ctx, map[string]string{"id": "c1", "name": "web"}[by])
		for _, q := range []string{"c1", "web"} {
			if _, err := f.Inspect(ctx, q); !errors.Is(err, docker.ErrNotFound) {
				t.Errorf("removed by %s, inspect %s: %v", by, q, err)
			}
		}
		if cs, _ := f.List(ctx, nil); len(cs) != 0 {
			t.Errorf("removed by %s, listed %v", by, cs)
		}
	}

	// Made by Run with ListRuns off: the name still resolves, and after removal too.
	f := &Fake{RunID: "c1"}
	if id, err := f.Run(ctx, docker.ContainerSpec{Name: "web"}); err != nil || id != "c1" {
		t.Fatalf("run: %q %v", id, err)
	}
	_ = f.StopRemove(ctx, "web")
	for _, q := range []string{"c1", "web"} {
		if _, err := f.Inspect(ctx, q); !errors.Is(err, docker.ErrNotFound) {
			t.Errorf("run with ListRuns off, removed by name, inspect %s: %v", q, err)
		}
	}
}
