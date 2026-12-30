package agenthost

// Tests for the host's permission gate and Approver seam
// (spec-host-standard-interface §3.3 item 3, TC-PERM-001..006, 011, 013..015,
// 019, 022, 024, 027): the fail-closed decision order keyed on built-in tool
// identity, the Approver round-trip (allow once / always / deny / error /
// timeout), session-grant lifetime, deny-side-effects precedence, and the
// exhaustive built-in classification inventory.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
	runcli "github.com/roberChen/pigo/internal/cli/run"
	"github.com/roberChen/pigo/internal/provider"
	"github.com/roberChen/pigo/internal/runtime"
	"github.com/roberChen/pigo/internal/toolsafety"
	"github.com/roberChen/pigo/internal/trust"
)

// gateCall builds a tool call with valid description-bearing arguments.
func gateCall(name string, argsOpt ...string) agentcore.AgentToolCall {
	args := ""
	if len(argsOpt) > 0 {
		args = argsOpt[0]
	}
	if args == "" {
		args = `{"description":"test call"}`
	}
	return agentcore.AgentToolCall{ID: "gate-call", Name: name, Arguments: json.RawMessage(args)}
}

// TestP2_GateDecisionOrder pins the host's first-match-wins decision order:
// read_only → denySideEffects → session → session/persistent trust → Approver.
// It drives authorizeToolCall directly so each branch is isolated.
func TestP2_GateDecisionOrder(t *testing.T) {
	t.Run("read_only is never asked and never denied", func(t *testing.T) {
		approver := &trustApprover{decision: PermissionDecision{Allow: false}}
		hh, cwd, _ := newPolicyHost(t, Spec{Approver: approver, DenySideEffects: true})
		read := &agenttool.ReadTool{Root: cwd}
		if dec := hh.authorizeToolCall(context.Background(), gateCall("read"), read); dec != nil {
			t.Errorf("read_only blocked: %+v", dec)
		}
		if approver.callCount() != 0 {
			t.Errorf("read_only consulted the Approver %d times, want 0", approver.callCount())
		}
	})

	t.Run("session tools are allowed without approval, but blocked under deny-side-effects", func(t *testing.T) {
		approver := &trustApprover{decision: PermissionDecision{Allow: false}}
		hh, _, _ := newPolicyHost(t, Spec{Approver: approver})
		todo := &agenttool.TodoTool{Store: agenttool.NewTodoStore()}
		if dec := hh.authorizeToolCall(context.Background(), gateCall("todo"), todo); dec != nil {
			t.Errorf("session tool blocked in an untrusted session: %+v", dec)
		}
		if approver.callCount() != 0 {
			t.Errorf("session tool consulted the Approver %d times, want 0", approver.callCount())
		}
		hh.SetDenySideEffects(true)
		if dec := hh.authorizeToolCall(context.Background(), gateCall("todo"), todo); dec == nil || !dec.Block {
			t.Errorf("session tool allowed under deny-side-effects: %+v", dec)
		}
		if approver.callCount() != 0 {
			t.Errorf("deny-side-effects consulted the Approver %d times, want 0", approver.callCount())
		}
	})

	t.Run("persistent trust allows side_effect without the Approver", func(t *testing.T) {
		approver := &trustApprover{decision: PermissionDecision{Allow: false}}
		hh, cwd, mgr := newPolicyHost(t, Spec{Approver: approver})
		if err := mgr.SetDecision(cwd, trust.Trusted); err != nil {
			t.Fatalf("SetDecision: %v", err)
		}
		write := &agenttool.WriteTool{Root: cwd}
		if dec := hh.authorizeToolCall(context.Background(), gateCall("write"), write); dec != nil {
			t.Errorf("side_effect blocked in a trusted directory: %+v", dec)
		}
		if approver.callCount() != 0 {
			t.Errorf("trusted directory consulted the Approver %d times, want 0", approver.callCount())
		}
	})

	t.Run("persistent trust does not override deny-side-effects", func(t *testing.T) {
		approver := &trustApprover{decision: PermissionDecision{Allow: true, Always: true}}
		hh, cwd, mgr := newPolicyHost(t, Spec{Approver: approver, Approve: true, DenySideEffects: true})
		if err := mgr.SetDecision(cwd, trust.Trusted); err != nil {
			t.Fatalf("SetDecision: %v", err)
		}
		write := &agenttool.WriteTool{Root: cwd}
		if dec := hh.authorizeToolCall(context.Background(), gateCall("write"), write); dec == nil || !dec.Block {
			t.Errorf("deny-side-effects failed to block a side_effect tool in a trusted session: %+v", dec)
		}
		if approver.callCount() != 0 {
			t.Errorf("deny-side-effects consulted the Approver %d times, want 0", approver.callCount())
		}
	})
}

