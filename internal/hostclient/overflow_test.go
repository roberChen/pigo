// This file tests the client's bounded event queue and the FlushEvents ordering
// barrier (spec-host-standard-interface §4.4, §7.1): a consumer that falls
// behind never grows the queue without bound and never blocks the socket reader
// — the oldest streaming increments are evicted first, the events that settle a
// turn survive, the caller is told how many were lost, and FlushEvents returns
// only after the callbacks ran (or the connection/context ended).
//
// These are hostclient-internal supplementary cases, not §10 spec TCs; the
// queue/FlushEvents contract lives in §7.1.
package hostclient

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/hostapi"
)

// blockingSubscriber parks the dispatcher inside its callback until release is
// closed, which is what lets a test fill the queue deterministically. entered is
// closed when the callback first runs.
type blockingSubscriber struct {
	once    sync.Once
	entered chan struct{}
	release chan struct{}
	// mu guards the events recorded after the release.
	mu   sync.Mutex
	seen []hostapi.WireEvent
}

func newBlockingSubscriber() *blockingSubscriber {
	return &blockingSubscriber{entered: make(chan struct{}), release: make(chan struct{})}
}

// callback blocks on the first event only; every later event is recorded.
func (b *blockingSubscriber) callback(ev hostapi.WireEvent) {
	blocked := false
	b.once.Do(func() { blocked = true })
	if blocked {
		close(b.entered)
		<-b.release
	}
	b.mu.Lock()
	b.seen = append(b.seen, ev)
	b.mu.Unlock()
}

func (b *blockingSubscriber) delivered() []hostapi.WireEvent {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]hostapi.WireEvent(nil), b.seen...)
}

