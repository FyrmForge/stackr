package worker

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// vipScript is a saved chains script in the shape vip.Render makes (vip.Chain
// is STACKR-VIP). App a's VIP 10.208.1.10 had its copy at 10.208.1.129 and
// grants 192.168.1.10:8123 to it; app b's VIP 10.208.1.11 had its copy at
// 10.208.1.130 and no grant.
const vipScript = `*nat
:STACKR-VIP - [0:0]
:STACKR-NAT - [0:0]
:STKR-10.208.1.10 - [0:0]
:STKR-10.208.1.11 - [0:0]
-A STACKR-VIP -d 10.208.1.10/32 -j STKR-10.208.1.10
-A STACKR-VIP -d 10.208.1.11/32 -j STKR-10.208.1.11
-A STKR-10.208.1.10 -j DNAT --to-destination 10.208.1.129
-A STKR-10.208.1.11 -j DNAT --to-destination 10.208.1.130
COMMIT
*raw
:STACKR-RAW - [0:0]
COMMIT
*filter
:STACKR-FWD - [0:0]
:STACKR-IN - [0:0]
:STACKR-FWD-OWN - [0:0]
:STACKR-IN-OWN - [0:0]
-A STACKR-FWD-OWN -s 10.208.1.129/32 -d 192.168.1.10/32 -p tcp --dport 8123 -j RETURN
-A STACKR-FWD-OWN -s 10.208.1.129/32 -d 192.168.1.10/32 -p udp --dport 8123 -j RETURN
-A STACKR-FWD-OWN -s 10.208.1.64/26 -j DROP
-A STACKR-IN-OWN -s 10.208.1.129/32 -d 192.168.1.10/32 -p tcp --dport 8123 -j RETURN
-A STACKR-IN-OWN -s 10.208.1.129/32 -d 192.168.1.10/32 -p udp --dport 8123 -j RETURN
COMMIT
`

// vipContainers is the Docker list after the copies swapped addresses: each
// app's pause keeps its VIP, and the copies took each other's old addresses.
func vipContainers(t *testing.T) string {
	t.Helper()
	ctr := func(tile, role, ip string) map[string]any {
		n := map[string]any{"IPAddress": ip}
		if role == "pause" { // the panel pins a pause to its VIP
			n["IPAMConfig"] = map[string]string{"IPv4Address": ip}
		}
		return map[string]any{
			"State":           "running",
			"Labels":          map[string]string{labelManaged: "true", labelTile: tile, labelRole: role},
			"NetworkSettings": map[string]any{"Networks": map[string]any{"stackr-env": n}},
		}
	}
	b, err := json.Marshal([]any{
		ctr("app-a", "pause", "10.208.1.10"),
		ctr("app-b", "pause", "10.208.1.11"),
		ctr("app-a", "replica", "10.208.1.130"),
		ctr("app-b", "replica", "10.208.1.129"),
	})
	if err != nil {
		t.Fatal(err)
	}
	return connDocker(t, string(b))
}

// replayVIPs saves st as the applied state, replays it on a worker whose
// Docker shows the swapped copies, and returns the commands it ran.
func replayVIPs(t *testing.T, st State) *fakeRunner {
	t.Helper()
	dir := t.TempDir()
	b, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "applied.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	r := &fakeRunner{}
	s := New(Config{DockerSock: vipContainers(t), StateDir: dir, Runner: r, DockerUserPoll: time.Millisecond, DockerUserWait: time.Second})
	t.Cleanup(s.Stop)
	if err := s.replayState(context.Background()); err != nil {
		t.Fatal(err)
	}
	return r
}

// restoredLines is every line piped to iptables-restore, across all calls.
func restoredLines(r *fakeRunner) []string {
	var out []string
	for _, s := range r.stdin {
		out = append(out, strings.Split(s, "\n")...)
	}
	return out
}

// hasLine says a script has exactly this line.
func hasLine(script, want string) bool {
	for _, l := range strings.Split(script, "\n") {
		if l == want {
			return true
		}
	}
	return false
}

// hostReturn says a line is a RETURN from one host address (a copy's grant).
func hostReturn(l string) bool {
	f := strings.Fields(l)
	for i := 0; i+1 < len(f); i++ {
		if f[i] == "-s" && strings.HasSuffix(f[i+1], "/32") && strings.HasSuffix(l, "-j RETURN") {
			return true
		}
	}
	return false
}

