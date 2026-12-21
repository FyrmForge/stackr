package move

import (
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

func TestBackupVolumesIncludesUnusedAndRefusesUnsupportedData(t *testing.T) {
	now := time.Now()
	instance := "db"
	rows := []store.Volume{
		{ID: "v1", Name: "v-env-data", Slug: "data", ScopeKind: "env", ScopeID: "env"},
		{ID: "v2", Name: "v-env-unused", Slug: "unused", ScopeKind: "env", ScopeID: "env"},
		{ID: "v3", Name: "v-env-orphan", Slug: "orphan", ScopeKind: "env", ScopeID: "env", OrphanedAt: &now},
	}
	web := store.Tile{ID: "web", Slug: "web", EnvironmentID: "env", Kind: tile.Image, Volumes: "data:/data:ro"}
	got, err := BackupVolumes("env", []store.Tile{web}, rows)
	if err != nil || len(got) != 2 || got[0].ID != "v1" || got[1].ID != "v2" {
		t.Fatalf("volume inventory = %+v, error = %v", got, err)
	}
	for _, tt := range []struct {
		name, kind, mounts, reason string
	}{
		{"host bind", tile.Image, "host:/srv/data:/data:ro", "host directory"},
		{"network share", tile.Image, "share:files/data:/data", "network share"},
		{"malformed mount", tile.Image, "data:", "cannot verify"},
		{"missing volume", tile.Image, "missing:/data", "outside this move"},
		{"orphaned volume", tile.Image, "orphan:/data", "outside this move"},
		{"instance without a volume row", tile.Operated, "", "operated data"},
		{"external database slice", tile.Slice, "", "operated data"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			app := web
			app.Kind, app.Volumes = tt.kind, tt.mounts
			if _, err := BackupVolumes("env", []store.Tile{app}, rows); err == nil || !strings.Contains(err.Error(), tt.reason) {
				t.Fatalf("preflight = %v, want %q", err, tt.reason)
			}
		})
	}
	rows[1].InstanceID = &instance
	if _, err := BackupVolumes("env", nil, rows); err == nil || !strings.Contains(err.Error(), "operated data") {
		t.Fatalf("unmounted instance data = %v", err)
	}
}

