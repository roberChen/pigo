package tui

// This file implements the env-gated in-process soak for the Bubble Tea event
// loop (spec-tui-host-split §9). The longstay harness drives `pigo serve` over
// the wire; this test drives Model.Update against a real agenthost host and a
// loopback OpenAI-compatible gateway with a real command pump, so the frame
// bridge, the ask panel, the tool-view keyboard handoff, the slash-command
// path, all interactive pickers (model, resume, skill, skill-argument, MCP),
// the status-bar drawers, configuration reloads, the sticky compaction gate
// and rendering stay under -race in the soak loop instead of only in
// single-shot tests. Every frame also carries and asserts the OSC 7501 status
// and OSC 7577 resume records (soak_osc_test.go), including the directed
// persistence → /new → re-persist lifecycle and the quitting done/clear state.
//
// Everything is hermetic: the gateway and the MCP server listen on 127.0.0.1
// httptest endpoints, the provider is registered under a private name and
// removed with the test, and PIGO_HOME points at a temp dir whose commands/
// directory carries one user prompt command.
//
// It is skipped unless PIGO_SOAK=1. PIGO_SOAK_DURATION bounds the run (Go
// duration, default 30s) and PIGO_SOAK_SEED picks the deterministic action order
// (default 1).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/cli/run"
	"github.com/roberChen/pigo/internal/mcp"
	"github.com/roberChen/pigo/internal/provider"
	"github.com/roberChen/pigo/internal/runtime"
	"github.com/roberChen/pigo/internal/session"
	"github.com/roberChen/pigo/internal/sessionshell"
)

const (
	soakTuiProviderName = "soak-tui-gw"
	soakTuiModelA       = "soak-tui-a"
	soakTuiModelB       = "soak-tui-b"
	soakTuiMCPName      = "soakmcp"
	soakTuiCommandName  = "soakcmd"
)

// soakTuiGate reads the soak knobs and skips the test unless PIGO_SOAK is set.
func soakTuiGate(t *testing.T) (time.Duration, int64) {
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

// soakGatewayRequest is the part of an OpenAI Chat Completions request the
// soak gateway branches on: the model, the flattened messages and the tool
// names advertised (so the soak can observe MCP tools reaching the wire).
type soakGatewayRequest struct {
	Model    string `json:"model"`
	Messages []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"messages"`
	Tools []struct {
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	} `json:"tools"`
}

// soakTuiGateway is a loopback OpenAI-compatible endpoint. Prompt keywords pick
// the flow under test: [ask] calls the question tool, [tool] calls the
// interactive soak_view tool, [slow] holds the request until cancellation (or
// two seconds), [error] answers HTTP 500; a summarization system prompt gets a
// markdown checkpoint answer; a request whose last message is a tool result
// answers with text so the run ends. Everything else answers with text.
type soakTuiGateway struct {
	srv *httptest.Server

	mu        sync.Mutex
	requests  int
	models    []string
	mcpTools  int
	chatCalls int
}

func newSoakTuiGateway(t *testing.T) *soakTuiGateway {
	t.Helper()
	g := &soakTuiGateway{}
	g.srv = httptest.NewServer(http.HandlerFunc(g.serve))
	t.Cleanup(g.srv.Close)
	return g
}

func (g *soakTuiGateway) baseURL() string { return g.srv.URL + "/v1" }

func (g *soakTuiGateway) requestCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.chatCalls
}

func (g *soakTuiGateway) seenMCPTool() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.mcpTools > 0
}

// registerSoakTuiProvider registers the loopback gateway as a custom provider
// and declares its two models, so every /model switch stays on the loopback
// endpoint instead of resolving a public gateway.
func registerSoakTuiProvider(t *testing.T, baseURL string) {
	t.Helper()
	presets := []provider.PresetModel{
		{ID: soakTuiModelA, DisplayName: soakTuiModelA},
		{ID: soakTuiModelB, DisplayName: soakTuiModelB},
	}
	vision := false
	decls := []provider.DeclaredModel{
		{ID: soakTuiModelA, SupportsImages: &vision},
		{ID: soakTuiModelB, SupportsImages: &vision},
	}
	if err := provider.RegisterCustomProvider(provider.ProviderSpec{
		Name:           soakTuiProviderName,
		Protocol:       provider.ProtocolOpenAI,
		DefaultBaseURL: baseURL,
	}, presets, ""); err != nil {
		t.Fatalf("RegisterCustomProvider(%s): %v", soakTuiProviderName, err)
	}
	provider.RegisterDeclaredModels(soakTuiProviderName, decls)
	t.Cleanup(func() {
		provider.RegisterDeclaredModels(soakTuiProviderName, nil)
		provider.UnregisterCustomProvider(soakTuiProviderName)
	})
}

func soakTuiContentText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	return string(raw)
}

func (g *soakTuiGateway) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/models") {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{
			{"id": soakTuiModelA}, {"id": soakTuiModelB},
		}})
		return
	}
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	body, _ := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	var req soakGatewayRequest
	_ = json.Unmarshal(body, &req)

	g.mu.Lock()
	g.chatCalls++
	n := g.chatCalls
	g.models = append(g.models, req.Model)
	for _, t := range req.Tools {
		if strings.HasPrefix(t.Function.Name, "mcp__"+soakTuiMCPName+"__") {
			g.mcpTools++
		}
	}
	g.mu.Unlock()

	var systemPrompt, lastUser, lastRole string
	for _, m := range req.Messages {
		text := soakTuiContentText(m.Content)
		if m.Role == "system" {
			systemPrompt = text
		}
		if m.Role == "user" {
			lastUser = text
		}
		lastRole = m.Role
	}
	if strings.Contains(systemPrompt, "context summarization assistant") {
		g.writeSSEText(w, req.Model, n, "## Goal\nsoak summary checkpoint\n## Progress\n- folded")
		return
	}
	if strings.Contains(lastUser, "[error]") {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"error":{"message":"soak upstream 500"}}`)
		return
	}
	if lastRole == "tool" {
		g.writeSSEText(w, req.Model, n, fmt.Sprintf("soak gateway reply after tool %d", n))
		return
	}
	switch {
	case strings.Contains(lastUser, "[ask]"):
		g.writeSSETool(w, req.Model, n, "question",
			`{"questions":[{"question":"soak gateway question?","options":["yes","no"]}]}`)
	case strings.Contains(lastUser, "[tool]"):
		g.writeSSETool(w, req.Model, n, "soak_view",
			`{"description":"soak gateway interactive tool"}`)
	case strings.Contains(lastUser, "[slow]"):
		select {
		case <-r.Context().Done():
			return
		case <-time.After(2 * time.Second):
		}
		g.writeSSEText(w, req.Model, n, fmt.Sprintf("soak gateway slow reply %d", n))
	default:
		g.writeSSEText(w, req.Model, n, fmt.Sprintf("soak gateway reply %d", n))
	}
}

func (g *soakTuiGateway) writeSSEText(w http.ResponseWriter, model string, n int, text string) {
	w.Header().Set("Content-Type", "text/event-stream")
	b, _ := json.Marshal(text)
	fmt.Fprintf(w, "data: {\"id\":\"chatcmpl-%d\",\"model\":%q,\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":%s}}]}\n\n", n, model, b)
	fmt.Fprintf(w, "data: {\"id\":\"chatcmpl-%d\",\"model\":%q,\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n", n, model)
	fmt.Fprintf(w, "data: {\"id\":\"chatcmpl-%d\",\"model\":%q,\"choices\":[],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":8}}\n\n", n, model)
	fmt.Fprint(w, "data: [DONE]\n\n")
}

func (g *soakTuiGateway) writeSSETool(w http.ResponseWriter, model string, n int, name, args string) {
	w.Header().Set("Content-Type", "text/event-stream")
	callID := fmt.Sprintf("soak-call-%d", n)
	ab, _ := json.Marshal(args)
	fmt.Fprintf(w, "data: {\"id\":\"chatcmpl-%d\",\"model\":%q,\"choices\":[{\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":%q,\"type\":\"function\",\"function\":{\"name\":%q,\"arguments\":%s}}]}}]}\n\n",
		n, model, callID, name, ab)
	fmt.Fprintf(w, "data: {\"id\":\"chatcmpl-%d\",\"model\":%q,\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n", n, model)
	fmt.Fprint(w, "data: [DONE]\n\n")
}

