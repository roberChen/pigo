// This file tests the client's event pipeline
// (spec-host-standard-interface §4.4, §7.1): sequenced events reach
// OnEvent/OnSessionEvent in arrival order, control notifications reach
// OnControl and never the ordered stream (the client-side half of TC-SEQ-013),
// an unknown type is still delivered with its Type preserved (TC-SEQ-010), a
// callback may call back into the client without deadlocking, and a panicking
// callback is contained and counted.
//
// Except for the two cases labelled TC-SEQ-010/TC-SEQ-013 above, the tests in
// this file are hostclient-internal supplementary cases, not §10 spec TCs; their
// contract lives in §4.4/§7.1. For TC-SEQ-013 this file covers only the
// client-side channel separation (control enters OnControl and never the ordered
// stream); the server-side half — seq continuity, replay excluding control and
// control being repeatable/not guaranteed to replay — is pinned by
// internal/hostmanager/seq_replay_test.go.
package hostclient

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/hostapi"
)

// eventSink collects delivered events under a mutex. The channel is buffered, so
// a sink callbacks never block the dispatcher.
type eventSink struct {
	mu  sync.Mutex
	got []hostapi.WireEvent
	ch  chan hostapi.WireEvent
}

func newEventSink() *eventSink { return &eventSink{ch: make(chan hostapi.WireEvent, 128)} }

func (s *eventSink) add(ev hostapi.WireEvent) {
	s.mu.Lock()
	s.got = append(s.got, ev)
	s.mu.Unlock()
	select {
	case s.ch <- ev:
	default:
	}
}

func (s *eventSink) snapshot() []hostapi.WireEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]hostapi.WireEvent(nil), s.got...)
}

func (s *eventSink) types() []string {
	out := []string{}
	for _, ev := range s.snapshot() {
		out = append(out, ev.Type)
	}
	return out
}

// waitEnqueued waits until the client's pipeline has enqueued n items (events
// and control notifications). A following FlushEvents is then a real barrier: a
// host push travels through the socket writer, the read loop and the queue, so
// flushing before the queue holds the frames would compare against a target of
// zero and return at once.
func waitEnqueued(t *testing.T, c *Client, n uint64) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		c.mu.Lock()
		got := c.enqueued
		c.mu.Unlock()
		if got >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("pipeline enqueued %d items, want %d", got, n)
		}
		time.Sleep(time.Millisecond)
	}
}

// pushSeq queues one sequenced event for session and returns nothing: the caller
// sequences with pushEvents below.
func pushSeq(conn *scriptedConn, sessionID, epoch string, seq uint64, typ string, data any) {
	var raw json.RawMessage
	if data != nil {
		raw = mustMarshal(conn.h.t, data)
	} else {
		raw = json.RawMessage(`{}`)
	}
	conn.pushEvent(hostapi.WireEvent{Type: typ, SessionID: sessionID, Epoch: epoch, Seq: seq, Data: raw})
}

