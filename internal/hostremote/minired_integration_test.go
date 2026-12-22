package hostremote

// Integration tests for the adapter over the real stack: the hostmanager
// state machine, the hosthttp transport (POST /v2/rpc + SSE with Bearer auth)
// and the hostclient HTTP transport. The session host is a small scripted
// agenthost.Host so the tests can publish exactly the frames a scenario needs.
//
// What is pinned here is what the unit tests cannot show: a host.issueToken
// value really authenticates a second connection, a session-scoped token is
// refused by the real gate, an observer attached mid-turn sees the in-flight
// partial without duplicating what the owner already printed, a resync over the
// SSE stream re-derives nothing the front-end already has, an observer's Close
// detaches instead of closing, and a session switch swaps the cursor and
// restores history.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostclient"
	"github.com/roberChen/pigo/internal/hosthttp"
	"github.com/roberChen/pigo/internal/hostmanager"
	"github.com/roberChen/pigo/internal/hostpath"
	"github.com/roberChen/pigo/internal/runtime"
	"github.com/roberChen/pigo/internal/trust"
)

// ---------- scripted session host ----------

type scriptHost struct {
	mu        sync.Mutex
	events    chan agenthost.Event
	snap      agenthost.Snapshot
	cwd       string
	closed    bool
	closes    int
	submits   atomic.Int32
	lastRaw   string
	lastRawMu sync.Mutex
	// toolCalls holds the live tool calls an attachment can target (P7). It is
	// empty unless a test registers one with addToolCall.
	toolCalls map[string]*scriptToolCall
	// prompter and approver are the manager's own reverse-request seams
	// (cfg.Prompter / cfg.Approver), captured at construction so a test can
	// drive permission.request and ask.request through the manager the way
	// agenthost's permission gate and question tool do.
	prompter agenthost.Prompter
	approver agenthost.Approver
}

func newScriptHost(cfg hostmanager.SessionConfig) *scriptHost {
	h := &scriptHost{
		events:   make(chan agenthost.Event, 64),
		cwd:      cfg.Cwd,
		prompter: cfg.Prompter,
		approver: cfg.Approver,
	}
	h.snap = agenthost.Snapshot{
		Rev:            1,
		Session:        agenthost.SessionInfo{ID: "script", Cwd: cfg.Cwd, CreatedAt: time.Unix(1700000000, 0).UTC(), UpdatedAt: time.Unix(1700000001, 0).UTC()},
		Model:          agenthost.ModelInfo{ID: "script-model", Provider: "script"},
		Operation:      agenthost.OpIdle,
		InputQueueable: true,
		Tools:          []agenthost.ToolInfo{},
		Skills:         []agenthost.SkillRef{},
		MCP:            []agenthost.ServerStatus{},
	}
	return h
}

func (h *scriptHost) emit(ev agenthost.Event) { h.events <- ev }

// setBusy flips the scripted host between "a turn is in flight" and idle. The
// host's resume matrix reads it to decide that an ownerless session is only
// observable (§6.1), which is the case a lease recovery can land in.
func (h *scriptHost) setBusy(busy bool) {
	h.mu.Lock()
	h.snap.Busy = busy
	h.snap.Running = busy
	h.snap.Operation = agenthost.OpIdle
	if busy {
		h.snap.Operation = agenthost.OpPrompt
	}
	h.mu.Unlock()
}

func (h *scriptHost) lastPrompt() string {
	h.lastRawMu.Lock()
	defer h.lastRawMu.Unlock()
	return h.lastRaw
}

// sessionPrompter returns the manager's Prompter seam for this session: the
// question tool is handed this exact value as agenthost's asker.
func (h *scriptHost) sessionPrompter() agenthost.Prompter { return h.prompter }

// sessionApprover returns the manager's Approver seam for this session: the
// permission gate consults this exact value for a side-effect tool call.
func (h *scriptHost) sessionApprover() agenthost.Approver { return h.approver }

func (h *scriptHost) Snapshot() agenthost.Snapshot {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.snap
}

func (h *scriptHost) SubAgentsSnapshot() ([]agenthost.SubAgentSnapshot, uint64) { return nil, 0 }

func (h *scriptHost) ResumeHint() string            { return "pigo --resume script" }
func (h *scriptHost) ResumeHintBeforeClose() string { return "pigo --resume script" }

func (h *scriptHost) Commands() []agenthost.CommandInfo {
	return []agenthost.CommandInfo{{Name: "/status", Description: "show status"}}
}

func (h *scriptHost) SessionView() (agenthost.SessionView, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return agenthost.SessionView{Snapshot: h.snap}, nil
}

func (h *scriptHost) StatusReport() (string, error)   { return "status text", nil }
func (h *scriptHost) SessionReport() (string, error)  { return "session text", nil }
func (h *scriptHost) MemoryReport() (string, error)   { return "memory text", nil }
func (h *scriptHost) PerfReport(bool) (string, error) { return "perf text", nil }

func (h *scriptHost) Submit(_ context.Context, req agenthost.SubmitRequest) (agenthost.SubmitResult, error) {
	h.submits.Add(1)
	h.lastRawMu.Lock()
	h.lastRaw = req.Raw
	h.lastRawMu.Unlock()
	return agenthost.SubmitResult{State: agenthost.SubmitStarted, RunID: "r1"}, nil
}

