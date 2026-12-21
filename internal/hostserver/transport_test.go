// This file tests the local transport itself: the bytes on the socket, the
// hello handshake, the request/response and notification framing, the bounded
// outbound path and the shutdown order (§4.1, §5.1, §6.4).
//
// The tests speak NDJSON directly instead of going through a client library, so
// what they pin is the wire behaviour a client will actually meet: status codes,
// ids echoed verbatim, when a connection closes and when it does not.
package hostserver

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostmanager"
	"github.com/roberChen/pigo/internal/hostpath"
)

// ---------- fake runtime ----------

// testHost is the smallest agenthost.Host that can back a session. The embedded
// (nil) interface is deliberate: any method a test path calls without a stub
// panics with a nil dereference, which fails the test loudly instead of
// returning a zero value that looks like a passing assertion.
type testHost struct {
	agenthost.Host

	mu     sync.Mutex
	events chan agenthost.Event
	snap   agenthost.Snapshot
	deny   []bool
	grants int
	closed bool

	// approver is the manager's reverse-request seam. askPermission makes Submit
	// ask it once so a test can exercise the permission.request round trip.
	askPermission bool
	approver      agenthost.Approver
	decision      agenthost.PermissionDecision
	decisionErr   error

	// Knobs the concurrency and lifecycle tests use to hold one host method open
	// (a long RPC), to fail it, or to make it panic (TC-SOCK-004, TC-LIFE-006).
	// The gates are closed by the test, so nothing here ever sleeps.
	submitGate     chan struct{}
	submitEntered  chan struct{}
	submitCalls    int
	submitFinished int
	submitErr      error
	compactGate    chan struct{}
	compactEntered chan struct{}
	closeGate      chan struct{}
	closeEntered   chan struct{}
	panicMethod    string
	// running is published as Snapshot.Running while a gated Submit is held, so
	// a resume sees a session that really is mid-turn.
	running bool
	// history is what HistorySnapshot reports, so a resume has a transcript to
	// rebuild from.
	history agentcore.MessageList
}

func newTestHost(cwd string) *testHost {
	return &testHost{
		events: make(chan agenthost.Event, 32),
		snap: agenthost.Snapshot{
			Rev:            1,
			Session:        agenthost.SessionInfo{ID: "s", Cwd: cwd, CreatedAt: time.Unix(1700000000, 0).UTC(), UpdatedAt: time.Unix(1700000001, 0).UTC()},
			Model:          agenthost.ModelInfo{ID: "fake-model", Provider: "fake"},
			Operation:      agenthost.OpIdle,
			InputQueueable: true,
			Tools:          []agenthost.ToolInfo{},
			Skills:         []agenthost.SkillRef{},
			MCP:            []agenthost.ServerStatus{},
		},
	}
}

func (h *testHost) Snapshot() agenthost.Snapshot {
	h.mu.Lock()
	defer h.mu.Unlock()
	snap := h.snap
	snap.Running = h.running
	// The manager reads Busy for "an operation is in flight" (§6.1), so a host
	// mid-turn publishes both.
	snap.Busy = h.running
	return snap
}

func (h *testHost) SubAgentsSnapshot() ([]agenthost.SubAgentSnapshot, uint64) {
	return nil, 0
}

func (h *testHost) ResumeHint() string             { return "pigo --resume s" }
func (h *testHost) ResumeHintBeforeClose() string  { return "pigo --resume s" }
func (h *testHost) Events() <-chan agenthost.Event { return h.events }

func (h *testHost) Commands() []agenthost.CommandInfo {
	return []agenthost.CommandInfo{{Name: "/status", Description: "show status"}}
}

func (h *testHost) SessionView() (agenthost.SessionView, error) {
	return agenthost.SessionView{Snapshot: h.Snapshot()}, nil
}

func (h *testHost) StatusReport() (string, error)  { return "status", nil }
func (h *testHost) SessionReport() (string, error) { return "session", nil }
func (h *testHost) MemoryReport() (string, error)  { return "memory", nil }

func (h *testHost) HistorySnapshot() agenthost.HistorySnapshot {
	h.mu.Lock()
	defer h.mu.Unlock()
	return agenthost.HistorySnapshot{History: append(agentcore.MessageList(nil), h.history...), Complete: true}
}

func (h *testHost) Submit(ctx context.Context, _ agenthost.SubmitRequest) (res agenthost.SubmitResult, err error) {
	h.mu.Lock()
	h.submitCalls++
	gate, entered, panicMethod, serr := h.submitGate, h.submitEntered, h.panicMethod, h.submitErr
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		h.submitFinished++
		h.mu.Unlock()
	}()
	if panicMethod == "submit" {
		panic("test host: submit panicked")
	}
	if entered != nil {
		select {
		case entered <- struct{}{}:
		default:
		}
	}
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return agenthost.SubmitResult{}, ctx.Err()
		}
	}
	if serr != nil {
		return agenthost.SubmitResult{}, serr
	}
	h.emit(agenthost.RunStarted{RunID: "r1", Prompt: "hi"})
	h.emit(agenthost.TextDelta{RunID: "r1", Delta: "hello"})
	h.emit(agenthost.Done{RunID: "r1"})
	if h.askPermission && h.approver != nil {
		// A side-effect tool asking its owner: the prompt handler blocks here
		// while the client answers the reverse request on the same connection.
		decision, err := h.approver.ApproveTool(ctx, agenthost.PermissionRequest{
			CallID: "call-1", ToolName: "write", InputPreview: "x", Cwd: h.Snapshot().Session.Cwd,
		})
		h.mu.Lock()
		h.decision = decision
		h.decisionErr = err
		h.mu.Unlock()
	}
	return agenthost.SubmitResult{State: agenthost.SubmitStarted, RunID: "r1"}, nil
}