// TestSequencedEventsReachOnEventFilteredBySession pins §4.4's two callback
// surfaces: OnEvent sees every sequenced event of every session in arrival
// order, OnSessionEvent only its own session's — and a control notification
// never enters either.
func TestSequencedEventsReachOnEventFilteredBySession(t *testing.T) {
	h, dir := newScriptedHost(t)
	c := connectScripted(t, dir)

	all, s1, s2 := newEventSink(), newEventSink(), newEventSink()
	c.OnEvent(all.add)
	c.OnSessionEvent("s1", s1.add)
	c.OnSessionEvent("s2", s2.add)

	conn := h.firstConn()
	pushSeq(conn, "s1", "e1", 1, hostapi.EventTypeRunStarted, hostapi.WireRunStartedData{Prompt: "a", RunID: "r1"})
	pushSeq(conn, "s2", "e9", 1, hostapi.EventTypeRunStarted, hostapi.WireRunStartedData{Prompt: "b", RunID: "r2"})
	conn.pushEvent(hostapi.WireEvent{Type: hostapi.EventTypeStateChanged, SessionID: "s1", Data: json.RawMessage(`{"rev":1}`)})
	pushSeq(conn, "s1", "e1", 2, hostapi.EventTypeTextDelta, hostapi.WireTextDeltaData{Delta: "x"})
	pushSeq(conn, "s2", "e9", 2, hostapi.EventTypeTextDelta, hostapi.WireTextDeltaData{Delta: "y"})
	pushSeq(conn, "s1", "e1", 3, hostapi.EventTypeDone, hostapi.WireDoneData{})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	waitEnqueued(t, c, 6) // 5 sequenced events and 1 control notification
	if err := c.FlushEvents(ctx); err != nil {
		t.Fatalf("FlushEvents: %v", err)
	}

	if got := all.types(); len(got) != 5 {
		t.Fatalf("OnEvent saw %v, want the 5 sequenced events", got)
	}
	// Arrival order, including the per-session Seq each carries.
	var seqs []string
	for _, ev := range all.snapshot() {
		seqs = append(seqs, fmt.Sprintf("%s/%d", ev.SessionID, ev.Seq))
	}
	want := []string{"s1/1", "s2/1", "s1/2", "s2/2", "s1/3"}
	for i := range want {
		if seqs[i] != want[i] {
			t.Fatalf("OnEvent order = %v, want %v", seqs, want)
		}
	}
	if got := len(s1.snapshot()); got != 3 {
		t.Fatalf("OnSessionEvent(s1) saw %d events, want 3", got)
	}
	for _, ev := range s1.snapshot() {
		if ev.SessionID != "s1" {
			t.Fatalf("OnSessionEvent(s1) received a %s event for %q", ev.Type, ev.SessionID)
		}
	}
	if got := len(s2.snapshot()); got != 2 {
		t.Fatalf("OnSessionEvent(s2) saw %d events, want 2", got)
	}
	// The control notification never reached the ordered stream.
	for _, sink := range []*eventSink{all, s1, s2} {
		for _, ev := range sink.snapshot() {
			if ev.Type == hostapi.EventTypeStateChanged {
				t.Fatalf("state.changed reached a sequenced-event callback: %v", sink.types())
			}
		}
	}
}

// TestControlNotificationsReachOnlyOnControl pins §4.4's unsequenced channel
// (the client-side half of TC-SEQ-013): every control type reaches OnControl in
// arrival order and none of them enters the ordered stream; a sequenced event
// never reaches OnControl either. The server-side half of TC-SEQ-013 (seq
// continuity, replay excluding control, control repeatable) is pinned by
// internal/hostmanager/seq_replay_test.go.
func TestControlNotificationsReachOnlyOnControl(t *testing.T) {
	h, dir := newScriptedHost(t)
	c := connectScripted(t, dir)

	events, controls := newEventSink(), newEventSink()
	c.OnEvent(events.add)
	c.OnControl(controls.add)

	conn := h.firstConn()
	controlTypes := []string{
		hostapi.EventTypeStateChanged,
		hostapi.EventTypeResyncRequired,
		hostapi.EventTypeStreamReady,
		hostapi.EventTypeToolView,
		hostapi.EventTypeToolClosed,
		hostapi.EventTypeServerShutdown,
	}
	for _, typ := range controlTypes {
		conn.pushEvent(hostapi.WireEvent{Type: typ, SessionID: "s1", Data: json.RawMessage(`{}`)})
	}
	pushSeq(conn, "s1", "e1", 1, hostapi.EventTypeTextDelta, hostapi.WireTextDeltaData{Delta: "hi"})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	waitEnqueued(t, c, 7) // 6 control notifications and 1 sequenced event
	if err := c.FlushEvents(ctx); err != nil {
		t.Fatalf("FlushEvents: %v", err)
	}

	if got := controls.types(); len(got) != len(controlTypes) {
		t.Fatalf("OnControl saw %v, want %v", got, controlTypes)
	}
	for i, typ := range controlTypes {
		if got := controls.snapshot()[i].Type; got != typ {
			t.Fatalf("OnControl[%d] = %q, want %q (order preserved)", i, got, typ)
		}
	}
	if got := events.types(); len(got) != 1 || got[0] != hostapi.EventTypeTextDelta {
		t.Fatalf("OnEvent saw %v, want only the text.delta", got)
	}
	for _, ev := range controls.snapshot() {
		if ev.IsSequenced() {
			t.Fatalf("a sequenced event (%s seq %d) reached OnControl", ev.Type, ev.Seq)
		}
	}
}

