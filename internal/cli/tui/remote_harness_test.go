package tui

// This file is the fixture the remote TUI tests share (spec-host-standard-
// interface §7.2, TC-TUI-011, TC-TUI-013): a real host in this process — the
// hostserver transport (socket and HTTP + SSE), the hostmanager state machine
// and hosthttp — whose sessions are real agenthosts over a scripted provider.
//
// Everything the tests drive is production code: the transports, the token
// handshake, leases, the event hub, the manager's reverse-request routing into
// the owner's control stream and internal/hostremote's agenthost.Host adapter.
// Only the provider (a scripted turn list) and the tool set are the fixture's
// own; the same script therefore runs through a local agenthost and through the
// remote stack, which is what TC-TUI-011 compares.
//
// Every fixture uses temp directories and a private PIGO_HOME (AGENTS.md testing
// rule), so the trust store and the session store are hermetic and the fixture
// cwd is untrusted — the state the permission panel opens in.

import (
	"context"
	"encoding/json"
	"path/filepath"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostclient"
	"github.com/roberChen/pigo/internal/hostmanager"
	"github.com/roberChen/pigo/internal/hostpath"
	"github.com/roberChen/pigo/internal/hostserver"
	"github.com/roberChen/pigo/internal/provider"
)

const (
	// tuiRemoteModel / tuiRemoteProviderName are what the sessions report in
	// their snapshot, so both paths render the same model segment.
	tuiRemoteModel        = "tui-remote-model"
	tuiRemoteProviderName = "tui-remote-provider"
	// tuiRemotePromptTimeout bounds one driven run. Nothing in these tests
	// sleeps; the bound only keeps a regression from hanging the suite.
	tuiRemotePromptTimeout = 20 * time.Second
)

// ---------- scripted provider ----------

// tuiTurn is one scripted assistant turn. A turn with a toolName is a tool-call
// turn; otherwise its chunks are streamed as text deltas in order, so the run
// exercises the same delta path a real provider does.
type tuiTurn struct {
	toolID   string
	toolName string
	args     string
	chunks   []string
	// burstDone, when non-nil, is closed once every chunk has been emitted but
	// before the stream is marked done, so a test can act while the turn is
	// still in flight.
	burstDone chan struct{}
	// hold, when non-nil, blocks the final done event until it is closed (or the
	// run is canceled), keeping the turn unfinished so a rebuild sees it as the
	// host's live partial.
	hold <-chan struct{}
}

// tuiTextTurn scripts a streamed text answer.
func tuiTextTurn(chunks ...string) tuiTurn { return tuiTurn{chunks: chunks} }

// tuiToolTurn scripts a tool call.
func tuiToolTurn(id, name string, args map[string]any) tuiTurn {
	raw, err := json.Marshal(args)
	if err != nil {
		panic("tuiToolTurn: " + err.Error())
	}
	return tuiTurn{toolID: id, toolName: name, args: string(raw)}
}

// tuiScriptProvider is a real provider.Provider that replays one scripted turn
// per StreamCompletion call and records every request it received, so a test can
// assert what the run actually sent the model (the messages, including tool
// results the TUI never renders).
type tuiScriptProvider struct {
	mu       sync.Mutex
	turns    []tuiTurn
	calls    int
	requests []provider.CompletionRequest
}

func (p *tuiScriptProvider) Name() string             { return tuiRemoteProviderName }
func (p *tuiScriptProvider) Models() []provider.Model { return nil }

// requestCount reports how many provider calls the run made.
func (p *tuiScriptProvider) requestCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.requests)
}

// toolResultTexts returns every tool-result text the model was shown, in order.
// A blocked side-effect call reaches the model here and nowhere else: the TUI
// renders no card for a call the permission gate refused.
func (p *tuiScriptProvider) toolResultTexts() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for _, req := range p.requests {
		for _, msg := range req.Context.Messages {
			res, ok := msg.(agentcore.ToolResultMessage)
			if !ok {
				continue
			}
			if text := agentcore.ContentToText(res.Content); text != "" {
				out = append(out, text)
			}
		}
	}
	return out
}

