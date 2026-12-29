package agenthost

import (
	"context"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/cli/run"
)

// TestC16ResumeAndSessionSwitchReestimateOverhead guards the fixed prompt/tool
// overhead estimate on the actual binding prompt: a resumed session may carry a
// stored prompt very different from the host Spec, and /resume can change it
// again.
func TestC16ResumeAndSessionSwitchReestimateOverhead(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	store := newFakeStore()
	longHeader := storeHeader("long-prompt")
	longHeader.SystemPrompt = strings.Repeat("p", 32000)
	shortHeader := storeHeader("short-prompt")
	shortHeader.SystemPrompt = "short prompt"
	if _, err := store.AppendBranch(longHeader, "", agentcore.MessageList{userMsg("hello")}); err != nil {
		t.Fatalf("seed long session: %v", err)
	}
	if _, err := store.AppendBranch(shortHeader, "", agentcore.MessageList{userMsg("hello")}); err != nil {
		t.Fatalf("seed short session: %v", err)
	}

	host, err := New(Spec{
		Model:         "test-model",
		ProviderName:  "test-provider",
		Provider:      &textReplyProvider{text: "ok"},
		ResumeID:      longHeader.ID,
		SessionStore:  store,
		ContextWindow: 32768,
		SysPrompt:     "incoming host prompt",
	}, nil)
	if err != nil {
		t.Fatalf("New(resume): %v", err)
	}
	t.Cleanup(func() { _ = host.Close(context.Background()) })
	hh := host.(*agentHost)

	overhead := hh.desired.Load().Plan.Budget.OverheadTokens
	want := run.EstimateOverheadTokens(longHeader.SystemPrompt, hh.binding.agentCtx.Tools)
	if overhead != want {
		t.Fatalf("resume overhead = %d, want %d estimated from the stored binding prompt", overhead, want)
	}
	if overhead < len(longHeader.SystemPrompt)/4 {
		t.Fatalf("resume overhead = %d, want the large stored prompt charged (at least %d)", overhead, len(longHeader.SystemPrompt)/4)
	}

	if _, err := host.Resume(context.Background(), shortHeader.ID); err != nil {
		t.Fatalf("Resume(short): %v", err)
	}
	overhead = hh.desired.Load().Plan.Budget.OverheadTokens
	want = run.EstimateOverheadTokens(shortHeader.SystemPrompt, hh.binding.agentCtx.Tools)
	if overhead != want {
		t.Fatalf("after /resume overhead = %d, want %d estimated from the new binding prompt", overhead, want)
	}

	if _, err := host.NewSession(context.Background()); err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	overhead = hh.desired.Load().Plan.Budget.OverheadTokens
	want = run.EstimateOverheadTokens(shortHeader.SystemPrompt, hh.binding.agentCtx.Tools)
	if overhead != want {
		t.Fatalf("after /new overhead = %d, want %d carried from the actual binding prompt", overhead, want)
	}
}
