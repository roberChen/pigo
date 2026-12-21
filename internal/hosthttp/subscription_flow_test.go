// This file tests the SSE subscription lifecycle the HTTP transport drives on
// top of the manager: the atomic replay→live handoff across the first-open
// window and its 410 outside it (TC-HTTP-019), recovery after a refused
// Last-Event-ID resume (TC-HTTP-012), replacement of a subscription by a newer
// resume (TC-HTTP-020), the ticket as a stream-only credential and its expiry
// with an EventSource reconnect (TC-HTTP-010, TC-HTTP-026), the fail-closed
// answer when no control stream is available and the resume that restores it
// (TC-HTTP-025), and the ticket-only reverse request that must settle fail-closed
// without renewing the lease (TC-HTTP-028).
package hosthttp

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostmanager"
)

// ptrU64 returns a pointer to v, for the optional *uint64 params fields.
func ptrU64(v uint64) *uint64 { return &v }

// ticketPath builds the ticket-only stream path: the subscription id plus the
// short-lived ticket and never the long-term token (§5.2).
func ticketPath(subID, ticket string) string {
	p := "/v2/events?subscription=" + url.QueryEscape(subID)
	if ticket != "" {
		p += "&ticket=" + url.QueryEscape(ticket)
	}
	return p
}

// subscriptionOf returns the live subscription or fails the test.
func (e *testEnv) subscriptionOf(t *testing.T, subID string) *hostmanager.Subscription {
	t.Helper()
	sub, ok := e.m.Subscription(subID)
	if !ok {
		t.Fatalf("subscription %q is not live", subID)
	}
	return sub
}

// waitSequenced blocks until the session sequence reached at least seq, so a
// test never races an emit against the assertion that follows it.
func (e *testEnv) waitSequenced(t *testing.T, subID string, seq uint64) {
	t.Helper()
	waitFor(t, fmt.Sprintf("sequenced events up to %d", seq), func() bool {
		return e.subscriptionOf(t, subID).LastSeq() >= seq
	})
}

// resumeOver calls session.resume and decodes the typed result.
func (e *testEnv) resumeOver(t *testing.T, token, lease string, params hostapi.WireSessionResumeParams) hostapi.WireResumeResult {
	t.Helper()
	var res hostapi.WireResumeResult
	if err := json.Unmarshal(e.mustRPC(t, token, lease, hostapi.MethodSessionResume, params), &res); err != nil {
		t.Fatalf("decode session.resume: %v", err)
	}
	return res
}