// Compact holds on its gate when one is configured, which is how a test keeps a
// long RPC in flight while it checks that the connection keeps answering other
// requests (§4.1, §5.1).
func (h *testHost) Compact(ctx context.Context) (agenthost.CompactResult, error) {
	h.mu.Lock()
	gate, entered, panicMethod := h.compactGate, h.compactEntered, h.panicMethod
	h.mu.Unlock()
	if panicMethod == "compact" {
		panic("test host: compact panicked")
	}
	if entered != nil {
		select {
		case entered <- struct{}{}:
		default:
		}
	}
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return agenthost.CompactResult{}, ctx.Err()
		}
	}
	return agenthost.CompactResult{Applied: true, Summary: "compacted"}, nil
}

func (h *testHost) emit(ev agenthost.Event) { h.events <- ev }

func (h *testHost) Cancel() bool { return false }

func (h *testHost) CancelDetailed() agenthost.CancelResult { return agenthost.CancelResult{} }

func (h *testHost) Close(ctx context.Context) error {
	h.mu.Lock()
	gate, entered, panicMethod := h.closeGate, h.closeEntered, h.panicMethod
	h.mu.Unlock()
	if panicMethod == "close" {
		panic("test host: close panicked")
	}
	if entered != nil {
		select {
		case entered <- struct{}{}:
		default:
		}
	}
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.closed {
		h.closed = true
		close(h.events)
	}
	return nil
}

func (h *testHost) CloseResult() agenthost.CloseResult {
	return agenthost.CloseResult{Closed: true, ResumeHint: "pigo --resume s"}
}

func (h *testHost) ClearSessionGrants() { h.mu.Lock(); h.grants++; h.mu.Unlock() }

func (h *testHost) SetDenySideEffects(deny bool) {
	h.mu.Lock()
	h.deny = append(h.deny, deny)
	h.mu.Unlock()
}

// testFactory builds one testHost per session and keeps them for the test.
// askPermission opts every host it assembles into asking its approver during
// Submit. The remaining fields copy the same knob into every host it builds, so
// a test can configure the fixture once instead of chasing each session.
type testFactory struct {
	mu             sync.Mutex
	hosts          []*testHost
	askPermission  bool
	submitGate     chan struct{}
	submitEntered  chan struct{}
	compactGate    chan struct{}
	compactEntered chan struct{}
	closeGate      chan struct{}
	closeEntered   chan struct{}
	panicMethod    string
	running        bool
	history        agentcore.MessageList
	// resumeIDs records the session id each host was built for, together with
	// whether the factory was asked to resume it.
	resumeIDs []string
	// cfgs records the SessionConfig of every session the manager assembled, so
	// a test can assert the server-side construction inputs (Approve,
	// DenySideEffects) that the flags produced.
	cfgs []hostmanager.SessionConfig
}

// latest returns the most recently created host.
func (f *testFactory) latest() *testHost {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.hosts) == 0 {
		return nil
	}
	return f.hosts[len(f.hosts)-1]
}

// at returns the host built for the i-th session the test created.
func (f *testFactory) at(i int) *testHost {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i < 0 || i >= len(f.hosts) {
		return nil
	}
	return f.hosts[i]
}

// count reports how many hosts the factory built.
func (f *testFactory) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.hosts)
}

func (f *testFactory) NewSession(_ context.Context, cfg hostmanager.SessionConfig) (agenthost.Host, error) {
	h := newTestHost(cfg.Cwd)
	h.approver = cfg.Approver
	h.askPermission = f.askPermission
	h.submitGate, h.submitEntered = f.submitGate, f.submitEntered
	h.compactGate, h.compactEntered, h.closeGate = f.compactGate, f.compactEntered, f.closeGate
	h.closeEntered = f.closeEntered
	h.panicMethod = f.panicMethod
	h.running = f.running
	h.history = append(agentcore.MessageList(nil), f.history...)
	f.mu.Lock()
	f.hosts = append(f.hosts, h)
	f.cfgs = append(f.cfgs, cfg)
	if cfg.Resume {
		f.resumeIDs = append(f.resumeIDs, cfg.SessionID)
	}
	f.mu.Unlock()
	return h, nil
}

// configs returns the SessionConfig values the manager handed the factory.
func (f *testFactory) configs() []hostmanager.SessionConfig {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]hostmanager.SessionConfig(nil), f.cfgs...)
}

// resumed reports the session ids the factory was asked to resume.
func (f *testFactory) resumed() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.resumeIDs...)
}

// ---------- raw NDJSON client ----------

// wireConn is a raw NDJSON connection: it checks the framing the client sees.
type wireConn struct {
	t  *testing.T
	nc net.Conn
	br *bufio.Reader
}

func dialHost(t *testing.T, socket string) *wireConn {
	t.Helper()
	nc, err := hostpath.Dial(socket, 5*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", socket, err)
	}
	t.Cleanup(func() { _ = nc.Close() })
	return &wireConn{t: t, nc: nc, br: bufio.NewReaderSize(nc, 1<<20)}
}

// send writes one JSON message as a single line.
func (c *wireConn) send(v any) {
	c.t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		c.t.Fatalf("marshal: %v", err)
	}
	c.sendRaw(string(raw))
}

func (c *wireConn) sendRaw(line string) {
	c.t.Helper()
	if err := c.nc.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
		c.t.Fatalf("set write deadline: %v", err)
	}
	if _, err := c.nc.Write([]byte(line + "\n")); err != nil {
		c.t.Fatalf("write: %v", err)
	}
}

// readLine returns the next line the host wrote, or an error when the
// connection closed or the deadline passed.
func (c *wireConn) readLine(timeout time.Duration) (string, error) {
	if err := c.nc.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		return "", err
	}
	line, err := c.br.ReadString('\n')
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

// read returns the next message decoded as one JSON object.
func (c *wireConn) read(timeout time.Duration) (map[string]any, error) {
	line, err := c.readLine(timeout)
	if err != nil {
		return nil, err
	}
	var msg map[string]any
	if err := json.Unmarshal([]byte(line), &msg); err != nil {
		return nil, fmt.Errorf("decode %q: %w", line, err)
	}
	return msg, nil
}

