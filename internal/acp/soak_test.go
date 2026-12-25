package acp

// This file implements the env-gated in-process soak for the ACP server
// (spec-acp-osc §7/§8.1, A1+A2): the real agenthost host (agenthost.NewContext
// on top of the real run loop, event stream, permission gate, question tool
// and JSONL session store) driven through the real acp.Server over io.Pipe,
// with only the provider replaced by an in-process deterministic fake. No
// network, no real user state and no real terminal.
//
// It complements the single-shot ACP tests and the real-host e2e by cycling
// whole connections and sessions until PIGO_SOAK_DURATION elapses under
// -race: text/thinking streaming, side-effect permission flows
// (allow_once/allow_always/reject/cancelled), elicitation question flows and
// capability gating, FIFO queued prompts and session/cancel, mode/config
// transitions (including plan mode denying side effects), persisted
// load/replay/resume, session/list pagination and title/delete, read-only
// sessions, and protocol error recovery. Every scenario owns its peer (and
// stops it through an explicit defer), closes/deletes its sessions and asserts
// that no goroutine or interaction is left behind.
//
// It is skipped unless PIGO_SOAK=1. PIGO_SOAK_DURATION bounds the run (Go
// duration, default 30s) and PIGO_SOAK_SEED picks the deterministic scenario
// order after the first full round (default 1).

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/provider"
	sessionstore "github.com/roberChen/pigo/internal/session"
	"github.com/roberChen/pigo/internal/trust"
)

// acpSoakGate reads the soak knobs and skips the test unless PIGO_SOAK is set.
func acpSoakGate(t *testing.T) (time.Duration, int64) {
	t.Helper()
	if os.Getenv("PIGO_SOAK") == "" {
		t.Skip("soak test: set PIGO_SOAK=1 (optional PIGO_SOAK_DURATION, PIGO_SOAK_SEED)")
	}
	duration := 30 * time.Second
	if v := os.Getenv("PIGO_SOAK_DURATION"); v != "" {
		parsed, err := time.ParseDuration(v)
		if err != nil || parsed <= 0 {
			t.Fatalf("PIGO_SOAK_DURATION %q: want a positive Go duration", v)
		}
		duration = parsed
	}
	var seed int64 = 1
	if v := os.Getenv("PIGO_SOAK_SEED"); v != "" {
		parsed, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			t.Fatalf("PIGO_SOAK_SEED %q: %v", v, err)
		}
		seed = parsed
	}
	return duration, seed
}

// ---------------------------------------------------------------------------
// deterministic provider
// ---------------------------------------------------------------------------

// acpSoakProvider is a real provider.Provider whose script is selected from the
// last user prompt, so queued, resumed and concurrent sessions can all share it:
//
//	[thinking] <x>  thinking chunk + text reply
//	[write] <name>  write tool call (then text after the tool result)
//	[question] <x>  question tool call (then text after the tool result)
//	[hold] <x>      emit text then hold until ctx cancel or releaseHold()
//	[sync] <x>      notify the test on started, then answer with text
//	anything else   text reply
type acpSoakProvider struct {
	mu      sync.Mutex
	hold    chan struct{}
	started chan string

	calls     atomic.Int64
	toolCalls atomic.Int64
}

func newACPSoakProvider() *acpSoakProvider {
	return &acpSoakProvider{started: make(chan string, 64)}
}

func (p *acpSoakProvider) Name() string { return "acp-soak" }

func (p *acpSoakProvider) Models() []provider.Model {
	return []provider.Model{{
		Provider:         "acp-soak",
		ID:               "soak-model",
		DisplayName:      "soak-model",
		ContextWindow:    200000,
		SupportsThinking: true,
		SupportsTools:    true,
	}}
}

func (p *acpSoakProvider) setHold() {
	p.mu.Lock()
	p.hold = make(chan struct{})
	p.mu.Unlock()
}

func (p *acpSoakProvider) currentHold() <-chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.hold == nil {
		return nil
	}
	return p.hold
}

func (p *acpSoakProvider) releaseHold() {
	p.mu.Lock()
	ch := p.hold
	p.hold = nil
	p.mu.Unlock()
	if ch != nil {
		close(ch)
	}
}

func (p *acpSoakProvider) StreamCompletion(ctx context.Context, req provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	p.calls.Add(1)
	prompt := acpSoakLastUserPrompt(req.Context.Messages)
	afterTool := acpSoakLastIsToolResult(req.Context.Messages)
	s := provider.NewAssistantMessageEventStream(0)
	go func() {
		defer s.Close()
		p.serve(ctx, s, prompt, afterTool)
	}()
	return s, nil
}

func (p *acpSoakProvider) serve(ctx context.Context, s *provider.AssistantMessageEventStream, prompt string, afterTool bool) {
	if strings.HasPrefix(prompt, "[sync]") || strings.HasPrefix(prompt, "[hold]") {
		select {
		case p.started <- prompt:
		case <-ctx.Done():
			return
		}
	}

	base := agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant}
	if err := s.Emit(ctx, provider.StreamStartEvent{Partial: base}); err != nil {
		s.SetError(err)
		return
	}

	switch {
	case strings.Contains(prompt, "[write]"):
		if afterTool {
			p.emitTextDone(ctx, s, base, "acp soak write finished")
			return
		}
		name := acpSoakPromptArg(prompt)
		id := fmt.Sprintf("soak-write-%d", p.toolCalls.Add(1))
		args, _ := json.Marshal(map[string]string{
			"path":        name,
			"content":     "soak content for " + name,
			"description": "soak write " + name,
		})
		p.emitToolUse(ctx, s, base, id, "write", args)
	case strings.Contains(prompt, "[question]"):
		if afterTool {
			p.emitTextDone(ctx, s, base, "acp soak question finished")
			return
		}
		id := fmt.Sprintf("soak-question-%d", p.toolCalls.Add(1))
		args := json.RawMessage(`{"questions":[{"question":"Soak question?","options":["red","blue"]}]}`)
		p.emitToolUse(ctx, s, base, id, "question", args)
	case strings.Contains(prompt, "[hold]"):
		withText := base
		withText.Content = agentcore.ContentList{agentcore.NewTextContent("Holding a soak turn")}
		if err := s.Emit(ctx, provider.StreamTextEvent{Partial: withText}); err != nil {
			s.SetError(err)
			return
		}
		hold := p.currentHold()
		if hold == nil {
			<-ctx.Done()
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-hold:
		}
		final := withText
		final.StopReason = agentcore.StopReasonEndTurn
		_ = s.Emit(ctx, provider.StreamDoneEvent{Message: final})
	default:
		text := "acp soak reply: " + prompt
		if strings.Contains(prompt, "[thinking]") {
			thought := "thinking about " + strings.TrimSpace(strings.TrimPrefix(prompt, "[thinking]"))
			withThinking := base
			withThinking.Content = agentcore.ContentList{agentcore.NewThinkingContent(thought)}
			if err := s.Emit(ctx, provider.StreamThinkingEvent{Partial: withThinking}); err != nil {
				s.SetError(err)
				return
			}
			final := withThinking
			final.Content = append(agentcore.ContentList(nil), withThinking.Content...)
			final.Content = append(final.Content, agentcore.NewTextContent(text))
			if err := s.Emit(ctx, provider.StreamTextEvent{Partial: final}); err != nil {
				s.SetError(err)
				return
			}
			final.StopReason = agentcore.StopReasonEndTurn
			_ = s.Emit(ctx, provider.StreamDoneEvent{Message: final})
			return
		}
		p.emitTextDone(ctx, s, base, text)
	}
}

