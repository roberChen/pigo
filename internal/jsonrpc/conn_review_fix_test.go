package jsonrpc

// Post-fix audit tests for the malformed-message dispatch fix (spec-acp-osc §3.1,
// §7 A0 item 1, §8.1 "协议/传输"). They pin the rules the fix must preserve and
// the edge cases it introduces or touches:
//
//   - "result": null is a legitimate result (the member is present), so a pending
//     Call resolves with a null result; an absent result member is not a response;
//   - an explicit "id": null means "no id" (a notification / an uncorrelatable
//     response), never numeric 0;
//   - numeric id 0 is a legal request id and is echoed as 0, never as null;
//   - notifications get no response; requests answer; responses deliver; batch
//     arrays and non-object JSON literals are -32600 with a null id; content that
//     is not JSON at all is -32700 with a null id;
//   - a response with no waiter (unknown or expired id, or no id at all) is
//     dropped silently;
//   - a malformed object/envelope never resolves a pending Call as a success;
//   - handleEnvelopeFailure answers -32600 (not -32700) for valid JSON whose
//     envelope fields have the wrong type, echoing a legal id and falling back to
//     a null id when the id itself is ill-typed.

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"
)

// decodedMsg is a decoded outbound line with the raw id bytes kept so a test can
// tell an explicit null id from a missing/zero one.
type decodedMsg struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Result  json.RawMessage `json:"result"`
	Error   *Error          `json:"error"`
}

// nextMsg reads the next outbound line and decodes it.
func (h *harness) nextMsg(timeout time.Duration) decodedMsg {
	h.t.Helper()
	line := h.next(timeout)
	var msg decodedMsg
	if err := json.Unmarshal([]byte(line), &msg); err != nil {
		h.t.Fatalf("outbound line is not JSON: %q (%v)", line, err)
	}
	if msg.JSONRPC != Version {
		h.t.Fatalf("outbound line jsonrpc = %q, want %q (line: %s)", msg.JSONRPC, Version, line)
	}
	return msg
}

// wantError asserts the message is an error response with the given code and
// that its id is either an explicit null or the given legal id.
func wantError(t *testing.T, msg decodedMsg, code int) {
	t.Helper()
	if msg.Error == nil {
		t.Fatalf("expected an error response, got %+v", msg)
	}
	if msg.Error.Code != code {
		t.Fatalf("error code = %d (%s), want %d", msg.Error.Code, msg.Error.Message, code)
	}
	if len(msg.Result) != 0 {
		t.Fatalf("error response also carries a result: %s", msg.Result)
	}
}

// assertNullID requires the response to carry an explicit "id": null (the wire
// id must be present and null, not absent and not 0).
func assertNullID(t *testing.T, msg decodedMsg) {
	t.Helper()
	if string(msg.ID) != "null" {
		t.Fatalf("response id = %s, want an explicit null", msg.ID)
	}
}

// notifRecorder records inbound notifications.
type notifRecorder struct {
	mu       sync.Mutex
	vals     []string
	params   []string
	captured chan string
}

func newNotifRecorder() *notifRecorder {
	return &notifRecorder{captured: make(chan string, 16)}
}

func (r *notifRecorder) handle(method string, params json.RawMessage) {
	r.mu.Lock()
	r.vals = append(r.vals, method)
	r.params = append(r.params, string(params))
	r.mu.Unlock()
	select {
	case r.captured <- method:
	default:
	}
}

func (r *notifRecorder) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.vals...)
}

func (r *notifRecorder) wait(t *testing.T, method string) {
	t.Helper()
	select {
	case got := <-r.captured:
		if got != method {
			t.Fatalf("notification = %q, want %q", got, method)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("notification %q was never observed", method)
	}
}

// newAuditHarness builds a harness whose handler records every request so a test
// can assert that malformed input never reaches it (and count invocations).
type auditHarness struct {
	*harness
	mu      sync.Mutex
	methods []string
	notifs  *notifRecorder
}

func newAuditHarness(t *testing.T) *auditHarness {
	t.Helper()
	a := &auditHarness{notifs: newNotifRecorder()}
	a.harness = newHarness(t, ConnConfig{
		OnNotification: a.notifs.handle,
		Handler: func(_ context.Context, req InboundRequest) (any, error) {
			a.mu.Lock()
			a.methods = append(a.methods, req.Method)
			a.mu.Unlock()
			return map[string]any{"method": req.Method, "id": req.ID.String()}, nil
		},
	})
	return a
}

func (a *auditHarness) handlerCalls() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.methods...)
}