func (p *tuiScriptProvider) StreamCompletion(ctx context.Context, req provider.CompletionRequest) (*provider.AssistantMessageEventStream, error) {
	p.mu.Lock()
	idx := p.calls
	p.calls++
	p.requests = append(p.requests, req)
	var turn tuiTurn
	if idx < len(p.turns) {
		turn = p.turns[idx]
	}
	p.mu.Unlock()

	s := provider.NewAssistantMessageEventStream(0)
	go func() {
		defer s.Close()
		partial := agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant}
		_ = s.Emit(ctx, provider.StreamStartEvent{Partial: partial})
		if turn.toolName != "" {
			call := partial
			call.Content = agentcore.ContentList{
				agentcore.NewToolCallContent(turn.toolID, turn.toolName, json.RawMessage(turn.args)),
			}
			if err := s.Emit(ctx, provider.StreamToolCallEvent{Partial: call}); err != nil {
				return
			}
			call.StopReason = agentcore.StopReasonToolUse
			_ = s.Emit(ctx, provider.StreamDoneEvent{Message: call})
			return
		}
		acc := ""
		for _, chunk := range turn.chunks {
			acc += chunk
			part := partial
			part.Content = agentcore.ContentList{agentcore.NewTextContent(acc)}
			if err := s.Emit(ctx, provider.StreamTextEvent{Partial: part}); err != nil {
				return
			}
		}
		if turn.burstDone != nil {
			close(turn.burstDone)
		}
		if turn.hold != nil {
			select {
			case <-turn.hold:
			case <-ctx.Done():
				return
			}
		}
		final := partial
		if acc != "" {
			final.Content = agentcore.ContentList{agentcore.NewTextContent(acc)}
		}
		final.StopReason = agentcore.StopReasonEndTurn
		_ = s.Emit(ctx, provider.StreamDoneEvent{Message: final})
	}()
	return s, nil
}

// ---------- real-host fixture ----------

// tuiTransport selects the wire the remote TUI's client rides.
type tuiTransport string

const (
	tuiSocketTransport tuiTransport = "socket"
	tuiHTTPTransport   tuiTransport = "http"
)

// tuiHostFixture is one real host in this process. Dir is the state directory
// (socket, tokens, server.json); Cwd is the session working directory, which is
// also the host's StartupCwd (the default cwd allowlist for HTTP sessions) and
// is untrusted because the trust store lives in this test's PIGO_HOME.
type tuiHostFixture struct {
	Dir      string
	Cwd      string
	Home     string
	HTTPAddr string

	srv *hostserver.Server
}

// tuiHostFactory builds real agenthosts for the manager: the same Spec
// production's factory builds (§7.3), over a fresh scripted provider per session
// and the given tool set.
type tuiHostFactory struct {
	// newProvider builds the session's provider. A fresh one per session keeps
	// each session's script position independent.
	newProvider func() *tuiScriptProvider
	// tools builds the session's tool set. cwd is the session directory.
	tools func(cwd string) []agentcore.AgentTool

	mu   sync.Mutex
	last *tuiScriptProvider
}

// provider returns the provider of the most recently built session.
func (f *tuiHostFactory) provider() *tuiScriptProvider {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.last
}

func (f *tuiHostFactory) NewSession(_ context.Context, cfg hostmanager.SessionConfig) (agenthost.Host, error) {
	prov := f.newProvider()
	f.mu.Lock()
	f.last = prov
	f.mu.Unlock()

	spec := agenthost.Spec{
		Model:             tuiRemoteModel,
		ProviderName:      tuiRemoteProviderName,
		Provider:          prov,
		Cwd:               cfg.Cwd,
		Approve:           cfg.Approve,
		Trust:             cfg.Trust,
		Approver:          cfg.Approver,
		PermissionTimeout: cfg.PermissionTimeout,
		AskTimeout:        cfg.AskTimeout,
		DenySideEffects:   cfg.DenySideEffects,
		OnSnapshotChanged: cfg.OnSnapshotChanged,
		Tools:             f.tools(cfg.Cwd),
		NoPromptTemplates: true,
	}
	// A resumed session loads its own transcript from the session store; a fresh
	// one runs under the id the manager pre-allocated (realFactory's rule).
	if cfg.Resume {
		spec.ResumeID = cfg.SessionID
	} else {
		spec.SessionID = cfg.SessionID
	}
	return agenthost.New(spec, cfg.Prompter)
}

