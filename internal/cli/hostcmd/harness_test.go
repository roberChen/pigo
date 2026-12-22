// This file is the test harness for the `pigo serve` / `pigo attach` CLI layer
// (spec-host-standard-interface §8 P5): TestMain doubling as the daemon child,
// a scripted agenthost.Host factory that drives exact event sequences and
// reverse requests through the real manager and socket transport, the
// synchronized output buffer and the pipe-driven attach helpers every scenario
// file builds on.
//
// Everything *not* scripted is production code: the socket transport, the token
// handshake, the lease, the hub and its subscriptions, the reverse-request
// router, the renderer and the daemon's own detach path. Every fixture runs on
// temp directories with a private PIGO_HOME, so no test reads or writes the
// developer's real ~/.pigo (AGENTS.md testing rule).
package hostcmd

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostmanager"
	"github.com/roberChen/pigo/internal/hostpath"
	"github.com/roberChen/pigo/internal/hostserver"
)

// TestMain doubles as the daemon child. startDaemon re-execs os.Executable()
// with "serve" as argv[1]; under `go test` that executable is this test binary,
// so without this hook the daemon tests could only assert the failure path. The
// scripted reply travels through the environment because the child shares no
// memory with the parent.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "serve" {
		reply := os.Getenv("PIGO_TEST_HOST_REPLY")
		// Run takes the *positional* action arguments, so re-derive them from the
		// raw child argv: --dir is the only flag the parent injects, and it
		// carries a value that must not be mistaken for an action.
		action, dir := childAction(os.Args[2:])
		code := Run(action, ServeOptions{
			Dir:     dir,
			Build:   "test",
			Factory: &fakeFactory{reply: reply},
		}, os.Stdout, os.Stderr)
		os.Exit(code)
	}
	os.Exit(m.Run())
}

// childAction splits a daemon child's argv into the positional action Run
// expects and the --dir value the parent injected.
func childAction(args []string) (action []string, dir string) {
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--dir":
			if i+1 < len(args) {
				dir = args[i+1]
				i++
			}
		case strings.HasPrefix(args[i], "--dir="):
			dir = strings.TrimPrefix(args[i], "--dir=")
		case strings.HasPrefix(args[i], "-"):
			// Any other flag carries no meaning for the scripted test host.
		default:
			action = append(action, args[i])
		}
	}
	return action, dir
}

// ---------- output and input helpers ----------

// syncBuffer is a bytes.Buffer whose contents may be read while the attacher and
// the client's dispatcher goroutine are still writing to it. A bare
// bytes.Buffer would be a data race here, and these tests have to poll the
// transcript to know when the loop reached a given prompt.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// waitForOutput blocks until buf contains substr. It replaces a fixed sleep: the
// interesting transitions (a permission question, a shutdown notice) are facts
// about the transcript, not about the clock.
func waitForOutput(t *testing.T, buf *syncBuffer, substr string) {
	t.Helper()
	waitForOutputOf(t, buf, substr, 15*time.Second)
}

