package acp

// Tests for the diagnostics the adapter must leave behind (spec-acp-osc §3.1):
// an unknown notification, a $/cancel_request whose requestId names nothing,
// a session/cancel for a session the adapter does not know, and an unimplemented
// method are all answered (or rather, not answered) exactly per JSON-RPC, and
// each one is invisible on the wire — so the only way to see them is a
// diag.Diagf line. These tests pin that they are emitted, while the raw client
// pins that stdout still carries nothing but protocol messages.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/diag"
)

// diagBuffer collects diag output. The adapter emits diagnostics from goroutines
// (notifications are handled off the read loop), so every access is locked.
type diagBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *diagBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *diagBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureDiag installs a collecting sink for the duration of the test.
func captureDiag(t *testing.T) *diagBuffer {
	t.Helper()
	b := &diagBuffer{}
	diag.Install(b)
	t.Cleanup(func() { diag.Install(nil) })
	return b
}

// waitDiag waits for a diagnostic containing substr, since the code paths under
// test run on their own goroutine.
func waitDiag(t *testing.T, b *diagBuffer, substr string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(b.String(), substr) {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("no diagnostic containing %q; captured:\n%s", substr, b.String())
}

// rawInitialized starts a raw client and completes the handshake, so the tests
// below exercise the post-initialize surface.
func rawInitialized(t *testing.T) *rawClient {
	t.Helper()
	c := startRawClient(t, factoryReturning(newFakeHost()), nil)
	init := c.call(MethodInitialize, map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}})
	if _, bad := init["error"]; bad {
		t.Fatalf("initialize failed: %s", responseJSON(t, init))
	}
	return c
}

// TestUnknownNotificationIsIgnoredWithDiag pins spec §3.1: an unknown
// notification is logged with diag.Diagf and ignored — never answered, and never
// able to take the connection down.
func TestUnknownNotificationIsIgnoredWithDiag(t *testing.T) {
	sink := captureDiag(t)
	c := rawInitialized(t)

	c.notify("x/not_a_method", map[string]any{"hello": "world"})
	c.notify("session/whatever", map[string]any{"sessionId": "s"})
	waitDiag(t, sink, "unknown notification \"x/not_a_method\" ignored")
	waitDiag(t, sink, "unknown notification \"session/whatever\" ignored")

	// The server is still alive and every recorded line is a protocol message:
	// no response with id null was written for either notification.
	if resp := c.call(MethodAuthenticate, map[string]any{}); responseJSON(t, resp) != "{}" {
		t.Fatalf("authenticate after an unknown notification = %s, want {}", responseJSON(t, resp))
	}
	for i, obj := range c.rec.parsedLines(t) {
		if _, isResp := obj["error"]; isResp {
			t.Fatalf("line %d is an error response to a notification: %v", i+1, obj)
		}
		if _, hasMethod := obj["method"]; hasMethod {
			t.Fatalf("line %d is a notification: %v", i+1, obj)
		}
		if id, hasID := obj["id"]; !hasID || string(id) == "null" {
			t.Fatalf("line %d answers a notification (id %s): %v", i+1, id, obj)
		}
	}
}

// TestEchoedNotificationIsDroppedSilently pins the other side of the rule: a
// client echoing one of pigo's own outbound notifications back must not be
// treated as a request and must not produce the unknown-notification line
// either, or a chatty client would fill the diagnostic log with its own echo.
func TestEchoedNotificationIsDroppedSilently(t *testing.T) {
	sink := captureDiag(t)
	c := rawInitialized(t)

	c.notify(MethodSessionUpdate, map[string]any{"sessionId": "s", "update": map[string]any{}})
	// A following request is the ordering barrier: by the time it answers, the
	// echo has been through the read loop.
	if resp := c.call(MethodAuthenticate, map[string]any{}); responseJSON(t, resp) != "{}" {
		t.Fatalf("server unhealthy after an echoed notification: %s", responseJSON(t, resp))
	}
	if got := sink.String(); got != "" {
		t.Fatalf("echoed session/update produced diagnostics:\n%s", got)
	}
	for i, obj := range c.rec.parsedLines(t) {
		if id, hasID := obj["id"]; !hasID || string(id) == "null" {
			t.Fatalf("line %d answers a notification (id %s): %v", i+1, id, obj)
		}
	}
}