// TestUnknownEventTypeIsDeliveredWithTypePreserved pins forward compatibility
// (TC-SEQ-010, §4.4): a type this client does not know is delivered as-is,
// never an error and never a stream reset.
func TestUnknownEventTypeIsDeliveredWithTypePreserved(t *testing.T) {
	h, dir := newScriptedHost(t)
	c := connectScripted(t, dir)
	events := newEventSink()
	c.OnEvent(events.add)

	conn := h.firstConn()
	conn.pushEvent(hostapi.WireEvent{
		Type: "future.thing", SessionID: "s1", Epoch: "e1", Seq: 1,
		Data: json.RawMessage(`{"newField":42}`),
	})
	pushSeq(conn, "s1", "e1", 2, hostapi.EventTypeTextDelta, hostapi.WireTextDeltaData{Delta: "after"})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	waitEnqueued(t, c, 2)
	if err := c.FlushEvents(ctx); err != nil {
		t.Fatalf("FlushEvents: %v", err)
	}
	got := events.snapshot()
	if len(got) != 2 {
		t.Fatalf("delivered %d events, want 2: the unknown type must not stop the stream", len(got))
	}
	if got[0].Type != "future.thing" || got[0].Seq != 1 {
		t.Fatalf("unknown event = %+v, want Type future.thing with its Seq", got[0])
	}
	if string(got[0].Data) != `{"newField":42}` {
		t.Fatalf("unknown event data = %s, want it passed through", got[0].Data)
	}
	if got[1].Type != hostapi.EventTypeTextDelta {
		t.Fatalf("the event after the unknown type = %q", got[1].Type)
	}
}

// TestMalformedEventNotificationsAreIgnored pins the read loop's tolerance: an
// event notification whose params do not decode, or that carries no type, is
// dropped without ending the connection.
func TestMalformedEventNotificationsAreIgnored(t *testing.T) {
	h, dir := newScriptedHost(t)
	c := connectScripted(t, dir)
	events := newEventSink()
	c.OnEvent(events.add)

	conn := h.firstConn()
	conn.notify(hostapi.MethodEvent, "not-an-object")
	conn.notify(hostapi.MethodEvent, map[string]any{"sessionId": "s1"})      // no type
	conn.notify("some.other.notification", map[string]any{"whatever": true}) // unknown method
	pushSeq(conn, "s1", "e1", 1, hostapi.EventTypeTextDelta, hostapi.WireTextDeltaData{Delta: "ok"})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	waitEnqueued(t, c, 1)
	if err := c.FlushEvents(ctx); err != nil {
		t.Fatalf("FlushEvents: %v", err)
	}
	if got := events.types(); len(got) != 1 || got[0] != hostapi.EventTypeTextDelta {
		t.Fatalf("delivered %v, want only the well-formed text.delta", got)
	}
	// The connection survived the malformed frames.
	h.on("test.ping", func(cs *scriptedConn, f frame) { cs.respond(f, map[string]string{"pong": "yes"}) })
	var out map[string]string
	if err := c.CallInto(ctx, "test.ping", nil, &out); err != nil {
		t.Fatalf("test.ping after malformed notifications: %v", err)
	}
}

