package agentcore

import (
	"encoding/json"
	"testing"
	"unicode/utf8"
)

// This file implements unit tests for transcript UTF-8 canonicalization.

func TestNormalizeUTF8PerInvalidByte(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"valid", "plain 中文", "plain 中文"},
		{"valid replacement rune", "a\ufffdb", "a\ufffdb"},
		{"isolated invalid", "a" + string([]byte{0xff}) + "b", "a\ufffdb"},
		{"consecutive invalid", string([]byte{0xff, 0xfe}), "\ufffd\ufffd"},
		{"gbk run", "x" + string([]byte{0xC4, 0xE3, 0xBA, 0xC3}) + "y", "x" + NormalizeUTF8(string([]byte{0xC4, 0xE3, 0xBA, 0xC3})) + "y"},
		{"empty", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := NormalizeUTF8(tc.in)
			if got != tc.want {
				t.Fatalf("NormalizeUTF8(%q) = %q, want %q", tc.in, got, tc.want)
			}
			if !utf8.ValidString(got) {
				t.Fatalf("NormalizeUTF8(%q) = %q is still invalid UTF-8", tc.in, got)
			}
			if again := NormalizeUTF8(got); again != got {
				t.Fatalf("NormalizeUTF8 is not idempotent: %q -> %q", got, again)
			}
		})
	}
}

func TestNewToolCallContentCanonicalizesID(t *testing.T) {
	raw := "call-" + string([]byte{0xff, 0xfe})
	c := NewToolCallContent(raw, "read", json.RawMessage(`{}`))
	want := "call-\ufffd\ufffd"
	if c.ID != want {
		t.Fatalf("NewToolCallContent ID = %q, want %q", c.ID, want)
	}
	if c.ID != CanonicalSubAgentID(raw) {
		t.Fatalf("CanonicalSubAgentID = %q, content ID = %q", CanonicalSubAgentID(raw), c.ID)
	}
}
