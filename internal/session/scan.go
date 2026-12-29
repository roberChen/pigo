// This file implements the bounded, streaming JSONL scan behind the
// session_log tool (tasks/spec-subagent-dispatch-reliability.md §3.9): a
// forward scanner from a byte offset and a backward tail scanner, both reading
// fixed 32 KiB chunks so an oversized line is never allocated in full.
//
// The scanner is deliberately only as smart as session_log needs. It validates
// the header (schema version, line 1) and decodes each entry line either as a
// wrapped v3 Entry ({id,parentId,timestamp,message}) or, for v1/v2 files, as a
// bare message migrated into an Entry, matching readSession. Lines larger than
// maxEntryBytes are skipped chunk by chunk to the newline while their byte
// count and SHA-256 are computed incrementally; they are returned as an omitted
// entry ({omitted:true,bytes:N,sha256:"…"}) instead of failing the whole scan.
//
// Budget and offset rules (spec §3.9, frozen):
//   - maxScanBytes is the aggregate scan budget of the call, counted in
//     physical entry-region bytes read (including line terminators). The header
//     line is metadata, read with its own bounded reader, and is not charged
//     against the entry scan budget.
//   - Output only ever contains complete physical lines. A budget that runs out
//     in the middle of a line drops that line entirely (no partial hash and no
//     partial JSON) and reports its starting offset as NextByteOffset.
//   - NextByteOffset always points at the start of the next unread or omitted
//     physical line. For a forward scan that is the line after the last one
//     returned; for a backward tail it is the line immediately before the first
//     returned entry (the next line a backward reader has not seen), or the
//     start of the incomplete line a budget cut fell into.
//   - Bytes and SHA256 of an omitted entry cover the line content without its
//     trailing newline (and without a trailing CR), matching the raw line the
//     non-omitted path returns.
package session

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"

	"github.com/roberChen/pigo/internal/agentcore"
)

const (
	// ScanChunkBytes is the fixed chunk size of the streaming scan.
	ScanChunkBytes = 32 << 10
	// DefaultScanEntryBytes is the session_log default max_entry_bytes: a
	// line above it is returned as an omitted digest entry.
	DefaultScanEntryBytes int64 = 256 << 10
	// DefaultScanBytes is the session_log default aggregate scan budget.
	DefaultScanBytes int64 = 32 << 20
	// maxHeaderScanBytes bounds the header line the scanner parses. A header
	// larger than this (for example a pathological persisted system prompt) is
	// skipped to its newline without being allocated; the scan still proceeds
	// and reports HeaderTruncated.
	maxHeaderScanBytes = 1 << 20
)

// ErrScanInvalidOffset reports a scan offset that does not fall on a physical
// line boundary (or is negative / past the end of the file).
var ErrScanInvalidOffset = errors.New("session: scan offset is not a valid line boundary")

// ScanEntry is one complete physical JSONL entry line observed by the scan.
//
// Raw holds the line content without its trailing newline for an ordinary
// entry. When a line exceeds maxEntryBytes, Omitted is true, Raw is nil, and
// Bytes/SHA256 describe the complete line without allocating it. Entry is the
// decoded v3 wrapper (or a synthesized wrapper for a v1/v2 bare message) when
// decoding succeeded; Invalid reports a line that parsed as neither.
type ScanEntry struct {
	// Offset is the byte offset of the first byte of the physical line.
	Offset int64
	// Bytes is the line content length excluding the trailing newline (and a
	// trailing CR).
	Bytes int64
	// Raw is the JSON line content (no trailing newline) when the line fit
	// within maxEntryBytes and was read into memory.
	Raw []byte
	// Omitted is true for an oversized line that was streamed and hashed
	// without allocating its content.
	Omitted bool
	// SHA256 is the lowercase hex SHA-256 of the line content (excluding the
	// trailing newline); set for omitted entries.
	SHA256 string
	// Entry is the decoded session entry when the line is valid JSON for the
	// file's schema version. Nil for omitted or invalid lines.
	Entry *Entry
	// Invalid is true when the line fit the allocation budget but could not be
	// decoded as an entry/message.
	Invalid bool
	// ParseError explains Invalid.
	ParseError string
}