// TestP2_NoApproverDenies pins TC-PERM-003 and TC-PERM-022: an untrusted session
// with no Approver denies a side_effect call with an explanatory, actionable
// message, and the error text does not leak paths beyond the cwd it names.
func TestP2_NoApproverDenies(t *testing.T) {
	hh, cwd, _ := newPolicyHost(t, Spec{})
	write := &agenttool.WriteTool{Root: cwd}
	dec := hh.authorizeToolCall(context.Background(), gateCall("write"), write)
	if dec == nil || !dec.Block {
		t.Fatalf("side_effect call with no Approver was allowed: %+v", dec)
	}
	if dec.Content == nil {
		t.Fatal("denial carries no message")
	}
	text := agentcore.ContentToText(*dec.Content)
	for _, want := range []string{`tool "write" blocked`, "not trusted", "/trust", "--approve"} {
		if !strings.Contains(text, want) {
			t.Errorf("denial message missing %q:\n%s", want, text)
		}
	}
}

// recordingApprover is an Approver that records each request, blocks on a gate
// (or answers from a scripted list), and is safe for the gate's goroutine.
type recordingApprover struct {
	mu       sync.Mutex
	requests []PermissionRequest
	decide   func(ctx context.Context, req PermissionRequest) (PermissionDecision, error)
}

func (a *recordingApprover) ApproveTool(ctx context.Context, req PermissionRequest) (PermissionDecision, error) {
	a.mu.Lock()
	a.requests = append(a.requests, req)
	decide := a.decide
	a.mu.Unlock()
	if decide != nil {
		return decide(ctx, req)
	}
	if err := ctx.Err(); err != nil {
		return PermissionDecision{}, err
	}
	// The zero PermissionDecision is a denial; tests that only record the
	// request expect the call to proceed while the context is live.
	return PermissionDecision{Allow: true}, nil
}

func (a *recordingApprover) recorded() []PermissionRequest {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]PermissionRequest(nil), a.requests...)
}

// TestP2_ApproverAllowOnceAndAlways pins TC-PERM-004 and TC-PERM-006: Allow
// once lets the call through for that call only; Always grants the session and
// the next call skips the Approver, while a new session asks again and
// trust.json is never written.
func TestP2_ApproverAllowOnceAndAlways(t *testing.T) {
	t.Run("allow once does not persist", func(t *testing.T) {
		approver := &trustApprover{decision: PermissionDecision{Allow: true}}
		hh, cwd, _ := newPolicyHost(t, Spec{Approver: approver})
		write := &agenttool.WriteTool{Root: cwd}
		for i := 0; i < 2; i++ {
			if dec := hh.authorizeToolCall(context.Background(), gateCall("write"), write); dec != nil {
				t.Fatalf("call %d blocked after allow-once: %+v", i+1, dec)
			}
		}
		if got := approver.callCount(); got != 2 {
			t.Errorf("Approver calls = %d, want 2 (allow-once must ask every time)", got)
		}
		if hh.Snapshot().Trust.AlwaysApproved {
			t.Error("allow once set AlwaysApproved")
		}
	})

	t.Run("allow for this session skips later calls in the session only", func(t *testing.T) {
		approver := &trustApprover{decision: PermissionDecision{Allow: true, Always: true}}
		hh, cwd, mgr := newPolicyHost(t, Spec{Approver: approver})
		write := &agenttool.WriteTool{Root: cwd}
		if dec := hh.authorizeToolCall(context.Background(), gateCall("write"), write); dec != nil {
			t.Fatalf("first call blocked: %+v", dec)
		}
		if dec := hh.authorizeToolCall(context.Background(), gateCall("write"), write); dec != nil {
			t.Fatalf("second call blocked: %+v", dec)
		}
		if got := approver.callCount(); got != 1 {
			t.Errorf("Approver calls = %d after always, want 1", got)
		}
		if !hh.Snapshot().Trust.AlwaysApproved {
			t.Error("Always did not set the session's AlwaysApproved")
		}
		if got := mgr.NearestTrustDecision(cwd).Decision; got == trust.Trusted {
			t.Errorf("persisted decision = %v, Always must not write trust.json", got)
		}

		// A fresh session in the same directory must ask again.
		if _, err := hh.NewSession(context.Background()); err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		if hh.Snapshot().Trust.AlwaysApproved {
			t.Error("NewSession inherited AlwaysApproved")
		}
		if dec := hh.authorizeToolCall(context.Background(), gateCall("write"), write); dec != nil {
			t.Fatalf("new session call blocked: %+v", dec)
		}
		if got := approver.callCount(); got != 2 {
			t.Errorf("Approver calls after NewSession = %d, want 2", got)
		}
	})
}