// TestResumeReplayThenLiveIsAtomicWithinTheFirstOpenWindow covers TC-HTTP-019.
// The events that happened before session.resume come back in its replay[]; the
// events published after it — even before the SSE stream is opened, i.e. inside
// the first-open window — arrive on the stream, starting at replayTo+1, with no
// gap and no repeat. Outside the window the open is a 410 Gone and a fresh
// resume rebuilds the stream.
func TestResumeReplayThenLiveIsAtomicWithinTheFirstOpenWindow(t *testing.T) {
	env := newTestEnv(t)
	lease := env.ownerLease(t)
	created := env.createSession(t, env.ownerToken, lease)

	// Three events are published while the client is attached but has not opened
	// its stream yet; the initial subscription buffers them.
	f0 := openStreamFor(t, env, env.ownerToken, lease, created.Session.ID, created.SubscriptionID, created.Epoch, nil)
	for i := 1; i <= 3; i++ {
		env.emit(t, 0, agenthost.TextDelta{RunID: "r1", Delta: fmt.Sprintf("away-%d", i)})
		_, n := f0.nextEvent()
		if n.Params.Seq != uint64(i) {
			t.Fatalf("setup event seq %d, want %d", n.Params.Seq, i)
		}
	}
	// The client goes away (grace starts): everything after this is missed.
	f0.stream.close()
	env.waitStreamExit(t, streamExitTimeout, "client-gone")

	// It comes back sure only about seq 1, so resume replays 2..3 and fixes the
	// live boundary at replayTo.
	sub := env.resumeOver(t, env.ownerToken, lease, hostapi.WireSessionResumeParams{
		SessionID:      created.Session.ID,
		Mode:           hostapi.ResumeModeOwner,
		AfterSeq:       ptrU64(1),
		IncludeHistory: boolPtr(false),
		Subscribe:      boolPtr(true),
	})
	if sub.SubscriptionID == "" || sub.SubscriptionID == created.SubscriptionID {
		t.Fatalf("resume subscriptionId %q, want a new subscription (old %q)", sub.SubscriptionID, created.SubscriptionID)
	}
	if sub.SubTTLMs <= 0 {
		t.Fatalf("resume subTtlMs %d, want the first-open window", sub.SubTTLMs)
	}
	gotSeqs := make([]uint64, 0, len(sub.Replay))
	for _, ev := range sub.Replay {
		gotSeqs = append(gotSeqs, ev.Seq)
	}
	if len(gotSeqs) != 2 || gotSeqs[0] != 2 || gotSeqs[1] != 3 {
		t.Fatalf("resume replay seqs %v, want [2 3]", gotSeqs)
	}
	if sub.ReplayFrom != 2 || sub.ReplayTo != 3 || sub.EventsTruncated {
		t.Fatalf("resume replay window from=%d to=%d truncated=%v, want 2..3 untruncated",
			sub.ReplayFrom, sub.ReplayTo, sub.EventsTruncated)
	}
	if sub.Epoch != created.Epoch {
		t.Fatalf("resume epoch %q, want %q", sub.Epoch, created.Epoch)
	}

	// Still inside the first-open window: event 4 is published before the stream
	// is opened, so the subscription buffers it instead of the replay carrying it.
	env.emit(t, 0, agenthost.TextDelta{RunID: "r1", Delta: "live-4"})
	env.waitSequenced(t, sub.SubscriptionID, 4)

	f := openStreamFor(t, env, env.ownerToken, lease, created.Session.ID, sub.SubscriptionID, sub.Epoch, nil)
	if f.ready.FromSeq != sub.ReplayTo+1 {
		t.Fatalf("stream.ready fromSeq %d, want replayTo+1 = %d", f.ready.FromSeq, sub.ReplayTo+1)
	}
	if f.ready.EventsTruncated {
		t.Fatal("stream.ready reported eventsTruncated inside the first-open window")
	}
	if f.ready.SubscriptionID != sub.SubscriptionID {
		t.Fatalf("stream.ready subscriptionId %q, want %q", f.ready.SubscriptionID, sub.SubscriptionID)
	}

	// The stream delivers the buffered live event and then follows live: exactly
	// replayTo+1 onwards, never a repeat of what replay[] already carried.
	want := uint64(4)
	for ; want <= 5; want++ {
		if want == 5 {
			env.emit(t, 0, agenthost.TextDelta{RunID: "r1", Delta: "live-5"})
		}
		frame, n := f.nextEvent()
		assertSequencedID(t, frame, n)
		if n.Params.Seq != want {
			t.Fatalf("live event seq %d, want %d (a gap or a repeat after replay)", n.Params.Seq, want)
		}
		if n.Params.Seq <= sub.ReplayTo {
			t.Fatalf("the stream repeated seq %d that replay[] already delivered", n.Params.Seq)
		}
	}

	// The subscription a newer attach replaced is gone from the hub.
	if _, ok := env.m.Subscription(created.SubscriptionID); ok {
		t.Fatalf("the replaced subscription %q is still live", created.SubscriptionID)
	}
	f.stream.close()
	env.waitStreamExit(t, streamExitTimeout, "client-gone")

	// Outside the first-open window the open is a 410 Gone: the subscription was
	// expired and no longer exists.
	env2 := newTestEnv(t)
	lease2 := env2.ownerLease(t)
	created2 := env2.createSession(t, env2.ownerToken, lease2)
	// The ticket is minted while the subscription is still live, so the 410 below
	// is about the subscription being gone rather than the credential.
	tk2 := env2.issueTicket(t, env2.ownerToken, lease2, created2.Session.ID, created2.SubscriptionID)
	env2.clock.Advance(31 * time.Second) // past the 30s first-open window
	waitFor(t, "the first-open window to expire the subscription", func() bool {
		_, ok := env2.m.Subscription(created2.SubscriptionID)
		return !ok
	})
	resp, body := env2.do(t, http.MethodGet, "/v2/events?subscription="+url.QueryEscape(created2.SubscriptionID), nil,
		streamAuthHeader(env2.ownerToken, lease2))
	if resp.StatusCode != http.StatusGone {
		t.Fatalf("GET /v2/events past the first-open window: HTTP %d, want 410 (%s)", resp.StatusCode, truncate(body, 120))
	}
	// A ticket for the expired subscription answers the same 410: the scope still
	// matches, the subscription is gone.
	resp, body = env2.do(t, http.MethodGet, ticketPath(created2.SubscriptionID, tk2.Ticket), nil, nil)
	if resp.StatusCode != http.StatusGone {
		t.Fatalf("GET /v2/events with a ticket for the expired subscription: HTTP %d, want 410 (%s)", resp.StatusCode, truncate(body, 120))
	}

	// resume rebuilds a working subscription and stream.
	rebuilt := env2.resumeOver(t, env2.ownerToken, lease2, hostapi.WireSessionResumeParams{
		SessionID:      created2.Session.ID,
		Mode:           hostapi.ResumeModeOwner,
		IncludeHistory: boolPtr(false),
		Subscribe:      boolPtr(true),
	})
	if rebuilt.SubscriptionID == "" || rebuilt.SubscriptionID == created2.SubscriptionID {
		t.Fatalf("rebuilt subscriptionId %q, want a new subscription", rebuilt.SubscriptionID)
	}
	f2 := openStreamFor(t, env2, env2.ownerToken, lease2, created2.Session.ID, rebuilt.SubscriptionID, rebuilt.Epoch, nil)
	env2.emit(t, 0, agenthost.TextDelta{RunID: "r1", Delta: "after rebuild"})
	frame, n := f2.nextEvent()
	assertEventType(t, frame, n, hostapi.EventTypeTextDelta)
	assertSequencedID(t, frame, n)
	f2.stream.close()
	env2.waitStreamExit(t, streamExitTimeout, "client-gone")
}