// waitForOutputOf is waitForOutput with an explicit bound, for the tests whose
// whole point is that something must happen promptly.
func waitForOutputOf(t *testing.T, buf *syncBuffer, substr string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !strings.Contains(buf.String(), substr) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %q; output so far: %q", timeout, substr, buf.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// awaitSocket waits until a host is listening on dir.
func awaitSocket(t *testing.T, dir string) {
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

// sessionIDFrom pulls the id out of the "session <id> in <cwd>" banner.
func sessionIDFrom(t *testing.T, stdout string) string {
	t.Helper()
	for _, line := range strings.Split(stdout, "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "session "); ok {
			if id, _, found := strings.Cut(rest, " "); found {
				return id
			}
		}
	}
	t.Fatalf("no session id in output: %q", stdout)
	return ""
}

// attachAndRead drives Attach with scripted stdin and returns stdout/stderr.
func attachAndRead(t *testing.T, dir, stdin string, mutate func(*AttachOptions)) (string, string, int) {
	t.Helper()
	out, errOut := &syncBuffer{}, &syncBuffer{}
	opts := AttachOptions{Dir: dir}
	if mutate != nil {
		mutate(&opts)
	}
	code := Attach(opts, strings.NewReader(stdin), out, errOut)
	return out.String(), errOut.String(), code
}

// attachPipe drives Attach over a pipe so the test decides when each line
// arrives. A strings.Reader delivers every line before the first turn starts,
// which is exactly the wrong shape for "the user types while a prompt is up".
type attachPipe struct {
	pw          *io.PipeWriter
	out, errOut *syncBuffer
	finished    chan struct{}
	code        int
}

func startPipeAttach(t *testing.T, dir string, mutate func(*AttachOptions)) *attachPipe {
	t.Helper()
	pr, pw := io.Pipe()
	p := &attachPipe{pw: pw, out: &syncBuffer{}, errOut: &syncBuffer{}, finished: make(chan struct{})}
	opts := AttachOptions{Dir: dir}
	if mutate != nil {
		mutate(&opts)
	}
	go func() {
		defer close(p.finished)
		p.code = Attach(opts, pr, p.out, p.errOut)
	}()
	t.Cleanup(func() {
		_ = pw.Close()
		select {
		case <-p.finished:
		case <-time.After(15 * time.Second):
			t.Errorf("attach did not return; output=%q stderr=%q", p.out.String(), p.errOut.String())
		}
	})
	return p
}

func (p *attachPipe) send(t *testing.T, line string) {
	t.Helper()
	if _, err := io.WriteString(p.pw, line+"\n"); err != nil {
		t.Fatalf("write attach stdin: %v", err)
	}
}

// eof closes the input side without killing the loop: the client sees stdin end.
func (p *attachPipe) eof(t *testing.T) {
	t.Helper()
	if err := p.pw.Close(); err != nil {
		t.Fatalf("close attach stdin: %v", err)
	}
}

func (p *attachPipe) wait(t *testing.T) int {
	t.Helper()
	select {
	case <-p.finished:
		return p.code
	case <-time.After(20 * time.Second):
		t.Fatalf("attach hung; output=%q stderr=%q", p.out.String(), p.errOut.String())
		return -1
	}
}

// ---------- scripted runtime ----------

// fakeHost is a scriptable agenthost.Host. The embedded (nil) interface is
// deliberate: any method a test path calls without a stub panics with a nil
// dereference, which fails the test loudly instead of returning a zero value
// that looks like a passing assertion.
type fakeHost struct {
	agenthost.Host

	mu       sync.Mutex
	events   chan agenthost.Event
	snap     agenthost.Snapshot
	history  agentcore.MessageList
	closed   bool
	closeRes agenthost.CloseResult
	closeErr error

	// Manager-owned seams (spec §3.3 item 3): the approver and prompter a script
	// calls to exercise the reverse-request round trip.
	approver agenthost.Approver
	prompter agenthost.Prompter

	// Recorded policy calls.
	grants    int
	denyCalls []bool

	// Scripted behaviour. Every script must emit its events under the run id
	// submitRes reports ("run-1" by default): a real host names the same run in
	// the session.prompt reply and in run.started, and attach correlates done
	// through those ids.
	onSubmit   func(h *fakeHost, ctx context.Context, req agenthost.SubmitRequest)
	submitRes  agenthost.SubmitResult
	submitErr  error
	submits    []agenthost.SubmitRequest
	cancelRes  agenthost.CancelResult
	runCtx     context.Context
	runCancel  context.CancelFunc
	running    bool
	runCounter int
	// historyRev is the view revision of the last committed history.
	historyRev uint64

	// Reverse-request outcomes a script records for assertions.
	decisions   []agenthost.PermissionDecision
	decisionErr error
	askCalls    int
	askErr      error
}

func newFakeHost(cwd, sessionID, model string) *fakeHost {
	ctx, cancel := context.WithCancel(context.Background())
	if model == "" {
		model = "fake-model"
	}
	return &fakeHost{
		events:    make(chan agenthost.Event, 128),
		runCtx:    ctx,
		runCancel: cancel,
		submitRes: agenthost.SubmitResult{State: agenthost.SubmitStarted, RunID: "run-1"},
		closeRes:  agenthost.CloseResult{Closed: true, ResumeHint: "pigo --resume " + sessionID},
		snap: agenthost.Snapshot{
			Rev: 1,
			Session: agenthost.SessionInfo{
				ID:        sessionID,
				Cwd:       cwd,
				CreatedAt: time.Unix(1700000000, 0).UTC(),
				UpdatedAt: time.Unix(1700000001, 0).UTC(),
			},
			Model:          agenthost.ModelInfo{ID: model, Provider: "fake"},
			Operation:      agenthost.OpIdle,
			InputQueueable: true,
			Tools:          []agenthost.ToolInfo{},
			Skills:         []agenthost.SkillRef{},
			MCP:            []agenthost.ServerStatus{},
		},
	}
}

func (h *fakeHost) Snapshot() agenthost.Snapshot {
	h.mu.Lock()
	defer h.mu.Unlock()
	snap := h.snap
	snap.Running = h.running
	// The manager reads Busy for "an operation is in flight" (§6.1), so a host
	// mid-turn publishes both.
	snap.Busy = h.running
	if h.running {
		snap.Operation = agenthost.OpPrompt
	} else {
		snap.Operation = agenthost.OpIdle
	}
	return snap
}

func (h *fakeHost) SubAgentsSnapshot() ([]agenthost.SubAgentSnapshot, uint64) { return nil, 0 }
func (h *fakeHost) ResumeHint() string                                        { return "pigo --resume " + h.sessionIDLocked() }
func (h *fakeHost) ResumeHintBeforeClose() string {
	return "pigo --resume " + h.sessionIDLocked()
}

func (h *fakeHost) sessionIDLocked() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.snap.Session.ID
}

