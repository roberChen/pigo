// This file tests the server→client reverse requests (permission.request and
// ask.request) over the HTTP+SSE transport: delivery to the owner's control
// stream only, the unsequenced SSE framing, the pure-response POST that settles
// a pending request, the 204 rule for unknown, duplicate and cross-lease
// answers, and the fail-closed rule of a ticket-only stream
// (spec-host-standard-interface §4.7, §5.2, TC-HTTP-013, TC-HTTP-028,
// TC-PERM-012).
package hosthttp

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
)

// agenthostRunStarted builds the run.started event the tests publish.
func agenthostRunStarted(runID, prompt string) agenthost.RunStarted {
	return agenthost.RunStarted{RunID: runID, Prompt: prompt}
}

// readReverseRequest reads the next data frame and decodes it as a reverse
// request, asserting the unsequenced framing of §5.2.
func readReverseRequest(t *testing.T, f *streamFixture) reverseRequest {
	t.Helper()
	frame := f.stream.nextData(streamExitTimeout)
	assertNoIDLine(t, frame)
	rr := decodeReverseRequest(t, frame)
	if rr.JSONRPC != hostapi.JSONRPCVersion {
		t.Fatalf("reverse request jsonrpc %q, want %q", rr.JSONRPC, hostapi.JSONRPCVersion)
	}
	if !strings.HasPrefix(rr.ID, "srv-") {
		t.Fatalf("reverse request id %q, want a server-generated srv- id", rr.ID)
	}
	return rr
}

// postResponse sends one pure JSON-RPC response POST and requires the 204.
func (e *testEnv) postResponse(t *testing.T, token, lease string, body []byte) {
	t.Helper()
	resp, got := e.do(t, http.MethodPost, "/v2/rpc", body, rpcHeaders(token, lease))
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("POST the reverse response: HTTP %d, want 204 (%s)", resp.StatusCode, truncate(got, 160))
	}
	if len(got) != 0 {
		t.Fatalf("POST the reverse response: body %q, want empty", got)
	}
}

// TestReversePermissionRoundTrip covers the full permission exchange: the
// request reaches the owner stream, the response POST advances the Approver, and
// a duplicate answer is still a 204.
func TestReversePermissionRoundTrip(t *testing.T) {
	env := newTestEnv(t)
	f := openOwnerStream(t, env)

	outcome := env.startPermission(t, 0, "call-1", "bash")
	rr := readReverseRequest(t, f)
	if rr.Method != hostapi.MethodPermissionRequest {
		t.Fatalf("reverse request method %q, want %q", rr.Method, hostapi.MethodPermissionRequest)
	}
	var params hostapi.WirePermissionRequest
	if err := json.Unmarshal(rr.Params, &params); err != nil {
		t.Fatalf("decode the permission request: %v", err)
	}
	if params.SessionID != f.sessionID {
		t.Fatalf("permission request sessionId %q, want %q", params.SessionID, f.sessionID)
	}
	if "srv-"+params.RequestID != rr.ID {
		t.Fatalf("permission request id %q does not match requestId %q", rr.ID, params.RequestID)
	}
	if params.CallID != "call-1" || params.ToolName != "bash" {
		t.Fatalf("permission request call/tool %q/%q, want call-1/bash", params.CallID, params.ToolName)
	}
	if params.Cwd != env.cwd {
		t.Fatalf("permission request cwd %q, want the session cwd %q", params.Cwd, env.cwd)
	}
	if params.TimeoutMs <= 0 {
		t.Fatalf("permission request timeoutMs %d, want a positive timeout", params.TimeoutMs)
	}

	// The operator allows it, once.
	body := postResponseBody(rr.ID, hostapi.WirePermissionResponse{Allow: true, Always: false}, nil)
	env.postResponse(t, env.ownerToken, f.lease, body)

	select {
	case res := <-outcome:
		if res.err != nil {
			t.Fatalf("the Approver returned an error: %v", res.err)
		}
		if !res.allow || res.always {
			t.Fatalf("the Approver returned %+v, want allow without always", res)
		}
	case <-time.After(streamExitTimeout):
		t.Fatal("the Approver did not return after the response")
	}

	// A duplicate answer is accepted like any other unknown response: 204.
	env.postResponse(t, env.ownerToken, f.lease, body)

	// The stream is still healthy: the next event arrives.
	env.emit(t, 0, agenthostRunStarted("r-after", "after the permission"))
	frame := f.stream.nextData(streamExitTimeout)
	n := decodeNotification(t, frame)
	assertEventType(t, frame, n, hostapi.EventTypeRunStarted)
}

