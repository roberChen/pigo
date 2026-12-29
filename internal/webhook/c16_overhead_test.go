package webhook

import (
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/cli/run"
	"github.com/roberChen/pigo/internal/provider"
)

// TestReviewRunConfigChargesReadOnlyOverhead guards C16 on the webhook's
// production assembly: its read-only tool schemas must be charged.
func TestReviewRunConfigChargesReadOnlyOverhead(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	s := &Server{Model: "openrouter/free", ProviderName: "openrouter"}
	agentCtx := &agentcore.AgentContext{Tools: ReadOnlyTools(t.TempDir())}
	reg := agenttool.NewToolRegistry()
	for _, tool := range agentCtx.Tools {
		_ = reg.Register(tool)
	}
	cfg := reviewRunConfig(s, agentCtx, provider.NewCredentialStore(nil), reg)
	want := run.EstimateOverheadTokens(agentCtx.SystemPrompt, agentCtx.Tools)
	if got := cfg.Budget.OverheadTokens; got != want {
		t.Fatalf("Budget.OverheadTokens = %d, want %d estimated from the actual read-only tools", got, want)
	}
	if want <= 0 {
		t.Fatalf("estimated overhead = %d, want read-only tool schemas charged", want)
	}
}
