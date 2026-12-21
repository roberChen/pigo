// This file tests the client's reverse-request contract
// (spec-host-standard-interface §4.7, §7.1; TC-PERM-002, TC-PERM-003,
// TC-PERM-005): handler dispatch never runs on the read loop, the reply echoes
// the host's raw id verbatim, a handler's *WireError becomes an error response,
// and a missing, arity-broken or panicking handler fails closed — permission
// denied, ask refused — instead of turning silence into an approval.
package hostclient

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/hostapi"
)

// rawID renders a JSON-RPC id the way the host would put it on the wire.
func rawID(t *testing.T, id any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(id)
	if err != nil {
		t.Fatalf("marshal id: %v", err)
	}
	return raw
}

// TestRequestHandlerRunsOffTheReadLoop pins §4.7: a handler that blocks (an
// operator thinking about a permission prompt) must not stall responses or
// events on the same connection.
func TestRequestHandlerRunsOffTheReadLoop(t *testing.T) {
	h, dir := newScriptedHost(t)
	h.on("test.ping", func(c *scriptedConn, f frame) {
		c.respond(f, map[string]string{"pong": "yes"})
	})
	c := connectScripted(t, dir)

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	c.OnRequest(hostapi.MethodPermissionRequest, func(ctx context.Context, params json.RawMessage) (any, *hostapi.WireError) {
		entered <- struct{}{}
		<-release
		return PermissionResponse{Allow: true}, nil
	})

	conn := h.firstConn()
	conn.serverRequest(rawID(t, "srv-1"), hostapi.MethodPermissionRequest, hostapi.WirePermissionRequest{
		SessionID: "s1", RequestID: "r1", ToolName: "bash", Summary: "ls",
	})
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the permission handler never ran")
	}

	// While the handler is blocked: a response and an event still arrive.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var out map[string]string
	if err := c.CallInto(ctx, "test.ping", nil, &out); err != nil {
		t.Fatalf("test.ping while a handler was blocked: %v", err)
	}
	if out["pong"] != "yes" {
		t.Fatalf("ping result = %v", out)
	}
	got := make(chan hostapi.WireEvent, 1)
	c.OnEvent(func(ev hostapi.WireEvent) {
		select {
		case got <- ev:
		default:
		}
	})
	conn.pushEvent(hostapi.WireEvent{Type: hostapi.EventTypeNotice, SessionID: "s1", Epoch: "e1", Seq: 1, Data: json.RawMessage(`{"rev":1,"text":"hi"}`)})
	select {
	case ev := <-got:
		if ev.Type != hostapi.EventTypeNotice {
			t.Fatalf("event = %+v, want notice", ev)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("an event was stalled behind a blocked reverse-request handler")
	}

	// Answering the handler releases the reply, carrying the host's raw id.
	close(release)
	resp, ok := conn.awaitResponse(5 * time.Second)
	if !ok {
		t.Fatal("the client never answered the reverse request")
	}
	if got := strings.TrimSpace(string(resp.ID)); got != `"srv-1"` {
		t.Fatalf("response id = %s, want the host's raw id \"srv-1\"", got)
	}
	var perm PermissionResponse
	if err := json.Unmarshal(resp.Result, &perm); err != nil {
		t.Fatalf("decode permission reply %s: %v", resp.Result, err)
	}
	if !perm.Allow || perm.Always {
		t.Fatalf("permission reply = %+v, want allow once", perm)
	}
}

