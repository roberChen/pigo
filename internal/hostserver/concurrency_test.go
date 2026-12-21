// This file tests the transport's concurrency contract
// (spec-host-standard-interface §4.1, §4.3, §5.1, §6.4; TC-SOCK-004,
// TC-CONC-011, TC-CONC-015, TC-CONC-018, TC-LIFE-006): one connection runs each
// request on its own goroutine, so a long RPC never stalls a state read or a
// cancel, responses are correlated by id and never by order, the answer to a
// reverse request does not wait behind other work, a panicking host method is
// recovered into -32603, and a connection's goroutines all go away when it
// closes.
package hostserver

import (
	"encoding/json"
	goruntime "runtime"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/hostapi"
)

// TestLongRunningRequestDoesNotBlockOtherRequestsOnTheConnection pins
// TC-SOCK-004/TC-CONC-011: while session.compact is parked inside the host,
// session.state and session.cancel on the same connection answer immediately,
// and their responses arrive before the parked request's response — so a client
// must correlate by id, never by arrival order (§4.1).
func TestLongRunningRequestDoesNotBlockOtherRequestsOnTheConnection(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	gate := make(chan struct{})
	entered := make(chan struct{}, 1)
	factory := &testFactory{compactGate: gate, compactEntered: entered}
	srv := serveHost(t, Config{
		Dir:         t.TempDir(),
		Factory:     factory,
		SessionsDir: t.TempDir(),
		StartupCwd:  t.TempDir(),
		Build:       "test",
	})
	c := dialHost(t, srv.Socket())
	c.hello(tokenOf(t, srv.Dir()))
	create := resultOf(t, c.call("c-1", hostapi.MethodSessionCreate, map[string]any{"cwd": srv.cfg.StartupCwd}))
	sessionID, _ := create["session"].(map[string]any)["id"].(string)

	// The long request: parked in the host until the gate opens.
	c.send(hostapi.NewRequest("c-2", hostapi.MethodSessionCompact, mustRaw(map[string]any{"sessionId": sessionID})))
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("session.compact never reached the host")
	}

	// Two more requests on the same connection while it is parked.
	c.send(hostapi.NewRequest("c-3", hostapi.MethodSessionState, mustRaw(map[string]any{"sessionId": sessionID})))
	c.send(hostapi.NewRequest("c-4", hostapi.MethodSessionCancel, mustRaw(map[string]any{"sessionId": sessionID})))

	got := map[string]map[string]any{}
	deadline := time.Now().Add(10 * time.Second)
	for len(got) < 2 {
		msg, err := c.read(time.Until(deadline))
		if err != nil {
			t.Fatalf("waiting for the concurrent answers: %v (got %v)", err, keysOf(got))
		}
		id, _ := msg["id"].(string)
		if id == "c-2" {
			t.Fatal("the parked session.compact answered before it was released")
		}
		if id == "" {
			continue // an event notification
		}
		got[id] = msg
	}
	if _, ok := got["c-3"]; !ok {
		t.Fatalf("no session.state answer while compact was parked (got %v)", keysOf(got))
	}
	if e := got["c-3"]["error"]; e != nil {
		t.Fatalf("session.state while compact was parked = %v", e)
	}
	if _, ok := got["c-4"]; !ok {
		t.Fatalf("no session.cancel answer while compact was parked (got %v)", keysOf(got))
	}
	if e, bad := got["c-4"]["error"]; bad && e != nil && errorCode(t, got["c-4"]) == hostapi.CodeMethodNotFound {
		t.Fatalf("session.cancel is not dispatchable: %v", e)
	}

	// Releasing the gate answers the parked request, still correlated by its id.
	close(gate)
	resp, _ := c.await("c-2", 10*time.Second)
	if e, bad := resp["error"]; bad && e != nil {
		t.Fatalf("session.compact after release = %v", e)
	}
}

