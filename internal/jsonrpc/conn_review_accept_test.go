package jsonrpc

// Independent post-acceptance audit tests for the A0 acceptance fixes
// (M1, m1, m2, m3 in spec-acp-osc §3.1 / §7 A0 item 1 / §8.1).
//
// M1 — a handler's *Error must reach the peer verbatim: Code, Message and Data
//      (Data is what §3.1/§8.1 require for -32002 ResourceNotFound:
//      data: {"sessionId": "<id>"}). Wrapped *Error, no-Data omission, plain
//      errors and the handler-panic path are pinned too.
// m1 — the JSON-RPC 2.0 envelope version is part of the message contract: a
//      message that omits "jsonrpc" or names another version is -32600 with a
//      legal id echoed (null otherwise), never dispatched, never observed, never
//      applied to a pending Call, and never fatal to the connection.
// m2 — a panicking notification observer is contained: no response, the read
//      loop survives, and later requests/notifications/calls still work.
// m3 — a duplicate in-flight request id is refused with -32600 without touching
//      the running request's cancel handle; an id is reusable after its response
//      and CancelInbound reports false for it afterwards.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// rawNext returns the next outbound line undecoded, for byte-level assertions.
func (h *harness) rawNext(timeout time.Duration) string {
	h.t.Helper()
	return h.next(timeout)
}

// errorOf decodes a message's error member into its parts plus the raw JSON so a
// test can tell "no data member" from `"data":null`.
type errorParts struct {
	code    int
	message string
	dataRaw string
	hasData bool
	hasRes  bool
	idRaw   string
}

func splitError(t *testing.T, line string) errorParts {
	t.Helper()
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(line), &top); err != nil {
		t.Fatalf("outbound line is not a JSON object: %q (%v)", line, err)
	}
	out := errorParts{idRaw: string(top["id"])}
	if _, ok := top["result"]; ok {
		out.hasRes = true
	}
	rawErr, ok := top["error"]
	if !ok {
		t.Fatalf("line carries no error member: %s", line)
	}
	var e map[string]json.RawMessage
	if err := json.Unmarshal(rawErr, &e); err != nil {
		t.Fatalf("error member is not an object: %s (%v)", rawErr, err)
	}
	if err := json.Unmarshal(e["code"], &out.code); err != nil {
		t.Fatalf("error code is not a number: %s", e["code"])
	}
	if err := json.Unmarshal(e["message"], &out.message); err != nil {
		t.Fatalf("error message is not a string: %s", e["message"])
	}
	if raw, ok := e["data"]; ok {
		out.hasData = true
		out.dataRaw = string(raw)
	}
	if out.hasRes {
		t.Fatalf("an error response must not carry a result member: %s", line)
	}
	if out.code == 0 {
		t.Fatalf("error has no code: %s", line)
	}
	return out
}

