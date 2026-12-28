package service

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/backup"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/job"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// dataVol declares an env volume with a cap, a schedule and a Docker volume.
func (w *world) dataVol(t *testing.T) Volume {
	t.Helper()
	ctx := context.Background()
	v, _, err := w.orch.DeclareEnvVolume(ctx, w.env, "data")
	must(t, err)
	mb := int64(512)
	must(t, w.orch.SetVolumeCap(ctx, v.ID, &mb))
	_, err = w.orch.AddBackupSchedule(ctx, v.ID, ScheduleSpec{Cron: "@daily", Keep: 3})
	must(t, err)
	_, err = w.orch.volumes.Ensure(ctx, v)
	must(t, err)
	w.fake.Volumes = append(w.fake.Volumes, docker.VolumeInfo{Name: v.Name, SizeBytes: 10})
	w.fake.TarOut = testVolumeArchive(t)
	return v
}

// mountedBy makes a tile that mounts the volume; running adds a live replica.
func (w *world) mountedBy(t *testing.T, name string, running bool) Tile {
	t.Helper()
	tl := w.tile(t, name, false)
	tl, _, err := w.orch.UpdateTile(context.Background(), tl.ID, func(x *Tile) error { x.Volumes = "data:/data"; return nil })
	must(t, err)
	if running {
		w.fake.Containers = append(w.fake.Containers, docker.Container{
			ID: "c-" + name, Name: "c-" + name, State: "running",
			Labels: map[string]string{tile.LabelTile: tl.ID, tile.LabelRole: "replica"},
		})
	}
	return tl
}

func (w *world) callsFrom(from int, methods ...string) []string {
	var out []string
	for _, c := range w.fake.Calls()[from:] {
		if slices.Contains(methods, c.Method) {
			out = append(out, c.Method+" "+strings.Join(c.Args, ","))
		}
	}
	return out
}

// sharedS3 is an off-box destination every org sees. Make the volume first:
// a destination that exists makes Declare add its default schedule.
func (w *world) offBoxS3(t *testing.T, name, url string) BackupDest {
	t.Helper()
	d, err := w.orch.CreateBackupDest(context.Background(), nil, BackupDestSpec{
		Name: name, Endpoint: url, Bucket: "b", AccessKey: "a", SecretKey: "s", Shared: true,
	})
	must(t, err)
	return d
}

func (w *world) deadS3(t *testing.T) BackupDest {
	t.Helper()
	_, srv := newFakeS3(t)
	d := w.offBoxS3(t, "dead", srv.URL)
	srv.Close()
	return d
}

func notFound(err error) bool { return errors.Is(err, errs.ErrNotFound) }

// A delete is immediate: row, Docker volume and schedules go with no orphan
// row; the run rows stay without a volume and their archive stays put.
func TestDeleteVolumeIsImmediate(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	s3, srv := newFakeS3(t)
	v := w.dataVol(t)
	d := w.offBoxS3(t, "offsite", srv.URL)
	ss, err := w.orch.BackupSchedules(ctx, v.ID)
	must(t, err)
	r, err := w.orch.backups.Start(ctx, backup.KindVolume, &v.ID, nil, d.ID, "manual")
	must(t, err)
	_, err = w.orch.backups.Finish(ctx, r, "stackr/o/v/manual/x.age", 1, nil)
	must(t, err)
	s3.objs["stackr/o/v/manual/x.age"] = []byte("archive")
	alerts := []string{staleKey(v.ID), "alert.backup.schedule." + ss[0].ID}
	for _, k := range alerts {
		must(t, w.st.Settings.Set(ctx, k, "1"))
	}
	before := len(w.fake.Calls())

	j, err := w.orch.DeleteVolume(ctx, v.ID, false)
	if err != nil || j.ID != "" {
		t.Fatalf("delete = %+v, %v; want done inline", j, err)
	}
	if _, err := w.orch.Volume(ctx, v.ID); !notFound(err) {
		t.Errorf("volume row after delete = %v, want gone (no orphan)", err)
	}
	if got := w.callsFrom(before, "RemoveVolume"); len(got) != 1 || got[0] != "RemoveVolume "+v.Name {
		t.Errorf("removed = %v", got)
	}
	if ss, _ := w.st.BackupSchedules.ListByVolume(ctx, v.ID); len(ss) != 0 {
		t.Errorf("%d schedules left", len(ss))
	}
	for _, k := range alerts {
		if _, ok, _ := w.st.Settings.Get(ctx, k); ok {
			t.Errorf("alert %s left behind", k)
		}
	}
	got, err := w.st.BackupRuns.Get(ctx, r.ID)
	if err != nil || got.VolumeID != nil || got.ObjectKey == "" {
		t.Errorf("run after delete = %+v, %v; want kept without a volume", got, err)
	}
	if _, ok := s3.objs["stackr/o/v/manual/x.age"]; !ok {
		t.Error("the archive left the destination")
	}
}

