// This file tests GET /v2/events: the SSE handshake, sequenced framing and ids,
// authorization (Bearer, ticket, scope, tombstone), the take-over of a
// reconnecting stream, the Last-Event-ID replay window and its resync refusals,
// the queue-overflow resync, the heartbeat, the write-failure rule and the
// registration release on every exit path
// (spec-host-standard-interface §4.4, §4.7, §5.2, TC-HTTP-008/009/011/012/013/
// 014/019/020/022/025/027/028).
package hosthttp

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostmanager"
)

// streamFixture is one open SSE stream plus the identifiers the tests assert on.
type streamFixture struct {
	env       *testEnv
	token     string
	lease     string
	sessionID string
	subID     string
	epoch     string
	stream    *sseClient
	ready     hostapi.WireStreamReadyData
}

// boolPtr returns a pointer to b, for the optional *bool params fields.
func boolPtr(b bool) *bool { return &b }

// openOwnerStream creates a session on a fresh owner lease and opens the SSE
// stream of the subscription session.create returned.
func openOwnerStream(t *testing.T, env *testEnv) *streamFixture {
	t.Helper()
	lease := env.ownerLease(t)
	created := env.createSession(t, env.ownerToken, lease)
	return openStreamFor(t, env, env.ownerToken, lease, created.Session.ID, created.SubscriptionID, created.Epoch, nil)
}

// openObserverStream attaches an observer to the session and opens its own
// stream (a separate subscription, role observer).
func openObserverStream(t *testing.T, env *testEnv, sessionID string) *streamFixture {
	t.Helper()
	lease := env.observerLease(t)
	resRaw := env.mustRPC(t, env.observerToken, lease, hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{
		SessionID: sessionID,
		Mode:      hostapi.ResumeModeObserver,
		Subscribe: boolPtr(true),
	})
	var res hostapi.WireResumeResult
	if err := json.Unmarshal(resRaw, &res); err != nil {
		t.Fatalf("decode session.resume: %v", err)
	}
	if res.SubscriptionID == "" {
		t.Fatalf("observer session.resume returned no subscriptionId")
	}
	if res.Role != hostapi.RoleObserver {
		t.Fatalf("observer session.resume role %q, want observer", res.Role)
	}
	return openStreamFor(t, env, env.observerToken, lease, sessionID, res.SubscriptionID, res.Epoch, nil)
}

// openStreamFor opens GET /v2/events?subscription=<subID> and consumes the
// stream.ready handshake. extra holds additional request headers (Last-Event-ID).
func openStreamFor(t *testing.T, env *testEnv, token, lease, sessionID, subID, epoch string, extra map[string]string) *streamFixture {
	t.Helper()
	headers := streamAuthHeader(token, lease)
	for k, v := range extra {
		headers[k] = v
	}
	stream := openSSE(t, env.client, env.baseURL(), "/v2/events?subscription="+url.QueryEscape(subID), headers)
	f := &streamFixture{
		env: env, token: token, lease: lease,
		sessionID: sessionID, subID: subID, epoch: epoch,
		stream: stream,
	}
	ready := stream.nextData(streamExitTimeout)
	if stream.retry != "2000" {
		t.Fatalf("the stream did not open with retry: 2000 (got %q)", stream.retry)
	}
	n := decodeNotification(t, ready)
	assertEventType(t, ready, n, hostapi.EventTypeStreamReady)
	assertNoIDLine(t, ready)
	if n.Params.Seq != 0 || n.Params.Epoch != "" {
		t.Fatalf("stream.ready carries epoch %q seq %d, want an unsequenced control frame", n.Params.Epoch, n.Params.Seq)
	}
	if err := json.Unmarshal(n.Params.Data, &f.ready); err != nil {
		t.Fatalf("decode stream.ready: %v", err)
	}
	if f.ready.SubscriptionID != subID {
		t.Fatalf("stream.ready subscriptionId %q, want %q", f.ready.SubscriptionID, subID)
	}
	if f.epoch == "" {
		f.epoch = f.ready.Epoch
	}
	if f.ready.Epoch != f.epoch {
		t.Fatalf("stream.ready epoch %q, want %q", f.ready.Epoch, f.epoch)
	}
	return f
}

// nextEvent reads the next data frame and decodes it as an event notification.
func (f *streamFixture) nextEvent() (sseFrame, wireNotification) {
	f.env.t.Helper()
	frame := f.stream.nextData(streamExitTimeout)
	return frame, decodeNotification(f.env.t, frame)
}

// expectEvent reads frames until the wanted event type arrives (skipping other
// events and heartbeats) and returns it.
func (f *streamFixture) expectEvent(want string) (sseFrame, wireNotification) {
	f.env.t.Helper()
	deadline := time.Now().Add(streamExitTimeout)
	for {
		frame := f.stream.nextData(time.Until(deadline))
		n := decodeNotification(f.env.t, frame)
		if n.Params.Type == want {
			return frame, n
		}
	}
}