func (h *fakeHost) Events() <-chan agenthost.Event { return h.events }

func (h *fakeHost) Commands() []agenthost.CommandInfo {
	return []agenthost.CommandInfo{{Name: "/status", Description: "show status"}}
}

func (h *fakeHost) SessionView() (agenthost.SessionView, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.running {
		return agenthost.SessionView{}, hostapi.ErrBusy
	}
	return agenthost.SessionView{Snapshot: h.snap, History: append(agentcore.MessageList(nil), h.history...)}, nil
}

func (h *fakeHost) StatusReport() (string, error)   { return "status", nil }
func (h *fakeHost) SessionReport() (string, error)  { return "session", nil }
func (h *fakeHost) MemoryReport() (string, error)   { return "memory", nil }
func (h *fakeHost) PerfReport(bool) (string, error) { return "perf", nil }

func (h *fakeHost) Submit(_ context.Context, req agenthost.SubmitRequest) (agenthost.SubmitResult, error) {
	h.mu.Lock()
	h.submits = append(h.submits, req)
	res, err, script, ctx := h.submitRes, h.submitErr, h.onSubmit, h.runCtx
	if err == nil && script != nil {
		h.running = true
	}
	h.mu.Unlock()
	if err != nil || script == nil {
		// Even an unscripted host produces a minimal turn so a test that only
		// cares about the round trip does not hang waiting for done.
		if err == nil {
			go func() {
				h.emit(agenthost.RunStarted{RunID: "run-1", Prompt: promptText(req)})
				h.emit(agenthost.TextDelta{RunID: "run-1", Delta: "ok"})
				h.emit(agenthost.TurnEnd{RunID: "run-1", Message: assistantMessage("ok", "", "")})
				h.setRunning(false)
				h.emit(agenthost.Done{RunID: "run-1"})
			}()
		}
		return res, err
	}
	go script(h, ctx, req)
	return res, nil
}

// submitRequests returns every prompt the host received, in order.
func (h *fakeHost) submitRequests() []agenthost.SubmitRequest {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]agenthost.SubmitRequest(nil), h.submits...)
}

