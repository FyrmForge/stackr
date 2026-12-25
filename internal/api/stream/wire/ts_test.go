package wire

import (
	"bytes"
	"os"
	"testing"
)

// ui/ts/wire.gen.ts is what TS renders. Regenerate with
// go run ./cmd/stackrd --dump-wire-ts > ui/ts/wire.gen.ts
func TestTSIsCurrent(t *testing.T) {
	want, err := TS()
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile("../../../../ui/ts/wire.gen.ts")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Error("ui/ts/wire.gen.ts is stale: go run ./cmd/stackrd --dump-wire-ts > ui/ts/wire.gen.ts")
	}
}
