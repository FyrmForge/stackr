package components

import (
	"maps"
	"testing"

	"github.com/FyrmForge/hamr/pkg/fingerprint"
)

// TestStaticManifestFresh fails when ui/static changed without
// `hamr gen static`, which would ship old files to browsers.
func TestStaticManifestFresh(t *testing.T) {
	m, err := fingerprint.Fingerprint("../../../ui/static", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if maps.Equal(m.Files, StaticManifest) {
		return
	}
	for k, v := range m.Files {
		if StaticManifest[k] != v {
			t.Errorf("%s: manifest %q, files %q", k, StaticManifest[k], v)
		}
	}
	for k := range StaticManifest {
		if _, ok := m.Files[k]; !ok {
			t.Errorf("%s: in manifest, no file", k)
		}
	}
	t.Fatal("static manifest is stale, run: hamr gen static")
}