func (p *acpSoakProvider) emitTextDone(ctx context.Context, s *provider.AssistantMessageEventStream, base agentcore.AssistantMessage, text string) {
	withText := base
	withText.Content = agentcore.ContentList{agentcore.NewTextContent(text)}
	if err := s.Emit(ctx, provider.StreamTextEvent{Partial: withText}); err != nil {
		s.SetError(err)
		return
	}
	final := withText
	final.StopReason = agentcore.StopReasonEndTurn
	_ = s.Emit(ctx, provider.StreamDoneEvent{Message: final})
}

func (p *acpSoakProvider) emitToolUse(ctx context.Context, s *provider.AssistantMessageEventStream, base agentcore.AssistantMessage, id, name string, args json.RawMessage) {
	withCall := base
	withCall.Content = agentcore.ContentList{agentcore.NewToolCallContent(id, name, args)}
	if err := s.Emit(ctx, provider.StreamToolCallEvent{Partial: withCall}); err != nil {
		s.SetError(err)
		return
	}
	final := withCall
	final.StopReason = agentcore.StopReasonToolUse
	_ = s.Emit(ctx, provider.StreamDoneEvent{Message: final})
}

func acpSoakLastUserPrompt(msgs agentcore.MessageList) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		u, ok := msgs[i].(agentcore.UserMessage)
		if !ok {
			continue
		}
		var b strings.Builder
		for _, c := range u.Content {
			if t, ok := c.(agentcore.TextContent); ok {
				b.WriteString(t.Text)
			}
		}
		if text := strings.TrimSpace(b.String()); text != "" {
			return text
		}
	}
	return ""
}

func acpSoakLastIsToolResult(msgs agentcore.MessageList) bool {
	if len(msgs) == 0 {
		return false
	}
	_, ok := msgs[len(msgs)-1].(agentcore.ToolResultMessage)
	return ok
}

func acpSoakPromptArg(prompt string) string {
	if _, rest, ok := strings.Cut(prompt, "]"); ok {
		if name := strings.TrimSpace(rest); name != "" {
			return name
		}
	}
	return "soak.txt"
}

// ---------------------------------------------------------------------------
// harness
// ---------------------------------------------------------------------------

type acpSoakEnv struct {
	t       *testing.T
	home    string
	project string
	store   *sessionstore.Store
	trust   *trust.Manager
	prov    *acpSoakProvider
	factory HostFactory

	prompts       atomic.Int64
	notifications atomic.Int64
}

func newACPSoakEnv(t *testing.T) *acpSoakEnv {
	t.Helper()
	home := t.TempDir()
	t.Setenv("PIGO_HOME", home)
	project := t.TempDir()

	store, err := sessionstore.NewStore(filepath.Join(home, "sessions"))
	if err != nil {
		t.Fatalf("session store: %v", err)
	}
	trustMgr, err := trust.NewManager(filepath.Join(home, "trust.json"))
	if err != nil {
		t.Fatalf("trust manager: %v", err)
	}
	prov := newACPSoakProvider()
	factory := HostFactory(func(ctx context.Context, req HostRequest) (agenthost.Host, error) {
		spec := agenthost.Spec{
			Model:             "soak-model",
			ProviderName:      "acp-soak",
			Provider:          prov,
			BaseURL:           "https://soak.invalid/v1",
			APIKey:            "soak-key",
			Protocol:          provider.ProtocolOpenAI,
			Tools:             []agentcore.AgentTool{&agenttool.WriteTool{Root: req.Cwd}, &agenttool.QuestionTool{}},
			SysPrompt:         "You are an ACP soak agent.",
			Cwd:               req.Cwd,
			Approver:          req.Approver,
			PermissionTimeout: -1,
			AskTimeout:        -1,
			DenySideEffects:   req.ReadOnly,
			SessionStore:      store,
			Trust:             trustMgr,
		}
		if req.Resume {
			spec.ResumeID = req.SessionID
		} else {
			spec.SessionID = req.SessionID
		}
		return agenthost.NewContext(ctx, spec, req.Prompter)
	})
	return &acpSoakEnv{
		t: t, home: home, project: project, store: store, trust: trustMgr,
		prov: prov, factory: factory,
	}
}

type acpSoakPeer struct {
	*testPeer
	cancel   context.CancelFunc
	served   chan error
	stopOnce sync.Once
}