// keysOf lists the ids collected so far, for failure messages.
func keysOf(m map[string]map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// TestReverseRequestAnswerDoesNotWaitForOtherRequests pins TC-CONC-011 and
// TC-CONC-018 from the transport side: a prompt parked in the approver leaves the
// connection free to serve session.state, and answering the reverse request on
// the same connection unblocks the prompt.
func TestReverseRequestAnswerDoesNotWaitForOtherRequests(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	factory := &testFactory{askPermission: true}
	srv := serveHost(t, Config{
		Dir:         t.TempDir(),
		Factory:     factory,
		SessionsDir: t.TempDir(),
		StartupCwd:  t.TempDir(),
		Build:       "test",
	})
	c := dialHost(t, srv.Socket())
	c.hello(tokenOf(t, srv.Dir()))
	create := resultOf(t, c.call("c-1", hostapi.MethodSessionCreate, map[string]any{"cwd": srv.cfg.StartupCwd}))
	sessionID, _ := create["session"].(map[string]any)["id"].(string)

	c.send(hostapi.NewRequest("c-2", hostapi.MethodSessionPrompt, mustRaw(map[string]any{
		"sessionId": sessionID, "text": "please", "clientPromptID": "p-1",
	})))

	// The reverse request arrives with a srv- id; answer it only after proving
	// the connection still serves a state read while the prompt is parked.
	var reqID string
	deadline := time.Now().Add(10 * time.Second)
	for reqID == "" {
		msg, err := c.read(time.Until(deadline))
		if err != nil {
			t.Fatalf("waiting for permission.request: %v", err)
		}
		if msg["method"] == hostapi.MethodPermissionRequest {
			reqID, _ = msg["id"].(string)
		}
	}

	c.send(hostapi.NewRequest("c-3", hostapi.MethodSessionState, mustRaw(map[string]any{"sessionId": sessionID})))
	stateResp, _ := c.await("c-3", 10*time.Second)
	if e := stateResp["error"]; e != nil {
		t.Fatalf("session.state while the permission request was pending = %v", e)
	}

	// Now answer: the parked prompt finishes and the approver got the allow.
	c.send(map[string]any{
		"jsonrpc": hostapi.JSONRPCVersion,
		"id":      reqID,
		"result":  hostapi.WirePermissionResponse{Allow: true, Always: false},
	})
	promptResp, _ := c.await("c-2", 10*time.Second)
	resultOf(t, promptResp)
	host := factory.at(0)
	host.mu.Lock()
	decision, derr := host.decision, host.decisionErr
	host.mu.Unlock()
	if derr != nil || !decision.Allow {
		t.Fatalf("approver decision = %+v (err %v), want allow", decision, derr)
	}
}

// TestConcurrentRequestsCorrelateByIDOnly pins the §4.1 correlation rule at the
// wire: N requests sent back to back each get exactly one response carrying
// their own id, whatever order they are answered in.
func TestConcurrentRequestsCorrelateByIDOnly(t *testing.T) {
	srv, dir, socket := startHost(t, testHostOpts{})
	c := dialHost(t, socket)
	c.hello(tokenOf(t, dir))
	create := resultOf(t, c.call("c-root", hostapi.MethodSessionCreate, map[string]any{"cwd": srv.cfg.StartupCwd}))
	sessionID, _ := create["session"].(map[string]any)["id"].(string)

	const n = 12
	for i := 0; i < n; i++ {
		c.send(hostapi.NewRequest(idOf(i), hostapi.MethodSessionState, mustRaw(map[string]any{"sessionId": sessionID})))
	}
	seen := map[string]int{}
	deadline := time.Now().Add(15 * time.Second)
	for len(seen) < n {
		msg, err := c.read(time.Until(deadline))
		if err != nil {
			t.Fatalf("waiting for %d responses: %v (got %d)", n, err, len(seen))
		}
		if _, ok := msg["id"]; !ok {
			continue // an event notification
		}
		id, _ := msg["id"].(string)
		if e := msg["error"]; e != nil {
			t.Fatalf("response %s failed: %v", id, e)
		}
		seen[id]++
	}
	for i := 0; i < n; i++ {
		if seen[idOf(i)] != 1 {
			t.Fatalf("id %s received %d responses, want exactly 1", idOf(i), seen[idOf(i)])
		}
	}
}

// idOf names the i-th concurrent request. The ids are deliberately not in
// lexicographic order so that matching by sort order would not accidentally work.
func idOf(i int) string {
	return "req-" + string(rune('z'-i))
}

// TestGoroutinesReturnToBaselineAcrossConnectionRounds pins TC-CONC-015 at the
// socket: repeated open → hello → create/subscribe → prompt → close rounds leave
// no goroutines behind. The first round warms up one-off runtime goroutines.
func TestGoroutinesReturnToBaselineAcrossConnectionRounds(t *testing.T) {
	_, dir, socket := startHost(t, testHostOpts{})
	token := tokenOf(t, dir)

	round := func(i int) {
		c := dialHost(t, socket)
		c.hello(token)
		create := resultOf(t, c.call("c-1", hostapi.MethodSessionCreate, map[string]any{"cwd": t.TempDir()}))
		id, _ := create["session"].(map[string]any)["id"].(string)
		c.send(hostapi.NewRequest("c-2", hostapi.MethodSessionPrompt, mustRaw(map[string]any{
			"sessionId": id, "text": "hi", "clientPromptID": "p",
		})))
		// The prompt's response and its done frame may arrive in either order: the
		// response is written to the outbound queue while the events go through the
		// session's subscription, so read until both were seen.
		answered, done := false, false
		deadline := time.Now().Add(10 * time.Second)
		for !answered || !done {
			msg, err := c.read(time.Until(deadline))
			if err != nil {
				t.Fatalf("round %d: waiting for the prompt answer and done frame: %v (answered=%v done=%v)", i, err, answered, done)
			}
			if msg["id"] == "c-2" {
				if e := msg["error"]; e != nil {
					t.Fatalf("round %d prompt failed: %v", i, e)
				}
				answered = true
				continue
			}
			ev, isEvent := wireEvent(t, msg)
			if isEvent && ev.Type == hostapi.EventTypeDone && ev.SessionID == id {
				done = true
			}
		}
		resultOf(t, c.call("c-3", hostapi.MethodSessionClose, map[string]any{"sessionId": id}))
		_ = c.nc.Close()
	}

	round(0)
	// Let the first connection's teardown finish before taking the baseline.
	time.Sleep(100 * time.Millisecond)
	baseline := goruntime.NumGoroutine()

	for i := 1; i <= 6; i++ {
		round(i)
	}

	deadline := time.Now().Add(10 * time.Second)
	for {
		n := goruntime.NumGoroutine()
		if n <= baseline+4 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("goroutines = %d after 6 connection rounds, baseline %d (leak)", n, baseline)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestRequestDuringShutdownIsRefused pins §6.4 step 1: once shutdown began the
// transport answers ERR_CLOSED rather than starting new work.
//
// The down flag is raised directly instead of racing a real shutdown: a real
// shutdown closes the sockets as soon as the queued frames flushed (microseconds
// after the flag), so a client would more often see a closed socket than the
// answer the contract specifies. The other half of §6.4 — the server.shutdown
// frame and the socket teardown — is asserted by the shutdown tests.
func TestRequestDuringShutdownIsRefused(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	factory := &testFactory{}
	srv := serveHost(t, Config{
		Dir:         t.TempDir(),
		Factory:     factory,
		SessionsDir: t.TempDir(),
		StartupCwd:  t.TempDir(),
		Build:       "test",
	})
	c := dialHost(t, srv.Socket())
	c.hello(tokenOf(t, srv.Dir()))
	create := resultOf(t, c.call("c-1", hostapi.MethodSessionCreate, map[string]any{"cwd": srv.cfg.StartupCwd}))
	sessionID, _ := create["session"].(map[string]any)["id"].(string)

	// shutdown began: the transport is down but the socket is still open.
	srv.down.Store(true)

	// Nothing new may start: every method except the lease-free ones answers
	// ERR_CLOSED, and the answer carries no result.
	resp := c.call("c-3", hostapi.MethodSessionCreate, map[string]any{"cwd": srv.cfg.StartupCwd})
	if code := errorCode(t, resp); code != hostapi.ErrCodeClosed {
		t.Fatalf("session.create during shutdown code = %d, want %d", code, hostapi.ErrCodeClosed)
	}
	if _, has := resp["result"]; has {
		t.Fatalf("a refused request carried a result: %v", resp)
	}
	if resp := c.call("c-4", hostapi.MethodSessionPrompt, map[string]any{
		"sessionId": sessionID, "text": "late", "clientPromptID": "p-1",
	}); errorCode(t, resp) != hostapi.ErrCodeClosed {
		t.Fatalf("session.prompt during shutdown = %v, want ERR_CLOSED", resp["error"])
	}
	// The session was not touched: it is still owned and readable after the host
	// comes back down was a lie the transport refused to act on.
	if e := c.call("c-5", hostapi.MethodSessionState, map[string]any{"sessionId": sessionID})["error"]; e == nil {
		t.Fatal("session.state succeeded while the host was down")
	}
}

// TestPanickingHandlerAnswersInternalErrorAndKeepsTheHostAlive pins TC-LIFE-006
// at the transport: a host method that panics is recovered in the connection's
// request goroutine, the caller gets -32603 with the generic message (no panic
// value, no stack, no data), the connection stays usable and other connections
// are unaffected.
func TestPanickingHandlerAnswersInternalErrorAndKeepsTheHostAlive(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	factory := &testFactory{panicMethod: "compact"}
	srv := serveHost(t, Config{
		Dir:         t.TempDir(),
		Factory:     factory,
		SessionsDir: t.TempDir(),
		StartupCwd:  t.TempDir(),
		Build:       "test",
	})
	token := tokenOf(t, srv.Dir())

	c := dialHost(t, srv.Socket())
	c.hello(token)
	create := resultOf(t, c.call("c-1", hostapi.MethodSessionCreate, map[string]any{"cwd": srv.cfg.StartupCwd}))
	sessionID, _ := create["session"].(map[string]any)["id"].(string)

	resp := c.call("c-2", hostapi.MethodSessionCompact, map[string]any{"sessionId": sessionID})
	if code := errorCode(t, resp); code != hostapi.CodeInternal {
		t.Fatalf("panicking method code = %d, want %d", code, hostapi.CodeInternal)
	}
	errObj, _ := resp["error"].(map[string]any)
	msg, _ := errObj["message"].(string)
	if msg != hostapi.GenericInternalMessage {
		t.Fatalf("panicking method message = %q, want the generic %q (no panic value or stack on the wire)", msg, hostapi.GenericInternalMessage)
	}
	if data, has := errObj["data"]; has && data != nil {
		t.Fatalf("panicking method leaked data: %v", data)
	}

	// The connection is still usable and the host still serves other clients.
	resultOf(t, c.call("c-3", hostapi.MethodSessionState, map[string]any{"sessionId": sessionID}))
	c2 := dialHost(t, srv.Socket())
	c2.hello(token)
	if status := resultOf(t, c2.call("c-4", hostapi.MethodHostStatus, nil)); status["pid"] == nil {
		t.Fatalf("host.status from a second connection after the panic = %v", status)
	}
}

// TestPanickingSubmitIsRecoveredToo pins the same recovery on the prompt path: a
// panicking Submit answers -32603 and leaves the session's state readable.
func TestPanickingSubmitIsRecoveredToo(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	factory := &testFactory{panicMethod: "submit"}
	srv := serveHost(t, Config{
		Dir:         t.TempDir(),
		Factory:     factory,
		SessionsDir: t.TempDir(),
		StartupCwd:  t.TempDir(),
		Build:       "test",
	})
	c := dialHost(t, srv.Socket())
	c.hello(tokenOf(t, srv.Dir()))
	create := resultOf(t, c.call("c-1", hostapi.MethodSessionCreate, map[string]any{"cwd": srv.cfg.StartupCwd}))
	sessionID, _ := create["session"].(map[string]any)["id"].(string)

	resp := c.call("c-2", hostapi.MethodSessionPrompt, map[string]any{
		"sessionId": sessionID, "text": "boom", "clientPromptID": "p-1",
	})
	if code := errorCode(t, resp); code != hostapi.CodeInternal {
		t.Fatalf("panicking prompt code = %d, want %d", code, hostapi.CodeInternal)
	}
	if e := c.call("c-3", hostapi.MethodSessionState, map[string]any{"sessionId": sessionID})["error"]; e != nil {
		t.Fatalf("session.state after a panicking prompt = %v", e)
	}
	// A second prompt with a fresh idempotency key is still dispatched and still
	// answers with the recovered internal error: the panic did not wedge the
	// session's request path, and it did not poison the idempotency cache.
	var params json.RawMessage = mustRaw(map[string]any{
		"sessionId": sessionID, "text": "again", "clientPromptID": "p-2",
	})
	if code := errorCode(t, c.call("c-4", hostapi.MethodSessionPrompt, params)); code != hostapi.CodeInternal {
		t.Fatalf("second panicking prompt code = %d, want %d", code, hostapi.CodeInternal)
	}
}

// TestBatchIsolatesPanickingItemAndKeepsTheRest pins the batch panic contract
// (F13, §4.1, TC-LIFE-006): a batch runs on one goroutine for ordering, so a
// panicking method must be recovered per item — it answers -32603 with the
// generic message for its own id, the remaining items still run, the response is
// one ordered array, and the connection stays usable afterwards.
func TestBatchIsolatesPanickingItemAndKeepsTheRest(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	factory := &testFactory{panicMethod: "compact"}
	srv := serveHost(t, Config{
		Dir:         t.TempDir(),
		Factory:     factory,
		SessionsDir: t.TempDir(),
		StartupCwd:  t.TempDir(),
		Build:       "test",
	})
	c := dialHost(t, srv.Socket())
	c.hello(tokenOf(t, srv.Dir()))
	create := resultOf(t, c.call("c-1", hostapi.MethodSessionCreate, map[string]any{"cwd": srv.cfg.StartupCwd}))
	sessionID, _ := create["session"].(map[string]any)["id"].(string)

	// Item 1 panics inside the host; item 2 is an ordinary state read.
	batch := []hostapi.Request{
		hostapi.NewRequest("b-1", hostapi.MethodSessionCompact, mustRaw(map[string]any{"sessionId": sessionID})),
		hostapi.NewRequest("b-2", hostapi.MethodSessionState, mustRaw(map[string]any{"sessionId": sessionID})),
	}
	c.send(batch)

	// Skip any notification frame that happens to interleave: the batch answer
	// is the array line.
	deadline := time.Now().Add(10 * time.Second)
	var raw any
	for {
		v, err := c.readValue(time.Until(deadline))
		if err != nil {
			t.Fatalf("waiting for the batch answer: %v", err)
		}
		if arr, ok := v.([]any); ok {
			raw = arr
			break
		}
	}
	items, ok := raw.([]any)
	if !ok {
		t.Fatalf("batch answer = %T %v, want an array", raw, raw)
	}
	if len(items) != 2 {
		t.Fatalf("batch answer has %d item(s), want 2: %v", len(items), items)
	}

	first, ok := items[0].(map[string]any)
	if !ok {
		t.Fatalf("batch item 0 = %T %v, want an object", items[0], items[0])
	}
	if first["id"] != "b-1" {
		t.Fatalf("batch item 0 id = %v, want %q echoed verbatim", first["id"], "b-1")
	}
	errObj, ok := first["error"].(map[string]any)
	if !ok {
		t.Fatalf("batch item 0 has no error object: %v", first)
	}
	if code, _ := errObj["code"].(float64); int(code) != hostapi.CodeInternal {
		t.Fatalf("panicking item code = %v, want %d", errObj["code"], hostapi.CodeInternal)
	}
	if errObj["message"] != hostapi.GenericInternalMessage {
		t.Fatalf("panicking item message = %v, want the generic %q", errObj["message"], hostapi.GenericInternalMessage)
	}
	if data, has := errObj["data"]; has && data != nil {
		t.Fatalf("panicking item leaked data: %v", data)
	}

	second, ok := items[1].(map[string]any)
	if !ok {
		t.Fatalf("batch item 1 = %T %v, want an object", items[1], items[1])
	}
	if second["id"] != "b-2" {
		t.Fatalf("batch item 1 id = %v, want %q echoed verbatim", second["id"], "b-2")
	}
	if e, has := second["error"]; has && e != nil {
		t.Fatalf("second batch item failed although the first only panicked: %v", e)
	}
	res, ok := second["result"].(map[string]any)
	if !ok {
		t.Fatalf("batch item 1 has no result object: %v", second)
	}
	if _, ok := res["snapshot"]; !ok {
		t.Fatalf("batch item 1 result is not a wire state: %v", res)
	}

	// The connection survived the recovered panic.
	if e := c.call("c-2", hostapi.MethodSessionState, map[string]any{"sessionId": sessionID})["error"]; e != nil {
		t.Fatalf("session.state after the panicking batch item = %v", e)
	}
}
