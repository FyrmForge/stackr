package installspec

import (
	"strings"
	"testing"
)

func TestTailscaleRef(t *testing.T) {
	old := TailscaleDigest
	t.Cleanup(func() { TailscaleDigest = old })

	TailscaleDigest = ""
	if got := TailscaleRef("v0.8.60"); got != "" {
		t.Errorf("no digest: got %q, want empty", got)
	}
	if got, want := TailscaleImage("v0.8.60"), "ghcr.io/fyrmforge/stackr-tailscale:0.8.60"; got != want {
		t.Errorf("image: got %q, want %q", got, want)
	}
	d := "sha256:" + strings.Repeat("a", 64)
	TailscaleDigest = d
	if got, want := TailscaleRef("0.8.60"), "ghcr.io/fyrmforge/stackr-tailscale:0.8.60@"+d; got != want {
		t.Errorf("ref: got %q, want %q", got, want)
	}
}