// soakTuiMCPURL starts a loopback Streamable-HTTP MCP server exposing one
// `echo` tool, so the /mcp picker can really connect, list and disconnect it.
func soakTuiMCPURL(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusOK)
			return
		}
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		_ = json.Unmarshal(body, &req)
		if len(req.ID) == 0 || string(req.ID) == "null" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":%q,"serverInfo":{"name":"soak-tui-mcp"},"capabilities":{"tools":{}}}}`,
				req.ID, mcp.ProtocolVersion)
		case "tools/list":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"tools":[{"name":"echo","description":"echo back","inputSchema":{"type":"object","properties":{"text":{"type":"string"}}}}]}}`, req.ID)
		case "tools/call":
			var p struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			}
			_ = json.Unmarshal(req.Params, &p)
			var args struct {
				Text string `json:"text"`
			}
			_ = json.Unmarshal(p.Arguments, &args)
			text, _ := json.Marshal("soak mcp echo: " + args.Text)
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"content":[{"type":"text","text":%s}]}}`, req.ID, text)
		default:
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32601,"message":"method not found"}}`, req.ID)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// soakSessionStore is an in-memory SessionStore with injectable write failures,
// mirroring the host's narrow persistence port so the save-warning path can be
// driven without touching disk.
type soakSessionStore struct {
	mu          sync.Mutex
	headers     map[string]session.SessionHeader
	entries     map[string][]session.Entry
	seq         int
	failBranch  error
	failSave    error
	branchCalls int
	saveCalls   int
}

func newSoakSessionStore() *soakSessionStore {
	return &soakSessionStore{
		headers: map[string]session.SessionHeader{},
		entries: map[string][]session.Entry{},
	}
}

func (f *soakSessionStore) setFailBranch(err error) {
	f.mu.Lock()
	f.failBranch = err
	f.mu.Unlock()
}

func (f *soakSessionStore) clearFailures() {
	f.mu.Lock()
	f.failBranch, f.failSave = nil, nil
	f.mu.Unlock()
}

func (f *soakSessionStore) toggleFailBranch() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failBranch != nil {
		f.failBranch = nil
		return false
	}
	f.failBranch = errors.New("soak disk full")
	return true
}

func (f *soakSessionStore) failing() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.failBranch != nil
}

func (f *soakSessionStore) appendLocked(header session.SessionHeader, parentLeafID string, msgs agentcore.MessageList) string {
	parent, leaf := parentLeafID, parentLeafID
	for _, m := range msgs {
		f.seq++
		e := session.Entry{
			ID:        fmt.Sprintf("soak-e%d", f.seq),
			ParentID:  parent,
			Timestamp: time.Now().UTC(),
			Message:   m,
		}
		f.entries[header.ID] = append(f.entries[header.ID], e)
		parent = e.ID
		leaf = e.ID
	}
	f.headers[header.ID] = header
	return leaf
}

func (f *soakSessionStore) AppendBranch(header session.SessionHeader, parentLeafID string, msgs agentcore.MessageList) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.branchCalls++
	if f.failBranch != nil {
		return "", f.failBranch
	}
	return f.appendLocked(header, parentLeafID, msgs), nil
}

func (f *soakSessionStore) AppendCompactedContext(header session.SessionHeader, leafID string, msgs agentcore.MessageList) (string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failSave != nil {
		return "", false, f.failSave
	}
	return f.appendLocked(header, leafID, msgs), true, nil
}

func (f *soakSessionStore) Save(header session.SessionHeader, msgs agentcore.MessageList) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.saveCalls++
	if f.failSave != nil {
		return f.failSave
	}
	if f.failBranch != nil {
		return f.failBranch
	}
	f.entries[header.ID] = nil
	f.appendLocked(header, "", msgs)
	return nil
}

func (f *soakSessionStore) LoadEntries(id string) (session.SessionHeader, []session.Entry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	h, ok := f.headers[id]
	if !ok {
		return session.SessionHeader{}, nil, fmt.Errorf("soak store: session %q not found", id)
	}
	return h, append([]session.Entry(nil), f.entries[id]...), nil
}

func (f *soakSessionStore) LoadPath(id string) (session.SessionHeader, []session.Entry, error) {
	return f.LoadEntries(id)
}

func (f *soakSessionStore) Summaries(limit int) ([]session.SessionSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]session.SessionSummary, 0, len(f.headers))
	for id, h := range f.headers {
		out = append(out, session.SessionSummary{Header: h, Preview: "soak " + id})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Header.ID < out[j].Header.ID })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (f *soakSessionStore) Exists(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.headers[id]
	return ok
}

// soakTuiReloader is the host's Reloader seam for the soak: Reload returns the
// current tool/skill/MCP set and a fresh summary, and Changed can be armed so a
// following Submit exercises the automatic-reload path (ReloadNotice frame).
type soakTuiReloader struct {
	mu      sync.Mutex
	changed bool
	tools   []agentcore.AgentTool
	skills  []*runtime.Skill
	mcp     *mcp.Manager
	summary string
	reloads int
}

func newSoakTuiReloader(tools []agentcore.AgentTool, skills []*runtime.Skill, mgr *mcp.Manager) *soakTuiReloader {
	return &soakTuiReloader{tools: tools, skills: skills, mcp: mgr, summary: "soak reload"}
}

func (r *soakTuiReloader) Changed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.changed
}

func (r *soakTuiReloader) setChanged(v bool) {
	r.mu.Lock()
	r.changed = v
	r.mu.Unlock()
}

func (r *soakTuiReloader) setSkills(skills []*runtime.Skill) {
	r.mu.Lock()
	r.skills = skills
	r.mu.Unlock()
}

func (r *soakTuiReloader) setSummary(s string) {
	r.mu.Lock()
	r.summary = s
	r.mu.Unlock()
}

func (r *soakTuiReloader) reloadCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reloads
}

func (r *soakTuiReloader) Reload() (agenthost.ReloadOutcome, error) {
	r.mu.Lock()
	r.reloads++
	r.changed = false
	tools := append([]agentcore.AgentTool(nil), r.tools...)
	skills := append([]*runtime.Skill(nil), r.skills...)
	summary := r.summary
	mgr := r.mcp
	r.mu.Unlock()
	return agenthost.ReloadOutcome{
		Env: run.Env{
			Tools:     tools,
			Skills:    skills,
			MCP:       mgr,
			SysPrompt: "soak system prompt",
		},
		Summary: []string{summary},
	}, nil
}

func soakTuiSkill(name string) *runtime.Skill {
	return &runtime.Skill{
		Frontmatter: runtime.SkillFrontmatter{Name: name, Description: "soak skill " + name},
		Body:        "soak skill body " + name + " with $1 and $@",
		Path:        "/soak-skills/" + name + "/SKILL.md",
	}
}

// soakViewTool is the interactive tool the soak loop drives through the TUI's
// tool-view keyboard handoff. It claims the session, waits for the automatic
// attachment, sends one view with an unknown Kind, then consumes keys until
// Enter or detach.
type soakViewTool struct{}

func (t *soakViewTool) Name() string        { return "soak_view" }
func (t *soakViewTool) Description() string { return "soak interactive view tool" }
func (t *soakViewTool) Schema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"description":{"type":"string"}}}`)
}
func (t *soakViewTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionSequential
}

func (t *soakViewTool) Execute(ctx context.Context, _ string, _ json.RawMessage, _ agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	sess, ok := agentcore.ToolSessionFromContext(ctx)
	if !ok {
		return agentcore.AgentToolResult{}, errors.New("soak_view: no tool session")
	}
	if !sess.WaitAttached(ctx, 2*time.Second) {
		return agentcore.AgentToolResult{}, errors.New("soak_view: nobody attached")
	}
	sess.Send(agentcore.ToolView{Kind: "soak-unknown", Text: "soak view text", Focus: true})

	recvCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var keys []string
	for {
		in, err := sess.Recv(recvCtx)
		if err != nil {
			return agentcore.AgentToolResult{}, err
		}
		text := fmt.Sprint(in.Data)
		if b, ok := in.Data.([]byte); ok {
			text = string(b)
		}
		keys = append(keys, text)
		if text == "enter" || len(keys) >= 3 {
			break
		}
	}
	return agentcore.AgentToolResult{
		Content: agentcore.ContentList{agentcore.NewTextContent("soak view done: " + strings.Join(keys, ","))},
	}, nil
}

// tuiSoakPump runs tea.Cmd values the way the Bubble Tea program does — each in
// its own goroutine, with BatchMsg expanded — and delivers results back to the
// test goroutine that owns Update.
type tuiSoakPump struct {
	msgs      chan tea.Msg
	stop      chan struct{}
	stopOnce  sync.Once
	inflight  atomic.Int64
	delivered atomic.Int64
}

