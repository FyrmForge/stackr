package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/mesh"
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

const savedChains = "*nat\n:STACKR-VIP - [0:0]\nCOMMIT\n*filter\n:STACKR-FWD - [0:0]\n:STACKR-IN - [0:0]\n:STACKR-PUB - [0:0]\n-A STACKR-PUB -p tcp -m conntrack --ctorigdstport 80 -j DROP\nCOMMIT\n"

func TestFirewallBootRestoresSaved(t *testing.T) {
	var calls []call
	if err := firewallBoot(context.Background(), saveState(t, savedChains), fakeRun(&calls, func(c call) bool {
		return strings.HasPrefix(c.cmd, "iptables -w 5 -C") // jump not there yet
	}), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	var cmds []string
	for _, c := range calls {
		cmds = append(cmds, c.cmd)
	}
	want := []string{
		"iptables-restore -w 5 --test --noflush",
		"iptables-restore -w 5 --noflush", // the fallback, first
		"iptables -w 5 -N DOCKER-USER", "iptables -w 5 -C DOCKER-USER -j STACKR-FWD", "iptables -w 5 -I DOCKER-USER 1 -j STACKR-FWD",
		"iptables-restore -w 5 --noflush",                                              // the saved rules over it
		"iptables -w 5 -C INPUT -j STACKR-IN", "iptables -w 5 -I INPUT 1 -j STACKR-IN", // declared by them
	}
	if strings.Join(cmds, "|") != strings.Join(want, "|") {
		t.Fatalf("commands = %q", cmds)
	}
	if got := calls[1].stdin; !strings.Contains(got, "--ctorigdst 10.208.0.0/12 -j DROP") {
		t.Fatalf("first restore = %q, want the fallback", got)
	}
	// the saved section goes last: it redeclares STACKR-FWD, which flushes the fallback
	if got := calls[5].stdin; !strings.Contains(got, "STACKR-PUB") || !strings.Contains(got, ":STACKR-FWD - [0:0]") || strings.Contains(got, "STACKR-VIP") {
		t.Fatalf("last restore = %q, want the filter table only", got)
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
		"restore refused": {rejected, func(c call) bool { return strings.HasPrefix(c.cmd, "iptables-restore -w 5 --test") }},
	} {
		var calls []call
		if err := firewallBoot(context.Background(), tc.state, fakeRun(&calls, tc.fail), &bytes.Buffer{}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var applied string
		for _, c := range calls {
			if c.cmd == "iptables-restore -w 5 --noflush" {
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

// A big restore that never lands (killed at its deadline, spinning) leaves
// the fallback applied and hooked, because it went in first.
func TestFirewallBootKilledRestoreKeepsFallback(t *testing.T) {
	var calls []call
	run := func(ctx context.Context, stdin, name string, args ...string) error {
		c := call{stdin, name + " " + strings.Join(args, " ")}
		calls = append(calls, c)
		if c.cmd == "iptables-restore -w 5 --noflush" && strings.Contains(stdin, "STACKR-PUB") {
			return context.DeadlineExceeded
		}
		return nil
	}
	if err := firewallBoot(context.Background(), saveState(t, savedChains), run, &bytes.Buffer{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	var fallback, hooked, saved = -1, -1, -1
	for i, c := range calls {
		switch {
		case c.cmd == "iptables-restore -w 5 --noflush" && strings.Contains(c.stdin, "--ctorigdst 10.208.0.0/12 -j DROP"):
			fallback = i
		case strings.HasPrefix(c.cmd, "iptables -w 5 -I DOCKER-USER") || strings.HasPrefix(c.cmd, "iptables -w 5 -C DOCKER-USER"):
			hooked = i
		case strings.Contains(c.stdin, "STACKR-PUB") && !strings.Contains(c.cmd, "--test"):
			saved = i
		}
	}
	if fallback < 0 || hooked < fallback || saved < hooked {
		t.Fatalf("order fallback=%d hook=%d saved=%d in %v", fallback, hooked, saved, calls)
	}
}

// A broken file whose fallback cannot be applied in time is tried again.
func TestFirewallBootFallbackRetried(t *testing.T) {
	var calls []call
	n := 0
	run := func(ctx context.Context, stdin, name string, args ...string) error {
		calls = append(calls, call{stdin, name + " " + strings.Join(args, " ")})
		if name == "iptables-restore" {
			if n++; n == 1 {
				return context.DeadlineExceeded
			}
		}
		return nil
	}
	if err := firewallBoot(context.Background(), filepath.Join(t.TempDir(), "applied.json"), run, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("restores = %d, want 2", n)
	}
}

func TestFirewallBootMissingStateLogs(t *testing.T) {
	var logs bytes.Buffer
	if err := firewallBoot(context.Background(), filepath.Join(t.TempDir(), "applied.json"), fakeRun(new([]call), nil), &logs); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "missing") {
		t.Fatalf("log = %q", logs.String())
	}
}

func TestFirewallBootEveryCallWaits(t *testing.T) {
	var calls []call
	_ = firewallBoot(context.Background(), saveState(t, savedChains), fakeRun(&calls, func(c call) bool { return strings.Contains(c.cmd, " -C ") }), &bytes.Buffer{})
	for _, c := range calls {
		if !strings.HasPrefix(c.cmd, "iptables -w 5 ") && !strings.HasPrefix(c.cmd, "iptables-restore -w 5 ") {
			t.Errorf("no wait flag: %q", c.cmd)
		}
	}
}

func TestFirewallUnit(t *testing.T) {
	u := firewallUnit("/var/lib/stackr-worker/applied.json", true)
	for _, want := range []string{
		"Before=docker.service\n", "RequiresMountsFor=/var/lib/stackr-worker\n", "Type=oneshot\n", "TimeoutStartSec=20\n", "WantedBy=multi-user.target docker.service\n",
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

// A Docker restart hands the replicas new addresses while the old routes are
// still in the kernel: on a worker the unit runs again and drops them first.
// The controller has no worker to put them back, so its unit stays as it is.
func TestFirewallUnitDropsOldRoutesOnWorkersOnly(t *testing.T) {
	lines := []string{
		"PartOf=docker.service\n",
		"Wants=stackr-worker.service\n", // "stop docker" stops the worker too, "start docker" alone would not bring it back
		"ExecStartPre=-/bin/sh -c 'iptables -w 5 -t nat -F STACKR-VIP'\n",
		"WantedBy=multi-user.target docker.service\n",
	}
	w, c := firewallUnit("/s/applied.json", true), firewallUnit("/s/applied.json", false)
	for _, l := range lines {
		if !strings.Contains(w, l) {
			t.Errorf("worker unit lacks %q", l)
		}
		w = strings.Replace(w, l, "", 1)
	}
	if want := strings.Replace(c, "WantedBy=multi-user.target\n", "", 1); w != want || c == want {
		t.Errorf("controller unit is not the plain one:\n%s", c)
	}
}

func TestWorkerStateFileFromUnit(t *testing.T) {
	if got := stateDirFlag.FindStringSubmatch(workerUnit("/srv/w", "10.1.2.3", 51820, "https://p")); got[1] != "/srv/w" {
		t.Fatalf("state dir = %v", got)
	}
	_ = os.Stdout
}

// INPUT is hooked only when the restored section declares STACKR-IN.
func TestFirewallBootHooksInputOnlyWhenDeclared(t *testing.T) {
	var calls []call
	saved := strings.Replace(savedChains, ":STACKR-IN - [0:0]\n", "", 1)
	if err := firewallBoot(context.Background(), saveState(t, saved), fakeRun(&calls, nil), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	for _, c := range calls {
		if strings.Contains(c.cmd, "INPUT") {
			t.Fatalf("hooked INPUT without a STACKR-IN chain: %q", c.cmd)
		}
	}
}

// A closed list that cannot be read drops the whole pool's outbound traffic
// until the first rebuild; a missing one drops nothing extra.
func TestFirewallBootUnreadableClosedListFailsClosed(t *testing.T) {
	state := filepath.Join(t.TempDir(), "applied.json")
	var logs bytes.Buffer
	if got := fallbackScript(state, &logs); strings.Contains(got, "-s ") || logs.Len() != 0 {
		t.Fatalf("missing closed list: script %q, log %q", got, logs.String())
	}
	if err := os.Mkdir(filepath.Join(filepath.Dir(state), worker.ClosedFile), 0o700); err != nil { // reading a directory fails
		t.Fatal(err)
	}
	got := fallbackScript(state, &logs)
	if !strings.Contains(got, "-A STACKR-FWD -s "+mesh.Supernet.String()+" -j DROP\n") || !strings.Contains(logs.String(), "not usable") {
		t.Fatalf("unreadable closed list: script %q, log %q", got, logs.String())
	}
}

// A unit that was written but never reloaded or enabled is finished by the
// next run, although the file did not change.
func TestFirewallUnitRetriesSystemctl(t *testing.T) {
	for _, broken := range []string{"daemon-reload", "enable stackr-firewall.service"} {
		path := filepath.Join(t.TempDir(), "stackr-firewall.service")
		var calls []string
		fail := true
		systemctl := func(_ context.Context, args ...string) error {
			c := strings.Join(args, " ")
			calls = append(calls, c)
			if fail && c == broken {
				return errors.New("failed")
			}
			return nil
		}
		if err := installUnit(context.Background(), path, "unit", systemctl); err == nil {
			t.Fatalf("%s: the failure was swallowed", broken)
		}
		fail, calls = false, nil
		if err := installUnit(context.Background(), path, "unit", systemctl); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(calls, "|"); got != "daemon-reload|enable stackr-firewall.service" {
			t.Errorf("after a failed %s the next run did %q", broken, got)
		}
	}
}

// ipt is DOCKER-USER and stackr's chains, enough of iptables to see order.
type ipt map[string][]string

func (f ipt) run(_ context.Context, stdin, name string, args ...string) error {
	if name == "iptables-restore" {
		if strings.Contains(strings.Join(args, " "), "--test") {
			return nil
		}
		for _, l := range strings.Split(stdin, "\n") {
			if c, ok := strings.CutPrefix(l, ":"); ok {
				c, _, _ = strings.Cut(c, " ")
				f[c] = []string{}
			} else if r, ok := strings.CutPrefix(l, "-A "); ok {
				c, r, _ := strings.Cut(r, " ")
				f[c] = append(f[c], r)
			}
		}
		return nil
	}
	op, chain, rest := args[2], args[3], args[4:]
	rules, ok := f[chain]
	switch op {
	case "-N":
		if ok {
			return errors.New("exists")
		}
		f[chain] = []string{}
	case "-C":
		if !slices.Contains(rules, strings.Join(rest, " ")) {
			return errors.New("no rule")
		}
	case "-I":
		pos, err := strconv.Atoi(rest[0])
		if err != nil || pos-1 > len(rules) {
			return errors.New("index too big")
		}
		f[chain] = slices.Insert(rules, pos-1, strings.Join(rest[1:], " "))
	}
	return nil
}

func meshState(t *testing.T, state, mesh string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(filepath.Dir(state), worker.MeshFile), []byte(mesh), 0o600); err != nil {
		t.Fatal(err)
	}
}

const heldMesh = `{"hold":true,"Ladders":[{"Subject":{"Sources":["10.213.1.0/24"],"PrefBase":10000}},{"Subject":{"Sources":["10.213.2.0/24"],"PrefBase":10002}}]}`

// A saved mesh with hold drops its ladder sources' internet before Docker
// starts, whatever the saved filter table says.
func TestFirewallBootHoldsExits(t *testing.T) {
	for name, state := range map[string]string{
		"saved rules":     saveState(t, savedChains),
		"no filter table": saveState(t, "*nat\n:STACKR-VIP - [0:0]\nCOMMIT\n"),
		"no state file":   filepath.Join(t.TempDir(), "applied.json"),
	} {
		meshState(t, state, heldMesh)
		f := ipt{}
		if err := firewallBoot(context.Background(), state, f.run, &bytes.Buffer{}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if u := f["DOCKER-USER"]; len(u) == 0 || u[0] != "-j STACKR-EXITHOLD" {
			t.Fatalf("%s: DOCKER-USER = %q, want the hold first", name, u)
		}
		hold := f["STACKR-EXITHOLD"]
		want := []string{
			"-m conntrack --ctstate DNAT -j RETURN", "-d 10.0.0.0/8 -j RETURN", "-d 172.16.0.0/12 -j RETURN",
			"-d 192.168.0.0/16 -j RETURN", "-d 100.64.0.0/10 -j RETURN", "-d 169.254.0.0/16 -j RETURN",
			"-s 10.213.1.0/24 -j DROP", "-s 10.213.2.0/24 -j DROP",
		}
		if !slices.Equal(hold, want) {
			t.Fatalf("%s: hold = %q", name, hold)
		}
		user := slices.Clone(f["DOCKER-USER"])
		if err := firewallBoot(context.Background(), state, f.run, &bytes.Buffer{}); err != nil {
			t.Fatalf("%s again: %v", name, err)
		}
		if !slices.Equal(f["DOCKER-USER"], user) || !slices.Equal(f["STACKR-EXITHOLD"], want) {
			t.Fatalf("%s: a second run changed the rules: %q %q", name, f["DOCKER-USER"], f["STACKR-EXITHOLD"])
		}
	}
}

// A mesh saved by a worker that cannot lift a hold holds nothing.
func TestFirewallBootNoHold(t *testing.T) {
	for name, mesh := range map[string]string{
		"old worker": `{"Ladders":[{"Subject":{"Sources":["10.213.1.0/24"],"PrefBase":10000}}]}`,
		"no ladders": `{"hold":true}`,
	} {
		state := saveState(t, "*nat\nCOMMIT\n")
		meshState(t, state, mesh)
		var calls []call
		if err := firewallBoot(context.Background(), state, fakeRun(&calls, nil), &bytes.Buffer{}); err != nil {
			t.Fatal(err)
		}
		if len(calls) != 0 {
			t.Fatalf("%s: commands = %v", name, calls)
		}
	}
}

// A hold that cannot go in is reported and never costs the saved rules.
func TestFirewallBootHoldFailureKeepsRules(t *testing.T) {
	state := saveState(t, savedChains)
	meshState(t, state, heldMesh)
	f := ipt{}
	run := func(ctx context.Context, stdin, name string, args ...string) error {
		if strings.Contains(stdin, "STACKR-EXITHOLD") {
			return errors.New("no hold")
		}
		return f.run(ctx, stdin, name, args...)
	}
	var out bytes.Buffer
	if err := firewallBoot(context.Background(), state, run, &out); err == nil || !strings.Contains(out.String(), "no hold") {
		t.Fatalf("err = %v, log = %q", err, out.String())
	}
	if !slices.Equal(f["DOCKER-USER"], []string{"-j STACKR-FWD"}) || len(f["STACKR-PUB"]) == 0 {
		t.Fatalf("rules = %v", f)
	}
}

// A mesh.json that cannot be read holds nothing, says so, and never costs the
// saved rules.
func TestFirewallBootCorruptMeshKeepsRules(t *testing.T) {
	state := saveState(t, savedChains)
	meshState(t, state, `{"hold":tr`)
	f := ipt{}
	var out bytes.Buffer
	if err := firewallBoot(context.Background(), state, f.run, &out); err == nil || !strings.Contains(out.String(), "NOT HELD") {
		t.Fatalf("err = %v, log = %q", err, out.String())
	}
	if !slices.Equal(f["DOCKER-USER"], []string{"-j STACKR-FWD"}) || len(f["STACKR-PUB"]) == 0 || f["STACKR-EXITHOLD"] != nil {
		t.Fatalf("rules = %v", f)
	}
}