// startTUIHost starts one real host on a private state directory. cwd is the
// session working directory and the host's startup cwd; home is the PIGO_HOME
// the caller already installed for this test (the trust store and session store
// live there, which is what makes cwd untrusted). httpEnabled also binds the
// HTTP + SSE transport on a free loopback port.
func startTUIHost(t *testing.T, factory hostmanager.SpecFactory, cwd, home string, httpEnabled bool, mutate ...func(*hostserver.Config)) *tuiHostFixture {
	t.Helper()
	cfg := hostserver.Config{
		Dir:         t.TempDir(),
		SpecFactory: factory,
		StartupCwd:  cwd,
		Build:       "test",
		// A real host finalizes its runs before closing; the grace is generous so
		// a slow machine cannot turn that into a deadline error.
		SessionCloseGrace: 15 * time.Second,
	}
	if httpEnabled {
		// Port 0 lets the kernel pick a free loopback port, which the host
		// publishes in the state file's http block.
		cfg.HTTPAddr = "127.0.0.1:0"
	}
	for _, m := range mutate {
		m(&cfg)
	}
	srv, err := hostserver.NewServer(cfg)
	if err != nil {
		t.Fatalf("hostserver.NewServer: %v", err)
	}
	if err := srv.Listen(); err != nil {
		t.Fatalf("hostserver.Listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-served:
		case <-time.After(20 * time.Second):
			t.Errorf("hostserver.Serve did not return after the host stopped")
		}
	})

	f := &tuiHostFixture{Dir: cfg.Dir, Cwd: cwd, Home: home, srv: srv}
	awaitTUISocket(t, cfg.Dir)
	if httpEnabled {
		f.HTTPAddr = awaitTUIHTTPAddr(t, cfg.Dir)
	}
	return f
}

