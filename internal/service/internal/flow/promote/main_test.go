package promote

import (
	"os"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/settings"
	"go.yaml.in/yaml/v3"
)

// TestMain turns "internet: none" on: these tests cover the dormant code.
func TestMain(m *testing.M) {
	settings.SetNoneOn(true)
	os.Exit(m.Run())
}

// While none is off a stack file's tile key `internet: none` is refused with
// the plain message; open and absent pass.
func TestStackFileNoneOffRefused(t *testing.T) {
	settings.SetNoneOn(false)
	t.Cleanup(func() { settings.SetNoneOn(true) })
	for src, ok := range map[string]bool{
		"type: image\nimage: nginx:1\ninternet: none\n": false,
		"type: image\nimage: nginx:1\ninternet: open\n": true,
		"type: image\nimage: nginx:1\n":                 true,
	} {
		var tc TileConf
		if err := yaml.Unmarshal([]byte(src), &tc); err != nil {
			t.Fatal(err)
		}
		err := checkTile("web", tc, "acme")
		if (err == nil) != ok || (!ok && !strings.Contains(err.Error(), settings.NoneOff)) {
			t.Errorf("%q: err = %v, want ok = %v", src, err, ok)
		}
	}
}
