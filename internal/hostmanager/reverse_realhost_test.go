// This file holds the live-host reverse-request tests (spec-host-standard-
// interface §4.7, TC-PERM-004, TC-PERM-005, TC-PERM-022): the manager's
// Approver driven end to end through a *real* agenthost permission gate, a real
// run and a loopback model endpoint.
//
// These tests prove the wiring only a real host can show: the permission gate
// asks the manager's Approver with the final call arguments, the manager's
// approval lets the side-effect tool execute, an operator deny blocks it with
// agenthost's "permission denied by the operator" text, and a request that could
// not reach a client blocks the tool with the actionable guidance of
// TC-PERM-022 — read back from the wire turn.end result the model actually sees.
package hostmanager

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/provider"
)

const (
	gateProviderName = "gateintegration"
	gateModelID      = "gate-model"
	gateToolName     = "gate_write"
)

// gateTool is a minimal side-effect tool. It is an external type with no Safety
// method, so toolsafety classifies it as side_effect (§3.3 item 3) and the
// permission gate consults the Approver before it runs.
type gateTool struct {
	calls atomic.Int64
}

func (g *gateTool) Name() string        { return gateToolName }
func (g *gateTool) Description() string { return "test side-effect tool" }
func (g *gateTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"},"description":{"type":"string"}},"required":["description"]}`)
}
func (g *gateTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionParallel
}
func (g *gateTool) Execute(_ context.Context, _ string, _ json.RawMessage, _ agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	g.calls.Add(1)
	return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent("the tool ran")}}, nil
}

// gateLLM is a loopback OpenAI-compatible endpoint that answers the first chat
// request with a tool call for toolName (with toolArgs) and every request that
// already carries a tool result with plain text, so one prompt drives exactly one
// tool call and then a clean finish.
type gateLLM struct {
	srv      *httptest.Server
	toolName string
	toolArgs string

	mu    sync.Mutex
	chats int
}

// newGateLLM builds the default loopback model: one call of the side-effect
// gateTool.
func newGateLLM(t *testing.T) *gateLLM {
	t.Helper()
	return newGateLLMFor(t, gateToolName, `{"path":"out.txt","description":"gate test"}`)
}

// newGateLLMFor builds a loopback model that emits one tool call with the given
// name and JSON arguments, then plain text once the tool result comes back.
func newGateLLMFor(t *testing.T, toolName, toolArgs string) *gateLLM {
	t.Helper()
	l := &gateLLM{toolName: toolName, toolArgs: toolArgs}
	l.srv = httptest.NewServer(http.HandlerFunc(l.serve))
	t.Cleanup(l.srv.Close)
	return l
}

func (l *gateLLM) baseURL() string { return l.srv.URL + "/v1" }