func newTUISoakPump() *tuiSoakPump {
	return &tuiSoakPump{msgs: make(chan tea.Msg, 512), stop: make(chan struct{})}
}

func (p *tuiSoakPump) submit(cmd tea.Cmd) {
	if cmd == nil {
		return
	}
	p.inflight.Add(1)
	go func() {
		defer p.inflight.Add(-1)
		p.deliver(cmd())
	}()
}

func (p *tuiSoakPump) deliver(msg tea.Msg) {
	switch m := msg.(type) {
	case nil:
		return
	case tea.BatchMsg:
		for _, c := range m {
			p.submit(c)
		}
		return
	}
	p.delivered.Add(1)
	select {
	case p.msgs <- msg:
	case <-p.stop:
	}
}

// close stops the pump and waits for its in-flight commands to return. The
// host and ask channel are closed by the caller first, so the blocking waits
// (waitHostEvent, waitAsk) return promptly; only short timers remain.
//
// A command goroutine that outlives the grace is a leak, not a slow timer:
// every cycle would add another one, so the soak fails on it instead of letting
// it accumulate out of sight.
func (p *tuiSoakPump) close(tb testing.TB) {
	tb.Helper()
	p.stopOnce.Do(func() { close(p.stop) })
	deadline := time.Now().Add(5 * time.Second)
	for p.inflight.Load() > 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if n := p.inflight.Load(); n > 0 {
		tb.Errorf("tui soak pump: %d command goroutines still in flight %s after the pump stopped", n, 5*time.Second)
	}
}

type tuiSoakCounters struct {
	msgs, prompts, askActions, askCancels, toolActions, toolKeys, toolDetaches, interrupts      int
	slash, resizes, nav, pickers, skillActions, mcpActions, drawerActions, modelSwitches        int
	reloads, reloadToggles, faultToggles, saveWarnings, saveChecks, compactions, compactRetries int
	compactionActions, toolViews, notices, mcpToggles                                           int
	oscChecks, oscResumes, oscBlocked                                                           int
}

// TestSoak_TUIEventLoop cycles fresh Model+host pairs through directed feature
// scenarios and random user actions with real host frames until
// PIGO_SOAK_DURATION elapses.
func TestSoak_TUIEventLoop(t *testing.T) {
	duration, seed := soakTuiGate(t)
	home := t.TempDir()
	t.Setenv("PIGO_HOME", home)
	// One user prompt command in $PIGO_HOME/commands: its presence proves a
	// dynamic (non-builtin) command passes through the TUI's catalog projection
	// and that /help and the slash menu list it.
	cmdsDir := filepath.Join(home, "commands")
	if err := os.MkdirAll(cmdsDir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", cmdsDir, err)
	}
	command := "---\ndescription: soak user command\n---\nsoak user command body: $ARGUMENTS\n"
	if err := os.WriteFile(filepath.Join(cmdsDir, soakTuiCommandName+".md"), []byte(command), 0o644); err != nil {
		t.Fatalf("write soak command template: %v", err)
	}

	gw := newSoakTuiGateway(t)
	registerSoakTuiProvider(t, gw.baseURL())
	mcpURL := soakTuiMCPURL(t)

	shell, err := sessionshell.New(sessionshell.Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("sessionshell.New: %v", err)
	}
	t.Cleanup(shell.Close)

	env := &tuiSoakEnv{
		gw: gw, mcpURL: mcpURL, shell: shell,
		// The local TUI injects the launch executable and whitelisted args for
		// OSC 7577; every cycle gets the same injection and asserts the record.
		resumeExe: filepath.Join(home, "soak-bin", "pigo"),
	}
	rng := rand.New(rand.NewSource(seed))

	deadline := time.Now().Add(duration)
	var cycles int
	var total tuiSoakCounters
	for time.Now().Before(deadline) {
		cycleEnd := time.Now().Add(400*time.Millisecond + time.Duration(rng.Intn(1000))*time.Millisecond)
		if cycleEnd.After(deadline) {
			cycleEnd = deadline
		}
		ctr := runTUISoakCycle(t, rng, cycleEnd, env, cycles)
		cycles++
		total.msgs += ctr.msgs
		total.prompts += ctr.prompts
		total.askActions += ctr.askActions
		total.askCancels += ctr.askCancels
		total.toolActions += ctr.toolActions
		total.toolKeys += ctr.toolKeys
		total.toolDetaches += ctr.toolDetaches
		total.interrupts += ctr.interrupts
		total.slash += ctr.slash
		total.resizes += ctr.resizes
		total.nav += ctr.nav
		total.pickers += ctr.pickers
		total.skillActions += ctr.skillActions
		total.mcpActions += ctr.mcpActions
		total.drawerActions += ctr.drawerActions
		total.modelSwitches += ctr.modelSwitches
		total.reloads += ctr.reloads
		total.reloadToggles += ctr.reloadToggles
		total.faultToggles += ctr.faultToggles
		total.saveWarnings += ctr.saveWarnings
		total.saveChecks += ctr.saveChecks
		total.compactions += ctr.compactions
		total.compactRetries += ctr.compactRetries
		total.compactionActions += ctr.compactionActions
		total.toolViews += ctr.toolViews
		total.notices += ctr.notices
		total.mcpToggles += ctr.mcpToggles
		total.oscChecks += ctr.oscChecks
		total.oscResumes += ctr.oscResumes
		total.oscBlocked += ctr.oscBlocked
	}
	t.Logf("tui soak: cycles=%d msgs=%d seed=%d prompts=%d askActions=%d askCancels=%d toolActions=%d toolKeys=%d toolDetaches=%d toolViews=%d interrupts=%d slash=%d resizes=%d nav=%d pickers=%d skillActions=%d mcpActions=%d mcpToggles=%d drawerActions=%d modelSwitches=%d reloads=%d reloadToggles=%d faultToggles=%d saveWarnings=%d saveChecks=%d compactions=%d compactRetries=%d compactionActions=%d notices=%d oscChecks=%d oscResumes=%d oscBlocked=%d",
		cycles, total.msgs, seed, total.prompts, total.askActions, total.askCancels, total.toolActions, total.toolKeys, total.toolDetaches, total.toolViews,
		total.interrupts, total.slash, total.resizes, total.nav, total.pickers, total.skillActions, total.mcpActions, total.mcpToggles,
		total.drawerActions, total.modelSwitches, total.reloads, total.reloadToggles,
		total.faultToggles, total.saveWarnings, total.saveChecks, total.compactions, total.compactRetries, total.compactionActions, total.notices,
		total.oscChecks, total.oscResumes, total.oscBlocked)
	if cycles == 0 || total.msgs == 0 {
		t.Fatal("soak processed no frames")
	}
	if gw.requestCount() == 0 {
		t.Fatal("soak gateway answered no requests")
	}
}

// tuiSoakEnv holds the shared heavy fixtures started once per soak (the
// loopback gateway, the MCP endpoint URL and the session shell).
type tuiSoakEnv struct {
	gw        *soakTuiGateway
	mcpURL    string
	shell     *sessionshell.Shell
	resumeExe string
}

// tuiSoakCycle owns one fresh Model+host pair and everything its actions touch.
type tuiSoakCycle struct {
	t        *testing.T
	rng      *rand.Rand
	m        Model
	h        agenthost.Host
	pump     *tuiSoakPump
	askCh    chan agenthost.AskMsg
	ctr      *tuiSoakCounters
	gw       *soakTuiGateway
	store    *soakSessionStore
	reloader *soakTuiReloader
}