func (e *acpSoakEnv) newPeer(mutate func(*Options)) *acpSoakPeer {
	e.t.Helper()
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	opts := Options{
		Version:           "soak",
		Factory:           e.factory,
		Store:             e.store,
		CloseGrace:        2 * time.Second,
		PermissionTimeout: -1,
		AskTimeout:        -1,
	}
	if mutate != nil {
		mutate(&opts)
	}
	srv, err := NewServer(opts)
	if err != nil {
		e.t.Fatalf("NewServer: %v", err)
	}
	p := &testPeer{
		t:       e.t,
		server:  srv,
		c2sW:    c2sW,
		s2cR:    s2cR,
		c2sR:    c2sR,
		s2cW:    s2cW,
		pending: make(map[string]chan rpcMsg),
		notes:   make(chan rpcMsg, 1<<15),
		reqs:    make(chan rpcMsg, 64),
		closed:  make(chan struct{}),
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ctx, c2sR, s2cW) }()
	go p.readLoop()
	return &acpSoakPeer{testPeer: p, cancel: cancel, served: served}
}

func (p *acpSoakPeer) stop() {
	p.stopOnce.Do(func() {
		p.cancel()
		_ = p.c2sW.Close()
		_ = p.s2cR.Close()
		select {
		case <-p.closed:
		case <-time.After(8 * time.Second):
			p.t.Errorf("acp soak: peer read loop did not exit")
		}
		select {
		case <-p.served:
		case <-time.After(8 * time.Second):
			p.t.Errorf("acp soak: server did not stop")
		}
	})
}

func (e *acpSoakEnv) withPeer(mutate func(*Options), fn func(*testPeer)) {
	e.t.Helper()
	p := e.newPeer(mutate)
	defer p.stop()
	p.initialize(map[string]any{"elicitation": map[string]any{"form": map[string]any{}}})
	fn(p.testPeer)
}

func (e *acpSoakEnv) newSession(p *testPeer) string {
	e.t.Helper()
	id, _ := newTestSession(e.t, p, e.project)
	return id
}

// soakUpdate is one decoded session/update notification.
type soakUpdate struct {
	sessionID  string
	kind       string
	text       string
	toolCallID string
	raw        string
}

func parseSoakUpdates(t *testing.T, notes []rpcMsg) []soakUpdate {
	t.Helper()
	out := make([]soakUpdate, 0, len(notes))
	for _, m := range notes {
		if m.Method != MethodSessionUpdate {
			continue
		}
		var params struct {
			SessionID string         `json:"sessionId"`
			Update    map[string]any `json:"update"`
		}
		if err := json.Unmarshal(m.Params, &params); err != nil {
			t.Fatalf("bad session/update params: %v (%s)", err, m.Params)
		}
		u := soakUpdate{
			sessionID: params.SessionID,
			raw:       string(m.Params),
		}
		if kind, ok := params.Update["sessionUpdate"].(string); ok {
			u.kind = kind
		}
		if content, ok := params.Update["content"].(map[string]any); ok {
			if text, ok := content["text"].(string); ok {
				u.text = text
			}
		}
		if id, ok := params.Update["toolCallId"].(string); ok {
			u.toolCallID = id
		}
		out = append(out, u)
	}
	return out
}

func (e *acpSoakEnv) collectUpdates(p *testPeer) []soakUpdate {
	var notes []rpcMsg
	for {
		select {
		case m := <-p.notes:
			notes = append(notes, m)
		default:
			goto drained
		}
	}
drained:
	e.notifications.Add(int64(len(notes)))
	return parseSoakUpdates(e.t, notes)
}

func (e *acpSoakEnv) waitNote(p *testPeer, what string, pred func(soakUpdate) bool) []soakUpdate {
	e.t.Helper()
	var got []soakUpdate
	deadline := time.After(20 * time.Second)
	for {
		select {
		case m := <-p.notes:
			e.notifications.Add(1)
			for _, u := range parseSoakUpdates(e.t, []rpcMsg{m}) {
				got = append(got, u)
				if pred(u) {
					return got
				}
			}
		case <-deadline:
			e.t.Fatalf("acp soak: timed out waiting for %s", what)
			return got
		}
	}
}

func (e *acpSoakEnv) waitRPC(ch <-chan rpcMsg, what string) rpcMsg {
	e.t.Helper()
	select {
	case resp := <-ch:
		return resp
	case <-time.After(20 * time.Second):
		e.t.Fatalf("acp soak: timed out waiting for %s", what)
		return rpcMsg{}
	}
}

func (e *acpSoakEnv) waitPrompt(ch <-chan rpcMsg, wantStop string) {
	e.t.Helper()
	resp := e.waitRPC(ch, "the session/prompt response")
	mustResult(e.t, resp)
	if got := resp.stopReason(e.t); got != wantStop {
		e.t.Fatalf("acp soak: prompt stopReason = %q, want %q", got, wantStop)
	}
	e.prompts.Add(1)
}

func (e *acpSoakEnv) prompt(p *testPeer, id, text, wantStop string) []soakUpdate {
	e.t.Helper()
	ch := p.callAsync2(MethodSessionPrompt, promptText(id, text))
	e.waitPrompt(ch, wantStop)
	return e.collectUpdates(p)
}

// promptExpectNoRequest runs a prompt that must not raise a server-initiated
// interaction request (plan/read-only denial, or a session-wide allow_always).
func (e *acpSoakEnv) promptExpectNoRequest(p *testPeer, id, text, wantStop string) []soakUpdate {
	e.t.Helper()
	ch := p.callAsync2(MethodSessionPrompt, promptText(id, text))
	timeout := time.After(20 * time.Second)
	for {
		select {
		case req := <-p.reqs:
			e.t.Fatalf("acp soak: unexpected server request %s for prompt %q", req.Method, text)
		case resp := <-ch:
			mustResult(e.t, resp)
			if got := resp.stopReason(e.t); got != wantStop {
				e.t.Fatalf("acp soak: prompt stopReason = %q, want %q", got, wantStop)
			}
			e.prompts.Add(1)
			return e.collectUpdates(p)
		case <-timeout:
			e.t.Fatalf("acp soak: timed out waiting for prompt %q", text)
		}
	}
}

func (e *acpSoakEnv) waitRequest(p *testPeer, method string) rpcMsg {
	e.t.Helper()
	select {
	case req := <-p.reqs:
		if req.Method != method {
			e.t.Fatalf("acp soak: server request = %q, want %q (%s)", req.Method, method, req.Params)
		}
		return req
	case <-time.After(20 * time.Second):
		e.t.Fatalf("acp soak: timed out waiting for server request %s", method)
		return rpcMsg{}
	}
}

