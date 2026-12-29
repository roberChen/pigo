package agentcore

import (
	"strings"
	"unicode/utf8"
)

// NormalizeUTF8 replaces each invalid UTF-8 byte with one U+FFFD while leaving
// valid bytes (including a valid U+FFFD) untouched. Replacing every invalid
// byte individually matches encoding/json's wire sanitization, so local offset
// and length accounting stays identical to the remote JSON representation.
//
// Callers must normalize before recording any transcript length, base revision
// or cursor offset. The function is idempotent.
func NormalizeUTF8(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			b.WriteRune(utf8.RuneError)
			i++
			continue
		}
		b.WriteString(s[i : i+size])
		i += size
	}
	return b.String()
}

// CanonicalSubAgentID returns the public identity used for sub-agent registry
// keys, progress/end events and transcript requests. It uses the same per-byte
// normalization as NormalizeUTF8 so an ID survives local and JSON wire paths
// unchanged.
func CanonicalSubAgentID(id string) string {
	return NormalizeUTF8(id)
}

// ValidSubAgentTranscriptID reports whether id is accepted by the transcript
// protocol's target-ID validation. Plain IDs have the raw 256-byte bound. A
// canonical ID expanded by U+FFFD replacement is also accepted when the
// expansion is bounded by one replacement rune per original byte (at most 256
// runes and 768 bytes). Out-of-contract raw IDs remain rejected.
func ValidSubAgentTranscriptID(id string) bool {
	if len(id) <= SubAgentTranscriptMaxIDBytes {
		return true
	}
	hasReplacement := false
	for _, r := range id {
		if r == utf8.RuneError {
			hasReplacement = true
			break
		}
	}
	if !hasReplacement {
		return false
	}
	return len(id) <= SubAgentTranscriptMaxIDBytes*3 &&
		utf8.RuneCountInString(id) <= SubAgentTranscriptMaxIDBytes
}
