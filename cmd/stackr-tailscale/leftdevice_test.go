package main

import (
	"context"
	"strings"
	"testing"
	"time"
)

// An unadopted device that cannot be deleted (expiry, or replaced by a new enrolment) is named, not forgotten.
func TestDiscardedDeviceThatStaysIsNamed(t *testing.T) {
	ctx := context.Background()
	r, ts, s, _ := tsRuntime(t)
	ts.delCode = 403
	old := stubNode(t, s, "nOLD", new(int))
	old.selfFn = func(context.Context) (string, string) { return "nOLD", "d-1" }
	r.pending, r.pendAt = old, time.Now().Add(-time.Hour)
	r.Tick(ctx)
	if !strings.Contains(r.retired.note, "d-1") {
		t.Fatalf("note %q", r.retired.note)
	}
}
