package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
)

// This file holds the ACP test doubles shared by the protocol tests:
//
//   - fakeHost is a scriptable agenthost.Host: the test decides exactly which
//     event frames a run emits and what CancelDetailed / Close answer, while the
//     embedded interface makes an unexpected host call fail loudly.
//   - testPeer is the client end of a real jsonrpc connection over io.Pipe: it
//     speaks raw ndjson lines, demultiplexes responses, notifications and
//     server-initiated requests, and lets a test assert the exact wire order.

// ambientPIGOHome is the PIGO_HOME the test process was started with. startPeer
// compares against it so that a value inherited from the developer's shell is
// replaced with a temp dir (hermetic tests) while a value a test chose itself is
// respected.
var ambientPIGOHome = os.Getenv("PIGO_HOME")

// ---------------------------------------------------------------------------
// fakeHost
// ---------------------------------------------------------------------------

// fakeHost is one scripted agenthost.Host. Only the methods the ACP adapter may
// call are implemented; anything else panics on the nil embedded interface,
// which is what a test wants to hear about.
type fakeHost struct {
	agenthost.Host

	mu     sync.Mutex
	snap   agenthost.Snapshot
	events chan agenthost.Event

	emitMu       sync.Mutex
	eventsClosed bool

	runSeq      int
	currentRun  string
	submits     []agenthost.SubmitRequest
	submitErr   error
	forceQueue  bool
	queueID     uint64
	forceReload bool
	autoRun     func(h *fakeHost, runID string, req agenthost.SubmitRequest)

	cancelCalls   int
	cancelResults []agenthost.CancelResult
	cancelHook    func()
	cancelDone    chan struct{}
	cancelOnce    sync.Once

	closeCount  int
	closeErr    error
	closeHook   func(ctx context.Context) error
	closeResult agenthost.CloseResult

	models         []agenthost.ModelChoice
	setModelErr    error
	setThinkingErr error
	denyCalls      []bool
	eventsOnce     *sync.Once

	withdrawCalls  []uint64
	withdrawResult bool

	// history is what HistorySnapshot answers with (session/load replay): the
	// test decides the persisted conversation a load must replay.
	history agentcore.MessageList
	// historyHook, when set, runs inside HistorySnapshot (outside the host lock)
	// so a test can inject a live frame into the emit gate at the exact moment
	// the snapshot is taken — the race the active-load protocol guards against.
	historyHook func()
	// historyGate, when non-nil, blocks HistorySnapshot until it is closed, so a
	// test can hold a session inside the replaying state deterministically.
	historyGate chan struct{}
	// subAgents is what SubAgentsSnapshot reports; a non-empty list makes the
	// host non-quiescent for an active session/load (spec §3.4).
	subAgents []agenthost.SubAgentSnapshot
}

func newFakeHost() *fakeHost {
	h := &fakeHost{
		events:     make(chan agenthost.Event, 512),
		eventsOnce: &sync.Once{},
		snap: agenthost.Snapshot{
			Session: agenthost.SessionInfo{ID: "sess", Cwd: "/tmp"},
			Model:   agenthost.ModelInfo{ID: "provider/model-a", Thinking: agentcore.ThinkingMedium},
		},
	}
	return h
}

func (h *fakeHost) Snapshot() agenthost.Snapshot {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.snap
}

func (h *fakeHost) Events() <-chan agenthost.Event { return h.events }

// HistorySnapshot answers the committed conversation a session/load replays
// (spec §3.7). The test scripts it through setHistory before the load.
func (h *fakeHost) HistorySnapshot() agenthost.HistorySnapshot {
	h.mu.Lock()
	hist := append(agentcore.MessageList(nil), h.history...)
	hook := h.historyHook
	gate := h.historyGate
	h.mu.Unlock()
	if gate != nil {
		<-gate
	}
	if hook != nil {
		hook()
	}
	return agenthost.HistorySnapshot{History: hist, Complete: true}
}

// SubAgentsSnapshot answers the background sub-agent projection: an active
// session/load refuses to replay while a sub-agent is running (spec §3.4).
func (h *fakeHost) SubAgentsSnapshot() ([]agenthost.SubAgentSnapshot, uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]agenthost.SubAgentSnapshot(nil), h.subAgents...), 0
}

// setHistory scripts the conversation the next session/load replays.
func (h *fakeHost) setHistory(hist agentcore.MessageList) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.history = append(agentcore.MessageList(nil), hist...)
}

