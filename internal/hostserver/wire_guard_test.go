// This file tests the wire contract of the local transport that is about
// authentication, version negotiation and framing (spec-host-standard-interface
// §4.1, §4.2, §5.1, §5.5; TC-SOCK-001, TC-SOCK-002, TC-SOCK-003, TC-SOCK-008,
// TC-SOCK-014, TC-PROTO-003, TC-PROTO-013, TC-COMPAT-001, TC-COMPAT-007).
//
// Everything here is driven over the socket with hand-written NDJSON, so what is
// asserted is what a client really sees: which code came back, whether the
// connection survived, and whether a refused request left any trace on the host.
package hostserver

import (
	"bufio"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/hostapi"
)

// TestHelloVersionNegotiationCoversEveryForeignVersion pins TC-PROTO-013 and
// TC-SOCK-014 for version 3 as well as 1: any version other than 2 answers
// ERR_VERSION_UNSUPPORTED naming the supported range, then closes the socket,
// and version 2 succeeds on the same host.
func TestHelloVersionNegotiationCoversEveryForeignVersion(t *testing.T) {
	_, dir, socket := startHost(t, testHostOpts{})
	token := tokenOf(t, dir)

	for _, version := range []int{1, 3, 99} {
		t.Run(fmt.Sprintf("version-%d", version), func(t *testing.T) {
			c := dialHost(t, socket)
			c.send(hostapi.NewRequest("h-1", hostapi.MethodHello,
				json.RawMessage(fmt.Sprintf(`{"version":%d,"token":%q}`, version, token))))
			resp, _ := c.await("h-1", 5*time.Second)
			if code := errorCode(t, resp); code != hostapi.ErrCodeVersionUnsupported {
				t.Fatalf("version %d code = %d, want %d", version, code, hostapi.ErrCodeVersionUnsupported)
			}
			// §4.2 puts the supported range in the message; the client shows it.
			msg, _ := resp["error"].(map[string]any)["message"].(string)
			if want := fmt.Sprintf("%d..%d", hostapi.MinVersion, hostapi.Version); !strings.Contains(msg, want) {
				t.Fatalf("version %d message = %q, want it to name the supported range %q", version, msg, want)
			}
			c.expectClosed()
		})
	}

	// Version 2 is the one accepted handshake.
	c := dialHost(t, socket)
	res := c.hello(token)
	if got, _ := res["version"].(float64); int(got) != hostapi.Version {
		t.Fatalf("hello version = %v, want %d", res["version"], hostapi.Version)
	}
}

// TestPreHelloRequestsAreAllUnauthorized pins TC-SOCK-001/TC-SOCK-002: before the
// handshake every request is refused with ERR_UNAUTHORIZED and none of them
// reaches the method table, including an unknown method and a write method that
// would otherwise create a session.
func TestPreHelloRequestsAreAllUnauthorized(t *testing.T) {
	srv, dir, socket := startHost(t, testHostOpts{})
	token := tokenOf(t, dir)

	c := dialHost(t, socket)
	methods := []string{
		hostapi.MethodSessionList,
		hostapi.MethodSessionCreate,
		hostapi.MethodHostStatus,
		"session.nope", // unknown method: still 1001, never -32601
		"permission.decide",
	}
	for i, method := range methods {
		id := fmt.Sprintf("u-%d", i)
		var params json.RawMessage = json.RawMessage(`{}`)
		if method == hostapi.MethodSessionCreate {
			params = mustRaw(map[string]any{"cwd": srv.cfg.StartupCwd})
		}
		resp := c.call(id, method, params)
		if code := errorCode(t, resp); code != hostapi.ErrCodeUnauthorized {
			t.Fatalf("%s before hello code = %d, want %d", method, code, hostapi.ErrCodeUnauthorized)
		}
	}

	// The connection is still usable: hello now, and nothing was dispatched in
	// the meantime — no session exists and the factory was never asked to build
	// one.
	c.hello(token)
	status := resultOf(t, c.call("s-1", hostapi.MethodHostStatus, nil))
	if n, _ := status["sessions"].(float64); n != 0 {
		t.Fatalf("host.status sessions = %v after refused creates, want 0", status["sessions"])
	}
	if got := srv.mgr.Stats().Sessions; got != 0 {
		t.Fatalf("manager reports %d live sessions after refused creates, want 0", got)
	}
}