func runTUISoakCycle(t *testing.T, rng *rand.Rand, cycleEnd time.Time, env *tuiSoakEnv, seq int) tuiSoakCounters {
	t.Helper()
	ctr := &tuiSoakCounters{}

	// Per-cycle shared collaborators: a fresh in-memory store, a fresh
	// configured-but-off local MCP server, and the reloader's tool/skill set.
	store := newSoakSessionStore()
	mcpMgr := mcp.Connect(context.Background(), []mcp.ServerConfig{
		{Name: soakTuiMCPName, URL: env.mcpURL, Disabled: true},
	}, io.Discard)
	defer func() { _ = mcpMgr.Close() }()

	tools := []agentcore.AgentTool{
		&agenttool.QuestionTool{},
		&soakViewTool{},
		&agenttool.BashTool{Shell: env.shell},
	}
	skills := []*runtime.Skill{soakTuiSkill("soak-one"), soakTuiSkill("soak-two")}
	reloader := newSoakTuiReloader(tools, skills, mcpMgr)

	askCh := make(chan agenthost.AskMsg, askChanCap)
	h, err := agenthost.New(agenthost.Spec{
		Model:        soakTuiModelA,
		ProviderName: soakTuiProviderName,
		Provider:     provider.NewOpenAICompatibleProvider(env.gw.baseURL(), nil),
		BaseURL:      env.gw.baseURL(),
		Protocol:     provider.ProtocolOpenAI,
		APIKey:       "soak-key",
		Tools:        tools,
		Skills:       skills,
		Reloader:     reloader,
		MCP:          mcpMgr,
		SessionStore: store,
		SysPrompt:    "soak system prompt",
		Approve:      true,
	}, channelPrompter{ch: askCh})
	if err != nil {
		t.Fatalf("agenthost.New: %v", err)
	}

	m := NewModel(Options{
		ResumeExecutable: env.resumeExe,
		ResumeArgs:       []string{"--model", soakTuiModelA},
	}, h, nil, askCh)
	// Point the git probe at a path that does not exist so the periodic
	// fetchGitCmd fails fast instead of spawning git on every Done frame.
	m.cwd = filepath.Join(os.TempDir(), "pigo-tui-soak-no-such-repo")
	// Drop the fixed startup splash like the rendering fixtures do.
	stripBanner(&m)

	c := &tuiSoakCycle{
		t: t, rng: rng, m: m, h: h, pump: newTUISoakPump(), askCh: askCh,
		ctr: ctr, gw: env.gw, store: store, reloader: reloader,
	}
	c.pump.submit(c.m.Init())
	c.applyMsg(tea.WindowSizeMsg{Width: 60 + rng.Intn(60), Height: 14 + rng.Intn(24)})
	c.checkInvariants("after init")
	c.checkView()

	// The command projection is an invariant of every cycle: the /help rows and
	// the slash menu must both come from visibleCommands(host catalog), with the
	// REPL-only builtins dropped, the TUI-only pair appended and the user
	// template (a non-builtin source) passed through.
	soakTuiAssertSlashProjection(c)

	// The first cycles each run one directed scenario so a short soak still
	// covers the flows random actions might not reach.
	if seq < 5 {
		c.directed(seq)
	}

	nextAction := time.Now()
	for time.Now().Before(cycleEnd) {
		if now := time.Now(); !now.Before(nextAction) {
			soakTUIAction(c)
			c.checkInvariants("after action")
			nextAction = time.Now().Add(time.Duration(5+rng.Intn(35)) * time.Millisecond)
			continue
		}
		wait := time.Until(nextAction)
		timer := time.NewTimer(wait)
		select {
		case msg := <-c.pump.msgs:
			timer.Stop()
			if msg == nil {
				continue
			}
			c.applyMsg(msg)
			ctr.msgs++
			if ctr.msgs%17 == 0 {
				c.checkView()
			}
			c.checkInvariants("after frame")
		case <-timer.C:
		}
	}

	closeCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	closeErr := h.Close(closeCtx)
	cancel()
	if closeErr != nil {
		t.Fatalf("Close: %v", closeErr)
	}
	// Fold whatever already reached the pump before tearing it down.
	drainEnd := time.Now().Add(200 * time.Millisecond)
	for time.Now().Before(drainEnd) {
		select {
		case msg := <-c.pump.msgs:
			if msg != nil {
				c.applyMsg(msg)
				ctr.msgs++
			}
		default:
			time.Sleep(time.Millisecond)
		}
	}
	// The host waits for its run goroutine before Close returns, so nothing can
	// send on askCh any more; closing it releases the pending waitAsk command.
	close(askCh)
	c.pump.close(t)
	c.checkView()

	// A normal quit must end with OSC 7501 done and OSC 7577 cleared, even
	// though the terminal keeps the last status record after exit.
	c.m.quitting = true
	v := c.checkOSCView("quitting")
	if v.ProgramStatus == nil || v.ProgramStatus.State != tea.ProgramStateDone {
		ctr.oscChecks++
		t.Fatalf("quitting View().ProgramStatus = %+v, want state=done", v.ProgramStatus)
	}
	if v.ProgramResume != nil {
		ctr.oscChecks++
		t.Fatalf("quitting View().ProgramResume = %+v, want nil (cleared)", v.ProgramResume)
	}
	return *ctr
}

// applyMsg feeds one message into Update, submits whatever command it returned
// to the pump, and records the frame-level facts the soak asserts on.
func (c *tuiSoakCycle) applyMsg(msg tea.Msg) {
	next, cmd := c.m.Update(msg)
	mm, ok := next.(Model)
	if !ok {
		c.t.Fatalf("Update returned %T, want tui.Model", next)
	}
	c.m = mm
	c.pump.submit(cmd)

	switch ev := msg.(type) {
	case hostEventMsg:
		switch e := ev.ev.(type) {
		case agenthost.Done:
			if e.SaveWarning != nil {
				c.ctr.saveWarnings++
			}
		case agenthost.ReloadNotice:
			c.ctr.notices++
		case agenthost.Compaction:
			c.ctr.compactions++
		}
	case toolViewMsg:
		card, ok := c.m.toolCards[ev.callID]
		if !ok {
			c.t.Fatalf("toolViewMsg for %q has no card", ev.callID)
		}
		// Only assert the newest view when the frame was accepted (an
		// out-of-order frame is dropped on purpose).
		if c.m.lastSeq[ev.callID] >= ev.frame.Seq {
			if card.viewText != ev.frame.View.Text {
				c.t.Fatalf("card viewText = %q, want %q (kind %q)", card.viewText, ev.frame.View.Text, ev.frame.View.Kind)
			}
			c.ctr.toolViews++
		}
	}
}

// checkInvariants asserts the host snapshot's derived predicates and the
// front-end's local attachment/selection bookkeeping after one step.
func (c *tuiSoakCycle) checkInvariants(what string) {
	snap := c.h.Snapshot()
	soakTUIAssertSnapshotInvariants(c.t, snap, what)
	if c.m.quitting {
		c.t.Fatalf("%s: model marked quitting unexpectedly", what)
	}
	if c.m.focusCall != "" {
		if _, ok := c.m.attachments[c.m.focusCall]; !ok {
			c.t.Fatalf("%s: focusCall = %q has no attachment (attachments=%d)", what, c.m.focusCall, len(c.m.attachments))
		}
	}
	for _, id := range c.m.attachOrder {
		if _, ok := c.m.attachments[id]; !ok {
			c.t.Fatalf("%s: attachOrder holds %q with no attachment", what, id)
		}
	}
	if c.m.attachOrder != nil && len(c.m.attachments) != len(c.m.attachOrder) {
		c.t.Fatalf("%s: attachments=%d attachOrder=%d disagree", what, len(c.m.attachments), len(c.m.attachOrder))
	}
	c.checkOSC(what)
}

