// This file is the end-to-end HTTP test: it drives the real hosthttp server and
// hostmanager over the client's HTTP transport — the same manager, the same
// JSON-RPC messages and the same event pipeline the socket tests exercise, only
// over POST /v2/rpc + SSE (§5.2, §9.4).
//
// The session host is a minimal scripted agenthost.Host defined here: it
// publishes the events the test asks for and answers the snapshot the manager
// needs, so the test needs no provider or tool registry. Production imports of
// hostclient are untouched by it (guard_test.go inspects non-test imports only).
package hostclient

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hosthttp"
	"github.com/roberChen/pigo/internal/hostmanager"
	"github.com/roberChen/pigo/internal/hostpath"
	"github.com/roberChen/pigo/internal/runtime"
	"github.com/roberChen/pigo/internal/trust"
)

// e2eHost is the minimal agenthost.Host the end-to-end test drives.
type e2eHost struct {
	mu     sync.Mutex
	events chan agenthost.Event
	snap   agenthost.Snapshot
	cwd    string
	closed bool
	closes int
	submit atomic.Int32

	// approver is the manager's Approver seam, kept so the test can start a
	// permission round trip.
	approver agenthost.Approver
}

func newE2EHost(cfg hostmanager.SessionConfig) *e2eHost {
	h := &e2eHost{
		events:   make(chan agenthost.Event, 64),
		cwd:      cfg.Cwd,
		approver: cfg.Approver,
	}
	h.snap = agenthost.Snapshot{
		Rev:            1,
		Session:        agenthost.SessionInfo{ID: "e2e", Cwd: cfg.Cwd, CreatedAt: time.Unix(1700000000, 0).UTC(), UpdatedAt: time.Unix(1700000001, 0).UTC()},
		Model:          agenthost.ModelInfo{ID: "fake-model", Provider: "fake"},
		Operation:      agenthost.OpIdle,
		InputQueueable: true,
		Tools:          []agenthost.ToolInfo{},
		Skills:         []agenthost.SkillRef{},
		MCP:            []agenthost.ServerStatus{},
	}
	return h
}

func (h *e2eHost) emit(ev agenthost.Event) { h.events <- ev }

func (h *e2eHost) Snapshot() agenthost.Snapshot {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.snap
}

func (h *e2eHost) SubAgentsSnapshot() ([]agenthost.SubAgentSnapshot, uint64) {
	return nil, 0
}

func (h *e2eHost) ResumeHint() string            { return "pigo --resume e2e" }
func (h *e2eHost) ResumeHintBeforeClose() string { return "pigo --resume e2e" }

func (h *e2eHost) Commands() []agenthost.CommandInfo {
	return []agenthost.CommandInfo{{Name: "/status", Description: "show status"}}
}

func (h *e2eHost) SessionView() (agenthost.SessionView, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return agenthost.SessionView{Snapshot: h.snap}, nil
}

func (h *e2eHost) StatusReport() (string, error)   { return "status", nil }
func (h *e2eHost) SessionReport() (string, error)  { return "session", nil }
func (h *e2eHost) MemoryReport() (string, error)   { return "memory", nil }
func (h *e2eHost) PerfReport(bool) (string, error) { return "perf", nil }

func (h *e2eHost) Submit(ctx context.Context, req agenthost.SubmitRequest) (agenthost.SubmitResult, error) {
	h.submit.Add(1)
	return agenthost.SubmitResult{State: agenthost.SubmitStarted, RunID: "r1"}, nil
}

func (h *e2eHost) Cancel() bool { return false }

func (h *e2eHost) NewSession(context.Context) (agenthost.SessionResult, error) {
	return agenthost.SessionResult{}, nil
}

func (h *e2eHost) Resume(context.Context, string) (agenthost.SessionResult, error) {
	return agenthost.SessionResult{}, nil
}

func (h *e2eHost) ListSessions(context.Context, int) ([]agenthost.SessionSummary, error) {
	return nil, nil
}

