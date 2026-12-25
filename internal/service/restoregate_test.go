package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/jobs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/promote"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/release"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

const failedSince = "The restore of a failed after this was queued. Check it, then start again."

// restored writes a restore row of v that ran and ended in state at at.
func (w *world) restored(t *testing.T, v store.Volume, state string, at time.Time) {
	t.Helper()
	must(t, w.st.Jobs.Create(context.Background(), store.Job{
		ID: uuid.NewString(), Kind: string(kindRestore), State: state, Payload: "{}",
		LockSet: store.StringList{"volume:" + v.ID}, CreatedAt: at, StartedAt: &at, FinishedAt: &at,
	}))
}

// A deploy queued while the unpack runs must not start the app on what the
// failed unpack left. A deploy pressed afterwards runs.
func TestDeployQueuedBehindAFailedRestoreStartsNothing(t *testing.T) {
	t.Parallel()
	w, api, a, _, run := restoreWorld(t)
	ctx := context.Background()
	in, gate := make(chan struct{}), make(chan struct{})
	w.fake.OnUntar = func(string) {
		close(in)
		<-gate
	}
	w.fake.Edit(func() { w.fake.Err = map[string]error{"UntarVolume": errors.New("short archive")} })
	w.fake.RunDetail = &docker.Detail{Running: true, Health: "healthy", Networks: map[string]string{"n": "10.0.0.7"}}
	first, err := w.orch.RestoreBackup(ctx, nil, run.ID, a.ID, a.ID)
	must(t, err)
	<-in
	d, err := w.orch.deployNoted(ctx, api.ID, "")
	must(t, err)
	close(gate)
	if got := w.wait(t, first.ID); got.State != job.Failed {
		t.Fatalf("restore = %s %s, want failed", got.State, got.Error)
	}
	if got := w.wait(t, d.ID); got.State != job.Failed || got.Error != failedSince {
		t.Errorf("queued deploy = %s %q", got.State, got.Error)
	}
	if n := w.calls("Create"); n != 0 {
		t.Errorf("containers created = %d, want none", n)
	}
	again, err := w.orch.Deploy(ctx, api.ID)
	must(t, err)
	if got := w.wait(t, again.ID); got.State != job.Done || w.calls("Create") == 0 {
		t.Errorf("deploy by hand = %s %s, %d creates", got.State, got.Error, w.calls("Create"))
	}
}

// Every job that starts containers, queued before the failure, is refused.
func TestJobsQueuedBeforeAFailedRestoreAreRefused(t *testing.T) {
	t.Parallel()
	w, api, a, _, _ := restoreWorld(t)
	ctx := context.Background()
	queued := time.Now().Add(-time.Hour)
	w.restored(t, a, job.Cancelled, queued.Add(time.Minute))
	// one cancelled in the queue never ran: it hides nothing
	must(t, w.st.Jobs.Create(ctx, store.Job{
		ID: uuid.NewString(), Kind: string(kindRestore), State: job.Cancelled, Payload: "{}",
		LockSet: store.StringList{"volume:" + a.ID}, CreatedAt: queued.Add(2 * time.Minute),
	}))
	refused := func(kind jobs.Kind, p any, at time.Time) bool {
		t.Helper()
		b, err := json.Marshal(p)
		must(t, err)
		err = w.orch.handlers()[kind](ctx, &jobs.Run{Job: store.Job{Payload: string(b), CreatedAt: at}, Log: io.Discard})
		return err != nil && strings.Contains(err.Error(), failedSince)
	}
	for kind, p := range map[jobs.Kind]any{
		kindStart:   tileJob{TileID: api.ID},
		kindRestart: tileJob{TileID: api.ID},
		kindRun:     runJob{TileID: api.ID},
		kindPromote: promoteJob{EnvID: w.env},
		kindEnvSync: envSyncJob{EnvID: w.env},
	} {
		if !refused(kind, p, queued) {
			t.Errorf("%s queued before the failure ran", kind)
		}
	}
	if refused(kindStart, tileJob{TileID: api.ID}, time.Now()) {
		t.Error("a start queued after the failure was refused")
	}
	w.restored(t, a, job.Done, queued.Add(3*time.Minute))
	if refused(kindStart, tileJob{TileID: api.ID}, queued) {
		t.Error("refused after a restore that ended done")
	}
}

// A function run inline by a dependent asks its own gate.
func TestRunFirstAsksTheFunctionsGate(t *testing.T) {
	t.Parallel()
	w, _, a, _, _ := restoreWorld(t)
	ctx := context.Background()
	fn, err := w.orch.CreateTile(ctx, Tile{
		StackID: w.stack, EnvironmentID: w.env, Name: "migrate",
		Kind: tile.Function, ImageRef: "busybox:1",
	})
	must(t, err)
	w.mounted(t, fn, a)
	queued := time.Now().Add(-time.Hour)
	w.restored(t, a, job.Failed, queued.Add(time.Minute))
	err = w.orch.runFirst(withRanFirst(ctx, queued), fn.ID, io.Discard)
	if err == nil || err.Error() != failedSince {
		t.Errorf("runFirst = %v", err)
	}
}

