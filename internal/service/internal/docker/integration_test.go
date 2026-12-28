//go:build integration

// Integration tests against the local Docker daemon: make test-integration.
package docker

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/network"
)

const testImage = "alpine:3"

func newClient(t *testing.T) (*Client, context.Context) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)
	d, err := New()
	if err != nil {
		t.Fatal(err)
	}
	d.SetTool(testImage) // no cluster registry on a dev box or a runner
	if _, err := d.cli.Ping(ctx); err != nil {
		t.Skipf("no docker daemon: %v", err)
	}
	if _, err := d.cli.ImageInspect(ctx, testImage); err != nil {
		rc, err := d.cli.ImagePull(ctx, testImage, image.PullOptions{})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, rc)
		_ = rc.Close()
	}
	return d, ctx
}

func uniq(prefix string) string { return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano()) }

func TestContainerLifecycle(t *testing.T) {
	d, ctx := newClient(t)
	nets := []string{uniq("stkr-it-a"), uniq("stkr-it-b")}
	for _, n := range nets {
		if _, err := d.cli.NetworkCreate(ctx, n, network.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = d.cli.NetworkRemove(context.Background(), n) })
	}
	name := uniq("stkr-it")
	id, err := d.Run(ctx, ContainerSpec{
		Name:   name,
		Image:  testImage,
		Cmd:    []string{"sh", "-c", "echo hello; echo oops >&2; sleep 300"},
		Env:    []string{"FOO=bar"},
		Labels: map[string]string{"stkr.test": name},
		Networks: []NetAttach{
			{Name: nets[0], Aliases: []string{"web"}},
			{Name: nets[1]},
		},
		Restart:         "unless-stopped",
		CapAdd:          []string{"NET_ADMIN"},
		HealthCmd:       "true",
		HealthIntervalS: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.StopRemove(context.Background(), id) })

	det, err := d.Inspect(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if !det.Running || det.RestartCount != 0 || det.Name != name {
		t.Fatalf("inspect: %+v", det)
	}
	for _, n := range nets {
		if det.Networks[n] == "" {
			t.Errorf("no IP on %s: %v", n, det.Networks)
		}
	}
	if _, onBridge := det.Networks["bridge"]; onBridge {
		t.Error("joined the default bridge too")
	}

	list, err := d.List(ctx, map[string]string{"stkr.test": name})
	if err != nil || len(list) != 1 || list[0].ID != id || len(list[0].IPs) != 2 {
		t.Fatalf("list: %+v %v", list, err)
	}

	out, err := d.Exec(ctx, id, []string{"sh", "-c", "echo $FOO"})
	if err != nil || strings.TrimSpace(out) != "bar" {
		t.Fatalf("exec: %q %v", out, err)
	}
	_, err = d.Exec(ctx, id, []string{"sh", "-c", "echo nope >&2; exit 3"})
	if e, ok := IsExit(err); !ok || e.Code != 3 || e.Stderr != "nope" {
		t.Fatalf("exec exit: %v", err)
	}

	r, wait, err := d.ExecStream(ctx, id, []string{"cat"}, strings.NewReader("piped"))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(r)
	if err := wait(); err != nil || string(b) != "piped" {
		t.Fatalf("exec stream: %q %v", b, err)
	}

	logs, err := d.Logs(ctx, id, 10)
	if err != nil || !strings.Contains(logs, "hello") || !strings.Contains(logs, "oops") {
		t.Fatalf("logs: %q %v", logs, err)
	}
	ch, stop, err := d.StreamLogs(ctx, id, 10)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for len(seen) < 2 {
		select {
		case l := <-ch:
			if strings.HasSuffix(l, "hello") && strings.HasPrefix(l, "O ") {
				seen["O"] = true
			}
			if strings.HasSuffix(l, "oops") && strings.HasPrefix(l, "E ") {
				seen["E"] = true
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("stream logs: saw %v", seen)
		}
	}
	stop()
	for range ch { // drain: stop must close the channel
	}

	if err := d.Restart(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := d.Stop(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := d.StopRemove(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Inspect(ctx, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("inspect after remove: %v", err)
	}
}

func TestHostNetwork(t *testing.T) {
	d, ctx := newClient(t)
	id, err := d.Run(ctx, ContainerSpec{
		Name:        uniq("stkr-it-host"),
		Image:       testImage,
		Cmd:         []string{"sleep", "300"},
		HostNetwork: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.StopRemove(context.Background(), id) })
	det, err := d.Inspect(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := det.Networks["host"]; !ok {
		t.Fatalf("not on host network: %v", det.Networks)
	}
}

func TestNetworksAndVolumes(t *testing.T) {
	d, ctx := newClient(t)
	net := uniq("stkr-it-net")
	labels := map[string]string{"stkr.test": net}
	used, err := d.UsedSubnets(ctx)
	if err != nil {
		t.Fatal(err)
	}
	sub, ok := FirstFree(netip.MustParsePrefix("10.208.0.0/12"), used)
	if !ok {
		t.Skip("no free block in the cluster supernet")
	}
	for range 2 {
		if err := d.EnsureNetwork(ctx, net, sub, labels); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _ = d.RemoveNetwork(context.Background(), net) })
	if names, err := d.ListNetworks(ctx, labels); err != nil || len(names) != 1 || names[0] != net {
		t.Fatalf("list networks: %v %v", names, err)
	}

	id, err := d.Run(ctx, ContainerSpec{Name: uniq("stkr-it"), Image: testImage, Cmd: []string{"sleep", "300"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.StopRemove(context.Background(), id) })
	for range 2 {
		if err := d.Connect(ctx, net, id, []string{"svc"}, ""); err != nil {
			t.Fatal(err)
		}
	}
	if ip, cidr, err := d.MemberAddr(ctx, net, id); err != nil || ip == "" || cidr == "" {
		t.Fatalf("member addr: %q %q %v", ip, cidr, err)
	}
	if ids, err := d.NetworkMembers(ctx, net); err != nil || len(ids) != 1 || ids[0] != id {
		t.Fatalf("members: %v %v", ids, err)
	}
	// "svc." is absolute: a host search domain (the runners have one) must not be appended.
	if out, err := d.Exec(ctx, id, []string{"nslookup", "svc."}); err != nil {
		t.Fatalf("alias does not resolve: %q %v", out, err)
	}
	for range 2 {
		if err := d.Disconnect(ctx, net, id); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := d.RemoveNetwork(ctx, net); err != nil {
			t.Fatal(err)
		}
	}

	vol := uniq("stkr-it-vol")
	for range 2 {
		if err := d.CreateVolume(ctx, vol, "", nil, labels); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _ = d.RemoveVolume(context.Background(), vol) })
	vols, err := d.ListVolumes(ctx, labels)
	if err != nil || len(vols) != 1 || vols[0].Name != vol {
		t.Fatalf("list volumes: %+v %v", vols, err)
	}

	// Seed a file and a dotfile, tar it out, wipe-and-untar a changed volume
	// back, and check the originals are back and the stray is gone.
	if _, wait, err := d.volumeTool(ctx, vol, false,
		[]string{"sh", "-c", "echo a > /data/a; echo b > /data/.b"}, nil); err != nil {
		t.Fatal(err)
	} else if err := wait(); err != nil {
		t.Fatal(err)
	}
	var archive strings.Builder
	if err := d.TarVolume(ctx, vol, &archive, false); err != nil {
		t.Fatal(err)
	}
	if _, wait, err := d.volumeTool(ctx, vol, false, []string{"sh", "-c", "echo x > /data/stray"}, nil); err != nil {
		t.Fatal(err)
	} else if err := wait(); err != nil {
		t.Fatal(err)
	}
	if err := d.UntarVolume(ctx, vol, strings.NewReader(archive.String())); err != nil {
		t.Fatal(err)
	}
	out, wait, err := d.volumeTool(ctx, vol, true, []string{"sh", "-c", "cat /data/a /data/.b; ls /data"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(out)
	if err := wait(); err != nil || string(b) != "a\nb\na\n" {
		t.Fatalf("after untar: %q %v", b, err)
	}
	if _, wait, err := d.volumeTool(ctx, vol, true, []string{"sh", "-c", "exit 4"}, nil); err != nil {
		t.Fatal(err)
	} else if e, ok := IsExit(wait()); !ok || e.Code != 4 {
		t.Fatalf("tool exit: %v", e)
	}
	if info, err := d.InspectVolume(ctx, vol); err != nil || info.Name != vol ||
		len(info.UsedBy)+len(info.HeldBy) != 0 {
		t.Fatalf("inspect volume: %+v %v", info, err)
	}
	for range 2 {
		if err := d.RemoveVolume(ctx, vol); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.InspectVolume(ctx, vol); !errors.Is(err, ErrNotFound) {
		t.Fatalf("inspect removed volume: %v", err)
	}
}

func TestImages(t *testing.T) {
	d, ctx := newClient(t)
	var log strings.Builder

	// Pull a small public image by digest.
	dg, err := d.LocalDigest(ctx, testImage)
	if err != nil || !strings.HasPrefix(dg, "sha256:") {
		t.Fatalf("local digest: %q %v", dg, err)
	}
	if err := d.Pull(ctx, "alpine@"+dg, "", &log); err != nil {
		t.Fatalf("pull by digest: %v\n%s", err, log.String())
	}
	if err := d.Pull(ctx, "stackr-no-such-image-xyz:1", "", io.Discard); err == nil {
		t.Fatal("pull of a missing image succeeded")
	}

	// Build a hello Dockerfile.
	if exec.Command("docker", "buildx", "version").Run() != nil {
		t.Skip("no buildx")
	}
	dir := t.TempDir()
	df := "FROM " + testImage + "\nARG MSG\nRUN echo \"$MSG\" > /hello\n"
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(df), 0o600); err != nil {
		t.Fatal(err)
	}
	tag := uniq("stkr-it-img") + ":1"
	labels := map[string]string{"stkr.test": tag}
	id, err := d.Build(ctx, "default", dir, "Dockerfile", tag, map[string]string{"MSG": "hi"}, labels, &log)
	if err != nil || !strings.HasPrefix(id, "sha256:") {
		t.Fatalf("build: %q %v\n%s", id, err, log.String())
	}
	t.Cleanup(func() { _ = d.RemoveImage(context.Background(), id) })
	ims, err := d.ListImages(ctx, labels)
	if err != nil || len(ims) != 1 || ims[0].ID != id {
		t.Fatalf("list images: %+v %v", ims, err)
	}
	second := strings.TrimSuffix(tag, ":1") + ":2"
	if err := d.Tag(ctx, tag, second); err != nil {
		t.Fatal(err)
	}
	if removed, _, err := d.PruneImages(ctx, labels, []string{second}); err != nil || len(removed) != 0 {
		t.Fatalf("prune kept by tag: %v %v", removed, err)
	}
	removed, _, err := d.PruneImages(ctx, labels, nil)
	if err != nil || len(removed) != 1 {
		t.Fatalf("prune: %v %v", removed, err)
	}
	if ims, _ := d.ListImages(ctx, labels); len(ims) != 0 {
		t.Fatalf("still there: %+v", ims)
	}
}

// A file and a folder of one volume mount read-only at their own targets
// through subpaths: how a tile's config files reach it on any node.
func TestSubpathMounts(t *testing.T) {
	d, ctx := newClient(t)
	old := ToolImage
	ToolImage = testImage // no cluster registry on a dev box
	t.Cleanup(func() { ToolImage = old })
	vol := uniq("stkr-it-files")
	if err := d.CreateVolume(ctx, vol, "", nil, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.RemoveVolume(context.Background(), vol) })
	if _, wait, err := d.volumeTool(ctx, vol, false, []string{"sh", "-c",
		"mkdir -p /data/0 /data/1/sub; echo conf > /data/0/app.conf; echo deep > /data/1/sub/b.conf; echo other > /data/0/other"}, nil); err != nil {
		t.Fatal(err)
	} else if err := wait(); err != nil {
		t.Fatal(err)
	}
	id, err := d.Run(ctx, ContainerSpec{
		Name:  uniq("stkr-it-sub"),
		Image: testImage,
		Cmd:   []string{"sleep", "300"},
		Mounts: []Mount{
			{Volume: vol, Subpath: "0/app.conf", Target: "/etc/app.conf", ReadOnly: true},
			{Volume: vol, Subpath: "1", Target: "/etc/conf", ReadOnly: true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.StopRemove(context.Background(), id) })
	out, err := d.Exec(ctx, id, []string{"sh", "-c", "cat /etc/app.conf /etc/conf/sub/b.conf; ls /etc | grep -c '^other$'; true"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out, "conf\ndeep\n0") {
		t.Fatalf("mounts: %q", out)
	}
	if _, err := d.Exec(ctx, id, []string{"sh", "-c", "echo x > /etc/conf/new"}); err == nil {
		t.Fatal("a read-only subpath mount accepted a write")
	}
}

// A build step is a tenant's code. The registry once sat on the default
// bridge with no auth, next to the buildx builder; EnsureBuilder now puts the
// builder on a network of its own, so a RUN step cannot dial a container on
// the default bridge. The control builder, made the old way, shows the
// Dockerfile does reach it: without it BLOCKED could be any failure.
func TestBuilderCannotReachOtherContainers(t *testing.T) {
	d, ctx := newClient(t)
	if exec.Command("docker", "buildx", "version").Run() != nil {
		t.Skip("no buildx")
	}
	// Stands in for the registry: an unauthenticated listener on the default bridge.
	id, err := d.Run(ctx, ContainerSpec{
		Name: uniq("stkr-it-target"), Image: testImage,
		Cmd: []string{"sh", "-c", "while true; do printf 'HTTP/1.0 200 OK\\r\\n\\r\\nhi\\n' | nc -l -p 5000; done"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.StopRemove(context.Background(), id) })
	info, err := d.cli.ContainerInspect(ctx, id)
	br := info.NetworkSettings.Networks["bridge"]
	if err != nil || br == nil || br.IPAddress == "" {
		t.Fatalf("target address: %v", err)
	}
	dir := t.TempDir()
	df := "FROM " + testImage + "\nRUN if wget -T3 -q -O- http://" + br.IPAddress +
		":5000/ >/dev/null 2>&1; then echo REACHED-T''ARGET; else echo BLOCKED-T''ARGET; fi\n"
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(df), 0o600); err != nil {
		t.Fatal(err)
	}

	control := uniq("stkr-it-ctl")
	if out, err := exec.CommandContext(ctx, "docker", "buildx", "create", "--name", control, "--driver", "docker-container").CombinedOutput(); err != nil {
		t.Fatalf("control builder: %v: %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("docker", "buildx", "rm", control).Run() })
	var ctlLog strings.Builder
	cmd := exec.CommandContext(ctx, "docker", "buildx", "build", "--builder", control, "--progress=plain", "--no-cache", ".")
	cmd.Dir, cmd.Stdout, cmd.Stderr = dir, &ctlLog, &ctlLog
	if err := cmd.Run(); err != nil || !strings.Contains(ctlLog.String(), "REACHED-TARGET") {
		t.Fatalf("control: the default-bridge builder cannot reach the target, so the test proves nothing: %v\n%s", err, ctlLog.String())
	}

	name := uniq("stkr-it-bld")
	if err := d.EnsureBuilder(ctx, name, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = exec.Command("docker", "buildx", "rm", name).Run() })
	if err := d.EnsureBuilder(ctx, name, 0); err != nil { // idempotent
		t.Fatal(err)
	}
	var log strings.Builder
	tag := uniq("stkr-it-iso") + ":1"
	bid, err := d.Build(ctx, name, dir, "Dockerfile", tag, nil, nil, &log)
	if err != nil {
		t.Fatalf("build: %v\n%s", err, log.String())
	}
	t.Cleanup(func() { _ = d.RemoveImage(context.Background(), bid) })
	if strings.Contains(log.String(), "REACHED-TARGET") || !strings.Contains(log.String(), "BLOCKED-TARGET") {
		t.Fatalf("a build step reached a container on the default bridge:\n%s", log.String())
	}
	// Build stops the builder. Cleanup must wake it and stop it again.
	if _, _, err := d.BuildCachePrune(ctx, name, 7*24*time.Hour); err != nil {
		t.Fatal(err)
	}
	info, err = d.cli.ContainerInspect(ctx, "buildx_buildkit_"+name+"0")
	if err != nil || info.State.Running {
		t.Fatalf("expected a stopped builder after pruning, inspect error %v", err)
	}
}

// A builder made before the network existed is replaced on the next ensure.
func TestEnsureBuilderReplacesUnisolated(t *testing.T) {
	d, ctx := newClient(t)
	if exec.Command("docker", "buildx", "version").Run() != nil {
		t.Skip("no buildx")
	}
	name := uniq("stkr-it-old")
	if out, err := exec.CommandContext(ctx, "docker", "buildx", "create", "--name", name, "--driver", "docker-container").CombinedOutput(); err != nil {
		t.Fatalf("old builder: %v: %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("docker", "buildx", "rm", name).Run() })
	if err := d.EnsureBuilder(ctx, name, 0); err != nil {
		t.Fatal(err)
	}
	out, err := exec.CommandContext(ctx, "docker", "buildx", "inspect", name).Output()
	if err != nil || !strings.Contains(string(out), `network="`+BuilderNetwork+`"`) {
		t.Fatalf("builder not replaced: %v\n%s", err, out)
	}
}

// The wipe is UntarVolume of an empty archive (two zero blocks, gzipped): the
// tool's busybox tar must accept it, the volume must end up empty, and the
// volume object plus the owner and mode of its root must survive.
func TestWipeVolumeEmptyArchive(t *testing.T) {
	d, ctx := newClient(t)
	vol := uniq("stkr-it-wipe")
	if err := d.CreateVolume(ctx, vol, "", nil, map[string]string{"stkr.test": vol}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.RemoveVolume(context.Background(), vol) })
	sh := func(ro bool, script string) string {
		t.Helper()
		out, wait, err := d.volumeTool(ctx, vol, ro, []string{"sh", "-c", script}, nil)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(out)
		if err := wait(); err != nil {
			t.Fatalf("%s: %v %s", script, err, b)
		}
		return string(b)
	}
	sh(false, "mkdir -p /data/sub/deep && echo a > /data/a && echo b > /data/.hidden && echo c > /data/sub/deep/c && chown 1000:1000 /data && chmod 750 /data")

	var b bytes.Buffer
	zw := gzip.NewWriter(&b)
	_, _ = zw.Write(make([]byte, 1024))
	_ = zw.Close()
	if err := d.UntarVolume(ctx, vol, &b); err != nil {
		t.Fatal(err)
	}
	if got := sh(true, "ls -A /data | wc -l; stat -c '%u:%g %a' /data"); got != "0\n1000:1000 750\n" {
		t.Fatalf("after wipe: %q", got)
	}
	if _, err := d.InspectVolume(ctx, vol); err != nil {
		t.Fatalf("volume object gone: %v", err)
	}
}

// A tar that is stopped, or whose reader gives up, ends at once and leaves no
// container: the app may be paused until it returns.
func TestTarVolumeStops(t *testing.T) {
	d, ctx := newClient(t)
	vol := uniq("stkr-it-tarstop")
	if err := d.CreateVolume(ctx, vol, "", nil, map[string]string{"stkr.test": vol}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.RemoveVolume(context.Background(), vol) })
	_, wait, err := d.volumeTool(ctx, vol, false, []string{"sh", "-c", "dd if=/dev/urandom of=/data/big bs=1M count=1000 2>/dev/null"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := wait(); err != nil {
		t.Fatal(err)
	}
	stopped, full := errors.New("stopped"), errors.New("disk full")
	for name, want := range map[string]error{"cancelled": stopped, "reader failed": full} {
		t.Run(name, func(t *testing.T) {
			cctx, cancel := context.WithCancelCause(ctx)
			defer cancel(nil)
			var at time.Time
			err := d.TarVolume(cctx, vol, writerFunc(func(p []byte) (int, error) {
				if at.IsZero() {
					at = time.Now()
				}
				if want == full {
					return 0, full
				}
				cancel(stopped)
				return len(p), nil
			}), false)
			if !errors.Is(err, want) {
				t.Errorf("err = %v, want %v", err, want)
			}
			if took := time.Since(at); took > 5*time.Second {
				t.Errorf("ended %v after the stop", took)
			}
			out, err := exec.Command("docker", "ps", "-aq", "--filter", "volume="+vol).Output()
			if err != nil || len(bytes.TrimSpace(out)) > 0 {
				t.Errorf("containers left: %s %v", out, err)
			}
		})
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// The node shell's helper shares the host's pids, so its shell gets no hang up:
// closing the line leaves it alone. Removing the helper kills it with every job it
// started, and so does a helper that stops by itself, the net under a dead panel
// or a failed removal.
func TestRemovalKillsAHostShell(t *testing.T) {
	t.Run("removed", func(t *testing.T) { hostShellDies(t, "300", true) })
	t.Run("stops itself", func(t *testing.T) { hostShellDies(t, "8", false) })
}

func hostShellDies(t *testing.T, life string, remove bool) {
	t.Helper()
	d, ctx := newClient(t)
	name := uniq("stkr-it-shell")
	if _, err := d.Run(ctx, ContainerSpec{Name: name, Image: testImage, Cmd: []string{"sh", "-c", "sleep " + life + "; true"},
		Privileged: true, PidHost: true, DisableNetwork: true}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.StopRemove(WithForceRemoval(context.Background()), name) })
	conn, _, _, err := d.ExecTTY(WithoutHangUp(ctx), name, []string{"nsenter", "-t", "1", "-m", "-u", "-i", "-n", "--",
		"/bin/sh", "-c", `sleep 301 & a=$!; nohup setsid sleep 302 >/dev/null 2>&1 & echo "pids $$ $a $! end"; wait`})
	if err != nil {
		t.Fatal(err)
	}
	var pids [3]int
	out, b := "", make([]byte, 256)
	for !strings.Contains(out, "end") {
		n, err := conn.Read(b)
		if out += string(b[:n]); err != nil {
			t.Fatalf("read %q: %v", out, err)
		}
	}
	if _, err := fmt.Sscanf(out[strings.Index(out, "pids"):], "pids %d %d %d", &pids[0], &pids[1], &pids[2]); err != nil {
		t.Fatalf("%q: %v", out, err)
	}
	alive := func() (n int) {
		for _, p := range pids {
			if st, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", p)); err == nil && !strings.Contains(string(st), ") Z ") {
				n++
			}
		}
		return n
	}
	_ = conn.Close()
	time.Sleep(2 * time.Second)
	if n := alive(); n != 3 {
		t.Errorf("%d of 3 processes left after the close, want all: something was signalled", n)
	}
	if remove {
		if err := d.StopRemove(WithForceRemoval(ctx), name); err != nil {
			t.Fatal(err)
		}
	} else {
		waited, errc := d.cli.ContainerWait(ctx, name, container.WaitConditionNotRunning)
		select {
		case <-waited:
		case err := <-errc:
			t.Fatal(err)
		}
	}
	for end := time.Now().Add(5 * time.Second); alive() > 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%d of 3 processes outlived the helper", alive())
		}
	}
}
