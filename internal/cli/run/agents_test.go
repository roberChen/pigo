package run

// Tests for custom sub-agent definitions wired into the tool set: each definition
// becomes its own tool with its own prompt, tool allow list, hooks (independent by
// default, optionally inherited) and validation, and it never shadows a builtin.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/cli/config"
	"github.com/roberChen/pigo/internal/diag"
	"github.com/roberChen/pigo/internal/mcp"
	"github.com/roberChen/pigo/internal/provider"
	"github.com/roberChen/pigo/internal/runtime"
)

// agentTestContext builds the parent-side build context over a small tool set.
func agentTestContext(t *testing.T, tools ...string) agentBuildContext {
	t.Helper()
	taken := make(map[string]bool, len(tools))
	for _, name := range tools {
		taken[name] = true
	}
	return agentBuildContext{
		cwd:        t.TempDir(),
		takenNames: taken,
	}
}

// TestBuildAgentToolDefinition verifies a definition's fields reach the built
// tool: its name, prompt, tool allow list and timeout.
func TestBuildAgentToolDefinition(t *testing.T) {
	bc := agentTestContext(t, "task", "read", "grep", "bash")
	tool, err := buildAgentTool(config.AgentConfig{
		Name:           "researcher",
		Description:    "Read-only researcher",
		SystemPrompt:   "Research the repo.",
		Tools:          []string{"read", "grep"},
		TimeoutSeconds: 30,
	}, "researcher", bc)
	if err != nil {
		t.Fatalf("buildAgentTool: %v", err)
	}
	if tool.Name() != "researcher" {
		t.Errorf("Name() = %q", tool.Name())
	}
	if tool.Description() != "Read-only researcher" {
		t.Errorf("Description() = %q", tool.Description())
	}
	spec := tool.Spec()
	if spec.SystemPrompt != "Research the repo." {
		t.Errorf("SystemPrompt = %q", spec.SystemPrompt)
	}
	// The child tool set is built per spawn, on that spawn's own shell, so what
	// a definition grants is what its factory hands the child.
	childTools := spec.NewRunConfig().Batch.ToolExecutorConfig.Registry.List()
	if len(childTools) != 2 {
		t.Fatalf("child tools = %v, want read+grep", toolNames(childTools))
	}
	if got := spec.Timeout.Seconds(); got != 30 {
		t.Errorf("Timeout = %v, want 30s", spec.Timeout)
	}
	// The child tool set never includes the delegation or question tools.
	for _, name := range toolNames(childTools) {
		if name == "task" || name == "question" {
			t.Errorf("child tool set contains %q, which sub-agents must not have", name)
		}
	}
}

// TestBuildAgentToolUnknownToolWarns verifies an unavailable tool name is dropped
// (the child set is the builtin set plus task/question exclusions, so an arbitrary
// name cannot be granted) rather than silently widening the set.
func TestBuildAgentToolUnknownToolWarns(t *testing.T) {
	bc := agentTestContext(t, "task", "read")
	tool, err := buildAgentTool(config.AgentConfig{Name: "a", Tools: []string{"read", "nosuchtool"}}, "a", bc)
	if err != nil {
		t.Fatalf("buildAgentTool: %v", err)
	}
	spec := tool.Spec()
	childTools := spec.NewRunConfig().Batch.ToolExecutorConfig.Registry.List()
	if got := toolNames(childTools); len(got) != 1 || got[0] != "read" {
		t.Fatalf("child tools = %v, want just read", got)
	}
}

// TestBuildAgentToolValidation verifies the definitions that must be rejected: an
// unknown isolation mode and an unknown thinking level.
func TestBuildAgentToolValidation(t *testing.T) {
	bc := agentTestContext(t, "task", "read")
	if _, err := buildAgentTool(config.AgentConfig{Name: "a", Isolation: "vm"}, "a", bc); err == nil {
		t.Error("unknown isolation must be rejected")
	}
	if _, err := buildAgentTool(config.AgentConfig{Name: "a", ThinkingLevel: "turbo"}, "a", bc); err == nil {
		t.Error("unknown thinking level must be rejected")
	}
}

// TestBuildAgentToolTimeoutOnlyWhenSet verifies an unset timeout leaves the child
// unbounded rather than expiring immediately.
func TestBuildAgentToolTimeoutOnlyWhenSet(t *testing.T) {
	bc := agentTestContext(t, "task")
	tool, err := buildAgentTool(config.AgentConfig{Name: "a"}, "a", bc)
	if err != nil {
		t.Fatalf("buildAgentTool: %v", err)
	}
	if tool.Spec().Timeout != 0 {
		t.Errorf("Timeout = %v, want none", tool.Spec().Timeout)
	}
}