// emitAndRead emits one agenthost event and asserts the next wire event is
// want, sequenced with the expected id line.
func (f *streamFixture) emitAndRead(ev agenthost.Event, want string) wireNotification {
	f.env.t.Helper()
	f.env.emit(f.env.t, 0, ev)
	frame, n := f.nextEvent()
	assertEventType(f.env.t, frame, n, want)
	assertSequencedID(f.env.t, frame, n)
	if n.Params.Epoch != f.epoch {
		f.env.t.Fatalf("%s epoch %q, want %q", want, n.Params.Epoch, f.epoch)
	}
	return n
}

// TestStreamHandshakeAndFraming covers the SSE contract: retry first, an
// unsequenced stream.ready, then sequenced events with `id: <epoch>:<seq>`, no
// `event:` field anywhere, and the JSON envelope of each event.
func TestStreamHandshakeAndFraming(t *testing.T) {
	env := newTestEnv(t)
	f := openOwnerStream(t, env)

	if f.ready.FromSeq != 1 || f.ready.LastSeq != 0 {
		t.Fatalf("fresh stream.ready fromSeq %d lastSeq %d, want 1 and 0", f.ready.FromSeq, f.ready.LastSeq)
	}
	if f.ready.EventsTruncated {
		t.Fatal("a fresh stream.ready claims eventsTruncated")
	}
	if !strings.HasPrefix(f.ready.Epoch, "e") && f.ready.Epoch == "" {
		t.Fatalf("stream.ready epoch %q is empty", f.ready.Epoch)
	}

	// run.started (seq 1)
	start := f.emitAndRead(agenthost.RunStarted{RunID: "r1", Prompt: "hello"}, hostapi.EventTypeRunStarted)
	if start.Params.Seq != 1 || start.Params.RunID != "r1" || start.Params.SessionID != f.sessionID {
		t.Fatalf("run.started params %+v, want seq 1 runId r1 sessionId %q", start.Params, f.sessionID)
	}
	if !strings.Contains(string(start.Params.Data), `"prompt":"hello"`) {
		t.Fatalf("run.started data %s, want the prompt", start.Params.Data)
	}

	// text.delta (seq 2)
	delta := f.emitAndRead(agenthost.TextDelta{RunID: "r1", Delta: "hi"}, hostapi.EventTypeTextDelta)
	if delta.Params.Seq != 2 {
		t.Fatalf("text.delta seq %d, want 2", delta.Params.Seq)
	}

	// tool.start (seq 3)
	tool := f.emitAndRead(agenthost.ToolStart{RunID: "r1", ID: "call-1", Name: "bash", RawArgs: `{"cmd":"ls"}`}, hostapi.EventTypeToolStart)
	if tool.Params.Seq != 3 {
		t.Fatalf("tool.start seq %d, want 3", tool.Params.Seq)
	}
	if !strings.Contains(string(tool.Params.Data), `"name":"bash"`) {
		t.Fatalf("tool.start data %s, want the tool name", tool.Params.Data)
	}

	// A second emission after the read loop shows the ids keep counting.
	four := f.emitAndRead(agenthost.ToolEnd{RunID: "r1", ID: "call-1", OK: true, Result: "ok"}, hostapi.EventTypeToolEnd)
	if four.Params.Seq != 4 {
		t.Fatalf("tool.end seq %d, want 4", four.Params.Seq)
	}
}

// TestStreamHeartbeat covers the keep-alive: with a short heartbeat interval a
// quiet stream sends `: ping` comments and the stream stays open.
func TestStreamHeartbeat(t *testing.T) {
	env := newTestEnv(t, func(ec *envConfig) {
		ec.server = func(c *Config) {
			c.HeartbeatInterval = 30 * time.Millisecond
		}
	})
	f := openOwnerStream(t, env)
	for i := 0; i < 2; i++ {
		frame, err := f.stream.next(streamExitTimeout)
		if err != nil {
			t.Fatalf("waiting for heartbeat %d: %v", i, err)
		}
		if frame.Comment != "ping" || frame.Data != "" {
			t.Fatalf("heartbeat frame %+v, want a bare `: ping` comment", frame)
		}
	}
	// The stream is still usable after the heartbeats.
	f.emitAndRead(agenthost.RunStarted{RunID: "r2", Prompt: "still here"}, hostapi.EventTypeRunStarted)
}