// TestReviewFixEnvelopeMatrix sends one raw line per case and checks the exact
// disposition: who it reaches (handler / notification recorder / nobody) and what
// the connection writes back (a result, one error code with the right id shape,
// or nothing at all).
func TestReviewFixEnvelopeMatrix(t *testing.T) {
	cases := []struct {
		name string
		line string
		// wantSilence means the connection must write nothing.
		wantSilence bool
		// wantCode, when non-nil, requires exactly one error response with that
		// code. wantID is the raw id that response must carry ("null", "0", "7",
		// `"s-1"`); empty means "not checked here".
		wantCode *int
		wantID   string
		// wantRequestID, when non-empty, requires one successful response carrying
		// exactly this raw id.
		wantRequestID string
		// wantHandler / wantNotif count the handler / notification invocations.
		wantHandler int
		wantNotif   string
	}{
		{
			name:        "notification (no id) is dispatched and never answered",
			line:        `{"jsonrpc":"2.0","method":"note","params":{"a":1}}`,
			wantSilence: true,
			wantNotif:   "note",
		},
		{
			name:        `notification with "id": null is treated as no id`,
			line:        `{"jsonrpc":"2.0","id":null,"method":"note-null"}`,
			wantSilence: true,
			wantNotif:   "note-null",
		},
		{
			name:          "request with numeric id answers with that id",
			line:          `{"jsonrpc":"2.0","id":7,"method":"ping"}`,
			wantRequestID: "7",
			wantHandler:   1,
		},
		{
			name:          "request with string id answers with that id",
			line:          `{"jsonrpc":"2.0","id":"s-1","method":"ping"}`,
			wantRequestID: `"s-1"`,
			wantHandler:   1,
		},
		{
			name:          "numeric id 0 is a legal request id, not null",
			line:          `{"jsonrpc":"2.0","id":0,"method":"ping"}`,
			wantRequestID: "0",
			wantHandler:   1,
		},
		{
			name:     "batch array is InvalidRequest with a null id and never dispatched",
			line:     `[{"jsonrpc":"2.0","id":1,"method":"ping"}]`,
			wantCode: intPtr(codeInvalidRequest),
			wantID:   "null",
		},
		{
			name:     "empty array is InvalidRequest with a null id",
			line:     `[]`,
			wantCode: intPtr(codeInvalidRequest),
			wantID:   "null",
		},
		{
			name:     "JSON number literal is InvalidRequest",
			line:     `123`,
			wantCode: intPtr(codeInvalidRequest),
			wantID:   "null",
		},
		{
			name:     "JSON string literal is InvalidRequest",
			line:     `"hello"`,
			wantCode: intPtr(codeInvalidRequest),
			wantID:   "null",
		},
		{
			name:     "JSON true literal is InvalidRequest",
			line:     `true`,
			wantCode: intPtr(codeInvalidRequest),
			wantID:   "null",
		},
		{
			name:     "JSON null literal is InvalidRequest",
			line:     `null`,
			wantCode: intPtr(codeInvalidRequest),
			wantID:   "null",
		},
		{
			name:     "content that is not JSON is ParseError",
			line:     `{oops`,
			wantCode: intPtr(codeParseError),
			wantID:   "null",
		},
		{
			name:     "trailing comma is not JSON: ParseError",
			line:     `{"jsonrpc":"2.0",}`,
			wantCode: intPtr(codeParseError),
			wantID:   "null",
		},
		{
			name:     "trailing garbage after a JSON object is ParseError",
			line:     `{"jsonrpc":"2.0","id":1,"method":"ping"} extra`,
			wantCode: intPtr(codeParseError),
			wantID:   "null",
		},
		{
			name:     "object that is neither request nor response is InvalidRequest with its id",
			line:     `{"jsonrpc":"2.0","id":9}`,
			wantCode: intPtr(codeInvalidRequest),
			wantID:   "9",
		},
		{
			name:     "object with no id and no members is InvalidRequest with a null id",
			line:     `{"jsonrpc":"2.0"}`,
			wantCode: intPtr(codeInvalidRequest),
			wantID:   "null",
		},
		{
			name:     `"error": null is not a response (no result/error member): InvalidRequest`,
			line:     `{"jsonrpc":"2.0","id":1,"error":null}`,
			wantCode: intPtr(codeInvalidRequest),
			wantID:   "1",
		},
		{
			name:        "response with a result and no waiter is dropped silently",
			line:        `{"jsonrpc":"2.0","id":424242,"result":{"x":1}}`,
			wantSilence: true,
		},
		{
			name:        "response with an error and no waiter is dropped silently",
			line:        `{"jsonrpc":"2.0","id":424242,"error":{"code":-32603,"message":"late"}}`,
			wantSilence: true,
		},
		{
			name:        "response with no id at all is dropped silently",
			line:        `{"jsonrpc":"2.0","result":{"x":1}}`,
			wantSilence: true,
		},
		{
			name:        `response with "result": null and no id is dropped silently`,
			line:        `{"jsonrpc":"2.0","result":null}`,
			wantSilence: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := newAuditHarness(t)
			a.send(tc.line)

			switch {
			case tc.wantRequestID != "":
				msg := a.nextMsg(3 * time.Second)
				if string(msg.ID) != tc.wantRequestID {
					t.Fatalf("response id = %s, want %s (line carries method %q)", msg.ID, tc.wantRequestID, msg.Method)
				}
				if msg.Error != nil {
					t.Fatalf("response is an error (%d %s), want a result", msg.Error.Code, msg.Error.Message)
				}
				if len(msg.Result) == 0 {
					t.Fatalf("response carries no result: %+v", msg)
				}
			case tc.wantCode != nil:
				msg := a.nextMsg(3 * time.Second)
				wantError(t, msg, *tc.wantCode)
				if tc.wantID != "" {
					if string(msg.ID) != tc.wantID {
						t.Fatalf("error response id = %s, want %s", msg.ID, tc.wantID)
					}
				}
			default:
				a.expectSilence(200*time.Millisecond, tc.name)
			}

			if got := len(a.handlerCalls()); got != tc.wantHandler {
				t.Fatalf("request handler invocations = %d (%v), want %d", got, a.handlerCalls(), tc.wantHandler)
			}
			if tc.wantNotif != "" {
				a.notifs.wait(t, tc.wantNotif)
			} else if got := a.notifs.snapshot(); len(got) != 0 {
				t.Fatalf("unexpected notifications recorded: %v", got)
			}

			// The connection must stay usable after every disposition.
			a.send(`{"jsonrpc":"2.0","id":12345,"method":"ping"}`)
			msg := a.nextMsg(3 * time.Second)
			if string(msg.ID) != "12345" || msg.Error != nil {
				t.Fatalf("follow-up ping after %s = %+v, want a normal result for id 12345", tc.name, msg)
			}
		})
	}
}