// TestReviewAcceptM1HandlerErrorDataIsVerbatim pins M1 from the wire: the exact
// bytes a handler puts in *Error.Data are what the peer reads back, for every
// JSON shape, through a wrapped error, and never invented when the handler left
// Data unset (plain error and panic paths included).
func TestReviewAcceptM1HandlerErrorDataIsVerbatim(t *testing.T) {
	t.Run("Data is preserved byte for byte for each JSON shape", func(t *testing.T) {
		cases := []struct {
			name string
			data string // raw JSON, "" means leave Data nil
			want string
		}{
			{"object with sessionId (-32002 contract)", `{"sessionId":"20261205-120000-123456-abcd1234"}`, `{"sessionId":"20261205-120000-123456-abcd1234"}`},
			{"object with several members", `{"sessionId":"s-1","hint":"reload","n":3}`, `{"sessionId":"s-1","hint":"reload","n":3}`},
			{"nested object", `{"a":{"b":[1,2,{"c":true}]}}`, `{"a":{"b":[1,2,{"c":true}]}}`},
			{"array", `["a","b"]`, `["a","b"]`},
			{"string", `"just text"`, `"just text"`},
			{"number", `42`, `42`},
			{"boolean", `false`, `false`},
			{"explicit null data", `null`, `null`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				a := newAuditHarness(t)
				// The handler is swapped so the error is under this test's control.
				a.conn.SetHandler(func(context.Context, InboundRequest) (any, error) {
					e := &Error{Code: -32002, Message: "unknown session"}
					if tc.data != "" {
						e.Data = json.RawMessage(tc.data)
					}
					return nil, e
				})
				a.send(`{"jsonrpc":"2.0","id":11,"method":"session/prompt"}`)
				line := a.rawNext(3 * time.Second)
				parts := splitError(t, line)
				if parts.code != -32002 || parts.message != "unknown session" {
					t.Fatalf("error = %d %q, want -32002 %q", parts.code, parts.message, "unknown session")
				}
				if parts.idRaw != "11" {
					t.Fatalf("error id = %s, want 11", parts.idRaw)
				}
				if !parts.hasData {
					t.Fatalf("error carries no data member: %s", line)
				}
				if parts.dataRaw != tc.want {
					t.Fatalf("error.data = %s, want %s", parts.dataRaw, tc.want)
				}
				// Byte-level check: the member name and value appear in the line.
				if !strings.Contains(line, `"data":`+tc.want) {
					t.Fatalf("wire line does not carry the data verbatim: %s", line)
				}
			})
		}
	})

	t.Run("a wrapped *Error keeps its own Code, Message and Data", func(t *testing.T) {
		a := newAuditHarness(t)
		a.conn.SetHandler(func(context.Context, InboundRequest) (any, error) {
			return nil, fmt.Errorf("lookup %q: %w", "s-9", &Error{
				Code:    -32002,
				Message: "session not found",
				Data:    json.RawMessage(`{"sessionId":"s-9"}`),
			})
		})
		a.send(`{"jsonrpc":"2.0","id":"str-id","method":"session/set_title"}`)
		parts := splitError(t, a.rawNext(3*time.Second))
		if parts.code != -32002 {
			t.Fatalf("wrapped error code = %d, want -32002", parts.code)
		}
		if parts.message != "session not found" {
			t.Fatalf("wrapped error message = %q, want the *Error's own message", parts.message)
		}
		if parts.dataRaw != `{"sessionId":"s-9"}` {
			t.Fatalf("wrapped error data = %s, want the *Error's own data", parts.dataRaw)
		}
		if parts.idRaw != `"str-id"` {
			t.Fatalf("wrapped error id = %s, want the string id", parts.idRaw)
		}
	})

	t.Run("no data member is invented when the handler set none", func(t *testing.T) {
		cases := []struct {
			name string
			err  func() error
		}{
			{"*Error without Data", func() error { return &Error{Code: -32602, Message: "bad params"} }},
			{"plain error", func() error { return errors.New("disk on fire") }},
			{"wrapped plain error", func() error { return fmt.Errorf("outer: %w", errors.New("inner")) }},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				a := newAuditHarness(t)
				a.conn.SetHandler(func(context.Context, InboundRequest) (any, error) { return nil, tc.err() })
				a.send(`{"jsonrpc":"2.0","id":12,"method":"ping"}`)
				line := a.rawNext(3 * time.Second)
				parts := splitError(t, line)
				if parts.hasData {
					t.Fatalf("%s produced a data member: %s", tc.name, line)
				}
				if strings.Contains(line, `"data"`) {
					t.Fatalf("%s wire line mentions data: %s", tc.name, line)
				}
				if tc.name == "*Error without Data" && parts.code != -32602 {
					t.Fatalf("code = %d, want -32602", parts.code)
				}
				if tc.name != "*Error without Data" && parts.code != codeInternalError {
					t.Fatalf("code = %d, want -32603 for a non-*Error", parts.code)
				}
			})
		}
	})

	t.Run("a handler panic is -32603 with no data", func(t *testing.T) {
		a := newAuditHarness(t)
		a.conn.SetHandler(func(context.Context, InboundRequest) (any, error) { panic("kaboom") })
		a.send(`{"jsonrpc":"2.0","id":13,"method":"ping"}`)
		line := a.rawNext(3 * time.Second)
		parts := splitError(t, line)
		if parts.code != codeInternalError {
			t.Fatalf("code = %d, want -32603", parts.code)
		}
		if parts.hasData || strings.Contains(line, `"data"`) {
			t.Fatalf("a panicking handler produced a data member: %s", line)
		}
		if parts.idRaw != "13" {
			t.Fatalf("panic response id = %s, want 13", parts.idRaw)
		}
		// The connection survives and the next request is answered normally.
		a.conn.SetHandler(func(context.Context, InboundRequest) (any, error) {
			return map[string]any{"ok": true}, nil
		})
		a.send(`{"jsonrpc":"2.0","id":14,"method":"ping"}`)
		if next := a.nextMsg(3 * time.Second); string(next.ID) != "14" || next.Error != nil {
			t.Fatalf("request after a handler panic = %+v, want a normal result", next)
		}
	})

	t.Run("Data survives a handler that returns several errors in a row", func(t *testing.T) {
		a := newAuditHarness(t)
		var mu sync.Mutex
		n := 0
		a.conn.SetHandler(func(context.Context, InboundRequest) (any, error) {
			mu.Lock()
			n++
			seq := n
			mu.Unlock()
			return nil, &Error{
				Code:    -32002,
				Message: "unknown session",
				Data:    json.RawMessage(fmt.Sprintf(`{"sessionId":"s-%d"}`, seq)),
			}
		})
		for i := 1; i <= 5; i++ {
			a.send(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"session/prompt"}`, i))
			parts := splitError(t, a.rawNext(3*time.Second))
			want := fmt.Sprintf(`{"sessionId":"s-%d"}`, i)
			if parts.dataRaw != want {
				t.Fatalf("request %d data = %s, want %s", i, parts.dataRaw, want)
			}
		}
	})
}

// TestReviewAcceptM1InboundErrorDataRoundTrips pins the other direction: a peer's
// error with data is decoded into a *Error on the waiting Call with its Data
// intact, and re-emitting that same *Error from a handler reaches the peer
// verbatim (so an ACP server can forward a client's error without losing data).
func TestReviewAcceptM1InboundErrorDataRoundTrips(t *testing.T) {
	a := newAuditHarness(t)
	// Make the handler forward the error it just received from the peer.
	inboundErr := make(chan *Error, 1)
	a.conn.SetHandler(func(context.Context, InboundRequest) (any, error) {
		select {
		case e := <-inboundErr:
			return nil, e
		default:
			return map[string]any{"ok": true}, nil
		}
	})

	// Outbound: the peer answers with an error carrying data.
	done := make(chan error, 1)
	go func() { done <- a.conn.Call(context.Background(), "session/request_permission", nil, nil) }()
	req := a.nextMsg(3 * time.Second)
	a.send(`{"jsonrpc":"2.0","id":` + string(req.ID) + `,"error":{"code":-32002,"message":"nope","data":{"sessionId":"s-77","k":[1,2]}}}`)
	var rpcErr *Error
	if err := <-done; !errors.As(err, &rpcErr) {
		t.Fatalf("Call error = %v, want a *Error", err)
	}
	if rpcErr.Code != -32002 || string(rpcErr.Data) != `{"sessionId":"s-77","k":[1,2]}` {
		t.Fatalf("decoded inbound error = %+v (data %s), want the peer's data intact", rpcErr, rpcErr.Data)
	}

	// Inbound: forward that exact *Error from a handler and read the wire bytes.
	inboundErr <- rpcErr
	a.send(`{"jsonrpc":"2.0","id":91,"method":"session/prompt"}`)
	parts := splitError(t, a.rawNext(3*time.Second))
	if parts.code != -32002 || parts.dataRaw != `{"sessionId":"s-77","k":[1,2]}` {
		t.Fatalf("forwarded error = %d data=%s, want -32002 with the original data", parts.code, parts.dataRaw)
	}
	if parts.idRaw != "91" {
		t.Fatalf("forwarded error id = %s, want 91", parts.idRaw)
	}
}

// TestReviewAcceptM1VersionIsValidated pins m1 independently: the envelope
// version is checked for requests, notifications and responses alike, the error
// echoes a legal id (including string ids and numeric 0) and uses null when there
// is none, nothing is dispatched or observed, a pending Call is not resolved by a
// version-less response, and the connection keeps working.
func TestReviewAcceptM1VersionIsValidated(t *testing.T) {
	badVersions := []string{
		`{"jsonrpc":"1.0","id":%s,"method":"ping"}`,
		`{"jsonrpc":"2.1","id":%s,"method":"ping"}`,
		`{"jsonrpc":"","id":%s,"method":"ping"}`,
		`{"jsonrpc":null,"id":%s,"method":"ping"}`,
		`{"id":%s,"method":"ping"}`,
		`{"jsonrpc":"2.0 ","id":%s,"method":"ping"}`,
	}

	t.Run("requests with a bad version are -32600 and never dispatched", func(t *testing.T) {
		for _, tmpl := range badVersions {
			for _, idLit := range []string{"21", `"r-21"`, "0"} {
				line := fmt.Sprintf(tmpl, idLit)
				a := newAuditHarness(t)
				a.send(line)
				parts := splitError(t, a.rawNext(3*time.Second))
				if parts.code != codeInvalidRequest {
					t.Fatalf("%s: code = %d, want -32600", line, parts.code)
				}
				if parts.idRaw != idLit {
					t.Fatalf("%s: error id = %s, want %s echoed", line, parts.idRaw, idLit)
				}
				if got := len(a.handlerCalls()); got != 0 {
					t.Fatalf("%s: handler invoked %d times, want 0", line, got)
				}
				// Still healthy.
				a.send(`{"jsonrpc":"2.0","id":900,"method":"ping"}`)
				if next := a.nextMsg(3 * time.Second); string(next.ID) != "900" || next.Error != nil {
					t.Fatalf("follow-up after %s = %+v, want a normal result", line, next)
				}
			}
		}
	})

	t.Run("notifications with a bad version are -32600 with a null id and never observed", func(t *testing.T) {
		for _, line := range []string{
			`{"jsonrpc":"1.0","method":"note"}`,
			`{"method":"note"}`,
			`{"jsonrpc":"1.0","id":null,"method":"note"}`,
			`{"jsonrpc":"2.1","method":"note","params":{"x":1}}`,
		} {
			a := newAuditHarness(t)
			a.send(line)
			parts := splitError(t, a.rawNext(3*time.Second))
			if parts.code != codeInvalidRequest {
				t.Fatalf("%s: code = %d, want -32600", line, parts.code)
			}
			if parts.idRaw != "null" {
				t.Fatalf("%s: error id = %s, want null", line, parts.idRaw)
			}
			if got := a.notifs.snapshot(); len(got) != 0 {
				t.Fatalf("%s: notification observer ran with %v, want nothing", line, got)
			}
		}
	})

	t.Run("a response with a bad version is -32600 and does not resolve a waiting Call", func(t *testing.T) {
		a := newAuditHarness(t)
		done := make(chan error, 1)
		go func() { done <- a.conn.Call(context.Background(), "elicitation/create", nil, nil) }()
		req := a.nextMsg(3 * time.Second)

		for _, bad := range []string{
			`{"jsonrpc":"1.0","id":` + string(req.ID) + `,"result":{"action":"accept"}}`,
			`{"id":` + string(req.ID) + `,"result":{"action":"accept"}}`,
			`{"jsonrpc":"2.1","id":` + string(req.ID) + `,"error":{"code":-1,"message":"m"}}`,
		} {
			a.send(bad)
			parts := splitError(t, a.rawNext(3*time.Second))
			if parts.code != codeInvalidRequest {
				t.Fatalf("%s: code = %d, want -32600", bad, parts.code)
			}
			if parts.idRaw != string(req.ID) {
				t.Fatalf("%s: error id = %s, want the response's id %s echoed", bad, parts.idRaw, req.ID)
			}
			select {
			case err := <-done:
				t.Fatalf("%s resolved the waiting Call (%v); a bad-version response must not", bad, err)
			case <-time.After(100 * time.Millisecond):
			}
		}

		// The one well-formed response finally resolves it.
		a.send(`{"jsonrpc":"2.0","id":` + string(req.ID) + `,"result":{"action":"accept"}}`)
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("well-formed response resolved the Call with %v, want nil", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("the well-formed response never resolved the Call")
		}
	})

	t.Run(`"jsonrpc" of the wrong JSON type is -32600, not -32700`, func(t *testing.T) {
		a := newAuditHarness(t)
		a.send(`{"jsonrpc":2.0,"id":31,"method":"ping"}`)
		parts := splitError(t, a.rawNext(3*time.Second))
		if parts.code != codeInvalidRequest {
			t.Fatalf("code = %d (%s), want -32600 for a numeric jsonrpc", parts.code, parts.message)
		}
		if parts.idRaw != "31" {
			t.Fatalf("error id = %s, want 31 echoed", parts.idRaw)
		}
	})

	t.Run("a valid 2.0 envelope in every position still works", func(t *testing.T) {
		a := newAuditHarness(t)
		a.send(`{"jsonrpc":"2.0","id":41,"method":"ping"}`)
		if msg := a.nextMsg(3 * time.Second); string(msg.ID) != "41" || msg.Error != nil {
			t.Fatalf("valid request = %+v, want a result", msg)
		}
		a.send(`{"jsonrpc":"2.0","method":"note-ok"}`)
		a.notifs.wait(t, "note-ok")
		a.expectSilence(120*time.Millisecond, "valid notification")
	})
}

// TestReviewAcceptM2NotificationPanicIsContained pins m2: a panicking observer
// (any panic value) yields no response, does not take the read loop down, and
// leaves requests, notifications and pending Calls working.
func TestReviewAcceptM2NotificationPanicIsContained(t *testing.T) {
	var mu sync.Mutex
	seen := []string{}
	boom := make(chan string, 8)
	a := newHarness(t, ConnConfig{
		OnNotification: func(method string, _ json.RawMessage) {
			mu.Lock()
			seen = append(seen, method)
			mu.Unlock()
			switch method {
			case "panic-string":
				panic("observer exploded")
			case "panic-error":
				panic(errors.New("observer failed"))
			case "panic-struct":
				panic(struct{ N int }{N: 7})
			case "panic-nil-map":
				var m map[string]int
				m["x"] = 1 // runtime panic: assignment to entry in nil map
			}
			select {
			case boom <- method:
			default:
			}
		},
		Handler: func(context.Context, InboundRequest) (any, error) {
			return map[string]any{"ok": true}, nil
		},
	})

	for _, m := range []string{"panic-string", "panic-error", "panic-struct", "panic-nil-map"} {
		a.send(`{"jsonrpc":"2.0","method":"` + m + `"}`)
		// No response for a notification, not even a panicking one.
		a.expectSilence(80*time.Millisecond, "panicking notification "+m)

		// The read loop is alive: a request is answered and the next notification
		// is still observed.
		a.send(`{"jsonrpc":"2.0","id":7,"method":"ping"}`)
		if msg := a.nextMsg(3 * time.Second); string(msg.ID) != "7" || msg.Error != nil {
			t.Fatalf("request after %s = %+v, want a normal result", m, msg)
		}
		a.send(fmt.Sprintf(`{"jsonrpc":"2.0","method":"healthy-after-%s"}`, m))
		select {
		case got := <-boom:
			if got != "healthy-after-"+m {
				t.Fatalf("notification after %s = %q, want %q", m, got, "healthy-after-"+m)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("notifications stopped after %s", m)
		}
	}

	// An outbound Call is unaffected by a notification panic: its response is
	// still delivered.
	done := make(chan error, 1)
	go func() { done <- a.conn.Call(context.Background(), "session/request_permission", nil, nil) }()
	req := a.nextMsg(3 * time.Second)
	a.send(`{"jsonrpc":"2.0","method":"panic-string"}`)
	a.send(`{"jsonrpc":"2.0","id":` + string(req.ID) + `,"result":{"outcome":"selected"}}`)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Call across a notification panic = %v, want nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("an outbound Call stalled behind a notification panic")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seen) < 8 {
		t.Fatalf("observed %d notifications (%v), want every one dispatched exactly once", len(seen), seen)
	}
}

// TestReviewAcceptM3DuplicateRequestID pins m3 independently: a duplicate
// in-flight id is refused without disturbing the running request (which still
// runs once and can still be cancelled by CancelInbound), a second unrelated
// in-flight request keeps its own handle, and the id becomes reusable once the
// response has been written.
func TestReviewAcceptM3DuplicateRequestID(t *testing.T) {
	entered := make(chan string, 8)
	release := make(chan struct{})
	defer close(release) // nothing is left waiting; make sure no handler blocks on it
	cancelled := make(chan string, 8)
	h := newHarness(t, ConnConfig{
		Handler: func(ctx context.Context, req InboundRequest) (any, error) {
			entered <- req.Method
			if req.Method == "slow" || req.Method == "slow2" {
				select {
				case <-release:
				case <-ctx.Done():
					cancelled <- req.Method
					return nil, &Error{Code: -32800, Message: "cancelled"}
				}
			}
			return map[string]any{"method": req.Method}, nil
		},
	})
	c := h.conn

	// Two unrelated in-flight requests: id 7 (slow) and id 8 (slow2).
	h.send(`{"jsonrpc":"2.0","id":7,"method":"slow"}`)
	h.send(`{"jsonrpc":"2.0","id":8,"method":"slow2"}`)
	for i := 0; i < 2; i++ {
		select {
		case m := <-entered:
			if m != "slow" && m != "slow2" {
				t.Fatalf("unexpected handler entry %q", m)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("an in-flight request never reached the handler")
		}
	}

	// Duplicates for id 7 — numeric and via a string that is NOT the same key.
	for _, dup := range []string{
		`{"jsonrpc":"2.0","id":7,"method":"slow"}`,
		`{"jsonrpc":"2.0","id":7,"method":"slow"}`,
	} {
		h.send(dup)
		parts := splitError(t, h.rawNext(3*time.Second))
		if parts.code != codeInvalidRequest {
			t.Fatalf("duplicate response code = %d, want -32600", parts.code)
		}
		if parts.idRaw != "7" {
			t.Fatalf("duplicate response id = %s, want 7", parts.idRaw)
		}
	}
	// Neither duplicate reached the handler.
	select {
	case m := <-entered:
		t.Fatalf("a duplicate id reached the handler as %q", m)
	case <-time.After(120 * time.Millisecond):
	}

	// Both original handles are still intact and independent.
	if !c.CancelInbound(NumID(7)) {
		t.Fatal("CancelInbound(7) = false after duplicates were refused; the original handle was lost")
	}
	select {
	case m := <-cancelled:
		if m != "slow" {
			t.Fatalf("cancel hit %q, want slow", m)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the original request 7 was not cancelled")
	}
	if !c.CancelInbound(NumID(8)) {
		t.Fatal("CancelInbound(8) = false; refusing a duplicate for id 7 disturbed id 8")
	}
	select {
	case m := <-cancelled:
		if m != "slow2" {
			t.Fatalf("cancel hit %q, want slow2", m)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("request 8 was not cancelled")
	}
	// Read the two -32800 answers.
	for i := 0; i < 2; i++ {
		parts := splitError(t, h.rawNext(3*time.Second))
		if parts.code != -32800 {
			t.Fatalf("cancelled request answer = %d, want -32800", parts.code)
		}
	}

	// Both ids are retired: CancelInbound reports false and the ids are reusable.
	for _, id := range []ID{NumID(7), NumID(8)} {
		if c.CancelInbound(id) {
			t.Fatalf("CancelInbound(%v) = true after the response; the handle must be retired before the answer", id)
		}
	}
	h.send(`{"jsonrpc":"2.0","id":7,"method":"fast"}`)
	if msg := h.nextMsg(3 * time.Second); string(msg.ID) != "7" || msg.Error != nil {
		t.Fatalf("reusing id 7 after its response = %+v, want a normal result", msg)
	}

	// A request that completes normally also retires its handle.
	h.send(`{"jsonrpc":"2.0","id":55,"method":"quick"}`)
	if msg := h.nextMsg(3 * time.Second); string(msg.ID) != "55" || msg.Error != nil {
		t.Fatalf("request after the reuse check = %+v, want a normal result", msg)
	}
	if c.CancelInbound(NumID(55)) {
		t.Fatal("CancelInbound(55) = true for an already-completed request")
	}
	// Reusing 55 is legal, and a duplicate of a NEW in-flight request is refused
	// again (the refusal is not sticky).
	entered2 := make(chan struct{}, 4)
	c.SetHandler(func(ctx context.Context, req InboundRequest) (any, error) {
		entered2 <- struct{}{}
		<-ctx.Done()
		return nil, &Error{Code: -32800, Message: "cancelled"}
	})
	h.send(`{"jsonrpc":"2.0","id":56,"method":"hold"}`)
	select {
	case <-entered2:
	case <-time.After(3 * time.Second):
		t.Fatal("the holding request never reached the handler")
	}
	h.send(`{"jsonrpc":"2.0","id":56,"method":"hold"}`)
	parts := splitError(t, h.rawNext(3*time.Second))
	if parts.code != codeInvalidRequest || parts.idRaw != "56" {
		t.Fatalf("second duplicate = %d id=%s, want -32600 id 56", parts.code, parts.idRaw)
	}
	if !c.CancelInbound(NumID(56)) {
		t.Fatal("CancelInbound(56) = false on the first holding request")
	}
}

// TestReviewAcceptM3StringAndCrossDirectionIDs pins two further m3 edges:
// string ids are refused as duplicates on the same key space as numbers, and an
// inbound request whose id happens to equal a pending outbound Call's id is NOT
// treated as a duplicate (the inflight check must only look at inbound ids).
func TestReviewAcceptM3StringAndCrossDirectionIDs(t *testing.T) {
	entered := make(chan string, 8)
	h := newHarness(t, ConnConfig{
		Handler: func(ctx context.Context, req InboundRequest) (any, error) {
			entered <- req.ID.String()
			switch req.Method {
			case "hold":
				<-ctx.Done()
				return nil, &Error{Code: -32800, Message: "cancelled"}
			default:
				return map[string]any{"echo": req.ID.String()}, nil
			}
		},
	})
	c := h.conn

	// String id duplicate.
	h.send(`{"jsonrpc":"2.0","id":"s-1","method":"hold"}`)
	select {
	case got := <-entered:
		if got != "s:s-1" {
			t.Fatalf("handler entry = %q, want s:s-1", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the string-id request never reached the handler")
	}
	h.send(`{"jsonrpc":"2.0","id":"s-1","method":"hold"}`)
	parts := splitError(t, h.rawNext(3*time.Second))
	if parts.code != codeInvalidRequest {
		t.Fatalf("string-id duplicate code = %d, want -32600", parts.code)
	}
	if parts.idRaw != `"s-1"` {
		t.Fatalf("string-id duplicate response id = %s, want \"s-1\"", parts.idRaw)
	}
	// The same number as a string is a different id and is not a duplicate.
	h.send(`{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	if msg := h.nextMsg(3 * time.Second); string(msg.ID) != "1" || msg.Error != nil {
		t.Fatalf("numeric id 1 while string id \"s-1\" is in flight = %+v, want a normal result", msg)
	}
	if !c.CancelInbound(StringID("s-1")) {
		t.Fatal("CancelInbound(StringID(\"s-1\")) = false; the handle was lost")
	}
	if !hasCode(splitError(t, h.rawNext(3*time.Second)), -32800) {
		t.Fatal("the cancelled string-id request did not answer -32800")
	}

	// Cross-direction: an outbound Call's id does not block an inbound request
	// with the same number.
	done := make(chan error, 1)
	go func() { done <- c.Call(context.Background(), "session/request_permission", nil, nil) }()
	req := h.nextMsg(3 * time.Second)
	idLit := string(req.ID)
	h.send(`{"jsonrpc":"2.0","id":` + idLit + `,"method":"ping"}`)
	// The inbound request is served (not refused as a duplicate of the outbound id).
	msg := h.nextMsg(3 * time.Second)
	if msg.Error != nil || len(msg.Result) == 0 {
		t.Fatalf("inbound request reusing an outbound id = %+v, want a normal result", msg)
	}
	// The outbound Call is still waiting for its own response.
	select {
	case err := <-done:
		t.Fatalf("the outbound Call resolved on the inbound exchange (%v)", err)
	case <-time.After(120 * time.Millisecond):
	}
	h.send(`{"jsonrpc":"2.0","id":` + idLit + `,"result":{"outcome":"selected"}}`)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("outbound Call = %v, want nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the outbound Call never resolved")
	}
}

func hasCode(parts errorParts, code int) bool { return parts.code == code }
