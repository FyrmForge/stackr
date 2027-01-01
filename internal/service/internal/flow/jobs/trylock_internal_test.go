package jobs

import (
	"context"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// TryLock takes only what no other running job holds, and never waits.
func TestTryLock(t *testing.T) {
	r := &Runner{running: map[string]*active{}}
	mine := &active{lock: []string{"a"}}
	r.running["me"], r.running["other"] = mine, &active{lock: []string{"b"}}
	run := &Run{r: r, a: mine, Job: store.Job{LockSet: []string{"a"}}}
	if ok, err := run.TryLock(context.Background(), "b"); ok || err != nil {
		t.Fatalf("a held tile was taken: %v %v", ok, err)
	}
	if ok, err := run.TryLock(context.Background(), "a"); !ok || err != nil {
		t.Fatalf("its own tile was refused: %v %v", ok, err)
	}
}

// A job that holds only the env holds every tile in it.
func TestTryLockEnvHeld(t *testing.T) {
	env := job.ClaimSet(job.Environment("o", "s", "e"))
	r := &Runner{running: map[string]*active{}}
	r.opt.Claims = func(context.Context, []string) ([]string, error) {
		return job.ClaimSet(job.Tile("o", "s", "e", "tile")), nil
	}
	mine := &active{}
	r.running["me"], r.running["other"] = mine, &active{lock: env}
	if ok, err := (&Run{r: r, a: mine}).TryLock(context.Background(), "tile"); ok || err != nil {
		t.Fatalf("a tile of a held env was taken: %v %v", ok, err)
	}
}