// TestStreamRequestValidation covers the 400 and 401 answers of /v2/events: a
// missing subscription, and the afterSeq query parameter that is refused in any
// case and with any value (§5.2).
func TestStreamRequestValidation(t *testing.T) {
	env := newTestEnv(t)
	lease := env.ownerLease(t)
	created := env.createSession(t, env.ownerToken, lease)

	for _, path := range []string{
		"/v2/events",
		"/v2/events?subscription=",
		"/v2/events?subscription=" + url.QueryEscape(created.SubscriptionID) + "&afterSeq=0",
		"/v2/events?subscription=" + url.QueryEscape(created.SubscriptionID) + "&afterSeq=5",
		"/v2/events?subscription=" + url.QueryEscape(created.SubscriptionID) + "&afterSeq=",
		"/v2/events?subscription=" + url.QueryEscape(created.SubscriptionID) + "&AFTERSEQ=3",
		"/v2/events?subscription=" + url.QueryEscape(created.SubscriptionID) + "&AfterSeq=3",
	} {
		resp, body := env.do(t, http.MethodGet, path, nil, authHeader(env.ownerToken))
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("GET %s: HTTP %d, want 400 (%s)", path, resp.StatusCode, body)
		}
		if bytes.Contains(body, []byte(created.SubscriptionID)) {
			t.Fatalf("GET %s: the 400 body echoes the subscription id", path)
		}
	}

	// A subscription without any credential is a 401, even for an existing id.
	resp, body := env.do(t, http.MethodGet, "/v2/events?subscription="+url.QueryEscape(created.SubscriptionID), nil, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET /v2/events without a credential: HTTP %d, want 401 (%s)", resp.StatusCode, body)
	}
	assertNoSecret(t, "the 401 answer", body, resp.Header, env.ownerToken, env.observerToken)
}

// TestStreamBearerScope covers the 401/403/410 split of the Bearer path: an
// unknown subscription and another principal's subscription are both 403 (no
// existence leak), and a removed subscription is 410 (TC-HTTP-009).
func TestStreamBearerScope(t *testing.T) {
	env := newTestEnv(t)
	f := openOwnerStream(t, env)

	// Unknown subscription id: 403, identical to a scope mismatch.
	resp, unknownBody := env.do(t, http.MethodGet, "/v2/events?subscription=sub_does_not_exist", nil, streamAuthHeader(env.ownerToken, f.lease))
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("GET /v2/events for an unknown subscription: HTTP %d, want 403 (%s)", resp.StatusCode, unknownBody)
	}

	// A different lease of the same owner principal is a different client
	// (§5.4): it may not open this subscription either, and the refusal is the
	// same uniform 403 as an unknown id.
	otherLease := env.ownerLease(t)
	resp, otherLeaseBody := env.do(t, http.MethodGet, "/v2/events?subscription="+url.QueryEscape(f.subID), nil, streamAuthHeader(env.ownerToken, otherLease))
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("GET /v2/events from another lease of the same principal: HTTP %d, want 403 (%s)", resp.StatusCode, otherLeaseBody)
	}
	if string(otherLeaseBody) != string(unknownBody) {
		t.Fatalf("403 bodies differ: unknown %q vs other lease %q", unknownBody, otherLeaseBody)
	}

	// The observer's token on the owner's subscription: 403, same body.
	resp, wrongRoleBody := env.do(t, http.MethodGet, "/v2/events?subscription="+url.QueryEscape(f.subID), nil, streamAuthHeader(env.observerToken, f.lease))
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("GET /v2/events with the wrong role: HTTP %d, want 403 (%s)", resp.StatusCode, wrongRoleBody)
	}
	if string(unknownBody) != string(wrongRoleBody) {
		t.Fatalf("403 bodies differ: unknown %q vs wrong role %q", unknownBody, wrongRoleBody)
	}

	// Another owner token (a second server's token) is a different principal:
	// still 403. (Owner and observer tokens of this server are the only ones.)
	// An observer subscription refused to the owner token is 403 as well.
	observer := openObserverStream(t, env, f.sessionID)
	resp, wrongOwnerBody := env.do(t, http.MethodGet, "/v2/events?subscription="+url.QueryEscape(observer.subID), nil, streamAuthHeader(env.ownerToken, observer.lease))
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("GET the observer stream with the owner token: HTTP %d, want 403 (%s)", resp.StatusCode, wrongOwnerBody)
	}
	if string(wrongOwnerBody) != string(unknownBody) {
		t.Fatalf("403 bodies differ: unknown %q vs wrong principal %q", unknownBody, wrongOwnerBody)
	}

	// After the session closes the subscription is tombstoned: 410 Gone.
	f.stream.close()
	env.waitStreamExit(t, streamExitTimeout, "client-gone")
	status, closeResp := env.rpcCall(t, env.ownerToken, f.lease, hostapi.MethodSessionClose,
		hostapi.WireSessionIDParams{SessionID: f.sessionID})
	if status != http.StatusOK || closeResp.Error != nil {
		t.Fatalf("session.close: HTTP %d, error %+v", status, closeResp.Error)
	}
	resp, goneBody := env.do(t, http.MethodGet, "/v2/events?subscription="+url.QueryEscape(f.subID), nil, streamAuthHeader(f.token, f.lease))
	if resp.StatusCode != http.StatusGone {
		t.Fatalf("GET /v2/events for a removed subscription: HTTP %d, want 410 (%s)", resp.StatusCode, goneBody)
	}
	assertNoSecret(t, "the 410 answer", goneBody, resp.Header, env.ownerToken, env.observerToken)
}