func (e *acpSoakEnv) listSessions(p *testPeer, cwd, cursor string) ListSessionsResponse {
	e.t.Helper()
	params := map[string]any{}
	if cwd != "" {
		params["cwd"] = cwd
	}
	if cursor != "" {
		params["cursor"] = cursor
	}
	resp := p.call(MethodSessionList, params)
	mustResult(e.t, resp)
	var out ListSessionsResponse
	if err := json.Unmarshal(resp.Result, &out); err != nil {
		e.t.Fatalf("decode session/list response: %v (%s)", err, resp.Result)
	}
	if out.Sessions == nil {
		e.t.Fatalf("session/list sessions = null, want an array")
	}
	return out
}

func updatesHaveKindText(ups []soakUpdate, kind, substr string) bool {
	for _, u := range ups {
		if u.kind == kind && strings.Contains(u.text, substr) {
			return true
		}
	}
	return false
}

func updatesRawContain(ups []soakUpdate, kind, substr string) bool {
	for _, u := range ups {
		if u.kind == kind && strings.Contains(u.raw, substr) {
			return true
		}
	}
	return false
}

func firstUpdateOfKind(ups []soakUpdate, kind string) (soakUpdate, bool) {
	for _, u := range ups {
		if u.kind == kind {
			return u, true
		}
	}
	return soakUpdate{}, false
}

func (e *acpSoakEnv) waitProviderStarted(want string) {
	e.t.Helper()
	select {
	case got := <-e.prov.started:
		if got != want {
			e.t.Fatalf("acp soak: provider started %q, want %q", got, want)
		}
	case <-time.After(15 * time.Second):
		e.t.Fatalf("acp soak: provider never started %q", want)
	}
}

func configOptionValue(opts []SessionConfigOption, id string) (string, bool) {
	for _, opt := range opts {
		if opt.ID == id {
			return opt.CurrentValue, true
		}
	}
	return "", false
}

func listHasID(list ListSessionsResponse, id string) bool {
	for _, s := range list.Sessions {
		if s.SessionID == id {
			return true
		}
	}
	return false
}

func listRowByID(list ListSessionsResponse, id string) (SessionInfo, bool) {
	for _, s := range list.Sessions {
		if s.SessionID == id {
			return s, true
		}
	}
	return SessionInfo{}, false
}

// ---------------------------------------------------------------------------
// scenarios
// ---------------------------------------------------------------------------

func (e *acpSoakEnv) scenarioStreamAndLifecycle(seq int) {
	e.withPeer(nil, func(p *testPeer) {
		id, out := newTestSession(e.t, p, e.project)
		if out.Modes == nil || out.Modes.CurrentModeID != ModeDefault ||
			len(out.Modes.AvailableModes) != 2 ||
			out.Modes.AvailableModes[0].ID != ModeDefault ||
			out.Modes.AvailableModes[1].ID != ModePlan {
			e.t.Fatalf("new session modes = %+v, want default+plan", out.Modes)
		}
		if len(out.ConfigOptions) == 0 {
			e.t.Fatalf("new session configOptions is empty")
		}
		prompt := fmt.Sprintf("[thinking] hello %d", seq)
		ups := e.prompt(p, id, prompt, StopReasonEndTurn)
		if !updatesHaveKindText(ups, UpdateAgentThoughtChunk, "thinking about hello") {
			e.t.Fatalf("no agent_thought_chunk for %q: %+v", prompt, ups)
		}
		if !updatesHaveKindText(ups, UpdateAgentMessageChunk, "acp soak reply: "+prompt) {
			e.t.Fatalf("no agent_message_chunk for %q: %+v", prompt, ups)
		}
		for _, u := range ups {
			if u.sessionID != id {
				e.t.Fatalf("session/update carried sessionId %q, want %q", u.sessionID, id)
			}
		}
		hdr, entries, err := e.store.LoadEntries(id)
		if err != nil {
			e.t.Fatalf("session %s was not persisted: %v", id, err)
		}
		if hdr.Cwd != e.project || len(entries) == 0 {
			e.t.Fatalf("persisted header cwd=%q entries=%d, want cwd=%q with entries", hdr.Cwd, len(entries), e.project)
		}
		if !listHasID(e.listSessions(p, e.project, ""), id) {
			e.t.Fatalf("session/list does not include active session %s", id)
		}
		title := fmt.Sprintf("soak session %d", seq)
		setResp := p.call(MethodSessionSetTitle, map[string]any{"sessionId": id, "title": title})
		mustResult(e.t, setResp)
		var titleOut SetSessionTitleResponse
		if err := json.Unmarshal(setResp.Result, &titleOut); err != nil || titleOut.Title != title {
			e.t.Fatalf("set_title response = %s (err %v), want title %q", setResp.Result, err, title)
		}
		row, ok := listRowByID(e.listSessions(p, e.project, ""), id)
		if !ok || row.Title != title {
			e.t.Fatalf("session/list row = %+v (found=%v), want title %q", row, ok, title)
		}
		mustResult(e.t, p.call(MethodSessionClose, map[string]any{"sessionId": id}))
		mustResult(e.t, p.call(MethodSessionDelete, map[string]any{"sessionId": id}))
		if e.store.Exists(id) {
			e.t.Fatalf("session %s still exists after session/delete", id)
		}
		e.collectUpdates(p)
	})
}