// TestCancelRequestForUnknownIDIsIgnoredWithDiag pins spec §3.1: a
// $/cancel_request whose requestId matches no in-flight request is ignored and
// diagnosed. The notification itself never produces a response.
func TestCancelRequestForUnknownIDIsIgnoredWithDiag(t *testing.T) {
	sink := captureDiag(t)
	c := rawInitialized(t)

	c.notify(MethodCancelRequest, map[string]any{"requestId": 987654})
	waitDiag(t, sink, "$/cancel_request for unknown or finished request id n:987654 ignored")

	// An already-finished id is the other half of the rule: cancel an
	// authenticate call that has already been answered.
	rawID := c.request(MethodAuthenticate, map[string]any{})
	c.waitResponse(rawID, "authenticate")
	var finishedID int64
	if err := json.Unmarshal(rawID, &finishedID); err != nil {
		t.Fatalf("request id %s is not a number: %v", rawID, err)
	}
	c.notify(MethodCancelRequest, map[string]any{"requestId": finishedID})
	waitDiag(t, sink, fmt.Sprintf("$/cancel_request for unknown or finished request id n:%d ignored", finishedID))

	if resp := c.call(MethodAuthenticate, map[string]any{}); responseJSON(t, resp) != "{}" {
		t.Fatalf("server unhealthy after unmatched cancel requests: %s", responseJSON(t, resp))
	}
	for i, obj := range c.rec.parsedLines(t) {
		if id, hasID := obj["id"]; !hasID || string(id) == "null" {
			t.Fatalf("line %d answers a notification (id %s): %v", i+1, id, obj)
		}
	}
}

// TestCancelForUnknownSessionLogsDiag pins that a session/cancel naming a
// session the adapter does not hold is dropped with a diagnostic instead of
// disappearing silently.
func TestCancelForUnknownSessionLogsDiag(t *testing.T) {
	sink := captureDiag(t)
	c := rawInitialized(t)

	c.notify(MethodSessionCancel, map[string]any{"sessionId": "no-such-session"})
	waitDiag(t, sink, "session/cancel for unknown session \"no-such-session\" ignored")

	if resp := c.call(MethodAuthenticate, map[string]any{}); responseJSON(t, resp) != "{}" {
		t.Fatalf("server unhealthy after an unknown session/cancel: %s", responseJSON(t, resp))
	}
}

// TestUnimplementedMethodIsDiagnosed pins that the -32601 path is not silent:
// the wire answer is the spec'd error code, and the operator gets a line naming
// the method the client expected.
func TestUnimplementedMethodIsDiagnosed(t *testing.T) {
	sink := captureDiag(t)
	c := rawInitialized(t)

	resp := c.call("session/options", map[string]any{})
	if got := errorCodeOf(t, resp); got != CodeMethodNotFound {
		t.Fatalf("session/options error code = %d, want %d", got, CodeMethodNotFound)
	}
	waitDiag(t, sink, "unimplemented method \"session/options\" answered -32601")

	// session/cancel is a notification; sent as a request it is not a method
	// either, and that path is diagnosed the same way.
	resp = c.call(MethodSessionCancel, map[string]any{"sessionId": "s"})
	if got := errorCodeOf(t, resp); got != CodeMethodNotFound {
		t.Fatalf("session/cancel-as-request error code = %d, want %d", got, CodeMethodNotFound)
	}
	waitDiag(t, sink, "unimplemented method \""+MethodSessionCancel+"\" answered -32601")
}

// TestDiagnosticsAreSilentWithoutDebug pins the other half of the contract
// (diag's own contract, restated here because the ACP adapter must not chatter):
// with no installed sink and PIGO_DEBUG unset, the same paths write nothing at
// all — stdout stays protocol-only and stderr stays empty.
func TestDiagnosticsAreSilentWithoutDebug(t *testing.T) {
	t.Setenv("PIGO_DEBUG", "")
	diag.Install(nil)
	c := rawInitialized(t)

	c.notify("x/quiet", map[string]any{})
	c.notify(MethodCancelRequest, map[string]any{"requestId": 4242})
	if resp := c.call(MethodAuthenticate, map[string]any{}); responseJSON(t, resp) != "{}" {
		t.Fatalf("server unhealthy: %s", responseJSON(t, resp))
	}
	// Nothing to assert on a sink that is not installed beyond "no panic and the
	// protocol still works"; the capture tests above prove the lines exist when a
	// sink is installed.
}
