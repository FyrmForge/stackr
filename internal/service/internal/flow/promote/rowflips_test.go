package promote

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// The flow hands RowFlips the id of the tile a row belongs to: "" while the
// tile is not stored yet (the plan of a new tile), the tile's id once it is
// (a new domain on a stored tile, in the plan and in the apply), and the env
// of the row either way.
func TestRowFlipsGetsTheTileID(t *testing.T) {
	w := setup(t)
	type seen struct{ env, tile, host string }
	var got []seen
	w.f.RowFlips = func(_ context.Context, _ string, e store.Environment, tileID, _, host, _ string) ([]HostFlip, error) {
		got = append(got, seen{e.ID, tileID, host})
		return nil, nil
	}
	w.files["c1"] = shopFile
	w.fake.Digests = map[string]string{"nginx:2": "sha256:two"}
	r1 := w.release(t, "c1")
	if _, err := w.f.Plan(ctx, w.dev.ID, r1.ID, io.Discard); err != nil {
		t.Fatal(err)
	}
	if len(got) == 0 {
		t.Fatal("the plan never asked RowFlips")
	}
	for _, s := range got {
		if s.env != w.dev.ID || s.tile != "" || s.host != "api.example.com" {
			t.Errorf("plan asked %+v, want env %s, tile \"\", api.example.com", s, w.dev.ID)
		}
	}

	got = nil
	if _, err := w.f.Apply(ctx, w.dev.ID, r1.ID, io.Discard, nil); err != nil {
		t.Fatal(err)
	}
	api, err := w.s.Tiles.GetBySlug(ctx, w.dev.ID, "api")
	must(t, err)
	// the apply plans again first (tile "", not stored yet), then writes each
	// row with the stored tile: that write is the call that must name it
	stored := 0
	for _, s := range got {
		if s.tile == api.ID {
			stored++
		} else if s.tile != "" {
			t.Errorf("apply asked tile %q, want \"\" or %s", s.tile, api.ID)
		}
	}
	if stored == 0 {
		t.Errorf("apply never named the stored tile %s: %+v", api.ID, got)
	}

	// a new domain on the stored tile
	w.files["c2"] = strings.Replace(shopFile, "        - host: api.example.com\n", "        - host: api.example.com\n        - host: web.example.com\n", 1)
	r2 := w.release(t, "c2")
	got = nil
	if _, err := w.f.Plan(ctx, w.dev.ID, r2.ID, io.Discard); err != nil {
		t.Fatal(err)
	}
	if len(got) == 0 {
		t.Fatal("the plan of the new domain never asked RowFlips")
	}
	for _, s := range got {
		if s.host == "web.example.com" && s.tile != api.ID {
			t.Errorf("plan of a new domain asked tile %q, want %s", s.tile, api.ID)
		}
	}
	got = nil
	if _, err := w.f.Apply(ctx, w.dev.ID, r2.ID, io.Discard, nil); err != nil {
		t.Fatal(err)
	}
	web := 0
	for _, s := range got {
		if s.host == "web.example.com" {
			web++
			if s.tile != api.ID {
				t.Errorf("apply of a new domain asked tile %q, want %s", s.tile, api.ID)
			}
		}
	}
	if web == 0 {
		t.Fatal("the apply of the new domain never asked RowFlips")
	}
}