// TestLastEventIDRefusalRecoversThroughResume covers TC-HTTP-012: a reconnect
// with a Last-Event-ID the ring cannot honour is answered with
// stream.ready{eventsTruncated:true} plus resync.required and the stream closes;
// the client rebuilds through session.resume at the lastSeq it was told, and the
// new stream continues at exactly that seq+1 — nothing silently mismatched.
func TestLastEventIDRefusalRecoversThroughResume(t *testing.T) {
	env := newTestEnv(t)
	f := openOwnerStream(t, env)
	env.drainStreamExits()

	for i := 1; i <= 2; i++ {
		env.emit(t, 0, agenthost.TextDelta{RunID: "r1", Delta: fmt.Sprintf("d%d", i)})
		if _, n := f.nextEvent(); n.Params.Seq != uint64(i) {
			t.Fatalf("setup event seq %d, want %d", n.Params.Seq, i)
		}
	}

	// Reconnecting with a Last-Event-ID beyond the ring: refused.
	refused := openSSE(t, env.client, env.baseURL(), "/v2/events?subscription="+url.QueryEscape(f.subID),
		map[string]string{"Authorization": "Bearer " + f.token, "X-Pigo-Lease": f.lease, "Last-Event-ID": f.epoch + ":99"})
	readyFrame := refused.nextData(streamExitTimeout)
	ready := decodeNotification(t, readyFrame)
	assertEventType(t, readyFrame, ready, hostapi.EventTypeStreamReady)
	var readyData hostapi.WireStreamReadyData
	if err := json.Unmarshal(ready.Params.Data, &readyData); err != nil {
		t.Fatalf("decode stream.ready: %v", err)
	}
	if !readyData.EventsTruncated || readyData.LastSeq != 2 || readyData.FromSeq != 3 {
		t.Fatalf("refused stream.ready %+v, want eventsTruncated fromSeq 3 lastSeq 2", readyData)
	}
	resyncFrame := refused.nextData(streamExitTimeout)
	resyncN := decodeNotification(t, resyncFrame)
	assertEventType(t, resyncFrame, resyncN, hostapi.EventTypeResyncRequired)
	var rr hostapi.WireResyncRequiredData
	if err := json.Unmarshal(resyncN.Params.Data, &rr); err != nil {
		t.Fatalf("decode resync.required: %v", err)
	}
	if rr.Reason != hostapi.ResyncSequenceGap || rr.LastSeq != 2 {
		t.Fatalf("resync.required %+v, want sequence-gap at lastSeq 2", rr)
	}
	if _, err := refused.next(streamExitTimeout); err == nil {
		t.Fatal("the refused stream stayed open after resync.required")
	}
	env.waitStreamExit(t, streamExitTimeout, "truncated")
	refused.close()

	// The client rebuilds at the lastSeq it was told: the replay is empty (it is
	// exactly at the head) and the live boundary is that seq.
	sub := env.resumeOver(t, env.ownerToken, f.lease, hostapi.WireSessionResumeParams{
		SessionID:      f.sessionID,
		Mode:           hostapi.ResumeModeOwner,
		AfterSeq:       ptrU64(rr.LastSeq),
		IncludeHistory: boolPtr(false),
		Subscribe:      boolPtr(true),
	})
	if len(sub.Replay) != 0 {
		t.Fatalf("recovery replay carried %d events, want none (the client is at the head)", len(sub.Replay))
	}
	if sub.ReplayTo != rr.LastSeq {
		t.Fatalf("recovery replayTo %d, want the refused lastSeq %d (silent mismatch)", sub.ReplayTo, rr.LastSeq)
	}
	if sub.SubscriptionID == "" {
		t.Fatal("recovery resume returned no subscription")
	}

	recovered := openStreamFor(t, env, env.ownerToken, f.lease, f.sessionID, sub.SubscriptionID, sub.Epoch, nil)
	if recovered.ready.FromSeq != rr.LastSeq+1 {
		t.Fatalf("recovered stream.ready fromSeq %d, want %d", recovered.ready.FromSeq, rr.LastSeq+1)
	}
	if recovered.ready.EventsTruncated {
		t.Fatal("the recovered stream reported truncation")
	}
	env.emit(t, 0, agenthost.TextDelta{RunID: "r1", Delta: "d3"})
	frame, n := recovered.nextEvent()
	assertSequencedID(t, frame, n)
	if n.Params.Seq != 3 {
		t.Fatalf("recovered stream delivered seq %d, want 3", n.Params.Seq)
	}
	recovered.stream.close()
	env.waitStreamExit(t, streamExitTimeout, "client-gone")
}