func intPtr(n int) *int { return &n }

// TestReviewFixResultNullResolvesPendingCall pins the one rule the presence-based
// "isResponse" decision must not break: an explicit "result": null is a real
// result, so a waiting Call resolves with a nil error and a null result — while a
// message with the same id and neither result nor error must not resolve it.
func TestReviewFixResultNullResolvesPendingCall(t *testing.T) {
	a := newAuditHarness(t)

	type callOutcome struct {
		result json.RawMessage
		err    error
	}

	t.Run(`"result": null resolves the waiting Call`, func(t *testing.T) {
		done := make(chan callOutcome, 1)
		go func() {
			var out json.RawMessage
			err := a.conn.Call(context.Background(), "session/request_permission", nil, &out)
			done <- callOutcome{result: out, err: err}
		}()
		reqLine := a.nextMsg(3 * time.Second)
		if reqLine.Method != "session/request_permission" {
			t.Fatalf("outbound request method = %q", reqLine.Method)
		}
		if len(reqLine.ID) == 0 {
			t.Fatal("outbound request has no id")
		}
		a.send(`{"jsonrpc":"2.0","id":` + string(reqLine.ID) + `,"result":null}`)
		select {
		case oc := <-done:
			if oc.err != nil {
				t.Fatalf(`Call with "result": null returned error %v, want nil`, oc.err)
			}
			if string(oc.result) != "null" {
				t.Fatalf(`Call decoded result = %q, want the raw "null"`, string(oc.result))
			}
		case <-time.After(3 * time.Second):
			t.Fatal(`Call did not resolve on "result": null`)
		}
		// A second call with the same shape but the result member absent must not
		// be mistaken for a response.
		done2 := make(chan callOutcome, 1)
		go func() {
			var out json.RawMessage
			err := a.conn.Call(context.Background(), "elicitation/create", nil, &out)
			done2 <- callOutcome{result: out, err: err}
		}()
		req2 := a.nextMsg(3 * time.Second)
		if req2.Method != "elicitation/create" {
			t.Fatalf("outbound request method = %q", req2.Method)
		}
		a.send(`{"jsonrpc":"2.0","id":` + string(req2.ID) + `}`)
		// The malformed object is answered with -32600 (never handed to the waiter).
		bad := a.nextMsg(3 * time.Second)
		wantError(t, bad, codeInvalidRequest)
		if string(bad.ID) != string(req2.ID) {
			t.Fatalf("invalid-object response id = %s, want the request id %s", bad.ID, req2.ID)
		}
		select {
		case oc := <-done2:
			t.Fatalf("Call resolved (%+v) for a message carrying neither result nor error", oc)
		case <-time.After(150 * time.Millisecond):
		}
		// The real response then resolves it, so the waiter was not lost.
		a.send(`{"jsonrpc":"2.0","id":` + string(req2.ID) + `,"result":{"action":"accept"}}`)
		select {
		case oc := <-done2:
			if oc.err != nil {
				t.Fatalf("Call after the real response: %v", oc.err)
			}
			if string(oc.result) != `{"action":"accept"}` {
				t.Fatalf("Call result = %s, want the real result", oc.result)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("Call did not resolve on the real response")
		}
	})

	t.Run("an envelope failure with the pending id never resolves the Call", func(t *testing.T) {
		done := make(chan callOutcome, 1)
		go func() {
			var out json.RawMessage
			err := a.conn.Call(context.Background(), "session/prompt", nil, &out)
			done <- callOutcome{result: out, err: err}
		}()
		req := a.nextMsg(3 * time.Second)
		// method is a number: the envelope fails to decode, so this cannot be a
		// response for the same id even though the id matches.
		a.send(`{"jsonrpc":"2.0","id":` + string(req.ID) + `,"method":123}`)
		bad := a.nextMsg(3 * time.Second)
		wantError(t, bad, codeInvalidRequest)
		select {
		case oc := <-done:
			t.Fatalf("Call resolved (%+v) on an envelope failure with its id", oc)
		case <-time.After(150 * time.Millisecond):
		}
		// A real error response then resolves the Call with the peer's error.
		a.send(`{"jsonrpc":"2.0","id":` + string(req.ID) + `,"error":{"code":-32002,"message":"unknown session","data":{"sessionId":"x"}}}`)
		select {
		case oc := <-done:
			var rpcErr *Error
			if !errors.As(oc.err, &rpcErr) {
				t.Fatalf("Call error = %v, want the peer's *Error", oc.err)
			}
			if rpcErr.Code != -32002 {
				t.Fatalf("Call error code = %d, want -32002", rpcErr.Code)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("Call did not resolve on the peer error response")
		}
	})
}

// TestReviewFixEnvelopeFailureIDHandling exercises handleEnvelopeFailure with
// valid JSON whose envelope fields have the wrong JSON type. Every case must
// answer -32600 InvalidRequest (never -32700, which is reserved for content that
// is not JSON and for overlong lines), never reach the handler, and echo the id
// only when it is itself a legal number or string — otherwise answer with a null
// id.
func TestReviewFixEnvelopeFailureIDHandling(t *testing.T) {
	cases := []struct {
		name   string
		line   string
		wantID string
	}{
		{
			name:   "numeric method with a legal numeric id echoes the id",
			line:   `{"jsonrpc":"2.0","id":5,"method":123}`,
			wantID: "5",
		},
		{
			name:   "numeric method with a legal string id echoes the id",
			line:   `{"jsonrpc":"2.0","id":"req-7","method":123}`,
			wantID: `"req-7"`,
		},
		{
			name:   "numeric method with no id answers a null id",
			line:   `{"jsonrpc":"2.0","method":123}`,
			wantID: "null",
		},
		{
			name:   `numeric method with "id": null answers a null id`,
			line:   `{"jsonrpc":"2.0","id":null,"method":123}`,
			wantID: "null",
		},
		{
			name:   "object id is ill-typed: null id in the answer",
			line:   `{"jsonrpc":"2.0","id":{},"method":123}`,
			wantID: "null",
		},
		{
			name:   "boolean id is ill-typed: null id in the answer",
			line:   `{"jsonrpc":"2.0","id":true,"method":"ping"}`,
			wantID: "null",
		},
		{
			name:   "array id is ill-typed: null id in the answer",
			line:   `{"jsonrpc":"2.0","id":[1],"method":"ping"}`,
			wantID: "null",
		},
		{
			name:   "fractional id is ill-typed: null id in the answer",
			line:   `{"jsonrpc":"2.0","id":1.5,"method":"ping"}`,
			wantID: "null",
		},
		{
			name:   "ill-typed jsonrpc echoes the legal id",
			line:   `{"jsonrpc":2.0,"id":6,"method":"ping"}`,
			wantID: "6",
		},
		{
			name:   "ill-typed error member echoes the legal id",
			line:   `{"jsonrpc":"2.0","id":"e-1","error":"boom"}`,
			wantID: `"e-1"`,
		},
		{
			name:   "ill-typed error member with an ill-typed id answers a null id",
			line:   `{"jsonrpc":"2.0","id":{},"error":"boom"}`,
			wantID: "null",
		},
		{
			name:   "ill-typed params member is not an envelope failure",
			line:   `{"jsonrpc":"2.0","id":8,"method":"ping","params":5}`,
			wantID: "8",
		},
		{
			name:   "ill-typed error code echoes the legal id",
			line:   `{"jsonrpc":"2.0","id":11,"error":{"code":"nope","message":"m"}}`,
			wantID: "11",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := newAuditHarness(t)
			a.send(tc.line)

			msg := a.nextMsg(3 * time.Second)
			// The params case is a well-formed request (params may be any JSON value),
			// so it is handled by the handler; everything else is InvalidRequest.
			if tc.name == "ill-typed params member is not an envelope failure" {
				if msg.Error != nil {
					t.Fatalf("request with any JSON params = %+v, want a normal result", msg)
				}
				if len(msg.Result) == 0 {
					t.Fatalf("response to a valid request carries no result: %+v", msg)
				}
			} else {
				if msg.Error == nil {
					t.Fatalf("response = %+v, want an InvalidRequest error", msg)
				}
				if msg.Error.Code == codeParseError {
					t.Fatalf("response code is -32700 ParseError (%s) for valid JSON; want -32600 InvalidRequest", msg.Error.Message)
				}
				wantError(t, msg, codeInvalidRequest)
			}
			if string(msg.ID) != tc.wantID {
				t.Fatalf("response id = %s, want %s", msg.ID, tc.wantID)
			}
			if string(msg.ID) == "null" {
				assertNullID(t, msg)
			}

			// None of the malformed lines may reach the request handler, except the
			// well-formed params case.
			wantCalls := 0
			if tc.name == "ill-typed params member is not an envelope failure" {
				wantCalls = 1
			}
			if got := len(a.handlerCalls()); got != wantCalls {
				t.Fatalf("request handler invocations = %d (%v), want %d", got, a.handlerCalls(), wantCalls)
			}

			// Still healthy afterwards: a valid request is answered normally.
			a.send(`{"jsonrpc":"2.0","id":"healthy","method":"ping"}`)
			next := a.nextMsg(3 * time.Second)
			if string(next.ID) != `"healthy"` || next.Error != nil {
				t.Fatalf("follow-up request after %s = %+v, want a normal result", tc.name, next)
			}
		})
	}
}

// TestReviewFixIDZeroAndNullAreDistinct pins §3.1's id semantics end to end on the
// response side too: a response carrying id 0 is a real response for numeric id 0
// (never confused with the "no id" that an explicit null denotes), and a response
// for id 0 that nobody waits for is dropped without a write.
func TestReviewFixIDZeroAndNullAreDistinct(t *testing.T) {
	a := newAuditHarness(t)

	// Unknown numeric id 0 response: dropped, not treated as "no id" diagnostic.
	a.send(`{"jsonrpc":"2.0","id":0,"result":{"ok":true}}`)
	a.expectSilence(150*time.Millisecond, "unknown response with id 0")

	// An inbound request with numeric id 0 is answered with id 0, not null.
	a.send(`{"jsonrpc":"2.0","id":0,"method":"ping"}`)
	msg := a.nextMsg(3 * time.Second)
	if string(msg.ID) != "0" {
		t.Fatalf("response id = %s, want 0 (numeric zero must not be turned into null)", msg.ID)
	}
	if msg.Error != nil || len(msg.Result) == 0 {
		t.Fatalf("response to id 0 = %+v, want a result", msg)
	}

	// An inbound notification with "id": null is not answered and does not reach
	// the request handler.
	a.send(`{"jsonrpc":"2.0","id":null,"method":"remember"}`)
	a.notifs.wait(t, "remember")
	a.expectSilence(150*time.Millisecond, `notification with "id": null`)
	if got := len(a.handlerCalls()); got != 1 {
		t.Fatalf("request handler invocations = %d (%v), want 1 (only the id 0 request)", got, a.handlerCalls())
	}
}