// setSubAgents scripts the background sub-agent projection.
func (h *fakeHost) setSubAgents(list ...agenthost.SubAgentSnapshot) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.subAgents = append([]agenthost.SubAgentSnapshot(nil), list...)
}

// emit sends one event frame from the test's scripted run. It is a no-op once
// the host has closed its channel, so a late scripted frame cannot panic.
func (h *fakeHost) emit(ev agenthost.Event) {
	h.emitMu.Lock()
	defer h.emitMu.Unlock()
	if h.eventsClosed {
		return
	}
	h.events <- ev
}

// closeEvents closes the event channel exactly once (the host's finalizer).
func (h *fakeHost) closeEvents() {
	h.emitMu.Lock()
	defer h.emitMu.Unlock()
	if h.eventsClosed {
		return
	}
	h.eventsClosed = true
	close(h.events)
}

// startRun makes a run appear in the snapshot (Busy/Running) and emits
// RunStarted. Submit calls it for the normal path; a test can use it directly
// to simulate a host-side run.
func (h *fakeHost) startRun(prompt string) string {
	h.mu.Lock()
	h.runSeq++
	runID := fmt.Sprintf("run-%d", h.runSeq)
	h.currentRun = runID
	h.snap.Busy = true
	h.snap.Running = true
	h.mu.Unlock()
	h.emit(agenthost.RunStarted{RunID: runID, Prompt: prompt})
	return runID
}

// endRun publishes an idle snapshot and emits Done (the host's order: the
// snapshot goes idle right before/at Done).
func (h *fakeHost) endRun(runID string, doneErr error) {
	h.mu.Lock()
	h.snap.Busy = false
	h.snap.Running = false
	h.mu.Unlock()
	h.emit(agenthost.Done{RunID: runID, Err: doneErr})
}

func (h *fakeHost) Submit(ctx context.Context, req agenthost.SubmitRequest) (agenthost.SubmitResult, error) {
	h.mu.Lock()
	h.submits = append(h.submits, req)
	forceQueue, forceReload := h.forceQueue, h.forceReload
	queueID := h.queueID
	submitErr := h.submitErr
	auto := h.autoRun
	h.mu.Unlock()

	if submitErr != nil {
		return agenthost.SubmitResult{State: agenthost.SubmitRefused}, submitErr
	}
	if forceQueue {
		return agenthost.SubmitResult{State: agenthost.SubmitQueued, QueueID: queueID}, nil
	}
	if forceReload {
		return agenthost.SubmitResult{State: agenthost.SubmitAwaitingReload}, nil
	}
	runID := h.startRun(req.Display)
	if auto != nil {
		go auto(h, runID, req)
	}
	return agenthost.SubmitResult{State: agenthost.SubmitStarted, RunID: runID}, nil
}

func (h *fakeHost) CancelDetailed() agenthost.CancelResult {
	h.mu.Lock()
	h.cancelCalls++
	done := h.cancelDone
	var res agenthost.CancelResult
	if len(h.cancelResults) > 0 {
		res = h.cancelResults[0]
		if len(h.cancelResults) > 1 {
			h.cancelResults = h.cancelResults[1:]
		}
	} else {
		res = agenthost.CancelResult{Stopped: true, Running: true, Operation: agenthost.CancelOpRun, RunID: h.currentRun}
	}
	hook := h.cancelHook
	h.mu.Unlock()
	if done != nil {
		h.cancelOnce.Do(func() { close(done) })
	}
	if hook != nil {
		hook()
	}
	return res
}

func (h *fakeHost) Close(ctx context.Context) error {
	h.mu.Lock()
	h.closeCount++
	err := h.closeErr
	hook := h.closeHook
	res := h.closeResult
	h.mu.Unlock()
	if hook != nil {
		if herr := hook(ctx); herr != nil {
			return herr
		}
	}
	if err != nil {
		return err
	}
	h.mu.Lock()
	h.snap.Busy = false
	h.snap.Running = false
	h.mu.Unlock()
	h.closeEvents()
	_ = res
	return nil
}

func (h *fakeHost) CloseResult() agenthost.CloseResult {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.closeResult
}

func (h *fakeHost) SetDenySideEffects(deny bool) {
	h.mu.Lock()
	h.denyCalls = append(h.denyCalls, deny)
	h.mu.Unlock()
}

func (h *fakeHost) denyHistory() []bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]bool(nil), h.denyCalls...)
}