// readValue returns the next message decoded into its natural JSON shape: an
// object for a response or notification, an array for a batch response.
func (c *wireConn) readValue(timeout time.Duration) (any, error) {
	line, err := c.readLine(timeout)
	if err != nil {
		return nil, err
	}
	var v any
	if err := json.Unmarshal([]byte(line), &v); err != nil {
		return nil, fmt.Errorf("decode %q: %w", line, err)
	}
	return v, nil
}

// await reads until a message with the given id arrives, returning it. Any
// notification read on the way is returned in notifications.
func (c *wireConn) await(id string, timeout time.Duration) (map[string]any, []map[string]any) {
	c.t.Helper()
	deadline := time.Now().Add(timeout)
	var notes []map[string]any
	for {
		msg, err := c.read(time.Until(deadline))
		if err != nil {
			c.t.Fatalf("waiting for response %q: %v (notifications so far: %v)", id, err, notes)
		}
		if got, ok := msg["id"].(string); ok && got == id {
			return msg, notes
		}
		if _, ok := msg["method"]; ok {
			notes = append(notes, msg)
			continue
		}
		c.t.Fatalf("unexpected message while waiting for %q: %v", id, msg)
	}
}

// expectClosed asserts that the host closes the connection: the next read hits
// EOF or a reset.
func (c *wireConn) expectClosed() {
	c.t.Helper()
	for {
		_, err := c.read(5 * time.Second)
		if err == nil {
			continue // drain whatever was in flight before the close
		}
		if isClosedErr(err) {
			return
		}
		c.t.Fatalf("expected the connection to close, got read error: %v", err)
	}
}

func isClosedErr(err error) bool {
	if errors.Is(err, net.ErrClosed) || errors.Is(err, os.ErrDeadlineExceeded) {
		return false
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return false
	}
	// io.EOF, a reset, or "use of closed network connection" all mean the host
	// closed the connection.
	return true
}

// hello sends the standalone handshake and returns its result.
func (c *wireConn) hello(token string) map[string]any {
	c.t.Helper()
	c.send(hostapi.NewRequest("h-1", hostapi.MethodHello,
		json.RawMessage(fmt.Sprintf(`{"version":%d,"token":%q,"client":"test/1"}`, hostapi.Version, token))))
	resp, _ := c.await("h-1", 5*time.Second)
	if resp["error"] != nil {
		c.t.Fatalf("hello failed: %v", resp["error"])
	}
	res, _ := resp["result"].(map[string]any)
	return res
}

// call sends one request and returns its response.
func (c *wireConn) call(id, method string, params any) map[string]any {
	c.t.Helper()
	var raw json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			c.t.Fatalf("marshal params: %v", err)
		}
		raw = b
	}
	c.send(hostapi.NewRequest(id, method, raw))
	resp, _ := c.await(id, 10*time.Second)
	return resp
}

// errorCode extracts the JSON-RPC error code of a response.
func errorCode(t *testing.T, resp map[string]any) int {
	t.Helper()
	e, ok := resp["error"].(map[string]any)
	if !ok {
		t.Fatalf("response has no error object: %v", resp)
	}
	f, ok := e["code"].(float64)
	if !ok {
		t.Fatalf("error object has no numeric code: %v", e)
	}
	return int(f)
}

// resultOf extracts the result object of a successful response.
func resultOf(t *testing.T, resp map[string]any) map[string]any {
	t.Helper()
	if e, ok := resp["error"]; ok && e != nil {
		t.Fatalf("unexpected error response: %v", e)
	}
	res, ok := resp["result"].(map[string]any)
	if !ok {
		t.Fatalf("response has no result object: %v", resp)
	}
	return res
}

// ---------- server fixture ----------

type testHostOpts struct {
	approve      bool
	writeGrace   time.Duration
	maxFrameSize int
	// leaseTTL shortens the sliding lease window so a test can reach expiry
	// without waiting out the production default. Zero keeps the default.
	leaseTTL time.Duration
}

// startHost runs a host on a private state dir. The returned dir holds the
// token; the socket comes from Server.Socket().
func startHost(t *testing.T, o testHostOpts) (*Server, string, string) {
	t.Helper()
	// PIGO_HOME is hermetic for the whole fixture: the manager loads its shared
	// trust store from there and the session store would otherwise resolve to the
	// developer's real ~/.pigo (AGENTS.md testing rule).
	t.Setenv("PIGO_HOME", t.TempDir())
	cfg := Config{
		Dir:         t.TempDir(),
		Factory:     &testFactory{},
		SessionsDir: t.TempDir(),
		StartupCwd:  t.TempDir(),
		Build:       "test",
		Approve:     o.approve,
		WriteGrace:  o.writeGrace,
	}
	if o.maxFrameSize > 0 {
		cfg.Limits.MaxFrameBytes = o.maxFrameSize
	}
	if o.leaseTTL > 0 {
		cfg.Limits.LeaseTTLMs = int(o.leaseTTL / time.Millisecond)
	}
	srv := serveHost(t, cfg)
	return srv, cfg.Dir, srv.Socket()
}

// serveHost starts one server on an already-built Config and returns it once the
// endpoint accepts connections.
func serveHost(t *testing.T, cfg Config) *Server {
	t.Helper()
	srv, err := NewServer(cfg)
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
		case <-time.After(15 * time.Second):
			t.Errorf("Serve did not return after the host stopped")
		}
	})
	// Wait until the listener accepts: Listen publishes the token first, so a
	// dial that succeeds means the endpoint is bound.
	deadline := time.Now().Add(5 * time.Second)
	for !hostpath.Probe(srv.Socket(), 100*time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("host never started accepting on %s", srv.Socket())
		}
		time.Sleep(5 * time.Millisecond)
	}
	return srv
}

