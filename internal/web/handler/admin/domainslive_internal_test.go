package admin

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/ui/connectors"
	ui "github.com/FyrmForge/stackr/internal/ui/drawer/admin"
)

// The Domains tab draws again when the panel's tailnet hold flips, over the
// admin SSE and not a poll; a quiet read sends nothing.
func TestDomainsLiveSendsOnFlip(t *testing.T) {
	old := domainsEvery
	domainsEvery = 0
	t.Cleanup(func() { domainsEvery = old })
	held := service.PanelHeldNote
	poll := stream.Flips("tsheld", domainsEvery, "", func(context.Context) (string, error) { return held, nil })
	ctx := context.Background()
	step := func(want int) {
		t.Helper()
		time.Sleep(time.Millisecond)
		if m, _ := poll(ctx); len(m) != want {
			t.Fatalf("got %d events, want %d", len(m), want)
		}
	}
	step(0) // connect: the baseline, nothing sent
	step(0) // unchanged
	held = "Panel over Tailscale is paused, the connector is not answering."
	step(1) // a pause starts while the held note already shows
	step(0)
	held = ""
	step(1) // the probe landed
	step(0)

	var b strings.Builder
	if err := ui.Domains(ui.DomainsView{Was: stream.Mark(service.PanelHeldNote)}).Render(ctx, &b); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`sse-connect="/-/admin/domains/live?was=` + stream.Mark(service.PanelHeldNote) + `"`, `hx-trigger="sse:tsheld"`} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("Domains tab lacks %s", want)
		}
	}
	// a focused Save button must not hold the redraw back (it stayed focused after a save)
	if !strings.Contains(b.String(), `data-poll-guard="rows fields dirty"`) {
		t.Error("the Domains stream waits on focus inside the tab, not only on typing")
	}
	if strings.Contains(b.String(), "every 3s") {
		t.Error("Domains tab polls")
	}
}

// The Connectors list draws again when its rows change, over the admin SSE
// and not a poll; a quiet read sends nothing.
func TestConnectorsLiveSendsOnChange(t *testing.T) {
	old := connectorsEvery
	connectorsEvery = 0
	t.Cleanup(func() { connectorsEvery = old })
	state := "a"
	poll := stream.Flips("connectors", connectorsEvery, "", func(context.Context) (string, error) { return state, nil })
	ctx := context.Background()
	step := func(want int) {
		t.Helper()
		time.Sleep(time.Millisecond)
		if m, _ := poll(ctx); len(m) != want {
			t.Fatalf("got %d events, want %d", len(m), want)
		}
	}
	step(0) // connect: the baseline, nothing sent
	step(0) // unchanged
	state = "b"
	step(1) // a row changed
	step(0)

	var b strings.Builder
	v := connectors.ListView{Live: "/-/admin/connectors", Stream: "/-/admin/connectors/live"}
	if err := connectors.List(v).Render(ctx, &b); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`sse-connect="/-/admin/connectors/live"`, `hx-trigger="sse:connectors"`} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("Connectors list lacks %s", want)
		}
	}
	if strings.Contains(b.String(), "every 3s") {
		t.Error("Connectors list polls")
	}
}