func (h *fakeHost) ListModels(ctx context.Context) ([]agenthost.ModelChoice, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]agenthost.ModelChoice(nil), h.models...), nil
}

func (h *fakeHost) SetModel(ctx context.Context, id string) (agenthost.SetResult, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.setModelErr != nil {
		return agenthost.SetResult{Snapshot: h.snap}, h.setModelErr
	}
	h.snap.Model.ID = id
	h.snap.Pending = nil
	return agenthost.SetResult{Snapshot: h.snap}, nil
}

func (h *fakeHost) SetThinking(ctx context.Context, l agentcore.ThinkingLevel) (agenthost.SetResult, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.setThinkingErr != nil {
		return agenthost.SetResult{Snapshot: h.snap}, h.setThinkingErr
	}
	h.snap.Model.Thinking = l
	h.snap.Pending = nil
	return agenthost.SetResult{Snapshot: h.snap}, nil
}

// WithdrawQueued is the optional queue-withdrawal capability. It records the
// ids it was asked to withdraw.
func (h *fakeHost) WithdrawQueued(queueID uint64) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.withdrawCalls = append(h.withdrawCalls, queueID)
	return h.withdrawResult
}

func (h *fakeHost) WithdrawQueuedResult() bool { return h.withdrawResult }

func (h *fakeHost) submitCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.submits)
}

// noWithdrawHost hides WithdrawQueued: it promotes the Host interface methods of
// the wrapped *fakeHost but does not implement queueWithdrawer.
type noWithdrawHost struct {
	agenthost.Host
}

// ---------------------------------------------------------------------------
// testPeer: the client end of a real jsonrpc connection
// ---------------------------------------------------------------------------

type rpcMsg struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   json.RawMessage `json:"error,omitempty"`
}

// stopReason decodes a session/prompt result.
func (m rpcMsg) stopReason(t *testing.T) string {
	t.Helper()
	var out struct {
		StopReason string `json:"stopReason"`
	}
	if err := json.Unmarshal(m.Result, &out); err != nil {
		t.Fatalf("result is not a prompt response: %s (%v)", m.Result, err)
	}
	return out.StopReason
}

func (m rpcMsg) resultString(t *testing.T) string {
	t.Helper()
	var s string
	if err := json.Unmarshal(m.Result, &s); err != nil {
		t.Fatalf("result is not a string: %s", m.Result)
	}
	return s
}

func (m rpcMsg) errorCode(t *testing.T) int {
	t.Helper()
	var e struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(m.Error, &e); err != nil {
		t.Fatalf("error is not a JSON-RPC error object: %s", m.Error)
	}
	return e.Code
}

func (m rpcMsg) errorMessage(t *testing.T) string {
	t.Helper()
	var e struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(m.Error, &e); err != nil {
		t.Fatalf("error is not a JSON-RPC error object: %s", m.Error)
	}
	return e.Message
}

func (m rpcMsg) errorData(t *testing.T) json.RawMessage {
	t.Helper()
	var e struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(m.Error, &e); err != nil {
		t.Fatalf("error is not a JSON-RPC error object: %s", m.Error)
	}
	return e.Data
}

// testPeer drives one acp.Server over pipes.
type testPeer struct {
	t      *testing.T
	server *Server

	c2sW *io.PipeWriter
	s2cR *io.PipeReader
	c2sR *io.PipeReader
	s2cW *io.PipeWriter

	writeMu sync.Mutex
	nextID  atomic.Int64

	mu      sync.Mutex
	pending map[string]chan rpcMsg

	notes   chan rpcMsg
	reqs    chan rpcMsg
	skipped []rpcMsg

	// onRequest, when set, answers a server-initiated request automatically
	// (called from the reader goroutine, so it must not block on the test).
	onRequest func(m rpcMsg)

	closed chan struct{}
}

