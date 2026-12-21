// This file tests the client's compatibility contract
// (spec-host-standard-interface §4.2, §4.5, §5.5; TC-COMPAT-002, TC-COMPAT-007):
// a host that speaks protocol v1 is reported as such with an actionable hint
// instead of being half-driven, and a hello error keeps its code, message and
// data all the way to the caller.
package hostclient

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/hostapi"
)

// TestConnectReportsLegacyV1HostAndStops pins TC-COMPAT-002: a v1 host answers
// hello with -32602 (the version it does not know) or -32601 (the method it
// never had) and keeps the connection open. The client must report the v1 host
// with the actionable hint, write nothing after hello, and close the socket
// itself — half-compatibility would hide the upgrade the operator needs.
func TestConnectReportsLegacyV1HostAndStops(t *testing.T) {
	cases := []struct {
		name string
		code int
	}{
		{name: "v1-rejects-version", code: hostapi.CodeInvalidParams},
		{name: "v1-has-no-hello", code: hostapi.CodeMethodNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, dir := newScriptedHost(t)
			h.onHello(func(c *scriptedConn, f frame) {
				// A v1 host answers the error and leaves the socket open.
				c.respondError(f.ID, hostapi.NewError(tc.code, "v1 host: unsupported hello"))
			})

			_, err := Connect(Options{Dir: dir, Client: "test/1"})
			if err == nil {
				t.Fatal("Connect against a v1 host succeeded, want ErrLegacyHost")
			}
			var legacy *ErrLegacyHost
			if !errors.As(err, &legacy) {
				t.Fatalf("Connect error = %v (%T), want *ErrLegacyHost", err, err)
			}
			// The hint is what makes the error actionable, not just descriptive.
			if !strings.Contains(err.Error(), hostapi.LegacyHostHint) {
				t.Fatalf("error = %q, want it to contain the actionable hint %q", err.Error(), hostapi.LegacyHostHint)
			}
			if legacy.Socket == "" {
				t.Fatal("ErrLegacyHost carries no socket")
			}
			var cause *hostapi.WireError
			if !errors.As(err, &cause) {
				t.Fatalf("ErrLegacyHost does not unwrap to the host's answer: %v", err)
			}
			if cause.Code != tc.code {
				t.Fatalf("cause code = %d, want %d", cause.Code, tc.code)
			}

			// Only the handshake crossed the wire: the client stopped on its own.
			frames := h.waitForFrames(1)
			time.Sleep(50 * time.Millisecond)
			frames = h.receivedFrames()
			if len(frames) != 1 {
				t.Fatalf("client wrote %d frames (%v), want exactly the hello", len(frames), h.methodsSeen())
			}
			if frames[0].F.Method != hostapi.MethodHello {
				t.Fatalf("first frame method = %q, want hello", frames[0].F.Method)
			}

			// The client closed the socket: the v1 host, which never closes, sees
			// the connection end.
			c := h.connsSnapshot()[0]
			if !c.waitClosed(5 * time.Second) {
				t.Fatal("the client left the connection open after detecting a v1 host")
			}
		})
	}
}

// TestConnectTreatsMalformedHelloResultAsLegacy pins the other half of
// TC-COMPAT-002: a host that *succeeds* with a payload that is not a v2
// handshake (a v1 success body, a foreign version, missing lease/capabilities,
// or a result that is not even an object) is still a v1 host, never a
// half-initialised client.
func TestConnectTreatsMalformedHelloResultAsLegacy(t *testing.T) {
	cases := []struct {
		name       string
		result     string
		wantsCause bool // an unmarshal failure, not just a validation failure
	}{
		{name: "v1-success-payload", result: `{"ok":true}`},
		{name: "wrong-version", result: `{"version":3,"leaseId":"l-1","capabilities":[]}`},
		{name: "missing-lease", result: `{"version":2,"leaseId":"","capabilities":[]}`},
		{name: "missing-capabilities", result: `{"version":2,"leaseId":"l-1"}`},
		{name: "null-result", result: `null`},
		{name: "not-an-object", result: `"hello"`, wantsCause: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, dir := newScriptedHost(t)
			h.onHello(func(c *scriptedConn, f frame) {
				c.respondRaw(f, json.RawMessage(tc.result))
			})
			_, err := Connect(Options{Dir: dir, Client: "test/1"})
			if err == nil {
				t.Fatal("Connect accepted a non-v2 hello result")
			}
			var legacy *ErrLegacyHost
			if !errors.As(err, &legacy) {
				t.Fatalf("Connect error = %v (%T), want *ErrLegacyHost", err, err)
			}
			if !strings.Contains(err.Error(), hostapi.LegacyHostHint) {
				t.Fatalf("error = %q, want the actionable hint %q", err.Error(), hostapi.LegacyHostHint)
			}
			if tc.wantsCause && legacy.Cause == nil {
				t.Fatalf("ErrLegacyHost.Cause is nil for %q, want the decode failure", tc.result)
			}
			if !tc.wantsCause && legacy.Cause != nil {
				t.Fatalf("ErrLegacyHost.Cause = %v for %q, want nil (validation failure, not a host answer)", legacy.Cause, tc.result)
			}
			// The socket is closed either way.
			if c := h.connsSnapshot()[0]; !c.waitClosed(5 * time.Second) {
				t.Fatal("the client left the connection open after a malformed hello result")
			}
		})
	}
}

