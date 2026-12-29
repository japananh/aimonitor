package daemon

import (
	"os"
	"testing"
)

// TestMain blocks the real osascript for every test in the package, so no
// code path (notifyMacOS callers included) can post a macOS banner.
func TestMain(m *testing.M) {
	runOsascript = func(string) error { return nil }
	os.Exit(m.Run())
}
