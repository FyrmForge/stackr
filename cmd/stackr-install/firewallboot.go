package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/netip"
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
// On a worker it also runs when Docker restarts, and drops the VIP routes: the
// replicas come back on other addresses, and the worker, which a started Docker
// does not bring along by itself, routes them again.
func firewallUnit(state string, onWorker bool) string {
	var part, flush, docker string
	if onWorker {
		part, docker = "PartOf=docker.service\nWants=stackr-worker.service\n", " docker.service"
		flush = "ExecStartPre=-/bin/sh -c 'iptables -w 5 -t nat -F STACKR-VIP'\n"
	}
	return fmt.Sprintf(`# managed by stackr
[Unit]
Description=stackr boot firewall
After=local-fs.target network-pre.target firewall.service firewalld.service ufw.service nftables.service iptables.service netfilter-persistent.service
Before=docker.service
%sRequiresMountsFor=%s

[Service]
Type=oneshot
RemainAfterExit=yes
TimeoutStartSec=20
%sExecStart=%s firewall-boot --state %s

[Install]
WantedBy=multi-user.target%s
`, part, filepath.Dir(state), flush, joinInstaller, state, docker)
}

// ensureFirewallBoot installs the unit for the state file at state. Every
// real run reloads and enables, so a run cut short after the write is
// finished by the next; the unit is not started (the node's rules are already
// live).
func (r runner) ensureFirewallBoot(ctx context.Context, state string) error {
	want := firewallUnit(state, state == workerStateFile())
	if r.dry {
		if old, err := os.ReadFile(fwUnitPath); err != nil || string(old) != want {
			r.say("  would write", fwUnitPath, "to restore stackr's firewall before Docker at boot")
		}
		return nil
	}
	return installUnit(ctx, fwUnitPath, want, func(ctx context.Context, args ...string) error {
		return r.run(ctx, "systemctl", args...)
	})
}

func installUnit(ctx context.Context, path, want string, systemctl func(context.Context, ...string) error) error {
	if old, err := os.ReadFile(path); err != nil || string(old) != want {
		if err := writeAtomic(path, []byte(want), 0o644); err != nil {
			return err
		}
	}
	for _, c := range [][]string{{"daemon-reload"}, {"enable", fwUnitName}} {
		if err := systemctl(ctx, c...); err != nil {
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
const (
	fwChain = "STACKR-FWD"
	inChain = "STACKR-IN" // vip.InChain, jumped to from INPUT
)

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
			if err = run(ctx, s, "iptables-restore", "-w", "5", "--test", "--noflush"); err == nil {
				return s, nil
			}
		}
	}
	return fallbackScript(state, io.Discard), err
}

// fallbackScript is the fail-closed fallback, with the closed ranges the last
// apply saved next to the state file.
// A closed list that cannot be read drops forwarded traffic from the whole
// supernet to non-own destinations until the first rebuild, and says so on out.
func fallbackScript(state string, out io.Writer) string {
	closed, err := worker.LoadClosed(filepath.Dir(state))
	if err != nil {
		_, _ = fmt.Fprintln(out, "closed ranges not usable, closing the whole pool's outbound traffic until stackr applies its own rules:", err)
		closed = []netip.Prefix{mesh.Supernet}
	}
	return worker.BootFallback(mesh.Supernet.String(), closed...)
}

// The unit's TimeoutStartSec is 20. One boot was seen to burn all 20 s of CPU
// with nothing applied; the cause of that spin is unknown (it was not lock
// waiting: iptables without -w fails at once and with -w sleeps), so the
// code only bounds it. The saved rules get bootDeadline; the tiny fail-closed
// fallback is applied first and under a deadline of its own, so a spin or a
// kill inside the big restore leaves the fallback in place instead of
// nothing. -w 5 on every call waits for the xtables lock (Docker, ufw or a
// slow shutdown may hold it) instead of failing.
const (
	bootDeadline     = 12 * time.Second
	fallbackDeadline = 6 * time.Second
)