// TestAgentHookSetIndependentByDefault verifies an agent's hooks are its own unless
// inherit_hooks is set.
func TestAgentHookSetIndependentByDefault(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	cwd := t.TempDir()
	set := agentHookSet(config.AgentConfig{
		Name: "a",
		Hooks: []config.AgentHookConfig{
			{Event: "PreToolUse", Matcher: "^bash$", Command: "./no-bash.sh", Timeout: 5},
		},
	}, cwd)
	if len(set) != 1 || len(set["PreToolUse"]) != 1 {
		t.Fatalf("hook set = %+v, want only the agent's own hook", set)
	}
	if got := set["PreToolUse"][0].Hooks[0]; got.Command != "./no-bash.sh" || got.TimeoutSeconds() != 5 {
		t.Errorf("hook = %+v", got)
	}
	// An unknown event is dropped, not registered.
	set = agentHookSet(config.AgentConfig{Name: "a", Hooks: []config.AgentHookConfig{{Event: "NotAnEvent", Command: "x"}}}, cwd)
	if len(set) != 0 {
		t.Errorf("hook set = %+v, want the unknown event dropped", set)
	}
}

// TestAgentHookSetInherit verifies inherit_hooks merges the resolved global hook
// set after the agent's own hooks.
func TestAgentHookSetInherit(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PIGO_HOME", home)
	cwd := t.TempDir()
	// A global config.json hook, which ResolveHookSet picks up.
	writeJSON(t, home, `{"hooks":{"PreToolUse":[{"matcher":"^write$","hooks":[{"type":"command","command":"global-hook.sh"}]}]}}`)

	set := agentHookSet(config.AgentConfig{
		Name:         "a",
		InheritHooks: true,
		Hooks:        []config.AgentHookConfig{{Event: "PostToolUse", Command: "./own.sh"}},
	}, cwd)
	pre := set["PreToolUse"]
	if len(pre) != 1 || pre[0].Hooks[0].Command != "global-hook.sh" {
		t.Errorf("PreToolUse = %+v, want the inherited global hook", pre)
	}
	if post := set["PostToolUse"]; len(post) != 1 || post[0].Hooks[0].Command != "./own.sh" {
		t.Errorf("PostToolUse = %+v, want the agent's own hook", post)
	}
}

// TestSetupEnvRegistersAgentTools verifies the definitions published at startup are
// registered into the assembled tool set.
func TestSetupEnvRegistersAgentTools(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	config.SetCurrentAgents([]config.AgentConfig{{
		Name:         "researcher",
		Description:  "Read-only researcher",
		SystemPrompt: "Research.",
		Tools:        []string{"read"},
	}})
	t.Cleanup(func() { config.SetCurrentAgents(nil) })

	env, err := SetupEnv("openrouter/free", "", "", "", "", false /*noTools*/, true /*noSkills*/, "", nil, false /*memEnabled*/, ToolPolicy{})
	if err != nil {
		t.Fatalf("SetupEnv: %v", err)
	}
	var found bool
	for _, tool := range env.Tools {
		if tool.Name() == "researcher" {
			found = true
			if !strings.Contains(tool.Description(), "Read-only") {
				t.Errorf("description = %q", tool.Description())
			}
		}
	}
	if !found {
		t.Fatalf("configured agent tool missing from the tool set: %v", toolNames(env.Tools))
	}

	// A definition that collides with a builtin is skipped, not registered twice.
	config.SetCurrentAgents([]config.AgentConfig{{Name: "read"}, {Name: "task"}})
	env, err = SetupEnv("openrouter/free", "", "", "", "", false, true, "", nil, false, ToolPolicy{})
	if err != nil {
		t.Fatalf("SetupEnv: %v", err)
	}
	seen := map[string]int{}
	for _, tool := range env.Tools {
		seen[tool.Name()]++
	}
	for name, count := range seen {
		if count > 1 {
			t.Errorf("tool %q registered %d times", name, count)
		}
	}
}

// toolNames maps tools to their names.
func toolNames(tools []agentcore.AgentTool) []string {
	out := make([]string, len(tools))
	for i, t := range tools {
		out[i] = t.Name()
	}
	return out
}