func tokenOf(t *testing.T, dir string) string {
	t.Helper()
	token, err := ReadToken(dir)
	if err != nil {
		t.Fatalf("read token: %v", err)
	}
	return token
}

// ---------- tests ----------

// TestHelloRejectsBadTokenAndCloses pins §4.2/§5.1: a wrong token answers
// ERR_UNAUTHORIZED and the connection is closed, so a client cannot sit there
// guessing.
func TestHelloRejectsBadTokenAndCloses(t *testing.T) {
	_, _, socket := startHost(t, testHostOpts{})
	c := dialHost(t, socket)
	c.send(hostapi.NewRequest("h-1", hostapi.MethodHello,
		json.RawMessage(fmt.Sprintf(`{"version":%d,"token":"wrong","client":"test/1"}`, hostapi.Version))))
	resp, _ := c.await("h-1", 5*time.Second)
	if code := errorCode(t, resp); code != hostapi.ErrCodeUnauthorized {
		t.Fatalf("error code = %d, want %d", code, hostapi.ErrCodeUnauthorized)
	}
	c.expectClosed()
}

// TestHelloRejectsUnsupportedVersionAndCloses covers both a foreign version and
// a missing one: neither may keep the connection open (§4.2).
func TestHelloRejectsUnsupportedVersionAndCloses(t *testing.T) {
	cases := []struct {
		name   string
		params string
	}{
		{name: "version-1", params: `{"version":1,"token":"%s"}`},
		{name: "missing-version", params: `{"token":"%s"}`},
		{name: "no-params", params: ``},
	}
	_, dir, socket := startHost(t, testHostOpts{})
	token := tokenOf(t, dir)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := dialHost(t, socket)
			params := tc.params
			if strings.Contains(params, "%s") {
				params = fmt.Sprintf(params, token)
			}
			req := fmt.Sprintf(`{"jsonrpc":"2.0","id":"h-1","method":"hello"%s}`, paramsField(params))
			c.sendRaw(req)
			resp, _ := c.await("h-1", 5*time.Second)
			if code := errorCode(t, resp); code != hostapi.ErrCodeVersionUnsupported {
				t.Fatalf("error code = %d, want %d", code, hostapi.ErrCodeVersionUnsupported)
			}
			c.expectClosed()
		})
	}
}

// paramsField renders a raw params object as a JSON member, or nothing when the
// case has no params at all.
func paramsField(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	return `,"params":` + raw
}

// TestRequestBeforeHelloIsRefusedWithoutClosing pins §4.1: every method except
// hello answers ERR_UNAUTHORIZED before the handshake, and the connection stays
// open so the client can still authenticate.
func TestRequestBeforeHelloIsRefusedWithoutClosing(t *testing.T) {
	_, dir, socket := startHost(t, testHostOpts{})
	c := dialHost(t, socket)
	resp := c.call("c-1", hostapi.MethodHostStatus, nil)
	if code := errorCode(t, resp); code != hostapi.ErrCodeUnauthorized {
		t.Fatalf("error code = %d, want %d", code, hostapi.ErrCodeUnauthorized)
	}
	// The same connection still authenticates.
	if res := c.hello(tokenOf(t, dir)); res["leaseId"] == "" || res["leaseId"] == nil {
		t.Fatalf("hello result has no leaseId: %v", res)
	}
}

// TestUnknownMethodAndMalformedJSONKeepTheConnectionOpen pins §4.1/§5.1: only
// authentication failures and oversized frames close a connection.
func TestUnknownMethodAndMalformedJSONKeepTheConnectionOpen(t *testing.T) {
	_, dir, socket := startHost(t, testHostOpts{})
	c := dialHost(t, socket)
	c.hello(tokenOf(t, dir))

	c.sendRaw(`{"jsonrpc":"2.0","id":"c-1","method":"session.nope","params":{}}`)
	resp, _ := c.await("c-1", 5*time.Second)
	if code := errorCode(t, resp); code != hostapi.CodeMethodNotFound {
		t.Fatalf("unknown method code = %d, want %d", code, hostapi.CodeMethodNotFound)
	}

	c.sendRaw(`{not json`)
	msg, err := c.read(5 * time.Second)
	if err != nil {
		t.Fatalf("read parse error: %v", err)
	}
	if code := errorCode(t, msg); code != hostapi.CodeParse {
		t.Fatalf("parse error code = %d, want %d", code, hostapi.CodeParse)
	}

	// Still usable afterwards.
	if res := resultOf(t, c.call("c-2", hostapi.MethodHostStatus, nil)); res["pid"] == nil {
		t.Fatalf("host.status after errors = %v, want a pid", res)
	}
}

// TestWrongTypedParamsReturnGenericInvalidParams pins F9/§4.5: a params decode
// failure answers -32602 with a fixed user-facing message that leaks neither Go
// type names nor encoding/json internals; the detail belongs in diagnostics.
func TestWrongTypedParamsReturnGenericInvalidParams(t *testing.T) {
	srv, dir, socket := startHost(t, testHostOpts{})
	c := dialHost(t, socket)
	c.hello(tokenOf(t, dir))

	cases := []struct {
		name   string
		method string
		params string
	}{
		{"session-state-number-id", hostapi.MethodSessionState, `{"sessionId":123}`},
		{"session-create-array-cwd", hostapi.MethodSessionCreate, `{"cwd":["a"]}`},
		{"session-prompt-object-text", hostapi.MethodSessionPrompt, `{"sessionId":"s1","text":{}}`},
		{"session-resume-bool-mode", hostapi.MethodSessionResume, `{"sessionId":"s1","mode":true}`},
	}
	_ = srv
	for i, tc := range cases {
		id := fmt.Sprintf("bad-%d", i)
		c.sendRaw(fmt.Sprintf(`{"jsonrpc":"2.0","id":%q,"method":%q,"params":%s}`, id, tc.method, tc.params))
		resp, _ := c.await(id, 5*time.Second)
		if code := errorCode(t, resp); code != hostapi.CodeInvalidParams {
			t.Fatalf("%s: code = %d, want %d", tc.name, code, hostapi.CodeInvalidParams)
		}
		msg, _ := resp["error"].(map[string]any)["message"].(string)
		for _, banned := range []string{"hostapi.", "json:", "Go value", "Go struct", "Unmarshal", "Wire"} {
			if strings.Contains(msg, banned) {
				t.Fatalf("%s: -32602 message %q leaks %q", tc.name, msg, banned)
			}
		}
		if msg != "invalid params" {
			t.Fatalf("%s: -32602 message = %q, want the generic %q", tc.name, msg, "invalid params")
		}
	}
	// The connection stays usable after param errors.
	if res := resultOf(t, c.call("c-ok", hostapi.MethodHostStatus, nil)); res["pid"] == nil {
		t.Fatalf("host.status after invalid params = %v", res)
	}
}