// TestPreHelloBatchIsRefusedPerItem pins that a batch sent before hello answers
// every request item with ERR_UNAUTHORIZED (notifications stay unanswered) and
// dispatches nothing.
func TestPreHelloBatchIsRefusedPerItem(t *testing.T) {
	_, dir, socket := startHost(t, testHostOpts{})
	c := dialHost(t, socket)
	c.sendRaw(string(mustRaw([]any{
		hostapi.NewRequest("b-1", hostapi.MethodHostStatus, json.RawMessage(`{}`)),
		map[string]any{"jsonrpc": "2.0", "method": hostapi.MethodSessionList, "params": map[string]any{}},
		hostapi.NewRequest("b-2", "session.nope", json.RawMessage(`{}`)),
	})))
	v, err := c.readValue(5 * time.Second)
	if err != nil {
		t.Fatalf("read pre-hello batch response: %v", err)
	}
	arr, ok := v.([]any)
	if !ok {
		t.Fatalf("pre-hello batch response is not an array: %v", v)
	}
	if len(arr) != 2 {
		t.Fatalf("batch response has %d items, want 2 (the notification is not answered): %v", len(arr), arr)
	}
	for i, item := range arr {
		if code := errorCode(t, item.(map[string]any)); code != hostapi.ErrCodeUnauthorized {
			t.Fatalf("batch item %d code = %d, want %d", i, code, hostapi.ErrCodeUnauthorized)
		}
	}
	// Still unauthenticated afterwards: a later request is refused too.
	if code := errorCode(t, c.call("x-1", hostapi.MethodHostStatus, nil)); code != hostapi.ErrCodeUnauthorized {
		t.Fatalf("request after the refused batch code = %d, want %d", code, hostapi.ErrCodeUnauthorized)
	}
	// And hello still works on the same connection.
	c.hello(tokenOf(t, dir))
}

// TestBatchRejectsMalformedShapesAndSkipsNotifications pins TC-PROTO-004 on the
// socket: an empty batch, a batch over the 64-item cap, a batch mixing a
// response object, and a batch whose only member is a notification.
func TestBatchRejectsMalformedShapesAndSkipsNotifications(t *testing.T) {
	_, dir, socket := startHost(t, testHostOpts{})
	c := dialHost(t, socket)
	c.hello(tokenOf(t, dir))

	t.Run("empty-array", func(t *testing.T) {
		c.sendRaw(`[]`)
		msg, err := c.read(5 * time.Second)
		if err != nil {
			t.Fatalf("read empty-batch response: %v", err)
		}
		if code := errorCode(t, msg); code != hostapi.CodeInvalidRequest {
			t.Fatalf("empty batch code = %d, want %d", code, hostapi.CodeInvalidRequest)
		}
	})

	t.Run("over-cap", func(t *testing.T) {
		items := make([]hostapi.Request, 0, hostapi.MaxBatch+1)
		for i := 0; i < hostapi.MaxBatch+1; i++ {
			items = append(items, hostapi.NewRequest(fmt.Sprintf("o-%d", i), hostapi.MethodHostStatus, json.RawMessage(`{}`)))
		}
		c.sendRaw(string(mustRaw(items)))
		msg, err := c.read(5 * time.Second)
		if err != nil {
			t.Fatalf("read over-cap batch response: %v", err)
		}
		if code := errorCode(t, msg); code != hostapi.CodeInvalidRequest {
			t.Fatalf("over-cap batch code = %d, want %d", code, hostapi.CodeInvalidRequest)
		}
	})

	t.Run("response-inside-batch", func(t *testing.T) {
		c.sendRaw(string(mustRaw([]any{
			hostapi.NewRequest("m-1", hostapi.MethodHostStatus, json.RawMessage(`{}`)),
			map[string]any{"jsonrpc": "2.0", "id": "srv-1", "result": map[string]any{"allow": true}},
		})))
		msg, err := c.read(5 * time.Second)
		if err != nil {
			t.Fatalf("read mixed batch response: %v", err)
		}
		if code := errorCode(t, msg); code != hostapi.CodeInvalidRequest {
			t.Fatalf("mixed batch code = %d, want %d", code, hostapi.CodeInvalidRequest)
		}
	})

	t.Run("notification-only-batch", func(t *testing.T) {
		// A batch of only notifications has nothing to answer; the host must not
		// write an empty array (no response at all), and the next request still
		// works.
		c.sendRaw(string(mustRaw([]any{
			map[string]any{"jsonrpc": "2.0", "method": hostapi.MethodSessionList, "params": map[string]any{}},
		})))
		resp := c.call("after-notes", hostapi.MethodHostStatus, nil)
		resultOf(t, resp)
	})
}