// TestStreamTicketAuth covers the ticket-only stream: a ticket minted through
// host.issueEventTicket opens the stream without a Bearer, an invalid ticket is
// 401, a ticket for another subscription is 403, and a Bearer header always
// wins over the ticket.
func TestStreamTicketAuth(t *testing.T) {
	env := newTestEnv(t)
	lease := env.ownerLease(t)
	created := env.createSession(t, env.ownerToken, lease)
	tk := env.issueTicket(t, env.ownerToken, lease, created.Session.ID, created.SubscriptionID)

	// A ticket-only stream opens and receives events with the same framing.
	path := "/v2/events?subscription=" + url.QueryEscape(created.SubscriptionID) + "&ticket=" + url.QueryEscape(tk.Ticket)
	stream := openSSE(t, env.client, env.baseURL(), path, nil)
	readyFrame := stream.nextData(streamExitTimeout)
	if stream.retry != "2000" {
		t.Fatalf("the ticketed stream did not open with retry: 2000 (got %q)", stream.retry)
	}
	n := decodeNotification(t, readyFrame)
	assertEventType(t, readyFrame, n, hostapi.EventTypeStreamReady)
	assertNoIDLine(t, readyFrame)
	var ready hostapi.WireStreamReadyData
	if err := json.Unmarshal(n.Params.Data, &ready); err != nil {
		t.Fatalf("decode stream.ready: %v", err)
	}
	if ready.SubscriptionID != created.SubscriptionID || ready.Epoch != created.Epoch {
		t.Fatalf("stream.ready %+v, want subscription %q epoch %q", ready, created.SubscriptionID, created.Epoch)
	}
	// The ticket-only stream receives a sequenced event.
	env.emit(t, 0, agenthost.RunStarted{RunID: "r1", Prompt: "ticketed"})
	frame := stream.nextData(streamExitTimeout)
	ev := decodeNotification(t, frame)
	assertEventType(t, frame, ev, hostapi.EventTypeRunStarted)
	assertSequencedID(t, frame, ev)
	stream.close()
	env.waitStreamExit(t, streamExitTimeout, "client-gone")

	// An invalid ticket is a 401, a ticket bound to another subscription is 403.
	resp, body := env.do(t, http.MethodGet, "/v2/events?subscription="+url.QueryEscape(created.SubscriptionID)+"&ticket=not-a-ticket", nil, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET /v2/events with an invalid ticket: HTTP %d, want 401 (%s)", resp.StatusCode, body)
	}
	if strings.Contains(string(body), "not-a-ticket") {
		t.Fatalf("the 401 body echoed the ticket: %q", body)
	}
	resp, body = env.do(t, http.MethodGet, "/v2/events?subscription=sub_other&ticket="+url.QueryEscape(tk.Ticket), nil, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("GET /v2/events with a ticket for another subscription: HTTP %d, want 403 (%s)", resp.StatusCode, body)
	}
	if strings.Contains(string(body), tk.Ticket) {
		t.Fatalf("the 403 body echoed the ticket: %q", body)
	}

	// A Bearer header always wins: with one present the ticket is ignored.
	// Here the Bearer is the observer token, so the owner's subscription is 403
	// even though the ticket is valid.
	resp, body = env.do(t, http.MethodGet, path, nil, authHeader(env.observerToken))
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("GET /v2/events with a valid ticket but a wrong Bearer: HTTP %d, want 403 (%s)", resp.StatusCode, body)
	}

	// A ticket is revoked when its session closes: 401 (not 410).
	env.mustRPC(t, env.ownerToken, lease, hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: created.Session.ID})
	resp, body = env.do(t, http.MethodGet, path, nil, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET /v2/events with a revoked ticket: HTTP %d, want 401 (%s)", resp.StatusCode, body)
	}
}

// TestStreamTakeoverSupersedesOldStream covers the second connection on the
// same subscription: it takes over, the old stream gets resync.required with
// reason "replaced" and closes, and the new stream keeps receiving events.
func TestStreamTakeoverSupersedesOldStream(t *testing.T) {
	env := newTestEnv(t)
	f := openOwnerStream(t, env)
	env.drainStreamExits()

	first := f.stream
	// A second stream for the same subscription takes over.
	second := openSSE(t, env.client, env.baseURL(), "/v2/events?subscription="+url.QueryEscape(f.subID), streamAuthHeader(f.token, f.lease))
	readyFrame := second.nextData(streamExitTimeout)
	ready := decodeNotification(t, readyFrame)
	assertEventType(t, readyFrame, ready, hostapi.EventTypeStreamReady)

	// The old stream is told to resync and ends.
	resyncFrame := first.nextData(streamExitTimeout)
	resync := decodeNotification(t, resyncFrame)
	assertEventType(t, resyncFrame, resync, hostapi.EventTypeResyncRequired)
	assertNoIDLine(t, resyncFrame)
	var rr hostapi.WireResyncRequiredData
	if err := json.Unmarshal(resync.Params.Data, &rr); err != nil {
		t.Fatalf("decode resync.required: %v", err)
	}
	if rr.Reason != hostapi.ResyncReplaced {
		t.Fatalf("resync.required reason %q, want %q", rr.Reason, hostapi.ResyncReplaced)
	}
	if _, err := first.next(streamExitTimeout); err == nil {
		t.Fatal("the superseded stream kept delivering frames")
	}
	env.waitStreamExit(t, streamExitTimeout, "superseded")

	// The new stream receives the live events.
	env.emit(t, 0, agenthost.RunStarted{RunID: "r1", Prompt: "after takeover"})
	frame := second.nextData(streamExitTimeout)
	ev := decodeNotification(t, frame)
	assertEventType(t, frame, ev, hostapi.EventTypeRunStarted)
	assertSequencedID(t, frame, ev)
}

