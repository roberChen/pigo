package provider

// Protocol normalization (US-001, #538). The user-facing --protocol / protocol
// value accepts three OpenAI wire variants in addition to anthropic:
//
//	openai           → Chat Completions (POST {base_url}/chat/completions)
//	openai/chat      → Chat Completions (alias of "openai")
//	openai/resp_api  → Responses API    (POST {base_url}/responses)
//	anthropic        → Anthropic Messages
//	""               → unset; downstream falls back to model-id heuristics
//
// NormalizeProtocol collapses these into a small set of canonical internal
// selectors so ResolveProvider (#543) can switch on chat vs resp_api without
// re-parsing surface syntax. "openai" and "openai/chat" both normalize to
// ProtocolOpenAI, keeping the existing Chat Completions path byte-for-byte
// unchanged; only "openai/resp_api" produces the new selector.

import (
	"fmt"
	"strings"
)

// ProtocolOpenAIResponses is the canonical selector for the OpenAI Responses
// API wire format (POST {base_url}/responses). It is distinct from
// ProtocolOpenAI (Chat Completions) so ResolveProvider can route to the
// Responses driver.
const ProtocolOpenAIResponses = "openai/resp_api"

// NormalizeProtocol maps a raw --protocol / protocol value to a canonical
// internal selector. Input is trimmed and lower-cased before matching. An empty
// value stays empty (unset → model-id heuristics). Recognized values normalize
// to ProtocolOpenAI, ProtocolOpenAIResponses, or ProtocolAnthropic. Any other
// value is an error naming the accepted set, so a typo surfaces to the caller
// for exit-code mapping instead of silently falling through.
func NormalizeProtocol(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return "", nil
	case ProtocolOpenAI, "openai/chat":
		return ProtocolOpenAI, nil
	case ProtocolOpenAIResponses:
		return ProtocolOpenAIResponses, nil
	case ProtocolAnthropic:
		return ProtocolAnthropic, nil
	default:
		return "", fmt.Errorf("unknown --protocol %q (want openai|openai/chat|openai/resp_api|anthropic)", raw)
	}
}

// WireReplaysThinking reports whether a wire protocol echoes historical
// assistant thinking blocks in later requests. Anthropic Messages requires
// signed thinking blocks to be replayed verbatim on a tool-use turn; the
// OpenAI Chat Completions and Responses wires carry only text and tool calls,
// so historical thinking never reaches the model there. An empty/unknown
// protocol returns true so a caller that cannot classify the wire keeps the
// context rather than silently discarding it.
func WireReplaysThinking(protocol string) bool {
	canonical, err := NormalizeProtocol(protocol)
	if err != nil {
		return true
	}
	switch canonical {
	case ProtocolAnthropic:
		return true
	case ProtocolOpenAI, ProtocolOpenAIResponses:
		return false
	default:
		return true
	}
}

// ReplaysThinking reports whether the named provider's wire echoes historical
// assistant thinking blocks. It resolves the protocol from the provider
// registry (built-in or custom) and defaults to true for an unknown provider,
// matching WireReplaysThinking's conservative fallback.
//
// Callers that account for or serialize history use this to keep the estimate
// and the transcript aligned with what the provider actually receives: on an
// OpenAI-wire provider a thinking block costs nothing on the request, while
// Anthropic replays it (and its signature/redacted payload).
func ReplaysThinking(providerName string) bool {
	spec, ok := LookupProviderSpec(providerName)
	if !ok {
		return true
	}
	return WireReplaysThinking(spec.Protocol)
}

// ProtocolLabel maps a raw --protocol value to the human-facing label shown in
// the startup banner's Protocol row, so the displayed wire format matches what
// pigo actually speaks. It differs from NormalizeProtocol in one deliberate way:
// the bare "openai" input is surfaced as "openai/chat", making the Chat
// Completions variant explicit rather than ambiguous. "openai/resp_api" and
// "anthropic" pass through as themselves.
//
// An empty input returns empty (the banner then falls back to "—" or the
// provider name, so an unset protocol on a named/inferred provider is not
// mislabeled). An unrecognized value returns the trimmed input verbatim — the
// label is presentation-only and must never fail; a real typo is already
// rejected upstream by NormalizeProtocol during resolution.
func ProtocolLabel(raw string) string {
	canonical, err := NormalizeProtocol(raw)
	if err != nil {
		return strings.TrimSpace(raw)
	}
	switch canonical {
	case ProtocolOpenAI:
		return "openai/chat"
	case ProtocolOpenAIResponses:
		return ProtocolOpenAIResponses
	case ProtocolAnthropic:
		return ProtocolAnthropic
	default:
		return ""
	}
}