func (h *scriptHost) Cancel() bool { return false }

func (h *scriptHost) NewSession(context.Context) (agenthost.SessionResult, error) {
	return agenthost.SessionResult{}, nil
}

func (h *scriptHost) Resume(context.Context, string) (agenthost.SessionResult, error) {
	return agenthost.SessionResult{}, nil
}

func (h *scriptHost) ListSessions(context.Context, int) ([]agenthost.SessionSummary, error) {
	return nil, nil
}

func (h *scriptHost) Close(context.Context) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil
	}
	h.closed = true
	h.closes++
	close(h.events)
	return nil
}

func (h *scriptHost) Compact(context.Context) (agenthost.CompactResult, error) {
	return agenthost.CompactResult{Applied: true}, nil
}

func (h *scriptHost) Rebuild(context.Context) (agenthost.RebuildResult, error) {
	return agenthost.RebuildResult{Summary: "rebuilt"}, nil
}

func (h *scriptHost) Reload(context.Context) (agenthost.ReloadResult, error) {
	view, _ := h.SessionView()
	return agenthost.ReloadResult{View: view}, nil
}

func (h *scriptHost) SetModel(context.Context, string) (agenthost.SetResult, error) {
	return agenthost.SetResult{Snapshot: h.Snapshot(), Text: "model set"}, nil
}

func (h *scriptHost) SetThinking(context.Context, agentcore.ThinkingLevel) (agenthost.SetResult, error) {
	return agenthost.SetResult{Snapshot: h.Snapshot(), Text: "thinking set"}, nil
}

func (h *scriptHost) SetMCP(context.Context, string, bool) (agenthost.SetResult, error) {
	return agenthost.SetResult{Snapshot: h.Snapshot()}, nil
}

func (h *scriptHost) FetchModels(context.Context) (agenthost.FetchResult, error) {
	return agenthost.FetchResult{}, nil
}

func (h *scriptHost) ListModels(context.Context) ([]agenthost.ModelChoice, error) {
	return []agenthost.ModelChoice{{Provider: "script", ID: "script-model"}}, nil
}

func (h *scriptHost) ListSkills() []agenthost.SkillRef { return nil }
func (h *scriptHost) Skills() []*runtime.Skill         { return nil }

func (h *scriptHost) SkillDetail(string) (agenthost.SkillInfo, bool) {
	return agenthost.SkillInfo{}, false
}

func (h *scriptHost) ComposePrompt(prompt string, _ []agenthost.SkillSelection) (agenthost.ComposedPrompt, error) {
	return agenthost.ComposedPrompt{Prompt: prompt, Used: []string{}, Missing: []string{}}, nil
}

func (h *scriptHost) Invoke(context.Context, string) (agenthost.Outcome, error) {
	return agenthost.Outcome{Text: "invoked", Action: true}, nil
}

func (h *scriptHost) ClearSessionGrants()     {}
func (h *scriptHost) SetDenySideEffects(bool) {}

func (h *scriptHost) HistorySnapshot() agenthost.HistorySnapshot {
	return agenthost.HistorySnapshot{History: agentcore.MessageList{}, Complete: true}
}

func (h *scriptHost) CloseResult() agenthost.CloseResult {
	return agenthost.CloseResult{Closed: true, ResumeHint: "pigo --resume script"}
}

func (h *scriptHost) CancelDetailed() agenthost.CancelResult { return agenthost.CancelResult{} }

func (h *scriptHost) AttachTool(callID string) (agenthost.ToolAttachment, error) {
	h.mu.Lock()
	call := h.toolCalls[callID]
	if call == nil {
		h.mu.Unlock()
		return agenthost.ToolAttachment{}, agenthost.ErrNoSuchCall
	}
	if call.attached {
		h.mu.Unlock()
		return agenthost.ToolAttachment{}, agenthost.ErrAttached
	}
	call.attached = true
	h.mu.Unlock()
	return agenthost.ToolAttachment{
		Views: call.views,
		Send: func(in agentcore.ToolInput) error {
			select {
			case <-call.detached:
				return agentcore.ErrDetached
			default:
			}
			select {
			case call.inputs <- in:
				return nil
			case <-call.detached:
				return agentcore.ErrDetached
			}
		},
		Detach: call.detach,
	}, nil
}

func (h *scriptHost) Events() <-chan agenthost.Event { return h.events }

// scriptFactory builds one scriptHost per session.
type scriptFactory struct {
	mu    sync.Mutex
	hosts []*scriptHost
}

func (f *scriptFactory) NewSession(_ context.Context, cfg hostmanager.SessionConfig) (agenthost.Host, error) {
	h := newScriptHost(cfg)
	f.mu.Lock()
	f.hosts = append(f.hosts, h)
	f.mu.Unlock()
	return h, nil
}

func (f *scriptFactory) last(t *testing.T) *scriptHost {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.hosts) == 0 {
		t.Fatal("no scripted session host was built")
	}
	return f.hosts[len(f.hosts)-1]
}

// ---------- minired fixture ----------

type minired struct {
	t        *testing.T
	mgr      *hostmanager.Manager
	srv      *hosthttp.Server
	factory  *scriptFactory
	cwd      string
	ownerTok string
	obsTok   string
	baseURL  string
	// clientDir is the state directory connect hands hostclient.Connect.
	// newMiniredCycle points it at a directory under the fixture root; empty
	// falls back to a fresh t.TempDir() per connection.
	clientDir string
}

