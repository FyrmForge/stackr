package connpanel

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/service/errs"
)

// modalFlips is the dialog's stream as tsLive builds it, with no mark: the first read is the base.
func modalFlips(read func(context.Context) (service.TailscaleModalView, error)) func(context.Context) ([]stream.Msg, error) {
	return stream.Flips("tsmodal", tsEvery, "", func(ctx context.Context) (string, error) {
		return tsState(read(ctx))
	})
}

// The Tailscale dialog's stream sends "tsmodal" only when its lines change,
// never at connect when the page gave no mark.
func TestTailscaleLiveSendsOnChange(t *testing.T) {
	old := tsEvery
	tsEvery = 0
	t.Cleanup(func() { tsEvery = old })
	v := service.TailscaleModalView{Connected: true, Device: "Not joined yet"}
	poll := modalFlips(func(context.Context) (service.TailscaleModalView, error) { return v, nil })
	ctx := context.Background()
	step := func(want int) {
		t.Helper()
		time.Sleep(time.Millisecond)
		if m, _ := poll(ctx); len(m) != want {
			t.Fatalf("got %d events, want %d", len(m), want)
		}
	}
	step(0) // connect: the baseline
	step(0)
	v.Device = "stackr, 100.64.0.1" // joined
	step(1)
	step(0)
	v.Update.Available = true
	step(1)
	v.PanelOn = true
	step(1)
	v.Held = true
	step(1)
	step(0)
}

// A join with new credentials, a rename and the Headscale records changing
// each redraw the dialog's lines.
func TestTailscaleLiveSendsOnJoinNameAndRecords(t *testing.T) {
	old := tsEvery
	tsEvery = 0
	t.Cleanup(func() { tsEvery = old })
	v := service.TailscaleModalView{Connected: true, Name: "a", Device: "d"}
	poll := modalFlips(func(context.Context) (service.TailscaleModalView, error) { return v, nil })
	ctx := context.Background()
	step := func(want int) {
		t.Helper()
		time.Sleep(time.Millisecond)
		if m, _ := poll(ctx); len(m) != want {
			t.Fatalf("got %d events, want %d", len(m), want)
		}
	}
	step(0)
	v.Joining = true
	step(1)
	v.Joining, v.Saved, v.Device = false, true, "e"
	step(1)
	v.Name = "b"
	step(1)
	v.Headscale, v.Records, v.Hash = true, "[]", "h"
	step(1)
	v.Applied = true
	step(1)
	step(0)
}

// The dialog's stream sends when its connection is removed in another tab, so
// the open dialog asks again and is told it is gone.
func TestTailscaleLiveSendsWhenRemoved(t *testing.T) {
	old := tsEvery
	tsEvery = 0
	t.Cleanup(func() { tsEvery = old })
	var err error
	poll := modalFlips(func(context.Context) (service.TailscaleModalView, error) {
		return service.TailscaleModalView{Connected: true, Device: "d"}, err
	})
	ctx := context.Background()
	_, _ = poll(ctx) // the baseline
	err = errs.ErrNotFound
	time.Sleep(time.Millisecond)
	if m, _ := poll(ctx); len(m) != 1 {
		t.Fatalf("removed: %d events, want 1", len(m))
	}
	err = errors.New("db busy") // a passing read error is still no change
	time.Sleep(time.Millisecond)
	if m, _ := poll(ctx); len(m) != 0 {
		t.Fatalf("read error: %d events, want 0", len(m))
	}
}
