package config

// Tests for pigorc, the Bash-script config layer: discovery and trust gating, the
// option overlay onto config.toml, hook extraction (command hooks and shell
// function hooks), exported-variable capture, and the best-effort failure modes.

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/mcp"
	"github.com/roberChen/pigo/internal/sessionshell"
)

// writeFile writes path with mode 0600, creating parent dirs.
func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// TestPigorcPathsToggleProjectFile verifies the project script is trust-gated
// (a checked-out repo must not run code on launch) while the global one always
// applies.
func TestPigorcPathsToggleProjectFile(t *testing.T) {
	home := t.TempDir()
	cwd := t.TempDir()
	t.Setenv("PIGO_HOME", home)
	writeFile(t, filepath.Join(home, "pigorc"), "option model home\n")
	writeFile(t, filepath.Join(cwd, ".pigorc"), "option model project\n")

	untrusted := PigorcPaths(cwd, false)
	if len(untrusted) != 1 || untrusted[0] != filepath.Join(home, "pigorc") {
		t.Fatalf("untrusted paths = %v, want only the global pigorc", untrusted)
	}
	trusted := PigorcPaths(cwd, true)
	if len(trusted) != 2 || trusted[1] != filepath.Join(cwd, ".pigorc") {
		t.Fatalf("trusted paths = %v, want global then project", trusted)
	}
}

// TestLoadPigorcWithoutSystemShell verifies the layer no longer depends on a
// system bash/sh: with an empty PATH the built-in interpreter still evaluates
// the script and applies its options.
func TestLoadPigorcWithoutSystemShell(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PIGO_HOME", home)
	writeFile(t, filepath.Join(home, "pigorc"), "option model m\n")
	t.Setenv("PATH", "")

	p := LoadPigorc(t.TempDir(), false, "test")
	if len(p.Warnings) != 0 {
		t.Fatalf("warnings = %v, want none without a system shell", p.Warnings)
	}
	if got := p.Options["model"]; got != "m" {
		t.Errorf("model = %q, want m (script ran on the built-in interpreter)", got)
	}
}

