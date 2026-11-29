package worker

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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
	return writeAtomic(path, b)
}

// FilterSection is the *filter table of a saved Chains script, ready for
// iptables-restore --noflush. The nat and raw tables are left out: their
// rules point at container addresses that are gone after a reboot, and the
// worker replays them at start anyway. found is false when the script has no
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
func BootFallback(pool string) string {
	return fmt.Sprintf("*filter\n:%s - [0:0]\n"+
		"-A %[1]s -m conntrack ! --ctstate NEW -j RETURN\n"+
		"-A %[1]s -m conntrack --ctstate DNAT ! --ctorigdst %s -j DROP\nCOMMIT\n", "STACKR-FWD", pool)
}