// startPeer starts an acp.Server with factory over pipes and returns the client
// end. The server is shut down when the test ends.
func startPeer(t *testing.T, factory HostFactory, mutate func(*Options)) *testPeer {
	t.Helper()
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	opts := Options{Version: "test-version", Factory: factory, CloseGrace: 500 * time.Millisecond}
	if mutate != nil {
		mutate(&opts)
	}
	// Isolation (AGENTS.md §Testing notes): a Server that was not given a store
	// opens the default one on the first session/new (Server.ensureStore ->
	// session.OpenDefaultStore), which would read the developer's real
	// ~/.pigo/sessions and create ~/.pigo in a clean HOME. Point PIGO_HOME at a
	// per-test temp dir unless the test installed its own store or deliberately
	// chose its own PIGO_HOME (ambientPIGOHome is what the process was started
	// with, so an inherited value never leaks through). No test in this package
	// runs t.Parallel, which is what makes t.Setenv safe here; a future parallel
	// test must pass Options.Store instead.
	if opts.Store == nil {
		if cur := os.Getenv("PIGO_HOME"); cur == "" || cur == ambientPIGOHome {
			t.Setenv("PIGO_HOME", t.TempDir())
		}
	}
	srv, err := NewServer(opts)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	p := &testPeer{
		t:       t,
		server:  srv,
		c2sW:    c2sW,
		s2cR:    s2cR,
		c2sR:    c2sR,
		s2cW:    s2cW,
		pending: make(map[string]chan rpcMsg),
		notes:   make(chan rpcMsg, 1024),
		reqs:    make(chan rpcMsg, 64),
		closed:  make(chan struct{}),
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ctx, c2sR, s2cW) }()
	go p.readLoop()
	t.Cleanup(func() {
		cancel()
		_ = c2sW.Close()
		_ = s2cR.Close()
		select {
		case <-p.closed:
		case <-time.After(3 * time.Second):
			t.Errorf("peer read loop did not exit")
		}
		select {
		case <-served:
		case <-time.After(3 * time.Second):
			t.Errorf("server did not stop")
		}
	})
	return p
}

func (p *testPeer) readLoop() {
	defer close(p.closed)
	br := bufio.NewReader(p.s2cR)
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := strings.TrimSpace(string(line))
			if trimmed != "" {
				var m rpcMsg
				if jerr := json.Unmarshal([]byte(trimmed), &m); jerr != nil {
					p.t.Errorf("server wrote non-JSON on stdout: %q (%v)", trimmed, jerr)
				} else {
					p.dispatch(m)
				}
			}
		}
		if err != nil {
			return
		}
	}
}

func (p *testPeer) dispatch(m rpcMsg) {
	hasID := len(m.ID) > 0 && string(m.ID) != "null"
	switch {
	case m.Method != "" && hasID:
		// A server-initiated request.
		p.mu.Lock()
		hook := p.onRequest
		p.mu.Unlock()
		if hook != nil {
			hook(m)
			return
		}
		select {
		case p.reqs <- m:
		default:
			p.t.Errorf("too many unhandled server requests")
		}
	case m.Method != "":
		p.notes <- m
	default:
		key := string(m.ID)
		p.mu.Lock()
		ch := p.pending[key]
		delete(p.pending, key)
		p.mu.Unlock()
		if ch != nil {
			ch <- m
		}
	}
}

func (p *testPeer) writeLine(v any) {
	p.t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		p.t.Fatalf("marshal: %v", err)
	}
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	if _, err := p.c2sW.Write(append(raw, '\n')); err != nil {
		p.t.Fatalf("write to server: %v", err)
	}
}

func (p *testPeer) writeRaw(line string) {
	p.t.Helper()
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	if _, err := p.c2sW.Write([]byte(line + "\n")); err != nil {
		p.t.Fatalf("write raw to server: %v", err)
	}
}

// call sends a request and waits for its response.
func (p *testPeer) call(method string, params any) rpcMsg {
	p.t.Helper()
	id := p.nextID.Add(1)
	idRaw, _ := json.Marshal(id)
	key := string(idRaw)
	ch := make(chan rpcMsg, 1)
	p.mu.Lock()
	p.pending[key] = ch
	p.mu.Unlock()
	req := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
	if params != nil {
		req["params"] = params
	}
	p.writeLine(req)
	select {
	case m := <-ch:
		return m
	case <-time.After(5 * time.Second):
		p.t.Fatalf("timed out waiting for the response to %s", method)
		return rpcMsg{}
	}
}

// callAsync sends a request without waiting and returns its wire id and the
// channel the response will arrive on.
func (p *testPeer) callAsync(method string, params any) (json.RawMessage, <-chan rpcMsg) {
	p.t.Helper()
	id := p.nextID.Add(1)
	idRaw, _ := json.Marshal(id)
	key := string(idRaw)
	ch := make(chan rpcMsg, 1)
	p.mu.Lock()
	p.pending[key] = ch
	p.mu.Unlock()
	req := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
	if params != nil {
		req["params"] = params
	}
	p.writeLine(req)
	return idRaw, ch
}