// writeJSON writes content to <home>/config.json (the global config layer
// ResolveHookSet reads).
func writeJSON(t *testing.T, home, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(content), 0o600); err != nil {
		t.Fatalf("write config.json: %v", err)
	}
}

// TestFollowUpsComposition verifies the follow-up seam composition: nil when
// neither provider exists, and background job reports take precedence over due
// schedule reminders.
func TestFollowUpsComposition(t *testing.T) {
	if fn := FollowUps(nil, nil); fn != nil {
		t.Error("FollowUps(nil, nil) should leave the seam unwired")
	}

	jobs := runtime.NewSubAgentJobs()
	sched := agenttool.NewSchedule()
	fn := FollowUps(jobs, sched)
	if fn == nil {
		t.Fatal("FollowUps with providers should return a seam")
	}
	// No jobs, no due reminders: nothing to deliver.
	if msgs := fn(context.Background(), &agentcore.AgentContext{}); len(msgs) != 0 {
		t.Errorf("follow-ups = %d, want 0", len(msgs))
	}

	// A finished job's report is delivered before any reminder.
	done := make(chan struct{})
	jobs.Start("task", "bg", "p", context.Background(), func(context.Context, string) (string, string, error) {
		close(done)
		return "job report", "", nil
	})
	<-done
	// Wait for the registry to record the completion (the job finishes just after
	// its runner returns).
	deadline := time.Now().Add(2 * time.Second)
	var msgs []agentcore.AgentMessage
	for time.Now().Before(deadline) {
		if msgs = fn(context.Background(), &agentcore.AgentContext{}); len(msgs) > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if len(msgs) != 1 {
		t.Fatalf("follow-ups = %d, want the job report", len(msgs))
	}
	if got := agentcore.ContentToText(msgs[0].(agentcore.UserMessage).Content); !strings.Contains(got, "job report") {
		t.Errorf("follow-up = %q, want the job report", got)
	}
}

// TestSetupEnvWiresBackgroundJobs verifies the assembled tool set carries a shared
// background-job registry, the task_output handle for it, and that the registry is
// reachable from the tools for the follow-up seam.
func TestSetupEnvWiresBackgroundJobs(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	config.SetCurrentAgents(nil)
	env, err := SetupEnv("openrouter/free", "", "", "", "", false /*noTools*/, true /*noSkills*/, "", nil, false /*memEnabled*/, ToolPolicy{})
	if err != nil {
		t.Fatalf("SetupEnv: %v", err)
	}
	if env.SubAgentJobs == nil {
		t.Fatal("Env.SubAgentJobs should be wired")
	}
	var hasOutput bool
	for _, tool := range env.Tools {
		if tool.Name() == "task_output" {
			hasOutput = true
		}
	}
	if !hasOutput {
		t.Fatalf("task_output missing from the tool set: %v", toolNames(env.Tools))
	}
	if got := runtime.SubAgentJobsFromTools(env.Tools); got != env.SubAgentJobs {
		t.Error("the tools and Env should share one registry")
	}
}

// TestSetupEnvRegistersMCPTools verifies the configured MCP servers are connected
// during tool assembly, their tools join the tool set, and the manager is exposed
// for the owner to close. The connection seam is stubbed so no process is spawned.
func TestSetupEnvRegistersMCPTools(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	config.SetCurrentMCP([]mcp.ServerConfig{{Name: "demo", Command: "fake-server"}})
	t.Cleanup(func() { config.SetCurrentMCP(nil) })

	var gotConfigs []mcp.ServerConfig
	manager := &mcp.Manager{} // empty manager: Tools() is nil, Close is a no-op
	original := connectMCP
	connectMCP = func(_ context.Context, cfgs []mcp.ServerConfig, _ io.Writer) *mcp.Manager {
		gotConfigs = cfgs
		return manager
	}
	t.Cleanup(func() { connectMCP = original })

	env, err := SetupEnv("openrouter/free", "", "", "", "", false /*noTools*/, true /*noSkills*/, "", nil, false /*memEnabled*/, ToolPolicy{})
	if err != nil {
		t.Fatalf("SetupEnv: %v", err)
	}
	if len(gotConfigs) != 1 || gotConfigs[0].Name != "demo" {
		t.Fatalf("connect received %+v, want the configured server", gotConfigs)
	}
	if env.MCP != manager {
		t.Error("Env.MCP should expose the manager so the owner can close it")
	}

	// --no-tools disables MCP alongside the other tools.
	called := false
	connectMCP = func(context.Context, []mcp.ServerConfig, io.Writer) *mcp.Manager {
		called = true
		return manager
	}
	if _, err := SetupEnv("openrouter/free", "", "", "", "", true /*noTools*/, true, "", nil, false, ToolPolicy{}); err != nil {
		t.Fatalf("SetupEnv(noTools): %v", err)
	}
	if called {
		t.Error("--no-tools must not connect MCP servers")
	}
}

// TestAttachMCPRefreshesTools verifies the live-refresh seam: when the MCP manager
// reports a changed tool set before a turn, the loop's advertised tools keep the
// non-MCP tools and pick up the new MCP ones.
func TestAttachMCPRefreshesTools(t *testing.T) {
	cfg := runtime.RunConfig{
		Batch: agenttool.BatchConfig{ToolExecutorConfig: agenttool.ToolExecutorConfig{Registry: agenttool.NewToolRegistry()}},
	}
	// The manager has no servers here, so Refresh reports no change and the seam is
	// inert; assert AttachMCP installs it without disturbing an existing update hook.
	mgr := mcp.Connect(context.Background(), nil, nil)
	prevCalled := false
	cfg.PrepareNextTurn = func(context.Context, *agentcore.AgentContext) *runtime.TurnUpdate {
		prevCalled = true
		return nil
	}
	AttachMCP(&cfg, mgr)
	if cfg.PrepareNextTurn == nil {
		t.Fatal("AttachMCP should install the turn seam")
	}
	agentCtx := &agentcore.AgentContext{Tools: []agentcore.AgentTool{stubTool("read")}}
	if upd := cfg.PrepareNextTurn(context.Background(), agentCtx); upd != nil {
		t.Errorf("with no MCP change the seam should return the previous update (nil), got %+v", upd)
	}
	if !prevCalled {
		t.Error("the previous PrepareNextTurn must still run")
	}

	// A nil manager leaves the config untouched.
	cfg2 := runtime.RunConfig{}
	AttachMCP(&cfg2, nil)
	if cfg2.PrepareNextTurn != nil {
		t.Error("AttachMCP(nil) should be a no-op")
	}
}

// stubTool is a minimal AgentTool for assertions.
type stubTool string

func (s stubTool) Name() string                               { return string(s) }
func (s stubTool) Description() string                        { return "stub" }
func (s stubTool) Schema() json.RawMessage                    { return json.RawMessage(`{"type":"object"}`) }
func (s stubTool) ExecutionMode() agentcore.ToolExecutionMode { return agentcore.ToolExecutionParallel }
func (s stubTool) Execute(context.Context, string, json.RawMessage, agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	return agentcore.AgentToolResult{}, nil
}

// TestReportAgentResolution verifies defining an agent reports which provider its
// model resolved to, at definition time rather than first dispatch. `agent list`
// cannot answer this itself: it lives in the config package, which provider
// imports, so the resolution is reported from the layer that owns it.
func TestReportAgentResolution(t *testing.T) {
	bc := taskTestContext(t)
	cases := []struct {
		name string
		def  config.AgentConfig
		want string
	}{
		{
			name: "explicit provider",
			def:  config.AgentConfig{Model: "k3.1-pro", Provider: "kimi-coding"},
			want: "model k3.1-pro → provider kimi-coding (explicit)",
		},
		{
			name: "inferred provider",
			def:  config.AgentConfig{Model: "deepseek-flash"},
			want: "model deepseek-flash → provider deepseek (inferred)",
		},
		{
			name: "provider only",
			def:  config.AgentConfig{Provider: "zai"},
			want: "provider zai, inherited model",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			previous := diag.Writer()
			diag.Install(&buf)
			defer diag.Install(previous)

			reportAgentResolution(tc.def, "probe", bc)
			if !strings.Contains(buf.String(), tc.want) {
				t.Errorf("report = %q, want it to mention %q", buf.String(), tc.want)
			}
		})
	}
	// A definition with neither model nor provider says nothing: it inherits both.
	var buf bytes.Buffer
	previous := diag.Writer()
	diag.Install(&buf)
	defer diag.Install(previous)
	reportAgentResolution(config.AgentConfig{}, "probe", bc)
	if buf.Len() != 0 {
		t.Errorf("a fully inherited definition reported %q", buf.String())
	}
}

