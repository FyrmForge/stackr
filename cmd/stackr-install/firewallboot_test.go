package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/worker"
)

type call struct{ stdin, cmd string }

// fakeRun records every command; fail names the ones that error.
func fakeRun(calls *[]call, fail func(c call) bool) runFn {
	return func(_ context.Context, stdin, name string, args ...string) error {
		c := call{stdin, name + " " + strings.Join(args, " ")}
		*calls = append(*calls, c)
		if fail != nil && fail(c) {
			return errors.New("failed")
		}
		return nil
	}
}

func saveState(t *testing.T, chains string) string {
	t.Helper()
	dir := t.TempDir()
	if err := worker.SaveChains(dir, chains); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, worker.StateFile)
}

const savedChains = "*nat\n:STACKR-VIP - [0:0]\nCOMMIT\n*filter\n:STACKR-FWD - [0:0]\n:STACKR-PUB - [0:0]\n-A STACKR-PUB -p tcp -m conntrack --ctorigdstport 80 -j DROP\nCOMMIT\n"

func TestFirewallBootRestoresSaved(t *testing.T) {
	var calls []call
	if err := firewallBoot(context.Background(), saveState(t, savedChains), fakeRun(&calls, func(c call) bool {
		return strings.HasPrefix(c.cmd, "iptables -C") // jump not there yet
	}), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	var cmds []string
	for _, c := range calls {
		cmds = append(cmds, c.cmd)
	}
	want := []string{
		"iptables-restore --test --noflush", "iptables-restore --noflush",
		"iptables -N DOCKER-USER", "iptables -C DOCKER-USER -j STACKR-FWD", "iptables -I DOCKER-USER 1 -j STACKR-FWD",
	}
	if strings.Join(cmds, "|") != strings.Join(want, "|") {
		t.Fatalf("commands = %q", cmds)
	}
	if got := calls[1].stdin; !strings.Contains(got, "STACKR-PUB") || strings.Contains(got, "STACKR-VIP") {
		t.Fatalf("restored script = %q, want the filter table only", got)
	}
}

func TestFirewallBootFailsClosed(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "applied.json")
	broken := saveState(t, "*filter\n:STACKR-FWD - [0:0]\n-A STACKR-FWD -j RE")
	rejected := saveState(t, savedChains)
	for name, tc := range map[string]struct {
		state string
		fail  func(call) bool
	}{
		"no file":         {missing, nil},
		"truncated":       {broken, nil},
		"restore refused": {rejected, func(c call) bool { return strings.HasPrefix(c.cmd, "iptables-restore --test") }},
	} {
		var calls []call
		if err := firewallBoot(context.Background(), tc.state, fakeRun(&calls, tc.fail), &bytes.Buffer{}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var applied string
		for _, c := range calls {
			if c.cmd == "iptables-restore --noflush" {
				applied = c.stdin
			}
		}
		if !strings.Contains(applied, "--ctstate DNAT ! --ctorigdst 10.208.0.0/12 -j DROP") {
			t.Fatalf("%s: applied %q, want the fallback", name, applied)
		}
	}
}

// A state that parses but holds no filter table means stackr applied no
// filter rules: nothing to restore, no fallback, no iptables call at all.
func TestFirewallBootNoFilterTable(t *testing.T) {
	var calls []call
	if err := firewallBoot(context.Background(), saveState(t, "*nat\n:STACKR-VIP - [0:0]\nCOMMIT\n"), fakeRun(&calls, nil), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 0 {
		t.Fatalf("commands = %v, want none", calls)
	}
}

func TestFirewallUnit(t *testing.T) {
	u := firewallUnit("/var/lib/stackr-worker/applied.json")
	for _, want := range []string{
		"Before=docker.service\n", "RequiresMountsFor=/var/lib/stackr-worker\n", "Type=oneshot\n", "TimeoutStartSec=20\n", "WantedBy=multi-user.target\n",
		"ExecStart=/usr/local/bin/stackr-install firewall-boot --state /var/lib/stackr-worker/applied.json\n",
	} {
		if !strings.Contains(u, want) {
			t.Errorf("unit lacks %q", want)
		}
	}
	for _, bad := range []string{"Requires=", "BindsTo=", "RequiredBy="} {
		if strings.Contains(u, bad) {
			t.Errorf("unit must only order, found %q", bad)
		}
	}
}

func TestWorkerStateFileFromUnit(t *testing.T) {
	if got := stateDirFlag.FindStringSubmatch(workerUnit("/srv/w", "10.1.2.3", 51820, "https://p")); got[1] != "/srv/w" {
		t.Fatalf("state dir = %v", got)
	}
	_ = os.Stdout
}