// TestNewSubscriptionReplacesTheOldOne covers the second half of TC-HTTP-020:
// a newer session.resume on the same lease creates a new subscription, tells the
// old one resync.required{reason:"replaced"} and ends its stream, and the new
// subscription delivers the live events from its own replayTo onwards.
func TestNewSubscriptionReplacesTheOldOne(t *testing.T) {
	env := newTestEnv(t)
	f := openOwnerStream(t, env)
	env.drainStreamExits()

	env.emit(t, 0, agenthost.TextDelta{RunID: "r1", Delta: "d1"})
	if _, n := f.nextEvent(); n.Params.Seq != 1 {
		t.Fatalf("setup event seq %d, want 1", n.Params.Seq)
	}

	sub := env.resumeOver(t, env.ownerToken, f.lease, hostapi.WireSessionResumeParams{
		SessionID:      f.sessionID,
		Mode:           hostapi.ResumeModeOwner,
		AfterSeq:       ptrU64(1),
		IncludeHistory: boolPtr(false),
		Subscribe:      boolPtr(true),
	})
	if sub.SubscriptionID == "" || sub.SubscriptionID == f.subID {
		t.Fatalf("resume subscriptionId %q, want a new one (old %q)", sub.SubscriptionID, f.subID)
	}

	// The old stream is told to resync and ends.
	resyncFrame, resyncN := f.expectEvent(hostapi.EventTypeResyncRequired)
	assertNoIDLine(t, resyncFrame)
	var rr hostapi.WireResyncRequiredData
	if err := json.Unmarshal(resyncN.Params.Data, &rr); err != nil {
		t.Fatalf("decode resync.required: %v", err)
	}
	if rr.Reason != hostapi.ResyncReplaced {
		t.Fatalf("resync.required reason %q, want %q", rr.Reason, hostapi.ResyncReplaced)
	}
	if _, err := f.stream.next(streamExitTimeout); err == nil {
		t.Fatal("the replaced stream kept delivering frames")
	}
	env.waitStreamExit(t, streamExitTimeout, "ended")
	if _, ok := env.m.Subscription(f.subID); ok {
		t.Fatalf("the replaced subscription %q is still live", f.subID)
	}

	// The replacement subscription delivers the next event at replayTo+1.
	next := openStreamFor(t, env, env.ownerToken, f.lease, f.sessionID, sub.SubscriptionID, sub.Epoch, nil)
	if next.ready.FromSeq != sub.ReplayTo+1 {
		t.Fatalf("replacement stream.ready fromSeq %d, want %d", next.ready.FromSeq, sub.ReplayTo+1)
	}
	env.emit(t, 0, agenthost.TextDelta{RunID: "r1", Delta: "d2"})
	frame, n := next.nextEvent()
	assertSequencedID(t, frame, n)
	if n.Params.Seq != 2 {
		t.Fatalf("replacement stream delivered seq %d, want 2", n.Params.Seq)
	}
	next.stream.close()
	env.waitStreamExit(t, streamExitTimeout, "client-gone")
}

// TestTicketIsNotAnRPCCredential covers TC-HTTP-010: the SSE ticket opens one
// stream and nothing else. It is not a Bearer token for /v2/rpc or /v2/host, and
// it is not a lease id either.
func TestTicketIsNotAnRPCCredential(t *testing.T) {
	env := newTestEnv(t)
	lease := env.ownerLease(t)
	created := env.createSession(t, env.ownerToken, lease)
	tk := env.issueTicket(t, env.ownerToken, lease, created.Session.ID, created.SubscriptionID)

	// The ticket as the Bearer of an RPC: 401.
	resp, body := env.do(t, http.MethodPost, "/v2/rpc",
		[]byte(`{"jsonrpc":"2.0","id":"x","method":"session.list","params":{}}`),
		map[string]string{"Authorization": "Bearer " + tk.Ticket, "Content-Type": "application/json"})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("POST /v2/rpc with a ticket as Bearer: HTTP %d, want 401 (%s)", resp.StatusCode, truncate(body, 120))
	}
	assertNoSecret(t, "the 401 answer", body, resp.Header, tk.Ticket, env.ownerToken)

	// The ticket as the Bearer of GET /v2/host: 401 too.
	resp, body = env.do(t, http.MethodGet, "/v2/host", nil, authHeader(tk.Ticket))
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET /v2/host with a ticket as Bearer: HTTP %d, want 401 (%s)", resp.StatusCode, truncate(body, 120))
	}
	assertNoSecret(t, "the 401 answer", body, resp.Header, tk.Ticket, env.ownerToken)

	// The ticket as a lease id next to a real Bearer: an unknown lease (1018).
	env.requireErrorCode(t, env.ownerToken, tk.Ticket, hostapi.MethodSessionList,
		hostapi.WireSessionListParams{}, hostapi.ErrCodeLeaseExpired)

	// The ticket carries no long-term credential and is not the token.
	if strings.Contains(tk.Ticket, env.ownerToken) || strings.Contains(tk.Ticket, env.observerToken) {
		t.Fatal("the issued ticket embeds a long-term token")
	}
	if len(tk.Ticket) < 32 {
		t.Fatalf("ticket entropy %d characters, want at least 32 (256 bits)", len(tk.Ticket))
	}
	if tk.Role != hostapi.RoleOwner || tk.SessionID != created.Session.ID || tk.SubscriptionID != created.SubscriptionID {
		t.Fatalf("ticket binding %+v, want owner/%s/%s", tk, created.Session.ID, created.SubscriptionID)
	}
}

