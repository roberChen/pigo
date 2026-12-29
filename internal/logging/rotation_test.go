// This file implements the rotation test matrix: part files roll over at
// MaxBytes, oldest parts are pruned beyond MaxFiles, a single record is never
// split across parts, and an oversized record is written whole into a fresh
// part.
package logging

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRotationBoundsParts(t *testing.T) {
	dir := t.TempDir()
	if err := ConfigureForTest(t, Options{Dir: dir, MaxBytes: 600, MaxFiles: 3}); err != nil {
		t.Fatalf("ConfigureForTest: %v", err)
	}
	pdir := ProcessDir()
	logger := Logger("rotate")
	payload := strings.Repeat("x", 100)
	for i := 0; i < 40; i++ {
		logger.Info("record", "i", i, "payload", payload)
	}
	if err := Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	parts := listParts(t, pdir)
	if len(parts) == 0 {
		t.Fatal("no part files written")
	}
	if len(parts) > 3 {
		t.Fatalf("kept %d parts, want at most 3: %v", len(parts), parts)
	}
	if len(parts) < 2 {
		t.Fatalf("rotation never happened: %v", parts)
	}
	// The retained parts are the newest ones, with no gaps.
	for i := 1; i < len(parts); i++ {
		if parts[i] != parts[i-1]+1 {
			t.Fatalf("retained parts are not contiguous: %v", parts)
		}
	}
	if parts[len(parts)-1] < 10 {
		t.Fatalf("retained parts %v are not the newest", parts)
	}

	// Every retained line is a complete, valid record; the newest record
	// survived and the oldest was pruned.
	records := readRecords(t, pdir)
	if len(records) == 0 {
		t.Fatal("no records retained")
	}
	seen := map[float64]bool{}
	maxI := -1.0
	for _, r := range records {
		wantString(t, r, "msg", "record")
		i, ok := r["i"].(float64)
		if !ok {
			t.Fatalf("record missing i: %v", r)
		}
		if seen[i] {
			t.Fatalf("record %v duplicated across rotated parts", i)
		}
		seen[i] = true
		if i > maxI {
			maxI = i
		}
	}
	if maxI != 39 {
		t.Fatalf("newest record i = %v, want 39", maxI)
	}
	if seen[0] {
		t.Fatal("oldest record survived pruning")
	}

	// A part never exceeds MaxBytes by more than the single record that pushed
	// it over.
	for _, n := range parts {
		info, err := os.Stat(filepath.Join(pdir, PartFileName(n)))
		if err != nil {
			t.Fatalf("Stat part %d: %v", n, err)
		}
		if info.Size() > 2*600 {
			t.Fatalf("part %d is %d bytes, far over MaxBytes", n, info.Size())
		}
	}
}

func TestRotationKeepsOnlyOnePart(t *testing.T) {
	dir := t.TempDir()
	if err := ConfigureForTest(t, Options{Dir: dir, MaxBytes: 200, MaxFiles: 1}); err != nil {
		t.Fatalf("ConfigureForTest: %v", err)
	}
	pdir := ProcessDir()
	logger := Logger("rotate")
	for i := 0; i < 20; i++ {
		logger.Info("record", "i", i, "payload", strings.Repeat("y", 80))
	}
	if err := Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	parts := listParts(t, pdir)
	if len(parts) != 1 {
		t.Fatalf("MaxFiles=1 kept %v", parts)
	}
	records := readRecords(t, pdir)
	if len(records) == 0 {
		t.Fatal("no records kept")
	}
	last := records[len(records)-1]
	wantNumber(t, last, "i", 19)
}

func TestRecordLargerThanPartLimitStaysWhole(t *testing.T) {
	dir := t.TempDir()
	if err := ConfigureForTest(t, Options{Dir: dir, MaxBytes: 100}); err != nil {
		t.Fatalf("ConfigureForTest: %v", err)
	}
	pdir := ProcessDir()
	logger := Logger("bigline")
	logger.Info(strings.Repeat("z", 300), "k", "v")
	logger.Info("second", "k", "v")
	if err := Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	parts := listParts(t, pdir)
	if len(parts) != 2 {
		t.Fatalf("got parts %v, want 2 (one record each)", parts)
	}
	first := readLines(t, pdir)
	if len(first) != 2 {
		t.Fatalf("got %d records, want 2", len(first))
	}
	if !strings.HasPrefix(first[0], `{"time":`) {
		t.Fatalf("first record was split or reordered: %q", first[0][:40])
	}
	r0 := decodeLine(t, first[0])
	if msg, _ := r0["msg"].(string); len(msg) != 300 {
		t.Fatalf("oversized message was split: %d bytes", len(msg))
	}
}

func TestRotationCountsExistingPartSize(t *testing.T) {
	dir := t.TempDir()
	// Pre-seed part-1 with enough bytes that the next record must roll over.
	seed := strings.Repeat("s", 500) + "\n"
	if err := os.WriteFile(filepath.Join(dir, PartFileName(1)), []byte(seed), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	w := newWriter(dir, 600, 8)
	logger := newLoggerForWriter(w)
	logger.Info("needs a new part", "k", strings.Repeat("v", 60))
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	parts := listParts(t, dir)
	if len(parts) != 2 || parts[0] != 1 || parts[1] != 2 {
		t.Fatalf("parts = %v, want [1 2]", parts)
	}
	data, err := os.ReadFile(filepath.Join(dir, PartFileName(2)))
	if err != nil {
		t.Fatalf("read part 2: %v", err)
	}
	if !strings.Contains(string(data), "needs a new part") {
		t.Fatalf("new record did not land in part 2: %s", data)
	}
	// The seeded part is untouched.
	seedData, err := os.ReadFile(filepath.Join(dir, PartFileName(1)))
	if err != nil {
		t.Fatalf("read part 1: %v", err)
	}
	if string(seedData) != seed {
		t.Fatal("seeded part was modified instead of rotated away from")
	}
}

func TestPrunePartsRemovesOldestBeyondMaxFiles(t *testing.T) {
	dir := t.TempDir()
	for i := 1; i <= 5; i++ {
		if err := os.WriteFile(filepath.Join(dir, PartFileName(i)), []byte("{}\n"), 0o600); err != nil {
			t.Fatalf("seed part %d: %v", i, err)
		}
	}
	// A stray file and subdirectory in the process dir must be left alone.
	if err := os.WriteFile(filepath.Join(dir, "owner.meta"), []byte("{}\n"), 0o600); err != nil {
		t.Fatalf("seed meta: %v", err)
	}
	if err := os.Mkdir(filepath.Join(dir, "keepme"), 0o700); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}

	w := newWriter(dir, DefaultMaxBytes, 2)
	w.mu.Lock()
	if err := w.openPartLocked(6); err != nil {
		w.mu.Unlock()
		t.Fatalf("openPartLocked: %v", err)
	}
	w.mu.Unlock()
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	parts := listParts(t, dir)
	if fmt.Sprint(parts) != "[5 6]" {
		t.Fatalf("parts after prune = %v, want [5 6]", parts)
	}
	for _, keep := range []string{"owner.meta", "keepme"} {
		if _, err := os.Stat(filepath.Join(dir, keep)); err != nil {
			t.Fatalf("%s was pruned: %v", keep, err)
		}
	}
}