// TestStreamLastEventIDReplay covers the Last-Event-ID reconnect inside the
// window: stream.ready reports the resumed fromSeq/lastSeq and only the
// undelivered events follow (§5.2).
func TestStreamLastEventIDReplay(t *testing.T) {
	env := newTestEnv(t)
	f := openOwnerStream(t, env)
	env.drainStreamExits()

	// Three events delivered and read.
	for i := 1; i <= 3; i++ {
		env.emit(t, 0, agenthost.TextDelta{RunID: "r1", Delta: fmt.Sprintf("d%d", i)})
		frame, n := f.nextEvent()
		assertEventType(t, frame, n, hostapi.EventTypeTextDelta)
		if n.Params.Seq != uint64(i) {
			t.Fatalf("text.delta seq %d, want %d", n.Params.Seq, i)
		}
	}

	// The client drops its connection; the subscription enters the grace.
	f.stream.close()
	env.waitStreamExit(t, streamExitTimeout, "client-gone")

	// One more event is published while the client is away.
	env.emit(t, 0, agenthost.TextDelta{RunID: "r1", Delta: "d4"})

	// The client reconnects with Last-Event-ID = <epoch>:3 and gets seq 4.
	reconnected := openStreamFor(t, env, f.token, f.lease, f.sessionID, f.subID, f.epoch,
		map[string]string{"Last-Event-ID": fmt.Sprintf("%s:%d", f.epoch, 3)})
	if reconnected.ready.FromSeq != 4 || reconnected.ready.LastSeq != 4 {
		t.Fatalf("resumed stream.ready fromSeq %d lastSeq %d, want 4 and 4", reconnected.ready.FromSeq, reconnected.ready.LastSeq)
	}
	if reconnected.ready.EventsTruncated {
		t.Fatal("an in-window resume reported eventsTruncated")
	}
	frame := reconnected.stream.nextData(streamExitTimeout)
	n := decodeNotification(t, frame)
	assertEventType(t, frame, n, hostapi.EventTypeTextDelta)
	assertSequencedID(t, frame, n)
	if n.Params.Seq != 4 {
		t.Fatalf("the resumed stream delivered seq %d, want 4 (and nothing before it)", n.Params.Seq)
	}
	if !strings.Contains(string(n.Params.Data), `"delta":"d4"`) {
		t.Fatalf("the resumed event data %s, want d4", n.Params.Data)
	}
}

// TestStreamLastEventIDRefusals covers the out-of-window resumes: an
// out-of-range seq is a sequence-gap, a foreign epoch is an epoch-mismatch, and
// both answer stream.ready{eventsTruncated:true} followed by resync.required and
// then end the stream (§5.2).
func TestStreamLastEventIDRefusals(t *testing.T) {
	env := newTestEnv(t)
	f := openOwnerStream(t, env)
	env.drainStreamExits()

	for i := 1; i <= 2; i++ {
		env.emit(t, 0, agenthost.TextDelta{RunID: "r1", Delta: fmt.Sprintf("d%d", i)})
		if _, n := f.nextEvent(); n.Params.Seq != uint64(i) {
			t.Fatalf("setup event seq %d, want %d", n.Params.Seq, i)
		}
	}

	cases := []struct {
		lastEventID string
		wantReason  string
	}{
		{fmt.Sprintf("%s:%d", f.epoch, 99), hostapi.ResyncSequenceGap},
		{"foreign-epoch:5", hostapi.ResyncEpochMismatch},
		{"not-a-seq", hostapi.ResyncSequenceGap},
	}
	for _, tc := range cases {
		stream := openSSE(t, env.client, env.baseURL(), "/v2/events?subscription="+url.QueryEscape(f.subID),
			map[string]string{
				"Authorization": "Bearer " + f.token,
				"X-Pigo-Lease":  f.lease,
				"Last-Event-ID": tc.lastEventID,
			})
		readyFrame := stream.nextData(streamExitTimeout)
		ready := decodeNotification(t, readyFrame)
		assertEventType(t, readyFrame, ready, hostapi.EventTypeStreamReady)
		assertNoIDLine(t, readyFrame)
		var readyData hostapi.WireStreamReadyData
		if err := json.Unmarshal(ready.Params.Data, &readyData); err != nil {
			t.Fatalf("%s: decode stream.ready: %v", tc.lastEventID, err)
		}
		if !readyData.EventsTruncated || readyData.FromSeq != 3 || readyData.LastSeq != 2 {
			t.Fatalf("%s: refused resume stream.ready %+v, want eventsTruncated fromSeq 3 lastSeq 2", tc.lastEventID, readyData)
		}
		resyncFrame := stream.nextData(streamExitTimeout)
		resync := decodeNotification(t, resyncFrame)
		assertEventType(t, resyncFrame, resync, hostapi.EventTypeResyncRequired)
		assertNoIDLine(t, resyncFrame)
		var rr hostapi.WireResyncRequiredData
		if err := json.Unmarshal(resync.Params.Data, &rr); err != nil {
			t.Fatalf("%s: decode resync.required: %v", tc.lastEventID, err)
		}
		if rr.Reason != tc.wantReason {
			t.Fatalf("%s: resync.required reason %q, want %q", tc.lastEventID, rr.Reason, tc.wantReason)
		}
		if _, err := stream.next(streamExitTimeout); err == nil {
			t.Fatalf("%s: the refused stream stayed open after resync.required", tc.lastEventID)
		}
		env.waitStreamExit(t, streamExitTimeout, "truncated")
		stream.close()
	}
}