func TestCheckBackupStorage(t *testing.T) {
	for _, tt := range []struct {
		name, reason string
		edit         func(*SourceInventory, *[]docker.VolumeInfo, *uint64)
	}{
		{"ready", "", nil},
		{"missing source", "source storage", func(src *SourceInventory, _ *[]docker.VolumeInfo, _ *uint64) { src.Volumes = nil }},
		{"foreign source", "source storage", func(src *SourceInventory, _ *[]docker.VolumeInfo, _ *uint64) { src.Volumes[0].Labels = nil }},
		{"unsupported driver", "source storage", func(src *SourceInventory, _ *[]docker.VolumeInfo, _ *uint64) { src.Volumes[0].Driver = "plugin" }},
		{"local driver with host mount", "source storage", func(src *SourceInventory, _ *[]docker.VolumeInfo, _ *uint64) {
			src.Volumes[0].Options = map[string]string{"type": "none", "o": "bind", "device": "/srv/data"}
		}},
		{"unknown size", "read the size", func(src *SourceInventory, _ *[]docker.VolumeInfo, _ *uint64) { src.Volumes[0].SizeBytes = -1 }},
		{"target collision", "already exists", func(src *SourceInventory, dst *[]docker.VolumeInfo, _ *uint64) { *dst = src.Volumes }},
		{"insufficient space", "not enough space", func(_ *SourceInventory, _ *[]docker.VolumeInfo, free *uint64) { *free = 45 }},
		{"untracked runtime volume", "outside this move", func(src *SourceInventory, _ *[]docker.VolumeInfo, _ *uint64) {
			src.Volumes = append(src.Volumes, docker.VolumeInfo{Name: "anonymous", UsedBy: []string{"web-1"}})
		}},
		{"volume has external holder", "outside the environment", func(src *SourceInventory, _ *[]docker.VolumeInfo, _ *uint64) {
			src.Volumes[0].UsedBy = append(src.Volumes[0].UsedBy, "external")
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tiles := []store.Tile{{ID: "web"}}
			volumes := []store.Volume{{ID: "v1", Name: "data"}, {ID: "v2", Name: "unused"}}
			source := SourceInventory{Volumes: []docker.VolumeInfo{
				{Name: "data", Driver: "local", SizeBytes: 40, Labels: map[string]string{"stackr.volume": "v1"}, UsedBy: []string{"web-1"}},
				{Name: "unused", Driver: "local", SizeBytes: 10, Labels: map[string]string{"stackr.volume": "v2"}},
			}, Containers: []docker.Container{{Name: "web-1", State: "running", Labels: map[string]string{tile.LabelTile: "web"}}}}
			var target []docker.VolumeInfo
			free := uint64(50)
			if tt.edit != nil {
				tt.edit(&source, &target, &free)
			}
			bytes, err := CheckBackupStorage(tiles, volumes, source, target, free)
			if tt.reason == "" {
				if bytes != 50 || err != nil {
					t.Fatalf("source bytes = %d, error = %v", bytes, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tt.reason) {
				t.Fatalf("preflight = %v, want %q", err, tt.reason)
			}
		})
	}
}

func TestCheckSourceStoppedRejectsAnyLiveApplicationContainer(t *testing.T) {
	tiles := []store.Tile{{ID: "web"}}
	volumes := []store.Volume{{ID: "v1", Name: "data"}}
	source := SourceInventory{Volumes: []docker.VolumeInfo{
		{Name: "data", Driver: "local", Labels: map[string]string{"stackr.volume": "v1"}, HeldBy: []string{"web-1"}},
	}, Containers: []docker.Container{{Name: "web-1", State: "exited", Labels: map[string]string{tile.LabelTile: "web", tile.LabelRole: "run"}}}}
	if err := CheckSourceStopped(tiles, volumes, source); err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"", "running", "paused", "restarting"} {
		source.Containers[0].State = state
		if err := CheckSourceStopped(tiles, volumes, source); err == nil {
			t.Errorf("container in state %q passed the source-stop check", state)
		}
	}
	source.Containers[0].State = "exited"
	source.Volumes[0].UsedBy = []string{"web-1"} // state changed between the two inventories
	if err := CheckSourceStopped(tiles, volumes, source); err == nil {
		t.Error("a running volume holder passed the source-stop check")
	}
	source.Volumes[0].UsedBy = nil
	source.Volumes[0].Options = map[string]string{"type": "nfs"}
	if err := CheckSourceStopped(tiles, volumes, source); err == nil {
		t.Error("a network volume passed the source-stop check")
	}
}

func TestMoveRestorePreconditions(t *testing.T) {
	volumes := []store.Volume{{ID: "v1", Name: "data"}, {ID: "v2", Name: "unused"}}
	if err := CheckBackupSet(volumes, map[string]string{"v1": "r1", "v2": "r2"}); err != nil {
		t.Fatal(err)
	}
	for _, runs := range []map[string]string{
		{"v1": "r1"}, {"v1": "r1", "extra": "r3"}, {"v1": "r1", "v2": "r1"}, {"v1": "r1", "v2": "r2", "extra": "r3"},
	} {
		if err := CheckBackupSet(volumes, runs); err == nil {
			t.Errorf("invalid backup set was accepted: %v", runs)
		}
	}
	target := docker.VolumeInfo{Name: "data", Driver: "local", Labels: RestoreVolumeLabels("move-1", "v1")}
	if err := CheckRestoreVolume("move-1", volumes[0], target); err != nil {
		t.Fatal(err)
	}
	if err := CheckRestoreVolume("move-2", volumes[0], target); err == nil {
		t.Error("another move's volume was accepted")
	}
	for _, size := range []int64{-1, 1} {
		target.SizeBytes = size
		if err := CheckRestoreVolume("move-1", volumes[0], target); err == nil {
			t.Errorf("a target with size %d was accepted", size)
		}
	}
	target.SizeBytes, target.HeldBy = 0, []string{"another-container"}
	if err := CheckRestoreVolume("move-1", volumes[0], target); err == nil {
		t.Error("a held target volume was accepted")
	}
	target.HeldBy = nil
	target.Options = map[string]string{"type": "nfs"}
	if err := CheckRestoreVolume("move-1", volumes[0], target); err == nil {
		t.Error("a network target volume was accepted")
	}
}