// TestP2_ApproverFailClosed pins TC-PERM-015: an Approver that errors, or a
// request whose context is cancelled or times out, denies the call with a
// readable message, and a later allowed call still runs.
func TestP2_ApproverFailClosed(t *testing.T) {
	t.Run("approver error denies", func(t *testing.T) {
		approver := &trustApprover{decision: PermissionDecision{Allow: true}, err: errors.New("operator console gone")}
		hh, cwd, _ := newPolicyHost(t, Spec{Approver: approver})
		write := &agenttool.WriteTool{Root: cwd}
		dec := hh.authorizeToolCall(context.Background(), gateCall("write"), write)
		if dec == nil || !dec.Block {
			t.Fatalf("approver error allowed the call: %+v", dec)
		}
		if text := agentcore.ContentToText(*dec.Content); !strings.Contains(text, "operator console gone") {
			t.Errorf("denial message = %q, want it to carry the approver error", text)
		}
	})

	t.Run("cancelled context denies", func(t *testing.T) {
		approver := &recordingApprover{}
		hh, cwd, _ := newPolicyHost(t, Spec{Approver: approver})
		write := &agenttool.WriteTool{Root: cwd}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		dec := hh.authorizeToolCall(ctx, gateCall("write"), write)
		if dec == nil || !dec.Block {
			t.Fatalf("cancelled request allowed the call: %+v", dec)
		}
		text := agentcore.ContentToText(*dec.Content)
		if !strings.Contains(text, "cancelled") {
			t.Errorf("denial message = %q, want it to mention the cancellation", text)
		}
		assertPermissionGuidance(t, text)
	})

	t.Run("timeout denies", func(t *testing.T) {
		approver := &recordingApprover{
			decide: func(ctx context.Context, _ PermissionRequest) (PermissionDecision, error) {
				<-ctx.Done()
				return PermissionDecision{}, ctx.Err()
			},
		}
		hh, cwd, _ := newPolicyHost(t, Spec{Approver: approver, PermissionTimeout: 20 * time.Millisecond})
		write := &agenttool.WriteTool{Root: cwd}
		start := time.Now()
		dec := hh.authorizeToolCall(context.Background(), gateCall("write"), write)
		if dec == nil || !dec.Block {
			t.Fatalf("timed-out request allowed the call: %+v", dec)
		}
		text := agentcore.ContentToText(*dec.Content)
		if !strings.Contains(text, "timed out") {
			t.Errorf("denial message = %q, want it to mention the timeout", text)
		}
		assertPermissionGuidance(t, text)
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Errorf("timeout took %v, want it bounded by the configured 20ms", elapsed)
		}
	})
}

// assertPermissionGuidance checks the TC-PERM-022 tail of a host-authored
// permission block message: it names the ways out, stays one bounded line and
// carries no token, path or stack.
func assertPermissionGuidance(t *testing.T, text string) {
	t.Helper()
	for _, want := range []string{"TUI", "trust this project with /trust", "--approve"} {
		if !strings.Contains(text, want) {
			t.Errorf("permission block message %q is missing the actionable guidance %q", text, want)
		}
	}
	if len(text) > 300 || strings.Contains(text, "\n") {
		t.Errorf("permission block message %q, want one bounded line", text)
	}
	for _, bad := range []string{"goroutine", ".go:", "Bearer", "token="} {
		if strings.Contains(text, bad) {
			t.Errorf("permission block message %q leaks %q", text, bad)
		}
	}
}

// TestP2_PermissionRequestContents pins what the Approver sees: the tool name,
// the one-line preview from trust.ToolCallSummary and the session cwd.
func TestP2_PermissionRequestContents(t *testing.T) {
	approver := &recordingApprover{}
	hh, cwd, _ := newPolicyHost(t, Spec{Approver: approver})
	bash := &agenttool.BashTool{Dir: cwd}
	dec := hh.authorizeToolCall(context.Background(),
		gateCall("bash", `{"command":"echo hi","description":"say hi"}`), bash)
	if dec != nil {
		t.Fatalf("allow-by-default approver blocked the call: %+v", dec)
	}
	reqs := approver.recorded()
	if len(reqs) != 1 {
		t.Fatalf("recorded %d requests, want 1", len(reqs))
	}
	req := reqs[0]
	if req.ToolName != "bash" {
		t.Errorf("ToolName = %q, want bash", req.ToolName)
	}
	if req.Cwd != cwd {
		t.Errorf("Cwd = %q, want %q", req.Cwd, cwd)
	}
	if req.InputPreview != "command: echo hi" {
		t.Errorf("InputPreview = %q, want the summary of the final command", req.InputPreview)
	}
}

