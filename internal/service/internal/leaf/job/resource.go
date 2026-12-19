package job

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// Resource is one exclusive lock claim. Its path starts with its own typed
// ID and follows its parents up to the server, which is implicit.
type Resource struct {
	path []string
}

func Server() Resource { return Resource{path: []string{All}} }

func Org(orgID string) Resource {
	return scopedResource("org", orgID, "", "", "")
}

func Stack(orgID, stackID string) Resource {
	return scopedResource("stack", stackID, orgID, "", "")
}

func Environment(orgID, stackID, envID string) Resource {
	return scopedResource("env", envID, orgID, stackID, "")
}

func Tile(orgID, stackID, envID, tileID string) Resource {
	return scopedResource("tile", tileID, orgID, stackID, envID)
}

// Volume can be owned by an environment, stack, or org, or stand alone.
func Volume(orgID, stackID, envID, volumeID string) Resource {
	return scopedResource("volume", volumeID, orgID, stackID, envID)
}

func Node(nodeID string) Resource {
	return scopedResource("node", nodeID, "", "", "")
}

func Connector(connectorID string) Resource {
	return scopedResource("connector", connectorID, "", "", "")
}

func scopedResource(kind, id, orgID, stackID, envID string) Resource {
	if id == "" {
		return Resource{}
	}
	path := []string{kind + ":" + id}
	if envID != "" {
		path = append(path, "env:"+envID)
	}
	if stackID != "" {
		path = append(path, "stack:"+stackID)
	}
	if orgID != "" {
		path = append(path, "org:"+orgID)
	}
	return Resource{path: path}
}

// claimPrefix reserves an encoding distinct from existing text lock keys.
const claimPrefix = "\x00resource:"

// UnresolvedScope marks a job whose resource ancestry could not be proved.
const UnresolvedScope = "\x00unresolved-scope"

// ClaimSet encodes resources for the jobs row. The server claim uses the
// existing All key so it also conflicts with jobs that have no claims.
func ClaimSet(resources ...Resource) []string {
	keys := make([]string, 0, len(resources))
	for _, resource := range resources {
		if len(resource.path) == 0 {
			continue
		}
		if resource.path[0] == All {
			keys = append(keys, All)
			continue
		}
		keys = append(keys, encodeClaim(resource.path))
	}
	return LockSet(keys...)
}

func encodeClaim(path []string) string {
	encoded, _ := json.Marshal(path) // a slice of strings always encodes
	return claimPrefix + string(encoded)
}

// Keys returns the keys used to schedule j. LockSet also records the exact
// keys used for history, and Claims adds resource ancestry.
func Keys(j store.Job) []string {
	if j.Kind == VolumeToDisk && j.Lane != System {
		keys := slices.Concat(j.LockSet, j.Claims)
		for i, key := range keys {
			path := decodeClaim(key)
			if len(path) == 0 {
				path = []string{key}
			}
			if id, env := strings.CutPrefix(path[0], "env:"); env && slices.Contains(j.LockSet, path[0]) {
				// A disk move claims the environment's config, its volumes and
				// mounting tiles. The legacy env key names the config only.
				keys[i] = encodeClaim(append([]string{"env-config:" + id}, path...))
			}
		}
		return keys
	}
	if len(j.Claims) == 0 {
		return j.LockSet
	}
	return slices.Concat(j.LockSet, j.Claims)
}

func JobsOverlap(a, b store.Job) bool { return Overlaps(Keys(a), Keys(b)) }

// Overlaps reports whether the sets share an exact key, one claims a resource
// contained by the other, or either set holds All.
func Overlaps(a, b []string) bool {
	if slices.Contains(a, All) || slices.Contains(b, All) ||
		slices.ContainsFunc(a, func(key string) bool { return slices.Contains(b, key) }) {
		return true
	}
	aPaths, bPaths := claimPaths(a), claimPaths(b)
	return containsClaim(aPaths, bPaths, b) || containsClaim(bPaths, aPaths, a)
}

func claimPaths(keys []string) [][]string {
	var paths [][]string
	for _, key := range keys {
		if path := decodeClaim(key); len(path) != 0 {
			paths = append(paths, path)
		}
	}
	return paths
}

func decodeClaim(key string) []string {
	encoded, ok := strings.CutPrefix(key, claimPrefix)
	if !ok {
		return nil
	}
	var path []string
	if json.Unmarshal([]byte(encoded), &path) != nil {
		return nil
	}
	return path
}

// containsClaim tests whether an exact resource on the other side is the
// resource itself or an ancestor. Shared ancestry on its own does not match.
func containsClaim(paths, otherPaths [][]string, otherKeys []string) bool {
	for _, path := range paths {
		for _, id := range path {
			if slices.Contains(otherKeys, legacyKey(id)) ||
				slices.ContainsFunc(otherPaths, func(other []string) bool { return other[0] == id }) {
				return true
			}
		}
	}
	return false
}

func legacyKey(id string) string {
	// Before resource claims, tile locks were stored as bare IDs.
	if tileID, ok := strings.CutPrefix(id, "tile:"); ok {
		return tileID
	}
	return id
}