// TestTicketExpiryAndEventSourceReconnect covers TC-HTTP-026 and automates
// TC-MANUAL-002's browser EventSource flow (ticket issuance, reconnect on a fresh
// ticket, never a long-term token in the URL) the way a browser EventSource
// behaves: the established stream survives the ticket's expiry, the
// old URL cannot open a new one (401), a fresh ticket on the same subscription
// reconnects inside the grace without losing an event, and once the grace ran out
// the old URL is a 410 and the client rebuilds with session.resume — history
// included. No long-term token ever appears in a URL.
func TestTicketExpiryAndEventSourceReconnect(t *testing.T) {
	const ticketTTL = 2 * time.Second
	env := newTestEnv(t, func(ec *envConfig) {
		ec.manager = func(c *hostmanager.Config) { c.EventTicketTTL = ticketTTL }
	})
	lease := env.ownerLease(t)
	created := env.createSession(t, env.ownerToken, lease)
	tk := env.issueTicket(t, env.ownerToken, lease, created.Session.ID, created.SubscriptionID)
	path := ticketPath(created.SubscriptionID, tk.Ticket)
	if strings.Contains(path, env.ownerToken) || strings.Contains(path, env.observerToken) {
		t.Fatal("the ticket stream URL carries a long-term token")
	}
	env.drainStreamExits()

	stream := openSSE(t, env.client, env.baseURL(), path, nil)
	readyFrame := stream.nextData(streamExitTimeout)
	ready := decodeNotification(t, readyFrame)
	assertEventType(t, readyFrame, ready, hostapi.EventTypeStreamReady)

	// Live event before the ticket expires.
	env.emit(t, 0, agenthost.TextDelta{RunID: "r1", Delta: "before-expiry"})
	frame := stream.nextData(streamExitTimeout)
	n := decodeNotification(t, frame)
	assertEventType(t, frame, n, hostapi.EventTypeTextDelta)
	assertSequencedID(t, frame, n)

	// The ticket expires while the stream is live: the stream is not revalidated
	// mid-flight and keeps delivering.
	env.clock.Advance(ticketTTL + time.Second)
	env.emit(t, 0, agenthost.TextDelta{RunID: "r1", Delta: "after-expiry"})
	frame = stream.nextData(streamExitTimeout)
	n = decodeNotification(t, frame)
	assertEventType(t, frame, n, hostapi.EventTypeTextDelta)
	if n.Params.Seq != 2 {
		t.Fatalf("event after the ticket expired has seq %d, want 2", n.Params.Seq)
	}
	assertNoSecret(t, "the SSE stream", []byte(frame.Data), stream.resp.Header, tk.Ticket, env.ownerToken)

	// The browser reconnects with the old URL first: 401, the ticket is expired.
	stream.close()
	env.waitStreamExit(t, streamExitTimeout, "client-gone")
	resp, body := env.do(t, http.MethodGet, path, nil, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("reconnect with the expired ticket URL: HTTP %d, want 401 (%s)", resp.StatusCode, truncate(body, 120))
	}
	assertNoSecret(t, "the 401 answer", body, resp.Header, tk.Ticket, env.ownerToken)

	// One event is published while the tab is disconnected.
	env.emit(t, 0, agenthost.TextDelta{RunID: "r1", Delta: "missed-while-away"})
	env.waitSequenced(t, created.SubscriptionID, 3)

	// A fresh ticket for the same subscription (still inside the reconnect grace)
	// reconnects and delivers the buffered event: nothing is lost.
	fresh := env.issueTicket(t, env.ownerToken, lease, created.Session.ID, created.SubscriptionID)
	reconnected := openSSE(t, env.client, env.baseURL(), ticketPath(created.SubscriptionID, fresh.Ticket), nil)
	readyFrame = reconnected.nextData(streamExitTimeout)
	ready = decodeNotification(t, readyFrame)
	assertEventType(t, readyFrame, ready, hostapi.EventTypeStreamReady)
	frame = reconnected.nextData(streamExitTimeout)
	n = decodeNotification(t, frame)
	assertEventType(t, frame, n, hostapi.EventTypeTextDelta)
	assertSequencedID(t, frame, n)
	if n.Params.Seq != 3 {
		t.Fatalf("the reconnected stream delivered seq %d, want the buffered 3", n.Params.Seq)
	}
	reconnected.close()
	env.waitStreamExit(t, streamExitTimeout, "client-gone")

	// Now the reconnect grace runs out: the subscription is gone for good, so the
	// still-valid ticket answers 410 and the client has to rebuild.
	env2 := newTestEnv(t)
	lease2 := env2.ownerLease(t)
	created2 := env2.createSession(t, env2.ownerToken, lease2)
	tk2 := env2.issueTicket(t, env2.ownerToken, lease2, created2.Session.ID, created2.SubscriptionID)
	path2 := ticketPath(created2.SubscriptionID, tk2.Ticket)
	env2.drainStreamExits()

	s2 := openSSE(t, env2.client, env2.baseURL(), path2, nil)
	readyFrame = s2.nextData(streamExitTimeout)
	ready = decodeNotification(t, readyFrame)
	assertEventType(t, readyFrame, ready, hostapi.EventTypeStreamReady)
	s2.close()
	env2.waitStreamExit(t, streamExitTimeout, "client-gone")

	env2.clock.Advance(31 * time.Second) // past the 30s reconnect grace
	waitFor(t, "the reconnect grace to remove the subscription", func() bool {
		_, ok := env2.m.Subscription(created2.SubscriptionID)
		return !ok
	})
	resp, body = env2.do(t, http.MethodGet, path2, nil, nil)
	if resp.StatusCode != http.StatusGone {
		t.Fatalf("reconnect after the grace ran out: HTTP %d, want 410 (%s)", resp.StatusCode, truncate(body, 120))
	}
	if strings.Contains(string(body), tk2.Ticket) {
		t.Fatalf("the 410 body echoed the ticket: %q", body)
	}

	// The rebuild: session.resume with history, a new subscription, a new ticket
	// and a new stream — the transcript is intact.
	rebuilt := env2.resumeOver(t, env2.ownerToken, lease2, hostapi.WireSessionResumeParams{
		SessionID:      created2.Session.ID,
		Mode:           hostapi.ResumeModeOwner,
		IncludeHistory: boolPtr(true),
		Subscribe:      boolPtr(true),
	})
	if rebuilt.History == nil || len(*rebuilt.History) == 0 {
		t.Fatal("the rebuild after a 410 lost the session history")
	}
	if rebuilt.SubscriptionID == "" || rebuilt.SubscriptionID == created2.SubscriptionID {
		t.Fatalf("rebuild subscriptionId %q, want a new subscription", rebuilt.SubscriptionID)
	}
	tk3 := env2.issueTicket(t, env2.ownerToken, lease2, created2.Session.ID, rebuilt.SubscriptionID)
	s3 := openSSE(t, env2.client, env2.baseURL(), ticketPath(rebuilt.SubscriptionID, tk3.Ticket), nil)
	readyFrame = s3.nextData(streamExitTimeout)
	ready = decodeNotification(t, readyFrame)
	assertEventType(t, readyFrame, ready, hostapi.EventTypeStreamReady)
	env2.emit(t, 0, agenthost.TextDelta{RunID: "r1", Delta: "after-rebuild"})
	frame = s3.nextData(streamExitTimeout)
	n = decodeNotification(t, frame)
	assertEventType(t, frame, n, hostapi.EventTypeTextDelta)
	assertSequencedID(t, frame, n)
	s3.close()
	env2.waitStreamExit(t, streamExitTimeout, "client-gone")
}