// newMinired builds the fixture on a private PIGO_HOME and registers its
// teardown with t.Cleanup, which is what the single-shot integration tests
// want.
func newMinired(t *testing.T, mutate ...func(*hostmanager.Config)) *minired {
	t.Helper()
	t.Setenv("PIGO_HOME", t.TempDir())
	m, teardown := newMiniredCycle(t, t.TempDir(), mutate...)
	t.Cleanup(teardown)
	return m
}

// newMiniredCycle builds one manager + hosthttp server + scripted session-host
// factory under root and returns the fixture with the teardown that shuts it
// down. Nothing is registered with t.Cleanup: the soak's per-cycle fixture owns
// the teardown so a long run does not keep every manager, listener and
// goroutine alive until the test returns.
func newMiniredCycle(t *testing.T, root string, mutate ...func(*hostmanager.Config)) (*minired, func()) {
	t.Helper()
	cwd := filepath.Join(root, "cwd")
	sessionsDir := filepath.Join(root, "sessions")
	httpDir := filepath.Join(root, "http")
	clientDir := filepath.Join(root, "client")
	for _, dir := range []string{cwd, sessionsDir, httpDir, clientDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("newMiniredCycle: mkdir %s: %v", dir, err)
		}
	}

	trustMgr, err := trust.NewManager(filepath.Join(root, "trust.json"))
	if err != nil {
		t.Fatalf("trust.NewManager: %v", err)
	}
	factory := &scriptFactory{}
	cfg := hostmanager.Config{
		SessionsDir:   sessionsDir,
		Trust:         trustMgr,
		Factory:       factory,
		StartupCwd:    cwd,
		AllowedCwds:   []string{cwd},
		Limits:        hostapi.DefaultLimits(),
		SweepInterval: time.Hour,
		StateDebounce: 5 * time.Millisecond,
		Diagf:         func(string, ...any) {},
	}
	for _, fn := range mutate {
		fn(&cfg)
	}
	mgr, err := hostmanager.New(cfg)
	if err != nil {
		t.Fatalf("hostmanager.New: %v", err)
	}
	ownerTok, err := hostpath.NewToken()
	if err != nil {
		t.Fatalf("owner token: %v", err)
	}
	obsTok, err := hostpath.NewToken()
	if err != nil {
		t.Fatalf("observer token: %v", err)
	}
	srv, err := hosthttp.New(hosthttp.Config{
		Manager:       mgr,
		Dir:           httpDir,
		OwnerToken:    ownerTok,
		ObserverToken: obsTok,
		Diagf:         func(string, ...any) {},
	})
	if err != nil {
		t.Fatalf("hosthttp.New: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("hosthttp.Start: %v", err)
	}
	teardown := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		mgr.Shutdown(ctx, hostapi.ShutdownReasonShutdown)
		srv.Wait()
		_ = srv.Close()
	}
	return &minired{
		t:         t,
		mgr:       mgr,
		srv:       srv,
		factory:   factory,
		cwd:       cwd,
		ownerTok:  ownerTok,
		obsTok:    obsTok,
		baseURL:   srv.Scheme() + "://" + srv.Addr(),
		clientDir: clientDir,
	}, teardown
}

// connect opens one HTTP transport connection presenting token.
func (m *minired) connect(token string) *hostclient.Client {
	m.t.Helper()
	dir := m.clientDir
	if dir == "" {
		dir = m.t.TempDir()
	}
	c, err := hostclient.Connect(hostclient.Options{
		Dir:         dir,
		Transport:   hostclient.TransportHTTP,
		URL:         m.baseURL,
		Token:       token,
		Client:      "hostremote-integration",
		CallTimeout: 10 * time.Second,
	})
	if err != nil {
		m.t.Fatalf("hostclient.Connect: %v", err)
	}
	if c.LeaseID() == "" {
		m.t.Fatal("Connect returned a client without a lease")
	}
	return c
}

// openHost runs Host.Open against c with a bounded context.
func openHost(t *testing.T, c *hostclient.Client, opts Options) (*Host, error) {
	t.Helper()
	opts.Client = c
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return Open(ctx, opts)
}

// mustOpenHost runs Host.Open and fails the test on error, closing the host on
// cleanup so a failed assertion never leaks an SSE stream.
func mustOpenHost(t *testing.T, c *hostclient.Client, opts Options) *Host {
	t.Helper()
	h, err := openHost(t, c, opts)
	if err != nil {
		t.Fatalf("hostremote.Open: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = h.Close(ctx)
	})
	return h
}

// nextEvent waits for the adapter's next event.
func nextEvent(t *testing.T, h *Host, within time.Duration) agenthost.Event {
	t.Helper()
	select {
	case ev, ok := <-h.Events():
		if !ok {
			t.Fatal("the events channel was closed while waiting for an event")
		}
		return ev
	case <-time.After(within):
		t.Fatalf("no event arrived within %v", within)
		return nil
	}
}

// expectNoEvent asserts that no event arrives within wait.
func expectNoEvent(t *testing.T, h *Host, wait time.Duration) {
	t.Helper()
	select {
	case ev, ok := <-h.Events():
		if ok {
			t.Fatalf("unexpected event %#v", ev)
		}
	case <-time.After(wait):
	}
}