func (h *e2eHost) Close(context.Context) error {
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

func (h *e2eHost) Compact(context.Context) (agenthost.CompactResult, error) {
	return agenthost.CompactResult{Applied: true}, nil
}

func (h *e2eHost) Rebuild(context.Context) (agenthost.RebuildResult, error) {
	return agenthost.RebuildResult{Summary: "rebuilt"}, nil
}

func (h *e2eHost) Reload(context.Context) (agenthost.ReloadResult, error) {
	view, _ := h.SessionView()
	return agenthost.ReloadResult{View: view}, nil
}

func (h *e2eHost) SetModel(context.Context, string) (agenthost.SetResult, error) {
	return agenthost.SetResult{Snapshot: h.Snapshot()}, nil
}

func (h *e2eHost) SetThinking(context.Context, agentcore.ThinkingLevel) (agenthost.SetResult, error) {
	return agenthost.SetResult{Snapshot: h.Snapshot()}, nil
}

func (h *e2eHost) SetMCP(context.Context, string, bool) (agenthost.SetResult, error) {
	return agenthost.SetResult{Snapshot: h.Snapshot()}, nil
}

func (h *e2eHost) FetchModels(context.Context) (agenthost.FetchResult, error) {
	return agenthost.FetchResult{}, nil
}

func (h *e2eHost) ListModels(context.Context) ([]agenthost.ModelChoice, error) {
	return []agenthost.ModelChoice{{Provider: "fake", ID: "fake-model"}}, nil
}

func (h *e2eHost) ListSkills() []agenthost.SkillRef { return nil }
func (h *e2eHost) Skills() []*runtime.Skill         { return nil }
func (h *e2eHost) SkillDetail(string) (agenthost.SkillInfo, bool) {
	return agenthost.SkillInfo{}, false
}

func (h *e2eHost) ComposePrompt(prompt string, _ []agenthost.SkillSelection) (agenthost.ComposedPrompt, error) {
	return agenthost.ComposedPrompt{Prompt: prompt, Used: []string{}, Missing: []string{}}, nil
}

func (h *e2eHost) Invoke(context.Context, string) (agenthost.Outcome, error) {
	return agenthost.Outcome{}, nil
}

func (h *e2eHost) ClearSessionGrants()     {}
func (h *e2eHost) SetDenySideEffects(bool) {}

func (h *e2eHost) HistorySnapshot() agenthost.HistorySnapshot {
	return agenthost.HistorySnapshot{Complete: true}
}

func (h *e2eHost) CloseResult() agenthost.CloseResult {
	return agenthost.CloseResult{Closed: true, ResumeHint: "pigo --resume e2e"}
}

func (h *e2eHost) CancelDetailed() agenthost.CancelResult { return agenthost.CancelResult{} }

func (h *e2eHost) AttachTool(string) (agenthost.ToolAttachment, error) {
	return agenthost.ToolAttachment{}, agenthost.ErrNoSuchCall
}

func (h *e2eHost) Events() <-chan agenthost.Event { return h.events }

// e2eFactory builds one e2eHost per session and remembers the manager's
// SessionConfig, which carries the Approver seam.
type e2eFactory struct {
	mu    sync.Mutex
	hosts []*e2eHost
	cfgs  []hostmanager.SessionConfig
}

func (f *e2eFactory) NewSession(_ context.Context, cfg hostmanager.SessionConfig) (agenthost.Host, error) {
	h := newE2EHost(cfg)
	f.mu.Lock()
	f.hosts = append(f.hosts, h)
	f.cfgs = append(f.cfgs, cfg)
	f.mu.Unlock()
	return h, nil
}

func (f *e2eFactory) last(t *testing.T) *e2eHost {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.hosts) == 0 {
		t.Fatal("no session host was built")
	}
	return f.hosts[len(f.hosts)-1]
}

func (f *e2eFactory) lastConfig(t *testing.T) hostmanager.SessionConfig {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.cfgs) == 0 {
		t.Fatal("no session config was assembled")
	}
	return f.cfgs[len(f.cfgs)-1]
}