func (l *gateLLM) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/models") {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]string{{"id": gateModelID}},
		})
		return
	}
	body, _ := io.ReadAll(r.Body)
	var req struct {
		Messages []struct {
			Role string `json:"role"`
		} `json:"messages"`
	}
	_ = json.Unmarshal(body, &req)
	answered := false
	if n := len(req.Messages); n > 0 {
		answered = req.Messages[n-1].Role == "tool"
	}

	l.mu.Lock()
	l.chats++
	n := l.chats
	l.mu.Unlock()

	w.Header().Set("Content-Type", "text/event-stream")
	flusher, _ := w.(http.Flusher)
	if !answered {
		fmt.Fprintf(w, "data: {\"id\":\"chatcmpl-%d\",\"model\":%q,\"choices\":[{\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"call-1\",\"type\":\"function\",\"function\":{\"name\":%q,\"arguments\":%q}}]}}]}\n\n",
			n, gateModelID, l.toolName, l.toolArgs)
		fmt.Fprintf(w, "data: {\"id\":\"chatcmpl-%d\",\"model\":%q,\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n", n, gateModelID)
		fmt.Fprint(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		return
	}
	fmt.Fprintf(w, "data: {\"id\":\"chatcmpl-%d\",\"model\":%q,\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":\"all done\"}}]}\n\n", n, gateModelID)
	fmt.Fprintf(w, "data: {\"id\":\"chatcmpl-%d\",\"model\":%q,\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n", n, gateModelID)
	fmt.Fprint(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
}

// gateFactory assembles real agenthosts whose tool set is the single gateTool
// (or the explicit tools list the ask e2e supplies), with the manager's Approver
// and Prompter wired the way the production factory wires them.
type gateFactory struct {
	baseURL string
	tool    *gateTool
	// tools replaces the default single gateTool list when non-empty.
	tools []agentcore.AgentTool
}

func (g *gateFactory) NewSession(_ context.Context, cfg SessionConfig) (agenthost.Host, error) {
	tools := g.tools
	if len(tools) == 0 {
		tools = []agentcore.AgentTool{g.tool}
	}
	spec := agenthost.Spec{
		Model:             gateModelID,
		ProviderName:      gateProviderName,
		Provider:          provider.NewOpenAICompatibleProvider(g.baseURL, nil),
		BaseURL:           g.baseURL,
		APIKey:            "test-key",
		Cwd:               cfg.Cwd,
		Approve:           cfg.Approve,
		Trust:             cfg.Trust,
		Approver:          cfg.Approver,
		DenySideEffects:   cfg.DenySideEffects,
		PermissionTimeout: cfg.PermissionTimeout,
		AskTimeout:        cfg.AskTimeout,
		OnSnapshotChanged: cfg.OnSnapshotChanged,
		Tools:             tools,
		NoPromptTemplates: true,
	}
	if cfg.Resume {
		spec.ResumeID = cfg.SessionID
	} else {
		spec.SessionID = cfg.SessionID
	}
	return agenthost.New(spec, cfg.Prompter)
}

// newGateFixture wires a manager to the real gate factory, a private PIGO_HOME
// and the wall clock (the real host runs real goroutines and timers).
func newGateFixture(t *testing.T) (*fixture, *gateTool, *gateLLM) {
	t.Helper()
	return newGateFixtureWith(t, newGateLLM(t), nil)
}

// newGateFixtureWith is newGateFixture with a caller-supplied loopback model and
// tool set: a non-empty tools list replaces the default single side-effect gate
// tool, which is how the question-tool e2e runs the real read_only question
// tool.
func newGateFixtureWith(t *testing.T, llm *gateLLM, tools []agentcore.AgentTool) (*fixture, *gateTool, *gateLLM) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("PIGO_HOME", home)

	presets := []provider.PresetModel{{ID: gateModelID, DisplayName: gateModelID}}
	if err := provider.RegisterCustomProvider(provider.ProviderSpec{
		Name:           gateProviderName,
		Protocol:       provider.ProtocolOpenAI,
		DefaultBaseURL: "http://127.0.0.1:1/v1",
	}, presets, "test-key"); err != nil {
		t.Fatalf("RegisterCustomProvider: %v", err)
	}
	t.Cleanup(func() { provider.UnregisterCustomProvider(gateProviderName) })

	tool := &gateTool{}
	factory := &gateFactory{baseURL: llm.baseURL(), tool: tool, tools: tools}
	f := newFixture(t, func(c *Config) {
		c.SessionsDir = filepath.Join(home, "sessions")
		c.Factory = factory
		c.Clock = systemClock{}
		// Untrusted directory: the gate must consult the Approver, never a
		// pre-seeded session trust.
		c.Approve = false
		c.SessionCloseGrace = 15 * time.Second
		c.Diagf = func(format string, args ...any) { t.Logf("hostmanager diag: "+format, args...) }
	})
	return f, tool, llm
}

// toolResultText concatenates the text blocks of every tool result carried by the
// turn.end frames of a frame list: this is what the model reads back.
func toolResultText(t *testing.T, frames []OutFrame) string {
	t.Helper()
	var b strings.Builder
	for _, fr := range frames {
		if fr.Event == nil || fr.Event.Type != hostapi.EventTypeTurnEnd {
			continue
		}
		var data hostapi.WireTurnEndData
		eventData(t, fr.Event, &data)
		for _, res := range data.Results {
			for _, c := range res.Content {
				if c.Type == agentcore.ContentTypeText {
					b.WriteString(c.Text)
					b.WriteString("\n")
				}
			}
		}
	}
	return b.String()
}

