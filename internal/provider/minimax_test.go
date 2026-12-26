// Tests for the MiniMax built-in (minimax / minimax-cn), pinned against the
// vendor's official API references:
//
//   - https://platform.minimax.io/docs/api-reference/text-anthropic-api
//   - https://platform.minimax.io/docs/api-reference/text-openai-api
//   - https://platform.minimax.io/docs/guides/quickstart-preparation
//
// Three things there are easy to get subtly wrong, and each one silently breaks
// every request rather than degrading:
//
//   - the Anthropic-compatible path is /anthropic/v1/messages, so the driver's
//     "{base}/messages" needs the version segment in the base URL;
//   - the current lineup is M4 / M3.1-Flash / M3, each with a 1M window;
//   - the reasoning channel is {"type":"adaptive"} + output_config.effort, NOT
//     Anthropic's enabled/budget_tokens (which MiniMax rejects with a 400).
package provider

import (
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
)

// TestMiniMaxAnthropicEndpointHasVersionSegment pins the base URL the driver
// appends "/messages" to. The SDK's ANTHROPIC_BASE_URL stops at /anthropic and
// adds /v1/messages itself; pigo's base must therefore already carry /v1.
func TestMiniMaxAnthropicEndpointHasVersionSegment(t *testing.T) {
	cases := map[string]string{
		"minimax":    "https://api.minimax.io/anthropic/v1",
		"minimax-cn": "https://api.minimaxi.com/anthropic/v1",
	}
	for name, want := range cases {
		spec, ok := LookupProviderSpec(name)
		if !ok {
			t.Fatalf("provider %q not found in registry", name)
		}
		if spec.DefaultBaseURL != want {
			t.Errorf("%s base_url = %q, want %q", name, spec.DefaultBaseURL, want)
		}
		if spec.Protocol != ProtocolAnthropic {
			t.Errorf("%s protocol = %q, want %q", name, spec.Protocol, ProtocolAnthropic)
		}
		// The endpoint the SDK documents is /anthropic/v1/messages; the driver
		// composes base + "/messages", so that concatenation must match it.
		if got := spec.DefaultBaseURL + "/messages"; !strings.HasSuffix(got, "/anthropic/v1/messages") {
			t.Errorf("%s request URL = %q, want it to end in /anthropic/v1/messages", name, got)
		}
	}
}

// TestMiniMaxPresetLineup pins the curated model ids and their order. M4 leads
// so a bare "minimax" canonicalizes to the flagship.
func TestMiniMaxPresetLineup(t *testing.T) {
	want := []string{"MiniMax-M4", "MiniMax-M3.1-Flash", "MiniMax-M3"}
	got := PresetsByProvider("minimax")
	if len(got) != len(want) {
		t.Fatalf("minimax presets = %d entries, want %d (%v)", len(got), len(want), want)
	}
	for i, id := range want {
		if got[i].ID != id {
			t.Errorf("minimax preset[%d] = %q, want %q", i, got[i].ID, id)
		}
		if got[i].Label() == "" {
			t.Errorf("minimax preset %q has an empty label", id)
		}
	}
	// CanonicalizeModel maps the bare provider name to its first preset.
	if canon := CanonicalizeModel("minimax"); canon != "MiniMax-M4" {
		t.Errorf("CanonicalizeModel(minimax) = %q, want MiniMax-M4", canon)
	}
	// The retired M2.7 id is gone from the menu but still resolves to the
	// provider by name prefix, so an existing config keeps working.
	if _, ok := LookupPreset("MiniMax-M2.7"); ok {
		t.Error("MiniMax-M2.7 should no longer be a preset id")
	}
}

// TestMiniMaxContextWindows pins the 1M window the vendor publishes for every
// current id, on both the global and the China endpoint.
func TestMiniMaxContextWindows(t *testing.T) {
	for _, provider := range []string{"minimax", "minimax-cn"} {
		for _, model := range []string{"MiniMax-M4", "MiniMax-M3.1-Flash", "MiniMax-M3"} {
			limits, _ := ModelContextLimits(provider, model)
			if limits.ContextWindow != 1_000_000 {
				t.Errorf("%s/%s window = %d, want 1000000", provider, model, limits.ContextWindow)
			}
			if got := limits.InputBudget(); got != 1_000_000 {
				t.Errorf("%s/%s input budget = %d, want 1000000", provider, model, got)
			}
		}
	}
}

