package serverconfig_test

import (
	"os"
	"testing"

	"github.com/FyrmForge/stackr/internal/service/internal/leaf/settings"
)

// TestMain turns "internet: none" on: these tests cover the dormant code.
func TestMain(m *testing.M) {
	settings.NoneEnabled = true
	os.Exit(m.Run())
}
