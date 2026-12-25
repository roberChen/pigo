package acp

// This file implements the real end-to-end ACP session the A1 spec asks for
// (spec-acp-osc §7 A1 item 8): the real agenthost host (agenthost.NewContext on
// top of the real run loop, event stream, permission gate and session store)
// driven through the real acp.Server over real pipes, with only the provider
// replaced by an in-process scripted fake. No network, no real user state.
//
// Covered: session/new → session/prompt → streamed text → side-effect tool call
// → session/request_permission (allow_once) → tool execution → next turn →
// Done/end_turn → session file written (schema v3) → a second prompt whose
// permission is answered allow_always → a third prompt that needs no permission
// (host session-wide grant, no trust.json written) → a cancelled run.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/provider"
	sessionstore "github.com/roberChen/pigo/internal/session"
	"github.com/roberChen/pigo/internal/trust"
)

// e2eTurn is one scripted assistant turn of the fake provider.
type e2eTurn struct {
	text    string
	toolID  string
	tool    string
	args    string
	blockOn bool // stream the text, then wait until the run context is cancelled
}

// e2eProvider is a real provider.Provider that replays the script in order.
type e2eProvider struct {
	mu    sync.Mutex
	turns []e2eTurn
	calls int
}

func (p *e2eProvider) Name() string { return "faux" }

func (p *e2eProvider) Models() []provider.Model {
	return []provider.Model{{Provider: "faux", ID: "faux-model", ContextWindow: 200000}}
}

func (p *e2eProvider) next() e2eTurn {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.calls < len(p.turns) {
		t := p.turns[p.calls]
		p.calls++
		return t
	}
	p.calls++
	return e2eTurn{text: "done"}
}

func (p *e2eProvider) StreamCompletion(ctx context.Context, _ provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	turn := p.next()
	s := provider.NewAssistantMessageEventStream(0)
	go func() {
		partial := agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant}
		if err := s.Emit(ctx, provider.StreamStartEvent{Partial: partial}); err != nil {
			s.SetError(err)
			s.Close()
			return
		}
		if turn.tool != "" {
			withCall := partial
			if turn.text != "" {
				withText := partial
				withText.Content = agentcore.ContentList{agentcore.NewTextContent(turn.text)}
				if err := s.Emit(ctx, provider.StreamTextEvent{Partial: withText}); err != nil {
					s.SetError(err)
					s.Close()
					return
				}
				withCall.Content = agentcore.ContentList{agentcore.NewTextContent(turn.text)}
			}
			withCall.Content = append(withCall.Content, agentcore.NewToolCallContent(turn.toolID, turn.tool, json.RawMessage(turn.args)))
			if err := s.Emit(ctx, provider.StreamToolCallEvent{Partial: withCall}); err != nil {
				s.SetError(err)
				s.Close()
				return
			}
			final := withCall
			final.StopReason = agentcore.StopReasonToolUse
			_ = s.Emit(ctx, provider.StreamDoneEvent{Message: final})
			s.Close()
			return
		}
		withText := partial
		withText.Content = agentcore.ContentList{agentcore.NewTextContent(turn.text)}
		if err := s.Emit(ctx, provider.StreamTextEvent{Partial: withText}); err != nil {
			s.SetError(err)
			s.Close()
			return
		}
		if turn.blockOn {
			// Hold the stream open until the run is cancelled: the cancel path
			// under test.
			<-ctx.Done()
			s.Close()
			return
		}
		final := withText
		final.StopReason = agentcore.StopReasonEndTurn
		_ = s.Emit(ctx, provider.StreamDoneEvent{Message: final})
		s.Close()
	}()
	return s, nil
}

// e2eWriteArgs builds write-tool arguments with an absolute path inside cwd.
func e2eWriteArgs(name, content string) string {
	raw, _ := json.Marshal(map[string]string{
		"path":        name,
		"content":     content,
		"description": "write " + name,
	})
	return string(raw)
}