// TestRealGatePermissionRequestRunsTheTool is TC-PERM-004 end to end: a real
// agenthost running a side-effect tool asks the manager's Approver, the manager
// routes the request as one permission.request on the owner lease's control
// stream, the operator's allow lets the tool execute, and the run finishes
// cleanly.
func TestRealGatePermissionRequestRunsTheTool(t *testing.T) {
	f, tool, _ := newGateFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	sub, ok := f.m.Subscription(created.SubscriptionID)
	if !ok {
		t.Fatal("create returned no live subscription")
	}

	if _, err := f.call(lease, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: id, Text: "write the file", ClientPromptID: "gate-allow",
	}); err != nil {
		t.Fatalf("prompt: %v", err)
	}

	frame := nextRequestFrame(t, sub)
	if frame.Method != hostapi.MethodPermissionRequest {
		t.Fatalf("reverse request method = %q, want %q", frame.Method, hostapi.MethodPermissionRequest)
	}
	var params hostapi.WirePermissionRequest
	if err := json.Unmarshal(frame.Params, &params); err != nil {
		t.Fatalf("permission params %s: %v", frame.Params, err)
	}
	if params.SessionID != id || params.ToolName != gateToolName || params.CallID == "" {
		t.Fatalf("permission params = %+v, want the gate tool call of session %s", params, id)
	}
	if params.Summary == "" || !strings.Contains(params.Summary, "description") {
		t.Fatalf("permission summary = %q, want the trust.ToolCallSummary preview of the final arguments", params.Summary)
	}
	if got := tool.calls.Load(); got != 0 {
		t.Fatalf("the gated tool ran %d time(s) before the answer", got)
	}

	if !respondPermission(t, f, lease, frame, true, false) {
		t.Fatal("the owner's allow answer was not accepted")
	}
	frames := collectUntilDone(t, sub, 20*time.Second)
	if got := tool.calls.Load(); got != 1 {
		t.Fatalf("the gated tool ran %d time(s) after the allow, want 1", got)
	}
	if text := toolResultText(t, frames); !strings.Contains(text, "the tool ran") {
		t.Fatalf("tool result text = %q, want the tool's own output", text)
	}
}

// TestRealGateOperatorDenyBlocksTheTool is the real-gate half of TC-PERM-005: an
// operator deny blocks the side-effect tool and the model-visible result carries
// agenthost's "permission denied by the operator" wording.
func TestRealGateOperatorDenyBlocksTheTool(t *testing.T) {
	f, tool, _ := newGateFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	sub, _ := f.m.Subscription(created.SubscriptionID)

	if _, err := f.call(lease, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: id, Text: "write the file", ClientPromptID: "gate-deny",
	}); err != nil {
		t.Fatalf("prompt: %v", err)
	}
	frame := nextRequestFrame(t, sub)
	if !respondPermission(t, f, lease, frame, false, false) {
		t.Fatal("the owner's deny answer was not accepted")
	}
	frames := collectUntilDone(t, sub, 20*time.Second)
	if got := tool.calls.Load(); got != 0 {
		t.Fatalf("the gated tool ran %d time(s) after the deny, want 0", got)
	}
	text := toolResultText(t, frames)
	if !strings.Contains(text, "permission denied by the operator") {
		t.Fatalf("tool result text = %q, want agenthost's operator-deny wording", text)
	}
}