// TestRequestReplyEchoesTheRawIDVerbatim pins §4.1/§4.7: the response id is the
// host's id byte for byte, including a numeric id the client never mints.
func TestRequestReplyEchoesTheRawIDVerbatim(t *testing.T) {
	h, dir := newScriptedHost(t)
	c := connectScripted(t, dir)
	c.OnRequest(hostapi.MethodAskRequest, func(ctx context.Context, params json.RawMessage) (any, *hostapi.WireError) {
		return hostapi.WireAskResponse{Answers: []hostapi.WireAskAnswer{{Selected: []string{"A"}}}}, nil
	})
	conn := h.firstConn()

	for _, raw := range []string{`"srv-7"`, `7`, `"7"`} {
		conn.serverRequest(json.RawMessage(raw), hostapi.MethodAskRequest, hostapi.WireAskRequest{SessionID: "s1"})
		resp, ok := conn.awaitResponse(5 * time.Second)
		if !ok {
			t.Fatalf("no reply for server request id %s", raw)
		}
		if got := strings.TrimSpace(string(resp.ID)); got != raw {
			t.Fatalf("reply id = %s, want the host's raw id %s (echoed verbatim)", got, raw)
		}
		if resp.Error != nil {
			t.Fatalf("reply for %s carried an error: %+v", raw, resp.Error)
		}
		var ans hostapi.WireAskResponse
		if err := json.Unmarshal(resp.Result, &ans); err != nil {
			t.Fatalf("decode ask reply %s: %v", resp.Result, err)
		}
		if len(ans.Answers) != 1 || len(ans.Answers[0].Selected) != 1 || ans.Answers[0].Selected[0] != "A" {
			t.Fatalf("ask reply = %+v", ans)
		}
	}
}

// TestRequestHandlerWireErrorBecomesAnErrorResponse pins §4.7: a handler
// refusing a request returns a *WireError, and the client sends it as a JSON-RPC
// error response with no result member.
func TestRequestHandlerWireErrorBecomesAnErrorResponse(t *testing.T) {
	h, dir := newScriptedHost(t)
	c := connectScripted(t, dir)
	c.OnRequest("test.request", func(ctx context.Context, params json.RawMessage) (any, *hostapi.WireError) {
		return nil, hostapi.NewErrorData(hostapi.ErrCodeUnsupported, "nope", map[string]string{"why": "policy"})
	})
	conn := h.firstConn()
	conn.serverRequest(rawID(t, "srv-9"), "test.request", map[string]any{})
	resp, ok := conn.awaitResponse(5 * time.Second)
	if !ok {
		t.Fatal("no reply to the refused server request")
	}
	if resp.Error == nil {
		t.Fatalf("reply = %s, want an error object", resp.Result)
	}
	if resp.Error.Code != hostapi.ErrCodeUnsupported || resp.Error.Message != "nope" {
		t.Fatalf("error = %+v, want 1010/nope", resp.Error)
	}
	if string(resp.Error.Data) != `{"why":"policy"}` {
		t.Fatalf("error data = %s, want the handler's data intact", resp.Error.Data)
	}
	if len(resp.Result) > 0 {
		t.Fatalf("an error reply also carried a result: %s", resp.Result)
	}
	// The connection is still usable afterwards.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := c.Call(ctx, "test.anything", nil); err == nil {
		t.Fatal("test.anything unexpectedly succeeded")
	}
}

// TestRequestHandlerPanicIsRecoveredFailClosed pins §7.1: a panicking handler is
// recovered, answered fail-closed (permission denied, ask refused), and leaves
// the connection serving.
func TestRequestHandlerPanicIsRecoveredFailClosed(t *testing.T) {
	cases := []struct {
		name       string
		method     string
		wantResult func(t *testing.T, raw json.RawMessage)
		wantCode   int
	}{
		{
			name:   "permission-panic-denies",
			method: hostapi.MethodPermissionRequest,
			wantResult: func(t *testing.T, raw json.RawMessage) {
				var perm PermissionResponse
				if err := json.Unmarshal(raw, &perm); err != nil {
					t.Fatalf("decode %s: %v", raw, err)
				}
				if perm.Allow || perm.Always {
					t.Fatalf("panicking permission handler approved: %+v", perm)
				}
			},
		},
		{
			name:     "ask-panic-refuses",
			method:   hostapi.MethodAskRequest,
			wantCode: hostapi.ErrCodeUnsupported,
		},
		{
			name:     "unknown-method-panic-refuses",
			method:   "test.request",
			wantCode: hostapi.CodeMethodNotFound,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, dir := newScriptedHost(t)
			c := connectScripted(t, dir)
			c.OnRequest(tc.method, func(ctx context.Context, params json.RawMessage) (any, *hostapi.WireError) {
				panic("handler exploded")
			})
			conn := h.firstConn()
			conn.serverRequest(rawID(t, "srv-1"), tc.method, map[string]any{})
			resp, ok := conn.awaitResponse(5 * time.Second)
			if !ok {
				t.Fatal("no reply after a panicking handler: the request was left hanging")
			}
			if tc.wantCode != 0 {
				if resp.Error == nil || resp.Error.Code != tc.wantCode {
					t.Fatalf("reply = %+v / %s, want error code %d", resp.Error, resp.Result, tc.wantCode)
				}
				// Nothing about the panic value or stack crosses the wire.
				if strings.Contains(resp.Error.Message, "handler exploded") {
					t.Fatalf("the panic value leaked into the error message: %q", resp.Error.Message)
				}
				return
			}
			if resp.Error != nil {
				t.Fatalf("reply = %+v, want a result", resp.Error)
			}
			tc.wantResult(t, resp.Result)
		})
	}
}