func (e *acpSoakEnv) scenarioPermission(seq int) {
	e.withPeer(nil, func(p *testPeer) {
		id := e.newSession(p)
		runWrite := func(name, outcome, optionID string, wantExists bool) {
			e.t.Helper()
			prompt := "[write] " + name
			ch := p.callAsync2(MethodSessionPrompt, promptText(id, prompt))
			req := e.waitRequest(p, MethodSessionRequestPermission)
			var params RequestPermissionRequest
			if err := json.Unmarshal(req.Params, &params); err != nil {
				e.t.Fatalf("decode request_permission params: %v (%s)", err, req.Params)
			}
			if params.SessionID != id {
				e.t.Fatalf("permission sessionId = %q, want %q", params.SessionID, id)
			}
			if len(params.Options) != 3 ||
				params.Options[0].OptionID != OptionIDAllowOnce ||
				params.Options[1].OptionID != OptionIDAllowAlways ||
				params.Options[2].OptionID != OptionIDRejectOnce {
				e.t.Fatalf("permission options = %+v, want allow_once/allow_always/reject_once", params.Options)
			}
			if outcome == OutcomeSelected {
				p.respond(req.ID, map[string]any{"outcome": map[string]any{"outcome": OutcomeSelected, "optionId": optionID}})
			} else {
				p.respond(req.ID, map[string]any{"outcome": map[string]any{"outcome": OutcomeCancelled}})
			}
			e.waitPrompt(ch, StopReasonEndTurn)
			e.collectUpdates(p)
			path := filepath.Join(e.project, name)
			data, err := os.ReadFile(path)
			if wantExists {
				if err != nil || string(data) != "soak content for "+name {
					e.t.Fatalf("written file %s = %q (err %v), want soak content", path, data, err)
				}
			} else if !os.IsNotExist(err) {
				e.t.Fatalf("denied write left %s behind (read err %v)", path, err)
			}
		}
		once := fmt.Sprintf("once-%d.txt", seq)
		always := fmt.Sprintf("always-%d.txt", seq)
		after := fmt.Sprintf("after-%d.txt", seq)
		runWrite(once, OutcomeSelected, OptionIDAllowOnce, true)
		runWrite(fmt.Sprintf("deny-%d.txt", seq), OutcomeSelected, OptionIDRejectOnce, false)
		runWrite(fmt.Sprintf("cancel-%d.txt", seq), OutcomeCancelled, "", false)
		runWrite(always, OutcomeSelected, OptionIDAllowAlways, true)
		// allow_always is session-wide: the next write needs no permission prompt.
		e.promptExpectNoRequest(p, id, "[write] "+after, StopReasonEndTurn)
		if data, err := os.ReadFile(filepath.Join(e.project, after)); err != nil || string(data) != "soak content for "+after {
			e.t.Fatalf("write after allow_always = %q (err %v), want content", data, err)
		}
		if _, err := os.Stat(filepath.Join(e.home, "trust.json")); !os.IsNotExist(err) {
			e.t.Fatalf("allow_always wrote trust.json (stat err %v); it must stay session-scoped", err)
		}
		for _, name := range []string{once, always, after} {
			_ = os.Remove(filepath.Join(e.project, name))
		}
		mustResult(e.t, p.call(MethodSessionClose, map[string]any{"sessionId": id}))
		mustResult(e.t, p.call(MethodSessionDelete, map[string]any{"sessionId": id}))
	})
}

func (e *acpSoakEnv) scenarioQuestion(seq int) {
	// Form-capable client: accept one question and decline another.
	e.withPeer(nil, func(p *testPeer) {
		id := e.newSession(p)
		ask := func(action string, content map[string]any) []soakUpdate {
			e.t.Helper()
			prompt := fmt.Sprintf("[question] ask %d", seq)
			ch := p.callAsync2(MethodSessionPrompt, promptText(id, prompt))
			req := e.waitRequest(p, MethodElicitationCreate)
			var params CreateElicitationRequest
			if err := json.Unmarshal(req.Params, &params); err != nil {
				e.t.Fatalf("decode elicitation params: %v (%s)", err, req.Params)
			}
			if params.SessionID != id || params.Mode != ElicitationModeForm {
				e.t.Fatalf("elicitation session=%q mode=%q, want %q form", params.SessionID, params.Mode, id)
			}
			q1, ok := params.RequestedSchema.Properties["q1"]
			if !ok || len(q1.Enum) != 2 || q1.Enum[0] != "red" || q1.Enum[1] != "blue" {
				e.t.Fatalf("elicitation q1 = %+v, want enum [red blue]", q1)
			}
			if _, ok := params.RequestedSchema.Properties["q1_text"]; !ok {
				e.t.Fatalf("elicitation schema has no q1_text: %+v", params.RequestedSchema.Properties)
			}
			result := map[string]any{"action": action}
			if content != nil {
				result["content"] = content
			}
			p.respond(req.ID, result)
			e.waitPrompt(ch, StopReasonEndTurn)
			return e.collectUpdates(p)
		}
		ups := ask(ElicitationActionAccept, map[string]any{"q1": "blue"})
		if _, ok := firstUpdateOfKind(ups, UpdateToolCall); !ok {
			e.t.Fatalf("no tool_call card for the question call: %+v", ups)
		}
		if !updatesRawContain(ups, UpdateToolCallUpdate, "blue") {
			e.t.Fatalf("no tool_call_update carried the accepted answer: %+v", ups)
		}
		ask(ElicitationActionDecline, nil)
		mustResult(e.t, p.call(MethodSessionClose, map[string]any{"sessionId": id}))
		mustResult(e.t, p.call(MethodSessionDelete, map[string]any{"sessionId": id}))
	})

	// No elicitation capability: the question tool must fail as a normal tool
	// error without ever sending an elicitation/create request.
	p2 := e.newPeer(nil)
	defer p2.stop()
	p2.initialize(nil)
	id2 := e.newSession(p2.testPeer)
	e.promptExpectNoRequest(p2.testPeer, id2, fmt.Sprintf("[question] no caps %d", seq), StopReasonEndTurn)
	if _, err := os.Stat(filepath.Join(e.project, "no-elicitation-marker")); !os.IsNotExist(err) {
		e.t.Fatalf("unexpected marker file: %v", err)
	}
	mustResult(e.t, p2.call(MethodSessionClose, map[string]any{"sessionId": id2}))
	mustResult(e.t, p2.call(MethodSessionDelete, map[string]any{"sessionId": id2}))
}

