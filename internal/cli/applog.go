package cli

import (
	"io"
	"os"
	"path/filepath"
	"sync"
)

// reopeningWriter closes w after every write. lumberjack opens a file it
// creates itself without O_APPEND, so after a rotation its descriptor keeps
// its own offset and overwrites whatever the CLI appended at the end. Closing
// makes the next write reopen the existing file with O_APPEND, which keeps
// rotation and CLI lines intact. The daemon logs a few lines a minute, so the
// reopen cost is irrelevant.
type reopeningWriter struct {
	mu sync.Mutex
	w  interface {
		io.Writer
		io.Closer
	}
}

func (r *reopeningWriter) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n, err := r.w.Write(p)
	_ = r.w.Close()
	return n, err
}

// appendWriter appends each Write to a log file the daemon owns and rotates.
//
// It opens the file per write instead of holding a descriptor, so a rotation
// by the daemon between two lines cannot leave it writing to the renamed
// backup. It never rotates or truncates: lumberjack assumes one process per
// file, and a second rotating writer discards the daemon's lines.
type appendWriter struct {
	path string
	echo io.Writer // also receives every line when set (terminal runs)
}

func newAppendWriter(path string, echo io.Writer) io.Writer {
	return &appendWriter{path: path, echo: echo}
}

// Write never fails the caller: a log line must not break a command.
func (w *appendWriter) Write(p []byte) (int, error) {
	if err := os.MkdirAll(filepath.Dir(w.path), 0o755); err == nil {
		if f, err := os.OpenFile(w.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			_, _ = f.Write(p)
			_ = f.Close()
		}
	}
	if w.echo != nil {
		_, _ = w.echo.Write(p)
	}
	return len(p), nil
}
