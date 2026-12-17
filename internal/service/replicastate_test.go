package service

import (
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
)

// A route built while the container is stopped says "no running replica".
// Start, Restart and Stop push again, so the proxy never keeps that answer
// (or an upstream) after the container changed.
func TestStartStopRestartPushTheProxy(t *testing.T) {
	t.Parallel()
	for _, verb := range []string{"start", "restart", "stop"} {
		t.Run(verb, func(t *testing.T) {
			w, _, mon, ctx := dnsRig(t)
			state := "exited"
			if verb != "start" {
				state = "running"
			}
			w.fake.Containers = append(w.fake.Containers, docker.Container{
				ID: "c-mon", Name: "c-mon", State: state,
				Labels: map[string]string{tile.LabelTile: mon.ID, tile.LabelRole: "replica"},
			})
			_, err := w.orch.AttachDomain(ctx, mon.ID, DomainSpec{Host: "open.acme.dev"})
			must(t, err)
			w.mu.Lock()
			before := len(w.pushed)
			w.mu.Unlock()
			var j Job
			switch verb {
			case "start":
				j, err = w.orch.StartTile(ctx, mon.ID)
			case "restart":
				j, err = w.orch.RestartTile(ctx, mon.ID)
			default:
				w.fake.StopExits = map[string]bool{"c-mon": true}
				j, err = w.orch.StopTile(ctx, mon.ID)
			}
			must(t, err)
			w.wait(t, j.ID)
			w.mu.Lock()
			n := len(w.pushed)
			w.mu.Unlock()
			if n == before {
				t.Fatalf("%s pushed no proxy config", verb)
			}
			if got := strings.Contains(w.lastPush(), "no running replica"); got != (verb == "stop") {
				t.Fatalf("after %s: no-running-replica route = %v", verb, got)
			}
		})
	}
}
