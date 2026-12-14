package agenthost

// Tests for the host's reload application and its MCP tool realignment
// (spec-tui-host-split §4.3, §4.7, §4.8).
//
// These are the host-side successors of the front-end tests that went away with
// the old session aggregate: a reload swaps the tool set, the registry, the
// prompt, the configuration generation and the slash catalog while keeping the
// session's own state, and syncMCPToolsLocked rewires the advertised tools to
// exactly the servers that are on. Both are driven directly: the apply half is
// what a reload's outcome turns into, and the realignment is what /mcp and a
// reload's new manager both go through.

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/cli/run"
	"github.com/roberChen/pigo/internal/mcp"
	"github.com/roberChen/pigo/internal/runtime"
)

// namedTool is a minimal AgentTool: a name the assertions can look for, an
// empty schema (so the registry skips validation) and an Execute that reports
// its own name back.
type namedTool struct{ name string }

func (n namedTool) Name() string            { return n.name }
func (n namedTool) Description() string     { return "test tool " + n.name }
func (n namedTool) Schema() json.RawMessage { return nil }
func (n namedTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionSequential
}
func (n namedTool) Execute(context.Context, string, json.RawMessage, agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent(n.name)}}, nil
}

// namesOf lists the tool names in order, for failure messages.
func namesOf(tools []agentcore.AgentTool) []string {
	out := make([]string, 0, len(tools))
	for _, t := range tools {
		out = append(out, t.Name())
	}
	return out
}

// skillFixture builds one runtime skill with a body that declares an argument
// slot, so a reload's skill projection carries a real hint.
func skillFixture(name string) *runtime.Skill {
	return &runtime.Skill{
		Frontmatter: runtime.SkillFrontmatter{Name: name, Description: "desc of " + name},
		Body:        "body of " + name + " with $1",
		Path:        "/skills/" + name + "/SKILL.md",
	}
}