// waitUntil polls cond to a deadline.
func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("condition not reached: %s", what)
}

// assistantMsg builds one assistant message for a turn.end frame.
func assistantMsg(text string) agentcore.AssistantMessage {
	return agentcore.AssistantMessage{
		RoleField: agentcore.RoleAssistant,
		Content:   agentcore.ContentList{agentcore.NewTextContent(text)},
		Timestamp: 1700000002000,
	}
}

func mustWireError(t *testing.T, err error) *hostapi.WireError {
	t.Helper()
	if err == nil {
		t.Fatal("expected an error")
	}
	var we *hostapi.WireError
	if !errors.As(err, &we) {
		t.Fatalf("error %v is not a *hostapi.WireError", err)
	}
	return we
}

// TestMiniredOpenSubmitAndEvents walks the owner path over the real HTTP stack:
// Open creates a session, the command catalog and snapshot are cached, a
// prompt reaches the scripted host, the sequenced frames arrive in order and
// Close finalises the session and closes the events channel (TC-TUI-010: TUI
// exit closes/releases the session cleanly with no leaked pump).
func TestMiniredOpenSubmitAndEvents(t *testing.T) {
	m := newMinired(t)
	c := m.connect(m.ownerTok)
	h := mustOpenHost(t, c, Options{Cwd: m.cwd})

	if h.Role() != hostapi.RoleOwner || h.ReadOnly() {
		t.Fatalf("owner Open: role=%q readonly=%v, want owner and writable", h.Role(), h.ReadOnly())
	}
	if cmds := h.Commands(); len(cmds) == 0 || cmds[0].Name != "/status" {
		t.Fatalf("cached commands = %+v, want the host catalog", cmds)
	}
	if got := h.Snapshot().Model.ID; got != "script-model" {
		t.Fatalf("cached snapshot model = %q, want script-model", got)
	}
	sid := h.sessionIDValue()
	if sid == "" {
		t.Fatal("Open left the adapter without a session id")
	}

	host := m.factory.last(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sub, err := h.Submit(ctx, agenthost.SubmitRequest{Raw: "hello host"})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if sub.State != agenthost.SubmitStarted {
		t.Fatalf("Submit state = %v, want started", sub.State)
	}
	if n := host.submits.Load(); n != 1 {
		t.Fatalf("host submits = %d, want 1", n)
	}
	if got := host.lastPrompt(); got != "hello host" {
		t.Fatalf("host received prompt %q, want %q", got, "hello host")
	}

	host.emit(agenthost.RunStarted{RunID: "r1", Prompt: "hello host"})
	host.emit(agenthost.TextDelta{RunID: "r1", Delta: "hi "})
	host.emit(agenthost.TextDelta{RunID: "r1", Delta: "there"})
	host.emit(agenthost.ViewChanged{
		History:  agentcore.MessageList{assistantMsg("hi there")},
		Complete: true,
		ViewRev:  2,
	})
	host.emit(agenthost.TurnEnd{RunID: "r1", Message: assistantMsg("hi there")})
	host.emit(agenthost.Done{RunID: "r1"})

	var text string
	for {
		ev := nextEvent(t, h, 10*time.Second)
		switch e := ev.(type) {
		case agenthost.RunStarted:
			if e.RunID != "r1" || e.Prompt != "hello host" {
				t.Fatalf("run.started = %+v, want r1 with the prompt", e)
			}
		case agenthost.TextDelta:
			if e.RunID != "r1" {
				t.Fatalf("text.delta runId = %q, want r1", e.RunID)
			}
			text += e.Delta
		case agenthost.TurnEnd:
			text += "|turn.end"
		case agenthost.Done:
			text += "|done"
			goto drained
		default:
			t.Fatalf("unexpected event %#v", ev)
		}
	}
drained:
	if text != "hi there|turn.end|done" {
		t.Fatalf("event sequence = %q, want the streamed text then turn.end then done", text)
	}

	ctx2, cancel2 := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel2()
	if err := h.Close(ctx2); err != nil {
		t.Fatalf("owner Close: %v", err)
	}
	if res := h.CloseResult(); !res.Closed {
		t.Fatalf("CloseResult = %+v, want closed", res)
	}
	if hint := h.ResumeHintBeforeClose(); hint == "" {
		t.Fatal("ResumeHintBeforeClose is empty after Close")
	}
	// Close is idempotent.
	if err := h.Close(ctx2); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	// The events channel is closed once Close has returned.
	select {
	case _, ok := <-h.Events():
		if ok {
			// One last event may have been queued before the pump stopped; the
			// channel must be closed right after it drains.
			for range h.Events() {
			}
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the events channel did not close with the host")
	}
}

// TestMiniredObserverAttachSeesPartialAndDetaches pins the observer path: an
// issued observer token with the history capability attaches read-only to the
// owner's in-flight turn, sees the partial the transcript does not hold yet,
// is refused every write, and its Close detaches without closing the session.
func TestMiniredObserverAttachSeesPartialAndDetaches(t *testing.T) {
	m := newMinired(t)
	c1 := m.connect(m.ownerTok)
	h1 := mustOpenHost(t, c1, Options{Cwd: m.cwd})
	sid := h1.sessionIDValue()

	host := m.factory.last(t)
	host.emit(agenthost.RunStarted{RunID: "r1", Prompt: "hello"})
	host.emit(agenthost.TextDelta{RunID: "r1", Delta: "hel"})

	// The owner sees its own frames.
	if ev := nextEvent(t, h1, 10*time.Second); func() bool { _, ok := ev.(agenthost.RunStarted); return !ok }() {
		t.Fatalf("owner event 0 = %#v, want RunStarted", ev)
	}
	if ev := nextEvent(t, h1, 10*time.Second); func() bool {
		td, ok := ev.(agenthost.TextDelta)
		return !ok || td.Delta != "hel"
	}() {
		t.Fatalf("owner event 1 = %#v, want TextDelta hel", ev)
	}

	// A second connection presents an issued observer token holding `history`.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	issued, err := c1.IssueToken(ctx, hostapi.WireIssueTokenParams{
		Role:         hostapi.RoleObserver,
		Capabilities: []string{hostapi.CapHistory},
	})
	if err != nil {
		t.Fatalf("host.issueToken: %v", err)
	}
	c2 := m.connect(issued.Token)
	h2 := mustOpenHost(t, c2, Options{SessionID: sid})

	if h2.Role() != hostapi.RoleObserver || !h2.ReadOnly() {
		t.Fatalf("observer attach: role=%q readonly=%v, want observer and read-only", h2.Role(), h2.ReadOnly())
	}
	if h2.sessionIDValue() != sid {
		t.Fatalf("observer attached to %q, want %q", h2.sessionIDValue(), sid)
	}
	// The observer attached mid-turn without any history: the in-flight turn is
	// reconstructed from the partial. It must arrive as the unseen frames only —
	// RunStarted with the prompt, then the cumulative text.
	first := nextEvent(t, h2, 10*time.Second)
	rs, ok := first.(agenthost.RunStarted)
	if !ok || rs.RunID != "r1" || rs.Prompt != "hello" {
		t.Fatalf("observer first event = %#v, want RunStarted r1 with the in-flight prompt", first)
	}
	second := nextEvent(t, h2, 10*time.Second)
	td, ok := second.(agenthost.TextDelta)
	if !ok || td.Delta != "hel" {
		t.Fatalf("observer second event = %#v, want the in-flight TextDelta hel", second)
	}
	// No duplicate of what the partial already covered.
	expectNoEvent(t, h2, 150*time.Millisecond)

	// Every write is refused by the real gate.
	if _, err := h2.Submit(ctx, agenthost.SubmitRequest{Raw: "nope"}); err == nil {
		t.Fatal("observer Submit succeeded")
	}
	if _, err := h2.Invoke(ctx, "/status"); err == nil {
		t.Fatal("observer Invoke succeeded")
	}
	if _, err := h2.SessionView(); err == nil {
		t.Fatal("observer SessionView succeeded")
	}

	// The live stream continues for both attachments.
	host.emit(agenthost.TextDelta{RunID: "r1", Delta: "lo"})
	for i, h := range []*Host{h1, h2} {
		ev := nextEvent(t, h, 10*time.Second)
		delta, ok := ev.(agenthost.TextDelta)
		if !ok || delta.Delta != "lo" {
			t.Fatalf("attachment %d event = %#v, want the live TextDelta lo", i, ev)
		}
	}

	// Closing the observer detaches: the owner's session stays alive and owned.
	ctxClose, cancelClose := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelClose()
	if err := h2.Close(ctxClose); err != nil {
		t.Fatalf("observer Close: %v", err)
	}
	if _, err := h1.SessionView(); err != nil {
		t.Fatalf("owner SessionView after the observer left: %v", err)
	}
	if _, err := h1.Submit(ctx, agenthost.SubmitRequest{Raw: "still mine"}); err != nil {
		t.Fatalf("owner Submit after the observer left: %v", err)
	}
	if got := host.submits.Load(); got != 1 {
		t.Fatalf("host submits = %d, want only the owner's prompt", got)
	}
}