// TestUnregisterStopsDelivery pins the unregister contract for both channels:
// after unregistering, no further event or control notification reaches that
// callback, and other subscribers are unaffected.
func TestUnregisterStopsDelivery(t *testing.T) {
	h, dir := newScriptedHost(t)
	c := connectScripted(t, dir)
	dropped, kept := newEventSink(), newEventSink()
	unregEvent := c.OnEvent(dropped.add)
	c.OnEvent(kept.add)
	droppedControls, keptControls := newEventSink(), newEventSink()
	unregControl := c.OnControl(droppedControls.add)
	c.OnControl(keptControls.add)

	conn := h.firstConn()
	pushSeq(conn, "s1", "e1", 1, hostapi.EventTypeTextDelta, hostapi.WireTextDeltaData{Delta: "one"})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	waitEnqueued(t, c, 1)
	if err := c.FlushEvents(ctx); err != nil {
		t.Fatalf("FlushEvents: %v", err)
	}

	unregEvent()
	unregEvent() // idempotent
	unregControl()
	unregControl()
	conn.pushEvent(hostapi.WireEvent{Type: hostapi.EventTypeStateChanged, SessionID: "s1"})
	pushSeq(conn, "s1", "e1", 2, hostapi.EventTypeTextDelta, hostapi.WireTextDeltaData{Delta: "two"})
	waitEnqueued(t, c, 3)
	if err := c.FlushEvents(ctx); err != nil {
		t.Fatalf("FlushEvents after unregister: %v", err)
	}

	if got := len(dropped.snapshot()); got != 1 {
		t.Fatalf("the unregistered event callback received %d events, want 1 (before unregistering)", got)
	}
	if got := len(droppedControls.snapshot()); got != 0 {
		t.Fatalf("the unregistered control callback received %d notifications", got)
	}
	if got := len(kept.snapshot()); got != 2 {
		t.Fatalf("the still-registered event callback received %d events, want 2", got)
	}
	if got := len(keptControls.snapshot()); got != 1 {
		t.Fatalf("the still-registered control callback received %d notifications, want 1", got)
	}
}

// TestEventCallbackMayCallBackIntoTheClient pins §7.1's re-entrancy rule: a
// callback runs on the dispatcher goroutine, never on the read loop, so a
// callback that issues an RPC (a UI cancelling a turn from its renderer) cannot
// deadlock the connection.
func TestEventCallbackMayCallBackIntoTheClient(t *testing.T) {
	h, dir := newScriptedHost(t)
	h.on("test.ping", func(cs *scriptedConn, f frame) {
		cs.respond(f, map[string]string{"pong": "yes"})
	})
	c := connectScripted(t, dir)

	done := make(chan error, 1)
	var once sync.Once
	c.OnEvent(func(ev hostapi.WireEvent) {
		if ev.Type != hostapi.EventTypeNotice {
			return
		}
		once.Do(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var out map[string]string
			done <- c.CallInto(ctx, "test.ping", nil, &out)
		})
	})

	conn := h.firstConn()
	pushSeq(conn, "s1", "e1", 1, hostapi.EventTypeNotice, hostapi.WireNoticeData{Rev: 1, Text: "hi"})
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("a Call from inside an event callback failed: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a Call from inside an event callback deadlocked")
	}
}