// awaitTUISocket waits until the host answers on its local endpoint.
func awaitTUISocket(t *testing.T, dir string) {
	t.Helper()
	socket := hostpath.SocketPath(dir)
	deadline := time.Now().Add(15 * time.Second)
	for !hostpath.Probe(socket, 50*time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("host never listened on %s", socket)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// awaitTUIHTTPAddr waits for the state file's http block and returns the bound
// address, which is only known after the listener opened.
func awaitTUIHTTPAddr(t *testing.T, dir string) string {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		st, err := hostpath.ReadState(dir)
		if err == nil && st.HTTP != nil && st.HTTP.Addr != "" {
			return st.HTTP.Addr
		}
		if time.Now().After(deadline) {
			t.Fatalf("server.json never published an http block (last error: %v)", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// dial connects to f over transport as an owner client without registering a
// cleanup, so the caller owns Close. It is what the soak uses: a long run must
// not retain one cleanup closure (and one client) per cycle until the test
// returns.
func (f *tuiHostFixture) dial(t *testing.T, transport tuiTransport) *hostclient.Client {
	t.Helper()
	opts := hostclient.Options{Dir: f.Dir, Client: "tui-remote-test"}
	if transport == tuiHTTPTransport {
		opts.Transport = hostclient.TransportHTTP
		opts.TokenFile = hostpath.HTTPTokenPath(f.Dir)
	}
	c, err := hostclient.Connect(opts)
	if err != nil {
		t.Fatalf("hostclient.Connect (%s): %v", transport, err)
	}
	return c
}

// connect dials the host over transport as an owner client. Cleanup closes the
// client, so a failing assertion cannot leave a live lease behind.
func (f *tuiHostFixture) connect(t *testing.T, transport tuiTransport) *hostclient.Client {
	t.Helper()
	c := f.dial(t, transport)
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// ---------- TUI model helpers ----------

// newRemoteTUIModel binds a TUI model to h the way RunWithHost does (§7.2): the
// operator channels are the ones the adapter's Prompter/Approver feed, the size
// is fixed and the startup splash is stripped so both paths render alike. It
// uses a fresh temp dir for the fake git probe, which registers a t.Cleanup.
func newRemoteTUIModel(t *testing.T, h agenthost.Host, ch *OperatorChannels) Model {
	t.Helper()
	return newRemoteTUIModelAt(t, h, ch, filepath.Join(t.TempDir(), "no-such-repo"))
}

// newRemoteTUIModelAt is newRemoteTUIModel with the fake git-probe cwd supplied
// by the caller: no t.TempDir and no cleanup are registered. The soak uses it
// with one shared non-existent path so a long run does not keep every cycle's
// temp dir and cleanup closure alive until the test returns.
func newRemoteTUIModelAt(t *testing.T, h agenthost.Host, ch *OperatorChannels, cwd string) Model {
	t.Helper()
	var askCh <-chan agenthost.AskMsg
	var permCh <-chan agenthost.PermissionMsg
	if ch != nil {
		askCh, permCh = ch.ask, ch.perm
	}
	m := NewModel(Options{}, h, nil, askCh).withPermissionChannel(permCh)
	// The git probe shells out to git; point it at a path that does not exist so
	// it fails fast instead of running git against the repo the test lives in.
	m.cwd = cwd
	stripBanner(&m)
	return apply(t, m, tea.WindowSizeMsg{Width: 100, Height: 30})
}

// submitPrompt types prompt into the composer and presses Enter, the way an
// operator starts a run.
func submitPrompt(t *testing.T, m Model, prompt string) Model {
	t.Helper()
	m.input.SetValue(prompt)
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if !m.running {
		t.Fatalf("submit %q did not start a run (transcript:\n%s)", prompt, transcriptText(m.transcript))
	}
	return m
}

// pumpTUIRun folds host frames into m until the run's Done frame arrives and
// returns the model with every frame the adapter delivered. It is the event half
// of the Bubble Tea loop, without the terminal.
func pumpTUIRun(t *testing.T, m Model) (Model, []agenthost.Event) {
	t.Helper()
	var events []agenthost.Event
	deadline := time.After(tuiRemotePromptTimeout)
	for {
		select {
		case ev, ok := <-m.h.Events():
			if !ok {
				t.Fatalf("host event channel closed before Done (frames: %v)", describeHostEvents(events))
			}
			events = append(events, ev)
			next, _ := updateModel(t, m, hostEventMsg{ev: ev})
			m = next
			if _, done := ev.(agenthost.Done); done {
				return m, events
			}
		case <-deadline:
			t.Fatalf("run did not finish within %s (frames: %v)", tuiRemotePromptTimeout, describeHostEvents(events))
		}
	}
}

// describeHostEvents renders a frame list by type for failure messages.
func describeHostEvents(events []agenthost.Event) []string {
	out := make([]string, 0, len(events))
	for _, ev := range events {
		out = append(out, hostEventKind(ev))
	}
	return out
}

// hostEventKind names one frame by its Go type.
func hostEventKind(ev agenthost.Event) string {
	switch ev.(type) {
	case agenthost.RunStarted:
		return "run.started"
	case agenthost.TextDelta:
		return "text.delta"
	case agenthost.ThinkingDelta:
		return "thinking.delta"
	case agenthost.TurnEnd:
		return "turn.end"
	case agenthost.ToolStart:
		return "tool.start"
	case agenthost.ToolEnd:
		return "tool.end"
	case agenthost.SubAgentProgress:
		return "subagent.progress"
	case agenthost.SubAgentEnd:
		return "subagent.end"
	case agenthost.CompactionStart:
		return "compaction.start"
	case agenthost.CompactionProgress:
		return "compaction.progress"
	case agenthost.Compaction:
		return "compaction"
	case agenthost.Telemetry:
		return "telemetry"
	case agenthost.Done:
		return "done"
	case agenthost.Notice:
		return "notice"
	case agenthost.QueueUpdate:
		return "queue.update"
	case agenthost.ReloadNotice:
		return "reload.notice"
	case agenthost.ViewChanged:
		return "view.changed"
	default:
		return "unknown"
	}
}