// checkView paints the frame at the current size and asserts the shell still
// occupies the terminal exactly (never one row short or long).
//
// The exact-row check alone would be satisfied by clipFrameToHeight, which
// top-trims any over-tall assembly — so the invariant it cannot see is the one
// that regressed before (a component rendering more rows than relayout reserved
// for it). Whenever relayout gave the transcript at least one row, every other
// component was already reserved out of the same height, so the pre-clip
// assembly must fit exactly; frameOverflow re-adds the rows each component
// renders to say whether it does.
func (c *tuiSoakCycle) checkView() {
	v := c.checkOSCView("checkView")
	content := stripANSI(v.Content)
	rows := strings.Split(content, "\n")
	if frameReservesTranscript(&c.m) {
		if overflow := frameOverflow(&c.m); overflow > 0 {
			_, parts := frameAssemblyRows(&c.m)
			c.t.Fatalf("soak tui: assembly overflows the terminal by %d rows while relayout reserved %d transcript rows (w=%d h=%d running=%v compact=%+v panel=%v panelHeight=%d ch=%d queueRows=%d sub=%d askRows=%d focus=%q): %s",
				overflow, c.m.transcript.viewportHeight(), c.m.width, c.m.height, c.m.running, c.m.compacting,
				c.m.statusPanel.section, c.m.statusPanelHeight(), c.m.input.Height(), promptQueueRows(c.m.queuedPrompts()),
				c.m.bottomChromeHeight(), c.m.ask.rows(c.m.theme, c.m.width, c.m.height), c.m.focusCall,
				strings.Join(parts, " "))
		}
	}
	if c.m.width > 0 && c.m.height > 0 && len(rows) != c.m.height {
		parts := []string{
			fmt.Sprintf("transcript=%d", strings.Count(c.m.transcript.view(), "\n")+1),
			fmt.Sprintf("subagents=%d", strings.Count(c.m.renderSubagentStatus(c.m.width, c.m.bottomChromeLayout(), time.Now()), "\n")+1),
			fmt.Sprintf("ask=%d", strings.Count(c.m.ask.view(c.m.theme, c.m.width, c.m.height), "\n")+1),
			fmt.Sprintf("picker=%d", strings.Count(c.m.picker.view(c.m.width), "\n")+1),
			fmt.Sprintf("model=%d", strings.Count(c.m.modelPicker.view(c.m.width), "\n")+1),
			fmt.Sprintf("skill=%d", strings.Count(c.m.skillPicker.view(c.m.width), "\n")+1),
			fmt.Sprintf("arg=%d", strings.Count(c.m.skillArgForm.view(c.m.width), "\n")+1),
			fmt.Sprintf("mcp=%d", strings.Count(c.m.mcpPicker.view(c.m.width), "\n")+1),
			fmt.Sprintf("menu=%d", strings.Count(c.m.menu.view(c.m.width), "\n")+1),
			fmt.Sprintf("queue=%d", strings.Count(c.m.theme.System.Render(promptQueueView(c.m.queuedPrompts(), c.m.width, c.m.compacting.active)), "\n")+1),
			fmt.Sprintf("chips=%d", strings.Count(c.m.skillChips(c.m.width), "\n")+1),
			fmt.Sprintf("input=%d", strings.Count(c.m.input.View(), "\n")+1),
			fmt.Sprintf("drawer=%d", strings.Count(c.m.statusPanelView(c.m.width), "\n")+1),
			fmt.Sprintf("status=%d", strings.Count(c.m.statusBar.Render(c.m.width, c.m.statusPanel.section), "\n")+1),
		}
		for i, r := range rows {
			if i < 3 || i >= len(rows)-3 {
				parts = append(parts, fmt.Sprintf("row[%d]=%q", i, r))
			}
		}
		c.t.Fatalf("soak tui: frame has %d rows, want %d (w=%d h=%d running=%v compact=%+v panel=%v panelRows=%d panelHeight=%d vp=%d ch=%d menuRows=%d queueRows=%d sub=%d askRows=%d picker=%d model=%d skill=%d arg=%d mcp=%d chips=%d focus=%q) components: %s",
			len(rows), c.m.height, c.m.width, c.m.height, c.m.running, c.m.compacting, c.m.statusPanel.section,
			len(c.m.statusPanelRows()), c.m.statusPanelHeight(), c.m.transcript.viewportHeight(), c.m.input.Height(),
			c.m.menu.rows(), promptQueueRows(c.m.queuedPrompts()), c.m.bottomChromeHeight(), c.m.ask.rows(c.m.theme, c.m.width, c.m.height),
			c.m.picker.rows(), c.m.modelPicker.rows(), c.m.skillPicker.rows(), c.m.skillArgForm.rows(), c.m.mcpPicker.rows(), c.m.skillChipsRows(), c.m.focusCall,
			strings.Join(parts, " "))
	}
}

// waitFor drains pump messages into the model until cond holds (or the budget
// expires), so a directed scenario can wait for a real host exchange without
// losing frames the random loop would otherwise see.
func (c *tuiSoakCycle) waitFor(what string, cond func() bool) {
	c.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			c.t.Fatalf("soak tui: timed out waiting for %s (running=%v compacting=%+v panel=%v focus=%q snap=%+v)",
				what, c.m.running, c.m.compacting, c.m.statusPanel.section, c.m.focusCall, c.h.Snapshot())
		}
		select {
		case msg := <-c.pump.msgs:
			if msg != nil {
				c.applyMsg(msg)
				c.ctr.msgs++
			}
		case <-time.After(5 * time.Millisecond):
		}
	}
	c.checkInvariants(what)
}

// submitLine types line into the composer and presses Enter.
func (c *tuiSoakCycle) submitLine(line string) {
	c.m.input.SetValue(line)
	c.applyMsg(tea.KeyPressMsg{Code: tea.KeyEnter})
}

// directed runs one deterministic feature scenario on the fresh cycle.
func (c *tuiSoakCycle) directed(seq int) {
	switch seq % 5 {
	case 0:
		c.directedCompactionSticky()
	case 1:
		c.directedReloadAndChips()
	case 2:
		c.directedSaveWarning()
	case 3:
		c.directedToolView()
	case 4:
		c.directedOSC()
	}
	c.checkInvariants(fmt.Sprintf("directed scenario %d", seq))
}

// directedCompactionSticky covers the TUI's sticky compacting state: a failed
// attempt keeps the gate up with the failure text, read-only commands remain
// available, and Enter retries through the real host, whose no-op compaction
// resolves the state.
func (c *tuiSoakCycle) directedCompactionSticky() {
	c.applyMsg(compactDoneMsg{err: errors.New("soak summarizer down")})
	if !c.m.compacting.active || c.m.compacting.attempt != 1 || c.m.compacting.lastErr == "" {
		c.t.Fatalf("compactDoneMsg(err) left compacting=%+v, want active attempt 1 with lastErr", c.m.compacting)
	}
	if v := c.checkOSCView("sticky compaction failure"); v.ProgramStatus == nil ||
		v.ProgramStatus.State != tea.ProgramStateBlocked || v.ProgramStatus.Kind != "" ||
		v.ProgramStatus.Message != programStatusMsgCompaction {
		c.t.Fatalf("compaction failure status = %+v, want blocked with the compaction message", v.ProgramStatus)
	}
	if !c.m.compactingOwnsKeyboard() {
		c.t.Fatal("a failed manual compaction should own the keyboard")
	}
	frame := screenTextOf(c.m)
	if !strings.Contains(frame, "compaction failed (attempt 1): soak summarizer down") {
		c.t.Fatalf("sticky failure row missing:\n%s", frame)
	}
	if !strings.Contains(frame, "Enter retries") {
		c.t.Fatalf("sticky retry hint missing:\n%s", frame)
	}
	// Read-only reports are admitted between attempts and must not resolve the state.
	c.submitLine("/status")
	if !c.m.compacting.active {
		c.t.Fatal("/status ended the sticky compaction state")
	}
	// Empty Enter is the retry key; the real host answers with a no-op success.
	c.m.input.Clear()
	c.applyMsg(tea.KeyPressMsg{Code: tea.KeyEnter})
	if !c.m.running {
		c.t.Fatal("Enter on a failed compaction should start another attempt")
	}
	c.waitFor("compaction retry to settle", func() bool {
		return !c.m.compacting.active && !c.m.running && c.h.Snapshot().Operation == agenthost.OpIdle
	})
	text := transcriptText(c.m.transcript)
	if !strings.Contains(text, "nothing to compact") {
		c.t.Fatalf("retry success summary missing:\n%s", text)
	}
	// Cover the other compaction route too: a host Compaction frame folds the
	// before/after accounting into the readout and appends the checkpoint card.
	// The no-op retry above emits no event, so without this frame the soak's
	// compactions counter would stay zero forever and the event-card path would
	// never be exercised.
	c.applyMsg(hostEventMsg{ev: agenthost.Compaction{RunID: "run-1", Ev: agentcore.CompactionEvent{
		Reason:          "threshold",
		TokensBefore:    4000,
		TokensAfter:     1200,
		SummarizedCount: 6,
		KeptCount:       2,
		Summary:         "## Goal\nsoak compaction checkpoint",
	}}})
	if c.ctr.compactions == 0 {
		c.t.Fatal("host Compaction frame did not increment the compaction counter")
	}
	if card := c.m.lastToolCard; card == nil || !strings.Contains(cardResponseText(card), "soak compaction checkpoint") {
		c.t.Fatalf("compaction checkpoint card body missing:\n%s", screenTextOf(c.m))
	}
	c.ctr.compactRetries++
}