// ScanResult is the outcome of one bounded forward or tail scan.
type ScanResult struct {
	// Header is the parsed session header. HeaderValid is false when the
	// header line exceeded maxHeaderScanBytes and was skipped.
	Header          SessionHeader
	HeaderValid     bool
	HeaderBytes     int64 // byte offset just past the header line (first entry starts here)
	HeaderTruncated bool
	Version         int
	// Wrapped reports whether entry lines are v3 wrapped entries (true) or
	// v1/v2 bare messages (false).
	Wrapped bool
	// StartOffset is the effective first byte offset scanned: for a forward
	// scan the requested offset (0 means the first entry, i.e. HeaderBytes);
	// for a tail scan the offset of the first returned entry (HeaderBytes when
	// none).
	StartOffset int64
	// Entries are the returned complete entry lines in ascending file order.
	Entries []ScanEntry
	// NextByteOffset is the offset of the next unread/omitted physical line.
	NextByteOffset int64
	// Truncated reports that the result does not cover every complete entry in
	// the scanned range: a limit was reached, the scan budget was exhausted, a
	// partial line was dropped, or an entry was omitted as oversized.
	Truncated bool
	// ScanTruncated reports that maxScanBytes stopped the scan before the
	// requested range was exhausted or cut through a line.
	ScanTruncated bool
	// PartialLineOmitted reports that a physical line was dropped because the
	// scan budget cut into it, the requested offset was mid-line, or the file
	// ended with an incomplete final line.
	PartialLineOmitted bool
	// PartialTailSkipped reports that a forward scan ignored an unterminated
	// trailing line at end of file.
	PartialTailSkipped bool
	// BytesScanned is the entry-region bytes consumed against maxScanBytes.
	BytesScanned int64
	// TotalKnown reports that the scan saw the whole entry region from the
	// first entry and can therefore state TotalEntries exactly.
	TotalKnown   bool
	TotalEntries int
}

