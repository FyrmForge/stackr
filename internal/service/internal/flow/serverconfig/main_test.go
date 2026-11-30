package serverconfig_test

import (
	"os"
	"strings"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/flow/serverconfig"
	"github.com/FyrmForge/stackr/internal/service/internal/leaf/settings"
)

// TestMain turns "internet: none" on: these tests cover the dormant code.
func TestMain(m *testing.M) {
	settings.SetNoneOn(true)
	os.Exit(m.Run())
}

// While none is off a server file that sets defaults.internet to none is
// refused at parse, so the plan shows it before an apply starts.
func TestServerFileNoneOffRefusedAtParse(t *testing.T) {
	settings.SetNoneOn(false)
	t.Cleanup(func() { settings.SetNoneOn(true) })
	for body, ok := range map[string]bool{"defaults:\n  internet: none\n": false, "defaults:\n  internet: open\n": true, "defaults:\n  cpu_limit: 1\n": true} {
		_, err := serverconfig.Parse([]byte(v1 + body))
		if (err == nil) != ok || (!ok && !strings.Contains(err.Error(), settings.NoneOff)) {
			t.Errorf("%q: err = %v, want ok = %v", body, err, ok)
		}
	}
}