// directedReloadAndChips covers the explicit /reload path (summary, catalog
// refresh, pruning chips whose skill disappeared), then arms the automatic
// reload and proves a prompt submitted while the config changed still runs and
// reports the ReloadNotice.
func (c *tuiSoakCycle) directedReloadAndChips() {
	before := c.reloader.reloadCount()
	c.reloader.setSkills([]*runtime.Skill{soakTuiSkill("soak-two"), soakTuiSkill("soak-three")})
	c.reloader.setSummary("soak chips reload")
	c.reloader.setChanged(false)
	c.m.setSelectedSkills([]selectedSkill{{Name: "soak-one", Args: []string{"arg"}}})
	c.m.relayout()

	c.submitLine("/reload")
	if !c.m.running {
		c.t.Fatal("/reload should mark the model running while it completes")
	}
	c.waitFor("explicit reload with chip pruning", func() bool {
		return c.reloader.reloadCount() > before && !c.m.running && c.h.Snapshot().Operation == agenthost.OpIdle
	})
	if len(c.m.selectedSkills) != 0 {
		c.t.Fatalf("selectedSkills = %+v after a reload removed soak-one, want none", c.m.selectedSkills)
	}
	if _, ok := c.h.SkillDetail("soak-one"); ok {
		c.t.Fatal("SkillDetail(soak-one) still resolves after the reload removed it")
	}
	if _, ok := c.h.SkillDetail("soak-three"); !ok {
		c.t.Fatal("SkillDetail(soak-three) missing after the reload added it")
	}
	if text := transcriptText(c.m.transcript); !strings.Contains(text, "soak chips reload") {
		c.t.Fatalf("reload summary missing from transcript:\n%s", text)
	}
	c.ctr.reloads++

	// Automatic reload ahead of a turn: ReloadNotice frame, then the prompt runs.
	before = c.reloader.reloadCount()
	reqBefore := c.gw.requestCount()
	c.reloader.setChanged(true)
	c.reloader.setSummary("soak auto reload")
	c.submitLine("soak prompt after auto reload")
	if !c.m.running {
		c.t.Fatal("a prompt pending an auto reload should mark the model running")
	}
	c.waitFor("auto reload and pending prompt", func() bool {
		return c.reloader.reloadCount() > before && !c.m.running &&
			c.h.Snapshot().Operation == agenthost.OpIdle && c.gw.requestCount() > reqBefore
	})
	if text := transcriptText(c.m.transcript); !strings.Contains(text, "configuration reloaded") {
		c.t.Fatalf("auto reload notice missing from transcript:\n%s", text)
	}
	c.ctr.reloads++
}

// directedSaveWarning covers the G08 split through the whole front-end: a
// failing session persist ends the run normally and reports the save warning
// beside the answer; clearing the failure makes the next run clean and gives
// the host a resume hint again.
func (c *tuiSoakCycle) directedSaveWarning() {
	c.store.setFailBranch(errors.New("soak disk full"))
	reqBefore := c.gw.requestCount()
	c.submitLine("soak save warning prompt")
	c.waitFor("save warning run", func() bool {
		return !c.m.running && c.h.Snapshot().Operation == agenthost.OpIdle &&
			c.gw.requestCount() > reqBefore &&
			strings.Contains(transcriptText(c.m.transcript), "Session save failed: soak disk full")
	})
	if text := transcriptText(c.m.transcript); strings.Contains(text, "Run ended:") {
		c.t.Fatalf("a save warning must not be reported as a run failure:\n%s", text)
	}
	if hint := c.h.ResumeHint(); hint != "" {
		c.t.Fatalf("ResumeHint = %q after a failed save, want empty", hint)
	}
	if rec := c.m.programResume(); rec != nil {
		c.t.Fatalf("programResume() = %+v after a failed save, want nil", rec)
	}
	c.checkOSCView("after failed save")

	c.store.clearFailures()
	reqBefore = c.gw.requestCount()
	c.submitLine("soak clean save prompt")
	c.waitFor("clean save run", func() bool {
		return !c.m.running && c.h.Snapshot().Operation == agenthost.OpIdle && c.gw.requestCount() > reqBefore
	})
	if hint := c.h.ResumeHint(); hint == "" {
		c.t.Fatal("ResumeHint is empty after a clean save")
	}
	if rec := c.m.programResume(); rec == nil {
		c.t.Fatal("programResume() = nil after a clean save, want an OSC 7577 record")
	}
	c.checkOSCView("after clean save")
	c.ctr.saveChecks++
}

// directedToolView covers the tool-interaction surface end to end: the card
// renders the view text for an unknown Kind (the framework's degrade rule), the
// keyboard is handed to the focused attachment and returned, and Esc detaches a
// live panel without interrupting the run.
func (c *tuiSoakCycle) directedToolView() {
	reqBefore := c.gw.requestCount()
	c.submitLine("[tool] soak directed view")
	c.waitFor("tool view focus", func() bool {
		if c.m.focusCall == "" {
			return false
		}
		card, ok := c.m.toolCards[c.m.focusCall]
		return ok && card.viewText == "soak view text"
	})
	card := c.m.toolCards[c.m.focusCall]
	if !strings.Contains(stripANSI(card.render(c.m.theme, 70)), "soak view text") {
		c.t.Fatalf("unknown-Kind ToolView text missing from the card:\n%s", stripANSI(card.render(c.m.theme, 70)))
	}
	c.applyMsg(tea.KeyPressMsg{Code: 'x', Text: "x"})
	c.applyMsg(tea.KeyPressMsg{Code: tea.KeyEnter})
	c.waitFor("tool view run completion", func() bool {
		return c.m.focusCall == "" && !c.m.running && c.h.Snapshot().Operation == agenthost.OpIdle &&
			c.gw.requestCount() > reqBefore
	})
	if len(c.m.attachments) != 0 || len(c.m.attachOrder) != 0 {
		c.t.Fatalf("Attachments left after the tool run: %d/%d", len(c.m.attachments), len(c.m.attachOrder))
	}
	text := transcriptText(c.m.transcript)
	if !strings.Contains(text, "soak view done: x,enter") && !strings.Contains(text, "soak gateway reply after tool") {
		// The tool result text lives on the card body rather than the block's
		// text on some paths; both representations are acceptable evidence the
		// key handoff reached the tool.
		if !strings.Contains(screenTextOf(c.m), "soak gateway reply after tool") {
			c.t.Fatalf("key handoff result missing:\n%s", text)
		}
	}

	// A second call: Esc detaches the panel; the run continues to its text reply.
	reqBefore = c.gw.requestCount()
	c.submitLine("[tool] soak directed detach")
	c.waitFor("second tool attachment", func() bool {
		return c.m.focusCall != "" && c.m.toolCards[c.m.focusCall] != nil
	})
	c.applyMsg(tea.KeyPressMsg{Code: tea.KeyEscape})
	if c.m.focusCall != "" {
		c.t.Fatalf("Esc left focusCall = %q, want the composer", c.m.focusCall)
	}
	c.waitFor("detached tool run completion", func() bool {
		return !c.m.running && c.h.Snapshot().Operation == agenthost.OpIdle && c.gw.requestCount() > reqBefore
	})
	if len(c.m.attachments) != 0 || len(c.m.attachOrder) != 0 {
		c.t.Fatalf("Attachments left after detach: %d/%d", len(c.m.attachments), len(c.m.attachOrder))
	}
	c.ctr.toolViews++
}

// soakTUIAssertSnapshotInvariants checks the host snapshot's derived predicates
// against the Operation truth table, so any loss of atomicity between the
// display projection and the control predicates fails the soak immediately.
func soakTUIAssertSnapshotInvariants(t *testing.T, s agenthost.Snapshot, what string) {
	t.Helper()
	want := struct{ busy, running, queue, compact bool }{
		busy: s.Operation == agenthost.OpPrompt || s.Operation == agenthost.OpAutoCompact ||
			s.Operation == agenthost.OpCompactAttempt || s.Operation == agenthost.OpReload ||
			s.Operation == agenthost.OpAutoReload || s.Operation == agenthost.OpRebuild ||
			s.Operation == agenthost.OpMCP || s.Operation == agenthost.OpFetch ||
			s.Operation == agenthost.OpNewResume,
		running: s.Operation == agenthost.OpPrompt || s.Operation == agenthost.OpAutoCompact,
		queue: s.Operation != agenthost.OpReload && s.Operation != agenthost.OpRebuild &&
			s.Operation != agenthost.OpMCP && s.Operation != agenthost.OpFetch &&
			s.Operation != agenthost.OpNewResume,
		compact: s.Operation == agenthost.OpCompactAttempt || s.Operation == agenthost.OpAttemptsBetween,
	}
	if s.Busy != want.busy || s.Running != want.running || s.InputQueueable != want.queue || s.CompactOwnsKeyboard != want.compact {
		t.Fatalf("%s: operation %q published (busy=%v running=%v queueable=%v compact=%v), want (%v %v %v %v)",
			what, s.Operation, s.Busy, s.Running, s.InputQueueable, s.CompactOwnsKeyboard,
			want.busy, want.running, want.queue, want.compact)
	}
	switch s.Operation {
	case agenthost.OpAutoCompact, agenthost.OpCompactAttempt, agenthost.OpAttemptsBetween:
		if !s.Gate.Active {
			t.Fatalf("%s: operation %q without an active gate: %+v", what, s.Operation, s.Gate)
		}
	default:
		if s.Gate.Active {
			t.Fatalf("%s: operation %q carries an active gate: %+v", what, s.Operation, s.Gate)
		}
	}
}