// ScanEntriesBounded forwards-scans path from startOffset, returning at most
// limit complete entries (limit <= 0 means no count limit) within maxScanBytes.
// A startOffset of 0 means "from the first entry" (just after the header); any
// other value must be a physical line boundary (normally a previous
// NextByteOffset).
func ScanEntriesBounded(ctx context.Context, path string, startOffset int64, limit int, maxEntryBytes, maxScanBytes int64) (ScanResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ScanResult{}, err
	}
	if startOffset < 0 {
		return ScanResult{}, fmt.Errorf("%w: offset %d is negative", ErrScanInvalidOffset, startOffset)
	}
	if limit < 0 {
		limit = 0
	}
	if maxEntryBytes <= 0 {
		maxEntryBytes = DefaultScanEntryBytes
	}
	if maxScanBytes <= 0 {
		maxScanBytes = DefaultScanBytes
	}

	f, size, err := openScanFile(path)
	if err != nil {
		return ScanResult{}, err
	}
	defer f.Close()

	header, headerValid, headerTruncated, headerBytes, err := readScanHeader(f, size)
	if err != nil {
		return ScanResult{}, fmt.Errorf("session: scan %s: %w", path, err)
	}
	res := ScanResult{
		Header:          header,
		HeaderValid:     headerValid,
		HeaderBytes:     headerBytes,
		HeaderTruncated: headerTruncated,
		Version:         header.Version,
		Wrapped:         header.Version >= 3,
		StartOffset:     startOffset,
	}
	if !headerValid {
		// A skipped oversized header leaves the version unknown; v3 wrapped
		// entries are the current schema, so default to them.
		res.Wrapped = true
	}
	if startOffset > size {
		return ScanResult{}, fmt.Errorf("%w: offset %d is beyond end of file (%d bytes)", ErrScanInvalidOffset, startOffset, size)
	}

	start := startOffset
	scanBudget := maxScanBytes
	switch {
	case startOffset == 0:
		start = headerBytes
	case startOffset < headerBytes:
		return ScanResult{}, fmt.Errorf("%w: offset %d falls inside the session header (entries start at %d)", ErrScanInvalidOffset, startOffset, headerBytes)
	case startOffset > headerBytes && startOffset < size:
		boundary, err := atLineBoundary(f, startOffset)
		if err != nil {
			return ScanResult{}, err
		}
		if !boundary {
			// The caller landed mid-line: drop that partial line and continue
			// at the next physical line boundary, honouring the scan budget.
			next, consumed, hitBudget, err := skipPartialLine(f, startOffset, size, scanBudget)
			if err != nil {
				return ScanResult{}, err
			}
			res.BytesScanned += consumed
			res.PartialLineOmitted = true
			res.Truncated = true
			if hitBudget {
				res.ScanTruncated = true
				res.NextByteOffset = startOffset
				return res, nil
			}
			start = next
			scanBudget -= consumed
			if scanBudget <= 0 && start < size {
				// The partial-line skip consumed the whole scan budget; the
				// next line was never read.
				res.StartOffset = start
				res.ScanTruncated = true
				res.NextByteOffset = start
				return res, nil
			}
		}
	}

	res.StartOffset = start
	if start >= size {
		res.NextByteOffset = start
		res.TotalKnown = start == headerBytes
		return res, nil
	}

	avail := size - start
	readLen := avail
	budgetLimited := false
	if scanBudget > 0 && scanBudget < avail {
		readLen = scanBudget
		budgetLimited = true
	}
	section := io.NewSectionReader(f, start, readLen)
	br := bufio.NewReaderSize(section, ScanChunkBytes)

	pos := start
	totalEntries := 0
	hitLimit := false
	hitIncomplete := false
	for {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		lineStart := pos
		line, err := readScanLine(br, maxEntryBytes)
		if err != nil {
			return res, fmt.Errorf("session: scan %s at offset %d: %w", path, lineStart, err)
		}
		if line.consumed == 0 {
			break // end of snapshot or of the budget-limited section
		}
		pos += line.consumed
		if !line.complete {
			// Either the budget ran out inside this line or the file ends with
			// an unterminated final line. Neither is emitted.
			res.PartialLineOmitted = true
			res.Truncated = true
			res.NextByteOffset = lineStart
			if budgetLimited {
				res.ScanTruncated = true
			} else {
				res.PartialTailSkipped = true
			}
			hitIncomplete = true
			break
		}
		if !line.oversized && len(bytes.TrimSpace(line.raw)) == 0 {
			// Tolerate blank lines like readSession: not entries, but still
			// advance the cursor.
			res.NextByteOffset = pos
			continue
		}
		entry := buildScanEntry(line, lineStart, res.Wrapped, header)
		res.Entries = append(res.Entries, entry)
		totalEntries++
		res.NextByteOffset = pos
		if limit > 0 && len(res.Entries) >= limit {
			hitLimit = true
			break
		}
	}
	if len(res.Entries) > 0 {
		res.StartOffset = res.Entries[0].Offset
	} else {
		res.StartOffset = start
	}
	res.BytesScanned += pos - start

	switch {
	case hitIncomplete:
		// Flags and NextByteOffset were set at the cut line.
	case hitLimit:
		if pos < size {
			res.Truncated = true
			if budgetLimited && pos >= start+readLen {
				res.ScanTruncated = true
			}
		} else if start == headerBytes && !res.PartialLineOmitted {
			res.TotalKnown = true
			res.TotalEntries = totalEntries
		}
	case budgetLimited && pos < start+readLen:
		// Stopped before consuming the whole budget-limited section.
		res.NextByteOffset = pos
	default:
		// Reached the end of the snapshot or of the budget-limited section.
		if res.NextByteOffset == 0 {
			res.NextByteOffset = pos
		}
		if budgetLimited && pos < size {
			res.ScanTruncated = true
			res.Truncated = true
			res.NextByteOffset = pos
		} else if start == headerBytes && !res.PartialLineOmitted {
			res.TotalKnown = true
			res.TotalEntries = totalEntries
		}
	}
	if res.NextByteOffset == 0 {
		res.NextByteOffset = pos
	}
	if anyEntryOmitted(res.Entries) {
		res.Truncated = true
	}
	return res, nil
}