// hookBoot puts the jump to STACKR-FWD into DOCKER-USER, which it creates when
// Docker has not yet: Docker adopts an existing DOCKER-USER and leaves its
// rules alone. held puts it under the exit hold, which is rule 1.
func hookBoot(ctx context.Context, run runFn, held bool) error {
	_ = run(ctx, "", "iptables", "-w", "5", "-N", "DOCKER-USER") // exists when Docker ran first
	if run(ctx, "", "iptables", "-w", "5", "-C", "DOCKER-USER", "-j", fwChain) == nil {
		return nil
	}
	pos := "1"
	if held {
		pos = "2"
	}
	return run(ctx, "", "iptables", "-w", "5", "-I", "DOCKER-USER", pos, "-j", fwChain)
}

// hookIn puts the jump to STACKR-IN into INPUT, the rule the panel's first
// rebuild would add (vip.Table.first: rule 1), but only for a restored
// section that declares the chain: a jump to a missing chain would break INPUT.
func hookIn(ctx context.Context, script string, run runFn) error {
	if !strings.Contains(script, "\n:STACKR-IN ") {
		return nil
	}
	if run(ctx, "", "iptables", "-w", "5", "-C", "INPUT", "-j", inChain) == nil {
		return nil
	}
	return run(ctx, "", "iptables", "-w", "5", "-I", "INPUT", "1", "-j", inChain)
}

// applyBoot restores script and hooks STACKR-FWD into DOCKER-USER.
func applyBoot(ctx context.Context, script string, run runFn, held bool) error {
	if err := run(ctx, script, "iptables-restore", "-w", "5", "--noflush"); err != nil {
		return err
	}
	return hookBoot(ctx, run, held)
}

// holdBoot puts the exit hold of the mesh saved next to state in place.
func holdBoot(ctx context.Context, state string, run runFn) (bool, error) {
	spec, err := worker.SavedMesh(filepath.Dir(state))
	if err != nil {
		return false, err
	}
	return worker.PutHold(ctx, run, spec, true)
}

// firewallBoot puts the filter chains in place and hooks them into
// DOCKER-USER. When the saved script is usable, the fail-closed fallback goes
// in and is hooked first and the saved script is restored over it (it
// declares STACKR-FWD again, which flushes the fallback): a restore that
// spins or is killed leaves the fallback. When the file is missing or broken
// the fallback is all that goes in; one that cannot be applied within
// bootDeadline is tried again under its own deadline. The worker's first real
// apply also flushes the fallback. Before all of that, and whatever the saved
// table says, the forced exit ranges are held.
func firewallBoot(ctx context.Context, state string, run runFn, out io.Writer) (err error) {
	rctx, cancel := context.WithTimeout(ctx, bootDeadline)
	defer cancel()
	held, herr := holdBoot(rctx, state, run)
	if herr != nil {
		_, _ = fmt.Fprintln(out, "FORCED EXIT APPS ARE NOT HELD until stackr applies their exits:", herr)
		defer func() { err = errors.Join(err, herr) }()
	}
	script, why := bootScript(rctx, state, run)
	if script == "" && why == nil {
		return nil
	}
	fallback := fallbackScript(state, out)
	fctx, fcancel := context.WithTimeout(context.WithoutCancel(ctx), fallbackDeadline)
	defer fcancel()
	if why == nil {
		ferr := applyBoot(fctx, fallback, run, held)
		if ferr != nil {
			_, _ = fmt.Fprintln(out, "applying the fail-closed fallback failed:", ferr)
		}
		err := run(rctx, script, "iptables-restore", "-w", "5", "--noflush")
		switch {
		case err == nil && ferr == nil:
			return hookIn(rctx, script, run)
		case err == nil: // the saved rules are in: only the jump may be missing
			if jerr := hookBoot(rctx, run, held); jerr != nil {
				return jerr
			}
			return hookIn(rctx, script, run)
		case ferr == nil:
			return err // the fallback holds
		}
		_, _ = fmt.Fprintln(out, "applying the saved rules failed:", err)
		return ferr
	}
	if errors.Is(why, os.ErrNotExist) {
		_, _ = fmt.Fprintln(out, "state file", state, "is missing: closing published ports with the fail-closed fallback until stackr applies its own rules")
	} else {
		_, _ = fmt.Fprintln(out, "saved rules not usable, closing published ports until stackr applies its own:", why)
	}
	err = applyBoot(rctx, fallback, run, held)
	if err == nil {
		return nil
	}
	_, _ = fmt.Fprintln(out, "applying the fallback failed, trying again:", err)
	return applyBoot(fctx, fallback, run, held)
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
	return firewallBoot(ctx, *state, execRun, out)
}