// TestClientNotificationIsIgnoredWithoutResponse pins §4.1: a client request
// without an id is ignored and produces no response, and it does not run.
func TestClientNotificationIsIgnoredWithoutResponse(t *testing.T) {
	_, dir, socket := startHost(t, testHostOpts{})
	c := dialHost(t, socket)
	c.hello(tokenOf(t, dir))

	c.sendRaw(`{"jsonrpc":"2.0","method":"host.status","params":{}}`)
	// The next frame read must be the response to the request below, not an
	// answer to the notification.
	c.send(hostapi.NewRequest("c-1", hostapi.MethodHostStatus, json.RawMessage(`{}`)))
	resp, notes := c.await("c-1", 5*time.Second)
	resultOf(t, resp)
	if len(notes) != 0 {
		t.Fatalf("an extra frame was sent for the client notification: %v", notes)
	}
}

// TestLegacyV1MethodsAreGone pins TC-COMPAT-007 at the socket: v1's
// `permission.decide` method and a v1 REST-style path encoded as a method name
// are simply unknown methods. They answer -32601 and never touch the session.
func TestLegacyV1MethodsAreGone(t *testing.T) {
	_, dir, socket := startHost(t, testHostOpts{})
	c := dialHost(t, socket)
	c.hello(tokenOf(t, dir))

	for _, method := range []string{"permission.decide", "/v1/rpc", "/v1/sessions", "session.promptAsync"} {
		resp := c.call("legacy-"+strings.ReplaceAll(method, "/", "_"), method, json.RawMessage(`{}`))
		if code := errorCode(t, resp); code != hostapi.CodeMethodNotFound {
			t.Fatalf("%s code = %d, want %d", method, code, hostapi.CodeMethodNotFound)
		}
	}
	// The connection survived every one of them.
	resultOf(t, c.call("c-1", hostapi.MethodHostStatus, nil))
}

// TestLinesWithEscapedNewlinesAndLargePayloadsRoundTrip pins TC-SOCK-003's
// framing half: JSON escapes a newline inside a string, so one message is
// always exactly one line, and a large payload (well past the read buffer)
// still decodes.
func TestLinesWithEscapedNewlinesAndLargePayloadsRoundTrip(t *testing.T) {
	srv, dir, socket := startHost(t, testHostOpts{})
	c := dialHost(t, socket)
	c.hello(tokenOf(t, dir))

	create := resultOf(t, c.call("c-1", hostapi.MethodSessionCreate, map[string]any{"cwd": srv.cfg.StartupCwd}))
	sessionID, _ := create["session"].(map[string]any)["id"].(string)

	// A prompt carrying embedded newlines and a payload larger than the 64 KiB
	// read buffer: it must arrive as one line and be accepted intact.
	body := "first line\nsecond line\n" + strings.Repeat("x", 200<<10)
	resp := c.call("c-2", hostapi.MethodSessionPrompt, map[string]any{
		"sessionId": sessionID, "text": body, "clientPromptID": "p-large",
	})
	resultOf(t, resp)
	if got := srv.mgr.Stats().Prompts; got != 1 {
		t.Fatalf("prompts accepted = %d, want 1", got)
	}
}

// TestMalformedFramesKeepAnsweringParseErrors pins TC-SOCK-008: garbage lines
// answer -32700 with a null id and the connection stays open — the client can
// keep talking afterwards.
func TestMalformedFramesKeepAnsweringParseErrors(t *testing.T) {
	_, dir, socket := startHost(t, testHostOpts{})
	c := dialHost(t, socket)
	c.hello(tokenOf(t, dir))

	for _, garbage := range []string{`{not json`, `"just a string"`, `42`, `{`} {
		c.sendRaw(garbage)
		msg, err := c.read(5 * time.Second)
		if err != nil {
			t.Fatalf("read parse error for %q: %v", garbage, err)
		}
		if code := errorCode(t, msg); code != hostapi.CodeParse && code != hostapi.CodeInvalidRequest {
			t.Fatalf("garbage %q code = %d, want -32700 or -32600", garbage, code)
		}
		if id, ok := msg["id"]; ok && id != nil {
			t.Fatalf("garbage %q answered with id %v, want null", garbage, id)
		}
	}
	resultOf(t, c.call("c-1", hostapi.MethodHostStatus, nil))
}

