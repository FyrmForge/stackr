package move

import (
	"context"
	"strings"
	"testing"
)

// Both copy helpers carry the sysctls that end a dead link in about two
// minutes, and the client keeps the connection alive. A script that exited 250
// (a link that broke after it connected) says so, not "could not be reached".
func TestCopyHelpersEndADeadLinkAndNameIt(t *testing.T) {
	r := newRig(t)
	r.src.ExitCode = rsyncBroke
	m := r.begin(t, true)
	got, err := r.f.Run(context.Background(), m.ID, nil)
	if got.Phase != RolledBack || err == nil || !strings.Contains(err.Error(), "link to the new node broke") {
		t.Fatalf("move = %+v err = %v", got, err)
	}
	if len(r.dst.Specs) == 0 || len(r.src.Specs) == 0 {
		t.Fatalf("helpers: dst %d src %d", len(r.dst.Specs), len(r.src.Specs))
	}
	for name, spec := range map[string]map[string]string{"daemon": r.dst.Specs[0].Sysctls, "client": r.src.Specs[0].Sysctls} {
		for k, v := range helperSysctls {
			if spec[k] != v {
				t.Errorf("%s sysctl %s = %q, want %q", name, k, spec[k], v)
			}
		}
	}
	if helperSysctls["net.ipv4.tcp_retries2"] != "8" || helperSysctls["net.ipv4.tcp_keepalive_time"] != "30" {
		t.Errorf("helperSysctls = %v", helperSysctls)
	}
	if !strings.Contains(r.src.Specs[0].Cmd[2], "--sockopts=SO_KEEPALIVE") {
		t.Errorf("client lacks SO_KEEPALIVE: %s", r.src.Specs[0].Cmd[2])
	}
}
