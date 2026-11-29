package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/FyrmForge/stackr/internal/mesh"
	"github.com/FyrmForge/stackr/internal/worker"
)

const (
	fwUnitName = "stackr-firewall.service"
	fwUnitPath = "/etc/systemd/system/" + fwUnitName
)

// firewallUnit restores stackr's filter chains before Docker starts, so a
// published port is never open while stackr is still coming up. Ordering
// only: Docker starts whether or not this succeeds. It is ordered after the
// host firewalls that rewrite the filter table at their own start.
func firewallUnit(state string) string {
	return fmt.Sprintf(`# managed by stackr
[Unit]
Description=stackr boot firewall
After=local-fs.target network-pre.target firewall.service firewalld.service ufw.service nftables.service iptables.service netfilter-persistent.service
Before=docker.service
RequiresMountsFor=%s

[Service]
Type=oneshot
RemainAfterExit=yes
TimeoutStartSec=20
ExecStart=%s firewall-boot --state %s

[Install]
WantedBy=multi-user.target
`, filepath.Dir(state), joinInstaller, state)
}

// ensureFirewallBoot installs the unit for the state file at state, once:
// an unchanged unit is left alone. daemon-reload and enable only follow a
// write; the unit is not started (the node's rules are already live).
func (r runner) ensureFirewallBoot(ctx context.Context, state string) error {
	want := firewallUnit(state)
	if old, err := os.ReadFile(fwUnitPath); err == nil && string(old) == want {
		return nil
	}
	if r.dry {
		r.say("  would write", fwUnitPath, "to restore stackr's firewall before Docker at boot")
		return nil
	}
	if err := writeAtomic(fwUnitPath, []byte(want), 0o644); err != nil {
		return err
	}
	for _, c := range [][]string{{"daemon-reload"}, {"enable", fwUnitName}} {
		if err := r.run(ctx, "systemctl", c...); err != nil {
			return err
		}
	}
	return nil
}

var stateDirFlag = regexp.MustCompile(`--state-dir\s+(\S+)`)

// workerStateFile is the applied state of the worker this host runs, found in
// its unit; "" on a host without one (the controller).
func workerStateFile() string {
	b, err := os.ReadFile(joinUnitPath)
	if err != nil {
		return ""
	}
	if m := stateDirFlag.FindSubmatch(b); m != nil {
		return filepath.Join(string(m[1]), worker.StateFile)
	}
	return ""
}

// runFn runs one command with stdin.
type runFn func(ctx context.Context, stdin, name string, args ...string) error

func execRun(ctx context.Context, stdin, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%s: %w: %s", name, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// fwChain is the chain DOCKER-USER jumps into (vip.FwdChain).
const fwChain = "STACKR-FWD"

// bootScript is the saved filter table, "" when the state parses but holds
// none (stackr applied no filter rules: nothing to restore), or the
// fail-closed fallback when the file is missing, unreadable, corrupt or
// truncated, or the table does not pass iptables-restore --test.
func bootScript(ctx context.Context, state string, run runFn) (script string, why error) {
	b, err := os.ReadFile(state)
	var st worker.State
	if err == nil {
		err = json.Unmarshal(b, &st)
	}
	if err == nil {
		var s string
		var found bool
		if s, found, err = worker.FilterSection(st.Chains); err == nil {
			if !found {
				return "", nil
			}
			if err = run(ctx, s, "iptables-restore", "--test", "--noflush"); err == nil {
				return s, nil
			}
		}
	}
	return worker.BootFallback(mesh.Supernet.String()), err
}

// firewallBoot puts the filter chains in place and hooks them into
// DOCKER-USER, which it creates when Docker has not yet: Docker adopts an
// existing DOCKER-USER and leaves its rules alone. The saved script goes in
// whole or, when it is missing or broken, the fallback does. The worker's
// first real apply declares STACKR-FWD again, which flushes the fallback.
func firewallBoot(ctx context.Context, state string, run runFn, out io.Writer) error {
	script, why := bootScript(ctx, state, run)
	if script == "" && why == nil {
		return nil
	}
	if why != nil && !errors.Is(why, os.ErrNotExist) {
		_, _ = fmt.Fprintln(out, "saved rules not usable, closing published ports until stackr applies its own:", why)
	}
	if err := run(ctx, script, "iptables-restore", "--noflush"); err != nil {
		return err
	}
	_ = run(ctx, "", "iptables", "-N", "DOCKER-USER") // exists when Docker ran first
	if run(ctx, "", "iptables", "-C", "DOCKER-USER", "-j", fwChain) == nil {
		return nil
	}
	return run(ctx, "", "iptables", "-I", "DOCKER-USER", "1", "-j", fwChain)
}

// firewallBootCmd is `stackr-install firewall-boot --state <applied.json>`,
// what the boot unit runs.
func firewallBootCmd(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("stackr-install firewall-boot", flag.ContinueOnError)
	state := fs.String("state", "", "the saved applied state (applied.json)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *state == "" {
		return errors.New("--state is missing")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return firewallBoot(ctx, *state, execRun, out)
}