// TestLocalQueueOverflowEvictsOldestStreamingIncrements pins the §7.1
// bounded-queue eviction policy (hostclient internal supplementary case, not a
// §10 spec TC): with the dispatcher parked, the queue is bounded, the oldest
// text.deltas are the ones evicted, the authoritative run.started and the
// terminal done survive, OnOverflow reports the exact count, and FlushEvents
// releases only after the queue drained.
func TestLocalQueueOverflowEvictsOldestStreamingIncrements(t *testing.T) {
	h, dir := newScriptedHost(t)
	c := connectScripted(t, dir)

	sub := newBlockingSubscriber()
	c.OnEvent(sub.callback)
	overflow := make(chan uint64, 8)
	c.OnOverflow(func(dropped uint64) {
		select {
		case overflow <- dropped:
		default:
		}
	})
	// A subscriber that unregisters must stop being called; unregistering twice is
	// harmless.
	removedCalls := make(chan uint64, 8)
	unregister := c.OnOverflow(func(dropped uint64) { removedCalls <- dropped })
	unregister()
	unregister()

	conn := h.firstConn()
	// The event that parks the dispatcher inside the callback.
	pushSeq(conn, "s1", "e1", 1, hostapi.EventTypeTextDelta, hostapi.WireTextDeltaData{Delta: "first"})
	select {
	case <-sub.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the dispatcher never entered the blocking callback")
	}

	// Fill past the bound: one authoritative event, maxQueuedEvents+50 streaming
	// increments, then the terminal done.
	const extra = 50
	total := maxQueuedEvents + extra
	pushSeq(conn, "s1", "e1", 2, hostapi.EventTypeRunStarted, hostapi.WireRunStartedData{Prompt: "p", RunID: "r1"})
	for i := 0; i < total; i++ {
		pushSeq(conn, "s1", "e1", uint64(3+i), hostapi.EventTypeTextDelta,
			hostapi.WireTextDeltaData{Delta: string(rune('a' + i%26))})
	}
	doneSeq := uint64(3 + total)
	pushSeq(conn, "s1", "e1", doneSeq, hostapi.EventTypeDone, hostapi.WireDoneData{})

	// Every pushed event was enqueued (evictions happen after the append).
	waitEnqueued(t, c, uint64(3+total))

	// FlushEvents must still be waiting: the dispatcher is parked.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	flushed := make(chan error, 1)
	go func() { flushed <- c.FlushEvents(ctx) }()
	select {
	case err := <-flushed:
		t.Fatalf("FlushEvents returned while the dispatcher was blocked (%v)", err)
	case <-time.After(100 * time.Millisecond):
	}

	close(sub.release)
	select {
	case err := <-flushed:
		if err != nil {
			t.Fatalf("FlushEvents after release: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("FlushEvents did not return after the dispatcher was released")
	}

	// The exact drop count: the queue fills at maxQueuedEvents with run.started
	// plus deltas, every later delta evicts one (extra+1 of them), and the
	// terminal done evicts one more to take its slot.
	wantDropped := uint64(extra + 2)
	select {
	case got := <-overflow:
		if got != wantDropped {
			t.Fatalf("OnOverflow reported %d dropped, want %d", got, wantDropped)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no overflow notice was raised")
	}

	select {
	case n := <-removedCalls:
		t.Fatalf("an unregistered overflow subscriber was still called with %d", n)
	default:
	}

	delivered := sub.delivered()
	if len(delivered) != maxQueuedEvents+1 {
		t.Fatalf("delivered %d events, want %d (the parked one plus one full queue)", len(delivered), maxQueuedEvents+1)
	}
	// The first delivered event is the parked one; then run.started (authoritative),
	// then the surviving tail of the deltas, then done (terminal) last.
	if delivered[0].Seq != 1 {
		t.Fatalf("first delivered seq = %d, want 1 (the event that parked the callback)", delivered[0].Seq)
	}
	if delivered[1].Type != hostapi.EventTypeRunStarted || delivered[1].Seq != 2 {
		t.Fatalf("the authoritative run.started was lost: %+v", delivered[1])
	}
	last := delivered[len(delivered)-1]
	if last.Type != hostapi.EventTypeDone || last.Seq != doneSeq {
		t.Fatalf("the terminal done event was evicted: last delivered = %+v", last)
	}
	// The evicted deltas are the OLDEST ones: the delivered delta seqs are the
	// last (maxQueuedEvents-2) of them, in order.
	var deltaSeqs []uint64
	for _, ev := range delivered {
		if ev.Type == hostapi.EventTypeTextDelta && ev.Seq != 1 {
			deltaSeqs = append(deltaSeqs, ev.Seq)
		}
	}
	wantDeltas := maxQueuedEvents - 2
	if len(deltaSeqs) != wantDeltas {
		t.Fatalf("delivered %d deltas, want %d", len(deltaSeqs), wantDeltas)
	}
	firstKept := int(doneSeq) - wantDeltas
	if deltaSeqs[0] != uint64(firstKept) {
		t.Fatalf("first surviving delta seq = %d, want %d (the oldest increments must be the ones evicted)", deltaSeqs[0], firstKept)
	}
	for i := 1; i < len(deltaSeqs); i++ {
		if deltaSeqs[i] != deltaSeqs[i-1]+1 {
			t.Fatalf("surviving deltas are not contiguous at %d: %d after %d", i, deltaSeqs[i], deltaSeqs[i-1])
		}
	}
}

// TestOverflowKeepsTerminalEventsWhenNothingCanBeEvicted pins the §7.1
// terminal-eviction rule (hostclient internal supplementary case, not a §10
// spec TC): a full queue of done/session.closed events is never evicted — the
// incoming event is dropped instead and the loss is reported, so a consumer
// cannot be left waiting for a turn that already settled.
func TestOverflowKeepsTerminalEventsWhenNothingCanBeEvicted(t *testing.T) {
	h, dir := newScriptedHost(t)
	c := connectScripted(t, dir)
	sub := newBlockingSubscriber()
	c.OnEvent(sub.callback)
	overflow := make(chan uint64, 2)
	c.OnOverflow(func(dropped uint64) { overflow <- dropped })

	conn := h.firstConn()
	pushSeq(conn, "s1", "e1", 1, hostapi.EventTypeTextDelta, hostapi.WireTextDeltaData{Delta: "park"})
	select {
	case <-sub.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the dispatcher never entered the blocking callback")
	}
	// Fill the queue with terminal events only.
	for i := 0; i < maxQueuedEvents; i++ {
		pushSeq(conn, "s1", "e1", uint64(2+i), hostapi.EventTypeDone, hostapi.WireDoneData{})
	}
	// One more event cannot take a slot without evicting a terminal one, so it is
	// the incoming event that is dropped.
	pushSeq(conn, "s1", "e1", uint64(2+maxQueuedEvents), hostapi.EventTypeTextDelta, hostapi.WireTextDeltaData{Delta: "late"})
	waitEnqueued(t, c, uint64(1+maxQueuedEvents))

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	flushed := make(chan error, 1)
	go func() { flushed <- c.FlushEvents(ctx) }()
	time.Sleep(50 * time.Millisecond)
	close(sub.release)
	select {
	case err := <-flushed:
		if err != nil {
			t.Fatalf("FlushEvents: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("FlushEvents did not return")
	}

	select {
	case got := <-overflow:
		if got != 1 {
			t.Fatalf("OnOverflow reported %d dropped, want 1 (the incoming non-terminal event)", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no overflow notice was raised for the dropped incoming event")
	}
	delivered := sub.delivered()
	if len(delivered) != maxQueuedEvents+1 {
		t.Fatalf("delivered %d events, want %d", len(delivered), maxQueuedEvents+1)
	}
	doneCount := 0
	for _, ev := range delivered {
		if ev.Type == hostapi.EventTypeDone {
			doneCount++
		}
		if ev.Type == hostapi.EventTypeTextDelta && ev.Seq != 1 {
			t.Fatalf("the incoming delta was kept although no terminal event may be evicted: %+v", ev)
		}
	}
	if doneCount != maxQueuedEvents {
		t.Fatalf("delivered %d done events, want all %d preserved", doneCount, maxQueuedEvents)
	}
}

// TestControlQueueOverflowDropsTheOldest pins the control channel's own bound: a
// pathological peer cannot grow it without limit, and the loss is reported like
// a sequenced overflow because the stream can no longer be trusted.
func TestControlQueueOverflowDropsTheOldest(t *testing.T) {
	h, dir := newScriptedHost(t)
	c := connectScripted(t, dir)
	sub := newBlockingSubscriber()
	c.OnEvent(sub.callback)
	controls := newEventSink()
	c.OnControl(controls.add)
	overflow := make(chan uint64, 2)
	c.OnOverflow(func(dropped uint64) { overflow <- dropped })

	conn := h.firstConn()
	pushSeq(conn, "s1", "e1", 1, hostapi.EventTypeTextDelta, hostapi.WireTextDeltaData{Delta: "park"})
	select {
	case <-sub.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the dispatcher never entered the blocking callback")
	}
	for i := 0; i < maxQueuedControls+1; i++ {
		conn.pushEvent(hostapi.WireEvent{
			Type: hostapi.EventTypeStateChanged, SessionID: "s1",
			Data: mustMarshal(t, hostapi.WireStateChangedData{Rev: uint64(i + 1)}),
		})
	}
	waitEnqueued(t, c, uint64(2+maxQueuedControls))

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	flushed := make(chan error, 1)
	go func() { flushed <- c.FlushEvents(ctx) }()
	time.Sleep(50 * time.Millisecond)
	close(sub.release)
	if err := <-flushed; err != nil {
		t.Fatalf("FlushEvents: %v", err)
	}
	select {
	case got := <-overflow:
		if got != 1 {
			t.Fatalf("OnOverflow reported %d dropped, want 1", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no overflow notice for the control queue")
	}
	got := controls.snapshot()
	if len(got) != maxQueuedControls {
		t.Fatalf("delivered %d control notifications, want %d", len(got), maxQueuedControls)
	}
	var first hostapi.WireStateChangedData
	if err := json.Unmarshal(got[0].Data, &first); err != nil {
		t.Fatalf("decode first control data: %v", err)
	}
	if first.Rev != 2 {
		t.Fatalf("first delivered state.changed rev = %d, want 2 (the oldest was dropped)", first.Rev)
	}
}

// TestFlushEventsIsAnOrderingBarrier pins the barrier semantics: when FlushEvents
// returns, every event enqueued before the call has already reached its
// callbacks — not merely arrived on the socket.
func TestFlushEventsIsAnOrderingBarrier(t *testing.T) {
	h, dir := newScriptedHost(t)
	c := connectScripted(t, dir)

	var mu sync.Mutex
	rendered := 0
	c.OnEvent(func(ev hostapi.WireEvent) {
		time.Sleep(5 * time.Millisecond) // a rendering cost
		mu.Lock()
		rendered++
		mu.Unlock()
	})

	conn := h.firstConn()
	const n = 5
	for i := 1; i <= n; i++ {
		pushSeq(conn, "s1", "e1", uint64(i), hostapi.EventTypeTextDelta, hostapi.WireTextDeltaData{Delta: "x"})
	}
	waitEnqueued(t, c, n)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := c.FlushEvents(ctx); err != nil {
		t.Fatalf("FlushEvents: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if rendered != n {
		t.Fatalf("FlushEvents returned with %d of %d events rendered: it is not a barrier", rendered, n)
	}
}

// TestFlushEventsHonoursItsContext pins the bounded wait: a consumer whose
// callback never returns does not pin a FlushEvents caller forever.
func TestFlushEventsHonoursItsContext(t *testing.T) {
	h, dir := newScriptedHost(t)
	c := connectScripted(t, dir)
	sub := newBlockingSubscriber()
	c.OnEvent(sub.callback)
	t.Cleanup(func() { close(sub.release) })

	conn := h.firstConn()
	pushSeq(conn, "s1", "e1", 1, hostapi.EventTypeTextDelta, hostapi.WireTextDeltaData{Delta: "park"})
	select {
	case <-sub.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the dispatcher never entered the blocking callback")
	}
	waitEnqueued(t, c, 1)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := c.FlushEvents(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("FlushEvents error = %v, want context.DeadlineExceeded", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("FlushEvents waited %v for a 60ms context", elapsed)
	}
}

// TestFlushEventsUnblocksOnConnectionDeath pins the liveness rule: a waiter must
// not hang on events that can no longer be delivered once the connection is gone.
func TestFlushEventsUnblocksOnConnectionDeath(t *testing.T) {
	h, dir := newScriptedHost(t)
	c := connectScripted(t, dir)
	sub := newBlockingSubscriber()
	c.OnEvent(sub.callback)
	t.Cleanup(func() { close(sub.release) })

	conn := h.firstConn()
	pushSeq(conn, "s1", "e1", 1, hostapi.EventTypeTextDelta, hostapi.WireTextDeltaData{Delta: "park"})
	select {
	case <-sub.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the dispatcher never entered the blocking callback")
	}
	waitEnqueued(t, c, 1)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- c.FlushEvents(ctx) }()
	time.Sleep(50 * time.Millisecond)
	conn.close()

	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("FlushEvents returned nil although the target event was never delivered")
		}
		if !errors.Is(err, io.EOF) {
			t.Fatalf("FlushEvents error = %v, want the connection's read error (io.EOF)", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("FlushEvents did not unblock when the connection died")
	}
}

// TestFlushEventsReturnsNilWhenEverythingWasEvicted pins the eviction
// accounting: an evicted event counts as resolved, so a barrier never waits for
// an event that no longer exists.
func TestFlushEventsReturnsNilWhenEverythingWasEvicted(t *testing.T) {
	h, dir := newScriptedHost(t)
	c := connectScripted(t, dir)
	sub := newBlockingSubscriber()
	c.OnEvent(sub.callback)

	conn := h.firstConn()
	// Park the dispatcher, then enqueue past the bound. The target taken before
	// the evictions is unreachable by delivery, yet the evictions resolve it.
	pushSeq(conn, "s1", "e1", 1, hostapi.EventTypeTextDelta, hostapi.WireTextDeltaData{Delta: "park"})
	select {
	case <-sub.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the dispatcher never entered the blocking callback")
	}
	for i := 0; i < maxQueuedEvents+10; i++ {
		pushSeq(conn, "s1", "e1", uint64(2+i), hostapi.EventTypeTextDelta, hostapi.WireTextDeltaData{Delta: "x"})
	}
	waitEnqueued(t, c, uint64(1+maxQueuedEvents+10))

	close(sub.release)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := c.FlushEvents(ctx); err != nil {
		t.Fatalf("FlushEvents after evictions: %v", err)
	}
}

// TestOverflowEvictsTheOldestEventWhenNothingIsStreaming pins the second
// preference of the eviction policy: with no streaming increment queued, the
// oldest event goes, and the newest event is always the one that survives — a
// consumer that falls behind sees a suffix of the stream, never a hole in the
// middle.
func TestOverflowEvictsTheOldestEventWhenNothingIsStreaming(t *testing.T) {
	h, dir := newScriptedHost(t)
	c := connectScripted(t, dir)
	sub := newBlockingSubscriber()
	c.OnEvent(sub.callback)
	overflow := make(chan uint64, 2)
	c.OnOverflow(func(dropped uint64) { overflow <- dropped })

	conn := h.firstConn()
	pushSeq(conn, "s1", "e1", 1, hostapi.EventTypeTextDelta, hostapi.WireTextDeltaData{Delta: "park"})
	select {
	case <-sub.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the dispatcher never entered the blocking callback")
	}
	// run.started is sequenced and authoritative — neither a streaming increment
	// nor terminal — so the oldest of them is what has to go.
	const n = maxQueuedEvents + 1
	for i := 0; i < n; i++ {
		pushSeq(conn, "s1", "e1", uint64(2+i), hostapi.EventTypeRunStarted, hostapi.WireRunStartedData{Prompt: "p", RunID: "r1"})
	}
	waitEnqueued(t, c, uint64(1+n))

	close(sub.release)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := c.FlushEvents(ctx); err != nil {
		t.Fatalf("FlushEvents: %v", err)
	}
	select {
	case got := <-overflow:
		if got != 1 {
			t.Fatalf("OnOverflow reported %d dropped, want 1", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no overflow notice was raised")
	}
	delivered := sub.delivered()
	if len(delivered) != maxQueuedEvents+1 {
		t.Fatalf("delivered %d events, want %d", len(delivered), maxQueuedEvents+1)
	}
	if delivered[0].Seq != 1 {
		t.Fatalf("the parked event (seq 1) was lost: first delivered seq = %d", delivered[0].Seq)
	}
	// The kept suffix runs from seq 3 to the last pushed seq (2+n-1 = n+1).
	first, last := delivered[1].Seq, delivered[len(delivered)-1].Seq
	if first != 3 {
		t.Fatalf("first surviving event seq = %d, want 3 (only the oldest event may be evicted)", first)
	}
	if last != uint64(n+1) {
		t.Fatalf("last surviving event seq = %d, want %d (the newest event)", last, n+1)
	}
	for i := 2; i < len(delivered); i++ {
		if delivered[i].Seq != delivered[i-1].Seq+1 {
			t.Fatalf("delivered events are not contiguous at %d: %d after %d", i, delivered[i].Seq, delivered[i-1].Seq)
		}
	}
}
