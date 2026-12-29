// This file implements the bounded streaming scan tests for session_log
// (tasks/spec-subagent-dispatch-reliability.md §3.9): forward pagination,
// aggregate maxScanBytes, oversized-line omission without allocation, tail
// budget cuts and next_byte_offset semantics, v1/v2 tolerance and header
// validation. Everything is hermetic under t.TempDir().
package session

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
)

func scanUserMsg(text string) agentcore.Message {
	return agentcore.UserMessage{
		RoleField: agentcore.RoleUser,
		Timestamp: 1,
		Content:   agentcore.ContentList{agentcore.NewTextContent(text)},
	}
}

// writeScanSession writes a v3 session through the real Store and returns its
// path plus the physical line contents and offsets (line 0 is the header).
func writeScanSession(t *testing.T, id string, msgs agentcore.MessageList) (path string, lines [][]byte, offsets []int64, size int64) {
	t.Helper()
	dir := t.TempDir()
	store, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	header := SessionHeader{Version: SchemaVersion, ID: id, CreatedAt: now, UpdatedAt: now}
	if err := store.Save(header, msgs); err != nil {
		t.Fatal(err)
	}
	path = filepath.Join(dir, FileName(id))
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	size = int64(len(data))
	pos := int64(0)
	rest := data
	for len(rest) > 0 {
		i := bytes.IndexByte(rest, '\n')
		if i < 0 {
			offsets = append(offsets, pos)
			lines = append(lines, append([]byte(nil), rest...))
			break
		}
		offsets = append(offsets, pos)
		lines = append(lines, append([]byte(nil), rest[:i]...))
		pos += int64(i + 1)
		rest = rest[i+1:]
	}
	return path, lines, offsets, size
}

func TestScanEntriesBoundedForwardPagination(t *testing.T) {
	ctx := context.Background()
	var msgs agentcore.MessageList
	for i := 0; i < 5; i++ {
		msgs = append(msgs, scanUserMsg("entry-"+string(rune('1'+i))))
	}
	path, _, offsets, size := writeScanSession(t, "scan-forward", msgs)

	res, err := ScanEntriesBounded(ctx, path, 0, 2, DefaultScanEntryBytes, DefaultScanBytes)
	if err != nil {
		t.Fatalf("ScanEntriesBounded: %v", err)
	}
	if !res.HeaderValid || res.Header.ID != "scan-forward" || res.Version != SchemaVersion || !res.Wrapped {
		t.Fatalf("unexpected header result: %+v", res)
	}
	if res.HeaderBytes != offsets[1] {
		t.Fatalf("HeaderBytes = %d, want %d", res.HeaderBytes, offsets[1])
	}
	if len(res.Entries) != 2 {
		t.Fatalf("len(entries) = %d, want 2", len(res.Entries))
	}
	if res.Entries[0].Offset != offsets[1] || res.Entries[1].Offset != offsets[2] {
		t.Fatalf("entry offsets = %d,%d want %d,%d", res.Entries[0].Offset, res.Entries[1].Offset, offsets[1], offsets[2])
	}
	if res.NextByteOffset != offsets[3] {
		t.Fatalf("NextByteOffset = %d, want %d", res.NextByteOffset, offsets[3])
	}
	if !res.Truncated || res.ScanTruncated || res.PartialLineOmitted {
		t.Fatalf("flags = truncated:%v scan:%v partial:%v, want truncated only", res.Truncated, res.ScanTruncated, res.PartialLineOmitted)
	}
	if res.TotalKnown {
		t.Fatal("TotalKnown = true for a limited forward page")
	}
	if len(res.Entries[0].Raw) == 0 || res.Entries[0].Entry == nil {
		t.Fatal("entry raw/entry not decoded")
	}
	if got := agentcore.ContentToText(res.Entries[0].Entry.Message.(agentcore.UserMessage).Content); got != "entry-1" {
		t.Fatalf("decoded message = %q, want entry-1", got)
	}

	res2, err := ScanEntriesBounded(ctx, path, res.NextByteOffset, 2, DefaultScanEntryBytes, DefaultScanBytes)
	if err != nil {
		t.Fatal(err)
	}
	if len(res2.Entries) != 2 || res2.Entries[0].Offset != offsets[3] || res2.Entries[1].Offset != offsets[4] {
		t.Fatalf("page 2 offsets = %v", entryOffsets(res2.Entries))
	}
	if res2.NextByteOffset != offsets[5] {
		t.Fatalf("page 2 NextByteOffset = %d, want %d", res2.NextByteOffset, offsets[5])
	}

	res3, err := ScanEntriesBounded(ctx, path, res2.NextByteOffset, 2, DefaultScanEntryBytes, DefaultScanBytes)
	if err != nil {
		t.Fatal(err)
	}
	if len(res3.Entries) != 1 || res3.Entries[0].Offset != offsets[5] {
		t.Fatalf("page 3 entries = %v", entryOffsets(res3.Entries))
	}
	if res3.NextByteOffset != size {
		t.Fatalf("page 3 NextByteOffset = %d, want EOF %d", res3.NextByteOffset, size)
	}
	if res3.Truncated || res3.ScanTruncated {
		t.Fatalf("page 3 flags = truncated:%v scan:%v, want clean EOF", res3.Truncated, res3.ScanTruncated)
	}

	full, err := ScanEntriesBounded(ctx, path, 0, 0, DefaultScanEntryBytes, DefaultScanBytes)
	if err != nil {
		t.Fatal(err)
	}
	if len(full.Entries) != 5 || full.NextByteOffset != size {
		t.Fatalf("full scan = %d entries next=%d, want 5 at EOF %d", len(full.Entries), full.NextByteOffset, size)
	}
	if !full.TotalKnown || full.TotalEntries != 5 || full.Truncated {
		t.Fatalf("full scan meta = known:%v total:%d truncated:%v", full.TotalKnown, full.TotalEntries, full.Truncated)
	}
}

