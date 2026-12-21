// This file tests the client's SSE subscription stream
// (spec-host-standard-interface §4.4, §5.2, §6.3, §7.1): the stream.ready /
// sequenced / control / wait-for-ready ordering, keep-alive comments, the
// reconnect with Last-Event-ID inside the grace, resync.required as the terminal
// signal, the ticket query with Bearer priority, and the background lease
// renewer.
package hostclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/hostapi"
)

// seqEvent builds one sequenced WireEvent with data.
func seqEvent(t *testing.T, epoch string, seq uint64, typ string, data any) hostapi.WireEvent {
	t.Helper()
	return hostapi.WireEvent{
		Type:      typ,
		SessionID: "s1",
		Epoch:     epoch,
		Seq:       seq,
		Data:      mustRaw(t, data),
	}
}

// ctrlEvent builds one unsequenced control WireEvent.
func ctrlEvent(t *testing.T, typ string, data any) hostapi.WireEvent {
	t.Helper()
	return hostapi.WireEvent{Type: typ, SessionID: "s1", Data: mustRaw(t, data)}
}

// TestHTTPSSEStreamReadyEventsControlAndHeartbeat pins the SSE → pipeline
// mapping (§4.4, §5.2): stream.ready reaches OnControl first, sequenced events
// with `id: <epoch>:<seq>` reach OnEvent in order with epoch/seq intact, control
// notifications (state.changed, tool.view, tool.closed) reach OnControl only,
// `: ping` comments and unknown notifications are ignored, and the delivered
// event position advances with the sequenced events alone.
func TestHTTPSSEStreamReadyEventsControlAndHeartbeat(t *testing.T) {
	const token = "sse-token-value"
	h := newHTTPTestHost(t, token)
	h.onEvents(func(w http.ResponseWriter, r *http.Request, n int) {
		s := sseStart(t, w)
		s.retry(2000)
		s.notify(ctrlEvent(t, hostapi.EventTypeStreamReady, hostapi.WireStreamReadyData{
			Epoch: "e-1", FromSeq: 1, LastSeq: 0, SubscriptionID: "sub-1",
		}))
		s.comment("ping")
		s.event(seqEvent(t, "e-1", 1, hostapi.EventTypeTextDelta, hostapi.WireTextDeltaData{Delta: "a"}))
		s.comment("ping")
		s.event(seqEvent(t, "e-1", 2, hostapi.EventTypeTextDelta, hostapi.WireTextDeltaData{Delta: "b"}))
		s.notify(ctrlEvent(t, hostapi.EventTypeStateChanged, hostapi.WireStateChangedData{Rev: 7}))
		s.notify(ctrlEvent(t, hostapi.EventTypeToolView, hostapi.WireToolViewData{
			AttachmentID: "a1", CallID: "c1", ViewSeq: 1, Kind: "text", Text: "view",
		}))
		s.notify(ctrlEvent(t, hostapi.EventTypeToolClosed, hostapi.WireToolClosedData{
			AttachmentID: "a1", CallID: "c1", Reason: "ended",
		}))
		s.event(seqEvent(t, "e-1", 3, hostapi.EventTypeDone, hostapi.WireDoneData{}))
		// An unknown notification method and an unknown (unsequenced) event type
		// must not break the stream or reach the ordered event channel.
		s.notifyMethod("future.notification", map[string]int{"x": 1})
		s.notify(hostapi.WireEvent{Type: "future.event", SessionID: "s1"})
		s.keepOpen(r)
	})
	c := connectHTTPTest(t, h, token, nil)

	events := make(chan hostapi.WireEvent, 16)
	controls := make(chan hostapi.WireEvent, 16)
	defer c.OnEvent(func(ev hostapi.WireEvent) { events <- ev })()
	defer c.OnControl(func(ev hostapi.WireEvent) { controls <- ev })()

	sub, err := c.Subscribe(context.Background(), SubscribeOptions{SubscriptionID: "sub-1", SessionID: "s1"})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer func() { _ = sub.Close() }()

	// The first control frame is stream.ready, before any event.
	select {
	case ev := <-controls:
		if ev.Type != hostapi.EventTypeStreamReady {
			t.Fatalf("first control event = %q, want stream.ready", ev.Type)
		}
		var ready hostapi.WireStreamReadyData
		if err := json.Unmarshal(ev.Data, &ready); err != nil {
			t.Fatalf("decode stream.ready data: %v", err)
		}
		if ready.Epoch != "e-1" || ready.FromSeq != 1 || ready.SubscriptionID != "sub-1" {
			t.Fatalf("stream.ready = %+v, want epoch e-1 fromSeq 1 subscription sub-1", ready)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no stream.ready control frame arrived")
	}

	// Three sequenced events, in order, with epoch and seq preserved.
	wantTypes := []string{hostapi.EventTypeTextDelta, hostapi.EventTypeTextDelta, hostapi.EventTypeDone}
	for i, wantType := range wantTypes {
		select {
		case ev := <-events:
			if ev.Type != wantType {
				t.Fatalf("event %d type = %q, want %q", i, ev.Type, wantType)
			}
			if ev.Epoch != "e-1" || ev.Seq != uint64(i+1) || ev.SessionID != "s1" {
				t.Fatalf("event %d = %+v, want epoch e-1 seq %d session s1", i, ev, i+1)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("sequenced event %d (%s) never arrived", i, wantType)
		}
	}

	// The remaining control notifications, and never a sequenced one.
	wantControls := []string{
		hostapi.EventTypeStateChanged,
		hostapi.EventTypeToolView,
		hostapi.EventTypeToolClosed,
		"future.event",
	}
	for i, want := range wantControls {
		select {
		case ev := <-controls:
			if ev.Type != want {
				t.Fatalf("control %d type = %q, want %q", i, ev.Type, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("control notification %d (%s) never arrived", i, want)
		}
	}

	// No control notification leaked into the ordered event channel, and the
	// unknown notification method produced nothing at all.
	select {
	case ev := <-events:
		t.Fatalf("unexpected extra event on OnEvent: %+v", ev)
	case <-time.After(100 * time.Millisecond):
	}
	select {
	case ev := <-controls:
		t.Fatalf("unexpected extra control on OnControl: %+v", ev)
	case <-time.After(50 * time.Millisecond):
	}

	// Only sequenced events advanced the delivered position, and the frame's
	// `id:` line was the value recorded.
	epoch, seq, ok := sub.EventID()
	if !ok || epoch != "e-1" || seq != 3 {
		t.Fatalf("EventID() = (%q, %d, %v), want (e-1, 3, true)", epoch, seq, ok)
	}

	// The stream request carried the Bearer credential and asked for SSE; a
	// first open sends no Last-Event-ID.
	reqs := h.sseRequests()
	if len(reqs) == 0 {
		t.Fatal("the host saw no /v2/events request")
	}
	first := reqs[0]
	if got := first.Header.Get("Authorization"); got != "Bearer "+token {
		t.Fatalf("stream Authorization = %q, want the Bearer token", got)
	}
	if got := first.Header.Get("Accept"); !strings.Contains(got, "text/event-stream") {
		t.Fatalf("stream Accept = %q, want text/event-stream", got)
	}
	if got := first.Header.Get("Last-Event-ID"); got != "" {
		t.Fatalf("first stream Last-Event-ID = %q, want none", got)
	}
}

// TestHTTPSSEReconnectSendsLastEventIDAndStopsOnTruncated pins §5.2's reconnect
// rules: a dropped stream is reopened carrying Last-Event-ID of the last
// sequenced event delivered (control frames never move it), delivery continues
// from where it stopped, and a refused resume (stream.ready{eventsTruncated} +
// resync.required) ends the subscription instead of reconnecting forever.
func TestHTTPSSEReconnectSendsLastEventIDAndStopsOnTruncated(t *testing.T) {
	const token = "reconnect-token-value"
	h := newHTTPTestHost(t, token)
	h.onEvents(func(w http.ResponseWriter, r *http.Request, n int) {
		s := sseStart(t, w)
		switch n {
		case 0:
			s.notify(ctrlEvent(t, hostapi.EventTypeStreamReady, hostapi.WireStreamReadyData{
				Epoch: "e-1", FromSeq: 1, LastSeq: 0, SubscriptionID: "sub-1",
			}))
			for seq := uint64(1); seq <= 3; seq++ {
				s.event(seqEvent(t, "e-1", seq, hostapi.EventTypeTextDelta, hostapi.WireTextDeltaData{Delta: "x"}))
			}
			// A control frame after seq 3 must not advance Last-Event-ID.
			s.notify(ctrlEvent(t, hostapi.EventTypeStateChanged, hostapi.WireStateChangedData{Rev: 3}))
			// Returning ends the stream (the host dropped it).
		case 1:
			s.notify(ctrlEvent(t, hostapi.EventTypeStreamReady, hostapi.WireStreamReadyData{
				Epoch: "e-1", FromSeq: 4, LastSeq: 3, SubscriptionID: "sub-1",
			}))
			s.event(seqEvent(t, "e-1", 4, hostapi.EventTypeTextDelta, hostapi.WireTextDeltaData{Delta: "y"}))
			s.event(seqEvent(t, "e-1", 5, hostapi.EventTypeDone, hostapi.WireDoneData{}))
		default:
			// The resume position is refused: eventsTruncated + resync.required.
			s.notify(ctrlEvent(t, hostapi.EventTypeStreamReady, hostapi.WireStreamReadyData{
				Epoch: "e-2", FromSeq: 1, LastSeq: 0, EventsTruncated: true, SubscriptionID: "sub-1",
			}))
			s.notify(ctrlEvent(t, hostapi.EventTypeResyncRequired, hostapi.WireResyncRequiredData{
				SessionID: "s1", LastSeq: 5, Reason: hostapi.ResyncSequenceGap,
			}))
		}
	})
	c := connectHTTPTest(t, h, token, nil)

	events := make(chan hostapi.WireEvent, 32)
	controls := make(chan hostapi.WireEvent, 32)
	defer c.OnEvent(func(ev hostapi.WireEvent) { events <- ev })()
	defer c.OnControl(func(ev hostapi.WireEvent) { controls <- ev })()

	sub, err := c.Subscribe(context.Background(), SubscribeOptions{SubscriptionID: "sub-1", SessionID: "s1"})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer func() { _ = sub.Close() }()

	// seq 1..5 arrive in order across the reconnect.
	for seq := uint64(1); seq <= 5; seq++ {
		select {
		case ev := <-events:
			if ev.Epoch != "e-1" || ev.Seq != seq {
				t.Fatalf("event %d = (epoch %q seq %d), want (e-1, %d)", seq, ev.Epoch, ev.Seq, seq)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("event seq %d never arrived across the reconnect", seq)
		}
	}

	// The refused resume ended the subscription with a resync.
	select {
	case <-sub.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("Subscription.Done did not close after resync.required")
	}
	if err := sub.Err(); err != nil {
		t.Fatalf("Subscription.Err = %v, want nil after a protocol resync", err)
	}
	select {
	case data := <-sub.ResyncCh():
		if data.Reason != hostapi.ResyncSequenceGap || data.LastSeq != 5 || data.SessionID != "s1" {
			t.Fatalf("resync payload = %+v, want sequence-gap at lastSeq 5 for s1", data)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no resync payload arrived on ResyncCh")
	}

	// OnControl saw the ready frames and the resync.required. The control queue
	// is delivered by the dispatcher goroutine, so it may lag Done by a moment.
	sawResync := false
	controlDeadline := time.After(5 * time.Second)
	for !sawResync {
		select {
		case ev := <-controls:
			if ev.Type == hostapi.EventTypeResyncRequired {
				sawResync = true
			}
		case <-controlDeadline:
			t.Fatal("OnControl never saw resync.required")
		}
	}

	// The reconnect carried the last SEQUENCED event id, never a control frame.
	reqs := h.sseRequests()
	if len(reqs) < 3 {
		t.Fatalf("the host saw %d stream requests, want at least 3 (initial + 2 reconnects)", len(reqs))
	}
	if got := reqs[0].Header.Get("Last-Event-ID"); got != "" {
		t.Fatalf("initial stream Last-Event-ID = %q, want none", got)
	}
	if got := reqs[1].Header.Get("Last-Event-ID"); got != "e-1:3" {
		t.Fatalf("first reconnect Last-Event-ID = %q, want e-1:3 (the control frame must not advance it)", got)
	}
	if got := reqs[2].Header.Get("Last-Event-ID"); got != "e-1:5" {
		t.Fatalf("second reconnect Last-Event-ID = %q, want e-1:5", got)
	}
	if _, bad := reqs[0].Query["afterSeq"]; bad {
		t.Fatal("the client sent afterSeq, which /v2/events rejects")
	}

	// After a truncated resume the client stops: no further stream requests.
	before := len(h.sseRequests())
	time.Sleep(400 * time.Millisecond)
	if after := len(h.sseRequests()); after != before {
		t.Fatalf("the client kept reconnecting after the truncated resume (%d -> %d requests)", before, after)
	}
}

// TestHTTPSSEResyncAndReconnectGraceExpiry pins the two terminal paths of a
// stream: resync.required ends it cleanly (no reconnect), and a stream that
// cannot be reopened inside the reconnect grace ends with an error. Neither
// closes the client itself — its RPC side stays usable.
func TestHTTPSSEResyncAndReconnectGraceExpiry(t *testing.T) {
	const token = "grace-token-value"

	t.Run("resync.required ends the subscription", func(t *testing.T) {
		h := newHTTPTestHost(t, token)
		h.onEvents(func(w http.ResponseWriter, r *http.Request, n int) {
			s := sseStart(t, w)
			s.notify(ctrlEvent(t, hostapi.EventTypeStreamReady, hostapi.WireStreamReadyData{
				Epoch: "e-1", FromSeq: 1, LastSeq: 0, SubscriptionID: "sub-1",
			}))
			s.event(seqEvent(t, "e-1", 1, hostapi.EventTypeTextDelta, hostapi.WireTextDeltaData{Delta: "a"}))
			s.notify(ctrlEvent(t, hostapi.EventTypeResyncRequired, hostapi.WireResyncRequiredData{
				SessionID: "s1", LastSeq: 1, Reason: hostapi.ResyncOverflow,
			}))
		})
		c := connectHTTPTest(t, h, token, nil)
		sub, err := c.Subscribe(context.Background(), SubscribeOptions{SubscriptionID: "sub-1", SessionID: "s1"})
		if err != nil {
			t.Fatalf("Subscribe: %v", err)
		}
		select {
		case <-sub.Done():
		case <-time.After(5 * time.Second):
			t.Fatal("Subscription.Done did not close after resync.required")
		}
		select {
		case data := <-sub.ResyncCh():
			if data.Reason != hostapi.ResyncOverflow {
				t.Fatalf("resync reason = %q, want overflow", data.Reason)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no resync payload arrived")
		}
		if err := sub.Err(); err != nil {
			t.Fatalf("Subscription.Err = %v, want nil for a protocol resync", err)
		}
		// resync is terminal: no reconnect attempt.
		before := len(h.sseRequests())
		time.Sleep(400 * time.Millisecond)
		if after := len(h.sseRequests()); after != before {
			t.Fatalf("the client reconnected after resync.required (%d -> %d stream requests)", before, after)
		}
		select {
		case <-c.Done():
			t.Fatal("Client.Done closed for a subscription resync; the RPC side must stay usable")
		default:
		}
	})

	t.Run("reconnect past the grace stops with an error", func(t *testing.T) {
		h := newHTTPTestHost(t, token)
		h.onEvents(func(w http.ResponseWriter, r *http.Request, n int) {
			if n == 0 {
				s := sseStart(t, w)
				s.notify(ctrlEvent(t, hostapi.EventTypeStreamReady, hostapi.WireStreamReadyData{
					Epoch: "e-1", FromSeq: 1, LastSeq: 0, SubscriptionID: "sub-1",
				}))
				s.event(seqEvent(t, "e-1", 1, hostapi.EventTypeTextDelta, hostapi.WireTextDeltaData{Delta: "a"}))
				return // drop the stream
			}
			// Every reconnect is refused as "shutting down" (retryable).
			http.Error(w, "shutting down", http.StatusServiceUnavailable)
		})
		c := connectHTTPTest(t, h, token, nil)
		start := time.Now()
		sub, err := c.Subscribe(context.Background(), SubscribeOptions{
			SubscriptionID: "sub-1", SessionID: "s1", ReconnectGrace: 150 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("Subscribe: %v", err)
		}
		select {
		case <-sub.Done():
		case <-time.After(10 * time.Second):
			t.Fatal("Subscription.Done did not close after the reconnect grace expired")
		}
		elapsed := time.Since(start)
		if elapsed > 5*time.Second {
			t.Fatalf("the grace expiry took %s, want it bounded by the 150ms grace", elapsed)
		}
		err = sub.Err()
		if err == nil {
			t.Fatal("Subscription.Err is nil after the grace expired, want the failure")
		}
		if !strings.Contains(err.Error(), "did not recover") {
			t.Fatalf("Subscription.Err = %v, want it to name the grace expiry", err)
		}
		select {
		case <-c.Done():
			t.Fatal("Client.Done closed for a subscription failure; the RPC side must stay usable")
		default:
		}
		// The client still works for RPC after the subscription died.
		h.on(hostapi.MethodHostStatus, func(rec rpcRecord) (any, *hostapi.WireError) {
			return hostapi.WireHostStatus{PID: 4242}, nil
		})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := c.ServerStatus(ctx); err != nil {
			t.Fatalf("host.status after the stream died: %v", err)
		}
	})

	t.Run("401 on reconnect is terminal at once", func(t *testing.T) {
		h := newHTTPTestHost(t, token)
		h.onEvents(func(w http.ResponseWriter, r *http.Request, n int) {
			if n == 0 {
				s := sseStart(t, w)
				s.notify(ctrlEvent(t, hostapi.EventTypeStreamReady, hostapi.WireStreamReadyData{
					Epoch: "e-1", FromSeq: 1, LastSeq: 0, SubscriptionID: "sub-1",
				}))
				return
			}
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		})
		c := connectHTTPTest(t, h, token, nil)
		sub, err := c.Subscribe(context.Background(), SubscribeOptions{SubscriptionID: "sub-1", SessionID: "s1"})
		if err != nil {
			t.Fatalf("Subscribe: %v", err)
		}
		select {
		case <-sub.Done():
		case <-time.After(5 * time.Second):
			t.Fatal("Subscription.Done did not close after a 401 reconnect refusal")
		}
		if err := sub.Err(); err == nil {
			t.Fatal("Subscription.Err is nil after a 401 refusal, want the refusal")
		} else if !errors.Is(err, hostapi.ErrUnauthorized) {
			t.Fatalf("Subscription.Err = %v, want it to match hostapi.ErrUnauthorized", err)
		}
		if got := len(h.sseRequests()); got != 2 {
			t.Fatalf("the host saw %d stream requests, want 2 (a 401 is not retried)", got)
		}
	})
}

// TestHTTPSSETicketQueryAndBearerPriority pins §5.2's stream authentication
// rules: With WithoutBearer the stream carries ?ticket= and NO Authorization
// header; by default it carries the Bearer token; a ticket without WithoutBearer
// is never put in the URL (Bearer wins); and `afterSeq` is never sent.
func TestHTTPSSETicketQueryAndBearerPriority(t *testing.T) {
	const token = "ticket-token-value"
	const ticket = "tk-ticket-value"
	h := newHTTPTestHost(t, token)
	h.ticket = ticket
	h.onEvents(func(w http.ResponseWriter, r *http.Request, n int) {
		s := sseStart(t, w)
		s.notify(ctrlEvent(t, hostapi.EventTypeStreamReady, hostapi.WireStreamReadyData{
			Epoch: "e-1", FromSeq: 1, LastSeq: 0,
		}))
		s.keepOpen(r)
	})
	c := connectHTTPTest(t, h, token, nil)

	subscribeAndWait := func(t *testing.T, opts SubscribeOptions) *Subscription {
		t.Helper()
		before := len(h.sseRequests())
		sub, err := c.Subscribe(context.Background(), opts)
		if err != nil {
			t.Fatalf("Subscribe(%+v): %v", opts, err)
		}
		waitForHTTP(t, 5*time.Second, "the stream request", func() bool {
			return len(h.sseRequests()) > before
		})
		return sub
	}

	t.Run("without bearer uses the ticket query", func(t *testing.T) {
		sub := subscribeAndWait(t, SubscribeOptions{SubscriptionID: "sub-ticket", SessionID: "s1", Ticket: ticket, WithoutBearer: true})
		defer func() { _ = sub.Close() }()
		reqs := h.sseRequests()
		req := reqs[len(reqs)-1]
		if got := req.Query.Get("subscription"); got != "sub-ticket" {
			t.Fatalf("stream subscription = %q, want sub-ticket", got)
		}
		if got := req.Query.Get("ticket"); got != ticket {
			t.Fatalf("stream ticket = %q, want the issued ticket", got)
		}
		if got := req.Header.Get("Authorization"); got != "" {
			t.Fatalf("ticket-only stream Authorization = %q, want none", got)
		}
		if got := req.Header.Get("X-Pigo-Lease"); got != "" {
			t.Fatalf("ticket-only stream X-Pigo-Lease = %q, want none (the ticket binds the lease)", got)
		}
	})

	t.Run("default uses the bearer token and no ticket", func(t *testing.T) {
		sub := subscribeAndWait(t, SubscribeOptions{SubscriptionID: "sub-bearer", SessionID: "s1"})
		defer func() { _ = sub.Close() }()
		reqs := h.sseRequests()
		req := reqs[len(reqs)-1]
		if got := req.Header.Get("Authorization"); got != "Bearer "+token {
			t.Fatalf("stream Authorization = %q, want the Bearer token", got)
		}
		// The stream is scoped to the lease that owns the subscription (§5.4): a
		// Bearer stream must name it, or the host answers 403.
		lease := c.LeaseID()
		if lease == "" {
			t.Fatal("the client holds no lease after hello")
		}
		if got := req.Header.Get("X-Pigo-Lease"); got != lease {
			t.Fatalf("stream X-Pigo-Lease = %q, want the hello lease %q", got, lease)
		}
		if _, has := req.Query["ticket"]; has {
			t.Fatal("a bearer stream carried a ticket query parameter")
		}
	})

	t.Run("ticket without WithoutBearer keeps bearer priority", func(t *testing.T) {
		sub := subscribeAndWait(t, SubscribeOptions{SubscriptionID: "sub-both", SessionID: "s1", Ticket: ticket})
		defer func() { _ = sub.Close() }()
		reqs := h.sseRequests()
		req := reqs[len(reqs)-1]
		if got := req.Header.Get("Authorization"); got != "Bearer "+token {
			t.Fatalf("stream Authorization = %q, want the Bearer token", got)
		}
		if _, has := req.Query["ticket"]; has {
			t.Fatal("Bearer priority was not kept: the URL carried a ticket too")
		}
	})

	t.Run("afterSeq is never sent", func(t *testing.T) {
		for i, req := range h.sseRequests() {
			for key := range req.Query {
				if strings.EqualFold(key, "afterSeq") {
					t.Fatalf("stream request %d carried afterSeq (query %v)", i, req.Query)
				}
			}
		}
	})

	t.Run("WithoutBearer needs a ticket and a subscription id is required", func(t *testing.T) {
		if _, err := c.Subscribe(context.Background(), SubscribeOptions{SubscriptionID: "sub-1", WithoutBearer: true}); err == nil {
			t.Fatal("Subscribe with WithoutBearer and no ticket succeeded, want an error")
		}
		if _, err := c.Subscribe(context.Background(), SubscribeOptions{SessionID: "s1"}); err == nil {
			t.Fatal("Subscribe with no SubscriptionID succeeded, want an error")
		}
	})
}

// TestHTTPLeaseRenewerKeepsLeaseAlive pins §5.2 item 3: the background renewer
// sends hello with the lease this client holds before the advertised TTL
// expires, the lease id from the renewal answer is what later requests carry,
// an ERR_LEASE_EXPIRED (1018) renewal retries hello without any lease id, and
// the renewer stops on Close.
func TestHTTPLeaseRenewerKeepsLeaseAlive(t *testing.T) {
	const token = "renew-token-value"

	t.Run("renews before expiry and adopts the new lease", func(t *testing.T) {
		h := newHTTPTestHost(t, token)
		h.leaseTTLMs = 200
		h.onHello(func(rec rpcRecord) (hostapi.WireHelloResult, int, *hostapi.WireError) {
			limits := hostapi.DefaultLimits()
			limits.LeaseTTLMs = 200
			if rec.leaseHeader() == "" {
				return helloResultFixture("l-1", limits), 0, nil
			}
			// The renewal carried the lease it held; the host rotates it.
			return helloResultFixture("l-2", limits), 0, nil
		})
		h.on(hostapi.MethodHostStatus, func(rec rpcRecord) (any, *hostapi.WireError) {
			return hostapi.WireHostStatus{PID: 4242}, nil
		})
		c, err := Connect(Options{
			Dir: t.TempDir(), Transport: TransportHTTP, URL: h.URL(), Token: token,
			Client: "http-test/1", CallTimeout: 5 * time.Second,
		})
		if err != nil {
			t.Fatalf("Connect: %v", err)
		}
		if got := c.LeaseID(); got != "l-1" {
			t.Fatalf("LeaseID after hello = %q, want l-1", got)
		}

		// The renewer sends hello with the lease it holds, well before the TTL.
		waitForHTTP(t, 5*time.Second, "a renewal hello", func() bool {
			hellos := h.hellos()
			return len(hellos) >= 2 && hellos[1].leaseHeader() == "l-1"
		})
		hellos := h.hellos()
		var renewParams hostapi.WireHelloParams
		if err := json.Unmarshal(hellos[1].Params, &renewParams); err != nil {
			t.Fatalf("decode renewal params: %v", err)
		}
		if renewParams.LeaseID != "l-1" {
			t.Fatalf("renewal params.leaseId = %q, want l-1", renewParams.LeaseID)
		}
		if got := hellos[1].bearer(); got != "Bearer "+token {
			t.Fatalf("renewal Authorization = %q, want the Bearer token", got)
		}

		// The rotated lease id is adopted and used on later requests.
		waitForHTTP(t, 5*time.Second, "the renewed lease id", func() bool {
			return c.LeaseID() == "l-2"
		})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := c.ServerStatus(ctx); err != nil {
			t.Fatalf("host.status after renewal: %v", err)
		}
		calls := h.rpcCalls()
		if len(calls) == 0 {
			t.Fatal("host.status never reached the host")
		}
		if got := calls[len(calls)-1].leaseHeader(); got != "l-2" {
			t.Fatalf("host.status X-Pigo-Lease = %q, want the renewed lease l-2", got)
		}

		// Close stops the renewer: no hello after it returned.
		if err := c.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		after := len(h.hellos())
		time.Sleep(450 * time.Millisecond)
		if got := len(h.hellos()); got != after {
			t.Fatalf("the renewer kept sending hello after Close (%d -> %d)", after, got)
		}
		c.mu.Lock()
		r := c.renew
		c.mu.Unlock()
		if r == nil {
			t.Fatal("the client has no renewer state after Connect")
		}
		select {
		case <-r.done:
		default:
			t.Fatal("the renewer goroutine is still running after Close")
		}
	})

	t.Run("1018 from the renewal retries hello without a lease", func(t *testing.T) {
		h := newHTTPTestHost(t, token)
		h.leaseTTLMs = 200
		var minted atomic.Int32
		h.onHello(func(rec rpcRecord) (hostapi.WireHelloResult, int, *hostapi.WireError) {
			limits := hostapi.DefaultLimits()
			limits.LeaseTTLMs = 200
			if rec.leaseHeader() != "" {
				return hostapi.WireHelloResult{}, 0, hostapi.NewError(hostapi.ErrCodeLeaseExpired, "lease expired")
			}
			n := minted.Add(1)
			return helloResultFixture("l-fresh-"+string(rune('0'+n)), limits), 0, nil
		})
		c := connectHTTPTest(t, h, token, nil)
		if got := c.LeaseID(); got != "l-fresh-1" {
			t.Fatalf("LeaseID after hello = %q, want l-fresh-1", got)
		}
		// The renewal with a lease header got 1018; the retry without one minted
		// a fresh lease, which the client adopted.
		waitForHTTP(t, 5*time.Second, "a fresh lease after the 1018 renewal", func() bool {
			return c.LeaseID() == "l-fresh-2"
		})
		hellos := h.hellos()
		sawWithLease, sawFresh := false, false
		for i, rec := range hellos {
			if i == 0 {
				continue
			}
			if rec.leaseHeader() != "" {
				sawWithLease = true
				continue
			}
			if sawWithLease {
				sawFresh = true
			}
		}
		if !sawWithLease || !sawFresh {
			t.Fatalf("hellos = %d, saw a leased renewal %v and a lease-free retry %v; want both", len(hellos), sawWithLease, sawFresh)
		}
	})
}

// roundTripFunc adapts a function into an http.RoundTripper for the tests that
// need to fail one request path specifically.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// TestHTTPSSEStreamOpenErrorNeverLeaksTheTicket pins the credential rule for the
// browser-style stream: a transport failure arrives as a *url.Error whose
// message embeds the request URL — and that URL carries ?ticket= — so the client
// must scrub the ticket before the error reaches the caller, while still letting
// errors.As find the original.
func TestHTTPSSEStreamOpenErrorNeverLeaksTheTicket(t *testing.T) {
	const token = "ticket-token-value"
	const ticket = "tk-super-secret-ticket"
	h := newHTTPTestHost(t, token)
	c, err := Connect(Options{
		Dir: t.TempDir(), Transport: TransportHTTP, URL: h.URL(), Token: token,
		Client: "http-test/1", CallTimeout: 5 * time.Second,
		HTTPClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/v2/events" {
				return nil, &url.Error{Op: "Get", URL: req.URL.String(), Err: errors.New("connection refused")}
			}
			return http.DefaultTransport.RoundTrip(req)
		})},
	})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer func() { _ = c.Close() }()

	sub, err := c.Subscribe(context.Background(), SubscribeOptions{
		SubscriptionID: "sub-ticket", SessionID: "s1", Ticket: ticket, WithoutBearer: true,
		DisableReconnect: true,
	})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	select {
	case <-sub.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the stream did not end after the failed open")
	}
	serr := sub.Err()
	if serr == nil {
		t.Fatal("the failed stream open recorded no error")
	}
	if strings.Contains(serr.Error(), ticket) {
		t.Fatalf("stream error leaked the ticket: %v", serr)
	}
	if !strings.Contains(serr.Error(), "connection refused") {
		t.Fatalf("stream error %v lost the transport cause", serr)
	}
	var uerr *url.Error
	if !errors.As(serr, &uerr) {
		t.Fatalf("stream error %v does not unwrap to the transport error", serr)
	}
}