// callRawParams sends a request whose params member is exactly raw (used to
// feed malformed bodies).
func (p *testPeer) callRawParams(method string, raw json.RawMessage) rpcMsg {
	p.t.Helper()
	id := p.nextID.Add(1)
	idRaw, _ := json.Marshal(id)
	key := string(idRaw)
	ch := make(chan rpcMsg, 1)
	p.mu.Lock()
	p.pending[key] = ch
	p.mu.Unlock()
	p.writeLine(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": json.RawMessage(raw)})
	select {
	case m := <-ch:
		return m
	case <-time.After(5 * time.Second):
		p.t.Fatalf("timed out waiting for the response to %s", method)
		return rpcMsg{}
	}
}

func (p *testPeer) notify(method string, params any) {
	p.t.Helper()
	msg := map[string]any{"jsonrpc": "2.0", "method": method}
	if params != nil {
		msg["params"] = params
	}
	p.writeLine(msg)
}

// respond answers a server-initiated request id.
func (p *testPeer) respond(id json.RawMessage, result any) {
	p.t.Helper()
	p.writeLine(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(id), "result": result})
}

func (p *testPeer) respondError(id json.RawMessage, code int, message string) {
	p.t.Helper()
	p.writeLine(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(id), "error": map[string]any{"code": code, "message": message}})
}

// nextNote waits for the next server notification.
func (p *testPeer) nextNote(timeout time.Duration) (rpcMsg, bool) {
	select {
	case m := <-p.notes:
		return m, true
	case <-time.After(timeout):
		return rpcMsg{}, false
	}
}

// nextUpdate waits for the next session/update notification (asserting the
// method) and returns its update object.
func (p *testPeer) nextUpdate() map[string]any {
	p.t.Helper()
	for {
		m, ok := p.nextNote(5 * time.Second)
		if !ok {
			p.t.Fatalf("timed out waiting for a session/update notification")
		}
		if m.Method != MethodSessionUpdate {
			p.t.Fatalf("unexpected notification %q: %s", m.Method, m.Params)
		}
		var params struct {
			SessionID string         `json:"sessionId"`
			Update    map[string]any `json:"update"`
		}
		if err := json.Unmarshal(m.Params, &params); err != nil {
			p.t.Fatalf("bad session/update params: %v", err)
		}
		return params.Update
	}
}

// nextMatchingUpdate waits until a session/update whose sessionUpdate member
// equals kind arrives, and returns it.
func (p *testPeer) nextMatchingUpdate(kind string) map[string]any {
	p.t.Helper()
	for {
		upd := p.nextUpdate()
		if upd["sessionUpdate"] == kind {
			return upd
		}
	}
}

// nextServerRequest waits for a server-initiated request.
func (p *testPeer) nextServerRequest() rpcMsg {
	p.t.Helper()
	select {
	case m := <-p.reqs:
		return m
	case <-time.After(5 * time.Second):
		p.t.Fatalf("timed out waiting for a server-initiated request")
		return rpcMsg{}
	}
}

// initialize performs the handshake and fails the test if it does not succeed.
func (p *testPeer) initialize(caps map[string]any) rpcMsg {
	p.t.Helper()
	params := map[string]any{"protocolVersion": 1, "clientCapabilities": caps}
	raw, _ := json.Marshal(params)
	var req map[string]any
	_ = json.Unmarshal(raw, &req)
	resp := p.call(MethodInitialize, req)
	if len(resp.Error) > 0 {
		p.t.Fatalf("initialize failed: %s", resp.Error)
	}
	return resp
}

// ---------------------------------------------------------------------------
// small helpers
// ---------------------------------------------------------------------------

// mustFail fails the test unless the response is an error with the given code.
func mustErrorCode(t *testing.T, resp rpcMsg, want int) {
	t.Helper()
	if len(resp.Error) == 0 {
		t.Fatalf("expected error %d, got result %s", want, resp.Result)
	}
	if got := resp.errorCode(t); got != want {
		t.Fatalf("error code = %d, want %d (message %q)", got, want, resp.errorMessage(t))
	}
}

func mustResult(t *testing.T, resp rpcMsg) {
	t.Helper()
	if len(resp.Error) > 0 {
		t.Fatalf("unexpected error: %s", resp.Error)
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func errIs(err, target error) bool { return errors.Is(err, target) }

// itoa renders a small non-negative integer without importing strconv at every
// call site in the tests.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

// writeFile writes a small text file, creating parents as needed.
func writeFile(path, content string) error {
	return os.WriteFile(path, []byte(content), 0o644)
}
