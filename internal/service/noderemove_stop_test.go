package service

import (
	"context"
	"errors"
	"io"
	"slices"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
)

// A remove stops a restarting container too, and names what did not start
// again after a failed backup.
func TestRemoveNodeStopsRestartingAndReportsNotStarted(t *testing.T) {
	n := newTwoNodes(t)
	f, _ := seedRemovable(t, n, "w2")
	f.Containers = append(f.Containers, docker.Container{ID: "c2", Name: "loop", State: "restarting", Labels: managedLabel})
	f.Err = map[string]error{
		"TarVolume(stackr-vol-leftover)": errors.New("disk full"),
		"Start(c2)":                      errors.New("no"),
	}
	fakeUninstall(t, nil)

	err := n.orch.runRemoveNode(context.Background(), &jobs.Run{Log: io.Discard}, nodeJob{NodeID: "w2", By: "u-admin"})
	var ns *tile.NotStartedError
	if !errors.As(err, &ns) || !slices.Equal(ns.Tiles, []string{"loop"}) {
		t.Errorf("err = %v, want loop reported as not started", err)
	}
	if !sawCall(f, "Stop(c2)") || !sawCall(f, "Start(c1)") {
		t.Errorf("calls = %v", callNames(f))
	}
}

// A paused container is a backup's: the remove refuses and starts the rest.
func TestRemoveNodeRefusesAPausedContainer(t *testing.T) {
	n := newTwoNodes(t)
	f, _ := seedRemovable(t, n, "w2")
	f.Containers = append(f.Containers, docker.Container{ID: "c2", Name: "held", State: "paused", Labels: managedLabel})
	ran := fakeUninstall(t, nil)

	err := n.orch.runRemoveNode(context.Background(), &jobs.Run{Log: io.Discard}, nodeJob{NodeID: "w2", By: "u-admin"})
	if !isConflict(err) {
		t.Errorf("err = %v, want a conflict", err)
	}
	if len(*ran) != 0 || sawCall(f, "Stop(c1)") {
		t.Errorf("ran %v, calls %v", *ran, callNames(f))
	}
}