func (h *fakeHost) setRunning(running bool) {
	h.mu.Lock()
	h.running = running
	h.snap.Rev++
	h.mu.Unlock()
}

func (h *fakeHost) setSnapshot(fn func(*agenthost.Snapshot)) {
	h.mu.Lock()
	fn(&h.snap)
	h.mu.Unlock()
}

func (h *fakeHost) emit(ev agenthost.Event) {
	select {
	case h.events <- ev:
	case <-time.After(10 * time.Second):
		panic("fakeHost: event channel blocked for 10s")
	}
}

func (h *fakeHost) Cancel() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.cancelRes.Stopped
}

func (h *fakeHost) CancelDetailed() agenthost.CancelResult {
	h.mu.Lock()
	res := h.cancelRes
	h.mu.Unlock()
	// A cancel interrupts whatever the script is parked on, exactly like the real
	// host cancelling the run's context.
	h.runCancel()
	return res
}

func (h *fakeHost) Close(context.Context) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.closed {
		h.closed = true
		h.runCancel()
		close(h.events)
	}
	return h.closeErr
}

func (h *fakeHost) CloseResult() agenthost.CloseResult {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.closeRes
}

func (h *fakeHost) ClearSessionGrants() {
	h.mu.Lock()
	h.grants++
	h.mu.Unlock()
}

func (h *fakeHost) SetDenySideEffects(deny bool) {
	h.mu.Lock()
	h.denyCalls = append(h.denyCalls, deny)
	h.snap.Rev++
	h.mu.Unlock()
}

// setHistory replaces the host's transcript and commits it the way a real host
// does at a safe point: a ViewChanged frame with the full replay history, which
// the manager's hub keeps as its history shadow for the next resume. Changing
// h.history alone would not be visible to a resume.
func (h *fakeHost) setHistory(msgs ...agentcore.AgentMessage) {
	h.mu.Lock()
	h.history = append(agentcore.MessageList(nil), msgs...)
	rev := h.historyRev + 1
	h.historyRev = rev
	list := append(agentcore.MessageList(nil), h.history...)
	h.mu.Unlock()
	h.emit(agenthost.ViewChanged{History: list, Complete: true, ViewRev: rev})
}

func (h *fakeHost) HistorySnapshot() agenthost.HistorySnapshot {
	h.mu.Lock()
	defer h.mu.Unlock()
	return agenthost.HistorySnapshot{History: append(agentcore.MessageList(nil), h.history...), Complete: true}
}

func (h *fakeHost) AttachTool(string) (agenthost.ToolAttachment, error) {
	return agenthost.ToolAttachment{}, agenthost.ErrNoSuchCall
}

// Compact/Reload/SetModel etc. are not on any attach/serve path this suite
// exercises: the embedded nil Host interface fails loudly if one is reached.

// promptText is the user text a SubmitRequest carries. The manager sends the
// structured content and the raw text together; the raw form is the fallback.
func promptText(req agenthost.SubmitRequest) string {
	if req.Raw != "" {
		return req.Raw
	}
	return agentcore.ContentToText(req.Content)
}

// assistantMessage builds an assistant message with a text block, a stop reason
// and (optionally) an in-band error message.
func assistantMessage(text, stopReason, errorMessage string) agentcore.AssistantMessage {
	if stopReason == "" {
		stopReason = agentcore.StopReasonEndTurn
	}
	return agentcore.AssistantMessage{
		RoleField:    agentcore.RoleAssistant,
		Content:      agentcore.ContentList{agentcore.NewTextContent(text)},
		StopReason:   stopReason,
		ErrorMessage: errorMessage,
	}
}

