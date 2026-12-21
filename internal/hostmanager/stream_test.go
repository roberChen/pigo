// This file pins the SSE-facing Subscription stream APIs added for the HTTP
// binding (spec-host-standard-interface §4.4, §5.2, TC-HTTP-011/012/019/020):
// the non-destructive peek/commit pair that never loses a frame on a failed
// write, the stream takeover that supersedes an older connection, the
// Last-Event-ID replay window, LastSeq/Opened and the removed-subscription
// tombstones that back the 410 answer.
package hostmanager

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
)

// subQueueSnapshot reads the subscription's queue accounting under its lock.
func subQueueSnapshot(s *Subscription) (queued, pending, control, requests, bytes, controlBytes int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.queue), s.pending, s.control, s.requests, s.bytes, s.controlBytes
}

// withLimits mutates a copy of the default limits in newFixture.
func withLimits(mut func(*hostapi.Limits)) func(*Config) {
	return func(c *Config) {
		lim := c.Limits
		mut(&lim)
		c.Limits = lim
	}
}

// TestSubscriptionStreamPeekCommitNoLossAndTakeover pins the SSE stream contract
// of §5.2: a peeked-but-uncommitted frame survives a failed write and a
// reconnect, a takeover supersedes the old generation (and wakes it), a commit
// pops exactly one frame and a closed subscription still drains its queued
// resync.required before ErrSubscriptionEnded.
func TestSubscriptionStreamPeekCommitNoLossAndTakeover(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	sub, ok := f.m.Subscription(created.SubscriptionID)
	if !ok {
		t.Fatal("create returned no subscription")
	}
	host := f.factory.last()
	ctx := context.Background()

	// AcquireStream opens the stream: the first-open window ends and the
	// generation starts at 1.
	gen1, err := sub.AcquireStream()
	if err != nil {
		t.Fatalf("AcquireStream: %v", err)
	}
	if !sub.Opened() {
		t.Fatal("AcquireStream did not mark the stream opened")
	}

	emitAndWait(t, f, id, host, agenthost.TextDelta{RunID: "r1", Delta: "a"})
	emitAndWait(t, f, id, host, agenthost.TextDelta{RunID: "r1", Delta: "b"})

	// PeekStream returns the head without consuming it; a second peek sees the
	// same frame and the queue accounting is untouched.
	first, err := sub.PeekStream(ctx, gen1)
	if err != nil {
		t.Fatalf("PeekStream: %v", err)
	}
	if first.Event == nil || first.Event.Seq != 1 {
		t.Fatalf("first peek = %+v, want seq 1", first.Event)
	}
	again, err := sub.PeekStream(ctx, gen1)
	if err != nil {
		t.Fatalf("second PeekStream: %v", err)
	}
	if again.Event == nil || again.Event.Seq != 1 {
		t.Fatalf("second peek = %+v, want the same head seq 1", again.Event)
	}
	queued, pending, control, requests, bytes, controlBytes := subQueueSnapshot(sub)
	if queued != 2 || pending != 2 || control != 0 || requests != 0 || controlBytes != 0 || bytes <= 0 {
		t.Fatalf("after peek accounting = queued %d pending %d control %d requests %d bytes %d controlBytes %d, want the two frames untouched",
			queued, pending, control, requests, bytes, controlBytes)
	}

	// Simulated write failure: the frame is never committed, the stream pauses
	// (reconnect grace), then the client reconnects with Last-Event-ID 0 and a
	// second connection takes the subscription over. The uncommitted frame
	// must still be the head (no loss).
	sub.Pause()
	f.clock.Advance(5 * time.Second)
	fromSeq, lastSeq, resumed := sub.ResumeFrom(0)
	if !resumed || fromSeq != 1 || lastSeq != 2 {
		t.Fatalf("ResumeFrom(0) = (%d, %d, %v), want (1, 2, true)", fromSeq, lastSeq, resumed)
	}
	gen2, err := sub.AcquireStream()
	if err != nil {
		t.Fatalf("AcquireStream (takeover): %v", err)
	}
	if gen2 == gen1 {
		t.Fatalf("takeover kept generation %d, want a fresh generation", gen2)
	}
	recovered, err := sub.PeekStream(ctx, gen2)
	if err != nil {
		t.Fatalf("PeekStream after reconnect: %v", err)
	}
	if recovered.Event == nil || recovered.Event.Seq != 1 {
		t.Fatalf("reconnected head = %+v, want the uncommitted seq 1 (frame lost on failed write)", recovered.Event)
	}

	// CommitStream pops exactly one frame and updates the accounting.
	if err := sub.CommitStream(gen2); err != nil {
		t.Fatalf("CommitStream: %v", err)
	}
	queued, pending, control, requests, bytes, controlBytes = subQueueSnapshot(sub)
	if queued != 1 || pending != 1 || control != 0 || requests != 0 || controlBytes != 0 || bytes <= 0 {
		t.Fatalf("after commit accounting = queued %d pending %d control %d requests %d bytes %d controlBytes %d, want one frame left",
			queued, pending, control, requests, bytes, controlBytes)
	}
	second, err := sub.PeekStream(ctx, gen2)
	if err != nil {
		t.Fatalf("PeekStream after commit: %v", err)
	}
	if second.Event == nil || second.Event.Seq != 2 {
		t.Fatalf("next head = %+v, want seq 2", second.Event)
	}
	if err := sub.CommitStream(gen2); err != nil {
		t.Fatalf("second CommitStream: %v", err)
	}
	queued, pending, _, _, bytes, controlBytes = subQueueSnapshot(sub)
	if queued != 0 || pending != 0 || bytes != 0 || controlBytes != 0 {
		t.Fatalf("drained queue accounting = queued %d pending %d bytes %d controlBytes %d, want all zero",
			queued, pending, bytes, controlBytes)
	}
	// A commit with nothing peeked is an idempotent no-op.
	if err := sub.CommitStream(gen2); err != nil {
		t.Fatalf("CommitStream with nothing peeked: %v", err)
	}
	// A superseded generation cannot commit any more.
	if err := sub.CommitStream(gen1); !errors.Is(err, ErrStreamSuperseded) {
		t.Fatalf("CommitStream(gen1) = %v, want ErrStreamSuperseded", err)
	}

	// A third connection takes over while gen2 is blocked in PeekStream: the
	// blocked peek is woken with ErrStreamSuperseded.
	blocked := make(chan error, 1)
	go func() {
		_, perr := sub.PeekStream(ctx, gen2)
		blocked <- perr
	}()
	gen3, err := sub.AcquireStream()
	if err != nil {
		t.Fatalf("AcquireStream (gen3): %v", err)
	}
	select {
	case perr := <-blocked:
		if !errors.Is(perr, ErrStreamSuperseded) {
			t.Fatalf("blocked PeekStream returned %v, want ErrStreamSuperseded", perr)
		}
	case <-time.After(frameTimeout):
		t.Fatal("PeekStream did not wake when a newer connection took over")
	}
	if err := sub.CommitStream(gen2); !errors.Is(err, ErrStreamSuperseded) {
		t.Fatalf("CommitStream(gen2) after takeover = %v, want ErrStreamSuperseded", err)
	}

	// The new generation drains the remaining live frames.
	emitAndWait(t, f, id, host, agenthost.TextDelta{RunID: "r1", Delta: "c"})
	third, err := sub.PeekStream(ctx, gen3)
	if err != nil {
		t.Fatalf("PeekStream(gen3): %v", err)
	}
	if third.Event == nil || third.Event.Seq != 3 {
		t.Fatalf("gen3 head = %+v, want seq 3", third.Event)
	}
	if err := sub.CommitStream(gen3); err != nil {
		t.Fatalf("CommitStream(gen3): %v", err)
	}

	// A closed subscription that still holds its resync.required can be
	// acquired and drained; only then does it answer ErrSubscriptionEnded.
	resumeResult(t, f, lease, hostapi.WireSessionResumeParams{
		SessionID: id, Subscribe: ptrBool(true), IncludeHistory: ptrBool(false),
	})
	if !sub.Closed() {
		t.Fatal("resuming again must replace and close the old subscription")
	}
	gen4, err := sub.AcquireStream()
	if err != nil {
		t.Fatalf("AcquireStream on a closed sub with a queued resync frame: %v", err)
	}
	terminal, err := sub.PeekStream(ctx, gen4)
	if err != nil {
		t.Fatalf("PeekStream for the terminal frame: %v", err)
	}
	if terminal.Event == nil || terminal.Event.Type != hostapi.EventTypeResyncRequired {
		t.Fatalf("terminal frame = %+v, want resync.required", terminal.Event)
	}
	if err := sub.CommitStream(gen4); err != nil {
		t.Fatalf("CommitStream for the terminal frame: %v", err)
	}
	if _, err := sub.PeekStream(ctx, gen4); !errors.Is(err, ErrSubscriptionEnded) {
		t.Fatalf("drained closed subscription peek = %v, want ErrSubscriptionEnded", err)
	}
	if _, err := sub.AcquireStream(); !errors.Is(err, ErrSubscriptionEnded) {
		t.Fatalf("AcquireStream on a drained closed subscription = %v, want ErrSubscriptionEnded", err)
	}
}

