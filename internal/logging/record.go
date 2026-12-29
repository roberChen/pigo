// This file implements the JSONL record model shared by the slog handler and
// the rotating writer: an ordered field tree, the JSON encoder that renders it
// as one line, and the UTF-8-safe head/tail truncation that keeps every record
// inside MaxRecordBytes without ever producing invalid JSON.
//
// A record is capped at 64 KiB because a single pathological attribute (a 66 KiB
// error string, a captured stack) must not blow the read budget of the log
// tools or leave a line so large that a partial tail cannot be skipped. When a
// record is over budget the largest free-text values are shortened in the
// middle — keeping the head and the tail, which is where the identifying part
// and the actual error live — and the record gains "truncated":true plus a
// "field_truncated" list naming the fields that were cut (dotted paths when a
// group is involved). If no free text is left to shrink, the record degrades to
// a minimal identifying line rather than overflow.
package logging

import (
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"unicode/utf8"
)

// MaxRecordBytes is the hard upper bound on one encoded JSONL record, excluding
// the trailing newline.
const MaxRecordBytes = 64 << 10

// Truncation thresholds: a value is only shortened when it is large enough that
// halving it still says something useful, and the shrink loop always halves the
// largest candidate so it converges in a handful of steps.
const (
	minStringShrink = 32
	minRawShrink    = 256
	maxShrinkSteps  = 96
)

// fieldKind classifies how a field's text is encoded.
type fieldKind uint8

const (
	// kindString is free text. The handler redacts it once; the encoder may
	// head/tail truncate it and re-quote it.
	kindString fieldKind = iota
	// kindLiteral is an already-encoded JSON token: a quoted timestamp, level
	// or component name, a number, a boolean.
	kindLiteral
	// kindRaw is an arbitrary JSON value produced from slog.Any. Its text was
	// redacted and validated by the handler; when oversized it is replaced
	// wholesale by a summary string.
	kindRaw
	// kindGroup is a nested JSON object produced by a slog group.
	kindGroup
)

// field is one key/value pair of a record. Fields are kept in insertion order
// so a record reads the same way twice.
type field struct {
	key   string
	kind  fieldKind
	str   string // kindString: raw text; kindLiteral/kindRaw: encoded JSON
	group []field
}

// encodeObject renders fields as one JSON object. When truncated is non-empty
// the object also carries "truncated":true and "field_truncated":[...] so a
// reader can tell a shortened record from a complete one.
func encodeObject(fields []field, truncated []string) []byte {
	buf := make([]byte, 0, estimateSize(fields)+len(truncated)*16+4)
	buf = append(buf, '{')
	for i := range fields {
		if i > 0 {
			buf = append(buf, ',')
		}
		f := &fields[i]
		buf = appendJSONString(buf, f.key)
		buf = append(buf, ':')
		buf = appendFieldValue(buf, f)
	}
	if len(truncated) > 0 {
		if len(fields) > 0 {
			buf = append(buf, ',')
		}
		buf = append(buf, `"truncated":true,"field_truncated":[`...)
		for i, k := range truncated {
			if i > 0 {
				buf = append(buf, ',')
			}
			buf = appendJSONString(buf, k)
		}
		buf = append(buf, ']')
	}
	buf = append(buf, '}')
	return buf
}

// appendFieldValue renders one field's value.
func appendFieldValue(buf []byte, f *field) []byte {
	switch f.kind {
	case kindString:
		return appendJSONString(buf, f.str)
	case kindGroup:
		return append(buf, encodeObject(f.group, nil)...)
	default:
		return append(buf, f.str...)
	}
}

// estimateSize approximates the encoded size of fields so the encoder allocates
// once. An underestimate is harmless; append grows the buffer.
func estimateSize(fields []field) int {
	size := 2
	for i := range fields {
		size += len(fields[i].key) + 6
		if fields[i].kind == kindGroup {
			size += estimateSize(fields[i].group)
		} else {
			size += len(fields[i].str)
		}
	}
	return size
}

