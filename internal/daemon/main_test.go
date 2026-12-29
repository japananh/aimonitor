package daemon

import (
	"os"
	"testing"
)

// TestMain keeps per-account usage locks out of the real home directory, where
// they would contend with a running daemon.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "aimonitor-usage-locks")
	if err != nil {
		panic(err)
	}
	_ = os.Setenv("AIMONITOR_USAGE_LOCK_DIR", dir)
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}
