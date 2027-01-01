package promote

import (
	"context"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/errs"
	"github.com/FyrmForge/stackr/internal/service/internal/flow/operated"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/tile"
	"github.com/FyrmForge/stackr/internal/service/internal/opfile"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// An imported operator planned at one revision and applied after another (or
// after its removal) is refused before any instance is made.
func TestApplyRefusesChangedOperatorRevision(t *testing.T) {
	const name = "tinykv"
	f := &Flow{UsableEngines: func(context.Context, string) ([]string, error) { return []string{name}, nil }}
	setOutside := func(rev string) {
		var revs []operated.Outside
		if rev != "" {
			revs = []operated.Outside{{Operator: name, RevisionID: rev, Number: 1, File: &opfile.File{Name: name}, Current: true}}
		}
		operated.SetOutside(revs)
	}
	newWork := func(planned string) *work {
		w := &work{
			creates: []store.Tile{{Kind: tile.Operated, Slug: "db"}},
			re:      &ResolvedEnv{Tiles: map[string]TileConf{"db": {Type: tile.Operated, Engine: name}}},
			revs:    map[string]string{"db": planned},
		}
		return w
	}
	check := func(planned, now, want string) {
		t.Helper()
		setOutside(now)
		err := f.stillUsable(ctx, newWork(planned))
		if want == "" {
			if err != nil {
				t.Fatalf("planned %q, now %q: %v", planned, now, err)
			}
			return
		}
		if _, ok := errs.IsConflict(err); !ok || err.Error() != want {
			t.Errorf("planned %q, now %q: err = %v, want %q", planned, now, err, want)
		}
	}
	changed := name + " changed since this was planned. Try again."
	check("rev1", "rev1", "")
	check("rev1", "rev2", changed) // SetOutside swapped between plan and apply
	check("rev1", "", changed)     // removed between plan and apply
	check("", "", changed)         // an imported engine never planned at a revision
}
