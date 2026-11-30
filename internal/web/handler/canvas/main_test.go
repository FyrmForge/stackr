package canvas

import (
	"os"
	"testing"

	"github.com/FyrmForge/stackr/internal/service"
)

// TestMain turns "internet: none" on: these tests cover the dormant code.
func TestMain(m *testing.M) {
	service.EnableInternetNoneForTests()
	os.Exit(m.Run())
}