// TestMiniMaxThinkingDialect verifies the request body uses MiniMax's reasoning
// shape: thinking.type="adaptive" plus output_config.effort, and never
// budget_tokens (a 400 on this gateway). An off level omits both fields so the
// always-thinking models fall back to their own default.
func TestMiniMaxThinkingDialect(t *testing.T) {
	spec, ok := LookupProviderSpec("minimax")
	if !ok {
		t.Fatal("minimax is not registered")
	}
	if spec.ThinkingDialect != ThinkingDialectEffort {
		t.Fatalf("ThinkingDialect = %q, want %q", spec.ThinkingDialect, ThinkingDialectEffort)
	}

	cases := map[agentcore.ThinkingLevel]string{
		agentcore.ThinkingMinimal: "low",
		agentcore.ThinkingLow:     "low",
		agentcore.ThinkingMedium:  "medium",
		agentcore.ThinkingHigh:    "high",
		agentcore.ThinkingXHigh:   "xhigh",
		agentcore.ThinkingMax:     "max",
	}
	for level, wantEffort := range cases {
		req := CompletionRequest{Model: "MiniMax-M4", Context: LlmContext{}}
		req.Config.ThinkingLevel = level
		body := decodeBody(t, mustEncodeAnthropic(t, req, spec.ThinkingDialect))

		thinking, ok := body["thinking"].(map[string]any)
		if !ok {
			t.Fatalf("%s: thinking block missing", level)
		}
		if thinking["type"] != "adaptive" {
			t.Errorf("%s: thinking.type = %v, want adaptive", level, thinking["type"])
		}
		if _, has := thinking["budget_tokens"]; has {
			t.Errorf("%s: budget_tokens must not be sent to MiniMax", level)
		}
		out, ok := body["output_config"].(map[string]any)
		if !ok {
			t.Fatalf("%s: output_config missing", level)
		}
		if out["effort"] != wantEffort {
			t.Errorf("%s: output_config.effort = %v, want %q", level, out["effort"], wantEffort)
		}
		// Thinking counts toward max_tokens here, so the generic 8192 fallback
		// must be lifted to leave room for a visible answer.
		if got := body["max_tokens"].(float64); got < float64(anthropicEffortThinkingFloor) {
			t.Errorf("%s: max_tokens = %v, want >= %d", level, got, anthropicEffortThinkingFloor)
		}
	}

	// off / unset: no thinking and no output_config at all.
	for _, level := range []agentcore.ThinkingLevel{"", agentcore.ThinkingOff} {
		req := CompletionRequest{Model: "MiniMax-M4", Context: LlmContext{}}
		req.Config.ThinkingLevel = level
		body := decodeBody(t, mustEncodeAnthropic(t, req, spec.ThinkingDialect))
		if _, has := body["thinking"]; has {
			t.Errorf("level %q: thinking block should be omitted", level)
		}
		if _, has := body["output_config"]; has {
			t.Errorf("level %q: output_config should be omitted", level)
		}
		// These models think by default even without a level, so the floor still
		// applies to keep room for a visible answer.
		if got := body["max_tokens"].(float64); got < float64(anthropicEffortThinkingFloor) {
			t.Errorf("level %q: max_tokens = %v, want >= %d", level, got, anthropicEffortThinkingFloor)
		}
	}
}

// mustEncodeAnthropic encodes a request for a dialect, failing the test on error.
func mustEncodeAnthropic(t *testing.T, req CompletionRequest, dialect string) []byte {
	t.Helper()
	b, err := encodeAnthropicRequest(req, nil, dialect)
	if err != nil {
		t.Fatalf("encodeAnthropicRequest: %v", err)
	}
	return b
}

// TestMiniMaxExplicitCapRequestsLowestEffort verifies a capped effort-dialect
// request with thinking off (what compaction sends: explicit max_tokens,
// ThinkingLevel off) asks for the lowest effort instead of leaving the
// always-thinking model at its deepest default, which could spend the whole
// reply allowance on reasoning and return no text. The caller's cap is still
// respected, both below and above the generic effort floor.
func TestMiniMaxExplicitCapRequestsLowestEffort(t *testing.T) {
	spec, _ := LookupProviderSpec("minimax")
	for _, capTokens := range []int{4096, 40000} {
		req := CompletionRequest{Model: "MiniMax-M4", Context: LlmContext{}}
		req.Config.ThinkingLevel = agentcore.ThinkingOff
		req.Config.Extra = map[string]any{"max_tokens": capTokens}
		body := decodeBody(t, mustEncodeAnthropic(t, req, spec.ThinkingDialect))

		if got := body["max_tokens"].(float64); got != float64(capTokens) {
			t.Errorf("cap %d: max_tokens = %v, want the caller cap", capTokens, got)
		}
		out, ok := body["output_config"].(map[string]any)
		if !ok {
			t.Fatalf("cap %d: output_config missing for a capped off-level request", capTokens)
		}
		if out["effort"] != "low" {
			t.Errorf("cap %d: effort = %v, want low (closest to off for always-thinking models)", capTokens, out["effort"])
		}
		if thinking, ok := body["thinking"].(map[string]any); !ok || thinking["type"] != "adaptive" {
			t.Errorf("cap %d: thinking = %v, want adaptive", capTokens, body["thinking"])
		}
	}
}