// shrinkSlot points at one free-text field that truncation may shorten. The
// pointer stays valid across re-encodes because shrinking never appends to or
// reallocates the field slices.
type shrinkSlot struct {
	path string
	f    *field
}

// collectShrinkable walks fields, recording every string and raw value with its
// dotted path for field_truncated.
func collectShrinkable(fields []field, prefix string, out *[]shrinkSlot) {
	for i := range fields {
		f := &fields[i]
		path := prefix + f.key
		switch f.kind {
		case kindString, kindRaw:
			*out = append(*out, shrinkSlot{path: path, f: f})
		case kindGroup:
			collectShrinkable(f.group, path+".", out)
		}
	}
}

// encodeCapped renders fields as a JSON object line of at most max bytes. A
// record that fits is encoded exactly once and returned unchanged. An oversized
// record is shortened deterministically: the largest free-text value is halved
// (head + tail, cut on rune boundaries) and the record is re-encoded, repeating
// until it fits. Shrinking happens on a private deep copy, so a handler's
// preformatted attributes (whose group slices are shared between records) are
// never modified. If no free text is left to shrink (a record with thousands of
// tiny fields) the record degrades to a minimal identifying line rather than
// overflow.
func encodeCapped(fields []field, max int) []byte {
	line := encodeObject(fields, nil)
	if len(line) <= max {
		return line
	}
	origLen := len(line)

	work := cloneFields(fields)
	var slots []shrinkSlot
	collectShrinkable(work, "", &slots)
	cut := make([]string, 0, 4)
	seen := make(map[string]struct{}, 4)
	mark := func(path string) {
		if _, ok := seen[path]; ok {
			return
		}
		seen[path] = struct{}{}
		cut = append(cut, path)
	}

	for step := 0; step < maxShrinkSteps && len(line) > max; step++ {
		best, bestLen := -1, 0
		for i := range slots {
			f := slots[i].f
			n := 0
			switch f.kind {
			case kindString:
				if len(f.str) > minStringShrink {
					n = len(f.str)
				}
			case kindRaw:
				if len(f.str) > minRawShrink {
					n = len(f.str)
				}
			}
			if n > bestLen {
				best, bestLen = i, n
			}
		}
		if best < 0 {
			break
		}
		f := slots[best].f
		if f.kind == kindRaw {
			f.kind = kindString
			f.str = fmt.Sprintf("<omitted %d bytes of json>", len(f.str))
		} else {
			f.str = truncateMid(f.str, len(f.str)/2)
		}
		mark(slots[best].path)
		line = encodeObject(work, cut)
	}
	if len(line) <= max {
		return line
	}
	return minimalRecord(work, origLen, max)
}

// cloneFields deep-copies a field tree. Group slices are shared between a
// handler's preformatted attributes and every record it writes, so truncation
// must work on a copy.
func cloneFields(fields []field) []field {
	out := make([]field, len(fields))
	for i := range fields {
		out[i] = fields[i]
		if out[i].kind == kindGroup {
			out[i].group = cloneFields(fields[i].group)
		}
	}
	return out
}

// minimalRecord is the last-resort shape for a record that cannot fit even with
// every value shortened: the identifying top-level fields (time, level,
// component, pid, seq), a bounded message, and the original byte count. It
// always fits.
func minimalRecord(fields []field, origLen, max int) []byte {
	base := make([]field, 0, 6)
	msg := ""
	for _, f := range fields {
		switch f.key {
		case "time", "level", "component", "pid", "seq":
			base = append(base, field{key: f.key, kind: kindLiteral, str: f.str})
		case "msg":
			if f.kind == kindString {
				msg = f.str
			}
		}
	}
	tail := []field{
		{key: "truncated", kind: kindLiteral, str: "true"},
		{key: "record_bytes", kind: kindLiteral, str: strconv.Itoa(origLen)},
	}
	if msg != "" {
		withTail := make([]field, 0, len(base)+len(tail))
		withTail = append(withTail, base...)
		withTail = append(withTail, tail...)
		budget := max - len(encodeObject(withTail, nil)) - 32
		if budget > 0 {
			withMsg := make([]field, 0, len(base)+len(tail)+1)
			withMsg = append(withMsg, base...)
			withMsg = append(withMsg, field{key: "msg", kind: kindString, str: truncateMid(msg, budget)})
			withMsg = append(withMsg, tail...)
			if line := encodeObject(withMsg, nil); len(line) <= max {
				return line
			}
		}
	}
	return []byte(`{"level":"error","msg":"logging: record too large to encode","truncated":true,"record_bytes":` +
		strconv.Itoa(origLen) + `}`)
}