// emitReply emits one complete text turn: run.started, thinking (optional), the
// reply split into two deltas, turn.end and done. Splitting the reply is what
// makes the anti-duplication assertion meaningful.
func (h *fakeHost) emitReply(runID, reply string) {
	h.emit(agenthost.RunStarted{RunID: runID, Prompt: "prompt"})
	half := len(reply) / 2
	h.emit(agenthost.TextDelta{RunID: runID, Delta: reply[:half]})
	h.emit(agenthost.TextDelta{RunID: runID, Delta: reply[half:]})
	h.emit(agenthost.TurnEnd{RunID: runID, Message: assistantMessage(reply, agentcore.StopReasonEndTurn, "")})
	h.setRunning(false)
	h.emit(agenthost.Done{RunID: runID})
}

// requestPermission asks the manager's approver (the host's permission gate) for
// one tool call and records the decision, exactly as the runtime's permission
// gate would.
func (h *fakeHost) requestPermission(ctx context.Context, tool, summary string) (agenthost.PermissionDecision, error) {
	dec, err := h.approver.ApproveTool(ctx, agenthost.PermissionRequest{
		CallID: "call-1", ToolName: tool, InputPreview: summary, Cwd: h.Snapshot().Session.Cwd,
	})
	h.mu.Lock()
	h.decisions = append(h.decisions, dec)
	if err != nil {
		h.decisionErr = err
	}
	h.mu.Unlock()
	return dec, err
}

// permissionDecisions returns every decision the approver returned, in order,
// plus the last error.
func (h *fakeHost) permissionDecisions() ([]agenthost.PermissionDecision, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]agenthost.PermissionDecision(nil), h.decisions...), h.decisionErr
}

// askOperator asks the manager's prompter (the question tool's seam) and records
// the outcome.
func (h *fakeHost) askOperator(ctx context.Context, questions ...string) (agentcore.AskResponse, error) {
	req := agentcore.AskRequest{}
	for _, q := range questions {
		req.Questions = append(req.Questions, agentcore.AskQuestion{Question: q, Options: []string{"yes", "no"}})
	}
	res, err := h.prompter.Ask(ctx, req)
	h.mu.Lock()
	h.askCalls++
	h.askErr = err
	h.mu.Unlock()
	return res, err
}

// askOutcome reports how many asks the host made and the last error.
func (h *fakeHost) askOutcome() (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.askCalls, h.askErr
}

// emitTurn closes a turn whose run.started was already emitted: the reply as two
// deltas, turn.end and done. split is honoured so the anti-duplication property
// holds for scripted turns too.
func (h *fakeHost) emitTurn(runID, reply string) {
	half := len(reply) / 2
	h.emit(agenthost.TextDelta{RunID: runID, Delta: reply[:half]})
	h.emit(agenthost.TextDelta{RunID: runID, Delta: reply[half:]})
	h.emit(agenthost.TurnEnd{RunID: runID, Message: assistantMessage(reply, agentcore.StopReasonEndTurn, "")})
	h.setRunning(false)
	h.emit(agenthost.Done{RunID: runID})
}

// replyScript returns a Submit script that renders reply and then settles,
// waiting on gate first when one is given. entered, when non-nil, receives a
// value as soon as the prompt is submitted.
func replyScript(reply string, gate <-chan struct{}, entered chan<- struct{}) func(*fakeHost, context.Context, agenthost.SubmitRequest) {
	return func(h *fakeHost, ctx context.Context, _ agenthost.SubmitRequest) {
		if entered != nil {
			go func() {
				select {
				case entered <- struct{}{}:
				default:
				}
			}()
		}
		if gate != nil {
			select {
			case <-gate:
			case <-ctx.Done():
				return
			}
		}
		h.emitReply("run-1", reply)
	}
}

// fakeFactory builds one fakeHost per session and records the SessionConfig the
// manager handed over, so tests can assert what reached the factory.
type fakeFactory struct {
	// reply is the default turn text when no script is configured.
	reply string

	mu     sync.Mutex
	hosts  []*fakeHost
	cfgs   []hostmanager.SessionConfig
	script func(h *fakeHost, ctx context.Context, req agenthost.SubmitRequest)
	// submitRes overrides the Submit result (SubmitQueued, SubmitRefused, …).
	submitRes *agenthost.SubmitResult
	submitErr error
	cancelRes *agenthost.CancelResult
	// started is signalled (buffered, non-blocking) whenever a prompt arrives.
	started chan struct{}
}