// Every refusal leaves the volume, its data and its schedules alone.
func TestDeleteVolumeRefusals(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	v := w.dataVol(t)
	intact := func(why string) {
		t.Helper()
		if _, err := w.orch.Volume(ctx, v.ID); err != nil {
			t.Errorf("%s: volume = %v", why, err)
		}
		if ss, _ := w.orch.BackupSchedules(ctx, v.ID); len(ss) != 1 {
			t.Errorf("%s: %d schedules", why, len(ss))
		}
		if got := w.callsFrom(0, "RemoveVolume"); len(got) != 0 {
			t.Errorf("%s: removed %v", why, got)
		}
	}

	w.mountedBy(t, "api", false)
	for _, bf := range []bool{false, true} {
		if _, err := w.orch.DeleteVolume(ctx, v.ID, bf); !conflict(err) {
			t.Errorf("mounted (backup %v) = %v", bf, err)
		}
	}
	intact("mounted")

	// a job that holds the volume
	_, err := w.orch.jobRows.Create(ctx, "backup", []string{"volume:" + v.ID}, "{}", nil, "")
	must(t, err)
	if _, err := w.orch.DeleteVolume(ctx, "nope", false); !notFound(err) {
		t.Errorf("unknown volume = %v", err)
	}
	// detach the mounter so the job is the refusal
	tl, err := w.orch.Tiles(ctx, w.env)
	must(t, err)
	for _, x := range tl {
		_, _, err := w.orch.UpdateTile(ctx, x.ID, func(t *Tile) error { t.Volumes = ""; return nil })
		must(t, err)
	}
	if _, err := w.orch.DeleteVolume(ctx, v.ID, false); !conflict(err) || !strings.Contains(err.Error(), "busy") {
		t.Errorf("busy = %v", err)
	}
	intact("busy")

	// an old copy of a move whose job still runs
	hold := moveHold
	ov := v
	ov.OrphanedAt = &hold
	must(t, w.st.Volumes.Update(ctx, ov))
	_, err = w.orch.jobRows.Create(ctx, string(kindVolumeToDisk), []string{"todisk:n"}, `{"volumes":[{"volume_id":"x","old_name":"`+v.Name+`"}]}`, nil, "")
	must(t, err)
	if _, err := w.orch.DeleteVolume(ctx, v.ID, false); !conflict(err) {
		t.Errorf("old copy of a live move = %v", err)
	}
	if got := w.callsFrom(0, "RemoveVolume"); len(got) != 0 {
		t.Errorf("old copy: removed %v", got)
	}
}

// A live move is found however many newer jobs there are.
func TestOldCopyMovingBeyondRecentJobs(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.orch.upgrading.Store(true) // holds the runner: it would fail the hand-made move row at once
	ctx := context.Background()
	v := w.dataVol(t)
	_, err := w.orch.jobRows.Create(ctx, string(kindVolumeToDisk), []string{"todisk:n"}, `{"volumes":[{"volume_id":"x","old_name":"`+v.Name+`"}]}`, nil, "")
	must(t, err)
	for i := range 250 {
		_, err := w.orch.jobRows.Create(ctx, "backup", []string{fmt.Sprintf("volume:fill-%d", i)}, "{}", nil, "")
		must(t, err)
	}
	if live, err := w.orch.oldCopyMoving(ctx, v); err != nil || !live {
		t.Fatalf("live = %v, %v", live, err)
	}
}

// A stack file declares a managed env's volumes: the panel and the API refuse
// the delete, and nothing is touched.
func TestDeleteVolumeRefusedOnConfigManagedStack(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	v := w.dataVol(t)
	st, err := w.st.Stacks.Get(ctx, w.stack)
	must(t, err)
	st.ConfigRepo = "https://github.com/acme/shop"
	must(t, w.st.Stacks.Update(ctx, st))
	for _, bf := range []bool{false, true} {
		if _, err := w.orch.DeleteVolume(ctx, v.ID, bf); !conflict(err) || !strings.Contains(err.Error(), "is declared in the stack file. Remove it there.") {
			t.Errorf("backup %v: %v", bf, err)
		}
	}
	if _, err := w.orch.Volume(ctx, v.ID); err != nil {
		t.Errorf("the volume went: %v", err)
	}
	if got := w.callsFrom(0, "RemoveVolume"); len(got) != 0 {
		t.Errorf("removed %v", got)
	}
}

