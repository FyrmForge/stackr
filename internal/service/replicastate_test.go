package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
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

// A failing proxy push after Stop fails the job like a deploy's does, the log
// and the error say it is the push, and the container stayed stopped.
func TestStopWithAFailingProxyPushSaysSo(t *testing.T) {
	t.Parallel()
	var fail atomic.Bool
	w, _, mon, ctx := dnsRig(t, WithProxy(func(context.Context, json.RawMessage) error {
		if fail.Load() {
			return errors.New("proxy admin refused")
		}
		return nil
	}))
	w.fake.Containers = append(w.fake.Containers, docker.Container{
		ID: "c-mon", Name: "c-mon", State: "running",
		Labels: map[string]string{tile.LabelTile: mon.ID, tile.LabelRole: "replica"},
	})
	w.fake.StopExits = map[string]bool{"c-mon": true}
	fail.Store(true)
	j, err := w.orch.StopTile(ctx, mon.ID)
	must(t, err)
	got := w.wait(t, j.ID)
	if got.State != job.Failed || !strings.Contains(got.Error, "proxy push failed") {
		t.Fatalf("job = %s %q, want failed naming the proxy push", got.State, got.Error)
	}
	cs, _ := w.orch.tiles.Replicas(ctx, mon)
	if len(cs) != 1 || cs[0].State != "exited" {
		t.Fatalf("replicas = %+v, want stopped", cs)
	}
}

// A build that only left a row out is not the verb's failure: the container
// stopped and the config went out, so the job is done and its log says what was left.
func TestStopWithABuildThatLeftARowOutIsDone(t *testing.T) {
	t.Parallel()
	w, _, mon, ctx := dnsRig(t, withSetup(func(o *Orchestrator) {
		build := o.sync.BuildAll
		o.sync.BuildAll = func(ctx context.Context) (map[string]json.RawMessage, error) {
			cfgs, err := build(ctx)
			return cfgs, errors.Join(err, errors.New("a pass-through route over wiki.example.com was left out"))
		}
	}))
	w.fake.Containers = append(w.fake.Containers, docker.Container{
		ID: "c-mon", Name: "c-mon", State: "running",
		Labels: map[string]string{tile.LabelTile: mon.ID, tile.LabelRole: "replica"},
	})
	w.fake.StopExits = map[string]bool{"c-mon": true}
	j, err := w.orch.StopTile(ctx, mon.ID)
	must(t, err)
	if got := w.wait(t, j.ID); got.State != job.Done {
		t.Fatalf("job = %s %q, want done", got.State, got.Error)
	}
}

// A build that produced nothing (its read of a setting failed) pushed nothing:
// the stop is not done while Caddy may still hold the old config.
func TestStopWithABuildThatFailedOutrightFails(t *testing.T) {
	t.Parallel()
	w, _, mon, ctx := dnsRig(t, withSetup(func(o *Orchestrator) {
		o.sync.BuildAll = func(context.Context) (map[string]json.RawMessage, error) {
			return nil, errors.New("read sites_through: boom")
		}
	}))
	w.fake.Containers = append(w.fake.Containers, docker.Container{
		ID: "c-mon", Name: "c-mon", State: "running",
		Labels: map[string]string{tile.LabelTile: mon.ID, tile.LabelRole: "replica"},
	})
	w.fake.StopExits = map[string]bool{"c-mon": true}
	j, err := w.orch.StopTile(ctx, mon.ID)
	must(t, err)
	if got := w.wait(t, j.ID); got.State != job.Failed || !strings.Contains(got.Error, "push failed") {
		t.Fatalf("job = %s %q, want failed with the push", got.State, got.Error)
	}
}