// TestControlStreamUnavailableFailsClosedAndResumeRecovers covers TC-HTTP-025:
// with no control stream left — either because the reconnect grace ran out after
// a disconnect, or because the first-open window expired before the stream was
// ever opened — a permission request is denied fail-closed and an ask returns an
// error, both promptly (nothing hangs), and a later session.resume restores a
// working control stream.
func TestControlStreamUnavailableFailsClosedAndResumeRecovers(t *testing.T) {
	t.Run("after the reconnect grace ran out", func(t *testing.T) {
		env := newTestEnv(t)
		lease := env.ownerLease(t)
		created := env.createSession(t, env.ownerToken, lease)
		env.drainStreamExits()

		f := openStreamFor(t, env, env.ownerToken, lease, created.Session.ID, created.SubscriptionID, created.Epoch, nil)
		f.stream.close()
		env.waitStreamExit(t, streamExitTimeout, "client-gone")

		env.clock.Advance(31 * time.Second) // past the 30s reconnect grace
		waitFor(t, "the grace to remove the subscription", func() bool {
			_, ok := env.m.Subscription(created.SubscriptionID)
			return !ok
		})

		// A permission request with no control stream: denied fail-closed, promptly.
		perm := env.startPermission(t, 0, "call-nocontrol", "bash")
		select {
		case res := <-perm:
			if res.err == nil {
				t.Fatalf("permission with no control stream returned %+v, want a fail-closed error", res)
			}
			if res.allow {
				t.Fatalf("permission with no control stream allowed the tool: %+v", res)
			}
		case <-time.After(streamExitTimeout):
			t.Fatal("the permission request hung with no control stream")
		}

		// An ask with no control stream: an error, promptly.
		ask := env.startAsk(t, 0, "anyone there?")
		select {
		case res := <-ask:
			if res.err == nil {
				t.Fatalf("ask with no control stream returned %+v, want an error", res)
			}
		case <-time.After(streamExitTimeout):
			t.Fatal("the ask request hung with no control stream")
		}

		// resume restores the control stream, and reverse requests work again.
		sub := env.resumeOver(t, env.ownerToken, lease, hostapi.WireSessionResumeParams{
			SessionID:      created.Session.ID,
			Mode:           hostapi.ResumeModeOwner,
			IncludeHistory: boolPtr(false),
			Subscribe:      boolPtr(true),
		})
		if sub.SubscriptionID == "" || sub.SubscriptionID == created.SubscriptionID {
			t.Fatalf("resume subscriptionId %q, want a new subscription", sub.SubscriptionID)
		}
		recovered := openStreamFor(t, env, env.ownerToken, lease, created.Session.ID, sub.SubscriptionID, sub.Epoch, nil)

		outcome := env.startPermission(t, 0, "call-recovered", "write_file")
		rr := readReverseRequest(t, recovered)
		if rr.Method != hostapi.MethodPermissionRequest {
			t.Fatalf("reverse request method %q, want %q", rr.Method, hostapi.MethodPermissionRequest)
		}
		env.postResponse(t, env.ownerToken, lease, postResponseBody(rr.ID,
			hostapi.WirePermissionResponse{Allow: true}, nil))
		select {
		case res := <-outcome:
			if res.err != nil || !res.allow {
				t.Fatalf("the recovered control stream answered %+v, want allow", res)
			}
		case <-time.After(streamExitTimeout):
			t.Fatal("the answered permission did not settle after the resume")
		}
		recovered.stream.close()
		env.waitStreamExit(t, streamExitTimeout, "client-gone")
	})

	t.Run("after the first-open window expired", func(t *testing.T) {
		env := newTestEnv(t)
		lease := env.ownerLease(t)
		created := env.createSession(t, env.ownerToken, lease)
		env.drainStreamExits()

		// The stream of session.create is never opened.
		env.clock.Advance(31 * time.Second) // past the 30s first-open window
		waitFor(t, "the first-open window to expire the subscription", func() bool {
			_, ok := env.m.Subscription(created.SubscriptionID)
			return !ok
		})

		ask := env.startAsk(t, 0, "still there?")
		select {
		case res := <-ask:
			if res.err == nil {
				t.Fatalf("ask without an opened stream returned %+v, want an error", res)
			}
		case <-time.After(streamExitTimeout):
			t.Fatal("the ask request hung after the first-open window expired")
		}

		perm := env.startPermission(t, 0, "call-window", "bash")
		select {
		case res := <-perm:
			if res.err == nil || res.allow {
				t.Fatalf("permission without an opened stream returned %+v, want a fail-closed denial", res)
			}
		case <-time.After(streamExitTimeout):
			t.Fatal("the permission request hung after the first-open window expired")
		}

		sub := env.resumeOver(t, env.ownerToken, lease, hostapi.WireSessionResumeParams{
			SessionID:      created.Session.ID,
			Mode:           hostapi.ResumeModeOwner,
			IncludeHistory: boolPtr(false),
			Subscribe:      boolPtr(true),
		})
		f := openStreamFor(t, env, env.ownerToken, lease, created.Session.ID, sub.SubscriptionID, sub.Epoch, nil)
		outcome := env.startAsk(t, 0, "recovered?")
		rr := readReverseRequest(t, f)
		if rr.Method != hostapi.MethodAskRequest {
			t.Fatalf("reverse request method %q, want %q", rr.Method, hostapi.MethodAskRequest)
		}
		var params hostapi.WireAskRequest
		if err := json.Unmarshal(rr.Params, &params); err != nil {
			t.Fatalf("decode the ask request: %v", err)
		}
		env.postResponse(t, env.ownerToken, lease, postResponseBody(rr.ID,
			hostapi.WireAskResponse{Answers: []hostapi.WireAskAnswer{{Selected: []string{"yes"}}}}, nil))
		select {
		case res := <-outcome:
			if res.err != nil {
				t.Fatalf("the answered ask failed after the resume: %v", res.err)
			}
			if len(res.response.Answers) != 1 || len(res.response.Answers[0].Selected) != 1 {
				t.Fatalf("the answered ask returned %+v, want one selected answer", res.response)
			}
		case <-time.After(streamExitTimeout):
			t.Fatal("the answered ask did not settle after the resume")
		}
		f.stream.close()
		env.waitStreamExit(t, streamExitTimeout, "client-gone")
	})
}