// ScanTailBounded backward-scans path from the end of the file, returning at
// most limit complete entries (limit <= 0 means no count limit) within
// maxScanBytes. Entries are returned in ascending file order. A budget cut that
// falls inside a line drops that line entirely and points NextByteOffset at its
// start; PartialLineOmitted is set.
func ScanTailBounded(ctx context.Context, path string, limit int, maxEntryBytes, maxScanBytes int64) (ScanResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ScanResult{}, err
	}
	if limit < 0 {
		limit = 0
	}
	if maxEntryBytes <= 0 {
		maxEntryBytes = DefaultScanEntryBytes
	}
	if maxScanBytes <= 0 {
		maxScanBytes = DefaultScanBytes
	}

	f, size, err := openScanFile(path)
	if err != nil {
		return ScanResult{}, err
	}
	defer f.Close()

	header, headerValid, headerTruncated, headerBytes, err := readScanHeader(f, size)
	if err != nil {
		return ScanResult{}, fmt.Errorf("session: scan %s: %w", path, err)
	}
	res := ScanResult{
		Header:          header,
		HeaderValid:     headerValid,
		HeaderBytes:     headerBytes,
		HeaderTruncated: headerTruncated,
		Version:         header.Version,
		Wrapped:         header.Version >= 3,
		StartOffset:     headerBytes,
		NextByteOffset:  headerBytes,
	}
	if !headerValid {
		res.Wrapped = true
	}
	if size <= headerBytes {
		res.TotalKnown = true
		return res, nil
	}

	end := size
	scannedStart := size
	last, err := byteAt(f, size-1)
	if err != nil {
		return ScanResult{}, err
	}
	if last != '\n' {
		// The file ends with an unterminated line: it is not a complete entry
		// and the tail never emits it.
		q, err := findPrevNewline(f, headerBytes, size)
		if err != nil {
			return ScanResult{}, err
		}
		lineStart := headerBytes
		if q >= 0 {
			lineStart = q + 1
		}
		res.PartialLineOmitted = true
		res.Truncated = true
		res.NextByteOffset = lineStart
		end = lineStart
		scannedStart = lineStart
		res.BytesScanned = size - lineStart
		if end <= headerBytes {
			res.TotalKnown = true
			return res, nil
		}
	}

	newestFirst := make([]ScanEntry, 0, 8)
	totalEntries := 0
	reachedStart := false
	for {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		if end <= headerBytes {
			reachedStart = true
			break
		}
		contentEnd := end - 1 // the terminating newline of the current line
		q, err := findPrevNewline(f, headerBytes, contentEnd)
		if err != nil {
			return ScanResult{}, err
		}
		lineStart := headerBytes
		if q >= 0 {
			lineStart = q + 1
		}
		budgetUsed := size - lineStart
		if maxScanBytes > 0 && budgetUsed > maxScanBytes {
			// The scan budget runs out inside this line. Drop it (no partial
			// JSON and no partial digest) and point NextByteOffset at its start.
			res.ScanTruncated = true
			res.PartialLineOmitted = true
			res.Truncated = true
			res.NextByteOffset = lineStart
			scannedStart = lineStart
			break
		}

		lineBytes := contentEnd - lineStart
		// Trim a trailing CR (tolerance for CRLF files).
		if lineBytes > 0 {
			if b, err := byteAt(f, contentEnd-1); err == nil && b == '\r' {
				lineBytes--
			}
		}
		if lineBytes+1 > maxSessionLineBytes {
			return ScanResult{}, fmt.Errorf("session: scan %s at offset %d: %w", path, lineStart, ErrSessionLineTooLarge)
		}

		var entry ScanEntry
		blank := false
		if lineBytes > maxEntryBytes {
			sha, err := hashRange(f, lineStart, lineBytes)
			if err != nil {
				return ScanResult{}, err
			}
			entry = ScanEntry{Offset: lineStart, Bytes: lineBytes, Omitted: true, SHA256: sha}
		} else {
			raw, err := readRange(f, lineStart, lineBytes)
			if err != nil {
				return ScanResult{}, err
			}
			if len(bytes.TrimSpace(raw)) == 0 {
				blank = true
			} else {
				entry = buildScanEntry(scanLine{raw: raw, contentBytes: lineBytes, complete: true}, lineStart, res.Wrapped, header)
			}
		}
		if blank {
			scannedStart = lineStart
			end = lineStart
			if maxScanBytes > 0 && size-lineStart >= maxScanBytes && lineStart > headerBytes {
				res.ScanTruncated = true
				res.Truncated = true
				res.NextByteOffset = lineStart
				break
			}
			continue
		}
		scannedStart = lineStart
		newestFirst = append(newestFirst, entry)
		totalEntries++
		end = lineStart

		if limit > 0 && len(newestFirst) >= limit {
			if lineStart <= headerBytes {
				res.NextByteOffset = headerBytes
				res.TotalKnown = true
				res.TotalEntries = totalEntries
			} else {
				q2, err := findPrevNewline(f, headerBytes, lineStart-1)
				if err != nil {
					return ScanResult{}, err
				}
				prevStart := headerBytes
				if q2 >= 0 {
					prevStart = q2 + 1
				}
				res.NextByteOffset = prevStart
				res.Truncated = true
			}
			break
		}
		if maxScanBytes > 0 && size-lineStart >= maxScanBytes && lineStart > headerBytes {
			res.ScanTruncated = true
			res.Truncated = true
			res.NextByteOffset = lineStart
			break
		}
	}

	// newestFirst is descending by offset; reverse into file order.
	res.Entries = make([]ScanEntry, len(newestFirst))
	for i := range newestFirst {
		res.Entries[i] = newestFirst[len(newestFirst)-1-i]
	}
	if len(res.Entries) > 0 {
		res.StartOffset = res.Entries[0].Offset
	} else {
		res.StartOffset = headerBytes
	}
	if reachedStart {
		res.TotalKnown = true
		res.TotalEntries = totalEntries
		res.NextByteOffset = headerBytes
	}
	if res.NextByteOffset == 0 {
		res.NextByteOffset = headerBytes
	}
	res.BytesScanned = size - scannedStart
	if maxScanBytes > 0 && res.BytesScanned > maxScanBytes {
		res.BytesScanned = maxScanBytes
	}
	if anyEntryOmitted(res.Entries) {
		res.Truncated = true
	}
	return res, nil
}

