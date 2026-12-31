package config

import (
	"os"
	"path/filepath"
	"testing"
)

// TestContextManagementOptionsLoad verifies the new [skills] index and
// [compaction] prune_tool_results keys decode from config.toml, resolve into
// MemorySettings with an explicit false preserved, and are reachable through the
// pigorc option registry.
func TestContextManagementOptionsLoad(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(path, []byte("[skills]\nindex = \"full\"\n\n[compaction]\nprune_tool_results = false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadFileConfig(path)
	if err != nil {
		t.Fatalf("LoadFileConfig: %v", err)
	}
	if cfg.Skills.Index != "full" {
		t.Errorf("Skills.Index = %q, want full", cfg.Skills.Index)
	}
	if cfg.Compaction.PruneToolResults == nil || *cfg.Compaction.PruneToolResults != false {
		t.Fatalf("Compaction.PruneToolResults = %v, want explicit false", cfg.Compaction.PruneToolResults)
	}
	ms := cfg.ResolveMemorySettings()
	if ms.CompactionPruneToolResults == nil || *ms.CompactionPruneToolResults != false {
		t.Errorf("resolved prune setting = %v, want false", ms.CompactionPruneToolResults)
	}

	// An absent key stays nil so the default (true) applies downstream.
	if got := (FileConfig{}).ResolveMemorySettings().CompactionPruneToolResults; got != nil {
		t.Errorf("absent key resolved to %v, want nil", got)
	}

	// The pigorc option surface reaches the same fields.
	spec, ok := lookupOption("skills.index")
	if !ok {
		t.Fatal("skills.index missing from option registry")
	}
	opt := FileConfig{}
	if err := spec.set(&opt, "names"); err != nil {
		t.Fatalf("skills.index set: %v", err)
	}
	if opt.Skills.Index != "names" {
		t.Errorf("skills.index via option = %q, want names", opt.Skills.Index)
	}
	spec, ok = lookupOption("compaction.prune-tool-results")
	if !ok {
		t.Fatal("compaction.prune-tool-results missing from option registry")
	}
	if err := spec.set(&opt, "false"); err != nil {
		t.Fatalf("compaction.prune-tool-results set: %v", err)
	}
	if opt.Compaction.PruneToolResults == nil || *opt.Compaction.PruneToolResults != false {
		t.Errorf("prune option = %v, want false", opt.Compaction.PruneToolResults)
	}
}