// TestConnectPreservesHelloWireError pins TC-COMPAT-007/§4.5: a hello error that
// is not a v1 shape (1012 version unsupported, 1001 unauthorized) keeps its
// code, message and data intact, and errors.Is matches the §4.5 sentinel.
func TestConnectPreservesHelloWireError(t *testing.T) {
	cases := []struct {
		name     string
		code     int
		message  string
		data     json.RawMessage
		sentinel error
	}{
		{
			name: "version-unsupported", code: hostapi.ErrCodeVersionUnsupported,
			message:  "unsupported protocol version 3; supported versions: 2..2",
			data:     json.RawMessage(`{"supported":[2]}`),
			sentinel: hostapi.ErrVersionUnsupported,
		},
		{
			name: "unauthorized", code: hostapi.ErrCodeUnauthorized,
			message:  "bad token",
			data:     json.RawMessage(`{"reason":"token"}`),
			sentinel: hostapi.ErrUnauthorized,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, dir := newScriptedHost(t)
			h.onHello(func(c *scriptedConn, f frame) {
				c.respondError(f.ID, &hostapi.WireError{Code: tc.code, Message: tc.message, Data: tc.data})
				if tc.code == hostapi.ErrCodeUnauthorized {
					// §4.2: an unauthorized hello closes the connection after the
					// answer; the client must still report the wire error.
					c.closeAfterFlush()
				}
			})
			_, err := Connect(Options{Dir: dir, Client: "test/1"})
			if err == nil {
				t.Fatal("Connect succeeded on a hello error")
			}
			var werr *hostapi.WireError
			if !errors.As(err, &werr) {
				t.Fatalf("Connect error = %v (%T), want *hostapi.WireError", err, err)
			}
			if werr.Code != tc.code {
				t.Fatalf("code = %d, want %d", werr.Code, tc.code)
			}
			if werr.Message != tc.message {
				t.Fatalf("message = %q, want %q", werr.Message, tc.message)
			}
			if string(werr.Data) != string(tc.data) {
				t.Fatalf("data = %s, want %s", werr.Data, tc.data)
			}
			// The §4.5 sentinel is recoverable across the wire.
			if !errors.Is(err, tc.sentinel) {
				t.Fatalf("errors.Is(err, %v) = false for %v", tc.sentinel, err)
			}
			// A hello error other than the v1 shapes is not a legacy host: the
			// client knows what the host said and must not replace it with the
			// upgrade hint.
			var legacy *ErrLegacyHost
			if errors.As(err, &legacy) {
				t.Fatalf("hello error %d was reported as a v1 host: %v", tc.code, err)
			}
			if strings.Contains(err.Error(), hostapi.LegacyHostHint) {
				t.Fatalf("hello error %d carries the v1 hint: %v", tc.code, err)
			}
		})
	}
}

// TestConnectFailsWhenHelloNeverComes pins the handshake bound: a host that
// accepts the socket and never answers hello must not hang Connect forever. The
// test shortens the 30s helloTimeout through the package's variable seam and
// asserts the connection is torn down, not leaked.
func TestConnectFailsWhenHelloNeverComes(t *testing.T) {
	old := helloTimeout
	helloTimeout = 150 * time.Millisecond
	t.Cleanup(func() { helloTimeout = old })

	h, dir := newScriptedHost(t)
	// The handler answers nothing: the host is wedged before its handshake.
	h.onHello(func(c *scriptedConn, f frame) {})

	start := time.Now()
	_, err := Connect(Options{Dir: dir, Client: "test/1"})
	if err == nil {
		t.Fatal("Connect succeeded although hello was never answered")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("Connect waited %v for an unanswered hello; the handshake bound is not applied", elapsed)
	}
	if !h.connsSnapshot()[0].waitClosed(5 * time.Second) {
		t.Fatal("the connection was left open after the hello timeout")
	}
}