// TestA1RealHostEndToEndSession drives the full A1 pipeline over a real host.
func TestA1RealHostEndToEndSession(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PIGO_HOME", home)
	project := t.TempDir()

	sessionsDir := filepath.Join(home, "sessions")
	store, err := sessionstore.NewStore(sessionsDir)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	trustMgr, err := trust.NewManager(filepath.Join(home, "trust.json"))
	if err != nil {
		t.Fatalf("trust.NewManager: %v", err)
	}

	prov := &e2eProvider{turns: []e2eTurn{
		{text: "Working on it.", toolID: "call-1", tool: "write", args: e2eWriteArgs("one.txt", "first")},
		{text: "First write done."},
		{toolID: "call-2", tool: "write", args: e2eWriteArgs("two.txt", "second")},
		{text: "Second write done."},
		{toolID: "call-3", tool: "write", args: e2eWriteArgs("three.txt", "third")},
		{text: "Third write done."},
		{toolID: "call-q", tool: "question", args: `{"questions":[{"question":"Which color?","options":["red","blue"]}]}`},
		{text: "You chose blue."},
		{text: "Still working…", blockOn: true},
	}}

	factory := factoryFunc(func(ctx context.Context, req HostRequest) (agenthost.Host, error) {
		spec := agenthost.Spec{
			Model:             "faux-model",
			ProviderName:      "faux",
			Provider:          prov,
			Tools:             []agentcore.AgentTool{&agenttool.WriteTool{Root: req.Cwd}, &agenttool.QuestionTool{}},
			SysPrompt:         "You are a test agent.",
			Cwd:               req.Cwd,
			SessionID:         req.SessionID,
			Approver:          req.Approver,
			PermissionTimeout: -1,
			AskTimeout:        -1,
			DenySideEffects:   req.ReadOnly,
			SessionStore:      store,
			Trust:             trustMgr,
		}
		return agenthost.NewContext(ctx, spec, req.Prompter)
	})

	p := startPeer(t, factory, func(o *Options) { o.Store = store })
	p.initialize(map[string]any{"elicitation": map[string]any{"form": map[string]any{}}})
	id, _ := newTestSession(t, p, project)

	// --- prompt 1: text → tool call → permission (allow_once) → end_turn -----
	ch := p.callAsync2(MethodSessionPrompt, promptText(id, "please write one.txt"))
	var sawText, sawToolCall, sawToolDone bool
	perm := waitServerRequestMatching(t, p, MethodSessionRequestPermission)
	var permParams RequestPermissionRequest
	if err := json.Unmarshal(perm.Params, &permParams); err != nil {
		t.Fatalf("decode permission params: %v", err)
	}
	if permParams.SessionID != id {
		t.Errorf("permission sessionId = %q, want %q", permParams.SessionID, id)
	}
	if len(permParams.Options) != 3 || permParams.Options[0].OptionID != OptionIDAllowOnce {
		t.Errorf("permission options = %+v, want the fixed three", permParams.Options)
	}
	p.respond(perm.ID, map[string]any{"outcome": map[string]any{"outcome": OutcomeSelected, "optionId": OptionIDAllowOnce}})

	deadline := time.After(15 * time.Second)
	for !(sawText && sawToolCall && sawToolDone) {
		select {
		case m := <-p.notes:
			if m.Method != MethodSessionUpdate {
				continue
			}
			var params struct {
				Update map[string]any `json:"update"`
			}
			if err := json.Unmarshal(m.Params, &params); err != nil {
				t.Fatalf("bad update: %v", err)
			}
			switch params.Update["sessionUpdate"] {
			case UpdateAgentMessageChunk:
				if c, ok := params.Update["content"].(map[string]any); ok && c["text"] == "Working on it." {
					sawText = true
				}
			case UpdateToolCall:
				if params.Update["toolCallId"] == "call-1" {
					sawToolCall = true
				}
			case UpdateToolCallUpdate:
				if params.Update["toolCallId"] == "call-1" && params.Update["status"] == ToolStatusCompleted {
					sawToolDone = true
				}
			}
		case <-deadline:
			t.Fatalf("timed out waiting for the streamed turn (text=%v toolCall=%v toolDone=%v)", sawText, sawToolCall, sawToolDone)
		}
	}
	resp := waitPromptResponse(t, ch, 20*time.Second)
	mustResult(t, resp)
	if got := resp.stopReason(t); got != StopReasonEndTurn {
		t.Fatalf("prompt 1 stopReason = %q, want end_turn", got)
	}
	if data, err := os.ReadFile(filepath.Join(project, "one.txt")); err != nil || string(data) != "first" {
		t.Fatalf("one.txt = %q (err %v), want 'first'", data, err)
	}

	// The session file is on disk under the id the client was given, schema v3.
	hdr, entries, err := store.LoadEntries(id)
	if err != nil {
		t.Fatalf("the ACP session was not persisted under %q: %v", id, err)
	}
	if hdr.Version != sessionstore.SchemaVersion || sessionstore.SchemaVersion != 3 {
		t.Errorf("session header version = %d, want schema v3", hdr.Version)
	}
	if hdr.ID != id {
		t.Errorf("session header ID = %q, want %q", hdr.ID, id)
	}
	if hdr.Cwd != project {
		t.Errorf("session header Cwd = %q, want %q", hdr.Cwd, project)
	}
	if len(entries) == 0 {
		t.Errorf("the session transcript is empty")
	}
	raw, err := os.ReadFile(filepath.Join(sessionsDir, id+".jsonl"))
	if err != nil {
		t.Fatalf("read session file: %v", err)
	}
	firstLine := strings.SplitN(string(raw), "\n", 2)[0]
	var fileHeader struct {
		Version int    `json:"version"`
		ID      string `json:"id"`
	}
	if err := json.Unmarshal([]byte(firstLine), &fileHeader); err != nil {
		t.Fatalf("session file header is not JSON: %v (%s)", err, firstLine)
	}
	if fileHeader.Version != 3 || fileHeader.ID != id {
		t.Errorf("session file header = %+v, want version 3 and id %q", fileHeader, id)
	}

	// --- prompt 2: permission answered allow_always -------------------------
	ch = p.callAsync2(MethodSessionPrompt, promptText(id, "write two.txt"))
	perm2 := waitServerRequestMatching(t, p, MethodSessionRequestPermission)
	p.respond(perm2.ID, map[string]any{"outcome": map[string]any{"outcome": OutcomeSelected, "optionId": OptionIDAllowAlways}})
	resp = waitPromptResponse(t, ch, 20*time.Second)
	mustResult(t, resp)
	if got := resp.stopReason(t); got != StopReasonEndTurn {
		t.Fatalf("prompt 2 stopReason = %q, want end_turn", got)
	}
	if data, err := os.ReadFile(filepath.Join(project, "two.txt")); err != nil || string(data) != "second" {
		t.Fatalf("two.txt = %q (err %v), want 'second'", data, err)
	}
	// allow_always is session-wide and must never be persisted to trust.json.
	if _, err := os.Stat(filepath.Join(home, "trust.json")); !os.IsNotExist(err) {
		t.Errorf("allow_always wrote trust.json (stat err = %v); it must stay session-scoped", err)
	}

	// --- prompt 3: the session-wide grant means no permission prompt --------
	ch = p.callAsync2(MethodSessionPrompt, promptText(id, "write three.txt"))
	select {
	case m := <-p.reqs:
		t.Fatalf("a permission request was sent after allow_always: %s", m.Params)
	case <-time.After(200 * time.Millisecond):
	}
	resp = waitPromptResponse(t, ch, 20*time.Second)
	mustResult(t, resp)
	if got := resp.stopReason(t); got != StopReasonEndTurn {
		t.Fatalf("prompt 3 stopReason = %q, want end_turn", got)
	}
	if data, err := os.ReadFile(filepath.Join(project, "three.txt")); err != nil || string(data) != "third" {
		t.Fatalf("three.txt = %q (err %v), want 'third'", data, err)
	}

	// --- prompt 4: the question tool over elicitation/create -----------------
	ch = p.callAsync2(MethodSessionPrompt, promptText(id, "ask me a question"))
	elic := waitServerRequestMatching(t, p, MethodElicitationCreate)
	var elicParams CreateElicitationRequest
	if err := json.Unmarshal(elic.Params, &elicParams); err != nil {
		t.Fatalf("decode elicitation params: %v", err)
	}
	if elicParams.SessionID != id {
		t.Errorf("elicitation sessionId = %q, want %q", elicParams.SessionID, id)
	}
	if elicParams.Mode != ElicitationModeForm {
		t.Errorf("elicitation mode = %q, want %q", elicParams.Mode, ElicitationModeForm)
	}
	if !strings.Contains(elicParams.Message, "Which color?") {
		t.Errorf("elicitation message = %q, want it to carry the question text", elicParams.Message)
	}
	q1, ok := elicParams.RequestedSchema.Properties["q1"]
	if !ok {
		t.Fatalf("elicitation schema has no q1 property: %+v", elicParams.RequestedSchema)
	}
	if len(q1.Enum) != 2 || q1.Enum[0] != "red" || q1.Enum[1] != "blue" {
		t.Errorf("q1 enum = %v, want the offered options", q1.Enum)
	}
	if _, ok := elicParams.RequestedSchema.Properties["q1_text"]; !ok {
		t.Errorf("elicitation schema has no q1_text free-text field: %+v", elicParams.RequestedSchema.Properties)
	}
	p.respond(elic.ID, map[string]any{"action": ElicitationActionAccept, "content": map[string]any{"q1": "blue"}})
	resp = waitPromptResponse(t, ch, 20*time.Second)
	mustResult(t, resp)
	if got := resp.stopReason(t); got != StopReasonEndTurn {
		t.Fatalf("question prompt stopReason = %q, want end_turn", got)
	}
	// The answer reached the model: the question tool's result carries it.
	var sawQuestionCard, sawAnswer bool
	for {
		u, ok := nextUpdateWithin(p, 80*time.Millisecond)
		if !ok {
			break
		}
		cid, _ := u["toolCallId"].(string)
		if cid != "call-q" {
			continue
		}
		switch u["sessionUpdate"] {
		case UpdateToolCall:
			sawQuestionCard = true
		case UpdateToolCallUpdate:
			if strings.Contains(fmt.Sprint(u["content"]), "blue") {
				sawAnswer = true
			}
		}
	}
	if !sawQuestionCard {
		t.Errorf("no tool_call card was announced for the question call")
	}
	if !sawAnswer {
		t.Errorf("no tool_call_update carried the answer 'blue' back to the client")
	}

	// --- prompt 4: cancel a streaming run ------------------------------------
	ch = p.callAsync2(MethodSessionPrompt, promptText(id, "now stall"))
	// Wait until the run has started streaming.
	waitFor(t, "the stalled run to stream", func() bool {
		for {
			select {
			case m := <-p.notes:
				if m.Method == MethodSessionUpdate && strings.Contains(string(m.Params), "Still working") {
					return true
				}
			default:
				return false
			}
		}
	})
	p.notify(MethodSessionCancel, map[string]any{"sessionId": id})
	resp = waitPromptResponse(t, ch, 20*time.Second)
	mustResult(t, resp)
	if got := resp.stopReason(t); got != StopReasonCancelled {
		t.Fatalf("prompt 4 stopReason = %q, want cancelled", got)
	}

	// The session is still usable after the cancel: close it cleanly.
	mustResult(t, p.call(MethodSessionClose, map[string]any{"sessionId": id}))
}

// waitServerRequestMatching waits for a server-initiated request with the given
// method, ignoring any extra session/update notes that arrived in between.
func waitServerRequestMatching(t *testing.T, p *testPeer, method string) rpcMsg {
	t.Helper()
	deadline := time.After(15 * time.Second)
	for {
		select {
		case m := <-p.reqs:
			if m.Method == method {
				return m
			}
			t.Fatalf("unexpected server request %q, want %q", m.Method, method)
		case <-deadline:
			t.Fatalf("timed out waiting for the server request %s", method)
			return rpcMsg{}
		}
	}
}

// waitPromptResponse waits for a prompt response without failing the test on a
// timeout (the caller reports it).
func waitPromptResponse(t *testing.T, ch <-chan rpcMsg, timeout time.Duration) rpcMsg {
	t.Helper()
	select {
	case m := <-ch:
		return m
	case <-time.After(timeout):
		t.Fatalf("timed out waiting for the session/prompt response")
		return rpcMsg{}
	}
}