func (e *acpSoakEnv) scenarioModeAndConfig(seq int) {
	e.withPeer(nil, func(p *testPeer) {
		id, out := newTestSession(e.t, p, e.project)
		if out.Modes == nil || out.Modes.CurrentModeID != ModeDefault ||
			len(out.Modes.AvailableModes) != 2 ||
			out.Modes.AvailableModes[0].ID != ModeDefault ||
			out.Modes.AvailableModes[1].ID != ModePlan {
			e.t.Fatalf("modes = %+v, want default+plan", out.Modes)
		}
		if v, ok := configOptionValue(out.ConfigOptions, ConfigIDThinking); !ok || v == "" {
			e.t.Fatalf("configOptions thinking = %q (found=%v), want a current value", v, ok)
		}
		mustResult(e.t, p.call(MethodSessionSetMode, map[string]any{"sessionId": id, "modeId": ModePlan}))
		e.collectUpdates(p)
		planFile := fmt.Sprintf("plan-%d.txt", seq)
		e.promptExpectNoRequest(p, id, "[write] "+planFile, StopReasonEndTurn)
		if _, err := os.Stat(filepath.Join(e.project, planFile)); !os.IsNotExist(err) {
			e.t.Fatalf("plan mode wrote %s (stat err %v)", planFile, err)
		}
		// Switch the reasoning-effort config option through the wire and read the
		// updated list back.
		cfgResp := p.call(MethodSessionSetConfigOption, map[string]any{
			"sessionId": id, "configId": ConfigIDThinking, "value": ThinkingHigh,
		})
		mustResult(e.t, cfgResp)
		var cfgOut SetSessionConfigOptionResponse
		if err := json.Unmarshal(cfgResp.Result, &cfgOut); err != nil {
			e.t.Fatalf("decode set_config_option response: %v (%s)", err, cfgResp.Result)
		}
		if got, ok := configOptionValue(cfgOut.ConfigOptions, ConfigIDThinking); !ok || got != ThinkingHigh {
			e.t.Fatalf("thinking config after set = %q (found=%v), want %q", got, ok, ThinkingHigh)
		}
		mustResult(e.t, p.call(MethodSessionSetMode, map[string]any{"sessionId": id, "modeId": ModeDefault}))
		e.collectUpdates(p)
		afterFile := fmt.Sprintf("after-plan-%d.txt", seq)
		ch := p.callAsync2(MethodSessionPrompt, promptText(id, "[write] "+afterFile))
		req := e.waitRequest(p, MethodSessionRequestPermission)
		p.respond(req.ID, map[string]any{"outcome": map[string]any{"outcome": OutcomeSelected, "optionId": OptionIDAllowOnce}})
		e.waitPrompt(ch, StopReasonEndTurn)
		e.collectUpdates(p)
		if data, err := os.ReadFile(filepath.Join(e.project, afterFile)); err != nil || string(data) != "soak content for "+afterFile {
			e.t.Fatalf("write after plan mode = %q (err %v), want content", data, err)
		}
		_ = os.Remove(filepath.Join(e.project, afterFile))
		mustResult(e.t, p.call(MethodSessionClose, map[string]any{"sessionId": id}))
		mustResult(e.t, p.call(MethodSessionDelete, map[string]any{"sessionId": id}))
	})
}

func (e *acpSoakEnv) scenarioReadOnly(seq int) {
	e.withPeer(func(o *Options) { o.ReadOnly = true }, func(p *testPeer) {
		id, out := newTestSession(e.t, p, e.project)
		if out.Modes == nil || out.Modes.CurrentModeID != ModePlan ||
			len(out.Modes.AvailableModes) != 1 || out.Modes.AvailableModes[0].ID != ModePlan {
			e.t.Fatalf("read-only modes = %+v, want plan only", out.Modes)
		}
		resp := p.call(MethodSessionSetMode, map[string]any{"sessionId": id, "modeId": ModeDefault})
		mustErrorCode(e.t, resp, CodeInvalidParams)
		name := fmt.Sprintf("readonly-%d.txt", seq)
		e.promptExpectNoRequest(p, id, "[write] "+name, StopReasonEndTurn)
		if _, err := os.Stat(filepath.Join(e.project, name)); !os.IsNotExist(err) {
			e.t.Fatalf("read-only mode wrote %s (stat err %v)", name, err)
		}
		mustResult(e.t, p.call(MethodSessionClose, map[string]any{"sessionId": id}))
		mustResult(e.t, p.call(MethodSessionDelete, map[string]any{"sessionId": id}))
	})
}

func (e *acpSoakEnv) scenarioCancelQueue(seq int) {
	e.withPeer(nil, func(p *testPeer) {
		id := e.newSession(p)

		// FIFO: a queued prompt must not reach the provider before the active
		// turn completes, and must then run to end_turn in order.
		e.prov.setHold()
		promptA := fmt.Sprintf("[hold] active %d", seq)
		chA := p.callAsync2(MethodSessionPrompt, promptText(id, promptA))
		e.waitProviderStarted(promptA)
		ups := e.waitNote(p, "the held turn to stream", func(u soakUpdate) bool {
			return u.kind == UpdateAgentMessageChunk && strings.Contains(u.text, "Holding a soak turn")
		})
		promptB := fmt.Sprintf("[sync] queued %d", seq)
		chB := p.callAsync2(MethodSessionPrompt, promptText(id, promptB))
		select {
		case got := <-e.prov.started:
			e.t.Fatalf("acp soak: queued prompt started before the active turn finished: %q", got)
		case <-time.After(30 * time.Millisecond):
		}
		e.prov.releaseHold()
		e.waitPrompt(chA, StopReasonEndTurn)
		e.waitPrompt(chB, StopReasonEndTurn)
		e.waitProviderStarted(promptB)
		ups = append(ups, e.collectUpdates(p)...)
		if !updatesHaveKindText(ups, UpdateAgentMessageChunk, "acp soak reply: "+promptB) {
			e.t.Fatalf("queued prompt reply missing from updates: %+v", ups)
		}

		// session/cancel settles the active and the queued prompt as cancelled,
		// never dispatches the queued one, and leaves the session usable.
		e.prov.setHold()
		promptC := fmt.Sprintf("[hold] cancel %d", seq)
		chC := p.callAsync2(MethodSessionPrompt, promptText(id, promptC))
		e.waitProviderStarted(promptC)
		e.waitNote(p, "the cancelled turn to stream", func(u soakUpdate) bool {
			return u.kind == UpdateAgentMessageChunk && strings.Contains(u.text, "Holding a soak turn")
		})
		promptD := fmt.Sprintf("[sync] queued-cancel %d", seq)
		chD := p.callAsync2(MethodSessionPrompt, promptText(id, promptD))
		select {
		case got := <-e.prov.started:
			e.t.Fatalf("acp soak: queued prompt started before cancellation: %q", got)
		case <-time.After(30 * time.Millisecond):
		}
		p.notify(MethodSessionCancel, map[string]any{"sessionId": id})
		e.waitPrompt(chC, StopReasonCancelled)
		e.waitPrompt(chD, StopReasonCancelled)
		e.prov.releaseHold()
		e.collectUpdates(p)

		e.prompt(p, id, fmt.Sprintf("after cancel %d", seq), StopReasonEndTurn)
		mustResult(e.t, p.call(MethodSessionClose, map[string]any{"sessionId": id}))
		mustResult(e.t, p.call(MethodSessionDelete, map[string]any{"sessionId": id}))
	})
}

