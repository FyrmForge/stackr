package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/FyrmForge/stackr/internal/exits"
	"github.com/FyrmForge/stackr/internal/mesh"
)

// StateFile is the saved applied state in a state dir. The boot unit
// (stackr-install firewall-boot) restores the filter chains in it before
// Docker starts, so a published port is never open while stackr is still
// coming up.
const StateFile = "applied.json"

// SaveChains stores chains (a full iptables-restore script, not a delta) as
// the filter state of a node whose rules the panel applies itself (the
// controller), leaving the other parts of the state alone. Workers get the
// same file from the controller's PUT /v1/state.
func SaveChains(stateDir, chains string) error {
	path := filepath.Join(stateDir, StateFile)
	var st State
	b, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(b, &st)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		if _, serr := os.Stat(path); serr != nil {
			return err // unreadable, not damaged
		}
		st = State{} // damaged: the boot unit falls back on it every reboot until it is rewritten
	}
	st.Chains = chains
	if b, err = json.Marshal(st); err != nil {
		return err
	}
	if err := writeAtomic(path, b); err != nil {
		return err
	}
	return SaveClosed(stateDir, chains)
}

// ClosedFile sits next to StateFile: one closed range per line, what the
// boot fallback drops from when applied.json is unusable.
const ClosedFile = "closed.txt"

// SaveClosed writes the closed ranges of a chains script (its
// "-A STACKR-FWD-OWN -s <range> -j DROP" lines) to ClosedFile, on every save.
func SaveClosed(stateDir, chains string) error {
	var b strings.Builder
	for _, l := range strings.Split(chains, "\n") {
		if f := strings.Fields(l); len(f) == 6 && f[0] == "-A" && f[1] == "STACKR-FWD-OWN" && f[2] == "-s" && f[4] == "-j" && f[5] == "DROP" {
			if _, err := netip.ParsePrefix(f[3]); err == nil {
				b.WriteString(f[3] + "\n")
			}
		}
	}
	return writeAtomic(filepath.Join(stateDir, ClosedFile), []byte(b.String()))
}