// TestAcquireStreamCancelsReconnectGrace pins §5.2: a new SSE connection taking
// over a paused subscription cancels the pending reconnect grace, so the
// subscription is not expired while the new connection drains it.
func TestAcquireStreamCancelsReconnectGrace(t *testing.T) {
	f := newFixture(t,
		func(c *Config) { c.ReconnectGrace = 5 * time.Second },
		withLimits(func(l *hostapi.Limits) {
			l.SubTTLMs = 600000
			l.LeaseTTLMs = 600000
		}),
	)
	lease := f.localLease()
	created := f.create(lease)
	sub, ok := f.m.Subscription(created.SubscriptionID)
	if !ok {
		t.Fatal("create returned no subscription")
	}
	gen1, err := sub.AcquireStream()
	if err != nil {
		t.Fatalf("AcquireStream: %v", err)
	}
	sub.Pause()
	f.clock.Advance(time.Second) // inside the 5s grace
	gen2, err := sub.AcquireStream()
	if err != nil {
		t.Fatalf("AcquireStream (takeover): %v", err)
	}
	if gen2 == gen1 {
		t.Fatalf("takeover kept generation %d, want a fresh generation", gen2)
	}
	f.clock.Advance(10 * time.Second) // past the grace
	if sub.Closed() {
		t.Fatal("AcquireStream left the reconnect grace timer armed")
	}
	if _, ok := f.m.Subscription(created.SubscriptionID); !ok {
		t.Fatal("the subscription was removed while the new connection owned it")
	}
}