// TestStreamOverflowResync covers the hub-side overflow: a subscriber that falls
// too far behind loses its subscription, receives resync.required{reason:
// overflow} as the only remaining frame, and the stream ends (TC-HTTP-014).
//
// The stream is driven in-process with a writer that blocks on its first write,
// so the subscription cannot be drained while the host publishes past the
// budget: the overflow is then deterministic instead of a scheduling race.
func TestStreamOverflowResync(t *testing.T) {
	env := newTestEnv(t, func(ec *envConfig) {
		ec.manager = func(c *hostmanager.Config) {
			lim := hostapi.DefaultLimits()
			lim.MaxSubscriberEvents = 2
			c.Limits = lim
		}
	})
	f := openOwnerStream(t, env)
	env.drainStreamExits()

	blocking := newBlockingWriter()
	req := httptest.NewRequest(http.MethodGet, "http://"+env.srv.Addr()+"/v2/events?subscription="+url.QueryEscape(f.subID), nil)
	req.Header.Set("Authorization", "Bearer "+f.token)
	req.Header.Set("X-Pigo-Lease", f.lease)
	served := make(chan struct{})
	go func() {
		defer close(served)
		env.srv.Handler().ServeHTTP(blocking, req)
	}()

	// The handler is now blocked on the `retry:` write and drains nothing.
	select {
	case <-blocking.entered:
	case <-time.After(streamExitTimeout):
		t.Fatal("the in-process stream never started writing")
	}

	// Three events against a two-event budget: the third overflows.
	env.emit(t, 0, agenthost.TextDelta{RunID: "r1", Delta: "1"})
	env.emit(t, 0, agenthost.TextDelta{RunID: "r1", Delta: "2"})
	env.emit(t, 0, agenthost.TextDelta{RunID: "r1", Delta: "3"})
	waitFor(t, "the overflow to remove the subscription", func() bool {
		_, ok := env.m.Subscription(f.subID)
		return !ok
	})

	blocking.release()
	select {
	case <-served:
	case <-time.After(streamExitTimeout):
		t.Fatal("the in-process stream did not end after the overflow")
	}
	env.waitStreamExit(t, streamExitTimeout, "ended")

	// The handshake frame is stream.ready; nothing else is written but the
	// terminal resync.required — the three events were dropped with the queue.
	frames := parseSSEBody(t, blocking.body.Bytes())
	if len(frames) != 2 {
		t.Fatalf("the overflowed stream wrote %d frames, want stream.ready + resync.required: %+v", len(frames), frames)
	}
	assertNoIDLine(t, frames[0])
	ready := decodeNotification(t, frames[0])
	assertEventType(t, frames[0], ready, hostapi.EventTypeStreamReady)
	assertNoIDLine(t, frames[1])
	n := decodeNotification(t, frames[1])
	assertEventType(t, frames[1], n, hostapi.EventTypeResyncRequired)
	var rr hostapi.WireResyncRequiredData
	if err := json.Unmarshal(n.Params.Data, &rr); err != nil {
		t.Fatalf("decode resync.required: %v", err)
	}
	if rr.Reason != hostapi.ResyncOverflow {
		t.Fatalf("resync.required reason %q, want %q", rr.Reason, hostapi.ResyncOverflow)
	}
	if rr.SessionID != f.sessionID {
		t.Fatalf("resync.required sessionId %q, want %q", rr.SessionID, f.sessionID)
	}
}