// wantRestored fails when the replay did not restore every one of lines.
func wantRestored(t *testing.T, r *fakeRunner, lines ...string) {
	t.Helper()
	got := strings.Join(restoredLines(r), "\n")
	for _, l := range lines {
		if !hasLine(got, l) {
			t.Errorf("missing %q in:\n%s", l, got)
		}
	}
}

// A replay must not point app a's VIP at b's copy, or b's VIP at a's copy.
func TestReplayNeverRoutesToAnotherApp(t *testing.T) {
	r := replayVIPs(t, State{Chains: vipScript})
	wantRestored(t, r, "-A STKR-10.208.1.10 -j DNAT --to-destination 10.208.1.130",
		"-A STKR-10.208.1.11 -j DNAT --to-destination 10.208.1.129")
	for _, l := range restoredLines(r) {
		if strings.HasPrefix(l, "-A STKR-10.208.1.10 ") && strings.HasSuffix(l, "--to-destination 10.208.1.129") {
			t.Errorf("app a's VIP routes to 10.208.1.129, now b's copy: %q", l)
		}
		if strings.HasPrefix(l, "-A STKR-10.208.1.11 ") && strings.HasSuffix(l, "--to-destination 10.208.1.130") {
			t.Errorf("app b's VIP routes to 10.208.1.130, now a's copy: %q", l)
		}
	}
}

// The LAN grant of a's old copy address must not be restored onto whoever
// holds that address now (b).
func TestReplayNeverGivesAnotherAppTheLANGrant(t *testing.T) {
	r := replayVIPs(t, State{Chains: vipScript})
	wantRestored(t, r, "-A STACKR-FWD-OWN -s 10.208.1.130/32 -d 192.168.1.10/32 -p tcp --dport 8123 -j RETURN",
		"-A STACKR-IN-OWN -s 10.208.1.130/32 -d 192.168.1.10/32 -p udp --dport 8123 -j RETURN")
	for _, l := range restoredLines(r) {
		if strings.Contains(l, "-s 10.208.1.129/32 ") && strings.HasSuffix(l, "-j RETURN") {
			t.Errorf("10.208.1.129 (now b's copy) gets a's LAN grant: %q", l)
		}
	}
}

// The boot unit restores the filter section before Docker starts, with the
// addresses from before the restart: no per copy grant may go in it, but the
// closed range drop must stay.
func TestBootSectionLeavesLANGrantsOut(t *testing.T) {
	sec, found, err := FilterSection(vipScript)
	if err != nil || !found {
		t.Fatalf("FilterSection: found %v, err %v", found, err)
	}
	for _, l := range strings.Split(sec, "\n") {
		if hostReturn(l) {
			t.Errorf("boot section keeps a per copy grant: %q", l)
		}
	}
	if !hasLine(sec, "-A STACKR-FWD-OWN -s 10.208.1.64/26 -j DROP") {
		t.Errorf("boot section lost the closed range drop:\n%s", sec)
	}
}

// Guard: every chain a saved jump points at is declared by some restored
// script, so a replay never jumps to a chain that does not exist.
func TestReplayKeepsEveryChainAJumpNeeds(t *testing.T) {
	jumps := "*filter\n-I DOCKER-USER 1 -j STACKR-FWD\n-I INPUT 1 -j STACKR-IN\nCOMMIT\n" +
		"*nat\n-I OUTPUT 1 -j STACKR-VIP\n-I POSTROUTING 1 -j STACKR-NAT\n-I PREROUTING 1 -j STACKR-VIP\nCOMMIT\n" +
		"*raw\n-I PREROUTING 1 -j STACKR-RAW\nCOMMIT\n"
	r := replayVIPs(t, State{Chains: vipScript, Jumps: jumps})
	restored := "\n" + strings.Join(r.stdin, "\n")
	for _, l := range strings.Split(jumps, "\n") {
		f := strings.Fields(l)
		if len(f) < 4 || f[0] != "-I" {
			continue
		}
		chain := f[len(f)-1]
		if !strings.Contains(restored, "\n:"+chain+" ") {
			t.Errorf("jump to %s, but no restored script declares it", chain)
		}
	}
}
