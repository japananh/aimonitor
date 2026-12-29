//go:build darwin

package cli

import (
	"os"
	"path/filepath"
	"testing"
)

// Off a terminal (the menu-bar app's pipe) the CLI's lines go to the daemon's
// log file through the plain appender, not a rotating writer.
func TestCLILogWriter_AppendsToDaemonLog(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	w := cliLogWriter()
	if w == nil {
		t.Fatal("cliLogWriter returned nil")
	}
	if _, ok := w.(*appendWriter); !ok {
		t.Fatalf("cliLogWriter = %T, want *appendWriter", w)
	}
	_, _ = w.Write([]byte("INFO usage fetch\n"))
	got, err := os.ReadFile(filepath.Join(home, "Library", "Logs", "aimonitor", "aimonitor.daemon.log"))
	if err != nil || string(got) != "INFO usage fetch\n" {
		t.Fatalf("daemon log = %q, %v", got, err)
	}
}