// TestStreamReconnectGraceExpiry covers the reconnect grace: a dropped stream
// keeps its subscription buffering until the grace expires, and then the
// subscription is gone (410 on a later open, TC-HTTP-012/022).
func TestStreamReconnectGraceExpiry(t *testing.T) {
	env := newTestEnv(t)
	f := openOwnerStream(t, env)
	env.drainStreamExits()

	f.stream.close()
	env.waitStreamExit(t, streamExitTimeout, "client-gone")

	// The subscription still exists during the grace.
	if _, ok := env.m.Subscription(f.subID); !ok {
		t.Fatal("the subscription vanished immediately after the client disconnected")
	}
	// Events published during the grace are queued, not lost.
	env.emit(t, 0, agenthost.TextDelta{RunID: "r1", Delta: "during grace"})

	// The grace (default 30s) elapses on the fake clock.
	env.clock.Advance(31 * time.Second)
	waitFor(t, "the grace to remove the subscription", func() bool {
		_, ok := env.m.Subscription(f.subID)
		return !ok
	})

	// A later open of the tombstoned subscription is 410 Gone.
	resp, body := env.do(t, http.MethodGet, "/v2/events?subscription="+url.QueryEscape(f.subID), nil, streamAuthHeader(f.token, f.lease))
	if resp.StatusCode != http.StatusGone {
		t.Fatalf("GET /v2/events after the grace: HTTP %d, want 410 (%s)", resp.StatusCode, body)
	}
}

// TestStreamReconnectWithinGraceLosesNothing covers the lossless rule: events
// published during the grace are delivered exactly once to the reconnected
// stream, in order (§5.2).
func TestStreamReconnectWithinGraceLosesNothing(t *testing.T) {
	env := newTestEnv(t)
	f := openOwnerStream(t, env)
	env.drainStreamExits()

	f.stream.close()
	env.waitStreamExit(t, streamExitTimeout, "client-gone")

	env.emit(t, 0, agenthost.TextDelta{RunID: "r1", Delta: "a"})
	env.emit(t, 0, agenthost.TextDelta{RunID: "r1", Delta: "b"})

	// Reconnect inside the grace without a Last-Event-ID: a fresh ready, then
	// both queued events, once each.
	reconnected := openStreamFor(t, env, f.token, f.lease, f.sessionID, f.subID, f.epoch, nil)
	if reconnected.ready.FromSeq != 1 {
		t.Fatalf("reconnected stream.ready fromSeq %d, want 1", reconnected.ready.FromSeq)
	}
	var seqs []uint64
	for i := 0; i < 2; i++ {
		frame, n := reconnected.nextEvent()
		assertEventType(t, frame, n, hostapi.EventTypeTextDelta)
		seqs = append(seqs, n.Params.Seq)
	}
	if len(seqs) != 2 || seqs[0] != 1 || seqs[1] != 2 {
		t.Fatalf("the reconnected stream delivered seqs %v, want [1 2]", seqs)
	}
}

// TestStreamWriteFailureLosesNothing covers the lossless write rule: a stream
// whose frame write fails commits nothing, so the frame stays queued and is
// delivered to the next connection, and the failed write renews nothing
// (TC-HTTP-025).
func TestStreamWriteFailureLosesNothing(t *testing.T) {
	env := newTestEnv(t)
	f := openOwnerStream(t, env)
	env.drainStreamExits()

	// Queue one event while the client is away.
	f.stream.close()
	env.waitStreamExit(t, streamExitTimeout, "client-gone")
	env.emit(t, 0, agenthost.TextDelta{RunID: "r1", Delta: "must survive"})

	// A stream whose first write fails immediately (the retry frame).
	fw := &failAfterWriter{remaining: 0}
	req := httptest.NewRequest(http.MethodGet, "http://"+env.srv.Addr()+"/v2/events?subscription="+url.QueryEscape(f.subID), nil)
	req.Header.Set("Authorization", "Bearer "+f.token)
	req.Header.Set("X-Pigo-Lease", f.lease)
	env.srv.Handler().ServeHTTP(fw, req)
	env.waitStreamExit(t, streamExitTimeout, "write-failed")

	// Nothing was lost: the next connection delivers the queued event.
	reconnected := openStreamFor(t, env, f.token, f.lease, f.sessionID, f.subID, f.epoch, nil)
	frame, n := reconnected.nextEvent()
	assertEventType(t, frame, n, hostapi.EventTypeTextDelta)
	assertSequencedID(t, frame, n)
	if !strings.Contains(string(n.Params.Data), "must survive") {
		t.Fatalf("the queued event was lost across the failed write: %s", n.Params.Data)
	}
}

// blockingWriter is a ResponseWriter whose first Write blocks until release is
// called, so a test can hold an SSE stream at its first frame. Every write after
// that is appended to body.
type blockingWriter struct {
	entered chan struct{}
	release func()
	once    sync.Once
	gate    chan struct{}
	mu      sync.Mutex
	body    bytes.Buffer
	header  http.Header
	status  int
}