// TestUnregisteredRequestFailsClosed pins §7.1's default: with no handler at
// all, a permission request is denied (a result, not a timeout), an ask is
// refused with an error, and an unknown server request is answered with an
// error — never silence.
func TestUnregisteredRequestFailsClosed(t *testing.T) {
	h, dir := newScriptedHost(t)
	c := connectScripted(t, dir)
	conn := h.firstConn()

	// permission.request → deny result.
	conn.serverRequest(rawID(t, "srv-p"), hostapi.MethodPermissionRequest, hostapi.WirePermissionRequest{ToolName: "bash"})
	resp, ok := conn.awaitResponse(5 * time.Second)
	if !ok {
		t.Fatal("an unregistered permission.request was left unanswered")
	}
	if resp.Error != nil {
		t.Fatalf("permission request answered with an error instead of a deny: %+v", resp.Error)
	}
	var perm PermissionResponse
	if err := json.Unmarshal(resp.Result, &perm); err != nil {
		t.Fatalf("decode deny %s: %v", resp.Result, err)
	}
	if perm.Allow || perm.Always {
		t.Fatalf("unregistered permission.request = %+v, want deny", perm)
	}

	// ask.request → error 1010.
	conn.serverRequest(rawID(t, "srv-a"), hostapi.MethodAskRequest, hostapi.WireAskRequest{SessionID: "s1"})
	resp, ok = conn.awaitResponse(5 * time.Second)
	if !ok {
		t.Fatal("an unregistered ask.request was left unanswered")
	}
	if resp.Error == nil || resp.Error.Code != hostapi.ErrCodeUnsupported {
		t.Fatalf("unregistered ask.request = %+v / %s, want -1010", resp.Error, resp.Result)
	}

	// an unknown server request → -32601, not silence.
	conn.serverRequest(rawID(t, "srv-u"), "tool.mystery", map[string]any{})
	resp, ok = conn.awaitResponse(5 * time.Second)
	if !ok {
		t.Fatal("an unknown server request was left unanswered (silence)")
	}
	if resp.Error == nil || resp.Error.Code != hostapi.CodeMethodNotFound {
		t.Fatalf("unknown server request = %+v / %s, want -32601", resp.Error, resp.Result)
	}
	if !strings.Contains(resp.Error.Message, "tool.mystery") {
		t.Fatalf("unknown server request message = %q, want it to name the method", resp.Error.Message)
	}

	// The connection is alive after all three fail-closed answers.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.CallInto(ctx, "test.anything", nil, nil); err == nil {
		t.Fatal("test.anything unexpectedly succeeded")
	} else {
		var werr *hostapi.WireError
		if !errors.As(err, &werr) || werr.Code != hostapi.CodeMethodNotFound {
			t.Fatalf("call after fail-closed answers = %v", err)
		}
	}
}

