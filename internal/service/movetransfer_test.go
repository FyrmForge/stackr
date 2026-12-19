package service

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"slices"
	"sync"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/dockerfake"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/volume"
)

type moveStorageDocker struct {
	*dockerfake.Fake
	mu        sync.Mutex
	volumes   map[string]docker.VolumeInfo
	removeErr map[string]error
	onRemove  func(string)
}

func (d *moveStorageDocker) CreateVolume(ctx context.Context, name, driver string, opts, labels map[string]string) error {
	if err := d.Fake.CreateVolume(ctx, name, driver, opts, labels); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, exists := d.volumes[name]; !exists {
		d.volumes[name] = docker.VolumeInfo{Name: name, Driver: driver, Options: opts, Labels: labels, Created: "new"}
	}
	return nil
}

func (d *moveStorageDocker) InspectVolume(_ context.Context, name string) (docker.VolumeInfo, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if info, ok := d.volumes[name]; ok {
		return info, nil
	}
	return docker.VolumeInfo{}, docker.ErrNotFound
}

func (d *moveStorageDocker) RemoveVolume(ctx context.Context, name string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.removeErr[name]; err != nil {
		return err
	}
	if err := d.Fake.RemoveVolume(ctx, name); err != nil {
		return err
	}
	delete(d.volumes, name)
	if d.onRemove != nil {
		d.onRemove(name)
	}
	return nil
}

func (d *moveStorageDocker) RemoveImage(ctx context.Context, ref string) error {
	if err := d.Fake.RemoveImage(ctx, ref); err != nil {
		return err
	}
	d.Fake.Locked(func() {
		d.Fake.Images = slices.DeleteFunc(d.Fake.Images, func(im docker.Image) bool { return im.ID == ref })
	})
	return nil
}

func (d *moveStorageDocker) ListVolumes(_ context.Context, labels map[string]string) ([]docker.VolumeInfo, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []docker.VolumeInfo
	for _, v := range d.volumes {
		match := true
		for k, value := range labels {
			match = match && v.Labels[k] == value
		}
		if match {
			out = append(out, v)
		}
	}
	return out, nil
}

func TestMoveBackupRestoresExactArchiveOnTargetWithoutStartingWorkloads(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newTwoNodes(t)
	o := n.orch
	v, _, err := o.volumes.Declare(ctx, volume.Scope{Kind: "env", ID: n.dev.ID}, "data", nil)
	must(t, err)
	dest, err := o.localDest(ctx)
	must(t, err)
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	const body = "data from node A"
	must(t, tw.WriteHeader(&tar.Header{Name: "data.txt", Mode: 0o600, Size: int64(len(body))}))
	_, err = io.WriteString(tw, body)
	must(t, err)
	must(t, tw.Close())
	must(t, gz.Close())
	n.ctlFake.TarOut = archive.Bytes()
	source := &moveStorageDocker{Fake: n.ctlFake, volumes: map[string]docker.VolumeInfo{
		v.Name: {Name: v.Name, Driver: "local", Labels: map[string]string{"stackr.volume": v.ID}, SizeBytes: int64(len(body))},
	}}
	target := &moveStorageDocker{Fake: n.wFake, volumes: map[string]docker.VolumeInfo{}}
	router := o.docker.(*DockerRouter)
	router.Set(n.ctl.ID, source)
	router.Set("w1", target)

	const moveID = "move-one"
	run, err := o.backupMoveVolume(ctx, moveID, n.dev.ID, n.ctl.ID, v.ID, dest.ID, io.Discard)
	must(t, err)
	if err := o.restoreMoveVolume(ctx, "another-move", n.dev.ID, "w1", v.ID, run.ID, dest.ID, io.Discard, nil); err == nil {
		t.Fatal("another move's backup was accepted")
	}
	if _, err := target.InspectVolume(ctx, v.Name); err == nil {
		t.Fatal("the failed archive check created a target volume")
	}
	must(t, o.restoreMoveVolume(ctx, moveID, n.dev.ID, "w1", v.ID, run.ID, dest.ID, io.Discard, nil))
	if !bytes.Equal(n.wFake.Untarred, archive.Bytes()) || len(n.ctlFake.Untarred) != 0 {
		t.Fatalf("restore landed on wrong node or changed archive bytes: source %v, target %v", callNames(n.ctlFake), callNames(n.wFake))
	}
	if !sawCall(n.ctlFake, "TarVolume("+v.Name+")") || sawCall(n.wFake, "TarVolume(") || sawCall(n.wFake, "Start(") || sawCall(n.wFake, "Run(") {
		t.Fatalf("unexpected move transfer work: source %v, target %v", callNames(n.ctlFake), callNames(n.wFake))
	}
	stored, err := o.volumes.Get(ctx, v.ID)
	must(t, err)
	current, err := o.envNode(ctx, n.dev.ID)
	must(t, err)
	if current != n.ctl.ID || stored.NodeID != v.NodeID {
		t.Fatalf("restore changed placement: environment %s, volume node %s", current, stored.NodeID)
	}
	if err := o.restoreMoveVolume(ctx, moveID, n.dev.ID, "w1", v.ID, run.ID, dest.ID, io.Discard, nil); err == nil {
		t.Fatal("a second restore was allowed to overwrite the existing target")
	}
}

func TestMoveBackupRefusesAnActiveSource(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newTwoNodes(t)
	o := n.orch
	v, _, err := o.volumes.Declare(ctx, volume.Scope{Kind: "env", ID: n.dev.ID}, "data", nil)
	must(t, err)
	dest, err := o.localDest(ctx)
	must(t, err)
	source := dockerfake.New()
	source.Volumes = []docker.VolumeInfo{{Name: v.Name, Driver: "local", Labels: map[string]string{"stackr.volume": v.ID}}}
	source.Containers = []docker.Container{{Name: "active-run", State: "running", Labels: map[string]string{tile.LabelTile: n.devT.ID, tile.LabelRole: "run"}}}
	o.docker.(*DockerRouter).Set(n.ctl.ID, source)
	if _, err := o.backupMoveVolume(ctx, "move-one", n.dev.ID, n.ctl.ID, v.ID, dest.ID, io.Discard); err == nil {
		t.Fatal("backup was accepted with a running job container on the source")
	}
	if sawCall(source, "TarVolume(") {
		t.Fatalf("backup read a volume with an active source: %v", callNames(source))
	}
}