func (e *acpSoakEnv) scenarioLoadResume(seq int) {
	id := ""
	p1 := e.newPeer(nil)
	func() {
		defer p1.stop()
		p1.initialize(map[string]any{"elicitation": map[string]any{"form": map[string]any{}}})
		id = e.newSession(p1.testPeer)
		prompt := fmt.Sprintf("[thinking] history %d", seq)
		ups := e.prompt(p1.testPeer, id, prompt, StopReasonEndTurn)
		if !updatesHaveKindText(ups, UpdateAgentThoughtChunk, "thinking about history") {
			e.t.Fatalf("history prompt produced no thought: %+v", ups)
		}
		mustResult(e.t, p1.call(MethodSessionClose, map[string]any{"sessionId": id}))
	}()

	p2 := e.newPeer(nil)
	defer p2.stop()
	p2.initialize(map[string]any{"elicitation": map[string]any{"form": map[string]any{}}})

	// Inactive load: rebuild from the JSONL file and replay history before the
	// response is written.
	loadCh := p2.callAsync2(MethodSessionLoad, map[string]any{
		"sessionId": id, "cwd": e.project, "mcpServers": []map[string]any{},
	})
	mustResult(e.t, e.waitRPC(loadCh, "session/load response"))
	ups := e.collectUpdates(p2.testPeer)
	if !updatesHaveKindText(ups, UpdateUserMessageChunk, fmt.Sprintf("history %d", seq)) {
		e.t.Fatalf("session/load replay has no user_message_chunk: %+v", ups)
	}
	if !updatesHaveKindText(ups, UpdateAgentThoughtChunk, "thinking about history") {
		e.t.Fatalf("session/load replay has no agent_thought_chunk: %+v", ups)
	}
	if !updatesHaveKindText(ups, UpdateAgentMessageChunk, "acp soak reply") {
		e.t.Fatalf("session/load replay has no agent_message_chunk: %+v", ups)
	}
	e.prompt(p2.testPeer, id, fmt.Sprintf("loaded %d", seq), StopReasonEndTurn)

	// Active resume is a no-op success and must not replay history.
	resumeCh := p2.callAsync2(MethodSessionResume, map[string]any{
		"sessionId": id, "cwd": e.project, "mcpServers": []map[string]any{},
	})
	mustResult(e.t, e.waitRPC(resumeCh, "active session/resume response"))
	if ups := e.collectUpdates(p2.testPeer); len(ups) != 0 {
		e.t.Fatalf("active session/resume replayed updates: %+v", ups)
	}
	mustResult(e.t, p2.call(MethodSessionClose, map[string]any{"sessionId": id}))

	// Inactive resume rebuilds the host without replaying; a prompt then works.
	resumeCh = p2.callAsync2(MethodSessionResume, map[string]any{
		"sessionId": id, "cwd": e.project, "mcpServers": []map[string]any{},
	})
	mustResult(e.t, e.waitRPC(resumeCh, "inactive session/resume response"))
	if ups := e.collectUpdates(p2.testPeer); len(ups) != 0 {
		e.t.Fatalf("inactive session/resume replayed updates: %+v", ups)
	}
	e.prompt(p2.testPeer, id, fmt.Sprintf("resumed %d", seq), StopReasonEndTurn)
	mustResult(e.t, p2.call(MethodSessionClose, map[string]any{"sessionId": id}))
	mustResult(e.t, p2.call(MethodSessionDelete, map[string]any{"sessionId": id}))
}