// TestRefusedResumeEntersReconnectGrace covers the refused Last-Event-ID path:
// stream.ready{eventsTruncated:true} + resync.required ends the stream and the
// subscription enters its reconnect grace instead of staying in the hub forever
// with no timer. Reconnecting within the grace is allowed; letting the grace run
// out removes the subscription so a later open answers 410 Gone, and once the
// grace timer is armed the subscription cannot outlive a client that never
// comes back.
func TestRefusedResumeEntersReconnectGrace(t *testing.T) {
	env := newTestEnv(t)
	f := openOwnerStream(t, env)
	env.drainStreamExits()

	for i := 1; i <= 2; i++ {
		env.emit(t, 0, agenthost.TextDelta{RunID: "r1", Delta: fmt.Sprintf("d%d", i)})
		if _, n := f.nextEvent(); n.Params.Seq != uint64(i) {
			t.Fatalf("setup event seq %d, want %d", n.Params.Seq, i)
		}
	}

	// A status query (not a stream) triggers nothing; the subscription is live.
	openRefused := func() *sseClient {
		t.Helper()
		c := openSSE(t, env.client, env.baseURL(), "/v2/events?subscription="+url.QueryEscape(f.subID),
			map[string]string{
				"Authorization": "Bearer " + f.token,
				"X-Pigo-Lease":  f.lease,
				"Last-Event-ID": f.epoch + ":99",
			})
		readyFrame := c.nextData(streamExitTimeout)
		ready := decodeNotification(t, readyFrame)
		assertEventType(t, readyFrame, ready, hostapi.EventTypeStreamReady)
		var readyData hostapi.WireStreamReadyData
		if err := json.Unmarshal(ready.Params.Data, &readyData); err != nil {
			t.Fatalf("decode stream.ready: %v", err)
		}
		if !readyData.EventsTruncated {
			t.Fatalf("refused stream.ready %+v, want eventsTruncated", readyData)
		}
		resyncFrame := c.nextData(streamExitTimeout)
		resyncN := decodeNotification(t, resyncFrame)
		assertEventType(t, resyncFrame, resyncN, hostapi.EventTypeResyncRequired)
		if _, err := c.next(streamExitTimeout); err == nil {
			t.Fatal("the refused stream stayed open after resync.required")
		}
		c.close()
		env.waitStreamExit(t, streamExitTimeout, "truncated")
		return c
	}

	// First refusal: the subscription is paused into its reconnect grace and
	// stays in the hub, buffering events, until a reconnect or expiry.
	openRefused()
	env.drainStreamExits()
	if _, ok := env.m.Subscription(f.subID); !ok {
		t.Fatal("a refused resume removed the subscription instead of pausing it into the grace")
	}

	// Reconnecting inside the grace with a valid position succeeds (the grace
	// timer is cancelled by AcquireStream — openStreamFor takes over the
	// stream), which proves the pause did not wedge the subscription.
	reconnected := openStreamFor(t, env, f.token, f.lease, f.sessionID, f.subID, f.epoch,
		map[string]string{"Last-Event-ID": fmt.Sprintf("%s:%d", f.epoch, 2)})
	if reconnected.ready.FromSeq != 3 || reconnected.ready.LastSeq != 2 {
		t.Fatalf("reconnect after a refused resume: fromSeq %d lastSeq %d, want 3/2",
			reconnected.ready.FromSeq, reconnected.ready.LastSeq)
	}
	reconnected.stream.close()
	env.waitStreamExit(t, streamExitTimeout, "client-gone")

	// Second refusal with no reconnect afterwards: when the grace elapses on the
	// fake clock, the subscription is removed and a later open is 410 Gone.
	openRefused()
	env.drainStreamExits()
	if _, ok := env.m.Subscription(f.subID); !ok {
		t.Fatal("the paused subscription vanished before the grace elapsed")
	}
	env.clock.Advance(31 * time.Second) // past the 30s reconnect grace
	waitFor(t, "the grace to remove the refused subscription", func() bool {
		_, ok := env.m.Subscription(f.subID)
		return !ok
	})
	resp, body := env.do(t, http.MethodGet, "/v2/events?subscription="+url.QueryEscape(f.subID), nil,
		streamAuthHeader(f.token, f.lease))
	if resp.StatusCode != http.StatusGone {
		t.Fatalf("GET /v2/events after the refused-resume grace: HTTP %d, want 410 (%s)",
			resp.StatusCode, truncate(body, 120))
	}
}