// TestHTTPEndToEndWithHosthttpServer drives the client against the real HTTP
// transport and the real manager: Connect (hello + lease), host.status,
// session.create, Subscribe (stream.ready), the event flow into OnEvent /
// OnControl, a reverse permission round trip answered by a response POST, and
// client.detach on the way out.
func TestHTTPEndToEndWithHosthttpServer(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	cwd := t.TempDir()

	trustMgr, err := trust.NewManager(t.TempDir() + "/trust.json")
	if err != nil {
		t.Fatalf("trust.NewManager: %v", err)
	}
	factory := &e2eFactory{}
	mgr, err := hostmanager.New(hostmanager.Config{
		SessionsDir:   t.TempDir(),
		Trust:         trustMgr,
		Factory:       factory,
		StartupCwd:    cwd,
		Limits:        hostapi.DefaultLimits(),
		SweepInterval: time.Hour,
		StateDebounce: 5 * time.Millisecond,
		Diagf:         func(string, ...any) {},
	})
	if err != nil {
		t.Fatalf("hostmanager.New: %v", err)
	}
	ownerToken, err := hostpath.NewToken()
	if err != nil {
		t.Fatalf("generate owner token: %v", err)
	}
	observerToken, err := hostpath.NewToken()
	if err != nil {
		t.Fatalf("generate observer token: %v", err)
	}
	srv, err := hosthttp.New(hosthttp.Config{
		Manager:       mgr,
		Dir:           t.TempDir(),
		OwnerToken:    ownerToken,
		ObserverToken: observerToken,
		Diagf:         func(string, ...any) {},
	})
	if err != nil {
		t.Fatalf("hosthttp.New: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("hosthttp start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		mgr.Shutdown(ctx, hostapi.ShutdownReasonShutdown)
		srv.Wait()
		_ = srv.Close()
	})
	baseURL := srv.Scheme() + "://" + srv.Addr()

	c, err := Connect(Options{
		Dir:         t.TempDir(),
		Transport:   TransportHTTP,
		URL:         baseURL,
		Token:       ownerToken,
		Client:      "e2e/1",
		CallTimeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("Connect over HTTP to the real transport: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// The hello handshake granted a lease and reported the HTTP transport.
	if c.LeaseID() == "" {
		t.Fatal("Connect over HTTP left the client without a lease")
	}
	info := c.Transport()
	if info != TransportHTTP {
		t.Fatalf("Transport() = %q, want http", info)
	}
	if got := c.ServerInfo().Transport; got != "http" {
		t.Fatalf("hello transport = %q, want http", got)
	}
	if !c.HasCapability(hostapi.CapEventsSSE) || !c.HasCapability(hostapi.CapSubscription) {
		t.Fatalf("hello capabilities = %v, want events.sse and subscription", c.Capabilities())
	}

	status, err := c.ServerStatus(ctx)
	if err != nil {
		t.Fatalf("host.status over HTTP: %v", err)
	}
	if status.PID == 0 || status.HTTP == nil || status.HTTP.Addr == "" {
		t.Fatalf("host.status = %+v, want a pid and the http listener metadata", status)
	}

	// Create a session: the answer carries the subscription the SSE stream drains.
	created, err := c.CreateSession(ctx, CreateOptions{Cwd: cwd})
	if err != nil {
		t.Fatalf("session.create over HTTP: %v", err)
	}
	sessionID := created.Session.ID
	if sessionID == "" || created.SubscriptionID == "" {
		t.Fatalf("session.create returned session %q subscription %q, want both", sessionID, created.SubscriptionID)
	}

	events := make(chan hostapi.WireEvent, 32)
	controls := make(chan hostapi.WireEvent, 32)
	defer c.OnEvent(func(ev hostapi.WireEvent) { events <- ev })()
	defer c.OnControl(func(ev hostapi.WireEvent) { controls <- ev })()

	sub, err := c.Subscribe(ctx, SubscribeOptions{SubscriptionID: created.SubscriptionID, SessionID: sessionID})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer func() { _ = sub.Close() }()

	// stream.ready is the first control frame of the stream.
	select {
	case ev := <-controls:
		if ev.Type != hostapi.EventTypeStreamReady {
			t.Fatalf("first control frame = %q, want stream.ready", ev.Type)
		}
		var ready hostapi.WireStreamReadyData
		if err := json.Unmarshal(ev.Data, &ready); err != nil {
			t.Fatalf("decode stream.ready: %v", err)
		}
		if ready.SubscriptionID != created.SubscriptionID {
			t.Fatalf("stream.ready subscriptionId = %q, want %q", ready.SubscriptionID, created.SubscriptionID)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no stream.ready arrived from the real server")
	}

	// Emit a run through the fake host: the events reach OnEvent in order, with
	// the manager's seq and epoch.
	host := factory.last(t)
	host.emit(agenthost.RunStarted{RunID: "r1", Prompt: "hello"})
	host.emit(agenthost.TextDelta{RunID: "r1", Delta: "hi"})
	host.emit(agenthost.TextDelta{RunID: "r1", Delta: " there"})
	host.emit(agenthost.Done{RunID: "r1"})

	wantTypes := []string{
		hostapi.EventTypeRunStarted,
		hostapi.EventTypeTextDelta,
		hostapi.EventTypeTextDelta,
		hostapi.EventTypeDone,
	}
	epoch, seq := "", uint64(0)
	for i, want := range wantTypes {
		select {
		case ev := <-events:
			if ev.Type != want {
				t.Fatalf("event %d type = %q, want %q", i, ev.Type, want)
			}
			if ev.SessionID != sessionID {
				t.Fatalf("event %d sessionId = %q, want %q", i, ev.SessionID, sessionID)
			}
			if i == 0 {
				epoch = ev.Epoch
				if epoch == "" {
					t.Fatal("run.started carries no epoch")
				}
			} else if ev.Epoch != epoch {
				t.Fatalf("event %d epoch = %q, want %q", i, ev.Epoch, epoch)
			}
			if ev.Seq != seq+1 {
				t.Fatalf("event %d seq = %d, want %d (contiguous from 1)", i, ev.Seq, seq+1)
			}
			seq = ev.Seq
		case <-time.After(10 * time.Second):
			t.Fatalf("event %d (%s) never arrived over SSE", i, want)
		}
	}
	// The done event's final seq is what a reconnect would send as Last-Event-ID.
	if gotEpoch, gotSeq, ok := sub.EventID(); !ok || gotEpoch != epoch || gotSeq != seq {
		t.Fatalf("EventID() = (%q, %d, %v), want (%q, %d, true)", gotEpoch, gotSeq, ok, epoch, seq)
	}

	// A finished run publishes state.changed (debounced on 5ms in this test),
	// which belongs to OnControl and must never reach OnEvent.
	sawStateChanged := false
	controlDeadline := time.After(10 * time.Second)
	for !sawStateChanged {
		select {
		case ev := <-controls:
			if ev.Type == hostapi.EventTypeStateChanged {
				sawStateChanged = true
			}
		case <-controlDeadline:
			t.Fatal("no state.changed control notification arrived after done")
		}
	}
	select {
	case ev := <-events:
		t.Fatalf("a control notification reached OnEvent: %+v", ev)
	case <-time.After(100 * time.Millisecond):
	}

	// A reverse permission request travels the owner's SSE stream and the answer
	// is posted back; the manager's Approver must return the decision.
	defer c.OnRequest(hostapi.MethodPermissionRequest, func(context.Context, json.RawMessage) (any, *hostapi.WireError) {
		return PermissionResponse{Allow: true, Always: false}, nil
	})()
	approver := factory.lastConfig(t).Approver
	if approver == nil {
		t.Fatal("the manager assembled no Approver seam")
	}
	type decision struct {
		dec agenthost.PermissionDecision
		err error
	}
	decided := make(chan decision, 1)
	go func() {
		dec, derr := approver.ApproveTool(ctx, agenthost.PermissionRequest{
			CallID:       "call-1",
			ToolName:     "bash",
			InputPreview: "echo hi",
			Cwd:          cwd,
		})
		decided <- decision{dec, derr}
	}()
	select {
	case got := <-decided:
		if got.err != nil {
			t.Fatalf("the Approver returned an error: %v", got.err)
		}
		if !got.dec.Allow || got.dec.Always {
			t.Fatalf("the Approver returned %+v, want allow without always", got.dec)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the permission round trip never settled")
	}

	// session.list / session.state work over the same lease.
	sessions, err := c.ListSessions(ctx, 10)
	if err != nil {
		t.Fatalf("session.list over HTTP: %v", err)
	}
	found := false
	for _, s := range sessions {
		if s.ID == sessionID {
			found = true
		}
	}
	if !found {
		t.Fatalf("session.list = %+v, want session %q", sessions, sessionID)
	}
	if _, err := c.SessionState(ctx, sessionID); err != nil {
		t.Fatalf("session.state over HTTP: %v", err)
	}

	// client.detach releases the lease's sessions; Close then ends the stream.
	detached, err := c.Detach(ctx)
	if err != nil {
		t.Fatalf("client.detach over HTTP: %v", err)
	}
	if !detached.OK {
		t.Fatalf("client.detach = %+v, want ok", detached)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-sub.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("Subscription.Done did not close after Close")
	}
}