// TestMiniredIssuedTokenSessionScope pins the scope over the real HTTP
// transport: a token minted for one session attaches to it as an observer and
// is refused the other session with a message that does not reveal its id.
func TestMiniredIssuedTokenSessionScope(t *testing.T) {
	m := newMinired(t)
	c1 := m.connect(m.ownerTok)
	h1 := mustOpenHost(t, c1, Options{Cwd: m.cwd})
	sid1 := h1.sessionIDValue()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// A second session on the same connection: now sid2 exists but is not in
	// the token's scope.
	created, err := c1.CreateSession(ctx, hostclient.CreateOptions{Cwd: m.cwd})
	if err != nil {
		t.Fatalf("second session.create: %v", err)
	}
	sid2 := created.Session.ID
	if sid2 == "" || sid2 == sid1 {
		t.Fatalf("second session id = %q, want a fresh id", sid2)
	}

	issued, err := c1.IssueToken(ctx, hostapi.WireIssueTokenParams{
		Role:         hostapi.RoleObserver,
		Capabilities: []string{hostapi.CapHistory},
		SessionIDs:   []string{sid1},
	})
	if err != nil {
		t.Fatalf("host.issueToken: %v", err)
	}

	// The out-of-scope session is refused at the wire, and the refusal never
	// echoes the id.
	probe := m.connect(issued.Token)
	include := false
	_, rerr := probe.Resume(ctx, sid2, hostapi.WireSessionResumeParams{
		Mode: hostapi.ResumeModeObserver, IncludeHistory: &include, Subscribe: &include,
	})
	we := mustWireError(t, rerr)
	if we.Code != hostapi.ErrCodeForbidden {
		t.Fatalf("out-of-scope resume code = %d, want ERR_FORBIDDEN", we.Code)
	}
	if strings.Contains(rerr.Error(), sid2) {
		t.Fatalf("out-of-scope refusal echoed the session id: %v", rerr)
	}
	_ = probe.Close()

	// Open on the out-of-scope session fails the same way (both the auto and
	// the observer fallback resume are refused) and closes its client.
	refused := m.connect(issued.Token)
	if h, err := openHost(t, refused, Options{SessionID: sid2}); err == nil {
		_ = h.Close(context.Background())
		t.Fatal("Open succeeded on a session outside the token's scope")
	} else if strings.Contains(err.Error(), sid2) {
		t.Fatalf("Open refusal echoed the session id: %v", err)
	}

	// The in-scope session attaches read-only.
	c3 := m.connect(issued.Token)
	h3 := mustOpenHost(t, c3, Options{SessionID: sid1})
	if h3.Role() != hostapi.RoleObserver || !h3.ReadOnly() {
		t.Fatalf("scoped attach: role=%q readonly=%v, want observer and read-only", h3.Role(), h3.ReadOnly())
	}
	if h3.sessionIDValue() != sid1 {
		t.Fatalf("scoped attach landed on %q, want %q", h3.sessionIDValue(), sid1)
	}
	if _, err := h3.Submit(ctx, agenthost.SubmitRequest{Raw: "nope"}); err == nil {
		t.Fatal("observer token Submit succeeded")
	}
	// The scope cannot be widened by session.create either.
	if _, err := h3.NewSession(ctx); err == nil {
		t.Fatal("a session-scoped token created a new session")
	}
}

