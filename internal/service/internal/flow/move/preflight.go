package move

import (
	"slices"
	"strings"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/docker"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// BackupVolumes builds the first-release cold-move inventory from the env's
// full tile and volume lists. Include unused and stopped volumes. Orphans
// have separate ownership and retention and stay on their source node.
func BackupVolumes(envID string, tiles []store.Tile, rows []store.Volume) ([]store.Volume, error) {
	var volumes []store.Volume
	bySlug := make(map[string]bool, len(rows))
	ids := make(map[string]bool, len(rows))
	names := make(map[string]bool, len(rows))
	for _, v := range rows {
		if v.OrphanedAt != nil {
			continue
		}
		if v.ScopeKind != "env" || v.ScopeID != envID || v.ID == "" || v.Name == "" || v.Slug == "" || ids[v.ID] || names[v.Name] || bySlug[v.Slug] {
			return nil, errs.Refusedf("Cannot verify ownership of volume %s for this move", v.Slug)
		}
		if v.InstanceID != nil || v.FromInstance {
			return nil, errs.Refusedf("Volume %s holds operated data, which this move cannot protect", v.Slug)
		}
		bySlug[v.Slug], ids[v.ID], names[v.Name] = true, true, true
		volumes = append(volumes, v)
	}
	for _, t := range tiles {
		if t.EnvironmentID != envID || t.ID == "" {
			return nil, errs.Refusedf("Cannot verify ownership of tile %s for this move", t.Slug)
		}
		if t.Kind == tile.Operated || t.Kind == tile.Slice {
			return nil, errs.Refusedf("Tile %s uses operated data, which this move cannot protect", t.Slug)
		}
		for _, line := range tile.Lines(t.Volumes) {
			m, err := tile.ParseMount(line)
			if err != nil {
				return nil, errs.Refusedf("Tile %s has a storage mount this move cannot verify", t.Slug)
			}
			switch m.Kind {
			case tile.MountHost:
				return nil, errs.Refusedf("Tile %s mounts a host directory, which this move cannot protect", t.Slug)
			case tile.MountShare:
				return nil, errs.Refusedf("Tile %s mounts a network share, which this move cannot protect", t.Slug)
			case tile.MountVolume:
				if !bySlug[m.Volume] {
					return nil, errs.Refusedf("Tile %s mounts volume %s outside this move's inventory", t.Slug, m.Volume)
				}
			}
		}
	}
	slices.SortFunc(volumes, func(a, b store.Volume) int { return strings.Compare(a.ID, b.ID) })
	return volumes, nil
}

// SourceInventory contains the complete live source inventory. Include Docker
// volumes without a Stackr row and stopped containers.
type SourceInventory struct {
	Volumes    []docker.VolumeInfo
	Containers []docker.Container
}

// CheckBackupStorage checks fresh Docker inventories from both nodes before
// anything stops. It returns the total source data size for the archive
// destination check. An unreadable inventory must be rejected by the caller.
func CheckBackupStorage(tiles []store.Tile, volumes []store.Volume, source SourceInventory, target []docker.VolumeInfo, targetFree uint64) (uint64, error) {
	if err := source.checkCoverage(tiles, volumes); err != nil {
		return 0, err
	}
	src, dst := volumesByName(source.Volumes), volumesByName(target)
	var bytes uint64
	for _, v := range volumes {
		info, ok := src[v.Name]
		if !ok || info.Labels["stackr.volume"] != v.ID || info.Driver != "local" || len(info.Options) != 0 {
			return 0, errs.Refusedf("Cannot verify source storage for volume %s", v.Slug)
		}
		if info.SizeBytes < 0 {
			return 0, errs.Refusedf("Cannot read the size of volume %s", v.Slug)
		}
		if _, exists := dst[v.Name]; exists {
			return 0, errs.Conflictf("Volume %s already exists on the destination", v.Slug)
		}
		if uint64(info.SizeBytes) > targetFree-bytes {
			return 0, errs.Refusedf("There is not enough space on the destination for volume %s", v.Slug)
		}
		bytes += uint64(info.SizeBytes)
	}
	return bytes, nil
}

// CheckSourceStopped verifies the current source inventory before a cold
// backup. The caller holds the environment pause and supplies every source
// container, including jobs, parked replicas and containers outside Stackr.
func CheckSourceStopped(tiles []store.Tile, volumes []store.Volume, source SourceInventory) error {
	if err := source.checkCoverage(tiles, volumes); err != nil {
		return err
	}
	stopped := make(map[string]bool)
	for _, c := range source.tileContainers(tiles) {
		switch c.State {
		case "created", "exited", "dead":
			stopped[c.ID] = true
			if c.Name != "" {
				stopped[c.Name] = true
			}
		default:
			return errs.Refusedf("Source container %s is %s", c.Name, c.State)
		}
	}
	byName := volumesByName(source.Volumes)
	for _, v := range volumes {
		info, ok := byName[v.Name]
		if !ok || info.Labels["stackr.volume"] != v.ID || info.Driver != "local" || len(info.Options) != 0 {
			return errs.Refusedf("Cannot verify source storage for volume %s", v.Slug)
		}
		if len(info.UsedBy) != 0 {
			return errs.Refusedf("Source volume %s still has running holders", v.Slug)
		}
		for _, holder := range info.HeldBy {
			if !stopped[holder] {
				return errs.Refusedf("Source volume %s has a holder outside the stopped environment", v.Slug)
			}
		}
	}
	return nil
}

func (s SourceInventory) tileContainers(tiles []store.Tile) []docker.Container {
	ids := make(map[string]bool, len(tiles))
	for _, t := range tiles {
		ids[t.ID] = true
	}
	var containers []docker.Container
	for _, c := range s.Containers {
		if ids[c.Labels[tile.LabelTile]] {
			containers = append(containers, c)
		}
	}
	return containers
}

func (s SourceInventory) checkCoverage(tiles []store.Tile, volumes []store.Volume) error {
	known := make(map[string]bool, len(volumes))
	for _, v := range volumes {
		known[v.Name] = true
	}
	holders := make(map[string]bool)
	for _, c := range s.tileContainers(tiles) {
		holders[c.ID] = true
		if c.Name != "" {
			holders[c.Name] = true
		}
	}
	for _, v := range s.Volumes {
		for _, users := range [][]string{v.UsedBy, v.HeldBy} {
			if known[v.Name] && slices.ContainsFunc(users, func(holder string) bool { return !holders[holder] }) {
				return errs.Refusedf("Source Docker volume %s has a holder outside the environment", v.Name)
			}
			if !known[v.Name] && slices.ContainsFunc(users, func(holder string) bool { return holders[holder] }) {
				return errs.Refusedf("A tile mounts Docker volume %s outside this move's inventory", v.Name)
			}
		}
	}
	return nil
}

// CheckBackupSet requires exactly one recorded run for every approved source
// volume. Each run's ownership and archive still need to be verified.
func CheckBackupSet(volumes []store.Volume, runs map[string]string) error {
	if len(runs) != len(volumes) {
		return errs.Refusedf("The recorded backups do not match this move's volume inventory")
	}
	seen := make(map[string]bool, len(runs))
	for _, v := range volumes {
		runID := runs[v.ID]
		if runID == "" || seen[runID] {
			return errs.Refusedf("Volume %s needs its own recorded backup", v.Slug)
		}
		seen[runID] = true
	}
	return nil
}

// RestoreVolumeLabels ties a fresh destination volume to the move that owns
// it. Legacy volumes only carry the Stackr volume ID.
func RestoreVolumeLabels(moveID, volumeID string) map[string]string {
	return map[string]string{"stackr.move": moveID, "stackr.volume": volumeID}
}

// CheckRestoreVolume is the last guard before the first restore mutates a
// destination volume. A partial restore needs a separate recovery decision.
func CheckRestoreVolume(moveID string, v store.Volume, info docker.VolumeInfo) error {
	if moveID == "" || info.Name != v.Name || info.Driver != "local" || len(info.Options) != 0 ||
		info.Labels["stackr.move"] != moveID || info.Labels["stackr.volume"] != v.ID {
		return errs.Refusedf("Cannot verify destination ownership of volume %s", v.Slug)
	}
	if info.SizeBytes != 0 || len(info.UsedBy)+len(info.HeldBy) != 0 {
		return errs.Conflictf("Destination volume %s is used, holds data, or cannot be verified empty", v.Slug)
	}
	return nil
}

func volumesByName(volumes []docker.VolumeInfo) map[string]docker.VolumeInfo {
	byName := make(map[string]docker.VolumeInfo, len(volumes))
	for _, v := range volumes {
		byName[v.Name] = v
	}
	return byName
}