// A held old copy whose move never finishes (no live job names it) can be
// deleted by hand.
func TestDeleteHeldOldCopyWithoutLiveMove(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	v := w.dataVol(t)
	hold := moveHold
	v.OrphanedAt = &hold
	must(t, w.st.Volumes.Update(ctx, v))
	if _, err := w.orch.DeleteVolume(ctx, v.ID, false); err != nil {
		t.Fatalf("delete = %v", err)
	}
	if _, err := w.orch.Volume(ctx, v.ID); !notFound(err) {
		t.Errorf("the old copy is still there: %v", err)
	}
}

// A released old copy (a real orphaned_at, the move's name rule) is still not
// a stack-file removal: no restore, no removal date from OrphanGoesOn's caller
// treating it as one.
func TestReleasedOldCopyIsNotARemoval(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	v := w.dataVol(t)
	at := time.Now().UTC().Add(-time.Hour)
	v.OrphanedAt = &at
	v.Slug = "data-" + v.ID[:8]
	must(t, w.st.Volumes.Update(ctx, v))
	if !OldCopy(v) {
		t.Fatal("a released old copy is not recognised")
	}
	if err := w.orch.RestoreVolume(ctx, v.ID); !conflict(err) {
		t.Errorf("restore of an old copy = %v", err)
	}
	if goes, err := w.orch.OrphanGoesOn(ctx, v); err != nil || goes.IsZero() {
		t.Errorf("a released copy has a day: %v %v", goes, err)
	}
	// a stack-file removal is not one
	v.Slug = "data"
	if OldCopy(v) {
		t.Error("a plain removal reads as an old copy")
	}
}

// An operated instance's volume cannot be deleted by any route.
func TestDeleteVolumeRefusesInstanceVolume(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	_, _, v := w.pg(t, "pg")
	for _, bf := range []bool{false, true} {
		if _, err := w.orch.DeleteVolume(ctx, v.ID, bf); !conflict(err) || !strings.Contains(err.Error(), "operated instance") {
			t.Errorf("instance volume (backup %v) = %v", bf, err)
		}
	}
	if _, err := w.orch.RemoveEnvVolume(ctx, w.env, v.ID, false); !conflict(err) {
		t.Errorf("RemoveEnvVolume = %v", err)
	}
	if _, err := w.orch.Volume(ctx, v.ID); err != nil {
		t.Errorf("volume = %v", err)
	}
	if got := w.callsFrom(0, "RemoveVolume"); len(got) != 0 {
		t.Errorf("removed %v", got)
	}
}

// On a forgotten node only the row goes, and a backup cannot be asked for.
func TestDeleteVolumeForgottenNodeRefusesBackupFirst(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	n := newPMFix(t)
	must(t, n.st.ForgottenNodes.Create(ctx, store.ForgottenNode{ID: "gone", Name: "h3", ForgottenAt: time.Now()}))
	must(t, n.st.Environments.SetNode(ctx, n.edge.ID, "gone"))
	must(t, n.st.Volumes.Create(ctx, store.Volume{ID: "v-lost", ScopeKind: "env", ScopeID: n.edge.ID, Slug: "data", Name: "data", CreatedAt: time.Now()}))
	if _, err := n.orch.DeleteVolume(ctx, "v-lost", true); err == nil || !strings.Contains(err.Error(), "forgotten") {
		t.Fatalf("backup first on a forgotten node = %v", err)
	}
	if _, err := n.st.Volumes.Get(ctx, "v-lost"); err != nil {
		t.Errorf("row went anyway: %v", err)
	}
}

// With a dead destination the job fails and nothing is deleted.
func TestDeleteVolumeBackupFirstFailureDeletesNothing(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	v := w.dataVol(t)
	w.deadS3(t)
	j, err := w.orch.DeleteVolume(ctx, v.ID, true)
	must(t, err)
	if got := w.wait(t, j.ID); got.State != "failed" {
		t.Fatalf("job = %s, want failed", got.State)
	}
	if _, err := w.orch.Volume(ctx, v.ID); err != nil {
		t.Errorf("volume after a failed backup = %v", err)
	}
	if ss, _ := w.orch.BackupSchedules(ctx, v.ID); len(ss) != 1 {
		t.Errorf("%d schedules", len(ss))
	}
	if got := w.callsFrom(0, "RemoveVolume"); len(got) != 0 {
		t.Errorf("removed %v", got)
	}
}