// soakTuiAssertSlashProjection checks the P5 projection against the real host
// catalog: /help's rendered row set and the autocomplete menu both come from
// visibleCommands, the REPL-only builtins are dropped, the TUI-only pair is
// present, and the user template created in PIGO_HOME/commands passes through.
func soakTuiAssertSlashProjection(c *tuiSoakCycle) {
	c.t.Helper()
	all := c.h.Commands()
	if len(all) == 0 {
		c.t.Fatal("the host published no commands")
	}
	visible := visibleCommands(all)
	names := make(map[string]bool, len(visible))
	for _, cmd := range visible {
		names[cmd.Name] = true
	}
	for _, name := range tuiImplementedBuiltins {
		if !names[name] {
			c.t.Errorf("visible slash projection is missing implemented builtin /%s", name)
		}
	}
	for _, name := range replOnlyBuiltins {
		if names[name] {
			c.t.Errorf("visible slash projection exposed REPL-only builtin /%s", name)
		}
	}
	for _, name := range []string{"rebuild", "memory"} {
		if !names[name] {
			c.t.Errorf("visible slash projection is missing TUI-only /%s", name)
		}
	}
	if !names[soakTuiCommandName] {
		c.t.Errorf("dynamic user command /%s is missing from the projection", soakTuiCommandName)
	}
	foundDynamic := false
	for _, cmd := range visible {
		if cmd.Name == soakTuiCommandName {
			foundDynamic = true
			if cmd.SourceLabel == builtinSourceLabel {
				c.t.Errorf("user command /%s is labelled builtin", soakTuiCommandName)
			}
		}
	}
	if !foundDynamic {
		c.t.Errorf("user command /%s never reached the visible catalog", soakTuiCommandName)
	}

	// The /help row set is exactly the projection's rendered help.
	help := renderCommandHelp(visible)
	if !strings.Contains(help, "/"+soakTuiCommandName) || !strings.Contains(help, "/rebuild") || !strings.Contains(help, "/memory") {
		c.t.Errorf("rendered /help is missing projected commands:\n%s", help)
	}

	// The slash menu must list the same projection (including the TUI-only and
	// dynamic rows) and must not offer a REPL-only builtin.
	c.m.input.SetValue("/")
	c.m.refreshMenu()
	if !c.m.menu.active {
		c.t.Fatal("typing / did not open the slash menu")
	}
	menu := make(map[string]bool, len(c.m.menu.filtered))
	for _, cmd := range c.m.menu.filtered {
		menu[cmd.Name] = true
	}
	for _, want := range []string{"help", "model", "rebuild", "memory", soakTuiCommandName} {
		if !menu[want] {
			c.t.Errorf("slash menu is missing /%s (has %v)", want, menu)
		}
	}
	for _, name := range replOnlyBuiltins {
		if menu[name] {
			c.t.Errorf("slash menu offered REPL-only /%s", name)
		}
	}
	// Restore the composer: the projection check is not an operator action.
	c.m.menu.close()
	c.m.input.Clear()
	c.m.relayout()
}