// LoadClosed reads ClosedFile. A missing file gives no range (no closed tile
// existed before the first apply); a file that cannot be read or has a bad
// line is an error, so the caller can fail closed.
func LoadClosed(stateDir string) ([]netip.Prefix, error) {
	b, err := os.ReadFile(filepath.Join(stateDir, ClosedFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []netip.Prefix
	for _, l := range strings.Fields(string(b)) {
		p, err := netip.ParsePrefix(l)
		if err != nil || !p.Addr().Is4() || !mesh.Supernet.Contains(p.Addr()) {
			return nil, fmt.Errorf("%s: bad line %q", ClosedFile, l)
		}
		out = append(out, p.Masked())
	}
	return out, nil
}

// FilterSection is the *filter table of a saved Chains script, ready for
// iptables-restore --noflush. The nat and raw tables and the replicas' LAN
// grants are left out: they point at container addresses another app may hold
// after a reboot, and the worker replays them at start anyway. found is
// false when the script has no
// filter table at all (an error when one starts and never commits).
func FilterSection(chains string) (section string, found bool, err error) {
	var out []string
	in := false
	for _, l := range strings.Split(chains, "\n") {
		l = strings.TrimSpace(l)
		switch {
		case l == "*filter":
			in = true
		case in && l == "COMMIT":
			return joinFilter(out), true, nil
		case strings.HasPrefix(l, "*"):
			in = false
		case in && l != "":
			if replicaField(strings.Fields(l)) == 3 { // a replica's LAN grant
				continue
			}
			out = append(out, l)
		}
	}
	if in {
		return "", false, errors.New("the saved filter table has no COMMIT")
	}
	return "", false, nil
}

func joinFilter(lines []string) string {
	return "*filter\n" + strings.Join(lines, "\n") + "\nCOMMIT\n"
}

// BootFallback is what a node with no usable saved state gets: new
// connections DNAT'd from outside the stackr pool (published ports) are
// dropped until the first real apply, whose STACKR-FWD declaration flushes
// this away. Traffic addressed inside the pool (VIPs, mesh) is not touched.
// closed are the closed ranges of the layout 2 networks the node has: from
// them only the pool and the transit net are reachable, so a no-internet
// tile fails closed after a reboot too.
func BootFallback(pool string, closed ...netip.Prefix) string {
	var w strings.Builder
	fmt.Fprintf(&w, "*filter\n:STACKR-FWD - [0:0]\n"+
		"-A STACKR-FWD -m conntrack ! --ctstate NEW -j RETURN\n"+
		"-A STACKR-FWD -m conntrack --ctstate DNAT ! --ctorigdst %s -j DROP\n", pool)
	if len(closed) > 0 {
		fmt.Fprintf(&w, "-A STACKR-FWD -d %s -j RETURN\n-A STACKR-FWD -d %s -j RETURN\n", pool, mesh.Transit)
		for _, c := range closed {
			fmt.Fprintf(&w, "-A STACKR-FWD -s %s -j DROP\n", c.Masked())
		}
	}
	w.WriteString("COMMIT\n")
	return w.String()
}

// HoldChain keeps the env ranges of a forced exit off the internet from boot
// until the worker has put the exit rules back.
const HoldChain = "STACKR-EXITHOLD"

// SavedMesh is the last applied mesh spec in stateDir, nil when none was
// applied.
func SavedMesh(stateDir string) (*MeshSpec, error) {
	b, err := os.ReadFile(filepath.Join(stateDir, MeshFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	var spec MeshSpec
	if err == nil {
		err = json.Unmarshal(b, &spec)
	}
	if err != nil {
		return nil, err
	}
	return &spec, nil
}

// HasSavedMesh reports a saved mesh with something in it: an empty spec, the
// one that takes a node's mesh away, does not count.
func HasSavedMesh(stateDir string) (bool, error) {
	m, err := SavedMesh(stateDir)
	if m == nil {
		return false, err
	}
	return len(m.Peers)+len(m.Links)+len(m.Serves)+len(m.Ladders)+len(m.NoUplink) > 0, nil
}

// forcedSources are the IPv4 env ranges of the ladders that may not use the
// own line, sorted, without duplicates. A ladder with no rung is forced too.
func forcedSources(ladders []LadderSpec) []string {
	var sources []string
	for _, l := range ladders {
		if slices.ContainsFunc(l.Rungs, func(r exits.Rung) bool { return r.Own }) {
			continue // may use the own line: nothing to leak
		}
		for _, src := range l.Subject.Sources {
			// one bad range would fail the whole restore
			if p, err := netip.ParsePrefix(src); err == nil && p.Addr().Is4() {
				sources = append(sources, p.Masked().String())
			}
		}
	}
	slices.Sort(sources)
	return slices.Compact(sources)
}

// holdScript drops what the ladder sources send to the internet. Replies of
// published ports and private destinations pass, as with exits.Fence. "" when
// spec holds nothing.
func holdScript(spec *MeshSpec) string {
	if spec == nil || !spec.Hold {
		return ""
	}
	sources := forcedSources(spec.Ladders)
	if len(sources) == 0 {
		return ""
	}
	var w strings.Builder
	w.WriteString("*filter\n:" + HoldChain + " - [0:0]\n-A " + HoldChain + " -m conntrack --ctstate DNAT -j RETURN\n")
	for _, d := range exits.Refused {
		w.WriteString("-A " + HoldChain + " -d " + d + " -j RETURN\n")
	}
	for _, src := range sources {
		w.WriteString("-A " + HoldChain + " -s " + src + " -j DROP\n")
	}
	w.WriteString("COMMIT\n")
	return w.String()
}

// PutHold fills HoldChain from spec and jumps to it from DOCKER-USER, which
// create makes when Docker has not yet. Safe to repeat. held is false when
// spec holds nothing.
func PutHold(ctx context.Context, run func(ctx context.Context, stdin, name string, args ...string) error, spec *MeshSpec, create bool) (held bool, err error) {
	script := holdScript(spec)
	if script == "" {
		return false, nil
	}
	if err := run(ctx, script, "iptables-restore", "-w", "5", "--noflush"); err != nil {
		return false, err
	}
	if create {
		_ = run(ctx, "", "iptables", "-w", "5", "-N", "DOCKER-USER") // exists when Docker ran first
	}
	if run(ctx, "", "iptables", "-w", "5", "-C", "DOCKER-USER", "-j", HoldChain) == nil {
		return true, nil
	}
	if err := run(ctx, "", "iptables", "-w", "5", "-I", "DOCKER-USER", "1", "-j", HoldChain); err != nil {
		return false, err
	}
	return true, nil
}