// truncateMid shortens s to at most limit bytes by keeping its head and tail
// with an omission marker between them. Cuts happen on UTF-8 rune boundaries, so
// the result is always valid UTF-8 whenever the input was.
func truncateMid(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if len(s) <= limit {
		return s
	}
	markerLen := len(omissionMarker(len(s)))
	budget := limit - markerLen
	if budget < 2 {
		// No room for a marker: keep a rune-safe head only.
		return headBytes(s, limit)
	}
	headBudget := budget / 2
	tailBudget := budget - headBudget
	head := headBytes(s, headBudget)
	tail := s[tailStart(s, tailBudget):]
	omitted := len(s) - len(head) - len(tail)
	out := head + omissionMarker(omitted) + tail
	if len(out) > limit {
		// The marker shrank by fewer digits than expected; fall back to the head.
		return headBytes(s, limit)
	}
	return out
}

// omissionMarker renders the in-band marker that replaces the middle of a cut
// value. It reports the omitted byte count so a reader can tell how much is
// missing.
func omissionMarker(omitted int) string {
	return fmt.Sprintf("...[%d bytes omitted]...", omitted)
}

// headBytes returns the longest prefix of s of at most n bytes that ends on a
// rune boundary.
func headBytes(s string, n int) string {
	if n >= len(s) {
		return s
	}
	if n <= 0 {
		return ""
	}
	i := n
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	return s[:i]
}

// tailStart returns the index of the longest suffix of s of at most n bytes that
// starts on a rune boundary.
func tailStart(s string, n int) int {
	if n >= len(s) {
		return 0
	}
	if n <= 0 {
		return len(s)
	}
	i := len(s) - n
	for i < len(s) && !utf8.RuneStart(s[i]) {
		i++
	}
	return i
}

const hexDigits = "0123456789abcdef"

// appendJSONString appends s as a JSON string literal. It escapes the mandatory
// characters plus U+2028/U+2029 like encoding/json, and replaces invalid UTF-8
// bytes with the replacement character so the output is always valid JSON.
func appendJSONString(dst []byte, s string) []byte {
	dst = append(dst, '"')
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			if b >= 0x20 && b != '"' && b != '\\' {
				dst = append(dst, b)
				i++
				continue
			}
			switch b {
			case '"':
				dst = append(dst, '\\', '"')
			case '\\':
				dst = append(dst, '\\', '\\')
			case '\n':
				dst = append(dst, '\\', 'n')
			case '\r':
				dst = append(dst, '\\', 'r')
			case '\t':
				dst = append(dst, '\\', 't')
			default:
				dst = append(dst, '\\', 'u', '0', '0', hexDigits[b>>4], hexDigits[b&0xF])
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			dst = append(dst, `\ufffd`...)
			i++
			continue
		}
		if r == '\u2028' || r == '\u2029' {
			dst = append(dst, `\u202`...)
			dst = append(dst, hexDigits[r&0xF])
			i += size
			continue
		}
		dst = append(dst, s[i:i+size]...)
		i += size
	}
	return append(dst, '"')
}

// quoteJSONString renders s as a JSON string literal. It is only used on small,
// already-validated values (keys, timestamps, level names).
func quoteJSONString(s string) string {
	return string(appendJSONString(nil, s))
}

// levelName renders a slog level as the lower-case word the log tools filter on
// ("debug", "info", "warn", "error"); custom levels keep slog's numeric suffix.
func levelName(l slog.Level) string {
	return strings.ToLower(l.String())
}
