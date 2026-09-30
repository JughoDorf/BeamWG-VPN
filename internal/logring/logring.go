// Package logring keeps the most recent log lines in memory (for the UI's
// log view) and mirrors them to a size-limited file.
package logring

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Ring is a thread-safe log sink.
type Ring struct {
	mu    sync.Mutex
	lines []string
	max   int
	next  int
	full  bool
	out   io.Writer
	file  *os.File
	path  string
	size  int64
	limit int64
	subs  map[chan string]struct{}
}

// New creates a ring holding max lines.
func New(max int) *Ring {
	return &Ring{lines: make([]string, max), max: max, subs: map[chan string]struct{}{}}
}

// SetOutput mirrors log lines to w (e.g. stderr).
func (r *Ring) SetOutput(w io.Writer) {
	r.mu.Lock()
	r.out = w
	r.mu.Unlock()
}

// SetFile mirrors log lines to a file that is rotated at limit bytes.
func (r *Ring) SetFile(path string, limit int64) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	st, _ := f.Stat()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.file != nil {
		r.file.Close()
	}
	r.file, r.path, r.limit = f, path, limit
	if st != nil {
		r.size = st.Size()
	}
	return nil
}

// Logf formats and records a line.
func (r *Ring) Logf(format string, args ...any) {
	line := time.Now().Format("2006-01-02 15:04:05.000 ") + strings.TrimRight(fmt.Sprintf(format, args...), "\n")
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines[r.next] = line
	r.next = (r.next + 1) % r.max
	if r.next == 0 {
		r.full = true
	}
	if r.out != nil {
		fmt.Fprintln(r.out, line)
	}
	if r.file != nil {
		n, _ := fmt.Fprintln(r.file, line)
		r.size += int64(n)
		if r.limit > 0 && r.size > r.limit {
			r.rotateLocked()
		}
	}
	for ch := range r.subs {
		select {
		case ch <- line:
		default:
		}
	}
}

func (r *Ring) rotateLocked() {
	r.file.Close()
	old := r.path + ".1"
	os.Remove(old)
	os.Rename(r.path, old)
	f, err := os.OpenFile(r.path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		r.file = nil
		return
	}
	r.file, r.size = f, 0
}

// Lines returns the stored lines, oldest first.
func (r *Ring) Lines() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	if r.full {
		out = append(out, r.lines[r.next:]...)
	}
	out = append(out, r.lines[:r.next]...)
	return out
}

// Subscribe returns a channel receiving new lines; call the cancel func
// when done.
func (r *Ring) Subscribe() (<-chan string, func()) {
	ch := make(chan string, 64)
	r.mu.Lock()
	r.subs[ch] = struct{}{}
	r.mu.Unlock()
	return ch, func() {
		r.mu.Lock()
		delete(r.subs, ch)
		r.mu.Unlock()
	}
}

// Write implements io.Writer so the ring can back a log.Logger.
func (r *Ring) Write(p []byte) (int, error) {
	r.Logf("%s", p)
	return len(p), nil
}

// Close closes the log file.
func (r *Ring) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.file != nil {
		r.file.Close()
		r.file = nil
	}
}
