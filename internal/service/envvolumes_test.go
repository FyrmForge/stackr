package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// The env's Volumes row: declare, a second of the same name refused, a
// tile may mount only a declared one, remove refused while mounted (the
// tile named), then orphaned and gone from the list, and declaring it
// again takes the data back.
func TestEnvVolumes(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	api := w.tile(t, "api", false)

	if _, _, err := w.orch.UpdateTile(ctx, api.ID, func(t *Tile) error { t.Volumes = "data:/data"; return nil }); !invalidOn(err, "volumes", "does not declare data") {
		t.Fatalf("undeclared mount = %v", err)
	}
	if _, err := w.orch.CreateTile(ctx, Tile{StackID: w.stack, EnvironmentID: w.env, Name: "web", Kind: "image", ImageRef: "nginx:1", Volumes: "data:/data"}); !invalidOn(err, "volumes", "does not declare data") {
		t.Fatalf("create with an undeclared mount = %v", err)
	}
	v, adopted, err := w.orch.DeclareEnvVolume(ctx, w.env, "data")
	must(t, err)
	if adopted {
		t.Error("a new volume reads as adopted")
	}
	if _, _, err := w.orch.DeclareEnvVolume(ctx, w.env, "data"); !invalidOn(err, "volume", "already has") {
		t.Errorf("duplicate = %v", err)
	}
	for name, says := range map[string]string{"Bad Name": "Use lower-case", "": "Enter a name.", strings.Repeat("a", 41): "40 characters"} {
		if _, _, err := w.orch.DeclareEnvVolume(ctx, w.env, name); !invalidOn(err, "volume", says) {
			t.Errorf("name %q = %v", name, err)
		}
	}
	// a share the org does not have is refused like an undeclared volume,
	// on its own line
	_, _, err = w.orch.UpdateTile(ctx, api.ID, func(t *Tile) error { t.Volumes = "data:/data\nshare:nope/x:/s"; return nil })
	if bads := errs.Invalids(err); len(bads) != 1 || bads[0].Line != 2 || !strings.Contains(bads[0].Msg, "no share nope") {
		t.Errorf("missing share = %+v", bads)
	}
	_, _, err = w.orch.UpdateTile(ctx, api.ID, func(t *Tile) error { t.Volumes = "data:/data:ro"; return nil })
	must(t, err)

	vs, err := w.orch.ListEnvVolumes(ctx, w.env)
	must(t, err)
	if len(vs.Volumes) != 1 || vs.Managed || strings.Join(vs.Volumes[0].MountedBy, ",") != "api" {
		t.Fatalf("list = %+v", vs)
	}
	if _, err := w.orch.RemoveEnvVolume(ctx, w.env, v.ID, false); err == nil || !strings.Contains(err.Error(), "mounted by api") {
		t.Fatalf("remove in use = %v", err)
	}
	if _, err := w.orch.RemoveEnvVolume(ctx, "other-env", v.ID, false); err == nil {
		t.Error("removed through another env")
	}

	_, _, err = w.orch.UpdateTile(ctx, api.ID, func(t *Tile) error { t.Volumes = ""; return nil })
	must(t, err)
	_, err = w.orch.RemoveEnvVolume(ctx, w.env, v.ID, false)
	must(t, err)
	if vs, _ := w.orch.ListEnvVolumes(ctx, w.env); len(vs.Volumes) != 0 {
		t.Errorf("orphan still listed: %+v", vs.Volumes)
	}
	if _, err := w.orch.Volume(ctx, v.ID); !errors.Is(err, errs.ErrNotFound) {
		t.Errorf("removed volume = %v, want deleted at once", err)
	}
	// a stack file removal still orphans: the same name takes it back
	v, _, err = w.orch.DeclareEnvVolume(ctx, w.env, "data")
	must(t, err)
	_, err = w.orch.volumes.Orphan(ctx, v)
	must(t, err)
	// an orphan is no longer declared for a tile
	if _, _, err := w.orch.UpdateTile(ctx, api.ID, func(t *Tile) error { t.Volumes = "data:/data"; return nil }); !invalidOn(err, "volumes", "data") {
		t.Errorf("orphan mount = %v", err)
	}
	back, adopted, err := w.orch.DeclareEnvVolume(ctx, w.env, "data")
	if err != nil || !adopted || back.ID != v.ID {
		t.Errorf("re-declare = %+v %v %v, want the orphan adopted", back, adopted, err)
	}
	// a tile whose delete is queued no longer holds the volume
	_, _, err = w.orch.UpdateTile(ctx, api.ID, func(t *Tile) error { t.Volumes = "data:/data"; return nil })
	must(t, err)
	_, err = w.orch.DeleteTile(ctx, api.ID)
	must(t, err)
	if ts, err := w.orch.Tiles(ctx, w.env); err != nil || len(ts) != 1 {
		t.Fatalf("tile gone before its delete ran: %d %v", len(ts), err)
	}
	if _, err := w.orch.RemoveEnvVolume(ctx, w.env, v.ID, false); err != nil {
		t.Errorf("remove after the tile's delete = %v", err)
	}
}

