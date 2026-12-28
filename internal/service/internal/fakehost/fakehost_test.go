package fakehost

import (
	"context"
	"errors"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/installspec"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
)

func TestStateSurvivesReload(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	d, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.EnsureNetwork(ctx, "env-a", netip.Prefix{}, nil); !errors.Is(err, docker.ErrNeedsSubnet) {
		t.Fatalf("no subnet: %v", err)
	}
	if err := d.EnsureNetwork(ctx, "env-a", netip.MustParsePrefix("10.213.0.0/24"), nil); err != nil {
		t.Fatal(err)
	}
	if err := d.EnsureNetwork(ctx, "env-b", netip.MustParsePrefix("10.213.0.0/24"), nil); !errors.Is(err, docker.ErrSubnetTaken) {
		t.Fatalf("taken subnet: %v", err)
	}
	if used, err := d.UsedSubnets(ctx); err != nil || len(used) != 1 || used[0].String() != "10.213.0.0/24" {
		t.Fatalf("used = %v, %v", used, err)
	}
	id, err := d.Run(ctx, docker.ContainerSpec{Name: "web", Image: "nginx", Networks: []docker.NetAttach{{Name: "env-a"}}})
	if err != nil {
		t.Fatal(err)
	}

	d, err = New(dir) // what hamr dev's restart does
	if err != nil {
		t.Fatal(err)
	}
	det, err := d.Inspect(ctx, "web")
	if err != nil || det.ID != id || !det.Running || det.Networks["env-a"] != "10.213.0.128" {
		t.Fatalf("after reload: %+v %v", det, err)
	}
	if _, err := d.Inspect(ctx, installspec.ProxyName); err != nil {
		t.Fatalf("the proxy stand-in is missing: %v", err)
	}
}

func TestRunExitsAndWaitReturns(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "chaos.json"), []byte(`{"stream_line_ms": 5, "run_fail_rate": 1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	d, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	id, err := d.Run(ctx, docker.ContainerSpec{Name: "job", Labels: map[string]string{"stackr.role": "run"}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if code, err := d.Wait(ctx, id); code != 1 || err != nil {
		t.Fatalf("Wait = %d, %v; want 1 (run_fail_rate 1)", code, err)
	}
}

func TestBlipFailsThenRecovers(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	d, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "chaos.json")
	if err := os.WriteFile(p, []byte(`{"blip_seconds": 60}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := d.List(ctx, nil); !errors.Is(err, errDown) {
		t.Fatalf("during the blip: %v", err)
	}
	old := time.Now().Add(-2 * time.Minute) // the blip was saved two minutes ago
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
	if _, err := d.List(ctx, nil); err != nil {
		t.Fatalf("after the blip: %v", err)
	}
}

func TestPinnedDigestsStayApart(t *testing.T) {
	ctx := context.Background()
	d, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a, b := "nginx@sha256:aaaa", "nginx@sha256:bbbb"
	for _, ref := range []string{a, b} {
		if err := d.Pull(ctx, ref, "", io.Discard); err != nil {
			t.Fatal(err)
		}
	}
	for _, ref := range []string{a, b} {
		if _, err := d.LocalDigest(ctx, ref); err != nil {
			t.Fatalf("%s after pulling both: %v", ref, err)
		}
	}
}

func TestVolumeDeviceAndFirstOptsWin(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	d, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	if found, dev, err := d.VolumeDevice(ctx, "v"); err != nil || found || dev != "" {
		t.Fatalf("missing: %v %q %v", found, dev, err)
	}
	if err := d.CreateVolume(ctx, "plain", "local", nil, nil); err != nil {
		t.Fatal(err)
	}
	if found, dev, _ := d.VolumeDevice(ctx, "plain"); !found || dev != "" {
		t.Fatalf("plain: %v %q", found, dev)
	}
	if err := d.CreateVolume(ctx, "b", "local", docker.BindOpts("/mnt/d/b"), nil); err != nil {
		t.Fatal(err)
	}
	if err := d.CreateVolume(ctx, "b", "local", docker.BindOpts("/mnt/other"), nil); err != nil {
		t.Fatal(err)
	}
	if found, dev, _ := d.VolumeDevice(ctx, "b"); !found || dev != "/mnt/d/b" {
		t.Fatalf("bound: %v %q", found, dev)
	}
	d, err = New(dir) // survives a reload
	if err != nil {
		t.Fatal(err)
	}
	if _, dev, _ := d.VolumeDevice(ctx, "b"); dev != "/mnt/d/b" {
		t.Fatalf("after reload: %q", dev)
	}
}

func TestAssignHonoursIPRange(t *testing.T) {
	ctx := context.Background()
	d, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sub := netip.MustParsePrefix("10.213.0.0/24")
	if err := d.EnsureNetwork(ctx, "env-a", sub, nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := d.ListNetworks(ctx, map[string]string{docker.LabelLayout: "2"}); len(got) != 1 {
		t.Fatalf("layout label missing: %v", got)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	rng := docker.OpenRange(sub)
	for range 64 {
		ip, err := d.assign(d.st.Networks["env-a"])
		if err != nil || !rng.Contains(netip.MustParseAddr(ip)) {
			t.Fatalf("assign = %s, %v; want inside %s", ip, err, rng)
		}
		d.st.Containers[ip] = &ctr{Nets: map[string]string{"env-a": ip}}
	}
	if ip, err := d.assign(d.st.Networks["env-a"]); err == nil {
		t.Fatalf("range should be full, got %s", ip)
	}
}

// A resume reads from its time: a viewer that has everything up to a time
// gets nothing printed before it, and the same read without one gets all of it.
func TestStreamLogsHonoursSince(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	d, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	id, err := d.Run(ctx, docker.ContainerSpec{Name: "job", Labels: map[string]string{"stackr.role": "run"}})
	if err != nil {
		t.Fatal(err)
	}
	read := func(ctx context.Context) []string {
		lines, stop, err := d.StreamLogs(ctx, id, -1)
		if err != nil {
			t.Fatal(err)
		}
		defer stop()
		var got []string
		for l := range lines {
			got = append(got, l)
		}
		return got
	}
	all := read(ctx)
	if len(all) == 0 {
		t.Fatal("no lines without a since time")
	}
	if got := read(docker.WithLogsSince(ctx, time.Now().Add(time.Hour))); len(got) != 0 {
		t.Errorf("since in the future: got %d lines, want none", len(got))
	}
	if got := read(docker.WithLogsSince(ctx, time.Now().Add(-time.Hour))); len(got) != len(all) {
		t.Errorf("since an hour back: got %d lines, want all %d", len(got), len(all))
	}
	// the daemon's since is inclusive: the viewer skips what it already has
	at, err := time.Parse(time.RFC3339Nano, strings.Fields(all[0])[1])
	if err != nil {
		t.Fatal(err)
	}
	if got := read(docker.WithLogsSince(ctx, at)); len(got) == 0 || got[0] != all[0] {
		t.Errorf("since the first line's own time: got %v, want it included", got)
	}
}