// TestTicketOnlyStreamSettlesAskFailClosed covers the ask half of TC-HTTP-028 and
// the renewal rule that goes with it: a ticket-only stream cannot answer a
// reverse request, so the ask is settled fail-closed with an error without being
// written to the stream, and settling it renews no lease.
func TestTicketOnlyStreamSettlesAskFailClosed(t *testing.T) {
	const ttl = 300 * time.Millisecond
	env := leaseEnv(t, ttl, 100*time.Millisecond)
	lease := env.ownerLease(t)
	created := env.createSession(t, env.ownerToken, lease)
	tk := env.issueTicket(t, env.ownerToken, lease, created.Session.ID, created.SubscriptionID)
	env.drainStreamExits()

	stream := openSSE(t, env.client, env.baseURL(), ticketPath(created.SubscriptionID, tk.Ticket), nil)
	readyFrame := stream.nextData(streamExitTimeout)
	ready := decodeNotification(t, readyFrame)
	assertEventType(t, readyFrame, ready, hostapi.EventTypeStreamReady)

	// The ask must be settled fail-closed, not left hanging for the client.
	ask := env.startAsk(t, 0, "approve this?")
	select {
	case res := <-ask:
		if res.err == nil {
			t.Fatalf("the ticket-only stream answered an ask: %+v", res)
		}
		if len(res.response.Answers) != 0 {
			t.Fatalf("the ticket-only stream returned answers %+v, want none", res.response)
		}
	case <-time.After(streamExitTimeout):
		t.Fatal("the ticket-only stream left the ask hanging")
	}

	// Nothing was written to the client for the settled request: no frame at all
	// arrives before the heartbeat (the timeout closes the stream like a browser
	// tab being closed).
	if frame, err := stream.next(200 * time.Millisecond); err == nil {
		t.Fatalf("the ticket-only stream was sent a frame for the settled ask: %+v", frame)
	}
	env.waitStreamExit(t, streamExitTimeout, "client-gone")

	// Settling the reverse request renewed nothing: past the lease TTL measured
	// from the stream open, the lease is gone.
	env.clock.Advance(ttl + 50*time.Millisecond)
	waitFor(t, "the sweep to release the lapsed lease", func() bool {
		_, _, ok := env.m.LeaseIdentity(lease)
		return !ok
	})
	env.requireErrorCode(t, env.ownerToken, lease, hostapi.MethodSessionList,
		hostapi.WireSessionListParams{}, hostapi.ErrCodeLeaseExpired)
	env.requireErrorCode(t, env.ownerToken, lease, hostapi.MethodSessionState,
		hostapi.WireSessionIDParams{SessionID: created.Session.ID}, hostapi.ErrCodeLeaseExpired)
}