// buildScanEntry turns one complete physical line into a ScanEntry, decoding
// it as a wrapped v3 Entry or a bare v1/v2 message. Decode failures are kept on
// the entry (Invalid + ParseError) so the scan can continue; the raw line is
// preserved for the tool to render safely.
func buildScanEntry(line scanLine, offset int64, wrapped bool, header SessionHeader) ScanEntry {
	entry := ScanEntry{Offset: offset, Bytes: line.contentBytes}
	if line.oversized {
		entry.Omitted = true
		entry.SHA256 = line.sha
		return entry
	}
	entry.Raw = line.raw
	if wrapped {
		var e Entry
		if err := json.Unmarshal(line.raw, &e); err != nil {
			entry.Invalid = true
			entry.ParseError = err.Error()
			return entry
		}
		entry.Entry = &e
		return entry
	}
	// v1/v2: a bare message line migrated into an Entry, mirroring readSession.
	var one agentcore.MessageList
	if err := json.Unmarshal([]byte("["+string(line.raw)+"]"), &one); err != nil {
		entry.Invalid = true
		entry.ParseError = err.Error()
		return entry
	}
	if len(one) != 1 {
		entry.Invalid = true
		entry.ParseError = fmt.Sprintf("decoded to %d messages, want 1", len(one))
		return entry
	}
	entry.Entry = &Entry{Timestamp: header.UpdatedAt, Message: one[0]}
	return entry
}

func anyEntryOmitted(entries []ScanEntry) bool {
	for i := range entries {
		if entries[i].Omitted {
			return true
		}
	}
	return false
}

// scanLine is one physical line read by readScanLine.
type scanLine struct {
	raw          []byte // content (no trailing newline/CR) when !oversized
	contentBytes int64
	oversized    bool
	sha          string
	complete     bool // terminated by a newline
	consumed     int64
}

// readScanLine reads one physical line from br in buffered chunks. Content up
// to maxEntryBytes is accumulated; once a line exceeds it the buffer is dropped
// and the rest is streamed into a SHA-256, so an oversized line never allocates
// its full length. An unterminated final line is returned with complete=false.
func readScanLine(br *bufio.Reader, maxEntryBytes int64) (scanLine, error) {
	var out scanLine
	var buf []byte
	var h hash.Hash
	gotNewline := false
	for !gotNewline {
		frag, err := br.ReadSlice('\n')
		if len(frag) > 0 {
			out.consumed += int64(len(frag))
			content := frag
			if frag[len(frag)-1] == '\n' {
				gotNewline = true
				content = frag[:len(frag)-1]
				if len(content) > 0 && content[len(content)-1] == '\r' {
					content = content[:len(content)-1]
				}
			}
			if !out.oversized {
				if out.contentBytes+int64(len(content)) <= maxEntryBytes {
					buf = append(buf, content...)
					out.contentBytes += int64(len(content))
				} else {
					h = sha256.New()
					h.Write(buf)
					h.Write(content)
					buf = nil
					out.oversized = true
					out.contentBytes += int64(len(content))
				}
			} else {
				if h == nil {
					h = sha256.New()
				}
				h.Write(content)
				out.contentBytes += int64(len(content))
			}
			if out.contentBytes+1 > maxSessionLineBytes {
				return out, ErrSessionLineTooLarge
			}
		}
		switch err {
		case nil:
			// newline seen; done
		case bufio.ErrBufferFull:
			continue
		case io.EOF:
			out.complete = false
			if out.consumed == 0 {
				return out, nil
			}
			return out, nil
		default:
			return out, err
		}
	}
	out.complete = true
	if out.oversized {
		if h == nil {
			h = sha256.New()
		}
		out.sha = hex.EncodeToString(h.Sum(nil))
	} else {
		out.raw = buf
	}
	return out, nil
}

