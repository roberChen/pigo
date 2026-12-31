package run

import (
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/cli/config"
	"github.com/roberChen/pigo/internal/provider"
)

func TestSetupEnvUsesConfiguredSkillIndex(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "test-key")
	t.Setenv("PIGO_HOME", t.TempDir())
	skillsDir := t.TempDir()
	t.Setenv("PIGO_SKILLS_DIR", skillsDir)
	writePolicySkill(t, skillsDir, "customctx", "get the context")
	t.Cleanup(func() { config.SetCurrentSkillIndex("") })

	config.SetCurrentSkillIndex("full")
	full, err := SetupEnv("openrouter/free", "", "", "", "", false, false, "", nil, false, ToolPolicy{})
	if err != nil {
		t.Fatalf("SetupEnv (full): %v", err)
	}
	if !strings.Contains(full.SysPrompt, "<name>customctx</name>") {
		t.Errorf("full index should render the XML skill block, got:\n%s", full.SysPrompt)
	}

	config.SetCurrentSkillIndex("compact")
	compact, err := SetupEnv("openrouter/free", "", "", "", "", false, false, "", nil, false, ToolPolicy{})
	if err != nil {
		t.Fatalf("SetupEnv (compact): %v", err)
	}
	if strings.Contains(compact.SysPrompt, "<name>customctx</name>") {
		t.Errorf("compact index should not emit <name> tags, got:\n%s", compact.SysPrompt)
	}
	if !strings.Contains(compact.SysPrompt, "- customctx: get the context") {
		t.Errorf("compact index missing the one-line skill entry, got:\n%s", compact.SysPrompt)
	}
}

func TestPlanCompactionPruneToolResultsConfig(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	t.Cleanup(func() { config.SetCurrentMemory(config.FileConfig{}.ResolveMemorySettings()) })
	provider.RegisterDeclaredModels("deepseek", []provider.DeclaredModel{{
		ID:     "deepseek-flash",
		Limits: provider.ModelLimits{ContextWindow: 1_048_576, MaxInputTokens: 616_000},
	}})
	t.Cleanup(func() { provider.RegisterDeclaredModels("deepseek", nil) })

	// Default: pruning on.
	config.SetCurrentMemory(config.FileConfig{}.ResolveMemorySettings())
	if !PlanCompactionIn(t.TempDir(), "deepseek", "deepseek-flash").Settings.PruneToolResults {
		t.Error("default plan should enable tool-result pruning")
	}

	// Explicit false disables it.
	off := false
	config.SetCurrentMemory(config.FileConfig{
		Compaction: config.CompactionConfig{PruneToolResults: &off},
	}.ResolveMemorySettings())
	if PlanCompactionIn(t.TempDir(), "deepseek", "deepseek-flash").Settings.PruneToolResults {
		t.Error("prune_tool_results=false should disable pruning in the plan")
	}
}
