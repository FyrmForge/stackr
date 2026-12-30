package env_test

import (
	"context"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/web/webtest"
)

// servicetest's featureless third engine: the dialog lists it, and neither
// of its drawers gets a postgres or bucket section.
func TestZfakeViews(t *testing.T) {
	s := webtest.New(t)
	ctx := context.Background()
	get := func(path string) string {
		return s.Do(t, "GET", "/acme/shop/dev/-/"+path, nil).Body.String()
	}
	lacks := func(what, body string, markers ...string) {
		t.Helper()
		for _, m := range markers {
			if strings.Contains(body, m) {
				t.Errorf("%s draws %s", what, m)
			}
		}
	}

	if body := get("new-tile?what=database&step=2"); !strings.Contains(body, `value="zfake"`) {
		t.Errorf("the picker lacks zfake\n%s", body)
	}
	lacks("source step", get("new-tile?what=database&step=2&engine=zfake"), `<select id="major"`)
	lacks("settings step", get("new-tile?what=database&step=3&engine=zfake"), `name="dump"`)

	inst, err := s.Orch.CreateOperatedTile(ctx, service.Tile{EnvironmentID: s.Tile.Env, Name: "store"}, "zfake", 0)
	if err != nil {
		t.Fatal(err)
	}
	sl, err := s.Orch.CreateSliceTile(ctx, s.Tile.Env, "cut", "shop:dev:store", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	s.Bound(t, sl.ID, inst.ID, s.Tile.ID, "write") // provisioned: a branch row could show

	body := get("instances/store")
	if !strings.Contains(body, "Admin user") {
		t.Fatalf("no overview\n%s", body)
	}
	// positive control: an undeployed postgres draws each of these, zfake none
	if _, err := s.Orch.CreateOperatedTile(ctx, service.Tile{EnvironmentID: s.Tile.Env, Name: "pg"}, "postgres", 0); err != nil {
		t.Fatal(err)
	}
	pg := get("instances/pg")
	for _, m := range []string{"tab=database", ">Protection<", ">Image<", ">Pooler<"} {
		if !strings.Contains(pg, m) {
			t.Errorf("postgres overview lacks %s", m)
		}
		lacks("overview", body, m)
	}
	body = get("instances/store?tab=backups")
	if !strings.Contains(body, `id="tab-backups"`) {
		t.Fatalf("no backups tab\n%s", body)
	}
	lacks("backups tab", body, `id="pitr"`, `hx-select="#pitr"`)

	body = get("instances/store?tab=settings")
	if !strings.Contains(body, `name="add" value="acme:"`) {
		t.Fatalf("no instance settings\n%s", body)
	}
	lacks("instance settings", body, `data-acc="postgres"`, "Extensions")

	body = get("slices/cut?tab=settings")
	if !strings.Contains(body, `data-acc="access"`) {
		t.Fatalf("no slice settings\n%s", body)
	}
	lacks("slice settings", body, `data-acc="url"`, `data-acc="bucket"`, `data-acc="branch"`, `data-acc="extensions"`)
}