// openScanFile opens path while refusing symbolic links and non-regular files.
//
// The session directory is opened once as an os.Root and the file is opened
// relative to that anchored descriptor, which uses openat with O_NOFOLLOW on
// unix and O_NOFOLLOW_ANY on Windows: a symlink planted at the session file
// cannot redirect the read outside the session store. The pre-open Lstat
// refuses a symlink final component, the fstat refuses a non-regular
// descriptor, and a post-open Lstat plus os.SameFile identity check refuses a
// path whose final component was swapped for a symlink (or another file) while
// the open was in flight, closing the Lstat-then-Open TOCTOU window.
func openScanFile(path string) (*os.File, int64, error) {
	base := filepath.Base(path)
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, 0, fmt.Errorf("session: scan %s: %w", path, err)
	}
	defer root.Close()
	info, err := root.Lstat(base)
	if err != nil {
		return nil, 0, fmt.Errorf("session: scan %s: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, 0, fmt.Errorf("session: scan %s: refusing to follow a symbolic link", path)
	}
	if !info.Mode().IsRegular() {
		return nil, 0, fmt.Errorf("session: scan %s: not a regular file", path)
	}
	f, err := root.Open(base)
	if err != nil {
		return nil, 0, fmt.Errorf("session: scan %s: %w", path, err)
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, 0, fmt.Errorf("session: scan %s: %w", path, err)
	}
	if !fi.Mode().IsRegular() {
		_ = f.Close()
		return nil, 0, fmt.Errorf("session: scan %s: not a regular file", path)
	}
	after, err := root.Lstat(base)
	if err != nil {
		_ = f.Close()
		return nil, 0, fmt.Errorf("session: scan %s: %w", path, err)
	}
	if after.Mode()&os.ModeSymlink != 0 {
		_ = f.Close()
		return nil, 0, fmt.Errorf("session: scan %s: refusing to follow a symbolic link", path)
	}
	if !after.Mode().IsRegular() || !os.SameFile(after, fi) {
		_ = f.Close()
		return nil, 0, fmt.Errorf("session: scan %s: file changed while opening (not a stable regular file)", path)
	}
	return f, fi.Size(), nil
}

// readScanHeader reads and validates the session header line (line 1). A line
// larger than maxHeaderScanBytes is drained to its newline without allocation
// and reported as HeaderTruncated; a line larger than the C9 session limit is
// an error.
func readScanHeader(f *os.File, size int64) (header SessionHeader, valid, truncated bool, headerBytes int64, err error) {
	if size <= 0 {
		return SessionHeader{}, false, false, 0, errors.New("empty file (no header)")
	}
	br := bufio.NewReaderSize(io.NewSectionReader(f, 0, size), ScanChunkBytes)
	var raw []byte
	tooLong := false
	consumed := int64(0)
	for {
		frag, rerr := br.ReadSlice('\n')
		if len(frag) > 0 {
			consumed += int64(len(frag))
			if !tooLong {
				content := frag
				if frag[len(frag)-1] == '\n' {
					content = frag[:len(frag)-1]
				}
				if int64(len(raw)+len(content)) > maxHeaderScanBytes {
					tooLong = true
					raw = nil
				} else {
					raw = append(raw, content...)
				}
			}
			if consumed > maxSessionLineBytes {
				return SessionHeader{}, false, false, consumed, ErrSessionLineTooLarge
			}
		}
		switch rerr {
		case nil:
			// complete header line
		case bufio.ErrBufferFull:
			continue
		case io.EOF:
			if consumed == 0 {
				return SessionHeader{}, false, false, 0, errors.New("empty file (no header)")
			}
			// A header without a trailing newline is tolerated (readJSONLine
			// accepts the final line without one).
		default:
			return SessionHeader{}, false, false, consumed, rerr
		}
		break
	}
	if tooLong {
		return SessionHeader{}, false, true, consumed, nil
	}
	if err := json.Unmarshal(raw, &header); err != nil {
		return SessionHeader{}, false, false, consumed, fmt.Errorf("parse header: %w", err)
	}
	if header.Version == 0 {
		return SessionHeader{}, false, false, consumed, errors.New("header missing version")
	}
	if header.Version > SchemaVersion {
		return SessionHeader{}, false, false, consumed, fmt.Errorf("file schema version %d newer than supported %d", header.Version, SchemaVersion)
	}
	return header, true, false, consumed, nil
}