func entryOffsets(entries []ScanEntry) []int64 {
	out := make([]int64, len(entries))
	for i := range entries {
		out[i] = entries[i].Offset
	}
	return out
}

func TestScanEntriesBoundedOversizedLineStreamed(t *testing.T) {
	ctx := context.Background()
	huge := strings.Repeat("h", 70<<10)
	var msgs agentcore.MessageList
	msgs = append(msgs, scanUserMsg(huge), scanUserMsg("after"))
	path, lines, offsets, _ := writeScanSession(t, "scan-huge", msgs)
	if len(lines) != 3 {
		t.Fatalf("fixture lines = %d, want 3", len(lines))
	}
	sum := sha256.Sum256(lines[1])
	wantSHA := hex.EncodeToString(sum[:])

	res, err := ScanEntriesBounded(ctx, path, 0, 10, 1024, DefaultScanBytes)
	if err != nil {
		t.Fatalf("ScanEntriesBounded oversized: %v", err)
	}
	if len(res.Entries) != 2 {
		t.Fatalf("len(entries) = %d, want 2", len(res.Entries))
	}
	first := res.Entries[0]
	if !first.Omitted || first.Raw != nil {
		t.Fatalf("oversized entry omitted=%v rawlen=%d, want omitted with nil raw", first.Omitted, len(first.Raw))
	}
	if first.Offset != offsets[1] {
		t.Fatalf("oversized offset = %d, want %d", first.Offset, offsets[1])
	}
	if first.Bytes != int64(len(lines[1])) {
		t.Fatalf("oversized bytes = %d, want %d", first.Bytes, len(lines[1]))
	}
	if first.SHA256 != wantSHA {
		t.Fatalf("oversized sha256 = %s, want %s", first.SHA256, wantSHA)
	}
	if res.Entries[1].Omitted || res.Entries[1].Entry == nil {
		t.Fatal("entry after oversized line was not decoded")
	}
	if !res.Truncated {
		t.Fatal("Truncated = false with an omitted oversized entry")
	}
	if res.NextByteOffset == 0 {
		t.Fatal("NextByteOffset not set")
	}
}