// TestResumeFromReplayWindowAndLastEventID pins the Last-Event-ID rules of §5.2
// and §4.4: an in-window resume drops buffered frames <= after and yields
// fromSeq=after+1, an out-of-range resume (below replayTo or above lastSeq) and
// a closed subscription are refused, and a successful resume cancels the pending
// reconnect grace timer.
func TestResumeFromReplayWindowAndLastEventID(t *testing.T) {
	f := newFixture(t, withLimits(func(l *hostapi.Limits) {
		l.LeaseTTLMs = 600000
		l.SubTTLMs = 600000
	}))
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	host := f.factory.last()
	sub, ok := f.m.Subscription(created.SubscriptionID)
	if !ok {
		t.Fatal("create returned no subscription")
	}

	if sub.ReplayTo() != 0 || sub.LastSeq() != 0 {
		t.Fatalf("fresh subscription replayTo=%d lastSeq=%d, want 0/0", sub.ReplayTo(), sub.LastSeq())
	}
	for i := 0; i < 3; i++ {
		emitAndWait(t, f, id, host, agenthost.TextDelta{RunID: "r1", Delta: "x"})
	}
	if got := sub.LastSeq(); got != 3 {
		t.Fatalf("LastSeq after three publishes = %d, want 3", got)
	}

	// In-window resume: seq 1 is dropped (already delivered), fromSeq becomes 2.
	fromSeq, lastSeq, ok := sub.ResumeFrom(1)
	if !ok || fromSeq != 2 || lastSeq != 3 {
		t.Fatalf("ResumeFrom(1) = (%d, %d, %v), want (2, 3, true)", fromSeq, lastSeq, ok)
	}
	if got := sub.FromSeq(); got != 2 {
		t.Fatalf("FromSeq after resume = %d, want 2", got)
	}
	queued, pending, _, _, bytes, _ := subQueueSnapshot(sub)
	if queued != 2 || pending != 2 || bytes <= 0 {
		t.Fatalf("after resume the queue holds %d frames (%d pending, %d bytes), want seq 2 and 3", queued, pending, bytes)
	}
	gen, err := sub.AcquireStream()
	if err != nil {
		t.Fatalf("AcquireStream: %v", err)
	}
	head, err := sub.PeekStream(context.Background(), gen)
	if err != nil {
		t.Fatalf("PeekStream: %v", err)
	}
	if head.Event == nil || head.Event.Seq != 2 {
		t.Fatalf("head after ResumeFrom(1) = %+v, want seq 2", head.Event)
	}

	// Out of range above lastSeq is refused (the truncated path).
	if _, _, ok := sub.ResumeFrom(4); ok {
		t.Fatal("ResumeFrom(4) above lastSeq=3 must be refused")
	}

	// Out of range below replayTo: a subscription attached with afterSeq=2 has
	// replayTo=3, so a Last-Event-ID of 2 is not inside [replayTo, lastSeq].
	otherLease := f.hello(f.m.NewHTTPPrincipal("tok-obs-replay", hostapi.RoleObserver))
	attached := resumeResult(t, f, otherLease, hostapi.WireSessionResumeParams{
		SessionID: id, Mode: hostapi.ResumeModeObserver,
		AfterSeq: ptrUint64(2), IncludeHistory: ptrBool(false), Subscribe: ptrBool(true),
	})
	otherSub, ok := f.m.Subscription(attached.SubscriptionID)
	if !ok {
		t.Fatal("observer resume returned no subscription")
	}
	if otherSub.ReplayTo() != 3 || otherSub.LastSeq() != 3 {
		t.Fatalf("afterSeq=2 subscription replayTo=%d lastSeq=%d, want 3/3", otherSub.ReplayTo(), otherSub.LastSeq())
	}
	if _, _, ok := otherSub.ResumeFrom(2); ok {
		t.Fatal("ResumeFrom(2) below replayTo=3 must be refused")
	}
	if fromSeq, lastSeq, ok := otherSub.ResumeFrom(3); !ok || fromSeq != 4 || lastSeq != 3 {
		t.Fatalf("ResumeFrom(3) = (%d, %d, %v), want (4, 3, true)", fromSeq, lastSeq, ok)
	}

	// A closed subscription refuses a resume: resuming the same lease again
	// replaces `sub`, failing it with resync.required.
	resumeResult(t, f, lease, hostapi.WireSessionResumeParams{
		SessionID: id, Subscribe: ptrBool(true), IncludeHistory: ptrBool(false),
	})
	if !sub.Closed() {
		t.Fatal("replacement must close the old subscription")
	}
	if _, _, ok := sub.ResumeFrom(0); ok {
		t.Fatal("ResumeFrom on a closed subscription must be refused")
	}

	// A successful resume cancels the pending reconnect grace timer.
	fresh := resumeResult(t, f, lease, hostapi.WireSessionResumeParams{
		SessionID: id, Subscribe: ptrBool(true), IncludeHistory: ptrBool(false),
	})
	sub3, ok := f.m.Subscription(fresh.SubscriptionID)
	if !ok {
		t.Fatal("resume returned no subscription")
	}
	if _, err := sub3.AcquireStream(); err != nil {
		t.Fatalf("AcquireStream: %v", err)
	}
	sub3.Pause()
	f.clock.Advance(10 * time.Second)
	if _, _, ok := sub3.ResumeFrom(sub3.LastSeq()); !ok {
		t.Fatal("ResumeFrom(lastSeq) of an open subscription must succeed")
	}
	f.clock.Advance(60 * time.Second) // past the 30s reconnect grace
	if sub3.Closed() {
		t.Fatal("the reconnect grace timer fired after a successful resume")
	}
	if _, ok := f.m.Subscription(fresh.SubscriptionID); !ok {
		t.Fatal("the subscription was removed after a successful resume")
	}
}