// TestPanickingCallbackIsContainedAndCounted pins §7.1's callback isolation: a
// panicking subscriber is recovered, counted in CallbackErrors, and every later
// event still reaches the other subscribers and the same one.
func TestPanickingCallbackIsContainedAndCounted(t *testing.T) {
	h, dir := newScriptedHost(t)
	c := connectScripted(t, dir)
	good := newEventSink()
	c.OnEvent(func(ev hostapi.WireEvent) { panic("renderer exploded") })
	c.OnControl(func(ev hostapi.WireEvent) { panic("control renderer exploded") })
	c.OnEvent(good.add)

	conn := h.firstConn()
	pushSeq(conn, "s1", "e1", 1, hostapi.EventTypeTextDelta, hostapi.WireTextDeltaData{Delta: "a"})
	conn.pushEvent(hostapi.WireEvent{Type: hostapi.EventTypeStateChanged, SessionID: "s1"})
	pushSeq(conn, "s1", "e1", 2, hostapi.EventTypeTextDelta, hostapi.WireTextDeltaData{Delta: "b"})
	pushSeq(conn, "s1", "e1", 3, hostapi.EventTypeNotice, hostapi.WireNoticeData{Rev: 1, Text: "after"})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	waitEnqueued(t, c, 4)
	if err := c.FlushEvents(ctx); err != nil {
		t.Fatalf("FlushEvents: %v", err)
	}
	if got := good.types(); len(got) != 3 {
		t.Fatalf("the healthy subscribers saw %v, want all 3 events", got)
	}
	if got := c.CallbackErrors(); got != 4 {
		t.Fatalf("CallbackErrors = %d, want 4 (three event panics and one control panic)", got)
	}
	// The connection is intact after the panics.
	h.on("test.ping", func(cs *scriptedConn, f frame) { cs.respond(f, map[string]string{"pong": "yes"}) })
	var out map[string]string
	if err := c.CallInto(ctx, "test.ping", nil, &out); err != nil {
		t.Fatalf("test.ping after callback panics: %v", err)
	}
}