// TestP3_ApplyReloadSwapsState proves a reload replaces exactly what a
// configuration reload owns — tool set, registry, prompt, configuration
// generation, slash catalog — and carries over what belongs to the session: its
// identity, its message list, its persisted cursor and its telemetry holder.
func TestP3_ApplyReloadSwapsState(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	h, err := New(Spec{
		Model:        "old-model",
		ProviderName: "test-provider",
		Provider:     &textReplyProvider{text: "ok"},
		Tools:        []agentcore.AgentTool{namedTool{"old_tool"}},
		SysPrompt:    "prompt one",
		Skills:       []*runtime.Skill{skillFixture("kept")},
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)

	beforeBinding := hh.binding
	beforeCtx := hh.binding.agentCtx
	beforeTelemetry := hh.binding.telemetry
	sessionID := hh.binding.header.ID
	// A persisted cursor and a message list the reload must not lose.
	beforeCtx.Messages = agentcore.MessageList{userMsg("earlier turn"), userMsg("second turn")}
	hh.binding.curLeaf = "leaf-1"
	hh.binding.persisted = 2

	mgr := mcp.Connect(context.Background(), nil, io.Discard)
	t.Cleanup(func() { _ = mgr.Close() })

	newTools := []agentcore.AgentTool{namedTool{"read"}, namedTool{"bash"}}
	out := ReloadOutcome{
		Env: run.Env{
			Tools:        newTools,
			Provider:     &textReplyProvider{text: "ok"},
			ProviderName: "test-provider",
			SysPrompt:    "prompt two",
			Skills:       []*runtime.Skill{skillFixture("kept"), skillFixture("added")},
			MCP:          mgr,
		},
		Settings: run.ReloadSettings{
			Model:    "glm-4.7",
			Thinking: "high",
			BaseURL:  "https://example.test/v1",
			Protocol: "openai",
		},
		Summary: []string{"model → glm-4.7", "skills +1"},
	}

	res, err := hh.applyReload(out)
	if err != nil {
		t.Fatalf("applyReload: %v", err)
	}

	if hh.binding == beforeBinding {
		t.Fatal("applyReload did not swap the binding")
	}
	// The session itself is the same one: same identity, same context, same
	// persisted cursor, same telemetry accumulator.
	if hh.binding.header.ID != sessionID {
		t.Errorf("session id = %q, want the same session %q", hh.binding.header.ID, sessionID)
	}
	if hh.binding.agentCtx != beforeCtx {
		t.Error("applyReload replaced the agent context: a reload is not a new session")
	}
	if got := len(hh.binding.agentCtx.Messages); got != 2 {
		t.Errorf("message list has %d messages after the reload, want the 2 that were there", got)
	}
	if hh.binding.curLeaf != "leaf-1" || hh.binding.persisted != 2 {
		t.Errorf("persisted cursor = (%q, %d), want (leaf-1, 2)", hh.binding.curLeaf, hh.binding.persisted)
	}
	if hh.binding.telemetry != beforeTelemetry {
		t.Error("applyReload replaced the telemetry holder: the session's counters would be lost")
	}

	// The configuration it owns was replaced.
	if got := hh.binding.agentCtx.SystemPrompt; got != "prompt two" {
		t.Errorf("system prompt = %q, want the reloaded one", got)
	}
	if got := namesOf(hh.binding.agentCtx.Tools); len(got) != 2 || got[0] != "read" || got[1] != "bash" {
		t.Errorf("tools = %v, want the reloaded set [read bash]", got)
	}
	for _, name := range []string{"read", "bash"} {
		if _, ok := hh.binding.reg.Get(name); !ok {
			t.Errorf("registry has no %q after the reload", name)
		}
	}
	if _, ok := hh.binding.reg.Get("old_tool"); ok {
		t.Error("the registry still knows the previous tool set")
	}
	if hh.mcp != mgr {
		t.Error("applyReload did not adopt the reloaded MCP manager")
	}

	// The generation the next run uses follows the reloaded settings, and its
	// compaction plan was re-resolved for the model it just adopted.
	desired, applied := hh.desired.Load(), hh.applied.Load()
	if desired.Model != "glm-4.7" || desired.ProviderName != "test-provider" {
		t.Errorf("desired = (%q, %q), want the reloaded model on the session's provider",
			desired.Model, desired.ProviderName)
	}
	if desired.Thinking != agentcore.ThinkingHigh {
		t.Errorf("desired thinking = %q, want high", desired.Thinking)
	}
	if desired.BaseURL != "https://example.test/v1" || desired.Protocol != "openai" {
		t.Errorf("desired endpoint = (%q, %q), want the reloaded values", desired.BaseURL, desired.Protocol)
	}
	wantPlan := run.PlanCompaction("test-provider", "glm-4.7", run.WithShell(run.ShellFromTools(newTools)))
	if applied.Model != "glm-4.7" {
		t.Errorf("applied model = %q, want glm-4.7", applied.Model)
	}
	if applied.Plan.Model != wantPlan.Model || applied.Plan.ProviderName != wantPlan.ProviderName {
		t.Errorf("plan resolved for (%q, %q), want (%q, %q)",
			applied.Plan.Model, applied.Plan.ProviderName, wantPlan.Model, wantPlan.ProviderName)
	}
	if applied.Plan.ContextWindow != wantPlan.ContextWindow {
		t.Errorf("plan context window = %d, want the reloaded model's %d",
			applied.Plan.ContextWindow, wantPlan.ContextWindow)
	}

	// The published snapshot follows, so a drawer opened right after /reload
	// cannot show the previous model or the previous tools.
	snap := h.Snapshot()
	if snap.Model.ID != "glm-4.7" || snap.Model.Thinking != agentcore.ThinkingHigh {
		t.Errorf("snapshot model = (%q, %q), want the reloaded one", snap.Model.ID, snap.Model.Thinking)
	}
	if snap.Model.Budget.LoopWindow != applied.Plan.ContextWindow {
		t.Errorf("snapshot budget window = %d, want %d", snap.Model.Budget.LoopWindow, applied.Plan.ContextWindow)
	}
	if got := snap.Tools; len(got) != 2 || got[0].Name != "read" || got[1].Name != "bash" {
		t.Errorf("snapshot tools = %+v, want the reloaded set", got)
	}
	if snap.Pending != nil {
		t.Errorf("Pending = %+v right after a reload, want nil (desired and applied agree)", snap.Pending)
	}
	if snap.Session.ID != sessionID {
		t.Errorf("snapshot session = %q, want the same session %q", snap.Session.ID, sessionID)
	}

	// The slash catalog was rebuilt from the reloaded skills: the skill command
	// lists the new set, and the four late-installed commands are still entries.
	if len(hh.commandCatalog) == 0 {
		t.Fatal("the command catalog is empty after the reload")
	}
	out2, err := h.Invoke(context.Background(), "/skill")
	if err != nil {
		t.Fatalf("Invoke(/skill): %v", err)
	}
	if !strings.Contains(out2.Text, "added") || !strings.Contains(out2.Text, "kept") {
		t.Errorf("/skill after the reload lists %q, want both the kept and the added skill", out2.Text)
	}

	// The result carries the new view, the summary and the removed skills.
	if got := res.Summary; len(got) != 2 || got[0] != "model → glm-4.7" {
		t.Errorf("result summary = %v, want the reloader's lines", got)
	}
	if got := res.View.Snapshot.Model.ID; got != "glm-4.7" {
		t.Errorf("result view model = %q, want glm-4.7", got)
	}
	if got := res.View.Snapshot.Session.ID; got != sessionID {
		t.Errorf("result view session = %q, want %q", got, sessionID)
	}
	if len(res.View.History) != 2 {
		t.Errorf("result view history = %d messages, want the 2 that were there", len(res.View.History))
	}
	if len(res.Skills) != 2 {
		t.Errorf("result skills = %d, want 2", len(res.Skills))
	}
	for _, s := range res.Skills {
		if s.Name == "kept" && s.Hint != "($1)" {
			t.Errorf("skill %q hint = %q, want the parameter hint", s.Name, s.Hint)
		}
	}
	if len(res.Removed) != 0 {
		t.Errorf("removed skills = %v, want none: no skill left the set", res.Removed)
	}
}

// TestP3_ApplyReloadReportsRemovedSkills proves a reload reports which skills
// left the set, so a front-end can say so instead of leaving the user to notice
// a command that stopped existing. It also checks the skill projection's hint is
// the one computed from the skill's body.
func TestP3_ApplyReloadReportsRemovedSkills(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	h, err := New(Spec{
		Model:        "test-model",
		ProviderName: "test-provider",
		Provider:     &textReplyProvider{text: "ok"},
		Skills:       []*runtime.Skill{skillFixture("gone"), skillFixture("kept")},
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)

	res, err := hh.applyReload(ReloadOutcome{Env: run.Env{
		Tools:  []agentcore.AgentTool{namedTool{"read"}},
		Skills: []*runtime.Skill{skillFixture("kept")},
	}})
	if err != nil {
		t.Fatalf("applyReload: %v", err)
	}
	if got := res.Removed; len(got) != 1 || got[0] != "gone" {
		t.Errorf("removed skills = %v, want [gone]", got)
	}
	if len(res.Skills) != 1 || res.Skills[0].Name != "kept" {
		t.Fatalf("skills = %+v, want just the kept one", res.Skills)
	}
	if got := res.Skills[0].Hint; got != "($1)" {
		t.Errorf("skill hint = %q, want the argument hint ($1)", got)
	}
	if got := res.Skills[0].Body; !strings.Contains(got, "body of kept") {
		t.Errorf("skill body = %q, want the reloaded body", got)
	}
	// The snapshot's light projection follows, hint included, and a second
	// reload with no change reports nothing removed.
	snap := h.Snapshot()
	if len(snap.Skills) != 1 || snap.Skills[0].Name != "kept" || snap.Skills[0].Hint != "($1)" {
		t.Errorf("snapshot skills = %+v, want the kept skill with its hint", snap.Skills)
	}
	res2, err := hh.applyReload(ReloadOutcome{Env: run.Env{
		Tools:  []agentcore.AgentTool{namedTool{"read"}},
		Skills: []*runtime.Skill{skillFixture("kept")},
	}})
	if err != nil {
		t.Fatalf("second applyReload: %v", err)
	}
	if len(res2.Removed) != 0 {
		t.Errorf("removed skills on an unchanged reload = %v, want none", res2.Removed)
	}
}

// TestP3_ApplyReloadDropsStaleMCPTools proves the MCP half of a reload: the new
// manager's tools are the only MCP tools advertised, the previous manager's tools
// leave both the context and the registry, built-in tools survive, and the new
// manager is bound to the rebuilt registry.
func TestP3_ApplyReloadDropsStaleMCPTools(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	stale := namedTool{mcp.ToolNamePrefix + "old__run"}
	read := namedTool{"read"}
	h, err := New(Spec{
		Model:        "test-model",
		ProviderName: "test-provider",
		Provider:     &textReplyProvider{text: "ok"},
		Tools:        []agentcore.AgentTool{stale, read},
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)

	if _, ok := hh.binding.reg.Get(stale.Name()); !ok {
		t.Fatal("precondition: the stale MCP tool is not registered")
	}
	oldReg := hh.binding.reg

	mgr := mcp.Connect(context.Background(), nil, io.Discard)
	t.Cleanup(func() { _ = mgr.Close() })
	if _, err := hh.applyReload(ReloadOutcome{
		Env: run.Env{Tools: []agentcore.AgentTool{stale, read}, MCP: mgr},
	}); err != nil {
		t.Fatalf("applyReload: %v", err)
	}

	if hh.mcp != mgr {
		t.Fatal("applyReload did not adopt the new MCP manager")
	}
	for _, tool := range hh.binding.agentCtx.Tools {
		if tool.Name() == stale.Name() {
			t.Errorf("stale MCP tool %q is still advertised after the reload", tool.Name())
		}
	}
	if _, ok := hh.binding.reg.Get(stale.Name()); ok {
		t.Error("the reloaded registry still knows the old manager's tool")
	}
	if _, ok := hh.binding.reg.Get("read"); !ok {
		t.Error("a built-in tool must survive the reload")
	}
	if hh.binding.reg == oldReg {
		t.Error("the registry was not rebuilt: the new manager would be bound to the old one")
	}
	// The published tool list is the realigned one, not the pre-reload set.
	snap := h.Snapshot()
	for _, ti := range snap.Tools {
		if ti.Name == stale.Name() {
			t.Errorf("Snapshot.Tools still advertises %q after the reload", ti.Name)
		}
	}
	if len(snap.MCP) != 0 {
		t.Errorf("Snapshot.MCP = %+v, want empty for a manager with no servers", snap.MCP)
	}
}

// TestP3_SyncMCPToolsRealigns proves syncMCPToolsLocked's contract on its own:
// it keeps the active servers' tools, drops the inactive servers' tools from both
// the context and the registry, registers newly connected tools, leaves built-in
// tools alone and refreshes the host's tool snapshot.
func TestP3_SyncMCPToolsRealigns(t *testing.T) {
	reg := agenttool.NewToolRegistry()
	off := namedTool{mcp.ToolNamePrefix + "off__run"}
	still := namedTool{mcp.ToolNamePrefix + "on__run"}
	read := namedTool{"read"}
	for _, tool := range []agentcore.AgentTool{off, still, read} {
		if err := reg.Register(tool); err != nil {
			t.Fatalf("register %s: %v", tool.Name(), err)
		}
	}
	h := &agentHost{}
	b := &binding{
		agentCtx: &agentcore.AgentContext{Tools: []agentcore.AgentTool{off, still, read}},
		reg:      reg,
	}
	// The manager now reports the "on" server plus a newly connected one.
	fresh := namedTool{mcp.ToolNamePrefix + "new__run"}
	h.syncMCPToolsLocked(b, []agentcore.AgentTool{namedTool{still.Name()}, fresh})

	want := []string{still.Name(), read.Name(), fresh.Name()}
	if got := namesOf(b.agentCtx.Tools); !equalStrings(got, want) {
		t.Fatalf("tools after sync = %v, want %v", got, want)
	}
	if _, ok := reg.Get(off.Name()); ok {
		t.Error("an inactive server's tool must be unregistered")
	}
	if _, ok := reg.Get(read.Name()); !ok {
		t.Error("a built-in tool must stay registered")
	}
	if _, ok := reg.Get(still.Name()); !ok {
		t.Error("an active server's tool must stay registered")
	}
	if _, ok := reg.Get(fresh.Name()); !ok {
		t.Error("a newly connected server's tool must be registered")
	}
	// The host's own tool snapshot follows, since Snapshot.Tools is derived from
	// it rather than from the run goroutine's copy of the context.
	if got := namesOf(h.toolsSnapshot); !equalStrings(got, want) {
		t.Fatalf("toolsSnapshot = %v, want %v", got, want)
	}

	// A binding under construction has nothing to rewire: the call is a no-op
	// rather than a nil dereference.
	h.syncMCPToolsLocked(&binding{}, []agentcore.AgentTool{fresh})
	h.syncMCPToolsLocked(nil, nil)
}

// equalStrings compares two name lists in order.
func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