func TestScanEntriesBoundedBudgetBoundaries(t *testing.T) {
	ctx := context.Background()
	var msgs agentcore.MessageList
	for i := 0; i < 4; i++ {
		msgs = append(msgs, scanUserMsg("budget-"+string(rune('a'+i))))
	}
	path, lines, offsets, _ := writeScanSession(t, "scan-budget", msgs)
	line1 := int64(len(lines[1]) + 1) // including newline
	line2 := int64(len(lines[2]) + 1)

	// Budget cut in the middle of entry 2: only entry 1 is emitted, entry 2 is
	// dropped entirely (no partial hash/JSON) and next points at entry 2.
	mid, err := ScanEntriesBounded(ctx, path, 0, 10, DefaultScanEntryBytes, line1+line2/2)
	if err != nil {
		t.Fatal(err)
	}
	if len(mid.Entries) != 1 || mid.Entries[0].Offset != offsets[1] {
		t.Fatalf("mid-line cut entries = %v", entryOffsets(mid.Entries))
	}
	if !mid.ScanTruncated || !mid.PartialLineOmitted || !mid.Truncated {
		t.Fatalf("mid-line flags = scan:%v partial:%v truncated:%v", mid.ScanTruncated, mid.PartialLineOmitted, mid.Truncated)
	}
	if mid.NextByteOffset != offsets[2] {
		t.Fatalf("mid-line NextByteOffset = %d, want %d", mid.NextByteOffset, offsets[2])
	}
	if mid.BytesScanned != line1+line2/2 {
		t.Fatalf("mid-line BytesScanned = %d, want %d", mid.BytesScanned, line1+line2/2)
	}

	// Budget ending exactly at a line boundary: boundary truncation, not a
	// partial line.
	exact, err := ScanEntriesBounded(ctx, path, 0, 10, DefaultScanEntryBytes, line1)
	if err != nil {
		t.Fatal(err)
	}
	if len(exact.Entries) != 1 {
		t.Fatalf("exact budget entries = %v", entryOffsets(exact.Entries))
	}
	if !exact.ScanTruncated || exact.PartialLineOmitted {
		t.Fatalf("exact budget flags = scan:%v partial:%v, want scan only", exact.ScanTruncated, exact.PartialLineOmitted)
	}
	if exact.NextByteOffset != offsets[2] {
		t.Fatalf("exact budget NextByteOffset = %d, want %d", exact.NextByteOffset, offsets[2])
	}

	// A budget covering the whole file is not truncated.
	all, err := ScanEntriesBounded(ctx, path, 0, 10, DefaultScanEntryBytes, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if len(all.Entries) != 4 || all.ScanTruncated || all.Truncated {
		t.Fatalf("full budget = %d entries scan:%v truncated:%v", len(all.Entries), all.ScanTruncated, all.Truncated)
	}
}

func TestScanTailBounded(t *testing.T) {
	ctx := context.Background()
	var msgs agentcore.MessageList
	for i := 0; i < 5; i++ {
		msgs = append(msgs, scanUserMsg("tail-"+string(rune('1'+i))))
	}
	path, _, offsets, _ := writeScanSession(t, "scan-tail", msgs)

	res, err := ScanTailBounded(ctx, path, 2, DefaultScanEntryBytes, DefaultScanBytes)
	if err != nil {
		t.Fatalf("ScanTailBounded: %v", err)
	}
	if len(res.Entries) != 2 || res.Entries[0].Offset != offsets[4] || res.Entries[1].Offset != offsets[5] {
		t.Fatalf("tail entries offsets = %v, want [%d %d]", entryOffsets(res.Entries), offsets[4], offsets[5])
	}
	if res.Entries[0].Offset >= res.Entries[1].Offset {
		t.Fatal("tail entries not in ascending file order")
	}
	if res.NextByteOffset != offsets[3] {
		t.Fatalf("tail NextByteOffset = %d, want %d (line before the window)", res.NextByteOffset, offsets[3])
	}
	if !res.Truncated || res.ScanTruncated {
		t.Fatalf("tail flags = truncated:%v scan:%v, want truncated only", res.Truncated, res.ScanTruncated)
	}
	if res.TotalKnown {
		t.Fatal("tail TotalKnown = true when older entries were omitted")
	}

	all, err := ScanTailBounded(ctx, path, 10, DefaultScanEntryBytes, DefaultScanBytes)
	if err != nil {
		t.Fatal(err)
	}
	if len(all.Entries) != 5 || all.NextByteOffset != offsets[1] || !all.TotalKnown || all.TotalEntries != 5 || all.Truncated {
		t.Fatalf("tail all = %d entries next=%d known:%v total:%d truncated:%v", len(all.Entries), all.NextByteOffset, all.TotalKnown, all.TotalEntries, all.Truncated)
	}
}

func TestScanTailBoundedBudgetCutsLine(t *testing.T) {
	ctx := context.Background()
	var msgs agentcore.MessageList
	for i := 0; i < 4; i++ {
		msgs = append(msgs, scanUserMsg("tail-budget-"+string(rune('a'+i))))
	}
	path, lines, offsets, _ := writeScanSession(t, "scan-tail-budget", msgs)
	line4 := int64(len(lines[4]) + 1)
	if len(lines[3]) < 30 {
		t.Fatalf("fixture line 3 too short for mid-line cut test: %d", len(lines[3]))
	}
	budget := line4 + 20 // complete last line + part of the line before it

	res, err := ScanTailBounded(ctx, path, 10, DefaultScanEntryBytes, budget)
	if err != nil {
		t.Fatalf("ScanTailBounded budget: %v", err)
	}
	if len(res.Entries) != 1 || res.Entries[0].Offset != offsets[4] {
		t.Fatalf("budget tail entries = %v, want only offset %d", entryOffsets(res.Entries), offsets[4])
	}
	if !res.ScanTruncated || !res.PartialLineOmitted || !res.Truncated {
		t.Fatalf("tail budget flags = scan:%v partial:%v truncated:%v", res.ScanTruncated, res.PartialLineOmitted, res.Truncated)
	}
	if res.NextByteOffset != offsets[3] {
		t.Fatalf("tail budget NextByteOffset = %d, want start of cut line %d", res.NextByteOffset, offsets[3])
	}
	if res.BytesScanned > budget {
		t.Fatalf("BytesScanned = %d exceeds budget %d", res.BytesScanned, budget)
	}
}

func TestScanTailBoundedTrailingPartialLine(t *testing.T) {
	ctx := context.Background()
	var msgs agentcore.MessageList
	for i := 0; i < 3; i++ {
		msgs = append(msgs, scanUserMsg("partial-"+string(rune('a'+i))))
	}
	path, _, offsets, _ := writeScanSession(t, "scan-partial", msgs)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"id":"half","timestamp":"2026-01-01T00:00:00Z","message":{`); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	res, err := ScanTailBounded(ctx, path, 10, DefaultScanEntryBytes, DefaultScanBytes)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Entries) != 3 {
		t.Fatalf("tail with trailing partial returned %d entries, want 3 complete entries", len(res.Entries))
	}
	for i := range res.Entries {
		if res.Entries[i].Entry == nil {
			t.Fatalf("entry %d not decoded", i)
		}
	}
	if !res.PartialLineOmitted || !res.Truncated {
		t.Fatalf("flags = partial:%v truncated:%v, want both true", res.PartialLineOmitted, res.Truncated)
	}
	// The first entry offset is still the header boundary.
	if res.NextByteOffset != offsets[1] {
		t.Fatalf("NextByteOffset = %d, want %d", res.NextByteOffset, offsets[1])
	}
}

func TestScanEntriesBoundedV1V2BareMessages(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	now := time.Now().UTC()
	header := SessionHeader{Version: 2, ID: "legacy-session", CreatedAt: now, UpdatedAt: now}
	path := filepath.Join(dir, FileName(header.ID))
	hb, err := json.Marshal(header)
	if err != nil {
		t.Fatal(err)
	}
	msg, err := json.Marshal(scanUserMsg("legacy hello"))
	if err != nil {
		t.Fatal(err)
	}
	content := append(append(append(hb, '\n'), msg...), '\n')
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := ScanEntriesBounded(ctx, path, 0, 10, DefaultScanEntryBytes, DefaultScanBytes)
	if err != nil {
		t.Fatal(err)
	}
	if res.Wrapped {
		t.Fatal("Wrapped = true for a v2 file")
	}
	if len(res.Entries) != 1 || res.Entries[0].Entry == nil {
		t.Fatalf("legacy entries = %+v", res.Entries)
	}
	u, ok := res.Entries[0].Entry.Message.(agentcore.UserMessage)
	if !ok {
		t.Fatalf("legacy message type = %T", res.Entries[0].Entry.Message)
	}
	if got := agentcore.ContentToText(u.Content); got != "legacy hello" {
		t.Fatalf("legacy text = %q", got)
	}
	if res.Entries[0].Raw == nil {
		t.Fatal("legacy raw missing")
	}
}

func TestScanEntriesBoundedHeaderValidation(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	empty := filepath.Join(dir, "empty.jsonl")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ScanEntriesBounded(ctx, empty, 0, 10, 0, 0); err == nil {
		t.Fatal("empty file scan succeeded")
	}

	badHeader := filepath.Join(dir, "bad.jsonl")
	if err := os.WriteFile(badHeader, []byte("not-json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ScanEntriesBounded(ctx, badHeader, 0, 10, 0, 0); err == nil {
		t.Fatal("invalid header scan succeeded")
	}

	newer := filepath.Join(dir, "newer.jsonl")
	hb, _ := json.Marshal(SessionHeader{Version: SchemaVersion + 1, ID: "newer"})
	if err := os.WriteFile(newer, append(hb, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ScanEntriesBounded(ctx, newer, 0, 10, 0, 0); err == nil {
		t.Fatal("newer schema scan succeeded")
	}

	var msgs agentcore.MessageList
	msgs = append(msgs, scanUserMsg("x"))
	path, _, _, size := writeScanSession(t, "offsets", msgs)
	if _, err := ScanEntriesBounded(ctx, path, -1, 10, 0, 0); !errors.Is(err, ErrScanInvalidOffset) {
		t.Fatalf("negative offset error = %v, want ErrScanInvalidOffset", err)
	}
	if _, err := ScanEntriesBounded(ctx, path, 1, 10, 0, 0); !errors.Is(err, ErrScanInvalidOffset) {
		t.Fatalf("offset inside header error = %v, want ErrScanInvalidOffset", err)
	}
	if _, err := ScanEntriesBounded(ctx, path, size+1, 10, 0, 0); !errors.Is(err, ErrScanInvalidOffset) {
		t.Fatalf("offset past EOF error = %v, want ErrScanInvalidOffset", err)
	}
	emptyTail, err := ScanEntriesBounded(ctx, path, size, 10, 0, 0)
	if err != nil {
		t.Fatalf("offset at EOF: %v", err)
	}
	if len(emptyTail.Entries) != 0 || emptyTail.NextByteOffset != size {
		t.Fatalf("offset at EOF = %d entries next=%d", len(emptyTail.Entries), emptyTail.NextByteOffset)
	}
}

func TestScanEntriesBoundedMidLineStartDropsPartial(t *testing.T) {
	ctx := context.Background()
	var msgs agentcore.MessageList
	msgs = append(msgs, scanUserMsg("first"), scanUserMsg("second"))
	path, _, offsets, _ := writeScanSession(t, "scan-midline", msgs)

	res, err := ScanEntriesBounded(ctx, path, offsets[1]+4, 10, DefaultScanEntryBytes, DefaultScanBytes)
	if err != nil {
		t.Fatal(err)
	}
	if !res.PartialLineOmitted || !res.Truncated {
		t.Fatalf("mid-line start flags = partial:%v truncated:%v", res.PartialLineOmitted, res.Truncated)
	}
	if len(res.Entries) != 1 || res.Entries[0].Offset != offsets[2] {
		t.Fatalf("mid-line start entries = %v, want only %d", entryOffsets(res.Entries), offsets[2])
	}
}

func TestScanEntriesBoundedContextCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var msgs agentcore.MessageList
	msgs = append(msgs, scanUserMsg("x"))
	path, _, _, _ := writeScanSession(t, "scan-cancel", msgs)
	if _, err := ScanEntriesBounded(ctx, path, 0, 10, 0, 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled scan error = %v, want context.Canceled", err)
	}
}

// TestScanRejectsSymlinkAndNonRegular verifies the read-side no-follow rule for
// session files: a symlink at the final path component is refused by both
// scanners (rather than followed), a non-regular entry is refused, and a
// symlinked parent directory (legitimate home/tmp indirection) still works.
func TestScanRejectsSymlinkAndNonRegular(t *testing.T) {
	ctx := context.Background()
	path, _, _, _ := writeScanSession(t, "real-scan", agentcore.MessageList{scanUserMsg("hello")})

	// Symlinked session file (final component) is refused by both scanners.
	linkDir := t.TempDir()
	linkPath := filepath.Join(linkDir, FileName("link-scan"))
	if err := os.Symlink(path, linkPath); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	for name, fn := range map[string]func() (ScanResult, error){
		"forward": func() (ScanResult, error) {
			return ScanEntriesBounded(ctx, linkPath, 0, 10, DefaultScanEntryBytes, DefaultScanBytes)
		},
		"tail": func() (ScanResult, error) {
			return ScanTailBounded(ctx, linkPath, 10, DefaultScanEntryBytes, DefaultScanBytes)
		},
	} {
		res, err := fn()
		if err == nil {
			t.Fatalf("%s scanner followed a symlinked session file: %+v", name, res)
		}
		if !strings.Contains(err.Error(), "symbolic link") {
			t.Fatalf("%s scanner symlink error = %v, want symbolic-link refusal", name, err)
		}
	}

	// A non-regular entry (here a directory with the session file name) is
	// refused instead of opened.
	dirPath := filepath.Join(t.TempDir(), FileName("dir-scan"))
	if err := os.MkdirAll(dirPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := ScanEntriesBounded(ctx, dirPath, 0, 10, DefaultScanEntryBytes, DefaultScanBytes); err == nil {
		t.Fatal("forward scanner accepted a directory as a session file")
	} else if !strings.Contains(err.Error(), "regular") {
		t.Fatalf("forward scanner non-regular error = %v", err)
	}
	if _, err := ScanTailBounded(ctx, dirPath, 10, DefaultScanEntryBytes, DefaultScanBytes); err == nil {
		t.Fatal("tail scanner accepted a directory as a session file")
	}

	// A symlinked parent directory is still followed (only the final component
	// is anchored no-follow), so stores reached through a path symlink work.
	parentLink := filepath.Join(t.TempDir(), "store-link")
	if err := os.Symlink(filepath.Dir(path), parentLink); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	viaLink := filepath.Join(parentLink, filepath.Base(path))
	res, err := ScanEntriesBounded(ctx, viaLink, 0, 10, DefaultScanEntryBytes, DefaultScanBytes)
	if err != nil {
		t.Fatalf("scan via symlinked parent directory: %v", err)
	}
	if len(res.Entries) != 1 {
		t.Fatalf("scan via symlinked parent entries = %d, want 1", len(res.Entries))
	}
}