// newBlockingWriter builds a writer that blocks on its first Write.
func newBlockingWriter() *blockingWriter {
	w := &blockingWriter{entered: make(chan struct{}, 1), gate: make(chan struct{})}
	var once sync.Once
	w.release = func() { once.Do(func() { close(w.gate) }) }
	return w
}

func (w *blockingWriter) Header() http.Header {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *blockingWriter) WriteHeader(status int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.status = status
}

func (w *blockingWriter) Write(p []byte) (int, error) {
	w.once.Do(func() {
		select {
		case w.entered <- struct{}{}:
		default:
		}
		<-w.gate
	})
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.body.Write(p)
}

func (w *blockingWriter) Flush() {}

// parseSSEBody parses a recorded SSE body into its frames.
func parseSSEBody(t *testing.T, body []byte) []sseFrame {
	t.Helper()
	c := &sseClient{t: t, reader: bufio.NewReader(bytes.NewReader(body))}
	var out []sseFrame
	for {
		f, err := c.readFrame()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return out
			}
			t.Fatalf("parse the recorded SSE body %q: %v", truncate(body, 200), err)
		}
		if f.Comment != "" && f.Data == "" {
			continue
		}
		out = append(out, f)
	}
}

// failAfterWriter is a ResponseWriter whose writes fail after a byte budget,
// used to force the SSE write-failure path deterministically.
type failAfterWriter struct {
	mu        sync.Mutex
	remaining int
	header    http.Header
	status    int
	failed    bool
}

func (w *failAfterWriter) Header() http.Header {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *failAfterWriter) WriteHeader(status int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.status = status
}

func (w *failAfterWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.remaining < len(p) {
		w.failed = true
		return 0, io.ErrClosedPipe
	}
	w.remaining -= len(p)
	return len(p), nil
}

func (w *failAfterWriter) Flush() {}

// TestStreamObserverReceivesEvents covers the observer stream: it sees the same
// sequenced events as the owner, with its own framing.
func TestStreamObserverReceivesEvents(t *testing.T) {
	env := newTestEnv(t)
	owner := openOwnerStream(t, env)
	observer := openObserverStream(t, env, owner.sessionID)
	env.drainStreamExits()

	env.emit(t, 0, agenthost.RunStarted{RunID: "r1", Prompt: "shared"})

	for _, f := range []*streamFixture{owner, observer} {
		frame, n := f.nextEvent()
		assertEventType(t, frame, n, hostapi.EventTypeRunStarted)
		assertSequencedID(t, frame, n)
		if n.Params.Seq != 1 {
			t.Fatalf("stream %q got seq %d, want 1", f.subID, n.Params.Seq)
		}
	}
	observer.stream.close()
	env.waitStreamExit(t, streamExitTimeout, "client-gone")
}

// TestStreamCountersRefuseExtraStreams covers the per-lease SSE cap: a second
// stream over the limit is a 429 with Retry-After and a JSON-RPC busy error
// (§5.4 item 5).
func TestStreamCountersRefuseExtraStreams(t *testing.T) {
	env := newTestEnv(t, func(ec *envConfig) {
		ec.server = func(c *Config) {
			c.MaxSSEPerLease = 1
		}
	})
	lease := env.ownerLease(t)
	created := env.createSession(t, env.ownerToken, lease)

	// First stream occupies the single lease slot.
	stream := openSSE(t, env.client, env.baseURL(), "/v2/events?subscription="+url.QueryEscape(created.SubscriptionID), streamAuthHeader(env.ownerToken, lease))
	stream.nextData(streamExitTimeout)

	// A second subscription on the same lease (a second session) is refused.
	second := env.mustRPC(t, env.ownerToken, lease, hostapi.MethodSessionCreate, hostapi.WireSessionCreateParams{})
	var secondRes hostapi.WireCreateResult
	if err := json.Unmarshal(second, &secondRes); err != nil {
		t.Fatalf("decode the second session.create: %v", err)
	}
	resp, body := env.do(t, http.MethodGet, "/v2/events?subscription="+url.QueryEscape(secondRes.SubscriptionID), nil, streamAuthHeader(env.ownerToken, lease))
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("the second stream on one lease: HTTP %d, want 429 (%s)", resp.StatusCode, body)
	}
	if ra := resp.Header.Get("Retry-After"); ra == "" {
		t.Fatal("the 429 answer carries no Retry-After")
	}
	var errResp hostapi.Response
	if err := json.Unmarshal(body, &errResp); err != nil {
		t.Fatalf("decode the 429 body: %v", err)
	}
	if errResp.Error == nil || errResp.Error.Code != hostapi.ErrCodeBusy {
		t.Fatalf("the 429 body %s, want a %d JSON-RPC error", body, hostapi.ErrCodeBusy)
	}
	assertNoSecret(t, "the 429 answer", body, resp.Header, env.ownerToken, env.observerToken)
}
