// This file implements TestSoak_HostStack: the env-gated in-process soak for
// the hostserver transports (the local NDJSON socket and HTTP/SSE) over the
// host manager.
//
// Every round permutes the scenario list with a per-seed RNG and runs each
// scenario once against its own fresh host, so the transport contract, the
// manager state machine and the HTTP/SSE binding stay in a long-running loop
// under -race instead of only in single-shot unit tests. Each cycle builds and
// stops its own host and removes its own state, session and cwd directories:
// the existing fixtures (serveHost, startRealHostServer) attach t.Cleanup and
// would accumulate every host until the test returns, which is exactly what a
// long soak must not do.
//
// It is skipped unless PIGO_SOAK=1. PIGO_SOAK_DURATION bounds the run (Go
// duration, default 30s) and PIGO_SOAK_SEED picks the deterministic scenario
// order (default 1), so a failure can be reproduced by re-running with the same
// seed and a longer duration.
package hostserver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostclient"
	"github.com/roberChen/pigo/internal/hostpath"
)

const (
	// soakCycleWait bounds how long one cycle waits for its host endpoint to
	// accept connections.
	soakCycleWait = 5 * time.Second
	// soakStopBudget bounds how long one cycle waits for Serve to return after
	// the host was asked to stop. It sits above the manager's close grace plus
	// the reply margin so only a real wedge trips it.
	soakStopBudget = 25 * time.Second
	// soakRPCTimeout bounds one scenario's protocol waits.
	soakRPCTimeout = 15 * time.Second
)