func (e *acpSoakEnv) scenarioListPagination(seq int) {
	listCwd := filepath.Join(e.project, fmt.Sprintf("list-%d", seq))
	if err := os.MkdirAll(listCwd, 0o755); err != nil {
		e.t.Fatalf("mkdir list cwd: %v", err)
	}
	defer func() { _ = os.RemoveAll(listCwd) }()

	const seeded = SessionListPageSize + 5
	ids := make([]string, seeded)
	base := time.Now().UTC().Truncate(time.Second)
	for i := 0; i < seeded; i++ {
		ids[i] = fmt.Sprintf("soak-list-%d-%02d", seq, i)
		t := base.Add(-time.Duration(i) * time.Second)
		header := sessionstore.SessionHeader{
			Version:   sessionstore.SchemaVersion,
			ID:        ids[i],
			CreatedAt: t,
			UpdatedAt: t,
			Model:     "soak-model",
			Provider:  "acp-soak",
			Cwd:       listCwd,
		}
		if err := e.store.SetTitleSeed(header, fmt.Sprintf("seed %02d", i)); err != nil {
			e.t.Fatalf("seed session %s: %v", ids[i], err)
		}
	}
	defer func() {
		for _, id := range ids {
			_ = e.store.Delete(id)
		}
	}()

	e.withPeer(nil, func(p *testPeer) {
		page1 := e.listSessions(p, listCwd, "")
		if len(page1.Sessions) != SessionListPageSize || page1.NextCursor == "" {
			e.t.Fatalf("list page1 = %d rows nextCursor=%q, want %d rows with a cursor", len(page1.Sessions), page1.NextCursor, SessionListPageSize)
		}
		for i := 0; i < SessionListPageSize; i++ {
			if page1.Sessions[i].SessionID != ids[i] {
				e.t.Fatalf("list page1[%d] = %q, want %q", i, page1.Sessions[i].SessionID, ids[i])
			}
		}
		if page1.Sessions[0].Title != "seed 00" {
			e.t.Fatalf("list title = %q, want seed 00", page1.Sessions[0].Title)
		}
		page2 := e.listSessions(p, listCwd, page1.NextCursor)
		if len(page2.Sessions) != 5 || page2.NextCursor != "" {
			e.t.Fatalf("list page2 = %d rows nextCursor=%q, want 5 rows and no cursor", len(page2.Sessions), page2.NextCursor)
		}
		for i, row := range page2.Sessions {
			if row.SessionID != ids[SessionListPageSize+i] {
				e.t.Fatalf("list page2[%d] = %q, want %q", i, row.SessionID, ids[SessionListPageSize+i])
			}
		}
		// Invalid cursor and relative cwd are rejected without changing state.
		mustErrorCode(e.t, p.call(MethodSessionList, map[string]any{"cwd": listCwd, "cursor": "!!not-base64!!"}), CodeInvalidParams)
		mustErrorCode(e.t, p.call(MethodSessionList, map[string]any{"cwd": "relative/path"}), CodeInvalidParams)

		// Rename one seeded session and delete two, then re-list across pages.
		mustResult(e.t, p.call(MethodSessionSetTitle, map[string]any{"sessionId": ids[3], "title": "renamed soak"}))
		row, ok := listRowByID(e.listSessions(p, listCwd, ""), ids[3])
		if !ok || row.Title != "renamed soak" {
			e.t.Fatalf("renamed seed row = %+v (found=%v), want title renamed soak", row, ok)
		}
		mustResult(e.t, p.call(MethodSessionDelete, map[string]any{"sessionId": ids[3]}))
		mustResult(e.t, p.call(MethodSessionDelete, map[string]any{"sessionId": ids[10]}))
		page1 = e.listSessions(p, listCwd, "")
		all := append([]SessionInfo(nil), page1.Sessions...)
		if page1.NextCursor != "" {
			all = append(all, e.listSessions(p, listCwd, page1.NextCursor).Sessions...)
		}
		if len(all) != seeded-2 {
			e.t.Fatalf("list after deleting 2 = %d rows, want %d", len(all), seeded-2)
		}
		for _, row := range all {
			if row.SessionID == ids[3] || row.SessionID == ids[10] {
				e.t.Fatalf("deleted session %s still listed", row.SessionID)
			}
		}
	})
}

func (e *acpSoakEnv) scenarioProtocolErrors(seq int) {
	e.withPeer(nil, func(p *testPeer) {
		mustResult(e.t, p.call(MethodAuthenticate, map[string]any{}))

		unknown := fmt.Sprintf("soak-unknown-%d", seq)
		resp := p.call(MethodSessionPrompt, promptText(unknown, "hi"))
		mustErrorCode(e.t, resp, CodeResourceNotFound)
		var errPayload struct {
			Code    int            `json:"code"`
			Message string         `json:"message"`
			Data    map[string]any `json:"data"`
		}
		if err := json.Unmarshal(resp.Error, &errPayload); err != nil {
			e.t.Fatalf("decode resource error: %v (%s)", err, resp.Error)
		}
		if errPayload.Data["sessionId"] != unknown {
			e.t.Fatalf("resource error data = %+v, want sessionId %q", errPayload.Data, unknown)
		}
		mustErrorCode(e.t, p.call("session/options", map[string]any{}), CodeMethodNotFound)
		mustErrorCode(e.t, p.call(MethodSessionNew, map[string]any{"cwd": "relative/path"}), CodeInvalidParams)
		mustErrorCode(e.t, p.call(MethodSessionList, map[string]any{"cursor": "%%%%"}), CodeInvalidParams)

		// The connection is still healthy after the error burst.
		id := e.newSession(p)
		e.prompt(p, id, fmt.Sprintf("[text] recovered %d", seq), StopReasonEndTurn)
		mustResult(e.t, p.call(MethodSessionClose, map[string]any{"sessionId": id}))
		mustResult(e.t, p.call(MethodSessionDelete, map[string]any{"sessionId": id}))
	})
}

type acpSoakScenario struct {
	name string
	run  func(*acpSoakEnv, int)
}

var acpSoakScenarios = []acpSoakScenario{
	{"stream-lifecycle", (*acpSoakEnv).scenarioStreamAndLifecycle},
	{"permission", (*acpSoakEnv).scenarioPermission},
	{"question", (*acpSoakEnv).scenarioQuestion},
	{"mode-config", (*acpSoakEnv).scenarioModeAndConfig},
	{"read-only", (*acpSoakEnv).scenarioReadOnly},
	{"cancel-queue", (*acpSoakEnv).scenarioCancelQueue},
	{"load-resume", (*acpSoakEnv).scenarioLoadResume},
	{"list-pagination", (*acpSoakEnv).scenarioListPagination},
	{"protocol-errors", (*acpSoakEnv).scenarioProtocolErrors},
}

// TestSoak_ACPServer cycles fresh ACP connections and real hosts until
// PIGO_SOAK_DURATION elapses.
func TestSoak_ACPServer(t *testing.T) {
	duration, seed := acpSoakGate(t)
	env := newACPSoakEnv(t)

	rng := rand.New(rand.NewSource(seed))
	order := make([]int, len(acpSoakScenarios))
	for i := range order {
		order[i] = i
	}
	counts := make(map[string]int, len(acpSoakScenarios))
	deadline := time.Now().Add(duration)
	rounds := 0
	for rounds == 0 || time.Now().Before(deadline) {
		if rounds > 0 {
			rng.Shuffle(len(order), func(i, j int) { order[i], order[j] = order[j], order[i] })
		}
		for _, idx := range order {
			sc := acpSoakScenarios[idx]
			sc.run(env, rounds)
			counts[sc.name]++
		}
		rounds++
	}
	if rounds == 0 {
		t.Fatal("acp soak ran no rounds")
	}
	parts := make([]string, 0, len(acpSoakScenarios))
	for _, sc := range acpSoakScenarios {
		parts = append(parts, fmt.Sprintf("%s=%d", sc.name, counts[sc.name]))
	}
	t.Logf("acp soak: rounds=%d seed=%d prompts=%d notifications=%d providerCalls=%d scenarios=%s",
		rounds, seed, env.prompts.Load(), env.notifications.Load(), env.prov.calls.Load(), strings.Join(parts, ","))
}