// startPromote queues a promote of a stack file whose base holds tiles (yaml).
func (w *world) startPromote(t *testing.T, tiles string) Job {
	t.Helper()
	w.fake.Digests = map[string]string{"busybox:1": "sha256:b1"}
	ctx := context.Background()
	st, err := w.st.Stacks.Get(ctx, w.stack)
	must(t, err)
	st.ConfigRepo, st.ConfigBranch = "https://github.com/acme/shop", "main"
	must(t, w.st.Stacks.Update(ctx, st))
	w.setPromoteConfig(func(context.Context, store.Stack, string, io.Writer) ([]byte, promote.Fetcher, error) {
		return []byte("version: 1\nstack: shop\nladder: [dev]\nhead: main\nvolumes:\n  c: {}\nbase:\n  tiles:\n" + tiles), nil, nil
	})
	rel, err := w.orch.releases.Create(ctx, w.stack, "test",
		[]release.Pin{{Slug: release.ConfigSlug, Repo: st.ConfigRepo, CommitSHA: "c1"}})
	must(t, err)
	j, err := w.orch.Promote(ctx, nil, w.env, rel.ID)
	must(t, err)
	return j
}

// A restore of a volume nothing mounts yet locks the volume only. A promote
// that adds the mount waits behind it, and the gate before the first container
// reads the rows the promote wrote.
func TestPromoteThatMountsAFailedRestoreStartsNothing(t *testing.T) {
	t.Parallel()
	w, _, _, _, _ := restoreWorld(t)
	ctx := context.Background()
	c := w.plain(t, "c")
	run := w.archived(t, c)
	in, gate := make(chan struct{}), make(chan struct{})
	w.fake.OnUntar = func(string) {
		close(in)
		<-gate
	}
	w.fake.Edit(func() { w.fake.Err = map[string]error{"UntarVolume": errors.New("short archive")} })
	first, err := w.orch.RestoreBackup(ctx, nil, run.ID, c.ID, c.ID)
	must(t, err)
	<-in
	j := w.startPromote(t, "    web:\n      image: busybox:1\n      volumes:\n        - c:/c\n")
	close(gate)
	w.ended(t, first.ID)
	got := w.ended(t, j.ID)
	want := "The restore of c failed after this was queued. Check it, then start again."
	if got.State != job.Failed || !strings.Contains(got.Error, want) {
		t.Errorf("promote = %s %q", got.State, got.Error)
	}
	if n := w.calls("Create"); n != 0 {
		t.Errorf("containers created = %d, want none", n)
	}
}

// A start reuses the container, with the mount the tile's row has dropped; a
// deploy makes a new one from the row and is the way out.
func TestStartOfAContainerStillMountingAFailedRestoreIsRefused(t *testing.T) {
	t.Parallel()
	w, _, a, _, _ := restoreWorld(t)
	ctx := context.Background()
	old, other := w.tile(t, "old", true), w.tile(t, "other", true)
	w.fake.Locked(func() {
		w.fake.Containers[len(w.fake.Containers)-2].State = "exited" // the restore stopped it
		w.fake.Details["c-old"] = docker.Detail{Mounts: []string{a.Name + " -> /data"}}
	})
	queued := time.Now().Add(-time.Hour)
	w.restored(t, a, job.Failed, queued.Add(time.Minute))
	ran := func(kind jobs.Kind, id string) error {
		t.Helper()
		b, err := json.Marshal(tileJob{TileID: id})
		must(t, err)
		return w.orch.handlers()[kind](ctx, &jobs.Run{Job: store.Job{Payload: string(b), CreatedAt: queued}, Log: io.Discard})
	}
	for _, kind := range []jobs.Kind{kindStart, kindRestart} {
		if err := ran(kind, old.ID); err == nil || err.Error() != failedSince {
			t.Errorf("%s = %v, want the refusal", kind, err)
		}
	}
	if err := ran(kindDeploy, old.ID); err != nil && err.Error() == failedSince {
		t.Error("the deploy that drops the mount was refused")
	}
	// an unreadable server blocks no tile its row does not name
	w.fake.Edit(func() { w.fake.Err = map[string]error{"Inspect": errors.New("daemon down")} })
	if err := ran(kindStart, other.ID); err != nil && err.Error() == failedSince {
		t.Error("a tile without the volume was refused")
	}
}