// TestAgentPlanInheritsParentAuthorizer verifies a configured agent's child
// RunConfig carries the parent session's permission gate (spec-host-standard-
// interface §3.3 item 3, TC-PERM-016): the closure comes from
// agentBuildContext.authorize and lands on Batch.ToolExecutorConfig.
func TestAgentPlanInheritsParentAuthorizer(t *testing.T) {
	calls := 0
	gate := func(_ context.Context, call agentcore.AgentToolCall, _ agentcore.AgentTool) *agentcore.BeforeToolCallDecision {
		calls++
		return nil
	}
	bc := agentTestContext(t, "task", "read", "bash")
	bc.authorize = gate
	tool, err := buildAgentTool(config.AgentConfig{Name: "worker"}, "worker", bc)
	if err != nil {
		t.Fatalf("buildAgentTool: %v", err)
	}
	cfg := tool.Spec().NewRunConfig()
	if cfg.Batch.ToolExecutorConfig.AuthorizeToolCall == nil {
		t.Fatal("child RunConfig has no AuthorizeToolCall gate")
	}
	cfg.Batch.ToolExecutorConfig.AuthorizeToolCall(context.Background(), agentcore.AgentToolCall{Name: "bash"}, nil)
	if calls != 1 {
		t.Errorf("inherited gate called %d times, want 1", calls)
	}
}