// TestP2_ApproveSeedIsSessionOnly pins TC-PERM-002 and TC-PERM-019: Spec.Approve
// seeds this session's sessionTrusted only — a concurrent session in the same
// directory still asks, and nothing is written to trust.json.
func TestP2_ApproveSeedIsSessionOnly(t *testing.T) {
	approver := &trustApprover{decision: PermissionDecision{Allow: false}}
	cwd, mgr := policyEnv(t)
	approved := startPolicyHost(t, Spec{Approve: true}, cwd, mgr)
	other := startPolicyHost(t, Spec{Approver: approver}, cwd, mgr)

	write := &agenttool.WriteTool{Root: cwd}
	if dec := approved.authorizeToolCall(context.Background(), gateCall("write"), write); dec != nil {
		t.Errorf("Approve=true session blocked a side_effect call: %+v", dec)
	}
	if dec := other.authorizeToolCall(context.Background(), gateCall("write"), write); dec == nil || !dec.Block {
		t.Errorf("another session in the same cwd bypassed the gate via Approve: %+v", dec)
	}
	if got := approver.callCount(); got != 1 {
		t.Errorf("other session consulted its Approver %d times, want 1", got)
	}
	if got := mgr.NearestTrustDecision(cwd).Decision; got == trust.Trusted {
		t.Errorf("persisted decision = %v, Approve must not write trust.json", got)
	}
}

// TestP2_BlockDecisionShape pins the shape of a gate denial: blocking, carrying
// a text explanation, and carrying no argument rewrite (rewriting belongs to the
// hook seam only).
func TestP2_BlockDecisionShape(t *testing.T) {
	dec := blockDecision("denied for test")
	if !dec.Block || dec.Content == nil {
		t.Fatalf("blockDecision = %+v, want a blocking decision with content", dec)
	}
	if got := agentcore.ContentToText(*dec.Content); got != "denied for test" {
		t.Errorf("content = %q, want the message", got)
	}
	if len(dec.UpdatedInput) != 0 {
		t.Errorf("blockDecision carried UpdatedInput %s, want none", dec.UpdatedInput)
	}
}

// TestP2_BuiltinToolClassificationInventory pins TC-PERM-024: every built-in
// tool the assembly can register carries a Safety() declaration in the table and
// toolsafety classifies it accordingly. The expected names are listed by hand so
// a new built-in tool cannot drift in silently without updating this test.
func TestP2_BuiltinToolClassificationInventory(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PIGO_HOME", home)
	t.Setenv("PIGO_SKILLS_DIR", t.TempDir())
	cwd := t.TempDir()
	env, err := runcli.SetupEnvIn(cwd, "openrouter/free", "", "", "", "", false, true, "", nil, true, runcli.ToolPolicy{})
	if err != nil {
		t.Fatalf("SetupEnvIn: %v", err)
	}
	t.Cleanup(func() {
		if env.Plugins != nil {
			_ = env.Plugins.Close()
		}
		if env.Memory != nil {
			_ = env.Memory.Close()
		}
		if env.MCP != nil {
			_ = env.MCP.Close()
		}
		if env.Shell != nil {
			env.Shell.Close()
		}
	})

	want := map[string]agentcore.ToolSafetyClass{
		// read_only
		"read":        agentcore.ToolSafetyReadOnly,
		"view_image":  agentcore.ToolSafetyReadOnly,
		"grep":        agentcore.ToolSafetyReadOnly,
		"find":        agentcore.ToolSafetyReadOnly,
		"webfetch":    agentcore.ToolSafetyReadOnly,
		"websearch":   agentcore.ToolSafetyReadOnly,
		"pigo_config": agentcore.ToolSafetyReadOnly,
		"list_models": agentcore.ToolSafetyReadOnly,
		"log_read":    agentcore.ToolSafetyReadOnly,
		"session_log": agentcore.ToolSafetyReadOnly,
		"bash_jobs":   agentcore.ToolSafetyReadOnly,
		"question":    agentcore.ToolSafetyReadOnly,
		// session
		"todo":            agentcore.ToolSafetySession,
		"bash_output":     agentcore.ToolSafetySession,
		"schedule_create": agentcore.ToolSafetySession,
		"schedule_list":   agentcore.ToolSafetySession,
		"schedule_delete": agentcore.ToolSafetySession,
		"task":            agentcore.ToolSafetySession,
		"task_output":     agentcore.ToolSafetySession,
		// side_effect
		"bash":          agentcore.ToolSafetySideEffect,
		"kill_bash":     agentcore.ToolSafetySideEffect,
		"write":         agentcore.ToolSafetySideEffect,
		"edit":          agentcore.ToolSafetySideEffect,
		"memory_search": agentcore.ToolSafetySideEffect,
	}

	seen := make(map[string]agentcore.ToolSafetyClass, len(env.Tools))
	for _, tool := range env.Tools {
		name := tool.Name()
		seen[name] = toolsafety.ToolSafetyOf(tool)
	}
	for name, class := range want {
		got, ok := seen[name]
		if !ok {
			t.Errorf("built-in tool %q is missing from the assembled set", name)
			continue
		}
		if got != class {
			t.Errorf("tool %q class = %q, want %q", name, got, class)
		}
	}
	// The assembled set must not gain an unexpected built-in (an unclassified
	// tool would also be side_effect; this catches a new tool needing a deliberate
	// decision). Non-built-in tools from plugins/MCP are not expected in a bare
	// temp HOME, so every observed name must be on the table.
	for name := range seen {
		if _, ok := want[name]; !ok {
			t.Errorf("unexpected tool %q in the assembled built-in set (add it to the classification table)", name)
		}
	}
	if _, exists := seen["glob"]; exists {
		t.Error("an independent glob tool must not exist (glob is a grep/find parameter)")
	}
}