// An operated instance's volume is listed as its own, never removable; a
// config-managed stack's env volumes are its file's.
func TestEnvVolumesOwnedAndOperated(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	_, err := w.orch.CreateOperatedTile(ctx, Tile{EnvironmentID: w.env, Name: "pg"}, "postgres", 0)
	must(t, err)
	ms, err := w.orch.OperatedInstances(ctx, w.env)
	must(t, err)
	must(t, w.st.Volumes.Create(ctx, store.Volume{ID: "v-pg", ScopeKind: "env", ScopeID: w.env, InstanceID: &ms[0].ID, Slug: "pgdata", Name: "stackr-vol-v-pg", CreatedAt: time.Now()}))
	vs, err := w.orch.ListEnvVolumes(ctx, w.env)
	must(t, err)
	if len(vs.Volumes) != 1 || vs.Volumes[0].OwnedBy != "pg" {
		t.Fatalf("instance volume = %+v", vs.Volumes)
	}
	if _, err := w.orch.RemoveEnvVolume(ctx, w.env, "v-pg", false); err == nil {
		t.Error("removed an instance's volume")
	}
	if _, _, err := w.orch.DeclareEnvVolume(ctx, w.env, "pgdata"); err == nil {
		t.Error("declare took over an instance's volume")
	}
	if ms, _ := w.orch.MountableVolumes(ctx, w.env); len(ms) != 0 {
		t.Errorf("mountable = %v, want the instance's left out", ms)
	}

	st, err := w.st.Stacks.Get(ctx, w.stack)
	must(t, err)
	st.ConfigRepo = "https://github.com/acme/shop"
	must(t, w.st.Stacks.Update(ctx, st))
	if _, _, err := w.orch.DeclareEnvVolume(ctx, w.env, "uploads"); !conflict(err) {
		t.Errorf("declare on a config-managed stack = %v", err)
	}
	if vs, _ := w.orch.ListEnvVolumes(ctx, w.env); !vs.Managed {
		t.Error("config-managed not flagged")
	}
}

func invalidOn(err error, field, words string) bool {
	for _, bad := range errs.Invalids(err) {
		if bad.Field == field && strings.Contains(bad.Msg, words) {
			return true
		}
	}
	return false
}

func conflict(err error) bool {
	_, ok := errs.IsConflict(err)
	return ok && !errors.Is(err, errs.ErrNotFound)
}

// Create sets the cap and schedule with the volume, a bad one creates
// nothing; Mount appends a line to a tile of the env and refuses the rest.
func TestCreateAndMountVolume(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	two := int64(2048)
	if _, _, err := w.orch.CreateEnvVolume(ctx, w.env, EnvVolumeSpec{Name: "bad", Cron: "nope"}); !invalidOn(err, "schedule", "not a cron") {
		t.Fatalf("bad cron = %v", err)
	}
	if _, _, err := w.orch.CreateEnvVolume(ctx, w.env, EnvVolumeSpec{Name: "bad", Cron: "99 99 * * *"}); !invalidOn(err, "schedule", "not a cron line: ") {
		t.Fatalf("out of range cron = %v", err)
	}
	if vs, _ := w.orch.ListEnvVolumes(ctx, w.env); len(vs.Volumes) != 0 {
		t.Fatalf("a refusal left %d volumes", len(vs.Volumes))
	}
	v, _, err := w.orch.CreateEnvVolume(ctx, w.env, EnvVolumeSpec{Name: "data", CapMB: &two, Cron: "0 3 * * *", Keep: 3})
	must(t, err)
	if got, _ := w.orch.Volume(ctx, v.ID); got.MaxSizeMB == nil || *got.MaxSizeMB != 2048 {
		t.Errorf("cap = %v", got.MaxSizeMB)
	}
	if c, k, n, _ := w.orch.volumeBackup(ctx, v.ID); c != "0 3 * * *" || k != 3 || n != 1 {
		t.Errorf("schedule = %q %d %d", c, k, n)
	}

	api := w.tile(t, "api", false)
	if _, _, err := w.orch.MountVolume(ctx, v.ID, api.ID, "relative", false); !invalidOn(err, "path", "") {
		t.Errorf("relative path = %v", err)
	}
	if _, _, err := w.orch.MountVolume(ctx, v.ID, api.ID, "/data", true); err != nil {
		t.Fatal(err)
	}
	if got, _ := w.orch.tiles.Get(ctx, api.ID); got.Volumes != "data:/data:ro" {
		t.Errorf("volumes = %q", got.Volumes)
	}
	if _, _, err := w.orch.MountVolume(ctx, v.ID, api.ID, "/data", false); err == nil {
		t.Error("the same path twice was accepted")
	}
}

func TestUpdateTileNewVolumesRefusedRetries(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	api := w.tile(t, "api", false)
	refuse := func(*Tile) error { return errs.Invalidf("volumes", "no") }
	if _, _, err := w.orch.UpdateTileNewVolumes(ctx, api.ID, []string{"data"}, refuse); err == nil {
		t.Fatal("refused edit saved")
	}
	// the declared volume stands (no delete that could race another save)
	mount := func(t *Tile) error { t.Volumes = "data:/data"; return nil }
	for range 2 { // the second save finds the volume live, which is fine
		if _, _, err := w.orch.UpdateTileNewVolumes(ctx, api.ID, []string{"data"}, mount); err != nil {
			t.Fatal(err)
		}
	}
	if vs, _ := w.orch.ListEnvVolumes(ctx, w.env); len(vs.Volumes) != 1 {
		t.Fatalf("volumes = %d", len(vs.Volumes))
	}
}

func TestAddBackupScheduleRefusesBadCron(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	ctx := context.Background()
	v, _, err := w.orch.DeclareEnvVolume(ctx, w.env, "data")
	must(t, err)
	if _, err := w.orch.AddBackupSchedule(ctx, v.ID, ScheduleSpec{Cron: "99 99 * * *", Keep: 3}); !invalidOn(err, "schedule", "not a cron line: ") {
		t.Fatalf("bad cron = %v", err)
	}
	if _, _, n, _ := w.orch.volumeBackup(ctx, v.ID); n != 0 {
		t.Fatalf("a refusal left %d schedules", n)
	}
}