// TestSessionLifecycleOverTheSocket walks the whole local flow: hello,
// session.create with a subscription, a prompt whose events arrive as
// notifications on the same connection, and session.close.
func TestSessionLifecycleOverTheSocket(t *testing.T) {
	srv, dir, socket := startHost(t, testHostOpts{})
	c := dialHost(t, socket)
	hello := c.hello(tokenOf(t, dir))
	if hello["transport"] != "socket" {
		t.Fatalf("hello.transport = %v, want socket", hello["transport"])
	}

	create := resultOf(t, c.call("c-1", hostapi.MethodSessionCreate, map[string]any{"cwd": srv.cfg.StartupCwd}))
	sessionID, _ := create["session"].(map[string]any)["id"].(string)
	if sessionID == "" {
		t.Fatalf("create result has no session id: %v", create)
	}
	if sub, _ := create["subscriptionId"].(string); sub == "" {
		t.Fatalf("create result has no subscriptionId: %v", create)
	}

	// A prompt: the reply is the submit result, the events arrive as
	// notifications with method "event".
	c.send(hostapi.NewRequest("c-2", hostapi.MethodSessionPrompt, mustRaw(map[string]any{
		"sessionId": sessionID, "text": "hi", "clientPromptID": "p-1",
	})))
	types := map[string]bool{}
	replied := false
	deadline := time.Now().Add(10 * time.Second)
	for !types[hostapi.EventTypeDone] || !replied {
		msg, err := c.read(time.Until(deadline))
		if err != nil {
			t.Fatalf("waiting for the prompt reply and its events: %v (types %v, replied %v)", err, types, replied)
		}
		if id, ok := msg["id"].(string); ok && id == "c-2" {
			if e, has := msg["error"]; has && e != nil {
				t.Fatalf("session.prompt failed: %v", e)
			}
			replied = true
			continue
		}
		if msg["method"] != hostapi.MethodEvent {
			continue
		}
		params, _ := msg["params"].(map[string]any)
		if id, _ := params["sessionId"].(string); id != sessionID {
			t.Fatalf("event for session %q, want %q", id, sessionID)
		}
		types[fmt.Sprint(params["type"])] = true
	}
	for _, want := range []string{hostapi.EventTypeRunStarted, hostapi.EventTypeTextDelta, hostapi.EventTypeDone} {
		if !types[want] {
			t.Fatalf("event %q never arrived (saw %v)", want, types)
		}
	}

	closeRes := resultOf(t, c.call("c-3", hostapi.MethodSessionClose, map[string]any{"sessionId": sessionID}))
	if ok, _ := closeRes["ok"].(bool); !ok {
		t.Fatalf("session.close = %v, want ok", closeRes)
	}
}

// TestBatchRunsSeriallyAndAnswersAnArray pins §4.1: a batch is executed in order
// and answered with one JSON array in the same order; a hello inside a batch is
// refused with -32600 before anything runs.
func TestBatchRunsSeriallyAndAnswersAnArray(t *testing.T) {
	_, dir, socket := startHost(t, testHostOpts{})
	c := dialHost(t, socket)
	c.hello(tokenOf(t, dir))

	batch := []hostapi.Request{
		hostapi.NewRequest("b-1", hostapi.MethodHostStatus, json.RawMessage(`{}`)),
		hostapi.NewRequest("b-2", hostapi.MethodHostStatus, json.RawMessage(`{}`)),
		hostapi.NewRequest("b-3", "session.nope", json.RawMessage(`{}`)),
	}
	c.sendRaw(string(mustRaw(batch)))
	v, err := c.readValue(5 * time.Second)
	if err != nil {
		t.Fatalf("read batch response: %v", err)
	}
	arr, ok := v.([]any)
	if !ok {
		t.Fatalf("batch response is not an array: %v", v)
	}
	if len(arr) != len(batch) {
		t.Fatalf("batch response has %d items, want %d: %v", len(arr), len(batch), arr)
	}
	for i, want := range []string{"b-1", "b-2", "b-3"} {
		item, _ := arr[i].(map[string]any)
		if got, _ := item["id"].(string); got != want {
			t.Fatalf("batch item %d has id %q, want %q (responses must keep the request order)", i, got, want)
		}
	}
	if code := errorCode(t, arr[2].(map[string]any)); code != hostapi.CodeMethodNotFound {
		t.Fatalf("third batch item code = %d, want %d", code, hostapi.CodeMethodNotFound)
	}

	// hello may not travel inside a batch.
	c.sendRaw(string(mustRaw([]hostapi.Request{
		hostapi.NewRequest("h-9", hostapi.MethodHello, json.RawMessage(`{"version":2,"token":"x"}`)),
	})))
	err2, rerr := c.read(5 * time.Second)
	if rerr != nil {
		t.Fatalf("read batch-with-hello response: %v", rerr)
	}
	if code := errorCode(t, err2); code != hostapi.CodeInvalidRequest {
		t.Fatalf("batch-with-hello code = %d, want %d", code, hostapi.CodeInvalidRequest)
	}
}