// atLineBoundary reports whether off is the first byte of a physical line,
// i.e. the byte immediately before it is a newline.
func atLineBoundary(f *os.File, off int64) (bool, error) {
	b, err := byteAt(f, off-1)
	if err != nil {
		return false, err
	}
	return b == '\n', nil
}

// skipPartialLine drains the remainder of a mid-line starting offset up to the
// next newline, bounded by budget. It returns the offset after that newline,
// the physical bytes consumed, and whether the budget stopped it first.
func skipPartialLine(f *os.File, off, size, budget int64) (next, consumed int64, hitBudget bool, err error) {
	if off >= size {
		return off, 0, false, nil
	}
	sr := io.NewSectionReader(f, off, size-off)
	br := bufio.NewReaderSize(sr, ScanChunkBytes)
	for {
		frag, rerr := br.ReadSlice('\n')
		consumed += int64(len(frag))
		if budget > 0 && consumed > budget {
			// Only the bytes within budget count as consumed and the line is
			// not complete within it.
			return off, budget, true, nil
		}
		switch rerr {
		case nil:
			return off + consumed, consumed, false, nil
		case bufio.ErrBufferFull:
			continue
		case io.EOF:
			// No newline before end of file: the rest is an incomplete line.
			return size, consumed, false, nil
		default:
			return off, consumed, false, rerr
		}
	}
}

// byteAt reads one byte at off.
func byteAt(f *os.File, off int64) (byte, error) {
	var b [1]byte
	n, err := f.ReadAt(b[:], off)
	if n == 1 {
		return b[0], nil
	}
	if err != nil {
		return 0, err
	}
	return 0, io.ErrUnexpectedEOF
}

// readRange reads exactly n bytes at off into a new slice (n must already be
// bounded by maxEntryBytes).
func readRange(f *os.File, off, n int64) ([]byte, error) {
	if n <= 0 {
		return nil, nil
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(io.NewSectionReader(f, off, n), buf); err != nil {
		return nil, err
	}
	return buf, nil
}

// hashRange streams [off, off+n) into SHA-256 in fixed chunks without
// allocating the range.
func hashRange(f *os.File, off, n int64) (string, error) {
	h := sha256.New()
	buf := make([]byte, ScanChunkBytes)
	if _, err := io.CopyBuffer(h, io.NewSectionReader(f, off, n), buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// findPrevNewline returns the largest offset in [minOff, endExclusive) whose
// byte is '\n', or -1 when there is none. It reads backward in fixed chunks.
func findPrevNewline(f *os.File, minOff, endExclusive int64) (int64, error) {
	if endExclusive <= minOff {
		return -1, nil
	}
	buf := make([]byte, ScanChunkBytes)
	for chunkEnd := endExclusive; chunkEnd > minOff; {
		chunkStart := chunkEnd - ScanChunkBytes
		if chunkStart < minOff {
			chunkStart = minOff
		}
		n := int(chunkEnd - chunkStart)
		if _, err := io.ReadFull(io.NewSectionReader(f, chunkStart, int64(n)), buf[:n]); err != nil {
			return -1, err
		}
		for i := n - 1; i >= 0; i-- {
			if buf[i] == '\n' {
				return chunkStart + int64(i), nil
			}
		}
		chunkEnd = chunkStart
	}
	return -1, nil
}