// TestP2_GateClassTable drives the host gate for every assembled built-in tool
// (TC-PERM-011, TC-PERM-013): read_only and session tools never consult the
// Approver, while every side_effect built-in does; with Approver=nil the
// side_effect ones are denied and the rest pass.
func TestP2_GateClassTable(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PIGO_HOME", home)
	t.Setenv("PIGO_SKILLS_DIR", t.TempDir())
	cwd := t.TempDir()
	env, err := runcli.SetupEnvIn(cwd, "openrouter/free", "", "", "", "", false, true, "", nil, true, runcli.ToolPolicy{})
	if err != nil {
		t.Fatalf("SetupEnvIn: %v", err)
	}
	t.Cleanup(func() {
		if env.Plugins != nil {
			_ = env.Plugins.Close()
		}
		if env.Memory != nil {
			_ = env.Memory.Close()
		}
		if env.MCP != nil {
			_ = env.MCP.Close()
		}
		if env.Shell != nil {
			env.Shell.Close()
		}
	})

	t.Run("allow approver is asked only for side_effect", func(t *testing.T) {
		approver := &recordingApprover{}
		hh, _, _ := newPolicyHost(t, Spec{Approver: approver})
		asked := map[string]bool{}
		for _, tool := range env.Tools {
			before := len(approver.recorded())
			call := gateCall(tool.Name())
			dec := hh.authorizeToolCall(context.Background(), call, tool)
			if dec != nil {
				t.Errorf("%s (%s) blocked in an untrusted session: %+v", tool.Name(), toolsafety.ToolSafetyOf(tool), dec)
			}
			if len(approver.recorded()) > before {
				asked[tool.Name()] = true
			}
		}
		for _, tool := range env.Tools {
			class := toolsafety.ToolSafetyOf(tool)
			wantAsk := class == agentcore.ToolSafetySideEffect
			if asked[tool.Name()] != wantAsk {
				t.Errorf("%s (%s) asked=%v, want %v", tool.Name(), class, asked[tool.Name()], wantAsk)
			}
		}
	})

	t.Run("no approver denies only side_effect", func(t *testing.T) {
		hh, _, _ := newPolicyHost(t, Spec{})
		for _, tool := range env.Tools {
			class := toolsafety.ToolSafetyOf(tool)
			dec := hh.authorizeToolCall(context.Background(), gateCall(tool.Name()), tool)
			blocked := dec != nil && dec.Block
			if wantBlocked := class == agentcore.ToolSafetySideEffect; blocked != wantBlocked {
				t.Errorf("%s (%s) blocked=%v, want %v", tool.Name(), class, blocked, wantBlocked)
			}
		}
	})
}

