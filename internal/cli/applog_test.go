package cli

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	lumberjack "gopkg.in/natefinch/lumberjack.v2"
)

// readAll returns the content of every file in dir (live log and any backup),
// compressed backups included, so a line counts as kept wherever it ended up.
func readAll(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasSuffix(e.Name(), ".gz") {
			zr, err := gzip.NewReader(bytes.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}
			if data, err = io.ReadAll(zr); err != nil {
				t.Fatal(err)
			}
		}
		b.Write(data)
	}
	return b.String()
}

// The daemon owns the log and rotates it with lumberjack. CLI processes append
// through appendWriter and never rotate: with both writing past the size cap,
// every daemon line must survive. (Two lumberjack writers on one file lose the
// daemon's lines: the CLI's rotation moves the file out from under the
// daemon's open descriptor.)
//
// CLI lines are not asserted: lumberjack opens a file it creates itself
// without O_APPEND, so after a daemon rotation its next lines overwrite
// whatever the CLI appended at the end. That costs a CLI line, never a daemon
// line.
func TestAppendWriter_DaemonRotationLosesNoLine(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "aimonitor.daemon.log")
	daemonW := &lumberjack.Logger{Filename: path, MaxSize: 1, MaxBackups: 10, Compress: true} // 1 MB, as the daemon
	t.Cleanup(func() { _ = daemonW.Close() })

	pad := strings.Repeat("x", 200)
	const lines = 12000 // ~2.5 MB from the daemon alone: at least two rotations
	for i := range lines {
		if _, err := fmt.Fprintf(daemonW, "daemon %05d %s\n", i, pad); err != nil {
			t.Fatal(err)
		}
		if i%50 == 0 {
			// A new writer per line: each CLI invocation is a new process.
			if _, err := fmt.Fprintf(newCLIWriterForTest(path), "cli %05d %s\n", i, pad); err != nil {
				t.Fatal(err)
			}
		}
	}

	time.Sleep(500 * time.Millisecond) // lumberjack compresses backups in the background
	all := readAll(t, dir)
	for i := range lines {
		if !strings.Contains(all, fmt.Sprintf("daemon %05d ", i)) {
			t.Fatalf("daemon line %d is gone", i)
		}
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) < 2 {
		t.Fatalf("test premise: the daemon never rotated (%d files)", len(entries))
	}
}

func newCLIWriterForTest(path string) io.Writer { return newAppendWriter(path, nil) }

// The CLI never rotates: past the cap it keeps appending to the one file.
func TestAppendWriter_NeverRotates(t *testing.T) {
	dir := t.TempDir()
	w := newAppendWriter(filepath.Join(dir, "aimonitor.daemon.log"), nil)
	line := strings.Repeat("y", 1023) + "\n"
	for range 2200 { // > 2 MB
		_, _ = w.Write([]byte(line))
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("files = %d, want 1 (no rotation)", len(entries))
	}
}

// A daemon rotation between two CLI lines must not strand the CLI on the
// renamed backup: the next line lands in the new live file.
func TestAppendWriter_FollowsRotation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "aimonitor.daemon.log")
	w := newAppendWriter(path, nil)
	_, _ = w.Write([]byte("before\n"))
	if err := os.Rename(path, path+".1"); err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write([]byte("after\n"))
	got, err := os.ReadFile(path)
	if err != nil || string(got) != "after\n" {
		t.Fatalf("live log = %q, %v; want the line written after rotation", got, err)
	}
}

// In a terminal the line goes to the log file and still echoes to stderr.
func TestAppendWriter_EchoesWhenAsked(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logs", "aimonitor.daemon.log")
	var echo bytes.Buffer
	w := newAppendWriter(path, &echo)
	if n, err := w.Write([]byte("INFO usage fetch\n")); err != nil || n != len("INFO usage fetch\n") {
		t.Fatalf("Write = %d, %v", n, err)
	}
	got, _ := os.ReadFile(path)
	if string(got) != "INFO usage fetch\n" || echo.String() != "INFO usage fetch\n" {
		t.Fatalf("file = %q, echo = %q", got, echo.String())
	}
}

// An unwritable log must not fail the command that logs.
func TestAppendWriter_UnwritableLogIsHarmless(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	w := newAppendWriter(filepath.Join(blocker, "sub", "x.log"), nil) // parent is a file
	if n, err := w.Write([]byte("x\n")); err != nil || n != 2 {
		t.Fatalf("Write = %d, %v; want a silent drop", n, err)
	}
}

// uninstall --purge removes the usage locks beside the database and keeps the
// database directory.
func TestRemoveUsageLocks(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "aimonitor.db")
	for _, f := range []string{"usage-1.lock", "usage-22.lock", "keep.txt"} {
		if err := os.WriteFile(filepath.Join(dir, f), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var errOut bytes.Buffer
	removeUsageLocks(db, &errOut)
	left, _ := os.ReadDir(dir)
	if len(left) != 1 || left[0].Name() != "keep.txt" {
		t.Fatalf("left = %v, want only keep.txt", left)
	}
	if errOut.Len() != 0 {
		t.Fatalf("warnings: %s", errOut.String())
	}
}