// A good backup is a manual run kept without the volume; then the volume goes.
func TestDeleteVolumeBackupFirst(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	s3, srv := newFakeS3(t)
	v := w.dataVol(t)
	d := w.offBoxS3(t, "offsite", srv.URL)
	j, err := w.orch.DeleteVolume(ctx, v.ID, true)
	must(t, err)
	if got := w.wait(t, j.ID); got.State != "done" {
		t.Fatalf("job = %s, want done", got.State)
	}
	if _, err := w.orch.Volume(ctx, v.ID); !notFound(err) {
		t.Errorf("volume = %v, want gone", err)
	}
	rs, err := w.st.BackupRuns.ListByDest(ctx, d.ID)
	must(t, err)
	if len(rs) != 1 || rs[0].Trigger != "manual" || rs[0].VolumeID != nil || len(s3.keys(rs[0].ObjectKey)) != 1 {
		t.Errorf("runs = %+v", rs)
	}
}

func TestVolumeSafetyBackupRejectsCorruptArchive(t *testing.T) {
	for _, op := range []string{"wipe", "delete"} {
		t.Run(op, func(t *testing.T) {
			w := newWorld(t)
			ctx := context.Background()
			v := w.dataVol(t)
			// Docker reports success, but the archive has no gzip trailer.
			w.fake.TarOut = w.fake.TarOut[:len(w.fake.TarOut)-5]
			var j Job
			var err error
			if op == "wipe" {
				j, err = w.orch.WipeVolume(ctx, v.ID, false, true)
			} else {
				j, err = w.orch.DeleteVolume(ctx, v.ID, true)
			}
			must(t, err)
			if got := w.wait(t, j.ID); got.State != "failed" || !strings.Contains(got.Error, "verify backup of data at local") {
				t.Fatalf("job = %s %q", got.State, got.Error)
			}
			_, err = w.orch.Volume(ctx, v.ID)
			must(t, err)
			if got := w.callsFrom(0, "UntarVolume", "RemoveVolume"); len(got) != 0 {
				t.Fatalf("%s modified the volume: %v", op, got)
			}
			runs, err := w.st.BackupRuns.ListByVolume(ctx, v.ID)
			must(t, err)
			if len(runs) != 1 || runs[0].Status != backup.Failed {
				t.Fatalf("runs = %+v", runs)
			}
		})
	}
}

// Back up first goes where the volume's schedule last went when that is
// off-box, else the first off-box destination, else the local disk.
func TestBackupFirstDest(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	v := w.dataVol(t)
	d, err := w.orch.BackupFirstDest(ctx, v.ID)
	must(t, err)
	if d.Kind != backup.Local || destArg(d) != "" {
		t.Errorf("no off-box = %+v, want local", d)
	}
	_, srvA := newFakeS3(t)
	_, srvB := newFakeS3(t)
	a := w.offBoxS3(t, "first", srvA.URL)
	b := w.offBoxS3(t, "second", srvB.URL)
	if d, _ = w.orch.BackupFirstDest(ctx, v.ID); d.ID != a.ID {
		t.Errorf("first off-box = %s, want %s", d.ID, a.ID)
	}
	ss, _ := w.orch.BackupSchedules(ctx, v.ID)
	r, err := w.orch.backups.Start(ctx, backup.KindVolume, &v.ID, &ss[0].ID, b.ID, "schedule")
	must(t, err)
	_, err = w.orch.backups.Finish(ctx, r, "k.age", 1, nil)
	must(t, err)
	if d, _ = w.orch.BackupFirstDest(ctx, v.ID); d.ID != b.ID {
		t.Errorf("last scheduled = %s, want %s", d.ID, b.ID)
	}
}

