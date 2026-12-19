package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/installspec"
)

func TestDecide(t *testing.T) {
	for _, c := range []struct {
		cur, want string
		mv        move
	}{
		{"0.8.1", "0.8.1", stay},
		{"0.8.2-dev.1", "0.8.2-dev.1", stay},
		{"0.8.1", "0.8.2", up},
		{"0.8.1", "0.10.0", up},
		{"0.8.1", "0.8.2-dev.1", up},       // dev over a release
		{"0.8.2-dev.1", "0.8.2-dev.2", up}, // dev over dev
		{"0.8.2-dev.1", "0.8.2", up},       // the release over its dev builds
		{"", "0.8.1", up},                  // a panel image that is not a release
		{"0.8.2-dev.1", "0.8.1", down},
		{"0.9.0", "0.8.5", down},
		{"0.8.2", "0.8.2-dev.3", down},
	} {
		if got := decide(c.cur, c.want); got != c.mv {
			t.Errorf("decide(%q, %q) = %d, want %d", c.cur, c.want, got, c.mv)
		}
	}
}

// The order is the contract: archive before anything changes, the panel
// after the proxy and registry, the workers only after the health check.
func TestUpgradeStepOrder(t *testing.T) {
	fakeDocker(t, "stackr-proxy", false)
	in := installspec.Input{Root: "x.io", PanelHost: "p.x.io", HTTPPort: "80", DataDir: "/data", Bind: "172.17.0.1"}
	var out bytes.Buffer
	steps := (runner{dry: true, out: &out}).upgradeSteps(in, "old", "0.8.2", true)
	var names []string
	for _, s := range steps {
		names = append(names, s.name)
	}
	want := []string{"pre-upgrade archive", "proxy", "registry", "panel swap", "health", "workers"}
	if !slices.Equal(names, want) {
		t.Fatalf("steps %v, want %v", names, want)
	}
	if err := runSteps(context.Background(), steps); err != nil {
		t.Fatal(err)
	}
	// What each step runs, in the order it must run.
	at := -1
	for _, mark := range []string{"panel-backup", installspec.ProxyName, installspec.RegistryName, "upgrade-swap", "upgrade-workers"} {
		i := strings.Index(out.String(), mark)
		if i <= at {
			t.Fatalf("%s out of order in:\n%s", mark, out.String())
		}
		at = i
	}
}

func TestRunStepsStops(t *testing.T) {
	var ran []string
	mk := func(name string, fail bool) step {
		return step{name, func(context.Context) error {
			ran = append(ran, name)
			if fail {
				return errors.New("boom")
			}
			return nil
		}}
	}
	err := runSteps(context.Background(), []step{mk("archive", false), mk("swap", true), mk("workers", false)})
	if err == nil || err.Error() != "swap: boom" || !slices.Equal(ran, []string{"archive", "swap"}) {
		t.Fatalf("err %v, ran %v", err, ran)
	}
}

// The swap helper gets the data dir at the panel's path, to copy the database aside.
func TestSwapPanelMountsDataDir(t *testing.T) {
	fakeDocker(t, "stackr-proxy", false)
	in := installspec.Input{Root: "x.io", PanelHost: "p.x.io", HTTPPort: "80", DataDir: "/data", Bind: "172.17.0.1"}
	var out bytes.Buffer
	if err := (runner{dry: true, out: &out}).swapPanel(context.Background(), in, "0.8.2"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "/data:/data") {
		t.Fatalf("no data dir mount in:\n%s", out.String())
	}
}

// A swap that rolls the panel back puts the proxy back on the old image.
func TestFailedSwapRestoresProxy(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "log")
	script := "#!/bin/sh\necho \"$*\" >> " + log + "\n" + `case "$*" in
*upgrade-swap*) exit 1;;
*Config.Image*) echo img:old;;
*Labels*) echo stamp;;
container*) exit 1;;
esac
exit 0
`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	in := installspec.Input{Root: "x.io", PanelHost: "p.x.io", HTTPPort: "80", DataDir: "/data", Bind: "172.17.0.1"}
	var swap step
	for _, s := range (runner{out: &bytes.Buffer{}}).upgradeSteps(in, "old", "0.8.2", true) {
		if s.name == "panel swap" {
			swap = s
		}
	}
	if err := swap.do(context.Background()); err == nil {
		t.Fatal("want the swap failure")
	}
	b, _ := os.ReadFile(log)
	i := strings.Index(string(b), "upgrade-swap")
	if i < 0 || !strings.Contains(string(b)[i:], "img:old") {
		t.Fatalf("proxy not re-run from img:old after the failed swap:\n%s", b)
	}
}

func TestUpgradeWorkersReportsBlockedRollout(t *testing.T) {
	fakeDockerBin(t, `case "$*" in
"ps "*) echo panel;;
"inspect "*) echo image;;
*"admin upgrade-workers")
	echo "worker upgrade job rollout-id is queued behind a pause" >&2
	exit 1;;
esac`)
	var out bytes.Buffer
	steps := (runner{out: &out}).upgradeSteps(installspec.Input{}, "old", "0.8.2", true)
	err := runSteps(context.Background(), steps[len(steps)-1:])
	if err == nil || !strings.Contains(err.Error(), "workers") ||
		!strings.Contains(out.String(), "worker upgrade job rollout-id is queued behind a pause") {
		t.Fatalf("err = %v, out = %q", err, &out)
	}
}