// soakGate reads the soak knobs and skips the test unless PIGO_SOAK is set.
func soakGate(t *testing.T) (time.Duration, int64) {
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

// soakRun carries one soak's shared handles into the scenarios.
type soakRun struct {
	t   *testing.T
	rng *rand.Rand
	// base is the scratch root every cycle's state, session and cwd directory is
	// created under; each cycle removes its own directory when its host stopped.
	base string
	// httpClient is the one raw HTTP client the HTTP scenarios share: no
	// keep-alives, so no pooled connection ever outlives a cycle.
	httpClient *http.Client
}

// soakCycle is one per-cycle host server. Unlike serveHost it attaches no
// t.Cleanup: the scenario calls stop at the end of the cycle, so a long soak
// does not retain every host (with its goroutines, state directory and cleanup
// closures) until the test returns.
type soakCycle struct {
	srv      *Server
	dir      string
	cwd      string
	token    string
	cycleDir string
	cancel   context.CancelFunc
	served   chan error
}

// startSoakHost builds a hostserver.Config with per-cycle state, session and
// cwd directories under the soak scratch root, starts the host on it and waits
// for the endpoint to accept connections. mutate adjusts the config before the
// host is built; the default SpecFactory is a scripted testFactory.
func (r *soakRun) startSoakHost(mutate func(*Config)) *soakCycle {
	r.t.Helper()
	cycleDir, err := os.MkdirTemp(r.base, "cycle-")
	if err != nil {
		r.t.Fatalf("create cycle dir: %v", err)
	}
	dir := filepath.Join(cycleDir, "state")
	sessions := filepath.Join(cycleDir, "sessions")
	cwd := filepath.Join(cycleDir, "cwd")
	for _, path := range []string{dir, sessions, cwd} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			_ = os.RemoveAll(cycleDir)
			r.t.Fatalf("create cycle dir %s: %v", path, err)
		}
	}
	cfg := Config{
		Dir:         dir,
		SpecFactory: &testFactory{},
		SessionsDir: sessions,
		StartupCwd:  cwd,
		Build:       "test",
	}
	if mutate != nil {
		mutate(&cfg)
	}
	srv, err := NewServer(cfg)
	if err != nil {
		_ = os.RemoveAll(cycleDir)
		r.t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Listen(); err != nil {
		_ = os.RemoveAll(cycleDir)
		r.t.Fatalf("Listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ctx) }()
	// Listen publishes the token before the listener accepts, so a successful
	// probe means the endpoint is bound and the token file is readable.
	deadline := time.Now().Add(soakCycleWait)
	for !hostpath.Probe(srv.Socket(), 100*time.Millisecond) {
		if time.Now().After(deadline) {
			cancel()
			r.t.Fatalf("host never started accepting on %s", srv.Socket())
		}
		time.Sleep(5 * time.Millisecond)
	}
	token, err := ReadToken(dir)
	if err != nil {
		cancel()
		r.t.Fatalf("read host token: %v", err)
	}
	return &soakCycle{srv: srv, dir: dir, cwd: cwd, token: token, cycleDir: cycleDir, cancel: cancel, served: served}
}

// stop asks the host to shut down, waits bounded for Serve to return (cleanup
// finished, footprint removed) and deletes the cycle's directories. Every
// client and connection of the cycle must already be closed.
func (h *soakCycle) stop(t *testing.T) {
	t.Helper()
	h.cancel()
	select {
	case err := <-h.served:
		if err != nil {
			t.Fatalf("Serve: %v", err)
		}
	case <-time.After(soakStopBudget):
		t.Fatalf("Serve did not return within %s of the stop request", soakStopBudget)
	}
	if err := os.RemoveAll(h.cycleDir); err != nil {
		t.Fatalf("remove cycle dir: %v", err)
	}
}

// soakDial opens a raw NDJSON connection to socket and returns its close
// function. Unlike dialHost it registers no t.Cleanup, so a long soak does not
// accumulate closures.
func soakDial(t *testing.T, socket string) (*wireConn, func()) {
	t.Helper()
	nc, err := hostpath.Dial(socket, 5*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", socket, err)
	}
	return &wireConn{t: t, nc: nc, br: bufio.NewReaderSize(nc, 1<<20)}, func() { _ = nc.Close() }
}

// soakAttachPipe is attachPipe without t.Cleanup: one end of a net.Pipe is
// handed to the host as if accepted and the caller closes the client end when
// the cycle ends.
func soakAttachPipe(t *testing.T, srv *Server) (*wireConn, func()) {
	t.Helper()
	serverSide, clientSide := net.Pipe()
	srv.startConn(serverSide)
	return &wireConn{t: t, nc: clientSide, br: bufio.NewReaderSize(clientSide, 1<<20)}, func() { _ = clientSide.Close() }
}

// newSoakLLM builds a scripted loopback endpoint for one cycle without
// registering t.Cleanup: the scenario stops it at cycle end, so a long run does
// not accumulate live HTTP servers.
func newSoakLLM(t *testing.T) (*scriptedLLM, func()) {
	t.Helper()
	l := &scriptedLLM{
		model:  realLoopModel,
		script: make(chan llmReply, 64),
		closed: make(chan struct{}),
	}
	l.srv = httptest.NewServer(http.HandlerFunc(l.serve))
	stop := func() {
		l.once.Do(func() { close(l.closed) })
		l.srv.Close()
	}
	return l, stop
}

// soakDecodeResult re-encodes the raw result object of a socket response and
// decodes it into out, so a scenario asserts the frozen wire DTO fields instead
// of untyped map entries.
func soakDecodeResult(t *testing.T, res map[string]any, out any) {
	t.Helper()
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("re-encode result: %v", err)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		t.Fatalf("decode result %s: %v", raw, err)
	}
}

// soakHistory is the two-message transcript the scripted host reports as its
// history snapshot, so a history read has content to assert.
func soakHistory() agentcore.MessageList {
	return agentcore.MessageList{
		agentcore.UserMessage{
			RoleField: agentcore.RoleUser,
			Content:   agentcore.ContentList{agentcore.NewTextContent("soak prompt")},
			Timestamp: 1700000000000,
		},
		agentcore.AssistantMessage{
			RoleField:  agentcore.RoleAssistant,
			Content:    agentcore.ContentList{agentcore.NewTextContent("soak answer")},
			StopReason: agentcore.StopReasonEndTurn,
			Timestamp:  1700000001000,
		},
	}
}

// soakHTTPSession creates one session over HTTP without subscribing and returns
// its id.
func soakHTTPSession(t *testing.T, client *http.Client, base, token, lease, cwd string) string {
	t.Helper()
	no := false
	res, werr := httpRPC(t, client, base, token, lease, hostapi.MethodSessionCreate, hostapi.WireSessionCreateParams{
		Cwd:       cwd,
		Subscribe: &no,
	})
	if werr != nil {
		t.Fatalf("session.create over HTTP: %v", werr)
	}
	var created hostapi.WireCreateResult
	if err := json.Unmarshal(res, &created); err != nil {
		t.Fatalf("decode session.create result %s: %v", res, err)
	}
	if created.Session.ID == "" {
		t.Fatalf("session.create over HTTP returned no session id: %s", res)
	}
	return created.Session.ID
}

// soakSeqsOf returns the seq of every event in events that belongs to sessionID,
// in arrival order.
func soakSeqsOf(events []hostapi.WireEvent, sessionID string) []uint64 {
	out := make([]uint64, 0, len(events))
	for _, ev := range events {
		if ev.SessionID == sessionID {
			out = append(out, ev.Seq)
		}
	}
	return out
}

// soakLastSeq returns the highest seq delivered for sessionID so far.
func soakLastSeq(events []hostapi.WireEvent, sessionID string) uint64 {
	var max uint64
	for _, ev := range events {
		if ev.SessionID == sessionID && ev.Seq > max {
			max = ev.Seq
		}
	}
	return max
}

// soakWantSeqs asserts the exact seqs a session's stream delivered, so a gap, a
// repeat or a skipped replay fails loudly.
func soakWantSeqs(t *testing.T, events []hostapi.WireEvent, sessionID string, want ...uint64) {
	t.Helper()
	got := soakSeqsOf(events, sessionID)
	if len(got) != len(want) {
		t.Fatalf("event seqs for %s = %v, want %v", sessionID, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("event seqs for %s = %v, want %v", sessionID, got, want)
		}
	}
}

// ---------- the soak ----------

// TestSoak_HostStack cycles fresh hosts through every transport scenario until
// PIGO_SOAK_DURATION elapses. Each scenario owns its host, its client
// connections and its per-cycle directories, and stops the host with a bounded
// budget, so a leaked goroutine or a wedged shutdown surfaces as a failed stop
// rather than an accumulating pile of state.
func TestSoak_HostStack(t *testing.T) {
	duration, seed := soakGate(t)
	// Hermetic for the whole run: the session store, the shared trust store and
	// the memory store all resolve under PIGO_HOME.
	t.Setenv("PIGO_HOME", t.TempDir())

	run := &soakRun{
		t:    t,
		rng:  rand.New(rand.NewSource(seed)),
		base: t.TempDir(),
		httpClient: &http.Client{
			Timeout:   10 * time.Second,
			Transport: &http.Transport{DisableKeepAlives: true},
		},
	}
	scenarios := []struct {
		name string
		run  func()
	}{
		{"socket_wire_lifecycle", run.socketWireLifecycle},
		{"socket_reverse_permission", run.socketReversePermission},
		{"socket_subscription_overflow", run.socketSubscriptionOverflow},
		{"socket_client_detach", run.socketClientDetach},
		{"real_host_production_turn", run.realHostProductionTurn},
		{"http_sse_prompt_round_trip", run.httpSSEPromptRoundTrip},
		{"http_issued_observer_token", run.httpIssuedObserverToken},
		{"http_security_gates", run.httpSecurityGates},
		{"socket_blocked_write_releases_lease", run.socketBlockedWriteReleasesLease},
		{"http_sse_resume_and_reconnect", run.httpSSEResumeAndReconnect},
	}

	deadline := time.Now().Add(duration)
	counts := make([]int, len(scenarios))
	rounds, iterations, baseline := 0, 0, 0
	for time.Now().Before(deadline) {
		for _, idx := range run.rng.Perm(len(scenarios)) {
			if time.Now().After(deadline) {
				break
			}
			scenarios[idx].run()
			counts[idx]++
			rounds++
		}
		iterations++
		if iterations == 1 {
			baseline = awaitSoakGoroutines()
			continue
		}
		if g := settleSoakGoroutines(baseline + soakGoroutineSlack); g > baseline+soakGoroutineSlack {
			t.Fatalf("goroutines grew from %d after pass 1 to %d after pass %d (%d scenarios): a cycle is leaking", baseline, g, iterations, rounds)
		}
	}
	t.Logf("hostserver soak: rounds=%d seed=%d counts=%v", rounds, seed, counts)
	if rounds == 0 {
		t.Fatal("soak ran no scenario within the requested duration")
	}
}

// soakGoroutineSlack is how many goroutines a round may leave above the count
// measured after the first round before the soak reports a leak. Go's runtime
// helpers and the race detector move the count by a handful; a cycle that keeps
// a listener, pump or server goroutine alive adds at least one per cycle and
// climbs past this within a few rounds.
const soakGoroutineSlack = 16

// awaitSoakGoroutines waits for the goroutine count to stop changing between
// two samples, so a teardown still finishing after round 1 is not mistaken for
// a leak.
func awaitSoakGoroutines() int {
	deadline := time.Now().Add(2 * time.Second)
	prev := -1
	for time.Now().Before(deadline) {
		n := runtime.NumGoroutine()
		if n == prev {
			return n
		}
		prev = n
		time.Sleep(10 * time.Millisecond)
	}
	return runtime.NumGoroutine()
}

// settleSoakGoroutines waits up to 2s for the count to fall to target or below
// and returns the last count observed.
func settleSoakGoroutines(target int) int {
	deadline := time.Now().Add(2 * time.Second)
	for {
		n := runtime.NumGoroutine()
		if n <= target || time.Now().After(deadline) {
			return n
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// ---------- scenarios ----------

// socketWireLifecycle walks the raw NDJSON flow end to end: hello, create, a
// prompt whose events arrive as notifications on the same connection, state,
// host status and close. The scripted host emits run.started, text.delta and
// done, and the test pins their order, their seqs and the shapes of every
// result.
func (r *soakRun) socketWireLifecycle() {
	factory := &testFactory{}
	h := r.startSoakHost(func(c *Config) { c.SpecFactory = factory })
	defer h.stop(r.t)
	c, closeConn := soakDial(r.t, h.srv.Socket())
	defer closeConn()

	hello := c.hello(h.token)
	if hello["transport"] != "socket" {
		r.t.Fatalf("hello.transport = %v, want socket", hello["transport"])
	}
	if lease, _ := hello["leaseId"].(string); lease == "" {
		r.t.Fatalf("hello returned no lease id: %v", hello)
	}

	create := resultOf(r.t, c.call("c-1", hostapi.MethodSessionCreate, map[string]any{"cwd": h.cwd}))
	session, _ := create["session"].(map[string]any)
	sessionID, _ := session["id"].(string)
	if sessionID == "" {
		r.t.Fatalf("create result has no session id: %v", create)
	}
	if got, _ := session["cwd"].(string); got != h.cwd {
		r.t.Fatalf("create session cwd = %q, want %q", got, h.cwd)
	}
	if sub, _ := create["subscriptionId"].(string); sub == "" {
		r.t.Fatalf("create result has no subscriptionId: %v", create)
	}

	c.send(hostapi.NewRequest("c-2", hostapi.MethodSessionPrompt, mustRaw(map[string]any{
		"sessionId": sessionID, "text": "hi", "clientPromptID": "p-1",
	})))
	var (
		order     []string
		seqs      []uint64
		replied   bool
		submitRes map[string]any
	)
	sawDone := false
	deadline := time.Now().Add(soakRPCTimeout)
	for !replied || !sawDone {
		msg, err := c.read(time.Until(deadline))
		if err != nil {
			r.t.Fatalf("waiting for the prompt reply and its events: %v (order %v, replied %v)", err, order, replied)
		}
		if id, ok := msg["id"].(string); ok && id == "c-2" {
			if e, has := msg["error"]; has && e != nil {
				r.t.Fatalf("session.prompt failed: %v", e)
			}
			submitRes = resultOf(r.t, msg)
			replied = true
			continue
		}
		if msg["method"] != hostapi.MethodEvent {
			continue
		}
		ev, ok := wireEvent(r.t, msg)
		if !ok {
			continue
		}
		if ev.SessionID != sessionID {
			r.t.Fatalf("event for session %q, want %q", ev.SessionID, sessionID)
		}
		if ev.IsControl() {
			// Unsequenced control traffic is not part of the ordered stream.
			continue
		}
		if ev.Seq == 0 {
			r.t.Fatalf("event %s carried no seq: %+v", ev.Type, ev)
		}
		seqs = append(seqs, ev.Seq)
		order = append(order, ev.Type)
		if ev.Type == hostapi.EventTypeDone {
			sawDone = true
		}
	}
	want := []string{hostapi.EventTypeRunStarted, hostapi.EventTypeTextDelta, hostapi.EventTypeDone}
	if len(order) != len(want) {
		r.t.Fatalf("event order = %v, want %v", order, want)
	}
	for i, typ := range want {
		if order[i] != typ {
			r.t.Fatalf("event order = %v, want %v", order, want)
		}
	}
	for i := 1; i < len(seqs); i++ {
		if seqs[i] <= seqs[i-1] {
			r.t.Fatalf("event seqs = %v, want strictly increasing", seqs)
		}
	}
	var submit hostapi.WireSubmitResult
	soakDecodeResult(r.t, submitRes, &submit)
	if submit.State != hostapi.SubmitStateStarted || submit.RunID != "r1" {
		r.t.Fatalf("session.prompt result = %+v, want started with the scripted run id", submit)
	}

	var state hostapi.WireState
	soakDecodeResult(r.t, resultOf(r.t, c.call("c-3", hostapi.MethodSessionState, map[string]any{"sessionId": sessionID})), &state)
	// The scripted host publishes its own snapshot header, so the manager keeps
	// its session id in the create result while the snapshot carries the host's.
	if state.Snapshot.Session.ID == "" || state.Snapshot.Session.Cwd != h.cwd {
		r.t.Fatalf("session.state session = %+v, want a non-empty id in cwd %q", state.Snapshot.Session, h.cwd)
	}
	if state.Rev == 0 || state.Rev != state.Snapshot.Rev {
		r.t.Fatalf("session.state rev = %d, snapshot rev = %d, want the same non-zero counter", state.Rev, state.Snapshot.Rev)
	}
	if state.Snapshot.Running || state.Snapshot.Busy {
		r.t.Fatalf("session.state after done reports running=%v busy=%v, want idle", state.Snapshot.Running, state.Snapshot.Busy)
	}
	if state.Snapshot.Model.ID != "fake-model" {
		r.t.Fatalf("session.state model = %q, want the scripted fake-model", state.Snapshot.Model.ID)
	}

	var status hostapi.WireHostStatus
	soakDecodeResult(r.t, resultOf(r.t, c.call("c-4", hostapi.MethodHostStatus, nil)), &status)
	if status.PID != os.Getpid() || status.Build != "test" {
		r.t.Fatalf("host.status pid=%d build=%q, want pid %d build test", status.PID, status.Build, os.Getpid())
	}
	if status.Socket != h.srv.Socket() {
		r.t.Fatalf("host.status socket = %q, want %q", status.Socket, h.srv.Socket())
	}
	if status.Sessions < 1 {
		r.t.Fatalf("host.status sessions = %d, want at least the live session", status.Sessions)
	}
	if status.HTTP != nil {
		r.t.Fatalf("host.status http = %+v, want nil on a socket-only host", status.HTTP)
	}

	var closed hostapi.WireCloseResult
	soakDecodeResult(r.t, resultOf(r.t, c.call("c-5", hostapi.MethodSessionClose, map[string]any{"sessionId": sessionID})), &closed)
	if !closed.OK || closed.ResumeHint == "" {
		r.t.Fatalf("session.close = %+v, want ok with a resume hint", closed)
	}
	// A finalized session leaves the registry: it is no longer addressable.
	if resp := c.call("c-6", hostapi.MethodSessionState, map[string]any{"sessionId": sessionID}); resp["error"] == nil {
		r.t.Fatalf("session.state answered for the closed session %s", sessionID)
	} else if code := errorCode(r.t, resp); code != hostapi.ErrCodeNotFound {
		r.t.Fatalf("session.state after close code = %d, want %d", code, hostapi.ErrCodeNotFound)
	}
	if n := factory.count(); n != 1 {
		r.t.Fatalf("factory assembled %d host(s), want 1", n)
	}
}

// socketReversePermission mirrors TestReversePermissionRequestRoundTrip over a
// per-cycle raw connection: a side-effect tool asks its owner while the prompt
// handler is blocked, the request travels with an "srv-" id, and the client's
// response unblocks the tool and is captured as the approver's decision.
func (r *soakRun) socketReversePermission() {
	factory := &testFactory{askPermission: true}
	h := r.startSoakHost(func(c *Config) { c.SpecFactory = factory })
	defer h.stop(r.t)
	c, closeConn := soakDial(r.t, h.srv.Socket())
	defer closeConn()

	c.hello(h.token)
	create := resultOf(r.t, c.call("c-1", hostapi.MethodSessionCreate, map[string]any{"cwd": h.cwd}))
	sessionID, _ := create["session"].(map[string]any)["id"].(string)
	if sessionID == "" {
		r.t.Fatalf("create result has no session id: %v", create)
	}

	c.send(hostapi.NewRequest("c-2", hostapi.MethodSessionPrompt, mustRaw(map[string]any{
		"sessionId": sessionID, "text": "please write", "clientPromptID": "p-1",
	})))
	var reqID string
	deadline := time.Now().Add(soakRPCTimeout)
	for reqID == "" {
		msg, err := c.read(time.Until(deadline))
		if err != nil {
			r.t.Fatalf("waiting for permission.request: %v", err)
		}
		if msg["method"] != hostapi.MethodPermissionRequest {
			continue
		}
		reqID, _ = msg["id"].(string)
		if !strings.HasPrefix(reqID, hostapi.ServerRequestIDPrefix) {
			r.t.Fatalf("reverse request id = %q, want the %q prefix", reqID, hostapi.ServerRequestIDPrefix)
		}
		params, _ := msg["params"].(map[string]any)
		if params["sessionId"] != sessionID || params["toolName"] != "write" {
			r.t.Fatalf("permission.request params = %v", params)
		}
	}
	// Answer it the way a client does: a response line echoing the srv- id.
	c.send(map[string]any{
		"jsonrpc": hostapi.JSONRPCVersion,
		"id":      reqID,
		"result":  hostapi.WirePermissionResponse{Allow: true, Always: false},
	})
	resp, _ := c.await("c-2", soakRPCTimeout)
	var submit hostapi.WireSubmitResult
	soakDecodeResult(r.t, resultOf(r.t, resp), &submit)
	if submit.State != hostapi.SubmitStateStarted || submit.RunID == "" {
		r.t.Fatalf("session.prompt result = %+v, want started with a run id", submit)
	}

	host := factory.latest()
	if host == nil {
		r.t.Fatal("no host was assembled")
	}
	host.mu.Lock()
	decision, derr := host.decision, host.decisionErr
	host.mu.Unlock()
	if derr != nil {
		r.t.Fatalf("approver returned %v, want the client's allow", derr)
	}
	if !decision.Allow || decision.Always {
		r.t.Fatalf("approver decision = %+v, want {Allow:true, Always:false}", decision)
	}
}

// socketSubscriptionOverflow mirrors
// TestSubscriptionOverflowRemovesOnlyThatSubscription over a per-cycle net.Pipe
// connection: with the client not reading and a budget of two events, session
// A's subscription overflows into resync.required{reason:overflow}, session B
// keeps its stream, the connection stays up and a fresh resume of A recovers.
func (r *soakRun) socketSubscriptionOverflow() {
	limits := hostapi.DefaultLimits()
	limits.MaxSubscriberEvents = 2
	factory := &testFactory{}
	h := r.startSoakHost(func(c *Config) {
		c.SpecFactory = factory
		c.Limits = limits
		// The pipe blocks the writer on purpose; a long write grace keeps the
		// connection itself alive for the subscription assertion.
		c.WriteGrace = 30 * time.Second
		c.WriteQueueItems = 2
	})
	defer h.stop(r.t)
	c, closePipe := soakAttachPipe(r.t, h.srv)
	defer closePipe()

	c.hello(h.token)
	createA := resultOf(r.t, c.call("c-1", hostapi.MethodSessionCreate, map[string]any{"cwd": h.cwd}))
	idA, _ := createA["session"].(map[string]any)["id"].(string)
	createB := resultOf(r.t, c.call("c-2", hostapi.MethodSessionCreate, map[string]any{"cwd": h.cwd}))
	idB, _ := createB["session"].(map[string]any)["id"].(string)
	if idA == "" || idB == "" || idA == idB {
		r.t.Fatalf("created sessions = (%q, %q), want two distinct ids", idA, idB)
	}
	hostA, hostB := factory.at(0), factory.at(1)
	if hostA == nil || hostB == nil {
		r.t.Fatalf("both sessions must be assembled (got %d hosts)", factory.count())
	}

	// The client stops reading: the outbound queue fills, the writer parks on
	// the pipe, and A's subscription queue grows past its budget of two.
	for i := 0; i < 12; i++ {
		hostA.emit(agenthost.TextDelta{RunID: "r1", Delta: fmt.Sprintf("a%d", i)})
	}
	// B publishes once, inside its own budget: its stream must survive.
	hostB.emit(agenthost.TextDelta{RunID: "r2", Delta: "b0"})
	waitFor(r.t, "session A's subscription to overflow", func() bool {
		return h.srv.mgr.Stats().Overflow > 0
	})

	var (
		resync *hostapi.WireEvent
		seenB  bool
	)
	deadline := time.Now().Add(soakRPCTimeout)
	for resync == nil || !seenB {
		msg, err := c.read(time.Until(deadline))
		if err != nil {
			r.t.Fatalf("reading after the overflow: %v (resync=%v, B event seen=%v)", err, resync != nil, seenB)
		}
		if _, isResp := msg["id"]; isResp {
			continue
		}
		ev, ok := wireEvent(r.t, msg)
		if !ok {
			continue
		}
		switch ev.Type {
		case hostapi.EventTypeResyncRequired:
			var data hostapi.WireResyncRequiredData
			eventData(r.t, ev, &data)
			if data.SessionID == idA {
				frozen := ev
				resync = &frozen
				if data.Reason != hostapi.ResyncOverflow {
					r.t.Fatalf("resync.required reason = %q, want %q", data.Reason, hostapi.ResyncOverflow)
				}
			}
		case hostapi.EventTypeTextDelta:
			if ev.SessionID == idB {
				seenB = true
			}
		}
	}

	// The connection is still alive and B still streams after the overflow.
	hostB.emit(agenthost.TextDelta{RunID: "r2", Delta: "b1"})
	_, seen := c.awaitEvent(func(ev hostapi.WireEvent) bool {
		return ev.Type == hostapi.EventTypeTextDelta && ev.SessionID == idB && ev.Seq > 0
	}, soakRPCTimeout)
	if len(seen) == 0 {
		r.t.Fatal("no event arrived for the second session after the overflow")
	}
	if status := resultOf(r.t, c.call("c-3", hostapi.MethodHostStatus, nil)); status["pid"] == nil {
		r.t.Fatalf("host.status after the overflow = %v, want a live host", status)
	}

	// Re-resuming A recovers: a new subscription id and live events again.
	resume := resultOf(r.t, c.call("c-4", hostapi.MethodSessionResume, mustRaw(map[string]any{
		"sessionId": idA, "mode": "owner", "subscribe": true,
	})))
	if role, _ := resume["role"].(string); role != hostapi.RoleOwner {
		r.t.Fatalf("resume after overflow role = %q, want owner", role)
	}
	if sub, _ := resume["subscriptionId"].(string); sub == "" {
		r.t.Fatalf("resume after overflow returned no subscription: %v", resume)
	}
	hostA.emit(agenthost.TextDelta{RunID: "r1", Delta: "a-again"})
	ev, _ := c.awaitEvent(func(ev hostapi.WireEvent) bool {
		if ev.Type != hostapi.EventTypeTextDelta || ev.SessionID != idA {
			return false
		}
		var d hostapi.WireTextDeltaData
		_ = json.Unmarshal(ev.Data, &d)
		return d.Delta == "a-again"
	}, soakRPCTimeout)
	if ev.Seq == 0 {
		r.t.Fatalf("recovered event has no seq: %+v", ev)
	}
}

// socketClientDetach mirrors TestClientDetachKeepsTheConnectionUsable: after
// client.detach the connection and its lease stay valid, so a second create
// succeeds on the same connection and the detached session can be taken back.
func (r *soakRun) socketClientDetach() {
	h := r.startSoakHost(nil)
	defer h.stop(r.t)
	c, closeConn := soakDial(r.t, h.srv.Socket())
	defer closeConn()

	if lease, _ := c.hello(h.token)["leaseId"].(string); lease == "" {
		r.t.Fatal("hello returned no lease id")
	}
	first := resultOf(r.t, c.call("c-1", hostapi.MethodSessionCreate, map[string]any{"cwd": h.cwd}))
	id1, _ := first["session"].(map[string]any)["id"].(string)
	if id1 == "" {
		r.t.Fatalf("first create result has no session id: %v", first)
	}

	var detach hostapi.WireDetachResult
	soakDecodeResult(r.t, resultOf(r.t, c.call("c-2", hostapi.MethodClientDetach, map[string]any{})), &detach)
	if !detach.OK {
		r.t.Fatalf("client.detach = %+v, want ok", detach)
	}
	if detach.Detached != 1 {
		r.t.Fatalf("client.detach released %d session(s), want the one owned session", detach.Detached)
	}

	// The connection and the lease are still usable: a second create succeeds.
	second := resultOf(r.t, c.call("c-3", hostapi.MethodSessionCreate, map[string]any{"cwd": h.cwd}))
	id2, _ := second["session"].(map[string]any)["id"].(string)
	if id2 == "" || id2 == id1 {
		r.t.Fatalf("second create session id = %q, want a fresh id (was %q)", id2, id1)
	}

	// The detached session is ownerless now: the same connection takes it back.
	var resumed hostapi.WireResumeResult
	soakDecodeResult(r.t, resultOf(r.t, c.call("c-4", hostapi.MethodSessionResume, mustRaw(map[string]any{
		"sessionId": id1, "mode": hostapi.ResumeModeOwner,
	}))), &resumed)
	if resumed.Role != hostapi.RoleOwner {
		r.t.Fatalf("resume after detach role = %q, want owner", resumed.Role)
	}
	if resumed.Epoch == "" || resumed.State.Snapshot.Session.Cwd != h.cwd {
		r.t.Fatalf("resume after detach = epoch %q session %+v, want the detached session in cwd %q", resumed.Epoch, resumed.State.Snapshot.Session, h.cwd)
	}
}

// realHostProductionTurn drives one tool-using turn through the production
// SpecFactory and a real agenthost, over a per-cycle host and hostclient
// connection: the scripted model calls the built-in read tool on a fixture
// file and then answers, the event stream carries tool.start/tool.end/text/done
// and the committed transcript is read back with FetchHistory.
func (r *soakRun) realHostProductionTurn() {
	llm, stopLLM := newSoakLLM(r.t)
	defer stopLLM()
	h := r.startSoakHost(func(c *Config) {
		c.SpecFactory = prodFactory(llm)
		c.Approve = true
		c.SessionCloseGrace = 15 * time.Second
	})
	defer h.stop(r.t)

	// The fixture file the model's tool call reads, in the session cwd.
	writeFixture(r.t, h.cwd, "soak.txt", "line one\nline two\n")
	llm.push(llmReply{Tool: "read", Args: `{"path":"soak.txt","description":"read the soak fixture file"}`})
	llm.push(llmReply{Text: "The soak file has two lines."})

	client, err := hostclient.Connect(hostclient.Options{
		Dir:         h.dir,
		Client:      "soak-real-host",
		CallTimeout: soakRPCTimeout,
	})
	if err != nil {
		r.t.Fatalf("connect to the real host: %v", err)
	}
	defer func() {
		if err := client.Close(); err != nil {
			r.t.Errorf("real host client close: %v", err)
		}
	}()
	log := newWireLog()
	client.OnEvent(log.add)
	ctx := context.Background()

	created, err := client.CreateSession(ctx, hostclient.CreateOptions{Cwd: h.cwd})
	if err != nil {
		r.t.Fatalf("session.create: %v", err)
	}
	if created.Session.ID == "" {
		r.t.Fatalf("session.create returned no session id: %+v", created)
	}
	sessionID := created.Session.ID

	res, err := client.SubmitPrompt(ctx, sessionID, "read soak.txt for me")
	if err != nil {
		r.t.Fatalf("session.prompt: %v", err)
	}
	if res.State != hostapi.SubmitStateStarted || res.RunID == "" {
		r.t.Fatalf("session.prompt result = %+v, want started with a run id", res)
	}
	events := log.waitFor(r.t, "the real turn to finish", func(evs []hostapi.WireEvent) bool {
		return countType(evs, hostapi.EventTypeDone) >= 1
	})

	// The production wiring really called the model twice: the tool call turn
	// and the answer turn.
	if bodies := llm.requestBodies(); len(bodies) != 2 {
		r.t.Fatalf("the model saw %d request(s), want 2 (tool call then answer)", len(bodies))
	}
	if countType(events, hostapi.EventTypeToolStart) != 1 || countType(events, hostapi.EventTypeToolEnd) != 1 {
		r.t.Fatalf("tool lifecycle frames missing: %v", eventTypes(events))
	}
	var (
		start hostapi.WireToolStartData
		end   hostapi.WireToolEndData
	)
	for _, ev := range events {
		switch ev.Type {
		case hostapi.EventTypeToolStart:
			eventData(r.t, ev, &start)
		case hostapi.EventTypeToolEnd:
			eventData(r.t, ev, &end)
		}
	}
	if start.Name != "read" || !strings.Contains(string(start.Input), "soak.txt") {
		r.t.Fatalf("tool.start = %+v, want a read of soak.txt", start)
	}
	if !end.OK || !strings.Contains(end.Result, "line one") || !strings.Contains(end.Result, "line two") {
		r.t.Fatalf("tool.end = %+v, want the fixture file content", end)
	}
	if dones := doneErrors(events); len(dones) != 1 || dones[0] != nil {
		r.t.Fatalf("done errors = %v, want one clean done", dones)
	}
	if got := streamedText(events); !strings.Contains(got, "The soak file has two lines.") {
		r.t.Fatalf("streamed text = %q, want the model's answer", got)
	}
	if got := runStartedPrompts(events); len(got) != 1 || got[0] != "read soak.txt for me" {
		r.t.Fatalf("run.started prompts = %v, want the submitted prompt", got)
	}

	// The committed transcript: user, assistant tool call, tool result, answer.
	history, err := client.FetchHistory(ctx, sessionID)
	if err != nil {
		r.t.Fatalf("session.history: %v", err)
	}
	lines := historyTexts(history)
	if len(lines) != 4 {
		r.t.Fatalf("history has %d messages, want 4: %v", len(lines), lines)
	}
	if lines[0] != "user: read soak.txt for me" {
		r.t.Fatalf("history[0] = %q, want the user prompt", lines[0])
	}
	if !strings.HasPrefix(lines[1], "assistant: [call:read ") {
		r.t.Fatalf("history[1] = %q, want the assistant tool call", lines[1])
	}
	if history[2].Role != "toolResult" || !strings.Contains(lines[2], "line one") {
		r.t.Fatalf("history[2] = %q, want the tool result content", lines[2])
	}
	if lines[3] != "assistant: The soak file has two lines." {
		r.t.Fatalf("history[3] = %q, want the final answer", lines[3])
	}

	// Close the session so the real host settles before the cycle stops.
	closed, err := client.CloseSession(ctx, sessionID)
	if err != nil {
		r.t.Fatalf("session.close: %v", err)
	}
	if !closed.OK || closed.ResumeHint == "" {
		r.t.Fatalf("session.close = %+v, want ok with a resume hint", closed)
	}
	if _, err := client.SessionState(ctx, sessionID); err == nil {
		r.t.Fatalf("session.state answered for the closed session %s", sessionID)
	} else {
		requireWireCode(r.t, err, hostapi.ErrCodeNotFound, "session.state after close")
	}
	if err := client.Close(); err != nil {
		r.t.Fatalf("client close: %v", err)
	}
}

// httpSSEPromptRoundTrip drives one prompt over the HTTP + SSE transport with
// the scripted host: session.create returns the subscription id, the SSE stream
// delivers the ordered events (run.started, text.delta, done), and history and
// state are read back over the same lease.
func (r *soakRun) httpSSEPromptRoundTrip() {
	factory := &testFactory{history: soakHistory()}
	h := r.startSoakHost(func(c *Config) {
		c.SpecFactory = factory
		c.HTTPAddr = "127.0.0.1:0"
	})
	defer h.stop(r.t)

	client, err := hostclient.Connect(hostclient.Options{
		Transport:   hostclient.TransportHTTP,
		Dir:         h.dir,
		TokenFile:   h.srv.OwnerTokenPath(),
		Client:      "soak-http-prompt",
		CallTimeout: soakRPCTimeout,
	})
	if err != nil {
		r.t.Fatalf("connect over HTTP: %v", err)
	}
	defer func() {
		if err := client.Close(); err != nil {
			r.t.Errorf("HTTP client close: %v", err)
		}
	}()
	ctx := context.Background()

	created, err := client.CreateSession(ctx, hostclient.CreateOptions{Cwd: h.cwd})
	if err != nil {
		r.t.Fatalf("session.create over HTTP: %v", err)
	}
	if created.Session.ID == "" || created.SubscriptionID == "" {
		r.t.Fatalf("session.create over HTTP = %+v, want a session id and a subscription id", created)
	}
	sessionID := created.Session.ID

	log := newWireLog()
	client.OnEvent(log.add)
	sub, err := client.Subscribe(ctx, hostclient.SubscribeOptions{
		SubscriptionID: created.SubscriptionID,
		SessionID:      sessionID,
	})
	if err != nil {
		r.t.Fatalf("subscribe over HTTP: %v", err)
	}
	defer func() { _ = sub.Close() }()

	res, err := client.SubmitPrompt(ctx, sessionID, "hi over http")
	if err != nil {
		r.t.Fatalf("session.prompt over HTTP: %v", err)
	}
	if res.State != hostapi.SubmitStateStarted || res.RunID == "" {
		r.t.Fatalf("session.prompt result = %+v, want started with a run id", res)
	}
	events := log.waitFor(r.t, "the HTTP turn to finish", func(evs []hostapi.WireEvent) bool {
		return countType(evs, hostapi.EventTypeDone) >= 1
	})
	want := []string{hostapi.EventTypeRunStarted, hostapi.EventTypeTextDelta, hostapi.EventTypeDone}
	got := make([]string, 0, len(events))
	for _, ev := range events {
		if ev.SessionID != sessionID {
			r.t.Fatalf("event for session %q, want %q", ev.SessionID, sessionID)
		}
		got = append(got, ev.Type)
	}
	if len(got) != len(want) {
		r.t.Fatalf("SSE event types = %v, want %v", got, want)
	}
	for i, typ := range want {
		if got[i] != typ {
			r.t.Fatalf("SSE event types = %v, want %v", got, want)
		}
	}
	seqs := soakSeqsOf(events, sessionID)
	for i := 1; i < len(seqs); i++ {
		if seqs[i] <= seqs[i-1] {
			r.t.Fatalf("SSE event seqs = %v, want strictly increasing", seqs)
		}
	}
	if text := streamedText(events); text != "hello" {
		r.t.Fatalf("streamed text over SSE = %q, want the scripted delta", text)
	}
	if dones := doneErrors(events); len(dones) != 1 || dones[0] != nil {
		r.t.Fatalf("done errors = %v, want one clean done", dones)
	}

	history, err := client.FetchHistory(ctx, sessionID)
	if err != nil {
		r.t.Fatalf("session.history over HTTP: %v", err)
	}
	lines := historyTexts(history)
	if len(lines) != 2 || lines[0] != "user: soak prompt" || lines[1] != "assistant: soak answer" {
		r.t.Fatalf("history = %v, want the scripted transcript", lines)
	}
	state, err := client.SessionState(ctx, sessionID)
	if err != nil {
		r.t.Fatalf("session.state over HTTP: %v", err)
	}
	if state.Snapshot.Session.Cwd != h.cwd || state.Snapshot.Running || state.Snapshot.Busy {
		r.t.Fatalf("session.state over HTTP = %+v, want an idle session in cwd %q", state.Snapshot, h.cwd)
	}

	// Close the subscription and the client explicitly before the host stops.
	if err := sub.Close(); err != nil {
		r.t.Fatalf("subscription close: %v", err)
	}
	if err := client.Close(); err != nil {
		r.t.Fatalf("HTTP client close: %v", err)
	}
}

// httpIssuedObserverToken mirrors the essentials of the issued-token scope
// tests over the hostserver HTTP transport: the owner mints a session-scoped
// observer token with the history capability, the token authenticates as its
// own principal, out-of-scope sessions are refused without echoing their id,
// writes are refused with ERR_FORBIDDEN and the in-scope history read works.
func (r *soakRun) httpIssuedObserverToken() {
	factory := &testFactory{history: soakHistory()}
	h := r.startSoakHost(func(c *Config) {
		c.SpecFactory = factory
		c.HTTPAddr = "127.0.0.1:0"
	})
	defer h.stop(r.t)
	base := "http://" + h.srv.HTTPAddr()
	ownerToken := httpTokenFileOf(r.t, h.srv.OwnerTokenPath())

	owner := httpHello(r.t, base, ownerToken)
	if owner.LeaseID == "" {
		r.t.Fatal("owner hello returned no lease id")
	}
	no := false
	s1 := soakHTTPSession(r.t, r.httpClient, base, ownerToken, owner.LeaseID, h.cwd)
	s2 := soakHTTPSession(r.t, r.httpClient, base, ownerToken, owner.LeaseID, h.cwd)
	if s1 == s2 {
		r.t.Fatalf("two session.create calls returned the same id %q", s1)
	}

	// The owner mints an observer token scoped to s1 with the history capability.
	res, werr := httpRPC(r.t, r.httpClient, base, ownerToken, owner.LeaseID, hostapi.MethodHostIssueToken, hostapi.WireIssueTokenParams{
		Role:         hostapi.RoleObserver,
		Capabilities: []string{hostapi.CapHistory},
		SessionIDs:   []string{s1},
		TTLMs:        60_000,
	})
	if werr != nil {
		r.t.Fatalf("host.issueToken: %v", werr)
	}
	var issued hostapi.WireIssueTokenResult
	if err := json.Unmarshal(res, &issued); err != nil {
		r.t.Fatalf("decode host.issueToken result %s: %v", res, err)
	}
	if issued.Token == "" || issued.Token == ownerToken {
		r.t.Fatalf("host.issueToken token = %q, want a fresh token", issued.Token)
	}
	if !issued.ExpiresAt.After(time.Now()) {
		r.t.Fatalf("issued expiry %v is not in the future", issued.ExpiresAt)
	}

	// The issued token is a principal of its own: a fresh lease narrowed to the
	// observer role with the history capability and no control capabilities.
	probe := httpHello(r.t, base, issued.Token)
	if probe.LeaseID == "" || probe.LeaseID == owner.LeaseID {
		r.t.Fatalf("issued token hello lease = %q (owner %q), want a fresh lease", probe.LeaseID, owner.LeaseID)
	}
	if !hasCap(probe.Capabilities, hostapi.CapHistory) {
		r.t.Fatalf("issued lease capabilities = %v, want history", probe.Capabilities)
	}
	for _, banned := range []string{hostapi.CapInvoke, hostapi.CapShell} {
		if hasCap(probe.Capabilities, banned) {
			r.t.Fatalf("issued observer lease holds %q: %v", banned, probe.Capabilities)
		}
	}

	// Out of scope: refused, and the refusal never echoes the session id.
	_, werr = httpRPC(r.t, r.httpClient, base, issued.Token, probe.LeaseID, hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{
		SessionID: s2, Mode: hostapi.ResumeModeObserver, IncludeHistory: &no, Subscribe: &no,
	})
	if code := errCodeOf(r.t, werr); code != hostapi.ErrCodeForbidden {
		r.t.Fatalf("out-of-scope resume code = %d, want ERR_FORBIDDEN", code)
	}
	if msg, _ := werr["message"].(string); strings.Contains(msg, s2) {
		r.t.Fatalf("out-of-scope resume refusal echoes the session id: %s", msg)
	}
	_, werr = httpRPC(r.t, r.httpClient, base, issued.Token, probe.LeaseID, hostapi.MethodSessionState, hostapi.WireSessionIDParams{SessionID: s2})
	if code := errCodeOf(r.t, werr); code != hostapi.ErrCodeForbidden {
		r.t.Fatalf("out-of-scope state code = %d, want ERR_FORBIDDEN", code)
	}
	if msg, _ := werr["message"].(string); strings.Contains(msg, s2) {
		r.t.Fatalf("out-of-scope state refusal echoes the session id: %s", msg)
	}
	// The scope cannot be widened by creating a new session.
	_, werr = httpRPC(r.t, r.httpClient, base, issued.Token, probe.LeaseID, hostapi.MethodSessionCreate, hostapi.WireSessionCreateParams{Cwd: h.cwd})
	if code := errCodeOf(r.t, werr); code != hostapi.ErrCodeForbidden {
		r.t.Fatalf("out-of-scope session.create code = %d, want ERR_FORBIDDEN", code)
	}

	// In scope: the observer attaches read-only and reads the history.
	res, werr = httpRPC(r.t, r.httpClient, base, issued.Token, probe.LeaseID, hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{
		SessionID: s1, Mode: hostapi.ResumeModeObserver, IncludeHistory: &no, Subscribe: &no,
	})
	if werr != nil {
		r.t.Fatalf("in-scope observer resume: %v", werr)
	}
	var resumed hostapi.WireResumeResult
	if err := json.Unmarshal(res, &resumed); err != nil {
		r.t.Fatalf("decode in-scope resume result %s: %v", res, err)
	}
	if resumed.Role != hostapi.RoleObserver {
		r.t.Fatalf("in-scope resume role = %q, want observer", resumed.Role)
	}
	res, werr = httpRPC(r.t, r.httpClient, base, issued.Token, probe.LeaseID, hostapi.MethodSessionHistory, hostapi.WireSessionHistoryParams{SessionID: s1})
	if werr != nil {
		r.t.Fatalf("in-scope observer history: %v", werr)
	}
	var page hostapi.WireHistoryPage
	if err := json.Unmarshal(res, &page); err != nil {
		r.t.Fatalf("decode history page %s: %v", res, err)
	}
	lines := historyTexts(page.Messages)
	if len(lines) != 2 || lines[0] != "user: soak prompt" || lines[1] != "assistant: soak answer" {
		r.t.Fatalf("in-scope history = %v, want the scripted transcript", lines)
	}
	if !page.Complete {
		r.t.Fatal("in-scope history page is not complete")
	}

	// The observer role gate refuses writes on the in-scope session.
	_, werr = httpRPC(r.t, r.httpClient, base, issued.Token, probe.LeaseID, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: s1, Text: "nope", ClientPromptID: "tok-p1",
	})
	if code := errCodeOf(r.t, werr); code != hostapi.ErrCodeForbidden {
		r.t.Fatalf("observer session.prompt code = %d, want ERR_FORBIDDEN", code)
	}
	// A token is not a lease: the owner's lease id is refused for it, and an
	// observer may not mint more tokens.
	_, werr = httpRPC(r.t, r.httpClient, base, issued.Token, owner.LeaseID, hostapi.MethodSessionState, hostapi.WireSessionIDParams{SessionID: s1})
	if code := errCodeOf(r.t, werr); code != hostapi.ErrCodeLeaseExpired {
		r.t.Fatalf("issued token with the owner's lease code = %d, want ERR_LEASE_EXPIRED", code)
	}
	_, werr = httpRPC(r.t, r.httpClient, base, issued.Token, probe.LeaseID, hostapi.MethodHostIssueToken, hostapi.WireIssueTokenParams{Role: hostapi.RoleOwner})
	if code := errCodeOf(r.t, werr); code != hostapi.ErrCodeForbidden {
		r.t.Fatalf("observer host.issueToken code = %d, want ERR_FORBIDDEN", code)
	}

	// The owner token keeps its own authority throughout.
	_, werr = httpRPC(r.t, r.httpClient, base, ownerToken, owner.LeaseID, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: s1, Text: "owner still drives", ClientPromptID: "tok-p2",
	})
	if werr != nil {
		r.t.Fatalf("owner session.prompt after issuing: %v", werr)
	}
}

// httpSecurityGates pins the HTTP browser security gates on a real loopback
// listener: unauthenticated RPC and SSE are 401, a foreign Host header is 403
// before authentication, /healthz answers 200 without credentials, and the
// observer token authenticates read-only and is refused every write.
func (r *soakRun) httpSecurityGates() {
	h := r.startSoakHost(func(c *Config) { c.HTTPAddr = "127.0.0.1:0" })
	defer h.stop(r.t)
	base := "http://" + h.srv.HTTPAddr()
	ownerToken := httpTokenFileOf(r.t, h.srv.OwnerTokenPath())
	observerToken := httpTokenFileOf(r.t, h.srv.ObserverTokenPath())

	// /healthz is the unauthenticated liveness probe.
	if status, body := httpDo(r.t, r.httpClient, http.MethodGet, base+"/healthz", "", "", nil); status != http.StatusOK || body != "ok" {
		r.t.Fatalf("GET /healthz = %d %q, want 200 ok", status, body)
	}

	// Unauthenticated RPC and SSE are refused with 401.
	rpcBody := []byte(`{"jsonrpc":"2.0","id":"g-1","method":"host.status","params":{}}`)
	if status, body := httpDo(r.t, r.httpClient, http.MethodPost, base+"/v2/rpc", "", "", rpcBody); status != http.StatusUnauthorized {
		r.t.Fatalf("unauthenticated POST /v2/rpc = %d %q, want 401", status, body)
	}
	if status, body := httpDo(r.t, r.httpClient, http.MethodGet, base+"/v2/events?subscription=sub-soak", "", "", nil); status != http.StatusUnauthorized {
		r.t.Fatalf("unauthenticated GET /v2/events = %d %q, want 401", status, body)
	}

	// A DNS-rebinding Host header is refused with 403 before authentication.
	req, err := http.NewRequest(http.MethodPost, base+"/v2/rpc", bytes.NewReader(rpcBody))
	if err != nil {
		r.t.Fatalf("build the bad-host request: %v", err)
	}
	req.Host = "evil.example:1234"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+ownerToken)
	resp, err := r.httpClient.Do(req)
	if err != nil {
		r.t.Fatalf("POST /v2/rpc with a foreign Host: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		r.t.Fatalf("POST /v2/rpc with Host %q = %d %q, want 403", req.Host, resp.StatusCode, body)
	}

	// The observer token authenticates as a read-only principal.
	obs := httpHello(r.t, base, observerToken)
	if obs.LeaseID == "" {
		r.t.Fatal("observer hello returned no lease id")
	}
	for _, banned := range []string{hostapi.CapHistory, hostapi.CapInvoke, hostapi.CapShell} {
		if hasCap(obs.Capabilities, banned) {
			r.t.Fatalf("observer hello holds %q: %v", banned, obs.Capabilities)
		}
	}
	owner := httpHello(r.t, base, ownerToken)
	if owner.LeaseID == "" || owner.LeaseID == obs.LeaseID {
		r.t.Fatalf("owner hello lease = %q, want a lease of its own", owner.LeaseID)
	}

	no := false
	res, werr := httpRPC(r.t, r.httpClient, base, ownerToken, owner.LeaseID, hostapi.MethodSessionCreate, hostapi.WireSessionCreateParams{
		Cwd: h.cwd, Subscribe: &no,
	})
	if werr != nil {
		r.t.Fatalf("owner session.create: %v", werr)
	}
	var created hostapi.WireCreateResult
	if err := json.Unmarshal(res, &created); err != nil {
		r.t.Fatalf("decode session.create result %s: %v", res, err)
	}
	if created.Session.ID == "" {
		r.t.Fatalf("session.create returned no session id: %s", res)
	}

	// The observer may watch the session but never write to it.
	res, werr = httpRPC(r.t, r.httpClient, base, observerToken, obs.LeaseID, hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{
		SessionID: created.Session.ID, Mode: hostapi.ResumeModeObserver, IncludeHistory: &no, Subscribe: &no,
	})
	if werr != nil {
		r.t.Fatalf("observer session.resume: %v", werr)
	}
	var obsResumed hostapi.WireResumeResult
	if err := json.Unmarshal(res, &obsResumed); err != nil {
		r.t.Fatalf("decode observer resume result %s: %v", res, err)
	}
	if obsResumed.Role != hostapi.RoleObserver {
		r.t.Fatalf("observer resume role = %q, want observer", obsResumed.Role)
	}
	_, werr = httpRPC(r.t, r.httpClient, base, observerToken, obs.LeaseID, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: created.Session.ID, Text: "no", ClientPromptID: "g-p1",
	})
	if code := errCodeOf(r.t, werr); code != hostapi.ErrCodeForbidden {
		r.t.Fatalf("observer session.prompt code = %d, want ERR_FORBIDDEN", code)
	}
	// The owner write on the same session is accepted.
	_, werr = httpRPC(r.t, r.httpClient, base, ownerToken, owner.LeaseID, hostapi.MethodSessionPrompt, hostapi.WirePromptParams{
		SessionID: created.Session.ID, Text: "yes", ClientPromptID: "g-p2",
	})
	if werr != nil {
		r.t.Fatalf("owner session.prompt: %v", werr)
	}
}

// socketBlockedWriteReleasesLease mirrors
// TestBlockedWriteClosesTheConnectionAndReleasesTheLease: once a frame write to
// a client that stopped reading blocks past WriteGrace the connection is
// closed, its lease is released (a second connection takes the session over)
// and the outstanding permission request fails closed while the run itself is
// never cancelled.
func (r *soakRun) socketBlockedWriteReleasesLease() {
	factory := &testFactory{askPermission: true}
	h := r.startSoakHost(func(c *Config) {
		c.SpecFactory = factory
		c.WriteGrace = 200 * time.Millisecond
		c.WriteQueueItems = 2
	})
	defer h.stop(r.t)
	c, closePipe := soakAttachPipe(r.t, h.srv)
	defer closePipe()

	c.hello(h.token)
	create := resultOf(r.t, c.call("c-1", hostapi.MethodSessionCreate, map[string]any{"cwd": h.cwd}))
	sessionID, _ := create["session"].(map[string]any)["id"].(string)
	if sessionID == "" {
		r.t.Fatalf("create result has no session id: %v", create)
	}
	host := factory.at(0)
	if host == nil {
		r.t.Fatal("create assembled no host")
	}

	// From here the client never reads again. The prompt makes the scripted host
	// emit three events (which jams the writer) and then ask its approver, so the
	// connection dies with a reverse request outstanding.
	c.sendRaw(string(mustRaw(hostapi.NewRequest("c-2", hostapi.MethodSessionPrompt, mustRaw(map[string]any{
		"sessionId": sessionID, "text": "please", "clientPromptID": "p-1",
	})))))
	waitFor(r.t, "the pending permission request to fail closed", func() bool {
		host.mu.Lock()
		defer host.mu.Unlock()
		return host.decisionErr != nil
	})
	host.mu.Lock()
	decision := host.decision
	host.mu.Unlock()
	if decision.Allow {
		r.t.Fatalf("permission decision after the connection died = %+v, want deny", decision)
	}

	// The lease was released: a second connection takes the session over as owner.
	c2, closeConn2 := soakDial(r.t, h.srv.Socket())
	defer closeConn2()
	c2.hello(h.token)
	deadline := time.Now().Add(soakRPCTimeout)
	for {
		resp := c2.call("c-3", hostapi.MethodSessionResume, mustRaw(map[string]any{"sessionId": sessionID, "mode": "owner"}))
		if resp["error"] == nil {
			if role, _ := resultOf(r.t, resp)["role"].(string); role != hostapi.RoleOwner {
				r.t.Fatalf("resume after the write grace elapsed role = %q, want owner", role)
			}
			break
		}
		if time.Now().After(deadline) {
			r.t.Fatalf("the session was never released after the blocked write: %v", resp["error"])
		}
		time.Sleep(20 * time.Millisecond)
	}

	// The run was never cancelled by the dead connection: the Submit parked in
	// the approver returned its (denied) result rather than hanging.
	waitFor(r.t, "the parked Submit to return", func() bool {
		host.mu.Lock()
		defer host.mu.Unlock()
		return host.submitFinished > 0
	})
}

// httpSSEResumeAndReconnect drops an SSE stream mid-session and recovers the
// missed tail two ways over the HTTP binding: session.resume with afterSeq
// replays the events published while the stream was down from the session ring
// and mints a replacement subscription whose live stream starts at
// replayTo+1, then a Last-Event-ID reconnect at the delivered cursor takes the
// stream over without replaying or dropping anything. Across the replay and
// every stream each seq is delivered exactly once: no loss, no duplicate.
func (r *soakRun) httpSSEResumeAndReconnect() {
	factory := &testFactory{}
	h := r.startSoakHost(func(c *Config) {
		c.SpecFactory = factory
		c.HTTPAddr = "127.0.0.1:0"
	})
	defer h.stop(r.t)

	client, err := hostclient.Connect(hostclient.Options{
		Transport:   hostclient.TransportHTTP,
		Dir:         h.dir,
		TokenFile:   h.srv.OwnerTokenPath(),
		Client:      "soak-http-resync",
		CallTimeout: soakRPCTimeout,
	})
	if err != nil {
		r.t.Fatalf("connect over HTTP: %v", err)
	}
	defer func() {
		if err := client.Close(); err != nil {
			r.t.Errorf("HTTP client close: %v", err)
		}
	}()
	ctx := context.Background()

	// The host announces every stream open with stream.ready (a control
	// notification), which is how the replay boundary of a reconnect is pinned.
	var (
		readyMu sync.Mutex
		ready   []hostapi.WireStreamReadyData
	)
	client.OnControl(func(ev hostapi.WireEvent) {
		if ev.Type != hostapi.EventTypeStreamReady {
			return
		}
		var d hostapi.WireStreamReadyData
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			return
		}
		readyMu.Lock()
		ready = append(ready, d)
		readyMu.Unlock()
	})
	readyCount := func() int {
		readyMu.Lock()
		defer readyMu.Unlock()
		return len(ready)
	}
	lastReady := func() hostapi.WireStreamReadyData {
		readyMu.Lock()
		defer readyMu.Unlock()
		if len(ready) == 0 {
			r.t.Fatal("no stream.ready frame arrived")
		}
		return ready[len(ready)-1]
	}

	created, err := client.CreateSession(ctx, hostclient.CreateOptions{Cwd: h.cwd})
	if err != nil {
		r.t.Fatalf("session.create over HTTP: %v", err)
	}
	if created.Session.ID == "" || created.SubscriptionID == "" || created.Epoch == "" {
		r.t.Fatalf("session.create over HTTP = %+v, want a session id, subscription id and epoch", created)
	}
	sessionID, subID, epoch := created.Session.ID, created.SubscriptionID, created.Epoch
	host := factory.at(0)
	if host == nil {
		r.t.Fatal("create assembled no host")
	}

	log := newWireLog()
	client.OnEvent(log.add)

	// The live stream carries events 1..3.
	sub, err := client.Subscribe(ctx, hostclient.SubscribeOptions{
		SubscriptionID:   subID,
		SessionID:        sessionID,
		DisableReconnect: true,
	})
	if err != nil {
		r.t.Fatalf("subscribe over HTTP: %v", err)
	}
	for i := 1; i <= 3; i++ {
		host.emit(agenthost.TextDelta{RunID: "r1", Delta: fmt.Sprintf("d%d", i)})
	}
	log.waitFor(r.t, "the first three SSE events", func(evs []hostapi.WireEvent) bool {
		return soakLastSeq(evs, sessionID) >= 3
	})
	soakWantSeqs(r.t, log.snapshot(), sessionID, 1, 2, 3)
	if err := sub.Close(); err != nil {
		r.t.Fatalf("subscription close: %v", err)
	}

	// Two events are published while the stream is down: they stay sequenced in
	// the session ring even if the dying stream wrote one into its dead socket.
	host.emit(agenthost.TextDelta{RunID: "r1", Delta: "d4"})
	host.emit(agenthost.TextDelta{RunID: "r1", Delta: "d5"})
	waitFor(r.t, "the session sequence to reach the two missed events", func() bool {
		s, ok := h.srv.mgr.Subscription(subID)
		return ok && s.LastSeq() >= 5
	})

	// session.resume with afterSeq replays exactly the missed tail from the ring
	// and mints a replacement subscription whose live stream starts at
	// replayTo+1.
	after := uint64(3)
	subscribe, include := true, false
	resumed, err := client.Resume(ctx, sessionID, hostapi.WireSessionResumeParams{
		Mode:           hostapi.ResumeModeOwner,
		AfterSeq:       &after,
		IncludeHistory: &include,
		Subscribe:      &subscribe,
	})
	if err != nil {
		r.t.Fatalf("session.resume with afterSeq: %v", err)
	}
	if resumed.Role != hostapi.RoleOwner {
		r.t.Fatalf("resume role = %q, want owner", resumed.Role)
	}
	if resumed.Epoch != epoch {
		r.t.Fatalf("resume epoch = %q, want the session epoch %q", resumed.Epoch, epoch)
	}
	if resumed.SubscriptionID == "" || resumed.SubscriptionID == subID {
		r.t.Fatalf("resume subscriptionId = %q, want a replacement of %q", resumed.SubscriptionID, subID)
	}
	if resumed.EventsTruncated || resumed.ReplayFrom != 4 || resumed.ReplayTo != 5 {
		r.t.Fatalf("resume replay window from=%d to=%d truncated=%v, want 4..5 untruncated",
			resumed.ReplayFrom, resumed.ReplayTo, resumed.EventsTruncated)
	}
	if len(resumed.Replay) != 2 {
		r.t.Fatalf("resume replay carried %d event(s), want the two missed events: %v", len(resumed.Replay), eventTypes(resumed.Replay))
	}
	replaySeqs := make([]uint64, 0, len(resumed.Replay))
	replayText := ""
	for _, ev := range resumed.Replay {
		if ev.SessionID != sessionID {
			r.t.Fatalf("replay event for session %q, want %q", ev.SessionID, sessionID)
		}
		if ev.Type != hostapi.EventTypeTextDelta {
			r.t.Fatalf("replay event = %s, want a text.delta", ev.Type)
		}
		var d hostapi.WireTextDeltaData
		eventData(r.t, ev, &d)
		replaySeqs = append(replaySeqs, ev.Seq)
		replayText += d.Delta
	}
	if len(replaySeqs) != 2 || replaySeqs[0] != 4 || replaySeqs[1] != 5 || replayText != "d4d5" {
		r.t.Fatalf("resume replay = seqs %v text %q, want seqs [4 5] carrying d4d5", replaySeqs, replayText)
	}

	// The replacement stream starts live at replayTo+1: it never repeats what
	// replay[] already carried.
	before := readyCount()
	sub2, err := client.Subscribe(ctx, hostclient.SubscribeOptions{
		SubscriptionID:   resumed.SubscriptionID,
		SessionID:        sessionID,
		DisableReconnect: true,
	})
	if err != nil {
		r.t.Fatalf("subscribe the replacement subscription: %v", err)
	}
	waitFor(r.t, "the replacement stream to report stream.ready", func() bool {
		return readyCount() > before
	})
	if rd := lastReady(); rd.FromSeq != resumed.ReplayTo+1 || rd.EventsTruncated || rd.SubscriptionID != resumed.SubscriptionID {
		r.t.Fatalf("replacement stream.ready = %+v, want fromSeq %d for subscription %q", rd, resumed.ReplayTo+1, resumed.SubscriptionID)
	}
	host.emit(agenthost.TextDelta{RunID: "r1", Delta: "d6"})
	log.waitFor(r.t, "the live event on the replacement stream", func(evs []hostapi.WireEvent) bool {
		return soakLastSeq(evs, sessionID) >= 6
	})
	soakWantSeqs(r.t, log.snapshot(), sessionID, 1, 2, 3, 6)

	// A Last-Event-ID reconnect at the delivered cursor takes the same
	// subscription over at seq 7: the superseded stream ends with resync, and
	// nothing at or before the cursor is delivered again.
	before = readyCount()
	sub3, err := client.Subscribe(ctx, hostclient.SubscribeOptions{
		SubscriptionID:   resumed.SubscriptionID,
		SessionID:        sessionID,
		LastEventID:      fmt.Sprintf("%s:%d", resumed.Epoch, 6),
		DisableReconnect: true,
	})
	if err != nil {
		r.t.Fatalf("Last-Event-ID reconnect over HTTP: %v", err)
	}
	waitFor(r.t, "the reconnected stream to report stream.ready", func() bool {
		return readyCount() > before
	})
	if rd := lastReady(); rd.FromSeq != 7 || rd.EventsTruncated {
		r.t.Fatalf("reconnected stream.ready = %+v, want fromSeq 7 untruncated", rd)
	}
	host.emit(agenthost.TextDelta{RunID: "r1", Delta: "d7"})
	log.waitFor(r.t, "the live event on the reconnected stream", func(evs []hostapi.WireEvent) bool {
		return soakLastSeq(evs, sessionID) >= 7
	})
	soakWantSeqs(r.t, log.snapshot(), sessionID, 1, 2, 3, 6, 7)

	// Across the replay and every stream each seq 1..7 was delivered exactly
	// once: the resume lost nothing and the reconnects duplicated nothing.
	seen := make(map[uint64]int, 8)
	for _, seq := range replaySeqs {
		seen[seq]++
	}
	for _, seq := range soakSeqsOf(log.snapshot(), sessionID) {
		seen[seq]++
	}
	for seq := uint64(1); seq <= 7; seq++ {
		if seen[seq] != 1 {
			r.t.Fatalf("seq %d delivered %d time(s) across replay and streams, want exactly once (seen %v)", seq, seen[seq], seen)
		}
	}
	if len(seen) != 7 {
		r.t.Fatalf("delivered seqs = %v, want exactly 1..7", seen)
	}

	if err := sub2.Close(); err != nil {
		r.t.Fatalf("replacement subscription close: %v", err)
	}
	if err := sub3.Close(); err != nil {
		r.t.Fatalf("reconnected subscription close: %v", err)
	}
	if err := client.Close(); err != nil {
		r.t.Fatalf("HTTP client close: %v", err)
	}
}