// A wipe empties the data and keeps the volume, its cap, schedules and mounts.
func TestWipeVolume(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	v := w.dataVol(t)
	tl := w.mountedBy(t, "api", false) // mounted but stopped: no switch needed
	before := len(w.fake.Calls())
	j, err := w.orch.WipeVolume(ctx, v.ID, false, false)
	must(t, err)
	if got := w.wait(t, j.ID); got.State != "done" {
		t.Fatalf("job = %s", got.State)
	}
	if got := w.callsFrom(before, "UntarVolume", "Stop", "Start"); len(got) != 1 || got[0] != "UntarVolume "+v.Name {
		t.Errorf("calls = %v", got)
	}
	zr, err := gzip.NewReader(bytes.NewReader(w.fake.Untarred))
	must(t, err)
	b, err := io.ReadAll(zr)
	must(t, err)
	if len(b) != 1024 || len(bytes.Trim(b, "\x00")) != 0 {
		t.Errorf("wipe archive = %d bytes, want 1024 zero bytes (an empty tar)", len(b))
	}
	got, err := w.orch.Volume(ctx, v.ID)
	if err != nil || got.OrphanedAt != nil || got.MaxSizeMB == nil || *got.MaxSizeMB != 512 || got.Name != v.Name {
		t.Errorf("volume after wipe = %+v, %v", got, err)
	}
	if ss, _ := w.orch.BackupSchedules(ctx, v.ID); len(ss) != 1 {
		t.Errorf("%d schedules", len(ss))
	}
	if tt, _ := w.orch.tiles.Get(ctx, tl.ID); tt.Volumes != "data:/data" {
		t.Errorf("mounts = %q", tt.Volumes)
	}
}

func TestWipeVolumeRefusals(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	v := w.dataVol(t)
	w.mountedBy(t, "api", true)
	if _, err := w.orch.WipeVolume(ctx, v.ID, false, false); !conflict(err) || !strings.Contains(err.Error(), "in use by api") {
		t.Errorf("running mounter = %v", err)
	}
	if got := w.callsFrom(0, "UntarVolume", "Stop"); len(got) != 0 {
		t.Errorf("refused wipe touched %v", got)
	}
	if _, err := w.orch.WipeVolume(ctx, "nope", true, false); !notFound(err) {
		t.Errorf("unknown = %v", err)
	}

	// an instance's volume
	_, _, iv := w.pg(t, "pg")
	if _, err := w.orch.WipeVolume(ctx, iv.ID, true, false); !conflict(err) || !strings.Contains(err.Error(), "operated instance") {
		t.Errorf("instance volume = %v", err)
	}
	// a non-env scope
	ov := store.Volume{ID: uuid.NewString(), ScopeKind: "org", ScopeID: w.org, Slug: "shared", Name: "stackr-vol-org", CreatedAt: time.Now()}
	must(t, w.st.Volumes.Create(ctx, ov))
	if _, err := w.orch.WipeVolume(ctx, ov.ID, true, false); err == nil {
		t.Error("wiped an org volume")
	}
	// an orphan
	now := time.Now()
	orph := v
	orph.OrphanedAt = &now
	must(t, w.st.Volumes.Update(ctx, orph))
	if _, err := w.orch.WipeVolume(ctx, v.ID, true, false); !conflict(err) {
		t.Errorf("orphan = %v", err)
	}
	// a held volume: a live job
	must(t, w.st.Volumes.Update(ctx, v))
	_, err := w.orch.jobRows.Create(ctx, string(kindVolumeWipe), []string{"volume:" + v.ID}, "{}", nil, "")
	must(t, err)
	if _, err := w.orch.WipeVolume(ctx, v.ID, true, false); !conflict(err) || !strings.Contains(err.Error(), "busy") {
		t.Errorf("busy = %v", err)
	}
	if got := w.callsFrom(0, "UntarVolume", "Stop"); len(got) != 0 {
		t.Errorf("refused wipes touched %v", got)
	}
}

// With the switch the running mounters stop, the wipe runs, and only the
// replicas that ran start again.
func TestWipeVolumeStopsAndRestartsTiles(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	v := w.dataVol(t)
	w.mountedBy(t, "api", true)
	w.mountedBy(t, "idle", false)
	before := len(w.fake.Calls())
	j, err := w.orch.WipeVolume(ctx, v.ID, true, false)
	must(t, err)
	if got := w.wait(t, j.ID); got.State != "done" {
		t.Fatalf("job = %s", got.State)
	}
	want := []string{"Stop c-api", "UntarVolume " + v.Name, "Start c-api"}
	if got := w.callsFrom(before, "UntarVolume", "Stop", "Start"); !slices.Equal(got, want) {
		t.Errorf("calls = %v, want %v", got, want)
	}
}

