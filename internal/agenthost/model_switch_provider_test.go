package agenthost

import (
	"testing"

	"github.com/roberChen/pigo/internal/cli"
)

// TestApplyModelSwitchKeepsPinnedProvider is the regression the soak harness
// caught: a host started with a fixed endpoint (--base-url / --protocol) must
// keep its provider across /model.
//
// Without the pin the id goes to the model-name heuristic chain, which lands an
// id it does not recognise on OpenRouter — a different registry row, so a
// different API-key env var and a different context-window figure for the very
// same endpoint. The window assertion is the measurable half of that: the switch
// must re-resolve the compaction plan for the new model on the session's own
// provider.
func TestApplyModelSwitchKeepsPinnedProvider(t *testing.T) {
	live := &cli.LiveConfig{
		Model:        "mock-chat",
		ProviderName: "openai",
		BaseURL:      "http://127.0.0.1:1/v1",
	}
	applyModelSwitch(live, "mock-claude-chat")

	if live.Model != "mock-claude-chat" {
		t.Fatalf("live.Model = %q, want the requested id", live.Model)
	}
	if live.ProviderName != "openai" {
		t.Fatalf("live.ProviderName = %q, want the pinned %q", live.ProviderName, "openai")
	}
	// The openai provider default is 272K; the claude family rule is 200K. A
	// switch that lost the provider would report OpenRouter's 128K default here.
	if live.ContextWindow != 200_000 {
		t.Fatalf("ContextWindow = %d after the switch, want 200000 (the claude rule on the pinned provider)", live.ContextWindow)
	}
}

// TestApplyModelSwitchHeuristicWhenNoEndpointIsPinned keeps the other half of
// the rule: with no --base-url and no --protocol, a switch is resolved by the
// id's own provider as it always was, so the pin cannot turn /model into a
// no-op for anyone who did not fix an endpoint.
func TestApplyModelSwitchHeuristicWhenNoEndpointIsPinned(t *testing.T) {
	live := &cli.LiveConfig{
		Model:        "mock-chat",
		ProviderName: "openai",
	}
	applyModelSwitch(live, "mock-plain-model")

	if live.Model != "mock-plain-model" {
		t.Fatalf("live.Model = %q, want the requested id", live.Model)
	}
	if live.ProviderName == "openai" {
		t.Fatalf("live.ProviderName = %q: an unpinned session kept a provider the heuristic would not have chosen", live.ProviderName)
	}
	if live.Provider == nil {
		t.Fatal("live.Provider is nil after a successful switch")
	}
}
