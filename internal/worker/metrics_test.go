package worker

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/wgapply"
)

// A node's sample carries each wg peer's counters and handshake.
func TestMetricsPeers(t *testing.T) {
	rec := &wgapply.Recorder{}
	rec.AddRx("K", 300)
	rec.SetTx("K", 200)
	rec.SetHandshake("K", time.Unix(1_000, 0))
	s := &Server{cfg: Config{HostRoot: t.TempDir(), Mesh: MeshConfig{WG: rec}}}
	m, err := s.Metrics(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if p := m.Peers["K"]; p.Rx != 300 || p.Tx != 200 || p.Handshake != 1_000 {
		t.Fatalf("peer = %+v", p)
	}
}

func write(t *testing.T, p, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A cgroup v2 dir and /proc files as the kernel writes them.
func TestMetricsParse(t *testing.T) {
	root := t.TempDir()
	cg := filepath.Join(root, "sys/fs/cgroup")
	dir := filepath.Join(cg, "system.slice", "docker-abc.scope")
	write(t, filepath.Join(dir, "cpu.stat"), "usage_usec 1500000\nuser_usec 1000000\nsystem_usec 500000\n")
	write(t, filepath.Join(dir, "memory.current"), "104857600\n")
	write(t, filepath.Join(dir, "memory.stat"), "anon 50000000\ninactive_file 4857600\nactive_file 1000\n")
	write(t, filepath.Join(dir, "io.stat"), "8:0 rbytes=1000 wbytes=2000 rios=1 wios=2\n8:16 rbytes=10 wbytes=20 rios=1 wios=1\n")
	write(t, filepath.Join(dir, "cgroup.procs"), "4242\n4243\n")
	write(t, filepath.Join(root, "proc/4242/net/dev"),
		"Inter-|   Receive |  Transmit\n face |bytes packets errs drop fifo frame compressed multicast|bytes\n"+
			"    lo:  999 1 0 0 0 0 0 0  999 1 0 0 0 0 0 0\n  eth0: 5000 10 0 0 0 0 0 0 7000 12 0 0 0 0 0 0\n")
	write(t, filepath.Join(root, "proc/stat"), "cpu  100 0 50 800 50 0 0 0 0 0\ncpu0 50 0 25 400 25 0 0 0 0 0\ncpu1 50 0 25 400 25 0 0 0 0 0\nintr 1\n")
	write(t, filepath.Join(root, "proc/meminfo"), "MemTotal:       2048 kB\nMemFree:         512 kB\nMemAvailable:   1024 kB\n")

	if got := containerCgroup(cg, "abc"); got != dir {
		t.Fatalf("cgroup dir = %q", got)
	}
	var s ContainerSample
	readCgroup(dir, &s)
	if s.CPUUsec != 1500000 || s.Mem != 100000000 || s.IORead != 1010 || s.IOWrite != 2020 {
		t.Fatalf("cgroup sample = %+v", s)
	}
	if rx, tx := netDev(readFile(filepath.Join(root, "proc/4242/net/dev"))); rx != 5000 || tx != 7000 {
		t.Fatalf("net = %d %d", rx, tx)
	}
	h := hostSample(root)
	if h.CPUTotal != 1000 || h.CPUIdle != 850 || h.CPUs != 2 || h.MemTotal != 2048<<10 || h.MemAvail != 1024<<10 {
		t.Fatalf("host = %+v", h)
	}
	if containerCgroup(cg, "nope") != "" {
		t.Fatal("missing container has a dir")
	}

	// In an LXC the cgroup root is the box's own and lxcfs's meminfo is the
	// reader's: memory comes from the root's memory.current minus page cache.
	write(t, filepath.Join(cg, "memory.current"), "1500000\n")
	write(t, filepath.Join(cg, "memory.max"), "max\n")
	write(t, filepath.Join(cg, "memory.stat"), "anon 400000\nfile 1000000\ninactive_file 600000\nactive_file 400000\nshmem 10000\n")
	if h := hostSample(root); h.MemTotal != 2048<<10 || h.MemAvail != 1024<<10 { // the cgroup says more, meminfo caps it
		t.Fatalf("lxc host = %+v", h)
	}
	write(t, filepath.Join(cg, "memory.max"), "1000000\n")
	if h := hostSample(root); h.MemTotal != 1000000 || h.MemAvail != 500000 {
		t.Fatalf("lxc host with a limit = %+v", h)
	}
}

// A container's network is read through the pid Docker reports: the panel
// container has its own pid namespace, so the host's cgroup.procs reads 0s.
func TestMetricsNetUsesDockerPid(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "sys/fs/cgroup/system.slice/docker-abc.scope")
	write(t, filepath.Join(root, "sys/fs/cgroup/cgroup.controllers"), "cpu io memory\n")
	write(t, filepath.Join(dir, "cgroup.procs"), "0\n0\n")
	write(t, filepath.Join(root, "proc/0/net/dev"), "  eth0: 1 1 0 0 0 0 0 0 1 1 0 0 0 0 0 0\n")
	write(t, filepath.Join(root, "proc/4242/net/dev"), "  eth0: 5000 10 0 0 0 0 0 0 7000 12 0 0 0 0 0 0\n")

	sd, err := os.MkdirTemp("", "wk")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sd) })
	sock := filepath.Join(sd, "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/containers/json", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `[{"Id":"abc","Names":["/app-1"],"Labels":{"stackr.managed":"true","stackr.tile":"t","stackr.role":"replica"}}]`)
	})
	mux.HandleFunc("/containers/abc/json", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"State":{"Pid":4242}}`)
	})
	docker := &http.Server{Handler: mux}
	go func() { _ = docker.Serve(ln) }()
	t.Cleanup(func() { _ = docker.Close() })

	s := &Server{cfg: Config{HostRoot: root, DockerSock: sock}}
	m, err := s.Metrics(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Containers) != 1 || m.Containers[0].NetRx != 5000 || m.Containers[0].NetTx != 7000 {
		t.Fatalf("containers = %+v", m.Containers)
	}
}

func writeTree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for p, c := range files {
		must(t, os.MkdirAll(filepath.Dir(filepath.Join(root, p)), 0o755))
		must(t, os.WriteFile(filepath.Join(root, p), []byte(c), 0o644))
	}
	return root
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// The kill counter is the cgroup's oom_kill (not oom_group_kill). Only a true
// cgroup v2 root reads vmstat; an LXC style root without the line, and a
// cgroup v1 root, report nothing.
func TestOOMKillsSources(t *testing.T) {
	const cg = "sys/fs/cgroup/"
	for name, c := range map[string]struct {
		files map[string]string
		want  int // -1 = nil
	}{
		"lxc":                      {map[string]string{cg + "cgroup.controllers": "memory", cg + "cgroup.events": "populated 1", cg + "memory.current": "1", cg + "memory.events": "low 0\noom 4\noom_kill 3\noom_group_kill 9\n", "proc/vmstat": "oom_kill 77\n"}, 3},
		"lxc no line":              {map[string]string{cg + "cgroup.controllers": "memory", cg + "cgroup.events": "populated 1", cg + "memory.current": "1", cg + "memory.events": "low 0\n", "proc/vmstat": "oom_kill 77\n"}, -1},
		"v2 root":                  {map[string]string{cg + "cgroup.controllers": "memory", "proc/vmstat": "nr_free_pages 1\noom_kill 7\n"}, 7},
		"v2 no line":               {map[string]string{cg + "cgroup.controllers": "memory", "proc/vmstat": "nr_free_pages 1\n"}, -1},
		"lxc no memory controller": {map[string]string{cg + "cgroup.controllers": "cpu", cg + "cgroup.events": "populated 1", "proc/vmstat": "oom_kill 77\n"}, -1},
		"v1":                       {map[string]string{"proc/vmstat": "oom_kill 7\n"}, -1},
	} {
		got := oomKills(writeTree(t, c.files))
		if (got == nil) != (c.want < 0) || (got != nil && int(*got) != c.want) {
			t.Errorf("%s: %v, want %d", name, got, c.want)
		}
	}
}

// In an LXC the cgroup root's memory.current is the whole box and its limit
// can be under MemTotal; a bare host has no memory.current and keeps meminfo.
func TestHostMem(t *testing.T) {
	const cg = "sys/fs/cgroup/"
	mi := "MemTotal: 1000 kB\nMemAvailable: 900 kB\n"
	for name, c := range map[string]struct {
		files       map[string]string
		total, free uint64
	}{
		"lxc": {map[string]string{"proc/meminfo": mi, cg + "memory.current": "600000", cg + "memory.max": "512000",
			cg + "memory.stat": "anon 1\nfile 250000\ninactive_file 120000\nactive_file 80000\nshmem 50000\n"}, 512000, 112000},
		"limit max, capped by meminfo": {map[string]string{"proc/meminfo": "MemTotal: 1000 kB\nMemAvailable: 100 kB\n", cg + "memory.current": "1000",
			cg + "memory.max": "max", cg + "memory.stat": "inactive_file 0\n"}, 1000 << 10, 100 << 10},
		"at the limit reads 1": {map[string]string{"proc/meminfo": mi, cg + "memory.current": "512000", cg + "memory.max": "512000",
			cg + "memory.stat": "anon 1\n"}, 512000, 1},
		"bare": {map[string]string{"proc/meminfo": mi}, 1000 << 10, 900 << 10},
	} {
		if total, avail := hostMem(writeTree(t, c.files)); total != c.total || avail != c.free {
			t.Errorf("%s: %d %d, want %d %d", name, total, avail, c.total, c.free)
		}
	}
}

// Facts carry the kill count and the memory, read under HostRoot.
func TestFactsReadUnderHostRoot(t *testing.T) {
	root := writeTree(t, map[string]string{"proc/meminfo": "MemTotal: 1000 kB\nMemAvailable: 900 kB\n",
		"sys/fs/cgroup/cgroup.controllers": "memory", "proc/vmstat": "oom_kill 4\n"})
	s := New(Config{StateDir: t.TempDir(), HostRoot: root, DockerSock: "/nonexistent"})
	t.Cleanup(s.Stop)
	f := s.Facts(context.Background())
	if f.OOMKills == nil || *f.OOMKills != 4 || f.MemBytes != 1000<<10 || f.MemFree != 900<<10 {
		t.Errorf("%v %d %d", f.OOMKills, f.MemBytes, f.MemFree)
	}
}
