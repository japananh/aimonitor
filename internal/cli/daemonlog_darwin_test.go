//go:build darwin

package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/japananh/aimonitor/internal/store"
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

// `usage refresh` must append, never rotate: a live log already past the
// daemon's size cap would be rotated away by a lumberjack writer on its first
// write, taking the daemon's lines with it.
func TestUsageRefresh_DoesNotRotateDaemonLog(t *testing.T) {
	_, dbPath := e2eEnv(t)
	seedAccount(t, dbPath, store.Account{Label: "a1"}, nil)
	home, _ := os.UserHomeDir()
	dir := filepath.Join(home, "Library", "Logs", "aimonitor")
	live := filepath.Join(dir, "aimonitor.daemon.log")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	old := strings.Repeat("d", 6<<20) + "\n" // over the 5 MB cap
	if err := os.WriteFile(live, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := runCLI(t, "", "usage", "refresh"); err != nil {
		t.Fatal(err)
	}

	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("usage refresh rotated the daemon log: %d files", len(entries))
	}
	got, _ := os.ReadFile(live)
	if !strings.HasPrefix(string(got), old) || !strings.Contains(string(got), "trigger=cli") {
		t.Fatalf("live log lost the daemon lines or the cli attempt line (len %d)", len(got))
	}
}
