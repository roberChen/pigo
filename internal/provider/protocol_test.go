package provider

import (
	"strings"
	"testing"
)

func TestNormalizeProtocol(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		want    string
		wantErr bool
	}{
		{"empty stays empty", "", "", false},
		{"openai", "openai", ProtocolOpenAI, false},
		{"openai/chat aliases openai", "openai/chat", ProtocolOpenAI, false},
		{"openai/resp_api distinct", "openai/resp_api", ProtocolOpenAIResponses, false},
		{"anthropic unchanged", "anthropic", ProtocolAnthropic, false},
		{"case-insensitive", "OpenAI/Resp_API", ProtocolOpenAIResponses, false},
		{"trimmed", "  openai/chat  ", ProtocolOpenAI, false},
		{"unknown rejected", "openai/foo", "", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NormalizeProtocol(tc.in)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("NormalizeProtocol(%q) = %q, want error", tc.in, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("NormalizeProtocol(%q) unexpected error: %v", tc.in, err)
			}
			if got != tc.want {
				t.Errorf("NormalizeProtocol(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// The rejection message must name every accepted value so a user with a typo
// can self-correct without reading source.
func TestNormalizeProtocolErrorNamesAcceptedValues(t *testing.T) {
	_, err := NormalizeProtocol("openai/foo")
	if err == nil {
		t.Fatal("expected error for unknown protocol")
	}
	for _, want := range []string{"openai", "openai/chat", "openai/resp_api", "anthropic"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q missing accepted value %q", err.Error(), want)
		}
	}
}

// TestWireReplaysThinking pins which wires echo historical assistant thinking
// back to the model. Anthropic Messages requires signed thinking blocks to be
// replayed on a tool-use turn; the OpenAI Chat Completions and Responses wires
// carry only text and tool calls, so historical thinking never reaches the
// model there. An empty or unknown protocol keeps the conservative default
// (replay) so a caller that cannot classify the wire does not discard context.
func TestWireReplaysThinking(t *testing.T) {
	cases := map[string]bool{
		"anthropic":             true,
		"openai":                false,
		"openai/chat":           false,
		"openai/resp_api":       false,
		"":                      true,
		"openai/not-a-protocol": true,
	}
	for proto, want := range cases {
		if got := WireReplaysThinking(proto); got != want {
			t.Errorf("WireReplaysThinking(%q) = %v, want %v", proto, got, want)
		}
	}
}

// TestReplaysThinkingProviderLookup verifies the provider-name resolution path
// that PlanCompaction uses: built-in specs resolve by their protocol, and an
// unknown provider falls back to the conservative replay default.
func TestReplaysThinkingProviderLookup(t *testing.T) {
	if !ReplaysThinking("anthropic") {
		t.Error("anthropic should replay thinking")
	}
	if ReplaysThinking("openai") {
		t.Error("openai should drop historical thinking")
	}
	if ReplaysThinking("openrouter") {
		t.Error("openrouter (openai/chat wire) should drop historical thinking")
	}
	if !ReplaysThinking("no-such-provider") {
		t.Error("unknown provider should default to replaying thinking")
	}
}
