package service

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/backup"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// A cascade or param change must not start what a restore left stopped.
func TestRedeploySkipsWhatARestoreLeftStopped(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	old := time.Now().Add(-time.Hour)
	at := old
	add := func(kind string, state, payload string, lock ...string) string {
		t.Helper()
		at = at.Add(time.Minute)
		started := at
		j := store.Job{
			ID: uuid.NewString(), Kind: kind, State: state, Payload: payload,
			LockSet: lock, CreatedAt: at, StartedAt: &started, FinishedAt: &started,
		}
		must(t, w.st.Jobs.Create(ctx, j))
		return j.ID
	}
	reached := func(tl Tile) bool {
		t.Helper()
		ok, err := w.orch.reachedByRedeploy(ctx, tl)
		must(t, err)
		return ok
	}
	deploy, restore := string(kindDeploy), string(kindRestore)

	// a rebuild refused for its failed restore is not a deploy to repeat
	refused := w.tile(t, "refused", false)
	add(deploy, job.Done, "{}", refused.ID)
	r := add(restore, job.Failed, halfWritten, "volume:x")
	add(deploy, job.Failed, `{"tile_id":"`+refused.ID+`","restores":["`+r+`"]}`, refused.ID)
	if reached(refused) {
		t.Error("a deploy refused for its restore is redeployed")
	}

	// stopped containers that a failed restore left
	stopped := w.tile(t, "stopped", true)
	w.fake.Containers[len(w.fake.Containers)-1].State = "exited"
	add(restore, job.Failed, halfWritten, "volume:y", stopped.ID)
	if reached(stopped) {
		t.Error("a tile a failed restore left stopped is redeployed")
	}
	add(string(kindStart), job.Done, "{}", stopped.ID)
	if !reached(stopped) {
		t.Error("started by hand since, and still skipped")
	}

	promoted := w.tile(t, "promoted", false)
	add(deploy, job.Done, "{}", promoted.ID)
	add(restore, job.Failed, halfWritten, "volume:p", promoted.ID)
	add(string(kindPromote), job.Done, "{}", promoted.ID)
	add(deploy, job.Failed, "{}", promoted.ID)
	if !reached(promoted) {
		t.Error("promoted since, and still skipped")
	}

	// a restore that failed before it stopped anything
	up := w.tile(t, "up", true)
	add(restore, job.Failed, halfWritten, "volume:z", up.ID)
	if !reached(up) {
		t.Error("a running app is skipped")
	}
}

// A half unpacked volume holds data: it is not one that kept its data.
func TestHalfRestoredVolumeQueuesNoDeploy(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	app := w.tile(t, "app", false)
	v := lostVolume(t, w)
	w.fake.Volumes = append(w.fake.Volumes, docker.VolumeInfo{Name: v.Name, SizeBytes: 10})
	w.restored(t, v, job.Failed, time.Now().Add(-time.Minute))
	_, _, err := w.orch.restoreThenDeploy(ctx, w.env, []Tile{app})
	if err == nil {
		t.Error("a half restored volume passed as data")
	}
	if ds := queuedOf(t, w, kindDeploy, app.ID); len(ds) != 0 {
		t.Errorf("deploys queued: %d", len(ds))
	}
	ps, err := w.orch.Problems(ctx)
	must(t, err)
	if !slices.ContainsFunc(ps, func(p Problem) bool {
		return p.Key == "rebuildfailed."+w.env && strings.Contains(p.Message, "The last restore of data did not finish.")
	}) {
		t.Errorf("problems = %+v", ps)
	}
}

// The refusal and the problem name every restore that did not end done.
func TestRefusalNamesEveryFailedRestore(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	app := w.tile(t, "app", false)
	var ids []string
	for slug, state := range map[string]string{"one": job.Failed, "two": job.Cancelled} {
		v := w.plain(t, slug)
		j := store.Job{
			ID: uuid.NewString(), Kind: string(kindRestore), State: state, CreatedAt: time.Now(),
			Payload: `{"target_volume_id":"` + v.ID + `"}`, LockSet: store.StringList{"volume:" + v.ID},
		}
		must(t, w.st.Jobs.Create(ctx, j))
		ids = append(ids, j.ID)
	}
	err := w.orch.restoresRefused(ctx, app.ID, ids)
	ps, perr := w.orch.Problems(ctx)
	must(t, perr)
	i := slices.IndexFunc(ps, func(p Problem) bool { return p.Key == "rebuildfailed."+w.env })
	if err == nil || i < 0 {
		t.Fatalf("err %v, problems %+v", err, ps)
	}
	for _, want := range []string{"The restore of one failed.", "The restore of two was cancelled."} {
		if !strings.Contains(err.Error(), want) || !strings.Contains(ps[i].Message, want) {
			t.Errorf("want %q in %q and %q", want, err, ps[i].Message)
		}
	}
}

// With no app left to name, the problem still says where and which volume.
func TestLostDumpRestoreNamesItsPlace(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	pg, _, v := w.pg(t, "pg")
	w.dumpOf(t, v)
	_, err := w.st.DB().ExecContext(ctx, `CREATE TRIGGER no_restore BEFORE INSERT ON jobs WHEN NEW.kind = 'restore' BEGIN SELECT RAISE(ABORT, 'no'); END`)
	must(t, err)
	_, _, err = w.orch.restoreThenDeploy(ctx, w.env, []Tile{pg})
	if err == nil {
		t.Fatal("a restore that was not queued passed silently")
	}
	ps, err := w.orch.Problems(ctx)
	must(t, err)
	where := "In " + w.orch.scopePath(ctx, ScopeEnv, w.env) + ". "
	if !slices.ContainsFunc(ps, func(p Problem) bool {
		return p.Key == "rebuildfailed."+w.env && strings.HasPrefix(p.Message, where) && strings.Contains(p.Message, v.Slug)
	}) {
		t.Errorf("problems = %+v", ps)
	}
}

// A stop backup whose app does not come back must not end done.
func TestStopBackupReportsAnAppThatDidNotStart(t *testing.T) {
	t.Parallel()
	w, _, a, _, _ := restoreWorld(t)
	w.fake.Edit(func() { w.fake.Err = map[string]error{"Start": errors.New("daemon down")} })
	j, err := w.orch.BackupNow(context.Background(), a.ID, "", "", backup.Stop)
	must(t, err)
	got := w.wait(t, j.ID)
	if got.State != job.Failed || !strings.Contains(got.Error, "the backup is saved, but api did not start again") {
		t.Errorf("backup = %s %q", got.State, got.Error)
	}
	runs, err := w.st.BackupRuns.ListByVolume(context.Background(), a.ID)
	must(t, err)
	if len(runs) != 2 || slices.ContainsFunc(runs, func(r store.BackupRun) bool { return r.Status != backup.Done }) {
		t.Errorf("runs = %+v, want the archive kept", runs)
	}
}