// TestReverseAskRoundTrip covers the ask exchange: the question reaches the
// owner stream and the typed answer comes back through the Prompter.
func TestReverseAskRoundTrip(t *testing.T) {
	env := newTestEnv(t)
	f := openOwnerStream(t, env)

	outcome := env.startAsk(t, 0, "ship it?")
	rr := readReverseRequest(t, f)
	if rr.Method != hostapi.MethodAskRequest {
		t.Fatalf("reverse request method %q, want %q", rr.Method, hostapi.MethodAskRequest)
	}
	var params hostapi.WireAskRequest
	if err := json.Unmarshal(rr.Params, &params); err != nil {
		t.Fatalf("decode the ask request: %v", err)
	}
	if params.SessionID != f.sessionID || "srv-"+params.RequestID != rr.ID {
		t.Fatalf("ask request %+v does not match the frame id %q", params, rr.ID)
	}
	if len(params.Questions) != 1 || params.Questions[0].Question != "ship it?" {
		t.Fatalf("ask questions %+v, want one 'ship it?' question", params.Questions)
	}

	body := postResponseBody(rr.ID, hostapi.WireAskResponse{
		Answers: []hostapi.WireAskAnswer{{Selected: []string{"yes"}}},
	}, nil)
	env.postResponse(t, env.ownerToken, f.lease, body)

	select {
	case res := <-outcome:
		if res.err != nil {
			t.Fatalf("the Prompter returned an error: %v", res.err)
		}
		if len(res.response.Answers) != 1 {
			t.Fatalf("the Prompter returned %d answers, want 1", len(res.response.Answers))
		}
		if len(res.response.Answers[0].Selected) != 1 || res.response.Answers[0].Selected[0] != "yes" {
			t.Fatalf("the Prompter answer %+v, want the selected yes", res.response.Answers[0])
		}
	case <-time.After(streamExitTimeout):
		t.Fatal("the Prompter did not return after the response")
	}
}

// TestReverseRequestOnlyOnOwnerStream covers the delivery rule: a reverse
// request goes to the owner's control subscription and never to an observer's,
// and an observer's answer is ignored (§4.7, TC-PERM-012).
func TestReverseRequestOnlyOnOwnerStream(t *testing.T) {
	env := newTestEnv(t)
	owner := openOwnerStream(t, env)
	observer := openObserverStream(t, env, owner.sessionID)
	env.drainStreamExits()

	outcome := env.startPermission(t, 0, "call-9", "write_file")

	// The owner receives the request.
	rr := readReverseRequest(t, owner)
	if rr.Method != hostapi.MethodPermissionRequest {
		t.Fatalf("reverse request method %q, want %q", rr.Method, hostapi.MethodPermissionRequest)
	}

	// The observer stream receives nothing: no frame at all before the heartbeat
	// interval (15s), and the timeout closes that stream from the client side.
	if frame, err := observer.stream.next(200 * time.Millisecond); err == nil {
		t.Fatalf("the observer stream received a frame it should never see: %+v", frame)
	}
	env.waitStreamExit(t, streamExitTimeout, "client-gone")

	// The observer's answer, even with a valid Bearer and its own lease, does not
	// settle the request: 204 with no effect.
	env.postResponse(t, env.observerToken, observer.lease, postResponseBody(rr.ID,
		hostapi.WirePermissionResponse{Allow: true}, nil))
	select {
	case res := <-outcome:
		t.Fatalf("the observer's answer settled the request: %+v", res)
	case <-time.After(150 * time.Millisecond):
	}

	// The owner's answer does.
	env.postResponse(t, env.ownerToken, owner.lease, postResponseBody(rr.ID,
		hostapi.WirePermissionResponse{Allow: true, Always: true}, nil))
	select {
	case res := <-outcome:
		if res.err != nil {
			t.Fatalf("the Approver returned an error: %v", res.err)
		}
		if !res.allow || !res.always {
			t.Fatalf("the Approver returned %+v, want allow + always", res)
		}
	case <-time.After(streamExitTimeout):
		t.Fatal("the owner's answer did not settle the Approver")
	}
}