// TestSubscriptionLastSeqOpenedAndTombstones pins LastSeq/Opened and the
// removed-subscription tombstones recorded at every hub removal site: tombstones
// are bounded and expire after one ticket lifetime.
func TestSubscriptionLastSeqOpenedAndTombstones(t *testing.T) {
	f := newFixture(t,
		withLimits(func(l *hostapi.Limits) {
			l.LeaseTTLMs = 600000
			l.SubTTLMs = 1000
		}),
		func(c *Config) { c.EventTicketTTL = 2 * time.Minute },
	)
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	host := f.factory.last()
	sub, ok := f.m.Subscription(created.SubscriptionID)
	if !ok {
		t.Fatal("create returned no subscription")
	}

	// LastSeq follows the hub sequence; Opened stays false until the stream is
	// opened.
	if sub.Opened() {
		t.Fatal("a fresh subscription reports opened before any stream touched it")
	}
	emitAndWait(t, f, id, host, agenthost.TextDelta{RunID: "r1", Delta: "a"})
	emitAndWait(t, f, id, host, agenthost.TextDelta{RunID: "r1", Delta: "b"})
	if got := sub.LastSeq(); got != 2 {
		t.Fatalf("LastSeq = %d, want 2", got)
	}
	sub.MarkOpened()
	if !sub.Opened() {
		t.Fatal("MarkOpened did not flip Opened")
	}

	// The first dequeue marks a subscription opened.
	created2 := f.create(lease)
	sub2, ok := f.m.Subscription(created2.SubscriptionID)
	if !ok {
		t.Fatal("second create returned no subscription")
	}
	if sub2.Opened() {
		t.Fatal("second subscription opened before a frame was dequeued")
	}
	host2 := f.factory.last()
	emitAndWait(t, f, created2.Session.ID, host2, agenthost.TextDelta{RunID: "r2", Delta: "c"})
	nextFrame(t, sub2)
	if !sub2.Opened() {
		t.Fatal("Next did not mark the subscription opened")
	}

	// AcquireStream marks a subscription opened too.
	created3 := f.create(lease)
	sub3, ok := f.m.Subscription(created3.SubscriptionID)
	if !ok {
		t.Fatal("third create returned no subscription")
	}
	if _, err := sub3.AcquireStream(); err != nil {
		t.Fatalf("AcquireStream: %v", err)
	}
	if !sub3.Opened() {
		t.Fatal("AcquireStream did not mark the subscription opened")
	}

	// Replacement records a tombstone for the replaced id.
	resumeResult(t, f, lease, hostapi.WireSessionResumeParams{
		SessionID: id, Subscribe: ptrBool(true), IncludeHistory: ptrBool(false),
	})
	if !f.m.SubscriptionRemoved(sub.ID()) {
		t.Fatal("a replaced subscription id is not tombstoned")
	}

	// First-open window expiry records a tombstone.
	created4 := f.create(lease)
	sub4ID := created4.SubscriptionID
	if _, ok := f.m.Subscription(sub4ID); !ok {
		t.Fatal("fourth create returned no subscription")
	}
	f.clock.Advance(1500 * time.Millisecond)
	if _, ok := f.m.Subscription(sub4ID); ok {
		t.Fatal("an unopened subscription outlived the first-open window")
	}
	if !f.m.SubscriptionRemoved(sub4ID) {
		t.Fatal("a subscription removed by first-open expiry is not tombstoned")
	}

	// Detach records a tombstone.
	created5 := f.create(lease)
	sub5ID := created5.SubscriptionID
	f.mustCall(lease, hostapi.MethodSessionDetach, hostapi.WireSessionIDParams{SessionID: created5.Session.ID})
	if !f.m.SubscriptionRemoved(sub5ID) {
		t.Fatal("a subscription removed by detach is not tombstoned")
	}

	// Tombstones expire after one ticket lifetime.
	f.clock.Advance(3 * time.Minute)
	if f.m.SubscriptionRemoved(sub4ID) {
		t.Fatal("a tombstone outlived the ticket lifetime")
	}
	if f.m.SubscriptionRemoved(sub.ID()) {
		t.Fatal("a replacement tombstone outlived the ticket lifetime")
	}

	// The tombstone table is bounded.
	for i := 0; i < subscriptionTombstoneCap+500; i++ {
		f.m.recordSubscriptionRemoved(fmt.Sprintf("sub-tombstone-%d", i))
	}
	if got := f.m.tickets.tombstoneCount(); got > subscriptionTombstoneCap {
		t.Fatalf("tombstone table holds %d entries, want <= %d", got, subscriptionTombstoneCap)
	}
	if f.m.SubscriptionRemoved("sub-tombstone-0") {
		t.Fatal("the tombstone table evicted nothing beyond its bound")
	}
}