// soakTUIAction performs one random operator action, honouring whichever layer
// currently owns the keyboard (ask panel, compacting gate, pickers, a tool
// view, an open status drawer, the composer).
func soakTUIAction(c *tuiSoakCycle) {
	switch {
	case c.m.ask != nil:
		c.ctr.askActions++
		if c.rng.Intn(4) == 0 {
			c.ctr.askCancels++
			c.applyMsg(tea.KeyPressMsg{Code: tea.KeyEscape})
			return
		}
		if c.rng.Intn(2) == 0 {
			soakType(c.applyMsg, "soak")
		}
		for i := 0; i < 2 && c.m.ask != nil; i++ {
			c.applyMsg(tea.KeyPressMsg{Code: tea.KeyEnter})
		}
		return

	case c.m.compactingOwnsKeyboard():
		soakCompactingAction(c)
		return

	case !c.m.running && c.m.modelPicker.active:
		soakModelPickerAction(c)
		return

	case !c.m.running && c.m.skillArgForm.active:
		soakSkillArgAction(c)
		return

	case !c.m.running && c.m.skillPicker.active:
		soakSkillPickerAction(c)
		return

	case !c.m.running && c.m.mcpPicker.active:
		soakMCPPickerAction(c)
		return

	case !c.m.running && c.m.picker.active:
		soakResumePickerAction(c)
		return
	}

	if c.m.focusCall != "" {
		soakToolAction(c)
		return
	}
	if c.m.running && c.rng.Intn(6) == 0 {
		c.ctr.interrupts++
		c.applyMsg(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
		return
	}
	if c.m.statusPanel.open() && c.rng.Intn(2) == 0 {
		soakDrawerAction(c)
		return
	}
	soakGeneralAction(c)
}

func soakCompactingAction(c *tuiSoakCycle) {
	c.ctr.compactionActions++
	inFlight := c.m.compactAttemptInFlight()
	switch c.rng.Intn(7) {
	case 0, 1:
		if !inFlight {
			c.m.input.Clear()
			c.applyMsg(tea.KeyPressMsg{Code: tea.KeyEnter}) // retry
		}
	case 2:
		if inFlight {
			c.applyMsg(tea.KeyPressMsg{Code: tea.KeyEscape}) // abort attempt, stay gated
		}
	case 3:
		if !inFlight {
			soakType(c.applyMsg, "/status")
			c.applyMsg(tea.KeyPressMsg{Code: tea.KeyEnter})
		}
	case 4:
		if !inFlight {
			soakType(c.applyMsg, "soak queued while compacting")
			c.applyMsg(tea.KeyPressMsg{Code: tea.KeyEnter})
		}
	case 5:
		if !inFlight {
			soakType(c.applyMsg, "/help")
			c.applyMsg(tea.KeyPressMsg{Code: tea.KeyEnter})
		}
	}
}

func soakModelPickerAction(c *tuiSoakCycle) {
	c.ctr.pickers++
	apply := c.applyMsg
	if len(c.m.modelPicker.filtered) == 0 {
		apply(tea.KeyPressMsg{Code: tea.KeyEscape})
		return
	}
	switch c.rng.Intn(5) {
	case 0:
		apply(tea.KeyPressMsg{Code: tea.KeyEscape})
		return
	case 1:
		apply(tea.KeyPressMsg{Code: tea.KeyDown})
		return
	case 2:
		apply(tea.KeyPressMsg{Code: tea.KeyUp})
		return
	case 3:
		soakType(apply, "soak-tui")
	}
	// Never let a random Enter switch to a public preset: only our private
	// loopback models are safe to select in a hermetic soak.
	safe := len(c.m.modelPicker.filtered) > 0
	for _, ch := range c.m.modelPicker.filtered {
		if ch.ID != soakTuiModelA && ch.ID != soakTuiModelB {
			safe = false
			break
		}
	}
	if safe && c.rng.Intn(4) != 0 {
		apply(tea.KeyPressMsg{Code: tea.KeyEnter})
		c.ctr.modelSwitches++
		return
	}
	apply(tea.KeyPressMsg{Code: tea.KeyEscape})
}

func soakSkillArgAction(c *tuiSoakCycle) {
	c.ctr.skillActions++
	switch c.rng.Intn(5) {
	case 0:
		c.applyMsg(tea.KeyPressMsg{Code: tea.KeyEscape})
	case 1:
		c.applyMsg(tea.KeyPressMsg{Code: tea.KeyTab})
	case 2:
		soakType(c.applyMsg, "soakarg")
	case 3:
		c.applyMsg(tea.KeyPressMsg{Code: tea.KeyBackspace})
	default:
		c.applyMsg(tea.KeyPressMsg{Code: tea.KeyEnter})
	}
}

func soakSkillPickerAction(c *tuiSoakCycle) {
	c.ctr.skillActions++
	switch c.rng.Intn(6) {
	case 0:
		c.applyMsg(tea.KeyPressMsg{Code: tea.KeyEscape})
	case 1:
		c.applyMsg(tea.KeyPressMsg{Code: tea.KeyDown})
	case 2:
		c.applyMsg(tea.KeyPressMsg{Code: tea.KeyUp})
	case 3:
		c.applyMsg(tea.KeyPressMsg{Code: tea.KeySpace, Text: " "})
	case 4:
		soakType(c.applyMsg, "soak")
	default:
		c.applyMsg(tea.KeyPressMsg{Code: tea.KeyEnter})
	}
}

func soakMCPPickerAction(c *tuiSoakCycle) {
	if c.m.mcpPicker.active {
		c.ctr.mcpActions++
	}
	switch c.rng.Intn(5) {
	case 0:
		c.applyMsg(tea.KeyPressMsg{Code: tea.KeyEscape})
	case 1:
		c.applyMsg(tea.KeyPressMsg{Code: tea.KeyDown})
	case 2:
		c.ctr.mcpToggles++
		c.applyMsg(tea.KeyPressMsg{Code: tea.KeySpace, Text: " "})
	case 3:
		soakType(c.applyMsg, "soak")
	default:
		c.applyMsg(tea.KeyPressMsg{Code: tea.KeyEnter})
	}
}

func soakResumePickerAction(c *tuiSoakCycle) {
	c.ctr.pickers++
	switch c.rng.Intn(5) {
	case 0:
		c.applyMsg(tea.KeyPressMsg{Code: tea.KeyEscape})
	case 1:
		c.applyMsg(tea.KeyPressMsg{Code: tea.KeyDown})
	case 2:
		c.applyMsg(tea.KeyPressMsg{Code: tea.KeyUp})
	default:
		c.applyMsg(tea.KeyPressMsg{Code: tea.KeyEnter})
	}
}

func soakToolAction(c *tuiSoakCycle) {
	c.ctr.toolActions++
	if c.rng.Intn(5) == 0 {
		c.ctr.toolDetaches++
		c.applyMsg(tea.KeyPressMsg{Code: tea.KeyEscape})
		return
	}
	c.ctr.toolKeys++
	if c.rng.Intn(4) == 0 {
		c.applyMsg(tea.KeyPressMsg{Code: tea.KeyEnter})
		return
	}
	r := rune('a' + c.rng.Intn(26))
	c.applyMsg(tea.KeyPressMsg{Code: r, Text: string(r)})
}

func soakDrawerAction(c *tuiSoakCycle) {
	c.ctr.drawerActions++
	switch c.rng.Intn(8) {
	case 0:
		c.applyMsg(tea.KeyPressMsg{Code: tea.KeyEscape})
	case 1:
		c.applyMsg(tea.KeyPressMsg{Code: tea.KeyUp})
	case 2:
		c.applyMsg(tea.KeyPressMsg{Code: tea.KeyDown})
	case 3:
		c.applyMsg(tea.KeyPressMsg{Code: tea.KeyPgUp})
	case 4:
		c.applyMsg(tea.KeyPressMsg{Code: tea.KeyPgDown})
	case 5:
		c.applyMsg(tea.KeyPressMsg{Code: tea.KeyHome})
	case 6:
		c.applyMsg(tea.KeyPressMsg{Code: tea.KeyEnd})
	default:
		soakDrawerClickRow(c)
	}
}

// soakDrawerClickRow clicks a visible drawer row whose action is safe for a
// hermetic soak: thinking switches, MCP toggles (loopback), the context
// compact action and informational rows are all local; a model row is clicked
// only when it names one of the private loopback models.
func soakDrawerClickRow(c *tuiSoakCycle) {
	rows := c.m.statusPanelRows()
	if len(rows) == 0 || c.m.height <= 0 {
		c.applyMsg(tea.KeyPressMsg{Code: tea.KeyEscape})
		return
	}
	start, end := c.m.statusPanelWindow(rows)
	var candidates []int
	for i := start; i < end; i++ {
		switch rows[i].action {
		case rowSwitchModel:
			if rows[i].value == soakTuiModelA || rows[i].value == soakTuiModelB {
				candidates = append(candidates, i)
			}
		default:
			candidates = append(candidates, i)
		}
	}
	if len(candidates) == 0 {
		c.applyMsg(tea.KeyPressMsg{Code: tea.KeyEscape})
		return
	}
	i := candidates[c.rng.Intn(len(candidates))]
	top := c.m.height - 1 - c.m.statusPanelHeight()
	y := top + 1 + (i - start)
	c.applyMsg(tea.MouseClickMsg{X: 2, Y: y, Button: tea.MouseLeft})
}

// soakClickBarSection clicks the status-bar block that opens section, using the
// bar's own hit map so the soak clicks where the UI says the block is.
func soakClickBarSection(c *tuiSoakCycle) {
	width := c.m.contentWidth()
	sections := []statusSection{sectionModel, sectionThinking, sectionSkills, sectionMCP, sectionContext, sectionFiles}
	var open []statusSection
	for _, sec := range sections {
		for x := 0; x < width; x++ {
			if got, ok := c.m.statusBar.sectionAt(x, width, c.m.statusPanel.section); ok && got == sec {
				open = append(open, sec)
				break
			}
		}
	}
	if len(open) == 0 || c.m.height <= 0 {
		return
	}
	sec := open[c.rng.Intn(len(open))]
	for x := 0; x < width; x++ {
		if got, ok := c.m.statusBar.sectionAt(x, width, c.m.statusPanel.section); ok && got == sec {
			c.ctr.drawerActions++
			c.applyMsg(tea.MouseClickMsg{X: x, Y: c.m.height - 1, Button: tea.MouseLeft})
			return
		}
	}
}

func soakGeneralAction(c *tuiSoakCycle) {
	apply := c.applyMsg
	switch roll := c.rng.Intn(100); {
	case roll < 3:
		// Flip the session store's write failure: a run ending while it is armed
		// reports Done.SaveWarning and the TUI prints "Session save failed: …".
		if c.store.toggleFailBranch() {
			c.ctr.faultToggles++
		}
	case roll < 6:
		c.reloader.setChanged(true)
		c.ctr.reloadToggles++
	case roll < 16:
		soakClickBarSection(c)
	case roll < 24:
		c.ctr.nav++
		keys := []tea.KeyPressMsg{
			{Code: tea.KeyPgUp},
			{Code: tea.KeyPgDown},
			{Code: tea.KeyUp, Mod: tea.ModAlt},
			{Code: tea.KeyDown, Mod: tea.ModAlt},
			{Code: tea.KeyUp},
			{Code: tea.KeyDown},
			{Code: 'o', Mod: tea.ModCtrl},
		}
		apply(keys[c.rng.Intn(len(keys))])
	case roll < 31:
		c.ctr.resizes++
		apply(tea.WindowSizeMsg{Width: 50 + c.rng.Intn(70), Height: 10 + c.rng.Intn(30)})
	case roll < 70:
		c.ctr.prompts++
		prompts := []string{
			fmt.Sprintf("soak prompt %d", c.rng.Intn(10000)),
			fmt.Sprintf("[ask] soak question %d", c.rng.Intn(1000)),
			fmt.Sprintf("[tool] soak view %d", c.rng.Intn(1000)),
			fmt.Sprintf("[slow] soak slow %d", c.rng.Intn(1000)),
			fmt.Sprintf("[error] soak error %d", c.rng.Intn(1000)),
		}
		soakType(apply, prompts[c.rng.Intn(len(prompts))])
		apply(tea.KeyPressMsg{Code: tea.KeyEnter})
	case roll < 93:
		c.ctr.slash++
		commands := []string{
			"/help", "/status", "/session", "/perf", "/models", "/models fetch",
			"/model", "/model " + soakTuiModelA, "/model " + soakTuiModelB,
			"/think", "/think high", "/think low",
			"/jobs", "/mcp", "/mcp " + soakTuiMCPName + " on", "/mcp " + soakTuiMCPName + " off",
			"/skill", "/skill clear", "/skill soak-one", "/skill soak-two 42",
			"/reload", "/rebuild", "/new", "/compact", "/resume",
			"/sh echo soak", "/" + soakTuiCommandName + " random-arg",
		}
		soakType(apply, commands[c.rng.Intn(len(commands))])
		apply(tea.KeyPressMsg{Code: tea.KeyEnter})
	default:
		// Deliberately do nothing: let the host frames flow.
	}
}

func soakType(apply func(tea.Msg), text string) {
	for _, r := range text {
		apply(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
}