// TestAttachAuthorizeToolCallReachesSubAgents verifies the late-binding attach
// helper hands the gate to every *runtime.SubAgentTool in a tool set (the host
// creates its gate after assembly) and tolerates non-sub-agent tools and a nil
// gate. Because the late-bound value is read when a child run is built (after
// the factory), the test drives the child end to end with a scripted stream.
func TestAttachAuthorizeToolCallReachesSubAgents(t *testing.T) {
	var calls int
	hits := 0
	stream := func(ctx context.Context, _ string, _ provider.LlmContext, _ provider.StreamConfig) (*provider.AssistantMessageEventStream, error) {
		n := calls
		calls++
		s := provider.NewAssistantMessageEventStream(0)
		go func() {
			defer s.Close()
			if n == 0 {
				partial := agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant}
				withCall := partial
				withCall.Content = agentcore.ContentList{agentcore.NewToolCallContent("c1", "echo", json.RawMessage(`{"description":"run echo"}`))}
				final := withCall
				final.StopReason = agentcore.StopReasonToolUse
				_ = s.Emit(ctx, provider.StreamStartEvent{Partial: partial})
				_ = s.Emit(ctx, provider.StreamToolCallEvent{Partial: withCall})
				_ = s.Emit(ctx, provider.StreamDoneEvent{Message: final})
				return
			}
			msg := agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, StopReason: agentcore.StopReasonEndTurn, Content: agentcore.ContentList{agentcore.NewTextContent("child done")}}
			_ = s.Emit(ctx, provider.StreamStartEvent{Partial: agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant}})
			_ = s.Emit(ctx, provider.StreamTextEvent{Partial: msg})
			_ = s.Emit(ctx, provider.StreamDoneEvent{Message: msg})
		}()
		return s, nil
	}
	reg := agenttool.NewToolRegistry()
	_ = reg.Register(testEchoTool{name: "echo"})
	sub := runtime.NewSubAgentTool(runtime.SubAgentSpec{
		Name: "worker",
		NewRunConfig: func() runtime.RunConfig {
			return runtime.RunConfig{
				LoopConfig: runtime.LoopConfig{Model: "child", Stream: stream},
				Batch:      agenttool.BatchConfig{ToolExecutorConfig: agenttool.ToolExecutorConfig{Registry: reg}},
			}
		},
	})
	gate := func(context.Context, agentcore.AgentToolCall, agentcore.AgentTool) *agentcore.BeforeToolCallDecision {
		hits++
		return nil
	}
	tools := []agentcore.AgentTool{sub, &agenttool.ReadTool{Root: t.TempDir()}}
	AttachAuthorizeToolCall(tools, nil) // nil is a no-op
	AttachAuthorizeToolCall(tools, gate)

	if _, err := sub.Execute(context.Background(), "call-1", json.RawMessage(`{"prompt":"go","mode":"sync"}`), nil); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if hits != 1 {
		t.Errorf("late-bound gate called %d times, want 1", hits)
	}
}

// testEchoTool is a minimal AgentTool used to prove the inherited gate sees a
// child's tool call.
type testEchoTool struct{ name string }

func (e testEchoTool) Name() string        { return e.name }
func (e testEchoTool) Description() string { return "echo fixture" }
func (e testEchoTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{}}`)
}
func (e testEchoTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionParallel
}
func (e testEchoTool) Execute(context.Context, string, json.RawMessage, agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent("echo")}}, nil
}