func (f *fakeFactory) NewSession(_ context.Context, cfg hostmanager.SessionConfig) (agenthost.Host, error) {
	h := newFakeHost(cfg.Cwd, cfg.SessionID, cfg.Model)
	h.approver = cfg.Approver
	h.prompter = cfg.Prompter
	f.mu.Lock()
	if f.script != nil {
		h.onSubmit = f.script
	} else {
		reply := f.reply
		if reply == "" {
			reply = "scripted reply"
		}
		h.onSubmit = replyScript(reply, nil, nil)
	}
	if f.submitRes != nil {
		h.submitRes = *f.submitRes
	}
	h.submitErr = f.submitErr
	if f.cancelRes != nil {
		h.cancelRes = *f.cancelRes
	}
	f.hosts = append(f.hosts, h)
	f.cfgs = append(f.cfgs, cfg)
	f.mu.Unlock()
	return h, nil
}

// latest returns the most recently created host.
func (f *fakeFactory) latest() *fakeHost {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.hosts) == 0 {
		return nil
	}
	return f.hosts[len(f.hosts)-1]
}

// at returns the host built for the i-th session the test created.
func (f *fakeFactory) at(i int) *fakeHost {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i < 0 || i >= len(f.hosts) {
		return nil
	}
	return f.hosts[i]
}

// count reports how many hosts the factory built.
func (f *fakeFactory) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.hosts)
}

// configs returns the SessionConfig values the manager handed the factory.
func (f *fakeFactory) configs() []hostmanager.SessionConfig {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]hostmanager.SessionConfig(nil), f.cfgs...)
}

// ---------- host fixture ----------

// hostFixture is one in-process host on a private state directory.
type hostFixture struct {
	Dir    string
	Socket string
	// Fake is the scripted factory when the fixture uses one (nil for a real
	// agenthost fixture).
	Fake *fakeFactory
	Srv  *hostserver.Server
	Cfg  hostserver.Config
}

// baseHostConfig is the hermetic starting point for every in-process host: a
// private PIGO_HOME (trust store, session store), a private state directory and a
// private startup cwd, so no fixture ever touches the developer's real state.
func baseHostConfig(t *testing.T, factory hostmanager.SpecFactory) hostserver.Config {
	t.Helper()
	t.Setenv("PIGO_HOME", t.TempDir())
	return hostserver.Config{
		Dir:         t.TempDir(),
		SpecFactory: factory,
		StartupCwd:  t.TempDir(),
		Build:       "test",
	}
}

// startTestHost runs a host backed by the scripted factory.
func startTestHost(t *testing.T, factory *fakeFactory, mutate ...func(*hostserver.Config)) *hostFixture {
	t.Helper()
	cfg := baseHostConfig(t, factory)
	for _, m := range mutate {
		m(&cfg)
	}
	return serveTestHost(t, cfg, factory)
}

// serveTestHost starts one server on an already-built Config and returns it once
// the endpoint accepts connections. Cleanup shuts the host down the graceful
// way, so a failing assertion cannot leave a socket behind.
func serveTestHost(t *testing.T, cfg hostserver.Config, fake *fakeFactory) *hostFixture {
	t.Helper()
	srv, err := hostserver.NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Listen(); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-served:
		case <-time.After(20 * time.Second):
			t.Errorf("Serve did not return after the host stopped")
		}
	})
	awaitSocket(t, cfg.Dir)
	return &hostFixture{Dir: cfg.Dir, Socket: srv.Socket(), Fake: fake, Srv: srv, Cfg: cfg}
}

// runningHost is startTestHost for the tests that must take the host down at a
// chosen moment.
func runningHost(t *testing.T, factory *fakeFactory) *hostFixture {
	t.Helper()
	return startTestHost(t, factory)
}

// ---------- serve-in-background ----------