// TestRealGateUnreachableClientBlocksWithGuidance is TC-PERM-022 end to end: a
// side-effect tool call in a session whose owner has no control subscription is
// blocked by the real gate, and the text the model receives names the actionable
// ways out without a token, a path outside the session cwd, or a stack trace.
func TestRealGateUnreachableClientBlocksWithGuidance(t *testing.T) {
	f, tool, _ := newGateFixture(t)
	lease := f.localLease()
	// subscribe=false: the owner exists but has no control stream, so the
	// permission request cannot be delivered at all. No subscription is opened
	// afterwards either, because one would legitimately receive the request.
	created, err := createWith(f, lease, hostapi.WireSessionCreateParams{Subscribe: ptrBool(false)})
	if err != nil {
		t.Fatalf("create with subscribe=false: %v", err)
	}
	id := created.Session.ID

	if _, err := f.call(lease, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: id, Text: "write the file", ClientPromptID: "gate-unreachable",
	}); err != nil {
		t.Fatalf("prompt: %v", err)
	}

	// The blocked tool result reaches the history shadow the model reads back.
	var text string
	waitFor(t, func() bool {
		page := historyResult(t, f, lease, hostapi.WireSessionHistoryParams{SessionID: id, LimitMessages: 100})
		text = joinedMessageText(page.Messages)
		return strings.Contains(text, "blocked")
	})
	if got := tool.calls.Load(); got != 0 {
		t.Fatalf("the gated tool ran %d time(s) without any way to approve it, want 0", got)
	}
	for _, want := range []string{"trust this project with /trust", "--approve", "TUI"} {
		if !strings.Contains(text, want) {
			t.Fatalf("blocked tool result = %q, want the actionable guidance %q", text, want)
		}
	}
	for _, bad := range []string{"goroutine", ".go:", "token=", "Bearer"} {
		if strings.Contains(text, bad) {
			t.Fatalf("blocked tool result = %q, leaks %q", text, bad)
		}
	}
}

// TestRealQuestionToolAskRequestRoundTrip is TC-ASK-001 end to end: a real
// agenthost running the real question tool asks the manager's Prompter, the
// manager routes the ask as one ask.request on the owner lease's control stream,
// the operator's answers travel back through ResolveResponse, and the question
// tool's result — carrying the answer — appears in the turn.end tool results of
// the event stream.
func TestRealQuestionToolAskRequestRoundTrip(t *testing.T) {
	const questionArgs = `{"questions":[{"question":"which envs?","options":["prod","staging"],"multi_select":true}]}`
	llm := newGateLLMFor(t, "question", questionArgs)
	f, _, _ := newGateFixtureWith(t, llm, []agentcore.AgentTool{&agenttool.QuestionTool{}})
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	sub, ok := f.m.Subscription(created.SubscriptionID)
	if !ok {
		t.Fatal("create returned no live subscription")
	}

	if _, err := f.call(lease, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: id, Text: "ask me", ClientPromptID: "ask-e2e",
	}); err != nil {
		t.Fatalf("prompt: %v", err)
	}

	frame := nextRequestFrame(t, sub)
	if frame.Method != hostapi.MethodAskRequest {
		t.Fatalf("reverse request method = %q, want %q", frame.Method, hostapi.MethodAskRequest)
	}
	var params hostapi.WireAskRequest
	if err := json.Unmarshal(frame.Params, &params); err != nil {
		t.Fatalf("ask params %s: %v", frame.Params, err)
	}
	if params.SessionID != id || params.RequestID == "" || len(params.Questions) != 1 {
		t.Fatalf("ask params = %+v, want one question for session %s", params, id)
	}
	if q := params.Questions[0]; q.Question != "which envs?" || !q.Multi || len(q.Options) != 2 {
		t.Fatalf("ask question = %+v, want the question tool's question, options and multi flag", q)
	}

	answer := json.RawMessage(`{"answers":[{"selected":["prod"],"text":""}]}`)
	if !respondAsk(t, f, lease, frame, answer) {
		t.Fatal("the owner's answer was not accepted")
	}
	frames := collectUntilDone(t, sub, 20*time.Second)
	text := toolResultText(t, frames)
	if !strings.Contains(text, "The user answered") || !strings.Contains(text, "prod") || !strings.Contains(text, "which envs?") {
		t.Fatalf("tool result text = %q, want the question tool's rendered answer and question", text)
	}
}
