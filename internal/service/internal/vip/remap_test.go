package vip_test

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/vip"
	"github.com/FyrmForge/stackr/internal/worker"
)

type stdinRunner struct{ got []string }

func (r *stdinRunner) Run(_ context.Context, stdin []byte, name string, _ ...string) ([]byte, error) {
	if name == "iptables-restore" {
		r.got = append(r.got, string(stdin))
	}
	return nil, nil
}

// replay saves chains on a worker whose Docker has the two tiles' replicas at
// these addresses, and returns what it restored.
func replay(t *testing.T, chains string, a, b []string) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "vr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	ctr := func(tile, role, ip string) map[string]any {
		n := map[string]any{"IPAddress": ip}
		if role == "pause" {
			n["IPAMConfig"] = map[string]string{"IPv4Address": ip}
		}
		return map[string]any{"State": "running", "Labels": map[string]string{"stackr.tile": tile, "stackr.role": role},
			"NetworkSettings": map[string]any{"Networks": map[string]any{"stackr-env": n}}}
	}
	list := []any{ctr("a", "pause", "10.208.1.10"), ctr("b", "pause", "10.208.1.11")}
	for _, ip := range a {
		list = append(list, ctr("a", "replica", ip))
	}
	for _, ip := range b {
		list = append(list, ctr("b", "replica", ip))
	}
	body, _ := json.Marshal(list)
	ln, err := net.Listen("unix", filepath.Join(dir, "d.sock"))
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(body) })}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	st, _ := json.Marshal(worker.State{Chains: chains})
	if err := os.WriteFile(filepath.Join(dir, worker.StateFile), st, 0o600); err != nil {
		t.Fatal(err)
	}
	r := &stdinRunner{}
	s := worker.New(worker.Config{StateDir: dir, DockerSock: ln.Addr().String(), Runner: r})
	t.Cleanup(s.Stop)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest("POST", "/v1/replay", nil))
	if w.Code != 204 || len(r.got) != 1 {
		t.Fatalf("replay: %d %s, %d restores", w.Code, w.Body, len(r.got))
	}
	return r.got[0]
}

// The worker's rewrite of a real script is what Render gives for the new
// addresses.
func TestReplayRemapMatchesRender(t *testing.T) {
	base := vip.Base{
		Range: netip.MustParsePrefix("10.208.0.0/12"), Own: []netip.Prefix{netip.MustParsePrefix("10.208.1.0/24")},
		Cluster: netip.MustParsePrefix("10.208.0.0/12"), WGIface: "stackr0", WGController: netip.MustParseAddr("10.250.0.1"),
		Resolvers: []string{"1.1.1.1"},
	}
	render := func(a, b []string) string {
		return vip.Render(nil, map[string]vip.Entry{
			"10.208.1.10": {Replicas: a, Lan: []string{"lan:192.168.1.10:8123", "lan:192.168.2.0/24"}},
			"10.208.1.11": {Replicas: b},
		}, base)
	}
	oldA, oldB := []string{"10.208.1.129", "10.208.1.130", "10.208.1.131"}, []string{"10.208.1.132"}
	newA, newB := []string{"10.208.1.130", "10.208.1.132", "10.208.1.133"}, []string{"10.208.1.129"}
	saved := render(oldA, oldB)
	if got := replay(t, saved, oldA, oldB); got != saved {
		t.Errorf("unchanged addresses changed the script:\n%s", got)
	}
	got, want := replay(t, saved, newA, newB), render(newA, newB)
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}

	sec, _, err := worker.FilterSection(saved)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(sec, "\n")
	if !slices.Contains(lines, "-A STACKR-IN -i stackr0 -s 10.250.0.1/32 -p tcp --dport 7443 -j RETURN") {
		t.Errorf("boot section lost the controller line:\n%s", sec)
	}
	if strings.Contains(sec, "-s 10.208.1.129/32") {
		t.Errorf("boot section keeps a grant:\n%s", sec)
	}
}