// TestMiniredResyncIncrementalSeesOnlyTheUnseenTail pins the rebuild path over
// the live stream: a resync while a turn is in flight re-derives nothing the
// front-end already printed, and the frames after it continue in order.
func TestMiniredResyncIncrementalSeesOnlyTheUnseenTail(t *testing.T) {
	m := newMinired(t)
	c := m.connect(m.ownerTok)
	h := mustOpenHost(t, c, Options{Cwd: m.cwd})
	host := m.factory.last(t)

	host.emit(agenthost.RunStarted{RunID: "r1", Prompt: "go"})
	host.emit(agenthost.TextDelta{RunID: "r1", Delta: "hel"})
	if ev := nextEvent(t, h, 10*time.Second); func() bool { _, ok := ev.(agenthost.RunStarted); return !ok }() {
		t.Fatalf("event 0 = %#v, want RunStarted", ev)
	}
	if ev := nextEvent(t, h, 10*time.Second); func() bool {
		td, ok := ev.(agenthost.TextDelta)
		return !ok || td.Delta != "hel"
	}() {
		t.Fatalf("event 1 = %#v, want TextDelta hel", ev)
	}

	// Force an incremental rebuild (a sequence gap or overflow would do the same
	// in production; this calls the entry point directly so the test is
	// deterministic).
	h.startResync("test-resync")
	waitUntil(t, "the incremental rebuild settles", func() bool {
		h.seqMu.Lock()
		defer h.seqMu.Unlock()
		return !h.gate && !h.resyncBusy
	})
	// The host's partial restates the same text the front-end already has: no
	// RunStarted and no TextDelta may be re-delivered.
	expectNoEvent(t, h, 200*time.Millisecond)
	select {
	case snap := <-h.Rebuilds():
		t.Fatalf("an incremental rebuild delivered a rebuild snapshot: %v", snap)
	default:
	}

	// After the rebuild the stream continues at the cursor: exactly the next
	// delta, with nothing replayed.
	host.emit(agenthost.TextDelta{RunID: "r1", Delta: "lo"})
	ev := nextEvent(t, h, 10*time.Second)
	td, ok := ev.(agenthost.TextDelta)
	if !ok || td.Delta != "lo" {
		t.Fatalf("post-resync event = %#v, want only the TextDelta lo", ev)
	}
	host.emit(agenthost.Done{RunID: "r1"})
	if ev := nextEvent(t, h, 10*time.Second); func() bool { _, ok := ev.(agenthost.Done); return !ok }() {
		t.Fatalf("final event = %#v, want Done", ev)
	}
}

