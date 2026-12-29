// This file implements the per-process JSONL file writer: a mutex-serialized
// appender that stamps pid/seq, caps each record, rotates part files when the
// current one reaches MaxBytes, and prunes the oldest parts beyond MaxFiles.
//
// Every write goes through one mutex, so concurrent goroutines never interleave
// inside a line and seq is dense and monotonic. Part files are created 0600 and
// opened without following a symbolic link; the writer never writes to stdout or
// stderr (AGENTS.md: user-facing diagnostics go through diag.Diagf, and a
// front-end owns the terminal).
package logging

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/roberChen/pigo/internal/diag"
)

const (
	// PartFilePrefix and PartFileSuffix delimit the numbered JSONL part files
	// inside a process directory.
	PartFilePrefix = "part-"
	PartFileSuffix = ".jsonl"
	// partFilePerm is the owner-only permission of every part file.
	partFilePerm = 0o600
)

// PartFileName returns the file name of part n (part-1.jsonl, part-2.jsonl, …).
func PartFileName(n int) string {
	return PartFilePrefix + strconv.Itoa(n) + PartFileSuffix
}

// writer serializes every record destined for one process directory.
type writer struct {
	mu       sync.Mutex
	dir      string
	maxBytes int64
	maxFiles int
	pid      int

	f    *os.File // open part file, nil until the first record
	part int      // number of the open part, 0 when none is open
	next int      // number of the next part to open
	size int64    // bytes written to the open part
	seq  uint64

	closed     bool
	reportedIO bool
}

func newWriter(dir string, maxBytes int64, maxFiles int) *writer {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	if maxFiles <= 0 {
		maxFiles = DefaultMaxFiles
	}
	return &writer{
		dir:      dir,
		maxBytes: maxBytes,
		maxFiles: maxFiles,
		pid:      os.Getpid(),
		next:     1,
	}
}

// writeRecord stamps pid/seq, caps the record at MaxRecordBytes and appends it
// as one JSON line. A closed writer silently drops the record: shutting a
// process down must never fail a caller that is still logging.
func (w *writer) writeRecord(level slog.Level, t time.Time, msg, component string, attrs []field) error {
	base := make([]field, 0, len(attrs)+6+1)
	base = append(base,
		field{key: "time", kind: kindLiteral, str: quoteJSONString(t.UTC().Format(time.RFC3339Nano))},
		field{key: "level", kind: kindLiteral, str: quoteJSONString(levelName(level))},
		field{key: "msg", kind: kindString, str: msg},
		field{key: "component", kind: kindLiteral, str: quoteJSONString(component)},
	)

	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	w.seq++
	base = append(base,
		field{key: "pid", kind: kindLiteral, str: strconv.Itoa(w.pid)},
		field{key: "seq", kind: kindLiteral, str: strconv.FormatUint(w.seq, 10)},
	)
	base = append(base, attrs...)

	line := encodeCapped(base, MaxRecordBytes)
	line = append(line, '\n')
	if err := w.writeLineLocked(line); err != nil {
		if !w.reportedIO {
			w.reportedIO = true
			diag.Diagf("logging: writing to %s: %v", w.dir, err)
		}
		return err
	}
	return nil
}

// writeLineLocked appends one complete line to the current part, rotating first
// when the line would push the part past maxBytes. A single record is never
// split across parts: an empty part accepts a line larger than maxBytes.
func (w *writer) writeLineLocked(line []byte) error {
	if w.f == nil {
		if err := w.openPartLocked(w.next); err != nil {
			return err
		}
	}
	if w.size > 0 && w.maxBytes > 0 && w.size+int64(len(line)) > w.maxBytes {
		if err := w.rotateLocked(); err != nil {
			return err
		}
	}
	n, err := w.f.Write(line)
	w.size += int64(n)
	return err
}

// openPartLocked opens part n for appending (creating it 0600, refusing a
// symlink), records its current size and prunes parts beyond maxFiles.
func (w *writer) openPartLocked(n int) error {
	path := filepath.Join(w.dir, PartFileName(n))
	f, err := openFileNoFollow(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, partFilePerm)
	if err != nil {
		return fmt.Errorf("logging: open %s: %w", path, err)
	}
	_ = f.Chmod(partFilePerm)
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return fmt.Errorf("logging: stat %s: %w", path, err)
	}
	w.f = f
	w.part = n
	w.size = info.Size()
	w.next = n + 1
	w.prunePartsLocked()
	return nil
}

// rotateLocked closes the current part and opens the next one. If the next part
// cannot be opened the current file is left closed; the next record retries.
func (w *writer) rotateLocked() error {
	if w.f != nil {
		if err := w.f.Close(); err != nil {
			w.f = nil
			w.part = 0
			return fmt.Errorf("logging: close part: %w", err)
		}
		w.f = nil
		w.part = 0
	}
	return w.openPartLocked(w.next)
}

// prunePartsLocked deletes the oldest part files until at most maxFiles remain.
// The currently open part is never deleted. A listing failure is ignored: losing
// a pruning pass is not worth failing a log write.
func (w *writer) prunePartsLocked() {
	if w.maxFiles <= 0 {
		return
	}
	entries, err := os.ReadDir(w.dir)
	if err != nil {
		return
	}
	parts := make([]int, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if n, ok := parsePartNumber(e.Name()); ok {
			parts = append(parts, n)
		}
	}
	if len(parts) <= w.maxFiles {
		return
	}
	sort.Ints(parts)
	drop := len(parts) - w.maxFiles
	for _, n := range parts {
		if drop == 0 {
			return
		}
		if n == w.part {
			continue
		}
		if err := os.Remove(filepath.Join(w.dir, PartFileName(n))); err == nil {
			drop--
		}
	}
}

// parsePartNumber extracts n from "part-<n>.jsonl".
func parsePartNumber(name string) (int, bool) {
	if !strings.HasPrefix(name, PartFilePrefix) || !strings.HasSuffix(name, PartFileSuffix) {
		return 0, false
	}
	mid := name[len(PartFilePrefix) : len(name)-len(PartFileSuffix)]
	if mid == "" {
		return 0, false
	}
	n, err := strconv.Atoi(mid)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

// Close stops accepting records and closes the open part file. It is idempotent.
func (w *writer) Close() error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	w.closed = true
	if w.f == nil {
		return nil
	}
	err := w.f.Close()
	w.f = nil
	w.part = 0
	if err != nil {
		return fmt.Errorf("logging: close part: %w", err)
	}
	return nil
}