// A restarting replica holds the volume too: without the switch it refuses the
// wipe, with it it stops and starts again.
func TestWipeVolumeCountsRestartingReplicas(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	v := w.dataVol(t)
	for _, name := range []string{"loop"} {
		tl := w.mountedBy(t, name, false)
		w.fake.Containers = append(w.fake.Containers, docker.Container{
			ID: "c-" + name, Name: "c-" + name, State: "restarting",
			Labels: map[string]string{tile.LabelTile: tl.ID, tile.LabelRole: "replica"},
		})
	}
	if _, err := w.orch.WipeVolume(ctx, v.ID, false, false); !conflict(err) || !strings.Contains(err.Error(), "in use by") {
		t.Fatalf("paused or restarting replica did not refuse: %v", err)
	}
	before := len(w.fake.Calls())
	j, err := w.orch.WipeVolume(ctx, v.ID, true, false)
	must(t, err)
	if got := w.wait(t, j.ID); got.State != "done" {
		t.Fatalf("job = %s", got.State)
	}
	got := w.callsFrom(before, "UntarVolume", "Stop", "Start")
	for _, want := range []string{"Stop c-loop", "Start c-loop"} {
		if !slices.Contains(got, want) {
			t.Errorf("calls %v miss %q", got, want)
		}
	}
}

// A failed backup cancels the wipe; the tiles it stopped start again.
func TestWipeVolumeBackupFirstFailure(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	v := w.dataVol(t)
	api := w.mountedBy(t, "api", true)
	w.deadS3(t)
	j, err := w.orch.WipeVolume(ctx, v.ID, true, true)
	must(t, err)
	got := w.wait(t, j.ID)
	if got.State != "failed" || !strings.Contains(got.Error, "nothing was wiped") {
		t.Fatalf("job = %s %q, want failed, nothing wiped", got.State, got.Error)
	}
	if calls := w.callsFrom(0, "UntarVolume"); len(calls) != 0 {
		t.Errorf("wiped anyway: %v", calls)
	}
	if calls := w.callsFrom(0, "Stop", "Start"); !slices.Equal(calls, []string{"Stop c-api", "Start c-api"}) {
		t.Errorf("tiles = %v, want stopped and started again", calls)
	}
	if off, err := w.orch.stoppedByUser(ctx, api); err != nil || off {
		t.Errorf("stoppedByUser = %v, %v: it was started again", off, err)
	}
}

// A wipe that fails part way leaves its running app stopped: it must not start
// on half deleted data. The job log and error say so.
func TestWipeVolumeFailureKeepsAppStopped(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	v := w.dataVol(t)
	api := w.mountedBy(t, "api", true)
	w.fake.Err = map[string]error{"UntarVolume": errors.New("disk full")}
	j, err := w.orch.WipeVolume(ctx, v.ID, true, false)
	must(t, err)
	got := w.wait(t, j.ID)
	if got.State != "failed" || !strings.Contains(got.Error, "Not started again: api. The wipe of data failed and may have deleted part of it.") {
		t.Fatalf("job = %s %q, want failed with api left stopped", got.State, got.Error)
	}
	if calls := w.callsFrom(0, "Stop", "Start"); !slices.Equal(calls, []string{"Stop c-api"}) {
		t.Errorf("tiles = %v, want stopped and not started", calls)
	}
	if _, l, err := w.orch.PollJob(ctx, j.ID, 0); err != nil || !strings.Contains(string(l.Chunk), "Not started again: api.") {
		t.Errorf("job log = %q, %v, want the same line", l.Chunk, err)
	}
	// a disk check or move does not start it either
	if off, err := w.orch.stoppedByUser(ctx, api); err != nil || !off {
		t.Errorf("stoppedByUser = %v, %v, want true", off, err)
	}
}

// A panic in the wipe leaves the app stopped too.
func TestWipeVolumePanicKeepsAppStopped(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	v := w.dataVol(t)
	w.mountedBy(t, "api", true)
	w.fake.OnUntar = func(string) { panic("wipe") }
	j, err := w.orch.WipeVolume(ctx, v.ID, true, false)
	must(t, err)
	if got := w.wait(t, j.ID); got.State != "failed" {
		t.Fatalf("job = %s %q, want failed", got.State, got.Error)
	}
	if calls := w.callsFrom(0, "Stop", "Start"); !slices.Equal(calls, []string{"Stop c-api"}) {
		t.Errorf("tiles = %v, want stopped and not started", calls)
	}
}

// A replica a backup holds paused is not stopped under it: the wipe refuses.
func TestWipeVolumeRefusesPausedByBackup(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	v := w.dataVol(t)
	w.mountedBy(t, "api", true)
	w.fake.Locked(func() { w.fake.Containers[len(w.fake.Containers)-1].State = "paused" })
	j, err := w.orch.WipeVolume(ctx, v.ID, true, false)
	must(t, err)
	got := w.wait(t, j.ID)
	if got.State != "failed" || !strings.Contains(got.Error, "api is paused by a backup. Try again when it is done.") {
		t.Fatalf("job = %s %q", got.State, got.Error)
	}
	if calls := w.callsFrom(0, "Stop", "UntarVolume"); len(calls) != 0 {
		t.Errorf("touched anyway: %v", calls)
	}
}