// backgroundServe is one in-process `pigo serve` run started by a test.
type backgroundServe struct {
	dir         string
	out, errOut *syncBuffer
	finished    chan struct{}
	code        int
}

// serveInBackground runs `pigo serve` in this process. Cleanup stops the host the
// way a user would, so a failing assertion cannot leave a listener (or its socket)
// behind; a test that stops it itself can just wait.
func serveInBackground(t *testing.T, opts ServeOptions) *backgroundServe {
	t.Helper()
	s := &backgroundServe{
		dir:      opts.Dir,
		out:      &syncBuffer{},
		errOut:   &syncBuffer{},
		finished: make(chan struct{}),
	}
	go func() {
		defer close(s.finished)
		s.code = Run(nil, opts, s.out, s.errOut)
	}()
	t.Cleanup(func() {
		select {
		case <-s.finished:
			return
		default:
		}
		var so, se bytes.Buffer
		Run([]string{"stop"}, ServeOptions{Dir: s.dir}, &so, &se)
		select {
		case <-s.finished:
		case <-time.After(15 * time.Second):
			t.Errorf("serve did not exit after stop: %s", s.errOut.String())
		}
	})
	return s
}

// wait blocks until the serve call returns.
func (s *backgroundServe) wait(t *testing.T) int {
	t.Helper()
	select {
	case <-s.finished:
		return s.code
	case <-time.After(20 * time.Second):
		t.Fatalf("serve did not exit: %s", s.errOut.String())
		return -1
	}
}

// leftoverSocket recreates what a SIGKILLed host leaves behind: an endpoint that
// is named but accepts nothing. On POSIX that is a bound-then-closed socket file;
// a named pipe disappears with its listener, so on Windows the crash footprint is
// simply a pipe name nobody serves.
func leftoverSocket(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	socket := hostpath.SocketPath(dir)
	if goruntime.GOOS == "windows" {
		return socket
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	// Without this a closed listener unlinks its path, which would simulate a
	// clean shutdown rather than a crash.
	ln.SetUnlinkOnClose(false)
	if err := ln.Close(); err != nil {
		t.Fatalf("close listener: %v", err)
	}
	return socket
}

// readTrustStore returns the contents of the persistent trust store under this
// test's private PIGO_HOME and whether it exists at all. A serve or an attach
// must never write it on its own: trust is persisted only by an explicit /trust
// decision.
func readTrustStore(t *testing.T) ([]byte, bool) {
	t.Helper()
	home := os.Getenv("PIGO_HOME")
	if home == "" {
		t.Fatal("readTrustStore needs a hermetic PIGO_HOME")
	}
	data, err := os.ReadFile(filepath.Join(home, "trust.json"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false
		}
		t.Fatalf("read trust store: %v", err)
	}
	return data, true
}

// mustJSON marshals v into a json.RawMessage for scripted wire payloads.
func mustJSON(v any) json.RawMessage {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return raw
}

// wireEvent assembles a sequenced WireEvent for the attacher's renderer tests.
func wireEvent(sessionID, typ string, seq uint64, data any) hostapi.WireEvent {
	ev := hostapi.WireEvent{Type: typ, SessionID: sessionID, Epoch: "e-1", Seq: seq}
	if data != nil {
		ev.Data = mustJSON(data)
	}
	return ev
}

// newRenderAttacher builds an attacher over a closed writer for renderer-only
// tests: no host, no socket, just the drawing rules.
func newRenderAttacher(out io.Writer) *attacher {
	a := newAttacher(nil, out, io.Discard)
	a.bootstrapped = true
	return a
}

// renderAll feeds events through the attacher's live renderer.
func (a *attacher) renderAll(events []hostapi.WireEvent) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, ev := range events {
		a.renderLocked(ev)
	}
}

// Note: no test in this suite sends os.Interrupt to the process. attach installs
// its signal handler only when stdin is os.Stdin, and a buffer or pipe (the only
// thing a test can drive) never is; cancel coverage therefore calls cancelTurn
// directly (attach_lifecycle_test.go) or cancels host-side.
