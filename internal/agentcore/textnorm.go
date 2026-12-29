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
