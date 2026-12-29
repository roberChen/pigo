package agent

import (
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/cli/run"
)

// TestNewChargesFixedOverhead guards C16's SDK assembly: the actual system
// prompt and final tool schemas must be charged to the resolved budget instead
// of resolving with zero overhead.
func TestNewChargesFixedOverhead(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	t.Setenv("OPENROUTER_API_KEY", "test-key")
	sess, err := New(
		WithModel("openrouter/free"),
		WithSystemPrompt(strings.Repeat("x", 32000)),
		WithTools("read"),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer sess.Close()

	want := run.EstimateOverheadTokens(sess.agentCtx.SystemPrompt, sess.agentCtx.Tools)
	if got := sess.runCfg.Budget.OverheadTokens; got != want {
		t.Fatalf("Budget.OverheadTokens = %d, want %d estimated from the actual prompt and tools", got, want)
	}
	if want < 8000 {
		t.Fatalf("estimated overhead = %d, want the large prompt charged", want)
	}
}