// TestOnRequestUnregisters pins the unregister contract: the function removes
// the handler (a second call is a no-op), a nil handler clears it, and the
// method falls back to the fail-closed answer.
func TestOnRequestUnregisters(t *testing.T) {
	h, dir := newScriptedHost(t)
	c := connectScripted(t, dir)
	conn := h.firstConn()

	calls := 0
	var mu sync.Mutex
	unregister := c.OnRequest(hostapi.MethodPermissionRequest, func(ctx context.Context, params json.RawMessage) (any, *hostapi.WireError) {
		mu.Lock()
		calls++
		mu.Unlock()
		return PermissionResponse{Allow: true}, nil
	})

	conn.serverRequest(rawID(t, "srv-1"), hostapi.MethodPermissionRequest, hostapi.WirePermissionRequest{ToolName: "bash"})
	resp, ok := conn.awaitResponse(5 * time.Second)
	if !ok {
		t.Fatal("no reply from the registered handler")
	}
	var perm PermissionResponse
	_ = json.Unmarshal(resp.Result, &perm)
	if !perm.Allow {
		t.Fatalf("registered handler reply = %+v, want allow", perm)
	}

	unregister()
	unregister() // idempotent: a second call must not panic or drop a newer handler
	conn.serverRequest(rawID(t, "srv-2"), hostapi.MethodPermissionRequest, hostapi.WirePermissionRequest{ToolName: "bash"})
	resp, ok = conn.awaitResponse(5 * time.Second)
	if !ok {
		t.Fatal("no reply after unregistering: the request was left hanging")
	}
	perm = PermissionResponse{}
	if err := json.Unmarshal(resp.Result, &perm); err != nil {
		t.Fatalf("decode fail-closed reply %s: %v", resp.Result, err)
	}
	if perm.Allow || perm.Always {
		t.Fatalf("after unregistering, permission.request = %+v, want deny", perm)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 1 {
		t.Fatalf("handler ran %d times, want exactly once (before unregistering)", calls)
	}

	// OnRequest with a nil handler clears the registration too.
	c.OnRequest(hostapi.MethodAskRequest, func(ctx context.Context, params json.RawMessage) (any, *hostapi.WireError) {
		return hostapi.WireAskResponse{}, nil
	})
	c.OnRequest(hostapi.MethodAskRequest, nil)
	conn.serverRequest(rawID(t, "srv-3"), hostapi.MethodAskRequest, hostapi.WireAskRequest{SessionID: "s1"})
	resp, ok = conn.awaitResponse(5 * time.Second)
	if !ok {
		t.Fatal("no reply after clearing the ask handler")
	}
	if resp.Error == nil || resp.Error.Code != hostapi.ErrCodeUnsupported {
		t.Fatalf("cleared ask handler = %+v / %s, want the fail-closed 1010", resp.Error, resp.Result)
	}
}

// TestRequestHandlerNilResultIsNull pins the reply encoding for a handler that
// returns nothing: the host gets an explicit `null` result, not a missing member
// masquerading as an error.
func TestRequestHandlerNilResultIsNull(t *testing.T) {
	h, dir := newScriptedHost(t)
	c := connectScripted(t, dir)
	c.OnRequest("test.request", func(ctx context.Context, params json.RawMessage) (any, *hostapi.WireError) {
		return nil, nil
	})
	conn := h.firstConn()
	conn.serverRequest(rawID(t, "srv-1"), "test.request", map[string]any{})
	resp, ok := conn.awaitResponse(5 * time.Second)
	if !ok {
		t.Fatal("no reply")
	}
	if resp.Error != nil {
		t.Fatalf("nil result became an error: %+v", resp.Error)
	}
	if strings.TrimSpace(string(resp.Result)) != "null" {
		t.Fatalf("result = %q, want null", resp.Result)
	}
}

// TestResponderLivesOnlyWhileTheConnectionDoes pins §4.7's fail-closed stop: a
// handler blocked when the connection ends is woken by its context, not stranded.
func TestRequestHandlerContextEndsWithTheConnection(t *testing.T) {
	h, dir := newScriptedHost(t)
	c := connectScripted(t, dir)
	ctxDone := make(chan struct{}, 1)
	entered := make(chan struct{}, 1)
	c.OnRequest(hostapi.MethodPermissionRequest, func(ctx context.Context, params json.RawMessage) (any, *hostapi.WireError) {
		entered <- struct{}{}
		<-ctx.Done()
		select {
		case ctxDone <- struct{}{}:
		default:
		}
		return PermissionResponse{}, nil
	})
	conn := h.firstConn()
	conn.serverRequest(rawID(t, "srv-1"), hostapi.MethodPermissionRequest, hostapi.WirePermissionRequest{ToolName: "bash"})
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the handler never ran")
	}
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-ctxDone:
	case <-time.After(5 * time.Second):
		t.Fatal("the blocked handler's context did not end with the connection")
	}
}