// TestMiniredResyncFullRebuildHandsOverOneSnapshot pins the full-rebuild path
// over the live HTTP/SSE stack: when the resume cursor is behind the host's
// replay ring (eventsTruncated), the adapter asks for authoritative history and
// hands the front-end ONE snapshot — the committed history plus the unfinished
// turn's whole tail — ordered by an in-band RebuildReady fence on the event
// stream. The tail is never restated as frames on top of the snapshot, and the
// next live delta is emitted exactly once.
func TestMiniredResyncFullRebuildHandsOverOneSnapshot(t *testing.T) {
	limits := hostapi.DefaultLimits()
	limits.MaxReplayEvents = 4
	m := newMinired(t, func(cfg *hostmanager.Config) { cfg.Limits = limits })
	c := m.connect(m.ownerTok)
	h := mustOpenHost(t, c, Options{Cwd: m.cwd})
	host := m.factory.last(t)

	host.emit(agenthost.RunStarted{RunID: "r1", Prompt: "go"})
	host.emit(agenthost.TextDelta{RunID: "r1", Delta: "hel"})
	if ev := nextEvent(t, h, 10*time.Second); func() bool { _, ok := ev.(agenthost.RunStarted); return !ok }() {
		t.Fatalf("event 0 = %#v, want RunStarted", ev)
	}
	if ev := nextEvent(t, h, 10*time.Second); func() bool {
		td, ok := ev.(agenthost.TextDelta)
		return !ok || td.Delta != "hel"
	}() {
		t.Fatalf("event 1 = %#v, want TextDelta hel", ev)
	}

	// Overflow the replay ring while the live stream keeps delivering: the
	// adapter sees every frame, the host's ring no longer holds the start.
	const burst = 8
	want := "hel"
	for i := 0; i < burst; i++ {
		host.emit(agenthost.TextDelta{RunID: "r1", Delta: "x"})
		want += "x"
	}
	for i := 0; i < burst; i++ {
		if ev := nextEvent(t, h, 10*time.Second); func() bool {
			td, ok := ev.(agenthost.TextDelta)
			return !ok || td.Delta != "x"
		}() {
			t.Fatalf("burst event %d = %#v, want TextDelta x", i, ev)
		}
	}

	// Put the adapter's cursor behind the ring — the state a dropped frame or a
	// lost connection leaves — so the next rebuild has to fall back on history.
	h.seqMu.Lock()
	h.lastSeq = 1
	h.seqMu.Unlock()

	h.startResync("test-full-rebuild")
	waitUntil(t, "the full rebuild settles", func() bool {
		h.seqMu.Lock()
		defer h.seqMu.Unlock()
		return !h.gate && !h.resyncBusy
	})

	var snap agenthost.RebuildSnapshot
	select {
	case snap = <-h.Rebuilds():
	case <-time.After(5 * time.Second):
		t.Fatal("a truncated rebuild delivered no rebuild snapshot")
	}
	if snap.Tail == nil || snap.Tail.RunID != "r1" {
		t.Fatalf("snapshot tail = %+v, want the unfinished run r1", snap.Tail)
	}
	if snap.Tail.Text != want {
		t.Fatalf("snapshot tail text = %q, want %q (the whole cumulative tail)", snap.Tail.Text, want)
	}

	ev := nextEvent(t, h, 10*time.Second)
	ready, ok := ev.(agenthost.RebuildReady)
	if !ok {
		t.Fatalf("first post-rebuild event = %#v, want the RebuildReady fence", ev)
	}
	if ready.Generation != snap.Generation {
		t.Fatalf("RebuildReady generation = %d, want the snapshot's %d", ready.Generation, snap.Generation)
	}
	// The tail lives in the snapshot only: no restated RunStarted / TextDelta may
	// follow the fence and append to what the front-end already shows.
	expectNoEvent(t, h, 200*time.Millisecond)

	// The tracking state adopted the tail, so the next live delta is emitted once
	// as its own increment.
	host.emit(agenthost.TextDelta{RunID: "r1", Delta: "lo"})
	ev = nextEvent(t, h, 10*time.Second)
	td, ok := ev.(agenthost.TextDelta)
	if !ok || td.Delta != "lo" || td.RunID != "r1" {
		t.Fatalf("post-rebuild event = %#v, want only the TextDelta lo", ev)
	}
	host.emit(agenthost.Done{RunID: "r1"})
	if ev := nextEvent(t, h, 10*time.Second); func() bool { _, ok := ev.(agenthost.Done); return !ok }() {
		t.Fatalf("final event = %#v, want Done", ev)
	}
}