// TestReverseCrossLeaseResponseIgnored covers the lease binding of answers: a
// response posted without a lease, or with a lease of another principal, is a
// 204 that changes nothing; the request stays pending until the owner answers.
func TestReverseCrossLeaseResponseIgnored(t *testing.T) {
	env := newTestEnv(t)
	f := openOwnerStream(t, env)
	observerLease := env.observerLease(t)

	outcome := env.startPermission(t, 0, "call-7", "bash")
	rr := readReverseRequest(t, f)
	answer := postResponseBody(rr.ID, hostapi.WirePermissionResponse{Allow: true}, nil)

	// No lease at all: 204, ignored (the transport cannot bind the answer).
	env.postResponse(t, env.ownerToken, "", answer)
	// Another principal's lease: 204, ignored.
	env.postResponse(t, env.observerToken, observerLease, answer)
	// The observer token with the owner's lease: 204, ignored.
	env.postResponse(t, env.observerToken, f.lease, answer)

	select {
	case res := <-outcome:
		t.Fatalf("a forged answer settled the request: %+v", res)
	case <-time.After(150 * time.Millisecond):
	}

	// The owner's own answer settles it.
	env.postResponse(t, env.ownerToken, f.lease, answer)
	select {
	case res := <-outcome:
		if res.err != nil || !res.allow {
			t.Fatalf("the Approver returned %+v, want allow", res)
		}
	case <-time.After(streamExitTimeout):
		t.Fatal("the owner's answer did not settle the Approver")
	}

	// A late duplicate is still a 204.
	env.postResponse(t, env.ownerToken, f.lease, answer)
}

// TestReverseTicketOnlyStreamFailsClosed covers the ticket-only rule: the stream
// cannot answer reverse requests, so the transport settles each one fail-closed
// without writing it, the frame is not shown to the client, and the stream keeps
// delivering events (§5.2, TC-HTTP-028).
func TestReverseTicketOnlyStreamFailsClosed(t *testing.T) {
	env := newTestEnv(t)
	lease := env.ownerLease(t)
	created := env.createSession(t, env.ownerToken, lease)
	tk := env.issueTicket(t, env.ownerToken, lease, created.Session.ID, created.SubscriptionID)

	stream := openSSE(t, env.client, env.baseURL(),
		"/v2/events?subscription="+created.SubscriptionID+"&ticket="+url.QueryEscape(tk.Ticket), nil)
	readyFrame := stream.nextData(streamExitTimeout)
	ready := decodeNotification(t, readyFrame)
	assertEventType(t, readyFrame, ready, hostapi.EventTypeStreamReady)

	outcome := env.startPermission(t, 0, "call-ticket", "bash")
	select {
	case res := <-outcome:
		if res.err == nil {
			t.Fatalf("the ticket-only stream let an approval through: %+v", res)
		}
		if res.allow {
			t.Fatalf("the fail-closed answer allowed the tool: %+v", res)
		}
	case <-time.After(streamExitTimeout):
		t.Fatal("the ticket-only stream did not settle the reverse request fail-closed")
	}

	// The request was never written to the stream: the next data frame is a
	// normal event, not a reverse request.
	env.emit(t, 0, agenthostRunStarted("r-ticket", "after the refused request"))
	frame := stream.nextData(streamExitTimeout)
	if strings.Contains(frame.Data, `"id":"srv-`) {
		t.Fatalf("the ticket-only stream was sent a reverse request: %s", truncate([]byte(frame.Data), 160))
	}
	n := decodeNotification(t, frame)
	assertEventType(t, frame, n, hostapi.EventTypeRunStarted)
}