// TestEventCallbackOrderIsPerClient pins the serialization promise: one client
// never runs two callbacks at the same time, so a callback needs no lock of its
// own to see its own previous state.
func TestEventCallbackOrderIsPerClient(t *testing.T) {
	h, dir := newScriptedHost(t)
	c := connectScripted(t, dir)
	var mu sync.Mutex
	inCallback := false
	overlaps := 0
	seen := make(chan struct{}, 64)
	cb := func(ev hostapi.WireEvent) {
		mu.Lock()
		if inCallback {
			overlaps++
		}
		inCallback = true
		mu.Unlock()
		time.Sleep(time.Millisecond)
		mu.Lock()
		inCallback = false
		mu.Unlock()
		seen <- struct{}{}
	}
	c.OnEvent(cb)
	c.OnControl(cb)

	conn := h.firstConn()
	for i := 1; i <= 6; i++ {
		pushSeq(conn, "s1", "e1", uint64(i), hostapi.EventTypeTextDelta, hostapi.WireTextDeltaData{Delta: "x"})
		conn.pushEvent(hostapi.WireEvent{Type: hostapi.EventTypeStateChanged, SessionID: "s1"})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	waitEnqueued(t, c, 12)
	if err := c.FlushEvents(ctx); err != nil {
		t.Fatalf("FlushEvents: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if overlaps != 0 {
		t.Fatalf("callbacks overlapped %d time(s); one client must serialize them", overlaps)
	}
	if len(seen) != 12 {
		t.Fatalf("callbacks ran %d times, want 12", len(seen))
	}
}

// TestFlushEventsWaitsForDispatcherDrainOnADyingConnection pins §7.1: events
// already queued when the connection dies are still delivered by the dispatcher
// during its shutdown drain, so FlushEvents must wait for that drain and return
// nil instead of a spurious read error.
func TestFlushEventsWaitsForDispatcherDrainOnADyingConnection(t *testing.T) {
	h, dir := newScriptedHost(t)
	c := connectScripted(t, dir)

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	sink := newEventSink()
	var mu sync.Mutex
	first := true
	c.OnEvent(func(ev hostapi.WireEvent) {
		mu.Lock()
		block := first
		first = false
		mu.Unlock()
		if block {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
		}
		sink.add(ev)
	})

	conn := h.firstConn()
	pushSeq(conn, "s1", "e1", 1, hostapi.EventTypeTextDelta, hostapi.WireTextDeltaData{Delta: "a"})
	pushSeq(conn, "s1", "e1", 2, hostapi.EventTypeTextDelta, hostapi.WireTextDeltaData{Delta: "b"})
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the first event never reached the callback")
	}
	waitEnqueued(t, c, 2)

	// The host goes away while the dispatcher is still busy with event 1.
	conn.close()
	select {
	case <-c.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the client did not notice the closed connection")
	}

	// FlushEvents must not report the read error for event 2: it is queued, and
	// the dispatcher delivers it before exiting.
	flushed := make(chan error, 1)
	go func() { flushed <- c.FlushEvents(context.Background()) }()
	close(release)
	select {
	case err := <-flushed:
		if err != nil {
			t.Fatalf("FlushEvents on a dying connection: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("FlushEvents did not return after the dispatcher drained")
	}
	if got := sink.types(); len(got) != 2 {
		t.Fatalf("events delivered during the shutdown drain = %v, want both deltas", got)
	}
}

// TestFlushEventsWaitsForAnInFlightShutdownDrainDelivery pins the other half of
// the dying-connection rule: an event the dispatcher has already dequeued is no
// longer in the queue, yet its delivery began after the connection died, so it
// is part of the shutdown drain and FlushEvents must still wait for it instead
// of reporting the read error for an empty queue.
func TestFlushEventsWaitsForAnInFlightShutdownDrainDelivery(t *testing.T) {
	h, dir := newScriptedHost(t)
	c := connectScripted(t, dir)

	firstEntered, secondEntered := make(chan struct{}), make(chan struct{})
	firstRelease, secondRelease := make(chan struct{}), make(chan struct{})
	var releaseFirstOnce, releaseSecondOnce sync.Once
	releaseFirst := func() { releaseFirstOnce.Do(func() { close(firstRelease) }) }
	releaseSecond := func() { releaseSecondOnce.Do(func() { close(secondRelease) }) }
	t.Cleanup(func() { releaseFirst(); releaseSecond() })

	sink := newEventSink()
	var mu sync.Mutex
	call := 0
	c.OnEvent(func(ev hostapi.WireEvent) {
		mu.Lock()
		call++
		n := call
		mu.Unlock()
		switch n {
		case 1:
			close(firstEntered)
			<-firstRelease
		case 2:
			close(secondEntered)
			<-secondRelease
		}
		sink.add(ev)
	})

	conn := h.firstConn()
	pushSeq(conn, "s1", "e1", 1, hostapi.EventTypeTextDelta, hostapi.WireTextDeltaData{Delta: "a"})
	pushSeq(conn, "s1", "e1", 2, hostapi.EventTypeTextDelta, hostapi.WireTextDeltaData{Delta: "b"})
	select {
	case <-firstEntered:
	case <-time.After(10 * time.Second):
		t.Fatal("the first event never reached the callback")
	}
	waitEnqueued(t, c, 2)

	conn.close()
	select {
	case <-c.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the client did not notice the closed connection")
	}

	// Let event 1 finish: the dispatcher now dequeues event 2 during its shutdown
	// drain, so the queue is empty while event 2 is still in flight.
	releaseFirst()
	select {
	case <-secondEntered:
	case <-time.After(10 * time.Second):
		t.Fatal("the second event never reached the callback during the shutdown drain")
	}

	flushed := make(chan error, 1)
	go func() { flushed <- c.FlushEvents(context.Background()) }()
	select {
	case err := <-flushed:
		t.Fatalf("FlushEvents returned while a shutdown-drain delivery was in flight: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	releaseSecond()
	select {
	case err := <-flushed:
		if err != nil {
			t.Fatalf("FlushEvents with a shutdown-drain delivery in flight: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("FlushEvents did not return after the shutdown drain delivery finished")
	}
	if got := sink.types(); len(got) != 2 {
		t.Fatalf("events delivered during the shutdown drain = %v, want both deltas", got)
	}
}