// TestMiniredDroppedFrameForcesAHistoryRebuild pins the local-overflow path: the
// adapter's own queue advanced the cursor past a frame the front-end never got,
// so an incremental replay from that cursor would silently lose it. The rebuild
// that follows a local drop therefore falls back on authoritative history: one
// snapshot whose tail carries the whole unfinished turn, ordered by the
// in-band RebuildReady fence, and the next live delta is emitted once.
func TestMiniredDroppedFrameForcesAHistoryRebuild(t *testing.T) {
	m := newMinired(t)
	c := m.connect(m.ownerTok)
	h := mustOpenHost(t, c, Options{Cwd: m.cwd})
	host := m.factory.last(t)

	host.emit(agenthost.RunStarted{RunID: "r1", Prompt: "go"})
	host.emit(agenthost.TextDelta{RunID: "r1", Delta: "a"})
	if ev := nextEvent(t, h, 10*time.Second); func() bool { _, ok := ev.(agenthost.RunStarted); return !ok }() {
		t.Fatalf("event 0 = %#v, want RunStarted", ev)
	}
	if ev := nextEvent(t, h, 10*time.Second); func() bool {
		td, ok := ev.(agenthost.TextDelta)
		return !ok || td.Delta != "a"
	}() {
		t.Fatalf("event 1 = %#v, want TextDelta a", ev)
	}

	// A frame the adapter consumed (its cursor and tracking state moved on) and
	// its queue then dropped before the front-end saw it.
	host.emit(agenthost.TextDelta{RunID: "r1", Delta: "b"})
	if ev := nextEvent(t, h, 10*time.Second); func() bool {
		td, ok := ev.(agenthost.TextDelta)
		return !ok || td.Delta != "b"
	}() {
		t.Fatalf("event 2 = %#v, want TextDelta b", ev)
	}
	// The connection is intact and the ring still covers the cursor, so only the
	// local drop asks for the rebuild — the incremental path would replay nothing.
	h.overflowResync()
	waitUntil(t, "the forced rebuild settles", func() bool {
		h.seqMu.Lock()
		defer h.seqMu.Unlock()
		return !h.gate && !h.resyncBusy
	})

	var snap agenthost.RebuildSnapshot
	select {
	case snap = <-h.Rebuilds():
	case <-time.After(5 * time.Second):
		t.Fatal("a rebuild after a local drop delivered no snapshot")
	}
	if snap.Tail == nil || snap.Tail.RunID != "r1" || snap.Tail.Text != "ab" {
		t.Fatalf("snapshot tail = %+v, want run r1 carrying the whole tail \"ab\"", snap.Tail)
	}
	ev := nextEvent(t, h, 10*time.Second)
	ready, ok := ev.(agenthost.RebuildReady)
	if !ok || ready.Generation != snap.Generation {
		t.Fatalf("first event after the rebuild = %#v, want RebuildReady %d", ev, snap.Generation)
	}
	expectNoEvent(t, h, 200*time.Millisecond)

	host.emit(agenthost.TextDelta{RunID: "r1", Delta: "c"})
	ev = nextEvent(t, h, 10*time.Second)
	td, ok := ev.(agenthost.TextDelta)
	if !ok || td.Delta != "c" {
		t.Fatalf("post-rebuild event = %#v, want only the TextDelta c", ev)
	}
	host.emit(agenthost.Done{RunID: "r1"})
	if ev := nextEvent(t, h, 10*time.Second); func() bool { _, ok := ev.(agenthost.Done); return !ok }() {
		t.Fatalf("final event = %#v, want Done", ev)
	}
}

// TestMiniredSessionSwitchAndResumeHistory pins NewSession/Resume on one
// connection: a switch moves to a fresh session with empty history, and
// resuming the first session reloads its committed history from the host.
func TestMiniredSessionSwitchAndResumeHistory(t *testing.T) {
	m := newMinired(t)
	c := m.connect(m.ownerTok)
	h := mustOpenHost(t, c, Options{Cwd: m.cwd})
	sid1 := h.sessionIDValue()
	host1 := m.factory.last(t)

	// One committed turn on the first session, shadowed by ViewChanged just
	// before turn.end (the host contract).
	host1.emit(agenthost.RunStarted{RunID: "r1", Prompt: "question"})
	host1.emit(agenthost.ViewChanged{
		History:  agentcore.MessageList{assistantMsg("the answer")},
		Complete: true,
		ViewRev:  2,
	})
	host1.emit(agenthost.TurnEnd{RunID: "r1", Message: assistantMsg("the answer")})
	host1.emit(agenthost.Done{RunID: "r1"})
	for {
		ev := nextEvent(t, h, 10*time.Second)
		if _, ok := ev.(agenthost.Done); ok {
			break
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// A fresh session becomes active with an empty transcript.
	created, err := h.NewSession(ctx)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	sid2 := h.sessionIDValue()
	if sid2 == "" || sid2 == sid1 {
		t.Fatalf("NewSession moved to %q, want a fresh id distinct from %q", sid2, sid1)
	}
	if len(created.View.History) != 0 {
		t.Fatalf("NewSession view carries %d messages, want none", len(created.View.History))
	}
	if snap := h.HistorySnapshot(); len(snap.History) != 0 {
		t.Fatalf("HistorySnapshot after NewSession = %+v, want an empty transcript", snap)
	}
	_ = created

	// Resuming the first session restores its committed history.
	resumed, err := h.Resume(ctx, sid1)
	if err != nil {
		t.Fatalf("Resume(%s): %v", sid1, err)
	}
	if h.sessionIDValue() != sid1 {
		t.Fatalf("Resume landed on %q, want %q", h.sessionIDValue(), sid1)
	}
	if h.Role() != hostapi.RoleOwner {
		t.Fatalf("resumed role = %q, want owner", h.Role())
	}
	if len(resumed.View.History) != 1 {
		t.Fatalf("resumed history = %d messages, want the single committed turn", len(resumed.View.History))
	}
	var am agentcore.AssistantMessage
	switch m := resumed.View.History[0].(type) {
	case agentcore.AssistantMessage:
		am = m
	case *agentcore.AssistantMessage:
		am = *m
	default:
		t.Fatalf("resumed history[0] = %T, want an assistant message", resumed.View.History[0])
	}
	if got := agentcore.ContentToText(am.Content); !strings.Contains(got, "the answer") {
		t.Fatalf("resumed history text = %q, want the committed answer", got)
	}
	if got := h.HistorySnapshot(); len(got.History) != 1 || !got.Complete {
		t.Fatalf("HistorySnapshot after Resume = %d messages (complete=%v), want the committed turn", len(got.History), got.Complete)
	}
}