// TestOversizedLineIsRejectedAndCloses pins §4.1/§5.1: a frame over
// maxFrameBytes answers ERR_PAYLOAD_TOO_LARGE and closes the connection, so a
// client cannot make the host buffer an unbounded line.
func TestOversizedLineIsRejectedAndCloses(t *testing.T) {
	const max = 4096
	_, dir, socket := startHost(t, testHostOpts{maxFrameSize: max})
	c := dialHost(t, socket)
	c.hello(tokenOf(t, dir))

	huge := `{"jsonrpc":"2.0","id":"c-1","method":"session.state","params":{"sessionId":"` +
		strings.Repeat("a", max*2) + `"}}`
	if _, err := c.nc.Write([]byte(huge + "\n")); err != nil {
		t.Fatalf("write oversized line: %v", err)
	}
	msg, err := c.read(5 * time.Second)
	if err != nil {
		t.Fatalf("read payload-too-large error: %v", err)
	}
	if code := errorCode(t, msg); code != hostapi.ErrCodePayloadTooLarge {
		t.Fatalf("oversized frame code = %d, want %d", code, hostapi.ErrCodePayloadTooLarge)
	}
	c.expectClosed()
}

// TestDisconnectReleasesLeaseButKeepsTheSession pins §6.1: a connection EOF
// makes its sessions ownerless and the next connection can take over, which is
// what makes `attach` survive a dropped terminal.
func TestDisconnectReleasesLeaseButKeepsTheSession(t *testing.T) {
	srv, dir, socket := startHost(t, testHostOpts{})
	token := tokenOf(t, dir)

	c1 := dialHost(t, socket)
	first := c1.hello(token)
	create := resultOf(t, c1.call("c-1", hostapi.MethodSessionCreate, map[string]any{"cwd": srv.cfg.StartupCwd}))
	sessionID, _ := create["session"].(map[string]any)["id"].(string)
	if sessionID == "" {
		t.Fatalf("create result has no session id: %v", create)
	}

	// The client goes away without client.detach: the transport releases the
	// lease on EOF.
	_ = c1.nc.Close()

	c2 := dialHost(t, socket)
	second := c2.hello(token)
	if second["leaseId"] == first["leaseId"] {
		t.Fatalf("second connection reused the first lease id %v", second["leaseId"])
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		resp := c2.call("c-2", hostapi.MethodSessionResume, map[string]any{"sessionId": sessionID, "mode": "auto"})
		if resp["error"] == nil {
			res := resultOf(t, resp)
			if res["role"] != hostapi.RoleOwner {
				t.Fatalf("resume role = %v, want owner after the first lease was released", res["role"])
			}
			break
		}
		// The release happens on the host's read loop; give it a moment.
		if time.Now().After(deadline) {
			t.Fatalf("resume after disconnect kept failing: %v", resp["error"])
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestAnotherConnectionCannotTakeAnOwnedSession pins §6.2: ownership is
// exclusive, so a second connection's takeover attempt is refused rather than
// stealing the session.
func TestAnotherConnectionCannotTakeAnOwnedSession(t *testing.T) {
	srv, dir, socket := startHost(t, testHostOpts{})
	token := tokenOf(t, dir)

	c1 := dialHost(t, socket)
	c1.hello(token)
	create := resultOf(t, c1.call("c-1", hostapi.MethodSessionCreate, map[string]any{"cwd": srv.cfg.StartupCwd}))
	sessionID, _ := create["session"].(map[string]any)["id"].(string)

	c2 := dialHost(t, socket)
	c2.hello(token)
	resp := c2.call("c-2", hostapi.MethodSessionResume, map[string]any{"sessionId": sessionID, "mode": "owner"})
	if code := errorCode(t, resp); code != hostapi.ErrCodeForbidden {
		t.Fatalf("takeover of an owned session code = %d, want %d", code, hostapi.ErrCodeForbidden)
	}
	// An observer subscription is still allowed on the same session.
	if obs := c2.call("c-3", hostapi.MethodSessionResume, map[string]any{"sessionId": sessionID, "mode": "observer"}); obs["error"] != nil {
		t.Fatalf("observer resume failed: %v", obs["error"])
	}
}

// TestClientDetachKeepsTheConnectionUsable pins the v2 detach semantics (§5.1):
// after client.detach the connection and its lease stay valid, so the client can
// create or resume again without reconnecting.
func TestClientDetachKeepsTheConnectionUsable(t *testing.T) {
	srv, dir, socket := startHost(t, testHostOpts{})
	c := dialHost(t, socket)
	c.hello(tokenOf(t, dir))

	create := resultOf(t, c.call("c-1", hostapi.MethodSessionCreate, map[string]any{"cwd": srv.cfg.StartupCwd}))
	sessionID, _ := create["session"].(map[string]any)["id"].(string)
	detach := resultOf(t, c.call("c-2", hostapi.MethodClientDetach, map[string]any{}))
	if ok, _ := detach["ok"].(bool); !ok {
		t.Fatalf("client.detach = %v, want ok", detach)
	}
	// The session is ownerless now: the same connection takes it back.
	res := resultOf(t, c.call("c-3", hostapi.MethodSessionResume, map[string]any{"sessionId": sessionID, "mode": "owner"}))
	if res["role"] != hostapi.RoleOwner {
		t.Fatalf("resume after detach role = %v, want owner", res["role"])
	}
}

// TestHelloRenewalKeepsTheSameLeaseAndOwnershipAcrossIdleWindow pins §4.2 and
// §5.1: a socket connection's lease lives exactly as long as its connection, so
// an idle window longer than leaseTtlMs neither expires it (no
// ERR_LEASE_EXPIRED) nor drops the session it owns, and a hello on the same
// connection renews that very lease rather than minting a fresh one.
//
// Minting a fresh lease for an unknown, released or HTTP-expired id is pinned at
// the manager level (TestHelloWithDeadLeaseIDMintsFresh), because a socket
// lease no longer dies from idleness.
func TestHelloRenewalKeepsTheSameLeaseAndOwnershipAcrossIdleWindow(t *testing.T) {
	srv, dir, socket := startHost(t, testHostOpts{leaseTTL: 300 * time.Millisecond})
	token := tokenOf(t, dir)

	c := dialHost(t, socket)
	first := c.hello(token)
	lease, _ := first["leaseId"].(string)
	if lease == "" {
		t.Fatalf("hello returned no lease id: %v", first)
	}
	create := resultOf(t, c.call("c-1", hostapi.MethodSessionCreate, map[string]any{"cwd": srv.cfg.StartupCwd}))
	sessionID, _ := create["session"].(map[string]any)["id"].(string)
	if sessionID == "" {
		t.Fatalf("create result has no session id: %v", create)
	}

	// A hello inside the window renews rather than replaces: the lease id is the
	// client's identity for everything it owns.
	renew := resultOf(t, c.call("h-2", hostapi.MethodHello, map[string]any{
		"version": hostapi.Version, "token": token, "client": "test/1", "leaseId": lease,
	}))
	if renew["leaseId"] != lease {
		t.Fatalf("renewal minted a different lease %v, want %v", renew["leaseId"], lease)
	}

	// Sit idle past the window. host.status is lease-free and asks for nothing
	// but liveness; neither it nor the idle time may expire a socket lease.
	time.Sleep(700 * time.Millisecond)
	if res := resultOf(t, c.call("s-1", hostapi.MethodHostStatus, map[string]any{})); res["pid"] == nil {
		t.Fatalf("host.status after the idle window = %v", res)
	}
	resultOf(t, c.call("l-1", hostapi.MethodSessionList, map[string]any{}))

	// The session is still owned: another connection cannot take it over.
	c2 := dialHost(t, socket)
	c2.hello(token)
	takeover := c2.call("r-0", hostapi.MethodSessionResume, map[string]any{"sessionId": sessionID, "mode": "owner"})
	if code := errorCode(t, takeover); code != hostapi.ErrCodeForbidden {
		t.Fatalf("takeover of an idle socket lease's session code = %d, want %d", code, hostapi.ErrCodeForbidden)
	}

	// Presenting the lease renews it in place after the idle window too.
	again := resultOf(t, c.call("h-3", hostapi.MethodHello, map[string]any{
		"version": hostapi.Version, "token": token, "client": "test/1", "leaseId": lease,
	}))
	if again["leaseId"] != lease {
		t.Fatalf("hello after the idle window minted lease %v, want the same %v", again["leaseId"], lease)
	}
	res := resultOf(t, c.call("r-1", hostapi.MethodSessionResume, map[string]any{"sessionId": sessionID, "mode": "auto"}))
	if res["role"] != hostapi.RoleOwner {
		t.Fatalf("resume after the idle window role = %v, want owner", res["role"])
	}
}

// TestHostShutdownRepliesNotifiesAndRemovesFiles pins §6.4: host.shutdown
// answers the caller, tells the other connections, and the host is really gone
// (endpoint, token and state file removed) by the time Serve returns.
func TestHostShutdownRepliesNotifiesAndRemovesFiles(t *testing.T) {
	srv, dir, socket := startHost(t, testHostOpts{})
	token := tokenOf(t, dir)

	// c1 holds a session, so its subscription is what carries server.shutdown;
	// c2 has no subscription and must be told by the transport.
	c1 := dialHost(t, socket)
	c1.hello(token)
	resultOf(t, c1.call("c-1", hostapi.MethodSessionCreate, map[string]any{"cwd": srv.cfg.StartupCwd}))

	c2 := dialHost(t, socket)
	c2.hello(token)

	c1.send(hostapi.NewRequest("s-1", hostapi.MethodHostShutdown, json.RawMessage(`{}`)))
	resp, notes := c1.await("s-1", 20*time.Second)
	res := resultOf(t, resp)
	if ok, _ := res["ok"].(bool); !ok {
		t.Fatalf("host.shutdown = %v, want ok", res)
	}
	// c1 holds a subscription, so its server.shutdown frame travels through the
	// hub and may land before or after the reply. Anything it does receive after
	// the reply must be that frame; it is never sent twice.
	if !hasShutdownNote(notes, hostapi.ShutdownReasonShutdown) {
		for {
			msg, err := c1.read(2 * time.Second)
			if err != nil {
				break // the connection closed: the frame was dropped with it
			}
			if !isShutdownFrame(msg, hostapi.ShutdownReasonShutdown) {
				t.Fatalf("c1 got an unexpected frame after the reply: %v", msg)
			}
			break
		}
	}

	msg, err := c2.read(5 * time.Second)
	if err != nil {
		t.Fatalf("c2 read shutdown frame: %v", err)
	}
	if !isShutdownFrame(msg, hostapi.ShutdownReasonShutdown) {
		t.Fatalf("c2 got %v, want a server.shutdown notification", msg)
	}

	srv.Wait()
	for _, path := range []string{socket, StatePath(dir), TokenPath(dir)} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s still exists after shutdown (stat err = %v)", path, err)
		}
	}
}

// TestContextCancellationShutsDownWithSignalReason covers the `pigo serve`
// signal path: a cancelled Serve context takes the same shutdown as
// host.shutdown but reports the "signal" reason, and the files are gone when
// Serve returns.
func TestContextCancellationShutsDownWithSignalReason(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	dir := t.TempDir()
	srv, err := NewServer(Config{
		Dir:         dir,
		Factory:     &testFactory{},
		SessionsDir: t.TempDir(),
		StartupCwd:  t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Listen(); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ctx) }()

	c := dialHost(t, srv.Socket())
	c.hello(tokenOf(t, dir))

	cancel()
	msg, err := c.read(10 * time.Second)
	if err != nil {
		t.Fatalf("read server.shutdown: %v", err)
	}
	if !isShutdownFrame(msg, hostapi.ShutdownReasonSignal) {
		t.Fatalf("got %v, want a server.shutdown notification with reason %q", msg, hostapi.ShutdownReasonSignal)
	}
	select {
	case err := <-served:
		if err != nil {
			t.Fatalf("Serve: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("Serve did not return after ctx was cancelled")
	}
	for _, path := range []string{srv.Socket(), StatePath(dir), TokenPath(dir)} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s still exists after shutdown (stat err = %v)", path, err)
		}
	}
}

// hasShutdownNote reports whether the collected notifications include a
// server.shutdown control frame with the given reason.
func hasShutdownNote(notes []map[string]any, reason string) bool {
	for _, n := range notes {
		if isShutdownFrame(n, reason) {
			return true
		}
	}
	return false
}

// isShutdownFrame checks one decoded message against the server.shutdown shape:
// an `event` notification carrying type server.shutdown and the reason.
func isShutdownFrame(msg map[string]any, reason string) bool {
	if msg["method"] != hostapi.MethodEvent {
		return false
	}
	params, _ := msg["params"].(map[string]any)
	if params["type"] != hostapi.EventTypeServerShutdown {
		return false
	}
	data, _ := params["data"].(map[string]any)
	return data["reason"] == reason
}

func mustRaw(v any) json.RawMessage {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return raw
}

// TestTransportImportsStayWithinTheLayerMap is the §3.5 guard for this package:
// the transport may import hostapi (the frozen wire contract), hostmanager (the
// host's business entry point), hosthttp (the HTTP + SSE binding the host wires
// in when --http is set, §5.2), hostpath (the on-disk footprint) and diag — and
// nothing from the run assembly. A transport that reached into agenthost, the
// providers or the tool registry directly would be a second place that knows how
// a session is built.
func TestTransportImportsStayWithinTheLayerMap(t *testing.T) {
	allowed := map[string]bool{
		"github.com/roberChen/pigo/internal/hostapi":     true,
		"github.com/roberChen/pigo/internal/hostmanager": true,
		"github.com/roberChen/pigo/internal/hosthttp":    true,
		"github.com/roberChen/pigo/internal/hostpath":    true,
		"github.com/roberChen/pigo/internal/diag":        true,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, "go", "list", "-f", `{{join .Imports "\n"}}`, ".").CombinedOutput()
	if err != nil {
		t.Fatalf("go list: %v\n%s", err, out)
	}
	for _, imp := range strings.Split(string(out), "\n") {
		imp = strings.TrimSpace(imp)
		if !strings.HasPrefix(imp, "github.com/roberChen/pigo/") {
			continue // stdlib or a third-party module
		}
		if !allowed[imp] {
			t.Fatalf("hostserver imports %s, which the layer map (§3.5) forbids", imp)
		}
	}
}

// TestReversePermissionRequestRoundTrip pins the server→client reverse request
// path (§4.7): a side-effect tool asks its owner while the prompt handler is
// blocked, the request travels as a JSON-RPC request with an "srv-" id on the
// same connection, and the client's response line unblocks the tool. It also
// proves the read loop is not held by a long request: the answer is read and
// routed while the prompt is still in flight.
func TestReversePermissionRequestRoundTrip(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	dir := t.TempDir()
	factory := &testFactory{askPermission: true}
	srv, err := NewServer(Config{
		Dir:         dir,
		Factory:     factory,
		SessionsDir: t.TempDir(),
		StartupCwd:  t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Listen(); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = srv.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		srv.Wait()
	})

	c := dialHost(t, srv.Socket())
	c.hello(tokenOf(t, dir))
	create := resultOf(t, c.call("c-1", hostapi.MethodSessionCreate, map[string]any{"cwd": srv.cfg.StartupCwd}))
	sessionID, _ := create["session"].(map[string]any)["id"].(string)

	c.send(hostapi.NewRequest("c-2", hostapi.MethodSessionPrompt, mustRaw(map[string]any{
		"sessionId": sessionID, "text": "please write", "clientPromptID": "p-1",
	})))

	// The prompt handler is blocked in the approver: the reverse request is what
	// arrives next, with a server-generated id.
	var reqID string
	deadline := time.Now().Add(10 * time.Second)
	for reqID == "" {
		msg, err := c.read(time.Until(deadline))
		if err != nil {
			t.Fatalf("waiting for permission.request: %v", err)
		}
		if msg["method"] != hostapi.MethodPermissionRequest {
			continue
		}
		reqID, _ = msg["id"].(string)
		if !strings.HasPrefix(reqID, hostapi.ServerRequestIDPrefix) {
			t.Fatalf("reverse request id = %q, want the %q prefix", reqID, hostapi.ServerRequestIDPrefix)
		}
		params, _ := msg["params"].(map[string]any)
		if params["sessionId"] != sessionID || params["toolName"] != "write" {
			t.Fatalf("permission.request params = %v", params)
		}
	}
	// Answer it exactly as a client would: a response line echoing the srv- id.
	c.send(map[string]any{
		"jsonrpc": hostapi.JSONRPCVersion,
		"id":      reqID,
		"result":  hostapi.WirePermissionResponse{Allow: true, Always: false},
	})

	resp, _ := c.await("c-2", 10*time.Second)
	resultOf(t, resp)
	host := factory.latest()
	if host == nil {
		t.Fatal("no host was assembled")
	}
	host.mu.Lock()
	decision, derr := host.decision, host.decisionErr
	host.mu.Unlock()
	if derr != nil {
		t.Fatalf("approver returned %v, want the client's allow", derr)
	}
	if !decision.Allow || decision.Always {
		t.Fatalf("approver decision = %+v, want {Allow:true, Always:false}", decision)
	}
}