// A good backup then the wipe, with a manual run kept.
func TestWipeVolumeBackupFirst(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	_, srv := newFakeS3(t)
	v := w.dataVol(t)
	w.offBoxS3(t, "offsite", srv.URL)
	j, err := w.orch.WipeVolume(ctx, v.ID, false, true)
	must(t, err)
	if got := w.wait(t, j.ID); got.State != "done" {
		t.Fatalf("job = %s %s", got.State, got.Error)
	}
	if rs, _ := w.orch.BackupRuns(ctx, v.ID); len(rs) != 1 || rs[0].Trigger != "manual" {
		t.Errorf("runs = %+v", rs)
	}
	tar := slices.Index(w.callsFrom(0, "TarVolume", "UntarVolume"), "UntarVolume "+v.Name)
	if tar != 1 {
		t.Errorf("backup then wipe expected, got %v", w.callsFrom(0, "TarVolume", "UntarVolume"))
	}
}

// If the tiles a wipe stopped do not start again, the job says so.
func TestWipeVolumeReportsTilesThatDoNotStart(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	v := w.dataVol(t)
	w.mountedBy(t, "api", true)
	w.fake.Err = map[string]error{"Start": errors.New("daemon says no")}
	j, err := w.orch.WipeVolume(ctx, v.ID, true, false)
	must(t, err)
	got := w.wait(t, j.ID)
	if got.State != "failed" || !strings.Contains(got.Error, "did not start again") || !strings.Contains(got.Error, "api") {
		t.Fatalf("job = %s %q, want a clear start failure naming api", got.State, got.Error)
	}
	if calls := w.callsFrom(0, "UntarVolume"); len(calls) != 1 {
		t.Errorf("wipe calls = %v", calls)
	}
}

// A removed volume (a stack file dropped it) comes back; the rest is refused.
func TestRestoreVolume(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	v := w.dataVol(t)
	if err := w.orch.RestoreVolume(ctx, v.ID); !conflict(err) {
		t.Errorf("live volume = %v", err)
	}
	if err := w.orch.RestoreVolume(ctx, "nope"); !notFound(err) {
		t.Errorf("unknown = %v", err)
	}
	_, err := w.orch.volumes.Orphan(ctx, v)
	must(t, err)
	must(t, w.orch.RestoreVolume(ctx, v.ID))
	got, err := w.orch.Volume(ctx, v.ID)
	if err != nil || got.OrphanedAt != nil {
		t.Fatalf("after restore = %+v, %v", got, err)
	}
	if vs, _ := w.orch.ListEnvVolumes(ctx, w.env); len(vs.Volumes) != 1 {
		t.Errorf("listed = %d", len(vs.Volumes))
	}

	hold := moveHold
	got.OrphanedAt = &hold
	must(t, w.st.Volumes.Update(ctx, got))
	if err := w.orch.RestoreVolume(ctx, v.ID); !conflict(err) {
		t.Errorf("old copy = %v", err)
	}
	must(t, w.st.Environments.Delete(ctx, w.env)) // its env goes: nothing to restore into
	if err := w.orch.RestoreVolume(ctx, v.ID); err == nil {
		t.Error("restored into a gone environment")
	}
}

// Deleting the instance clears instance_id on its volumes (ON DELETE SET NULL);
// the volume still must not be restorable as a plain removed one.
func TestRestoreVolumeRefusesInstanceVolumeAfterInstanceGone(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	tl, m, v := w.pg(t, "pg")
	_, err := w.orch.volumes.Orphan(ctx, v)
	must(t, err)
	must(t, w.st.Tiles.Delete(ctx, tl.ID))
	if err := w.st.OperatedInstances.Delete(ctx, m.ID); err != nil && !notFound(err) {
		t.Fatal(err)
	}
	got, err := w.orch.Volume(ctx, v.ID)
	must(t, err)
	if got.InstanceID != nil {
		t.Skipf("instance_id still %v: the store does not clear it here", *got.InstanceID)
	}
	if err := w.orch.RestoreVolume(ctx, v.ID); !conflict(err) || !strings.Contains(err.Error(), "operated instance") {
		t.Errorf("restore after the instance went = %v", err)
	}
}