// TestEvaluatePigorc reads a script that exercises the whole DSL: options (flat,
// nested, list), a command hook, a shell-function hook, and exported/unset
// variables.
func TestEvaluatePigorc(t *testing.T) {
	dir := t.TempDir()
	rc := filepath.Join(dir, ".pigorc")
	writeFile(t, rc, `
option model "zai/glm-4.6"
option thinking_level high
option no_tools yes
option system-prompt "be brief"
option allowed-tools read
option allowed-tools grep
option allowed-tools read
option prompts "~/.pigo/prompts"
option memory.enabled false
option memory.search_score_floor 0.25
option checkpoint.thresholds "40%"
option checkpoint.thresholds "85%"
option checkpoint.push-caps.memory 900
option compaction.max_context "200K"
option dream.interval_days 3
option bogus.key nope
hook add PreToolUse --matcher '^bash$' --command 'echo blocked; exit 2' --timeout 5
PreToolUse() { printf '{"decision":"block","reason":"from function"}\n'; }
post_tool_use() { :; }
export PIGO_TEST_PIGORC=hello
export PIGO_TEST_EMPTY=
unset PIGO_TEST_UNSET
`)
	t.Setenv("PIGO_TEST_UNSET", "1")
	t.Setenv("PIGO_TEST_KEPT", "keep")

	// Evaluated on a session shell that outlives the evaluation: a function hook
	// is a callback in that shell, so the function must still be there when the
	// hook fires.
	sess, err := NewSession(dir, nil)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Shell.Close()
	p, err := EvaluatePigorcIn(sess, dir, []string{rc}, "9.9.9")
	if err != nil {
		t.Fatalf("EvaluatePigorc: %v", err)
	}
	if p.Sources[0] != rc {
		t.Errorf("sources = %v, want %s", p.Sources, rc)
	}

	wantOptions := map[string]string{
		"model":                       "zai/glm-4.6",
		"thinking-level":              "high",
		"no-tools":                    "yes",
		"system-prompt":               "be brief",
		"memory.enabled":              "false",
		"memory.search-score-floor":   "0.25",
		"checkpoint.push-caps.memory": "900",
		"compaction.max-context":      "200K",
		"dream.interval-days":         "3",
		"bogus.key":                   "nope",
	}
	for k, want := range wantOptions {
		if got := p.Options[k]; got != want {
			t.Errorf("option %q = %q, want %q", k, got, want)
		}
	}
	if got := p.Lists["allowed-tools"]; len(got) != 3 || got[0] != "read" || got[1] != "grep" {
		t.Errorf("allowed-tools = %v, want read,greep,read in order", got)
	}
	if got := p.Lists["checkpoint.thresholds"]; len(got) != 2 || got[1] != "85%" {
		t.Errorf("thresholds = %v, want 40%%,85%%", got)
	}
	if got := p.Lists["prompts"]; len(got) != 1 || got[0] != "~/.pigo/prompts" {
		t.Errorf("prompts = %v", got)
	}

	// Hooks: the command hook (with matcher + timeout) then the function hook.
	matchers := p.Hooks["PreToolUse"]
	if len(matchers) != 2 {
		t.Fatalf("PreToolUse matchers = %d, want 2 (command + function hook): %+v", len(matchers), matchers)
	}
	if matchers[0].Matcher != "^bash$" || matchers[0].Hooks[0].Command != "echo blocked; exit 2" {
		t.Errorf("command hook = %+v", matchers[0])
	}
	if got := matchers[0].Hooks[0].TimeoutSeconds(); got != 5 {
		t.Errorf("timeout = %d, want 5", got)
	}
	// A function hook is a real callback: the command is a call of the function,
	// not a snapshot of its body. Nothing is written to disk for it.
	fnCmd := matchers[1].Hooks[0].Command
	if fnCmd != "PreToolUse" {
		t.Fatalf("function hook command = %q, want a call of the function by name", fnCmd)
	}
	// The function is marked as such, so a dispatcher can tell the two kinds apart
	// and report a hook that runs without the shell defining it.
	if got := matchers[1].Hooks[0].Function; got != "PreToolUse" {
		t.Errorf("function hook Function = %q, want the callback name", got)
	}
	if got := matchers[0].Hooks[0].Function; got != "" {
		t.Errorf("a command hook must not claim a function: %q", got)
	}
	// It runs in the session shell the script defined the function in, so the
	// function still exists at dispatch time and the hook pipeline around it
	// (stdin JSON, exit code) is unchanged.
	var out bytes.Buffer
	run := sessionshell.RunOptions{Stdin: strings.NewReader(`{"x":1}`), Stdout: &out, Stderr: &out}
	if code := sess.Shell.Run(context.Background(), fnCmd, run); code != 0 {
		t.Fatalf("callback = exit %d, want the function's own status\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), `"decision":"block"`) {
		t.Errorf("callback output = %q, want the function's JSON", out.String())
	}

	// The snake_case function name resolves to the canonical event.
	if _, ok := p.Hooks["PostToolUse"]; !ok {
		t.Errorf("post_tool_use() was not registered as a PostToolUse hook: %v", p.Hooks)
	}

	// Environment: only the changes are captured, and unrelated vars are kept.
	if got := p.Env["PIGO_TEST_PIGORC"]; got != "hello" {
		t.Errorf("exported var = %q, want hello", got)
	}
	if got, ok := p.Env["PIGO_TEST_EMPTY"]; !ok || got != "" {
		t.Errorf("empty export missing: %q ok=%v", got, ok)
	}
	if _, ok := p.Env["PIGO_TEST_KEPT"]; ok {
		t.Error("unchanged variables must not be reported as changes")
	}
	if len(p.Unset) != 1 || p.Unset[0] != "PIGO_TEST_UNSET" {
		t.Errorf("unset = %v, want [PIGO_TEST_UNSET]", p.Unset)
	}
	// Option keys are validated when the overlay is applied, not while parsing.
	var cfg FileConfig
	if warnings := strings.Join(p.ApplyToFileConfig(&cfg), "\n"); !strings.Contains(warnings, `unknown option "bogus.key"`) {
		t.Errorf("warnings = %q, want an unknown-option warning", warnings)
	}
}

// TestPigorcOptionsOverlayFileConfig verifies the option overlay fills every
// supported config.toml field, including the nested tables.
func TestPigorcOptionsOverlayFileConfig(t *testing.T) {
	p := &Pigorc{
		Options: map[string]string{
			"model":                       "m1",
			"provider":                    "zai",
			"base-url":                    "https://example.test/v1",
			"api-key":                     "sk-test",
			"credential":                  "work",
			"protocol":                    "anthropic",
			"thinking-level":              "high",
			"output-format":               "stream-json",
			"system-prompt":               "terse",
			"no-tools":                    "off",
			"no-skills":                   "1",
			"approve":                     "true",
			"memory.enabled":              "false",
			"memory.reconcile-on-search":  "no",
			"memory.cc-index":             "on",
			"memory.search-score-floor":   "0.4",
			"checkpoint.reserved":         "8192",
			"checkpoint.push-caps.memory": "700",
			"compaction.max-context":      "300K",
			"dream.enabled":               "false",
			"dream.interval-days":         "14",
			"dream.recent-sessions":       "5",
		},
		Lists: map[string][]string{
			"allowed-tools":           {"read"},
			"disallowed-tools":        {"bash"},
			"prompts":                 {"~/prompts"},
			"checkpoint.thresholds":   {"50%", "90%"},
			"skills.override-builtin": {"pigorc", "weather"},
		},
	}
	var cfg FileConfig
	warnings := p.ApplyToFileConfig(&cfg)
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
	if cfg.Model != "m1" || cfg.Provider != "zai" || cfg.BaseURL != "https://example.test/v1" ||
		cfg.APIKey != "sk-test" || cfg.Credential != "work" || cfg.Protocol != "anthropic" ||
		cfg.ThinkingLevel != "high" || cfg.OutputFormat != "stream-json" || cfg.SystemPrompt != "terse" {
		t.Errorf("flat options not applied: %+v", cfg)
	}
	if cfg.NoTools || !cfg.NoSkills || !cfg.Approve {
		t.Errorf("booleans not applied: no_tools=%v no_skills=%v approve=%v", cfg.NoTools, cfg.NoSkills, cfg.Approve)
	}
	if cfg.Memory.Enabled == nil || *cfg.Memory.Enabled {
		t.Errorf("memory.enabled should be false")
	}
	if cfg.Memory.ReconcileOnSearch == nil || *cfg.Memory.ReconcileOnSearch {
		t.Errorf("memory.reconcile-on-search should be false")
	}
	if !cfg.Memory.CCIndex {
		t.Error("memory.cc-index should be true")
	}
	if cfg.Memory.SearchScoreFloor == nil || *cfg.Memory.SearchScoreFloor != 0.4 {
		t.Errorf("search score floor = %v", cfg.Memory.SearchScoreFloor)
	}
	if !cfg.Checkpoint.Reserved.IsInt || cfg.Checkpoint.Reserved.Int != 8192 {
		t.Errorf("checkpoint.reserved = %+v", cfg.Checkpoint.Reserved)
	}
	if got := cfg.Checkpoint.PushCaps["memory"]; got != 700 {
		t.Errorf("push-caps memory = %d", got)
	}
	if len(cfg.Checkpoint.Thresholds) != 2 {
		t.Errorf("thresholds = %v", cfg.Checkpoint.Thresholds)
	}
	if cfg.Compaction.MaxContext != "300K" {
		t.Errorf("max_context = %q", cfg.Compaction.MaxContext)
	}
	if cfg.Dream.Enabled == nil || *cfg.Dream.Enabled {
		t.Errorf("dream.enabled should be false")
	}
	if cfg.Dream.IntervalDays != 14 || cfg.Dream.RecentSessions != 5 {
		t.Errorf("dream = %+v", cfg.Dream)
	}
	if len(cfg.AllowedTools) != 1 || cfg.AllowedTools[0] != "read" || cfg.DisallowedTools[0] != "bash" {
		t.Errorf("tool boundary not applied: %v / %v", cfg.AllowedTools, cfg.DisallowedTools)
	}
	if len(cfg.Prompts) != 1 || cfg.Prompts[0] != "~/prompts" {
		t.Errorf("prompts = %v", cfg.Prompts)
	}
	if len(cfg.Skills.OverrideBuiltin) != 2 || cfg.Skills.OverrideBuiltin[1] != "weather" {
		t.Errorf("skills.override_builtin = %v", cfg.Skills.OverrideBuiltin)
	}
}

// TestPigorcInvalidOptionWarns verifies a bad value or unknown key warns and
// leaves the rest of the overlay intact (a typo must not brick startup).
func TestPigorcInvalidOptionWarns(t *testing.T) {
	p := &Pigorc{
		Options: map[string]string{
			"no-tools":                  "maybe",
			"memory.search-score-floor": "high",
			"dream.interval-days":       "weekly",
			"totally.unknown":           "x",
			"checkpoint.push-caps":      "9",
			"model":                     "m",
		},
		Lists: map[string][]string{"bogus-list": {"x"}},
	}
	var cfg FileConfig
	warnings := strings.Join(p.ApplyToFileConfig(&cfg), "\n")
	if cfg.Model != "m" {
		t.Errorf("valid options must still apply, model = %q", cfg.Model)
	}
	for _, want := range []string{
		`option no-tools: "maybe" is not a boolean`,
		`option memory.search-score-floor: "high" is not a number`,
		`option dream.interval-days: "weekly" is not an integer`,
		`unknown option "totally.unknown"`,
		`checkpoint.push-caps needs a section name`,
		`unknown list option "bogus-list"`,
	} {
		if !strings.Contains(warnings, want) {
			t.Errorf("warnings missing %q:\n%s", want, warnings)
		}
	}
}

// TestPigorcOptionResetClearsLists verifies `option reset` wipes a list gathered
// earlier (including one pulled in via a sourced helper file).
func TestPigorcOptionResetClearsLists(t *testing.T) {
	dir := t.TempDir()
	rc := filepath.Join(dir, ".pigorc")
	writeFile(t, rc, `
option allowed-tools read
option allowed-tools grep
option reset allowed-tools
option allowed-tools find
`)
	p, err := EvaluatePigorc(dir, []string{rc}, "test")
	if err != nil {
		t.Fatalf("EvaluatePigorc: %v", err)
	}
	if got := p.Lists["allowed-tools"]; len(got) != 1 || got[0] != "find" {
		t.Fatalf("allowed-tools = %v, want [find]", got)
	}
}

// TestPigorcScriptFailureKeepsEarlierOptions verifies a script that fails midway
// keeps what it already emitted and reports a warning instead of aborting.
func TestPigorcScriptFailureKeepsEarlierOptions(t *testing.T) {
	dir := t.TempDir()
	rc := filepath.Join(dir, ".pigorc")
	writeFile(t, rc, "option model before\nfalse\noption model after\n")

	p, err := EvaluatePigorc(dir, []string{rc}, "test")
	if err != nil {
		t.Fatalf("EvaluatePigorc: %v", err)
	}
	if got := p.Options["model"]; got != "before" {
		t.Errorf("model = %q, want the option emitted before the failure", got)
	}
	if len(p.Warnings) == 0 {
		t.Error("a failing script should be reported as a warning")
	}
}

// TestPigorcAbortKeepsInheritedEnvironment: a script that aborts mid-way must not
// be read as having unset the whole environment. The harness dumps the exported
// environment a second time at the end of the script; when the script dies first,
// that dump is absent — which is "no evidence", not "everything was unset". Reading
// it as the latter put HOME, PIGO_HOME and every provider key into Unset, so one
// failing line (a curl that cannot reach a model catalogue, a locked `pass`) wiped
// the credentials the rest of the launch needed, and the symptom appeared as an
// unrelated "missing API key" / "cannot resolve the default store directory".
func TestPigorcAbortKeepsInheritedEnvironment(t *testing.T) {
	dir := t.TempDir()
	rc := filepath.Join(dir, ".pigorc")
	writeFile(t, rc, "export PIGO_TEST_BEFORE=1\noption model before\nfalse\noption model after\n")
	t.Setenv("PIGO_TEST_INHERITED", "keep-me")
	t.Setenv("PIGO_HOME", t.TempDir())

	p, err := EvaluatePigorc(dir, []string{rc}, "test")
	if err != nil {
		t.Fatalf("EvaluatePigorc: %v", err)
	}
	if len(p.Unset) != 0 {
		t.Errorf("unset = %v, want none: an aborted script cannot have unset the inherited environment", p.Unset)
	}
	if got := p.Env["PIGO_TEST_BEFORE"]; got != "1" {
		t.Errorf("an export made before the failure was lost: %v", p.Env)
	}
	if got := p.Options["model"]; got != "before" {
		t.Errorf("model = %q, want the option emitted before the failure", got)
	}
	if len(p.Warnings) == 0 {
		t.Error("the abort should still be reported")
	}
}

// TestPigorcUnsetStillRecorded guards the other half: a script that really removes
// a variable, and finishes, is still reported — the abort fix must not disable the
// feature.
func TestPigorcUnsetStillRecorded(t *testing.T) {
	dir := t.TempDir()
	rc := filepath.Join(dir, ".pigorc")
	writeFile(t, rc, "unset PIGO_TEST_GONE\noption model kept\n")
	t.Setenv("PIGO_TEST_GONE", "1")

	p, err := EvaluatePigorc(dir, []string{rc}, "test")
	if err != nil {
		t.Fatalf("EvaluatePigorc: %v", err)
	}
	if len(p.Unset) != 1 || p.Unset[0] != "PIGO_TEST_GONE" {
		t.Errorf("unset = %v, want [PIGO_TEST_GONE]", p.Unset)
	}
}

// TestPigorcTimeout verifies a hanging script is cut off with a warning instead of
// blocking startup.
func TestPigorcTimeout(t *testing.T) {
	dir := t.TempDir()
	rc := filepath.Join(dir, ".pigorc")
	writeFile(t, rc, "sleep 5\n")

	old := pigorcTimeout
	pigorcTimeout = 150 * time.Millisecond
	t.Cleanup(func() { pigorcTimeout = old })

	start := time.Now()
	p, err := EvaluatePigorc(dir, []string{rc}, "test")
	if err != nil {
		t.Fatalf("EvaluatePigorc: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("evaluation took %v, want it cut off near the timeout", elapsed)
	}
	if len(p.Warnings) == 0 || !strings.Contains(p.Warnings[0], "timed out") {
		t.Errorf("warnings = %v, want a timeout warning", p.Warnings)
	}
}

// TestPigorcPreludeRegistersEveryEvent verifies the generated prelude knows every
// hook event, so a function hook for any of them is recognized.
func TestPigorcPreludeRegistersEveryEvent(t *testing.T) {
	for _, ev := range []string{"PreToolUse", "PostToolUse", "UserPromptSubmit", "Stop", "SubagentStop", "SessionStart", "SessionEnd", "PreCompact", "Notification"} {
		if !strings.Contains(pigorcPrelude, ev) {
			t.Errorf("prelude is missing event %q", ev)
		}
	}
}

// TestLoadPigorcProjectOverridesGlobal verifies both files are sourced in order,
// so the project script wins on conflicts.
func TestLoadPigorcProjectOverridesGlobal(t *testing.T) {
	home := t.TempDir()
	cwd := t.TempDir()
	t.Setenv("PIGO_HOME", home)
	writeFile(t, filepath.Join(home, "pigorc"), "option model global-model\noption provider global-provider\n")
	writeFile(t, filepath.Join(cwd, ".pigorc"), "option model project-model\n")

	p := LoadPigorc(cwd, true, "test")
	if got := p.Options["model"]; got != "project-model" {
		t.Errorf("model = %q, want the project override", got)
	}
	if got := p.Options["provider"]; got != "global-provider" {
		t.Errorf("provider = %q, want the global value to survive", got)
	}
	if len(p.Sources) != 2 {
		t.Errorf("sources = %v, want both files", p.Sources)
	}

	untrusted := LoadPigorc(cwd, false, "test")
	if got := untrusted.Options["model"]; got != "global-model" {
		t.Errorf("untrusted model = %q, want the global value only", got)
	}
}

// TestPigorcProviderDefinitions verifies the `provider add` / `provider remove`
// DSL: flags become a ProviderConfig, repeated --model accumulates, and applying
// the script to a FileConfig replaces same-name definitions and drops removed ones.
func TestPigorcProviderDefinitions(t *testing.T) {
	dir := t.TempDir()
	rc := filepath.Join(dir, ".pigorc")
	writeFile(t, rc, `
provider add mycorp --type openai --base-url "https://llm.mycorp.test/v1" \
  --env-var MYCORP_KEY --auth bearer --model mycorp-large --model mycorp-small
provider add othercorp --type anthropic --model claude-custom
provider remove legacy
`)
	p, err := EvaluatePigorc(dir, []string{rc}, "test")
	if err != nil {
		t.Fatalf("EvaluatePigorc: %v", err)
	}
	if len(p.Providers) != 2 {
		t.Fatalf("providers = %+v, want 2", p.Providers)
	}
	my := p.Providers[0]
	if my.Name != "mycorp" || my.Protocol != "openai" || my.BaseURL != "https://llm.mycorp.test/v1" ||
		my.EnvVar != "MYCORP_KEY" || my.Auth != "bearer" {
		t.Errorf("mycorp = %+v", my)
	}
	if len(my.Models) != 2 || my.Models[0] != "mycorp-large" || my.Models[1] != "mycorp-small" {
		t.Errorf("mycorp models = %v", my.Models)
	}
	if got := p.Providers[1]; got.Name != "othercorp" || got.Protocol != "anthropic" || len(got.Models) != 1 {
		t.Errorf("othercorp = %+v", got)
	}
	if len(p.RemovedProviders) != 1 || p.RemovedProviders[0] != "legacy" {
		t.Errorf("removed = %v, want [legacy]", p.RemovedProviders)
	}

	// Applying to a file config: the script's definition wins by name, and the
	// removed one is dropped.
	cfg := FileConfig{Providers: []ProviderConfig{
		{Name: "legacy", BaseURL: "https://old.test"},
		{Name: "mycorp", BaseURL: "https://file.test", Protocol: "openai"},
		{Name: "keepme", BaseURL: "https://keep.test"},
	}}
	if warnings := p.ApplyToFileConfig(&cfg); len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
	if len(cfg.Providers) != 3 {
		t.Fatalf("providers after overlay = %+v, want legacy dropped and 3 kept", cfg.Providers)
	}
	byName := map[string]ProviderConfig{}
	for _, def := range cfg.Providers {
		byName[def.Name] = def
	}
	if _, ok := byName["legacy"]; ok {
		t.Error("provider remove did not drop the lower-layer definition")
	}
	if got := byName["mycorp"]; got.BaseURL != "https://llm.mycorp.test/v1" || len(got.Models) != 2 {
		t.Errorf("script definition did not win: %+v", got)
	}
	if _, ok := byName["keepme"]; !ok {
		t.Error("unrelated file definitions must survive")
	}
}

// TestPigorcAgentDefinitions verifies the `agent add` / `agent hook` /
// `agent remove` DSL: flags become an AgentConfig, hooks attach to their agent (and
// survive a re-declaration), an agent's hooks are independent by default, and
// `agent remove` cancels a definition gathered from an earlier file.
func TestPigorcAgentDefinitions(t *testing.T) {
	dir := t.TempDir()
	promptFile := filepath.Join(dir, "researcher.md")
	writeFile(t, promptFile, "Research the repository.\nCite file:line.\n")

	// Global file: defines two agents and hooks one of them.
	global := filepath.Join(dir, "pigorc")
	writeFile(t, global, `
agent add researcher --description "Read-only researcher" --prompt-file "`+promptFile+`" \
  --tools read,grep,find --model claude-haiku-4 --thinking off --timeout 120
agent hook researcher PreToolUse --matcher '^bash$' --command './hooks/no-bash.sh'
agent add writer --description "Edits files" --inherit-hooks
`)
	// Project file: refines the researcher (keeping its hooks) and removes writer.
	project := filepath.Join(dir, ".pigorc")
	writeFile(t, project, `
agent add researcher --description "Refined researcher" --tools read
agent remove writer
`)

	p, err := EvaluatePigorc(dir, []string{global, project}, "test")
	if err != nil {
		t.Fatalf("EvaluatePigorc: %v", err)
	}
	if len(p.Agents) != 1 {
		t.Fatalf("agents = %+v, want only researcher after the remove", p.Agents)
	}
	researcher := p.Agents[0]
	if researcher.Name != "researcher" || researcher.Description != "Refined researcher" {
		t.Errorf("researcher = %+v, want the project file's refinement", researcher)
	}
	if got := researcher.Tools; len(got) != 1 || got[0] != "read" {
		t.Errorf("researcher tools = %v, want the refined allow list", got)
	}
	if len(researcher.Hooks) != 1 || researcher.Hooks[0].Event != "PreToolUse" || researcher.Hooks[0].Matcher != "^bash$" {
		t.Errorf("researcher hooks = %+v, want the global hook kept across the re-declaration", researcher.Hooks)
	}
	if researcher.InheritHooks {
		t.Error("hooks must be independent by default")
	}

	// A single-file definition carries every flag through.
	p, err = EvaluatePigorc(dir, []string{global, project, writeNamed(t, dir, `
agent add solitary --system-prompt "Do one thing." --isolation process --timeout 42 --inherit-hooks --context-window 512K
`)}, "test")
	if err != nil {
		t.Fatalf("EvaluatePigorc: %v", err)
	}
	var solitary *AgentConfig
	for i := range p.Agents {
		if p.Agents[i].Name == "solitary" {
			solitary = &p.Agents[i]
		}
	}
	if solitary == nil {
		t.Fatalf("solitary agent missing: %+v", p.Agents)
	}
	if solitary.SystemPrompt != "Do one thing." || solitary.Isolation != "process" ||
		solitary.TimeoutSeconds != 42 || !solitary.InheritHooks {
		t.Errorf("solitary = %+v", *solitary)
	}
	// A K/M suffix is accepted, the same syntax `model add --context-window` takes.
	if solitary.ContextWindow != 512_000 {
		t.Errorf("solitary context window = %d, want 512000", solitary.ContextWindow)
	}
}

// writeNamed writes content to a fresh file under dir and returns its path.
func writeNamed(t *testing.T, dir, content string) string {
	t.Helper()
	path := filepath.Join(dir, "extra-"+time.Now().Format("150405.000000000")+".pigorc")
	writeFile(t, path, content)
	return path
}

// TestPigorcMCPDefinitions verifies the `mcp add` / `mcp remove` DSL: flags become an
// mcp.ServerConfig (stdio or http), repeated --arg/--env/--header accumulate, a
// re-declaration keeps them, and applying the script replaces same-name definitions
// and drops removed ones.
func TestPigorcMCPDefinitions(t *testing.T) {
	dir := t.TempDir()
	// The script expands $GH_PAT; with `set -u` an unset variable aborts the load.
	t.Setenv("GH_PAT", "test-pat")

	global := filepath.Join(dir, "pigorc")
	writeFile(t, global, `
mcp add local --command npx --arg -y --arg server-filesystem --arg /tmp \
  --env FOO bar --timeout 30
mcp add github --url "https://api.githubcopilot.com/mcp/" --header Authorization "Bearer $GH_PAT"
mcp add legacy --command old-server
mcp add old --url "https://legacy.test/sse" --transport sse --oauth
`)
	project := filepath.Join(dir, ".pigorc")
	writeFile(t, project, `
mcp add local --disabled
mcp remove legacy
`)
	p, err := EvaluatePigorc(dir, []string{global, project}, "test")
	if err != nil {
		t.Fatalf("EvaluatePigorc: %v", err)
	}
	if len(p.MCP) != 3 {
		t.Fatalf("mcp servers = %+v, want local + github + old", p.MCP)
	}
	local := p.MCP[0]
	// The project file only refined it (disable): command/timeout/args/env survive.
	if local.Name != "local" || local.Command != "npx" || local.TimeoutSeconds != 30 || !local.Disabled {
		t.Errorf("local = %+v", local)
	}
	if got := local.Args; len(got) != 3 || got[0] != "-y" || got[2] != "/tmp" {
		t.Errorf("local args = %v", got)
	}
	if local.Env["FOO"] != "bar" || local.Headers != nil {
		t.Errorf("local env/headers = %v / %v", local.Env, local.Headers)
	}
	github := p.MCP[1]
	if github.Name != "github" || github.URL != "https://api.githubcopilot.com/mcp/" {
		t.Errorf("github = %+v", github)
	}
	if got := github.Headers["Authorization"]; got != "Bearer test-pat" {
		t.Errorf("github headers = %v, want the expanded Authorization value", got)
	}
	if old := p.MCP[2]; old.Name != "old" || old.Transport != "sse" || !old.OAuth {
		t.Errorf("old = %+v, want the sse transport with oauth", old)
	}
	if len(p.RemovedMCP) != 1 || p.RemovedMCP[0] != "legacy" {
		t.Errorf("removed = %v, want [legacy]", p.RemovedMCP)
	}

	// Applying to a file config: script definitions win by name, removed ones drop.
	cfg := FileConfig{MCP: []mcp.ServerConfig{
		{Name: "legacy", Command: "old-server"},
		{Name: "local", Command: "from-file"},
		{Name: "keepme", URL: "https://keep.test/mcp"},
	}}
	if warnings := p.ApplyToFileConfig(&cfg); len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
	byName := map[string]mcp.ServerConfig{}
	for _, def := range cfg.MCP {
		byName[def.Name] = def
	}
	if _, ok := byName["legacy"]; ok {
		t.Error("mcp remove did not drop the lower-layer definition")
	}
	if got := byName["local"]; got.Command != "npx" || !got.Disabled {
		t.Errorf("script definition did not win: %+v", got)
	}
	if _, ok := byName["keepme"]; !ok {
		t.Error("unrelated file definitions must survive")
	}
}

// TestPigorcModelDeclarations verifies the `model add` / `model remove` DSL: a
// model is declared separately from the provider that serves it, the vision flag
// is tri-state (declared true, declared false, or absent to inherit), and the
// overlay merges by id without disturbing the provider table.
func TestPigorcModelDeclarations(t *testing.T) {
	dir := t.TempDir()
	rc := filepath.Join(dir, ".pigorc")
	writeFile(t, rc, `
provider add mycorp --type openai --base-url "https://llm.mycorp.test/v1" --model mycorp-large
model add mycorp-vl --provider mycorp --supports-images --display-name "MyCorp Vision"
model add mycorp-text --provider mycorp --no-supports-images
model add mycorp-large --provider mycorp
model remove legacy-model
`)
	p, err := EvaluatePigorc(dir, []string{rc}, "test")
	if err != nil {
		t.Fatalf("EvaluatePigorc: %v", err)
	}
	if len(p.Models) != 3 {
		t.Fatalf("models = %+v, want 3", p.Models)
	}
	byID := map[string]ModelConfig{}
	for _, m := range p.Models {
		byID[m.ID] = m
	}

	vl := byID["mycorp-vl"]
	if vl.Provider != "mycorp" || vl.DisplayName != "MyCorp Vision" {
		t.Errorf("mycorp-vl = %+v", vl)
	}
	if vision, ok := vl.Vision(); !ok || !vision {
		t.Errorf("mycorp-vl vision = %v,%v; want declared true", vision, ok)
	}

	text := byID["mycorp-text"]
	if vision, ok := text.Vision(); !ok || vision {
		t.Errorf("mycorp-text vision = %v,%v; want declared false", vision, ok)
	}

	// No flag: the capability is undeclared, so the provider's value applies.
	if vision, ok := byID["mycorp-large"].Vision(); ok {
		t.Errorf("mycorp-large vision = %v,%v; want undeclared", vision, ok)
	}

	if len(p.RemovedModels) != 1 || p.RemovedModels[0] != "legacy-model" {
		t.Errorf("removed models = %v, want [legacy-model]", p.RemovedModels)
	}

	// The provider table is unaffected by model declarations.
	if len(p.Providers) != 1 || len(p.Providers[0].Models) != 1 {
		t.Errorf("provider table = %+v, want the unchanged mycorp definition", p.Providers)
	}
}

// TestPigorcModelTokenLimits covers the token flags on `model add`: the combined
// window, the smaller input ceiling, and this model's compaction trigger. They
// exist so a gateway whose advertised budget exceeds what it will actually accept
// can be corrected without waiting for a preset update, so a typo must be reported
// against the declaring line rather than dropped.
func TestPigorcModelTokenLimits(t *testing.T) {
	dir := t.TempDir()
	rc := filepath.Join(dir, ".pigorc")
	writeFile(t, rc, `
provider add mycorp --type openai --base-url "https://llm.mycorp.test/v1"
model add mycorp-long --provider mycorp --context-window 1M --max-input 512K --compact-at 70%
model add mycorp-plain --provider mycorp
model add mycorp-bad --provider mycorp --max-input "not-a-size"
`)
	p, err := EvaluatePigorc(dir, []string{rc}, "test")
	if err != nil {
		t.Fatalf("EvaluatePigorc: %v", err)
	}
	byID := map[string]ModelConfig{}
	for _, m := range p.Models {
		byID[m.ID] = m
	}

	long, ok := byID["mycorp-long"]
	if !ok {
		t.Fatalf("mycorp-long missing; models = %+v", p.Models)
	}
	window, maxInput, err := long.ResolveLimits()
	if err != nil {
		t.Fatalf("ResolveLimits: %v", err)
	}
	if window != 1_000_000 {
		t.Errorf("context window = %d, want 1000000", window)
	}
	if maxInput != 512_000 {
		t.Errorf("max input = %d, want 512000", maxInput)
	}
	compactAt, err := long.ResolveCompactAt()
	if err != nil {
		t.Fatalf("ResolveCompactAt: %v", err)
	}
	if !compactAt.IsSet() || compactAt.Fraction() != 0.7 {
		t.Errorf("compact_at = set:%v fraction:%v, want set:true fraction:0.7",
			compactAt.IsSet(), compactAt.Fraction())
	}

	// Declaring no token limits leaves them unset, so the built-in table decides.
	plain := byID["mycorp-plain"]
	if plain.ContextWindow != "" || plain.MaxInput != "" || plain.CompactAt != "" {
		t.Errorf("mycorp-plain limits = %+v, want all unset", plain)
	}

	// A malformed size is rejected at parse time with a warning naming the model.
	if _, ok := byID["mycorp-bad"]; ok {
		t.Error("a model with an unparseable token limit must not be registered")
	}
	found := false
	for _, w := range p.Warnings {
		if strings.Contains(w, "mycorp-bad") {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("warnings = %v, want one naming mycorp-bad", p.Warnings)
	}
}

// TestPigorcModelOverlay verifies the script's model declarations merge into a
// config.toml [[models]] set by id: the script wins, a partial re-declaration
// keeps the fields it did not set, and `model remove` drops a lower-layer entry.
func TestPigorcModelOverlay(t *testing.T) {
	dir := t.TempDir()
	rc := filepath.Join(dir, ".pigorc")
	writeFile(t, rc, `
model add shared-vl --supports-images
model remove stale-model
`)
	p, err := EvaluatePigorc(dir, []string{rc}, "test")
	if err != nil {
		t.Fatalf("EvaluatePigorc: %v", err)
	}
	vision := false
	yes := true
	cfg := FileConfig{Models: []ModelConfig{
		{ID: "shared-vl", Provider: "mycorp", DisplayName: "From File", SupportsImages: &vision},
		{ID: "keep-me", Provider: "other", SupportsImages: &yes},
		{ID: "stale-model", Provider: "mycorp"},
	}}
	if warnings := p.ApplyToFileConfig(&cfg); len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
	if len(cfg.Models) != 2 {
		t.Fatalf("models after overlay = %+v, want stale-model dropped", cfg.Models)
	}
	byID := map[string]ModelConfig{}
	for _, m := range cfg.Models {
		byID[m.ID] = m
	}
	shared := byID["shared-vl"]
	if v, ok := shared.Vision(); !ok || !v {
		t.Errorf("shared-vl vision = %v,%v; want the script's true", v, ok)
	}
	// The re-declaration only set the flag; the file's other fields must survive.
	if shared.Provider != "mycorp" || shared.DisplayName != "From File" {
		t.Errorf("shared-vl = %+v, want the file's provider and display name kept", shared)
	}
	if _, ok := byID["stale-model"]; ok {
		t.Error("model remove did not drop the lower-layer declaration")
	}
	if _, ok := byID["keep-me"]; !ok {
		t.Error("unrelated file declarations must survive")
	}
}

// TestPigorcCatalogueDiscoveryFallback pins the failure contract of the shell-based
// model discovery recipe documented in the pigorc skill and the README: a fetch that
// fails must not leave a provider with zero models, and must not destroy the cache.
//
// curl and jq are stubbed as Bash functions, which keeps the test hermetic (no
// network, no external binaries) while preserving the one behavior the recipe
// depends on: `jq -e` fails on empty input, so the pipeline carries curl's failure
// instead of reporting jq's success.
func TestPigorcCatalogueDiscoveryFallback(t *testing.T) {
	dir := t.TempDir()
	cache := filepath.Join(dir, "mycorp-models.txt")
	pigorc := filepath.Join(dir, ".pigorc")
	// `cache` and `FAKE_DOWN` come from the environment; the script runs under
	// `set -u`, so both are defaulted here rather than assumed.
	t.Setenv("FAKE_DOWN", filepath.Join(dir, "down"))
	writeFile(t, pigorc, `
cache="`+cache+`"
curl() { [ -f "$FAKE_DOWN" ] && return 7; printf 'stub-large\nstub-vl\n'; }
jq() { local in; in=$(cat); [ -n "$in" ] || return 4; printf '%s\n' "$in"; }

provider add mycorp --type openai --base-url "https://llm.example/v1"
if ids=$(curl -fsS "https://llm.example/v1/models" | jq -er '.data[].id'); then
  printf '%s\n' "$ids" > "$cache.tmp" && mv "$cache.tmp" "$cache"
elif [ -s "$cache" ]; then
  ids=$(cat "$cache")
else
  ids="fallback-large"
fi
for m in $ids; do provider add mycorp --model "$m"; done
option model mycorp
`)
	down := filepath.Join(dir, "down")

	// Cold start with an unreachable catalogue: the static fallback keeps the
	// provider usable, so the run has a model instead of dying on an unresolvable
	// provider name.
	writeFile(t, down, "")
	p, err := EvaluatePigorc(dir, []string{pigorc}, "test")
	if err != nil {
		t.Fatalf("EvaluatePigorc: %v", err)
	}
	if got := providerModels(p, "mycorp"); len(got) != 1 || got[0] != "fallback-large" {
		t.Fatalf("cold start models = %v, want [fallback-large]", got)
	}
	if len(p.Warnings) != 0 {
		t.Errorf("warnings = %v, want none: the fallback is not a failure", p.Warnings)
	}

	// Healthy catalogue: the ids are registered and the cache is written.
	if err := os.Remove(down); err != nil {
		t.Fatal(err)
	}
	p, err = EvaluatePigorc(dir, []string{pigorc}, "test")
	if err != nil {
		t.Fatalf("EvaluatePigorc: %v", err)
	}
	if got := providerModels(p, "mycorp"); len(got) != 2 || got[0] != "stub-large" || got[1] != "stub-vl" {
		t.Fatalf("models = %v, want the fetched ids", got)
	}
	if data, err := os.ReadFile(cache); err != nil || string(data) != "stub-large\nstub-vl\n" {
		t.Fatalf("cache = %q (%v), want the fetched ids", data, err)
	}

	// The catalogue goes down again: the cached list survives (a `> "$cache"`
	// redirect would have truncated it before curl failed) and is used.
	writeFile(t, down, "")
	p, err = EvaluatePigorc(dir, []string{pigorc}, "test")
	if err != nil {
		t.Fatalf("EvaluatePigorc: %v", err)
	}
	if got := providerModels(p, "mycorp"); len(got) != 2 || got[0] != "stub-large" {
		t.Fatalf("models = %v, want the cached ids", got)
	}
	if data, err := os.ReadFile(cache); err != nil || !strings.Contains(string(data), "stub-vl") {
		t.Fatalf("cache = %q (%v), want the previous list intact", data, err)
	}
}

// providerModels returns the model ids registered for a provider by the script.
func providerModels(p *Pigorc, name string) []string {
	for _, def := range p.Providers {
		if def.Name == name {
			return def.Models
		}
	}
	return nil
}

// TestFunctionHookIsACallback verifies the point of a function hook: it is
// resolved when it fires, not snapshotted when the pigorc was read. Redefining
// the function after the evaluation changes what the hook does, and a helper the
// function calls is resolved at the same moment — neither survives in a wrapper
// file, which is why there is no wrapper file any more.
func TestFunctionHookIsACallback(t *testing.T) {
	dir := t.TempDir()
	rc := filepath.Join(dir, ".pigorc")
	writeFile(t, rc, `
verdict() { echo first; }
PreToolUse() { echo "{\"reason\":\"$(verdict)\"}"; }
`)

	sess, err := NewSession(dir, nil)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Shell.Close()
	p, err := EvaluatePigorcIn(sess, dir, []string{rc}, "test")
	if err != nil {
		t.Fatalf("EvaluatePigorcIn: %v", err)
	}
	command := p.Hooks["PreToolUse"][0].Hooks[0].Command
	if command != "PreToolUse" {
		t.Fatalf("hook command = %q, want a call of the function", command)
	}

	dispatch := func() string {
		t.Helper()
		var out bytes.Buffer
		if code := sess.Shell.Run(context.Background(), command, sessionshell.RunOptions{
			Stdin: strings.NewReader(`{}`), Stdout: &out, Stderr: &out,
		}); code != 0 {
			t.Fatalf("callback exited %d: %s", code, out.String())
		}
		return out.String()
	}
	if got := dispatch(); !strings.Contains(got, `"first"`) {
		t.Fatalf("first dispatch = %q", got)
	}

	// Redefining the function (and the helper it calls) changes the hook: the
	// callback is the shell's current function, not the text it had at load time.
	var ignored bytes.Buffer
	if code := sess.Shell.Run(context.Background(),
		`verdict() { echo second; }; PreToolUse() { echo "{\"reason\":\"$(verdict)\"}"; }`,
		sessionshell.RunOptions{Stdout: &ignored, Stderr: &ignored}); code != 0 {
		t.Fatalf("redefine: %d %s", code, ignored.String())
	}
	if got := dispatch(); !strings.Contains(got, `"second"`) {
		t.Errorf("after redefining, dispatch = %q, want the new function", got)
	}
}

// TestPigorcAgentReDeclarationRefines verifies a repeated `agent add` refines the
// earlier definition instead of replacing it. A second statement that states only
// one field must not silently discard the model, tools, prompt or window an earlier
// one set — the same rule `model add` follows, and the one that makes a live
// `agent add x --thinking low` in a bash tool call safe.
func TestPigorcAgentReDeclarationRefines(t *testing.T) {
	dir := t.TempDir()
	rc := filepath.Join(dir, ".pigorc")
	writeFile(t, rc, `
agent add mixed --description "first" --system-prompt "Do mixed things." \
  --tools read,grep --model claude-haiku-4 --isolation goroutine --timeout 90 \
  --context-window 200K --inherit-hooks
agent hook mixed PreToolUse --command './own.sh'
agent add mixed --thinking low
`)
	p, err := EvaluatePigorc(dir, []string{rc}, "test")
	if err != nil {
		t.Fatalf("EvaluatePigorc: %v", err)
	}
	if len(p.Agents) != 1 {
		t.Fatalf("agents = %+v, want one refined definition", p.Agents)
	}
	got := p.Agents[0]
	if got.Name != "mixed" || got.ThinkingLevel != "low" {
		t.Errorf("refinement not applied: %+v", got)
	}
	// Everything the second statement did not mention survives.
	if got.Description != "first" || got.SystemPrompt != "Do mixed things." {
		t.Errorf("description/prompt lost across the re-declaration: %+v", got)
	}
	if got.Model != "claude-haiku-4" || got.Isolation != "goroutine" || got.TimeoutSeconds != 90 {
		t.Errorf("model/isolation/timeout lost: %+v", got)
	}
	if got.ContextWindow != 200_000 {
		t.Errorf("context window lost: %d", got.ContextWindow)
	}
	if want := strings.Join(got.Tools, ","); want != "read,grep" {
		t.Errorf("tools = %q, want the earlier allow list", want)
	}
	if !got.InheritHooks {
		t.Error("a re-declaration must not turn inherit_hooks back off")
	}
	if len(got.Hooks) != 1 || got.Hooks[0].Command != "./own.sh" {
		t.Errorf("hooks = %+v, want the declared hook kept", got.Hooks)
	}
}

// TestPigorcAgentProvider pins the `agent add --provider` flag: an agent whose
// model id is served by more than one gateway has to be able to name the one it
// means, because the id alone is ambiguous.
func TestPigorcAgentProvider(t *testing.T) {
	dir := t.TempDir()
	rc := filepath.Join(dir, ".pigorc")
	writeFile(t, rc, `
agent add kimi-scout --model k3.1-pro --provider kimi-coding --tools read
agent add inherited --provider zai
`)
	p, err := EvaluatePigorc(dir, []string{rc}, "test")
	if err != nil {
		t.Fatalf("EvaluatePigorc: %v", err)
	}
	if len(p.Agents) != 2 {
		t.Fatalf("agents = %+v", p.Agents)
	}
	if got := p.Agents[0].Provider; got != "kimi-coding" {
		t.Errorf("provider = %q, want kimi-coding", got)
	}
	if p.Agents[0].Model != "k3.1-pro" {
		t.Errorf("model = %q", p.Agents[0].Model)
	}
	// A provider without a model is legal: it retargets the inherited model.
	if got := p.Agents[1].Provider; got != "zai" {
		t.Errorf("inherited provider = %q", got)
	}
	if p.Agents[1].Model != "" {
		t.Errorf("model should stay unset, got %q", p.Agents[1].Model)
	}
}

// TestAgentListShowsProvider pins `agent list`: a model whose gateway is not
// implied by its id has to be visible there, or the operator cannot tell which
// endpoint a defined agent will actually call.
func TestAgentListShowsProvider(t *testing.T) {
	sess, err := NewSession(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Shell.Close()

	var out bytes.Buffer
	sess.Shell.Run(t.Context(),
		`agent add pinned --model k3.1-pro --provider kimi-coding && `+
			`agent add inherited --provider zai && `+
			`agent add plain --model deepseek-flash && agent list`,
		sessionshell.RunOptions{Stdout: &out, Stderr: &out})

	got := out.String()
	if !strings.Contains(got, "model=k3.1-pro (kimi-coding)") {
		t.Errorf("pinned provider not shown:\n%s", got)
	}
	if !strings.Contains(got, "provider=zai (inherited model)") {
		t.Errorf("provider-only definition not shown:\n%s", got)
	}
	if !strings.Contains(got, "model=deepseek-flash\n") {
		t.Errorf("a definition without a provider should stay terse:\n%s", got)
	}
}
