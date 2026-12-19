package job

import (
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

func TestResourceOverlap(t *testing.T) {
	org := ClaimSet(Org("o"))
	stack := ClaimSet(Stack("o", "s"))
	env := ClaimSet(Environment("o", "s", "e"))
	tile := ClaimSet(Tile("o", "s", "e", "t"))
	volume := ClaimSet(Volume("o", "s", "e", "t"))
	tests := []struct {
		name string
		a, b []string
		want bool
	}{
		{"server and empty", ClaimSet(Server()), nil, true},
		{"org and tile", org, tile, true},
		{"stack and volume", stack, volume, true},
		{"environment and tile", env, tile, true},
		{"legacy environment and volume", []string{"env:e"}, volume, true},
		{"legacy and typed tile", []string{"t"}, tile, true},
		{"legacy and typed volume", []string{"volume:t"}, volume, true},
		{"same ID different types", tile, volume, false},
		{"different tiles", tile, ClaimSet(Tile("o", "s", "e", "u")), false},
		{"different environments", env, ClaimSet(Tile("o", "s", "other", "u")), false},
		{"volume moved", volume, ClaimSet(Volume("o", "s", "other", "t")), true},
		{"org-scoped volume", org, ClaimSet(Volume("o", "", "", "v")), true},
		{"org-scoped volume and child stack", stack, ClaimSet(Volume("o", "", "", "v")), false},
		{"stack-scoped volume", stack, ClaimSet(Volume("o", "s", "", "v")), true},
		{"standalone volume", org, ClaimSet(Volume("", "", "", "v")), false},
		{"node and tile", ClaimSet(Node("n")), tile, false},
		{"legacy and typed node", []string{"node:n"}, ClaimSet(Node("n")), true},
		{"legacy and typed connector", []string{"connector:c"}, ClaimSet(Connector("c")), true},
		{"exact legacy rsync target", []string{"rsync-target:n"}, []string{"rsync-target:n"}, true},
		{"legacy rsync target and node", []string{"rsync-target:n"}, ClaimSet(Node("n")), false},
		{"wildcard character is literal", []string{"env:*"}, tile, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Overlaps(tt.a, tt.b); got != tt.want {
				t.Errorf("Overlaps(a, b) = %v, want %v", got, tt.want)
			}
			if got := Overlaps(tt.b, tt.a); got != tt.want {
				t.Errorf("Overlaps(b, a) = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestResourceAheadAndSupersedes(t *testing.T) {
	old := store.Job{ID: "tile", Kind: "op", State: Queued, Lane: Normal,
		LockSet: []string{"t"}, Claims: ClaimSet(Tile("o", "s", "e", "t"))}
	env := store.Job{ID: "env", Kind: "op", State: Queued, Lane: Normal,
		CreatedAt: old.CreatedAt.Add(time.Second), Claims: ClaimSet(Environment("o", "s", "e"))}
	if ahead := Ahead(env, []store.Job{old, env}); len(ahead) != 1 || ahead[0].ID != old.ID {
		t.Errorf("Ahead(env) = %v, want the earlier tile job", ahead)
	}
	if Supersedes(env, old) || Supersedes(old, env) {
		t.Error("containment allowed one job to supersede the other")
	}
	tile := store.Job{Kind: old.Kind, Claims: ClaimSet(Tile("o", "s", "other", "t"))}
	if !Supersedes(tile, old) || !Supersedes(old, tile) {
		t.Error("same exact tile ID did not survive ancestry or lane default change")
	}
	tile.Lane = System
	if Supersedes(tile, old) || Supersedes(old, tile) || Supersedes(tile, tile) {
		t.Error("system step participated in supersession")
	}
}

func TestVolumeToDiskClaimsOnlyTheEnvironmentConfigAndItsData(t *testing.T) {
	base := store.Job{ID: "move", Kind: VolumeToDisk, State: Running,
		LockSet: []string{"env:e", "volume:data", "db", "todisk:n"}}
	for _, tc := range []struct {
		name  string
		job   store.Job
		waits bool
	}{
		{"sibling tile", store.Job{Claims: ClaimSet(Tile("o", "s", "e", "web"))}, false},
		{"mounting tile", store.Job{Claims: ClaimSet(Tile("o", "s", "e", "db"))}, true},
		{"same volume", store.Job{Claims: ClaimSet(Volume("o", "s", "e", "data"))}, true},
		{"other volume", store.Job{Claims: ClaimSet(Volume("o", "s", "e", "cache"))}, false},
		{"entire environment", store.Job{Lane: System, Claims: ClaimSet(Environment("o", "s", "e"))}, true},
		{"legacy environment config", store.Job{LockSet: []string{"env:e"}}, true},
		{"another disk move in the environment", store.Job{Kind: VolumeToDisk, LockSet: []string{"env:e", "todisk:other"}}, true},
		{"another disk move on the node", store.Job{Kind: VolumeToDisk, LockSet: []string{"env:other", "todisk:n"}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withClaims := base
			withClaims.Claims = ClaimSet(Environment("o", "s", "e"), Tile("o", "s", "e", "db"), Volume("o", "s", "e", "data"))
			for _, move := range []store.Job{base, withClaims} {
				if got := len(Ahead(tc.job, []store.Job{move})) != 0; got != tc.waits {
					t.Errorf("Ahead with move claims %v = %t, want %t", move.Claims, got, tc.waits)
				}
			}
		})
	}
}