// The refusal follows the from_instance marker, not the name: a user volume
// called app-data or x-wal restores.
func TestRestoreVolumeUserVolumeWithInstanceLikeName(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	for _, sl := range []string{"app-data", "redis-data", "x-wal"} {
		v := w.dataVol(t)
		v.Slug = sl
		must(t, w.st.Volumes.Update(ctx, v))
		_, err := w.orch.volumes.Orphan(ctx, v)
		must(t, err)
		if err := w.orch.RestoreVolume(ctx, v.ID); err != nil {
			t.Errorf("restore %s = %v", sl, err)
		}
	}
}

func TestRestoreVolumeRefusesInstanceVolume(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	_, _, v := w.pg(t, "pg")
	_, err := w.orch.volumes.Orphan(ctx, v)
	must(t, err)
	if err := w.orch.RestoreVolume(ctx, v.ID); !conflict(err) {
		t.Errorf("instance orphan = %v", err)
	}
}

// A live backup of another volume that stops the same tile blocks the wipe:
// the backup would start the tile again mid-wipe.
func TestWipeVolumeRefusedWhileOtherVolumeBackupHoldsTile(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	v := w.dataVol(t)
	tl := w.mountedBy(t, "api", false)
	other, _, err := w.orch.DeclareEnvVolume(ctx, w.env, "logs")
	must(t, err)
	_, _, err = w.orch.UpdateTile(ctx, tl.ID, func(x *Tile) error { x.Volumes = "data:/data\nlogs:/logs"; return nil })
	must(t, err)
	p, _ := json.Marshal(backupJob{VolumeID: other.ID, Mode: backup.Pause})
	must(t, w.orch.store.Jobs.Create(ctx, store.Job{
		ID: uuid.NewString(), Kind: string(kindBackup), State: job.Running,
		LockSet: store.StringList{"volume:" + other.ID}, Payload: string(p), CreatedAt: time.Now(),
	}))
	_, err = w.orch.WipeVolume(ctx, v.ID, false, false)
	if err == nil || !strings.Contains(err.Error(), "api is stopped by a backup of logs. Try again when it is done.") {
		t.Fatalf("err = %v", err)
	}
}

// A scheduled backup's payload has no mode: the schedule's decides.
func TestWipeVolumeScheduledBackupModeFromSchedule(t *testing.T) {
	t.Parallel()
	for mode, refused := range map[string]bool{backup.Live: false, backup.Pause: true} {
		w := newWorld(t)
		ctx := context.Background()
		v := w.dataVol(t)
		tl := w.mountedBy(t, "api", false)
		other, _, err := w.orch.DeclareEnvVolume(ctx, w.env, "logs")
		must(t, err)
		_, _, err = w.orch.UpdateTile(ctx, tl.ID, func(x *Tile) error { x.Volumes = "data:/data\nlogs:/logs"; return nil })
		must(t, err)
		must(t, w.orch.store.BackupSchedules.Create(ctx, store.BackupSchedule{ID: "sch", VolumeID: other.ID, Method: "tar",
			Cron: "0 3 * * *", Timezone: "UTC", Keep: 1, Mode: mode, CreatedAt: time.Now()}))
		p, _ := json.Marshal(backupJob{VolumeID: other.ID, ScheduleID: "sch"})
		must(t, w.orch.store.Jobs.Create(ctx, store.Job{
			ID: uuid.NewString(), Kind: string(kindBackup), State: job.Queued,
			LockSet: store.StringList{"volume:" + other.ID}, Payload: string(p), CreatedAt: time.Now(),
		}))
		_, err = w.orch.WipeVolume(ctx, v.ID, false, false)
		if got := err != nil && strings.Contains(err.Error(), "is stopped by a backup"); got != refused {
			t.Errorf("mode %s: refused=%v err=%v", mode, got, err)
		}
	}
}

// The wipe note outlives any number of newer jobs.
func TestVolumeDataJobsSurvivesNewerJobs(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	v := w.dataVol(t)
	p, _ := json.Marshal(volumeDataJob{VolumeID: v.ID})
	j, err := w.orch.jobRows.Create(ctx, string(kindVolumeWipe), []string{"volume:" + v.ID}, string(p), nil, t.TempDir())
	must(t, err)
	must(t, w.orch.jobRows.Finish(ctx, j, job.Failed, "boom"))
	for range 210 {
		nj, err := w.orch.jobRows.Create(ctx, string(kindBackup), []string{"x"}, "{}", nil, t.TempDir())
		must(t, err)
		must(t, w.orch.jobRows.Finish(ctx, nj, job.Done, ""))
	}
	got := mustVal(w.orch.VolumeDataJobs(ctx))
	if got[v.ID].ID != j.ID {
		t.Fatalf("job lost: %+v", got[v.ID])
	}
}

func mustVal[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}
