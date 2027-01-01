package service

import (
	"context"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/securitylog"
	"github.com/FyrmForge/stackr/internal/service/internal/store"
)

// PATCH's url and switch are one save: a refused address changes neither, and
// an accepted one is written with the switch.
func TestCatalogUpdateIsOneSave(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	web := newWebLists()
	w := newConnWorld(t, web.option("dev"))
	w.orch.WaitMail() // the boot read is over
	web.set(acmeURL, acmeList(listVersion("1.0.0", acmeImage("1.0.0", "a"), "")))
	moved := "https://lists.example/moved.yml"
	web.set(moved, listFile("Moved"))
	l, err := w.orch.AddCatalogList(ctx, adminP(), acmeURL)
	must(t, err)
	bad, on, off := "https://lists.example/missing.yml", true, false
	if _, err := w.orch.UpdateCatalogList(ctx, adminP(), l.ID, &bad, &off); err == nil {
		t.Fatal("a refused address was accepted")
	}
	if row, _ := w.orch.catalogs.Get(ctx, l.ID); !row.Enabled || row.URL != acmeURL {
		t.Fatalf("a refused address changed the row: %+v", row)
	}
	got, err := w.orch.UpdateCatalogList(ctx, adminP(), l.ID, &moved, &off)
	must(t, err)
	if got.URL != moved || got.Enabled {
		t.Fatalf("updated = %+v", got)
	}
	if _, err := w.orch.UpdateCatalogList(ctx, adminP(), l.ID, nil, &on); err != nil {
		t.Fatal(err)
	}
	evs, _ := securitylog.New(w.orch.store.SecurityEvents).List(ctx, store.SecurityFilter{TargetID: l.ID})
	var addr, sw int
	for _, e := range evs {
		switch e.Action {
		case securitylog.CatalogAddress:
			addr++
		case securitylog.CatalogSwitch:
			sw++
		}
	}
	if addr != 1 || sw != 2 { // one address row, then the switch off and on
		t.Fatalf("audit: %d address rows, %d switch rows", addr, sw)
	}
}