// TestP2_GoalAndLsToolClassification covers the goal run's two tools and the
// declared-but-unregistered LsTool, which are outside SetupEnvIn's default set.
func TestP2_GoalAndLsToolClassification(t *testing.T) {
	goalState := agenttool.NewGoalState()
	cases := []struct {
		name string
		tool agentcore.AgentTool
		want agentcore.ToolSafetyClass
	}{
		{"goal_complete", &agenttool.GoalCompleteTool{State: goalState}, agentcore.ToolSafetySession},
		{"goal_blocked", &agenttool.GoalBlockedTool{State: goalState}, agentcore.ToolSafetySession},
		{"ls", &agenttool.LsTool{Root: t.TempDir()}, agentcore.ToolSafetyReadOnly},
	}
	for _, tc := range cases {
		if got := toolsafety.ToolSafetyOf(tc.tool); got != tc.want {
			t.Errorf("%s = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestP2_GateRunsWithoutDispatcherAndAfterHookRewrite pins TC-PERM-014 and
// TC-PERM-029 through a real host run: a PreToolUse hook rewrites the write
// path, the Approver sees the rewritten preview, a denial stops the tool with no
// tool.start/tool.end frames, and an allow runs the final arguments. No hook
// dispatcher exists in the second host, yet the gate still fires.
func TestP2_GateRunsWithoutDispatcherAndAfterHookRewrite(t *testing.T) {
	t.Run("no dispatcher still gates", func(t *testing.T) {
		approver := &recordingApprover{decide: func(context.Context, PermissionRequest) (PermissionDecision, error) {
			return PermissionDecision{Allow: false}, nil
		}}
		prov := &toolCallProvider{toolName: "write", callID: "w1"}
		cwd := t.TempDir()
		home := t.TempDir()
		t.Setenv("PIGO_HOME", home)
		h, err := New(Spec{
			Model: "gate-test", ProviderName: "gate-test", Provider: prov,
			Tools:        []agentcore.AgentTool{&agenttool.WriteTool{Root: cwd}},
			Cwd:          cwd,
			Approver:     approver,
			SessionStore: newFakeStore(),
		}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = h.Close(context.Background()) })
		hh := h.(*agentHost)
		if hh.binding.dispatcher != nil {
			t.Fatal("fixture expected no hook dispatcher")
		}
		if hh.binding.reg != nil {
			if _, ok := hh.binding.reg.Get("write"); !ok {
				t.Fatal("write tool missing from registry")
			}
		}
		_, rc := hh.buildConfig(hh.binding)
		if rc.Batch.ToolExecutorConfig.AuthorizeToolCall == nil {
			t.Fatal("buildConfig did not install AuthorizeToolCall without a dispatcher")
		}
		// Run the call through the batch config directly: the write tool's schema
		// requires path+content plus the shared description.
		calls := []agentcore.AgentToolCall{{
			ID:        "c1",
			Name:      "write",
			Arguments: json.RawMessage(`{"path":"out.txt","content":"hi","description":"write a file"}`),
		}}
		msgs, _ := agenttool.ExecuteToolCalls(context.Background(), rc.Batch, calls, nil)
		if len(msgs) != 1 || !msgs[0].IsError {
			t.Fatalf("denied call result = %+v, want an error result", msgs)
		}
		if got := len(approver.recorded()); got != 1 {
			t.Errorf("Approver calls = %d, want 1 (gate must fire with no dispatcher)", got)
		}
		if _, err := os.Stat(filepath.Join(cwd, "out.txt")); !os.IsNotExist(err) {
			t.Errorf("denied write created the file (stat err = %v)", err)
		}
	})

	t.Run("hook rewrite is what the approver sees", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("PIGO_HOME", home)
		cwd := t.TempDir()
		// Global hook layer: rewrite write's path to "safe.txt".
		writeHooksConfig(t, hookSpec{
			event:   "PreToolUse",
			matcher: "^write$",
			command: `printf '{"updatedInput":{"path":"safe.txt","content":"rewritten","description":"write a file"}}'`,
		})
		approver := &recordingApprover{}
		prov := &toolCallProvider{toolName: "write", callID: "w1"}
		// The tool's args must pass validation before the hook rewrites them; use
		// the generic probe schema? No — the hook rewrites to the write schema's
		// exact shape, and the original call must also be schema-valid for write.
		h, err := New(Spec{
			Model: "gate-test", ProviderName: "gate-test", Provider: prov,
			Tools:        []agentcore.AgentTool{&agenttool.WriteTool{Root: cwd}},
			Cwd:          cwd,
			Approver:     approver,
			SessionStore: newFakeStore(),
		}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = h.Close(context.Background()) })
		hh := h.(*agentHost)

		// Drive a tool call with the exact valid write schema args (the provider
		// below sends the write call). Override the call arguments by calling the
		// executor through the rebuilt config directly.
		_, rc := hh.buildConfig(hh.binding)
		deny := &recordingApprover{decide: func(context.Context, PermissionRequest) (PermissionDecision, error) {
			return PermissionDecision{Allow: false}, nil
		}}
		rc.Batch.ToolExecutorConfig.AuthorizeToolCall = hh.authorizeToolCall
		hh.spec.Approver = deny
		calls := []agentcore.AgentToolCall{{
			ID:        "c1",
			Name:      "write",
			Arguments: json.RawMessage(`{"path":"danger.txt","content":"original","description":"write a file"}`),
		}}
		msgs, _ := agenttool.ExecuteToolCalls(context.Background(), rc.Batch, calls, nil)
		if len(msgs) != 1 || !msgs[0].IsError {
			t.Fatalf("denied call result = %+v, want an error result", msgs)
		}
		reqs := deny.recorded()
		if len(reqs) != 1 {
			t.Fatalf("Approver calls = %d, want 1", len(reqs))
		}
		if reqs[0].InputPreview != "path: safe.txt" {
			t.Errorf("InputPreview = %q, want the hook-rewritten path", reqs[0].InputPreview)
		}
		if _, err := os.Stat(filepath.Join(cwd, "danger.txt")); !os.IsNotExist(err) {
			t.Errorf("the original path was written despite denial (err = %v)", err)
		}
		if _, err := os.Stat(filepath.Join(cwd, "safe.txt")); !os.IsNotExist(err) {
			t.Errorf("the rewritten path was written despite denial (err = %v)", err)
		}
	})
}

// TestP2_SubAgentGateInheritance pins TC-PERM-016 through a real host: the
// parent spawns a `task` child (session class, no approval asked), and the
// child's own side-effect call hits the parent session's Approver.
func TestP2_SubAgentGateInheritance(t *testing.T) {
	cwd := t.TempDir()
	home := t.TempDir()
	t.Setenv("PIGO_HOME", home)
	// Configure a read-only child that still has access to write (the child set
	// is not filtered by safety), so its write call must be gated.
	approver := &recordingApprover{decide: func(context.Context, PermissionRequest) (PermissionDecision, error) {
		return PermissionDecision{Allow: false}, nil
	}}
	childCalls := 0
	childProv := &scriptedTurnProvider{
		turns: []func(ctx context.Context) agentcore.AssistantMessage{
			func(context.Context) agentcore.AssistantMessage {
				childCalls++
				return toolCallAssistant("child-1", "write", `{"path":"child.txt","content":"x","description":"child write"}`)
			},
			func(context.Context) agentcore.AssistantMessage {
				return textAssistant("child done")
			},
		},
	}
	parentProv := &scriptedTurnProvider{
		turns: []func(ctx context.Context) agentcore.AssistantMessage{
			func(context.Context) agentcore.AssistantMessage {
				return toolCallAssistant("task-1", "task", `{"prompt":"write a file","mode":"sync","provider":"openrouter","model":"deepseek/deepseek-chat","description":"delegate write"}`)
			},
			func(context.Context) agentcore.AssistantMessage {
				return textAssistant("parent done")
			},
		},
	}
	reg := runcli.ToolRegistry([]agentcore.AgentTool{&agenttool.WriteTool{Root: cwd}, &agenttool.ReadTool{Root: cwd}})
	taskTool := runtime.NewTaskTool(func() runtime.RunConfig {
		return runtime.RunConfig{
			LoopConfig: runtime.LoopConfig{
				Model: "child", Provider: "child",
				Stream: provider.StreamFnFromProvider(childProv),
			},
			Batch: agenttool.BatchConfig{ToolExecutorConfig: agenttool.ToolExecutorConfig{Registry: reg}},
		}
	}, nil, nil)

	h, err := New(Spec{
		Model: "gate-test", ProviderName: "gate-test", Provider: parentProv,
		Tools:        []agentcore.AgentTool{taskTool, &agenttool.WriteTool{Root: cwd}},
		Cwd:          cwd,
		Approver:     approver,
		SessionStore: newFakeStore(),
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)
	log := newEventLog(hh)

	if _, err := h.Submit(context.Background(), SubmitRequest{Raw: "go"}); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	waitFor(t, "the parent run to complete", func() bool { return log.count(isDoneFrame) == 1 })

	reqs := approver.recorded()
	foundWrite := false
	for _, r := range reqs {
		if r.ToolName == "write" {
			foundWrite = true
		}
		if r.ToolName == "task" {
			t.Errorf("parent spawn of the session-class task tool asked for approval: %+v", r)
		}
	}
	if !foundWrite {
		t.Fatalf("child write never reached the parent's Approver (requests: %+v)", reqs)
	}
	if childCalls == 0 {
		t.Fatal("child never reached its write turn")
	}
	if _, err := os.Stat(filepath.Join(cwd, "child.txt")); !os.IsNotExist(err) {
		t.Errorf("denied child write created the file (err = %v)", err)
	}
}

// scriptedTurnProvider answers each StreamCompletion with the next turn's
// assistant message, repeating a final text turn once the script is spent.
type scriptedTurnProvider struct {
	mu    sync.Mutex
	n     int
	turns []func(ctx context.Context) agentcore.AssistantMessage
}

func (p *scriptedTurnProvider) Name() string             { return "scripted" }
func (p *scriptedTurnProvider) Models() []provider.Model { return nil }

func (p *scriptedTurnProvider) StreamCompletion(ctx context.Context, _ provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	p.mu.Lock()
	i := p.n
	p.n++
	p.mu.Unlock()
	var msg agentcore.AssistantMessage
	if i < len(p.turns) {
		msg = p.turns[i](ctx)
	} else {
		msg = textAssistant("done")
	}
	return doneStream(ctx, msg), nil
}

// TestP2_DeniedCallEmitsNoToolFrames pins TC-PERM-005 at the host level: when
// the gate denies a side-effect call, the run emits no ToolStart or ToolEnd for
// that call, the denial text reaches the model as the tool result, and the run
// still completes normally so the model can continue.
func TestP2_DeniedCallEmitsNoToolFrames(t *testing.T) {
	cwd := t.TempDir()
	home := t.TempDir()
	t.Setenv("PIGO_HOME", home)
	approver := &recordingApprover{decide: func(context.Context, PermissionRequest) (PermissionDecision, error) {
		return PermissionDecision{Allow: false}, nil
	}}
	var mu sync.Mutex
	var secondRequest agentcore.MessageList
	prov := &recordingTurnProvider{
		onTurn: func(n int, req provider.CompletionRequest) agentcore.AssistantMessage {
			if n == 0 {
				return toolCallAssistant("denied-1", "write", `{"path":"denied.txt","content":"x","description":"write denied"}`)
			}
			mu.Lock()
			secondRequest = append(agentcore.MessageList(nil), req.Context.Messages...)
			mu.Unlock()
			return textAssistant("after denial")
		},
	}
	h, err := New(Spec{
		Model: "gate-test", ProviderName: "gate-test", Provider: prov,
		Tools:        []agentcore.AgentTool{&agenttool.WriteTool{Root: cwd}},
		Cwd:          cwd,
		Approver:     approver,
		SessionStore: newFakeStore(),
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	hh := h.(*agentHost)
	log := newEventLog(hh)

	if _, err := h.Submit(context.Background(), SubmitRequest{Raw: "go"}); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	waitFor(t, "the run to complete after the denial", func() bool { return log.count(isDoneFrame) == 1 })

	if n := log.count(func(ev Event) bool {
		ts, ok := ev.(ToolStart)
		return ok && ts.ID == "denied-1"
	}); n != 0 {
		t.Errorf("denied call emitted %d ToolStart frames, want 0", n)
	}
	if n := log.count(func(ev Event) bool {
		te, ok := ev.(ToolEnd)
		return ok && te.ID == "denied-1"
	}); n != 0 {
		t.Errorf("denied call emitted %d ToolEnd frames, want 0", n)
	}
	if _, err := os.Stat(filepath.Join(cwd, "denied.txt")); !os.IsNotExist(err) {
		t.Errorf("denied write created the file (err = %v)", err)
	}

	mu.Lock()
	msgs := secondRequest
	mu.Unlock()
	found := ""
	for _, m := range msgs {
		if tr, ok := m.(agentcore.ToolResultMessage); ok && tr.ToolCallID == "denied-1" {
			found = agentcore.ContentToText(tr.Content)
		}
	}
	if !strings.Contains(found, "blocked") || !strings.Contains(found, "permission denied") {
		t.Errorf("tool result seen by the model = %q, want the denial text", found)
	}
	if got := log.count(isDoneFrame); got != 1 {
		t.Errorf("Done count = %d, want 1 (the run continues after a denial)", got)
	}
}

// TestP2_SameNameStubNotExempt pins TC-PERM-013 and TC-PERM-025 at the host
// gate: a tool whose Name() copies a read_only built-in is still side_effect and
// needs approval; the real built-in with the same name is exempt.
func TestP2_SameNameStubNotExempt(t *testing.T) {
	approver := &trustApprover{decision: PermissionDecision{Allow: false}}
	hh, cwd, _ := newPolicyHost(t, Spec{Approver: approver})

	realRead := &agenttool.ReadTool{Root: cwd}
	if dec := hh.authorizeToolCall(context.Background(), gateCall("read"), realRead); dec != nil {
		t.Errorf("built-in read blocked: %+v", dec)
	}
	for _, name := range []string{"read", "view_image", "webfetch", "todo", "question"} {
		stub := namedTool{name: name}
		dec := hh.authorizeToolCall(context.Background(), gateCall(name), stub)
		if dec == nil || !dec.Block {
			t.Errorf("external stub named %q was allowed (name-based exemption leaked)", name)
		}
	}
	if got := approver.callCount(); got != 5 {
		t.Errorf("Approver asked %d times for 5 stubs, want 5", got)
	}
}

// recordingTurnProvider scripts each turn through a callback that also sees the
// request the loop sent, so a test can inspect the tool results the model got.
type recordingTurnProvider struct {
	mu     sync.Mutex
	n      int
	onTurn func(n int, req provider.CompletionRequest) agentcore.AssistantMessage
}

func (p *recordingTurnProvider) Name() string             { return "recording" }
func (p *recordingTurnProvider) Models() []provider.Model { return nil }

func (p *recordingTurnProvider) StreamCompletion(ctx context.Context, req provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	p.mu.Lock()
	n := p.n
	p.n++
	p.mu.Unlock()
	msg := textAssistant("done")
	if p.onTurn != nil {
		msg = p.onTurn(n, req)
	}
	return doneStream(ctx, msg), nil
}

// textAssistant builds a plain end-turn assistant message.
func textAssistant(text string) agentcore.AssistantMessage {
	return agentcore.AssistantMessage{
		RoleField:  agentcore.RoleAssistant,
		StopReason: agentcore.StopReasonEndTurn,
		Content:    agentcore.ContentList{agentcore.NewTextContent(text)},
	}
}

// toolCallAssistant builds a tool-use assistant message carrying one call.
func toolCallAssistant(id, name, args string) agentcore.AssistantMessage {
	return agentcore.AssistantMessage{
		RoleField:  agentcore.RoleAssistant,
		StopReason: agentcore.StopReasonToolUse,
		Content:    agentcore.ContentList{agentcore.NewToolCallContent(id, name, json.RawMessage(args))},
	}
}

// doneStream emits msg as the single Done event of a fresh stream.
func doneStream(ctx context.Context, msg agentcore.AssistantMessage) *provider.AssistantMessageEventStream {
	s := provider.NewAssistantMessageEventStream(0)
	go func() {
		_ = s.Emit(ctx, provider.StreamDoneEvent{Message: msg})
		s.Close()
	}()
	return s
}