// TestReadLineEnforcesTheFrameCap pins the NDJSON line reader directly: the cap
// is counted on the whole line (terminator included), an over-long line is
// reported without being buffered, and a final line without a terminator is
// still a message.
func TestReadLineEnforcesTheFrameCap(t *testing.T) {
	const max = 16
	cases := []struct {
		name    string
		input   string
		want    string
		tooLong bool
	}{
		{name: "short-line", input: "hello\n", want: "hello"},
		{name: "at-the-cap", input: strings.Repeat("a", max) + "\n", want: strings.Repeat("a", max)},
		{name: "one-over-the-cap", input: strings.Repeat("a", max+1) + "\n", tooLong: true},
		{name: "far-over-the-cap", input: strings.Repeat("a", max*8) + "\n", tooLong: true},
		{name: "no-terminator", input: "tail", want: "tail"},
		{name: "crlf", input: "line\r\n", want: "line"},
		{name: "empty-line", input: "\n", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			br := bufio.NewReaderSize(strings.NewReader(tc.input), 8)
			line, tooLong, err := readLine(br, max)
			if err != nil {
				t.Fatalf("readLine(%q): %v", tc.input, err)
			}
			if tooLong != tc.tooLong {
				t.Fatalf("readLine(%q) tooLong = %v, want %v", tc.input, tooLong, tc.tooLong)
			}
			if tc.tooLong {
				return
			}
			if string(line) != tc.want {
				t.Fatalf("readLine(%q) = %q, want %q", tc.input, string(line), tc.want)
			}
		})
	}
}

// TestOversizedFrameErrorNamesTheConfiguredCap pins that the
// ERR_PAYLOAD_TOO_LARGE answer carries the limit it enforced, so an operator can
// tell a protocol default from a configured one.
func TestOversizedFrameErrorNamesTheConfiguredCap(t *testing.T) {
	const max = 2048
	_, dir, socket := startHost(t, testHostOpts{maxFrameSize: max})
	c := dialHost(t, socket)
	c.hello(tokenOf(t, dir))

	if _, err := c.nc.Write([]byte(strings.Repeat("z", max*2) + "\n")); err != nil {
		t.Fatalf("write oversized line: %v", err)
	}
	msg, err := c.read(5 * time.Second)
	if err != nil {
		t.Fatalf("read payload-too-large error: %v", err)
	}
	if code := errorCode(t, msg); code != hostapi.ErrCodePayloadTooLarge {
		t.Fatalf("oversized frame code = %d, want %d", code, hostapi.ErrCodePayloadTooLarge)
	}
	text, _ := msg["error"].(map[string]any)["message"].(string)
	if !strings.Contains(text, fmt.Sprintf("%d", max)) {
		t.Fatalf("oversized frame message = %q, want it to name the configured cap %d", text, max)
	}
	c.expectClosed()
}

// TestHelloTokenGuardFailsClosedWhenTheHostHasNoToken pins n1: TokenMatches
// compares two empty strings as equal by construction, so a host that never
// wrote a token must refuse every hello rather than admit the empty one. The
// guard is tested directly because a listening host always has a token.
func TestHelloTokenGuardFailsClosedWhenTheHostHasNoToken(t *testing.T) {
	cases := []struct {
		name     string
		host     string
		present  string
		accepted bool
	}{
		{name: "both-empty", host: "", present: "", accepted: false},
		{name: "empty-host-any-token", host: "", present: "x", accepted: false},
		{name: "token-without-host-token", host: "", present: "secret", accepted: false},
		{name: "exact-match", host: "secret", present: "secret", accepted: true},
		{name: "wrong-token", host: "secret", present: "other", accepted: false},
		{name: "empty-presented", host: "secret", present: "", accepted: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := helloTokenValid(tc.host, tc.present); got != tc.accepted {
				t.Fatalf("helloTokenValid(%q, %q) = %v, want %v", tc.host, tc.present, got, tc.accepted)
			}
		})
	}
}
