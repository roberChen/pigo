// This file holds the event-seam contract tests (spec-host-standard-interface
// §4.4, §6.3, TC-SEQ-001..020): session-level Seq, replay and truncation, the
// single event outlet, the state.changed control channel, subscription
// replacement, partial immutability and the ViewChanged-driven history shadow.
//
// Two tests in this file pin production bugs and are expected to fail until the
// server is fixed; both are named after the contract they defend:
//   - TestReplayRingStaysWithinItsEventBudget: appendRingLocked stops evicting
//     for good once a run.started reaches the head of the ring, so a session's
//     ring grows without bound (§3.4/§4.4 byte and count double bound).
//   - TestResumeHistoryFirstPageUsesTheConfiguredPageBudget: hub.attach passes
//     the raw maxBytes (0 when the client omits it) to historyPageFrom, so every
//     resume{includeHistory:true} without maxBytes returns a single-message page
//     with historyComplete=false. The other history assertions here therefore go
//     through resumeHistory, which pages the pinned snapshot to completion the
//     way a client must.
package hostmanager

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
)

// TestSeqMonotonicAcrossTurnsAndSingleOutlet is TC-SEQ-001/009/012/013: two
// runs with tools, compaction, notice and queue frames share one monotonic
// session-level Seq; every sequenced frame goes through the one outlet with no
// duplicate; a control notification interleaved between them takes no Seq; and
// a done frame is not the end of the stream.
func TestSeqMonotonicAcrossTurnsAndSingleOutlet(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	host := f.factory.last()
	id := created.Session.ID
	sub, ok := f.m.Subscription(created.SubscriptionID)
	if !ok {
		t.Fatal("create returned no live subscription")
	}
	hub := liveSession(t, f, id).hub

	// Mark the hub dirty, then let the debounce window close: state.changed is
	// interleaved in the middle of the sequenced stream.
	emitAndWait(t, f, id, host, agenthost.Notice{Rev: 1, Text: "n1"})
	emitAndWait(t, f, id, host, agenthost.RunStarted{RunID: "r1", Prompt: "hi"})
	emitAndWait(t, f, id, host, agenthost.TextDelta{RunID: "r1", Delta: "hel"})
	emitAndWait(t, f, id, host, agenthost.TextDelta{RunID: "r1", Delta: "lo"})
	hub.markDirty()
	f.clock.Advance(20 * time.Millisecond)
	waitFor(t, func() bool { return sub.queueLen() == 5 })

	emitAndWait(t, f, id, host, agenthost.ToolStart{RunID: "r1", ID: "c1", Name: "bash"})
	emitAndWait(t, f, id, host, agenthost.ToolEnd{RunID: "r1", ID: "c1", OK: true, Result: "ok"})
	emitAndWait(t, f, id, host, agenthost.TurnEnd{RunID: "r1"})
	emitAndWait(t, f, id, host, agenthost.CompactionStart{RunID: "r1", Attempt: 1, Reason: "auto"})
	emitAndWait(t, f, id, host, agenthost.Compaction{RunID: "r1", Ev: agentcore.CompactionEvent{
		Reason: "auto", TokensBefore: 100, TokensAfter: 40, SummarizedCount: 2, KeptCount: 1, Attempt: 1,
	}})
	emitAndWait(t, f, id, host, agenthost.QueueUpdate{Rev: 2, Items: []agenthost.QueuedPrompt{{ID: 1, Text: "next", Display: "next"}}})
	emitAndWait(t, f, id, host, agenthost.Done{RunID: "r1"})
	// After done the stream continues: a queue update and the next run.
	emitAndWait(t, f, id, host, agenthost.QueueUpdate{Rev: 3})
	emitAndWait(t, f, id, host, agenthost.RunStarted{RunID: "r2", Prompt: "again"})
	emitAndWait(t, f, id, host, agenthost.ThinkingDelta{RunID: "r2", Text: "thinking"})
	emitAndWait(t, f, id, host, agenthost.Notice{Rev: 4, Text: "n2"})
	emitAndWait(t, f, id, host, agenthost.Done{RunID: "r2"})

	total := int(hub.Seq())
	if total != 16 {
		t.Fatalf("hub seq = %d, want 16 sequenced events", total)
	}
	frames := drain(t, sub, total+1)

	seqFrames := sequencedFrames(frames)
	if len(seqFrames) != total {
		t.Fatalf("got %d sequenced frames, want %d", len(seqFrames), total)
	}
	assertContiguousSeq(t, frames, 1, id, created.Epoch)

	// Not one duplicate seq.
	seen := map[uint64]bool{}
	for _, ev := range seqFrames {
		if seen[ev.Seq] {
			t.Fatalf("duplicate seq %d", ev.Seq)
		}
		seen[ev.Seq] = true
	}

	wantTypes := []string{
		hostapi.EventTypeNotice,
		hostapi.EventTypeRunStarted,
		hostapi.EventTypeTextDelta,
		hostapi.EventTypeTextDelta,
		hostapi.EventTypeToolStart,
		hostapi.EventTypeToolEnd,
		hostapi.EventTypeTurnEnd,
		hostapi.EventTypeCompactionStart,
		hostapi.EventTypeCompaction,
		hostapi.EventTypeQueueUpdate,
		hostapi.EventTypeDone,
		hostapi.EventTypeQueueUpdate,
		hostapi.EventTypeRunStarted,
		hostapi.EventTypeThinkingDelta,
		hostapi.EventTypeNotice,
		hostapi.EventTypeDone,
	}
	for i, want := range wantTypes {
		if seqFrames[i].Type != want {
			t.Fatalf("sequenced frame %d = %q, want %q", i, seqFrames[i].Type, want)
		}
	}

	// The control notification sits between seq 4 and seq 5 and took no Seq.
	controls := controlFrames(frames)
	if len(controls) != 1 || controls[0].Type != hostapi.EventTypeStateChanged {
		t.Fatalf("control frames = %v, want one state.changed", eventTypes(frames))
	}
	if controls[0].Seq != 0 {
		t.Fatalf("state.changed carried seq %d", controls[0].Seq)
	}
	controlIdx := -1
	for i, fr := range frames {
		if fr.Event == controls[0] {
			controlIdx = i
		}
	}
	if controlIdx != 4 {
		t.Fatalf("state.changed frame index = %d, want 4 (after the fourth sequenced event)", controlIdx)
	}

	// The done at seq 11 is followed by sequenced frames: the stream did not end.
	if seqFrames[11].Type != hostapi.EventTypeQueueUpdate || seqFrames[12].Type != hostapi.EventTypeRunStarted {
		t.Fatalf("frames after done = %q, %q; want queue.update then run.started",
			seqFrames[11].Type, seqFrames[12].Type)
	}

	// Control notifications never enter the replay ring (TC-SEQ-013).
	rr := resumeResult(t, f, lease, hostapi.WireSessionResumeParams{
		SessionID: id, Mode: hostapi.ResumeModeOwner, AfterSeq: ptrUint64(0),
		IncludeHistory: ptrBool(false), Subscribe: ptrBool(false),
	})
	if rr.EventsTruncated {
		t.Fatal("the ring covers afterSeq=0: eventsTruncated must be false")
	}
	if len(rr.Replay) != total {
		t.Fatalf("replay = %d frames, want %d", len(rr.Replay), total)
	}
	for i, ev := range rr.Replay {
		if ev.Seq != uint64(i+1) {
			t.Fatalf("replay[%d] seq = %d, want %d", i, ev.Seq, i+1)
		}
		if ev.Type == hostapi.EventTypeStateChanged || !ev.IsSequenced() {
			t.Fatalf("replay contains a control frame: %+v", ev)
		}
	}
}

// TestSubscribersShareSeqOrder is TC-SEQ-002: two subscribers of the same
// session receive the same events with the same Seq in the same order.
func TestSubscribersShareSeqOrder(t *testing.T) {
	f := newFixture(t)
	owner := f.localLease()
	created := f.create(owner)
	host := f.factory.last()
	first, _ := f.m.Subscription(created.SubscriptionID)

	// A second lease observes the session through its own subscription.
	second := f.localLease()
	obs := resumeResult(t, f, second, hostapi.WireSessionResumeParams{
		SessionID: created.Session.ID, Mode: hostapi.ResumeModeObserver,
		IncludeHistory: ptrBool(false), Subscribe: ptrBool(true),
	})
	other, ok := f.m.Subscription(obs.SubscriptionID)
	if !ok {
		t.Fatal("second subscription missing")
	}

	emitAndWait(t, f, created.Session.ID, host, agenthost.RunStarted{RunID: "r1", Prompt: "x"})
	for i := 0; i < 4; i++ {
		emitAndWait(t, f, created.Session.ID, host, agenthost.TextDelta{RunID: "r1", Delta: "a"})
	}
	emitAndWait(t, f, created.Session.ID, host, agenthost.Done{RunID: "r1"})

	a := drain(t, first, 6)
	b := drain(t, other, 6)
	for i := range a {
		if a[i].Event.Seq != b[i].Event.Seq || a[i].Event.Type != b[i].Event.Type {
			t.Fatalf("subscriber divergence at %d: %+v vs %+v", i, a[i].Event, b[i].Event)
		}
		if a[i].Event.Seq != uint64(i+1) {
			t.Fatalf("frame %d seq = %d, want %d", i, a[i].Event.Seq, i+1)
		}
	}
}

// TestResumeAfterSeqAndSeamlessLive is TC-SEQ-003/004: an incremental resume
// replays only seq > afterSeq, and the attached subscription delivers live
// events starting exactly at replayTo+1 with no gap and no duplicate.
func TestResumeAfterSeqAndSeamlessLive(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	host := f.factory.last()
	id := created.Session.ID

	emitAndWait(t, f, id, host, agenthost.RunStarted{RunID: "r1", Prompt: "x"})
	emitAndWait(t, f, id, host, agenthost.TextDelta{RunID: "r1", Delta: "a"})
	emitAndWait(t, f, id, host, agenthost.Done{RunID: "r1"})

	// afterSeq=2 → replay is exactly seq 3.
	inc := resumeResult(t, f, lease, hostapi.WireSessionResumeParams{
		SessionID: id, Mode: hostapi.ResumeModeOwner, AfterSeq: ptrUint64(2),
		IncludeHistory: ptrBool(false), Subscribe: ptrBool(true),
	})
	if len(inc.Replay) != 1 || inc.Replay[0].Seq != 3 {
		t.Fatalf("replay = %+v, want exactly seq 3", inc.Replay)
	}
	if inc.ReplayFrom != 3 || inc.ReplayTo != 3 {
		t.Fatalf("replayFrom/To = %d/%d, want 3/3", inc.ReplayFrom, inc.ReplayTo)
	}
	if inc.EventsTruncated {
		t.Fatal("afterSeq=2 is covered by the ring")
	}
	sub, ok := f.m.Subscription(inc.SubscriptionID)
	if !ok {
		t.Fatal("resume returned no live subscription")
	}
	if sub.FromSeq() != inc.ReplayTo+1 {
		t.Fatalf("subscription fromSeq = %d, want replayTo+1 = %d", sub.FromSeq(), inc.ReplayTo+1)
	}

	emitAndWait(t, f, id, host, agenthost.RunStarted{RunID: "r2", Prompt: "y"})
	emitAndWait(t, f, id, host, agenthost.TextDelta{RunID: "r2", Delta: "b"})
	live := drain(t, sub, 2)
	if live[0].Event.Seq != 4 || live[1].Event.Seq != 5 {
		t.Fatalf("live seqs = %d,%d, want 4,5 (no gap, no duplicate)", live[0].Event.Seq, live[1].Event.Seq)
	}
	if live[0].Event.Type != hostapi.EventTypeRunStarted || live[1].Event.Type != hostapi.EventTypeTextDelta {
		t.Fatalf("live types = %q,%q", live[0].Event.Type, live[1].Event.Type)
	}

	// afterSeq=0 with the ring covering everything replays 1..5 in full.
	full := resumeResult(t, f, lease, hostapi.WireSessionResumeParams{
		SessionID: id, Mode: hostapi.ResumeModeOwner, AfterSeq: ptrUint64(0),
		IncludeHistory: ptrBool(false), Subscribe: ptrBool(true),
	})
	if full.EventsTruncated {
		t.Fatal("the ring covers afterSeq=0: eventsTruncated must be false")
	}
	if len(full.Replay) != 5 || full.Replay[0].Seq != 1 || full.Replay[4].Seq != 5 {
		t.Fatalf("full replay = %d frames, from %d", len(full.Replay), firstSeq(full.Replay))
	}
	if full.ReplayFrom != 1 || full.ReplayTo != 5 {
		t.Fatalf("full replayFrom/To = %d/%d, want 1/5", full.ReplayFrom, full.ReplayTo)
	}
	sub2, ok := f.m.Subscription(full.SubscriptionID)
	if !ok {
		t.Fatal("second resume returned no live subscription")
	}
	emitAndWait(t, f, id, host, agenthost.Done{RunID: "r2"})
	next := nextFrame(t, sub2)
	if next.Event.Seq != 6 {
		t.Fatalf("live frame after full replay = seq %d, want 6", next.Event.Seq)
	}
}

// TestReplayTruncationBothPaths is TC-SEQ-005/017 (it drives eviction with
// Notice frames, which the ring does evict correctly — see the two bug-pinning
// tests at the end of this file for run-bearing streams): once the ring dropped
// events, the full-rebuild path reports eventsTruncated, an empty replay and
// replayFrom=replayTo=lastSeq together with the history page, snapshot id and
// partial; the incremental path reports the same truncation with no history
// fields at all.
func TestReplayTruncationBothPaths(t *testing.T) {
	limits := hostapi.DefaultLimits()
	limits.MaxReplayEvents = 4
	f := newFixture(t, func(c *Config) { c.Limits = limits })
	lease := f.localLease()
	created := f.create(lease)
	host := f.factory.last()
	id := created.Session.ID
	hub := liveSession(t, f, id).hub

	for i := 0; i < 10; i++ {
		emitAndWait(t, f, id, host, agenthost.Notice{Rev: uint64(i + 1), Text: "n"})
	}
	// A live run so the partial is non-empty; the history shadow carries the
	// session's committed messages. ViewChanged is internal: it takes no Seq.
	emitView(host, agenthost.ViewChanged{
		History: agentcore.MessageList{userMsg("kept", 1)}, Complete: true, ViewRev: 2,
	})
	waitFor(t, func() bool { return hubHistoryLen(hub) == 1 })
	emitAndWait(t, f, id, host, agenthost.RunStarted{RunID: "r2", Prompt: "live"})
	emitAndWait(t, f, id, host, agenthost.TextDelta{RunID: "r2", Delta: "abc"})
	last := sessionSeq(f, id)

	if n := hubRingLen(hub); n > limits.MaxReplayEvents {
		t.Fatalf("ring holds %d events, want at most %d", n, limits.MaxReplayEvents)
	}

	// Full rebuild path.
	full := resumeResult(t, f, lease, hostapi.WireSessionResumeParams{
		SessionID: id, Mode: hostapi.ResumeModeOwner, AfterSeq: ptrUint64(0),
		IncludeHistory: ptrBool(true), Subscribe: ptrBool(false),
	})
	if !full.EventsTruncated {
		t.Fatal("eventsTruncated must be true: the ring only holds the last 4 of 12 events")
	}
	if len(full.Replay) != 0 {
		t.Fatalf("full rebuild replay = %d frames, want empty (history is authoritative)", len(full.Replay))
	}
	if full.ReplayFrom != last || full.ReplayTo != last {
		t.Fatalf("full rebuild replayFrom/To = %d/%d, want %d", full.ReplayFrom, full.ReplayTo, last)
	}
	if full.History == nil || full.HistorySnapshotID == "" {
		t.Fatalf("full rebuild must return the first history page and a snapshot id: %+v", full)
	}
	if full.HistoryNextOffset == nil || full.HistoryComplete == nil {
		t.Fatalf("full rebuild must return historyNextOffset/historyComplete: %+v", full)
	}
	if got := historyTexts(resumeHistory(t, f, lease, id, full)); len(got) != 1 || got[0] != "kept" {
		t.Fatalf("history reconstructed from the resume page + snapshot pages = %v, want [kept]", got)
	}
	if full.Partial == nil || full.Partial.RunID != "r2" || full.Partial.Text != "abc" {
		t.Fatalf("full rebuild partial = %+v, want the live run", full.Partial)
	}

	// Incremental path.
	inc := resumeResult(t, f, lease, hostapi.WireSessionResumeParams{
		SessionID: id, Mode: hostapi.ResumeModeOwner, AfterSeq: ptrUint64(0),
		IncludeHistory: ptrBool(false), Subscribe: ptrBool(false),
	})
	if !inc.EventsTruncated {
		t.Fatal("incremental: eventsTruncated must be true")
	}
	if len(inc.Replay) != 0 {
		t.Fatalf("incremental: replay = %d frames, want empty", len(inc.Replay))
	}
	if inc.ReplayFrom != last || inc.ReplayTo != last {
		t.Fatalf("incremental replayFrom/To = %d/%d, want %d", inc.ReplayFrom, inc.ReplayTo, last)
	}
	if inc.History != nil || inc.HistoryNextOffset != nil || inc.HistoryComplete != nil || inc.HistorySnapshotID != "" {
		t.Fatalf("includeHistory=false must omit every history field: %+v", inc)
	}
	if inc.Partial == nil || inc.Partial.RunID != "r2" {
		t.Fatalf("incremental partial = %+v", inc.Partial)
	}
}

// TestRingKeepsCurrentTurnEvents is TC-SEQ-006/018: the ring prefers the current
// turn's events; older session frames are evicted first, so an attach one event
// before the surviving frontier is truncated while an attach at the frontier
// replays the whole live turn.
func TestRingKeepsCurrentTurnEvents(t *testing.T) {
	limits := hostapi.DefaultLimits()
	limits.MaxReplayEvents = 6
	f := newFixture(t, func(c *Config) { c.Limits = limits })
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	host := f.factory.last()

	for i := 0; i < 8; i++ {
		emitAndWait(t, f, id, host, agenthost.ReloadNotice{Rev: uint64(i + 1), Text: "r"})
	}
	emitAndWait(t, f, id, host, agenthost.RunStarted{RunID: "r9", Prompt: "live"})
	emitAndWait(t, f, id, host, agenthost.TextDelta{RunID: "r9", Delta: "a"})
	emitAndWait(t, f, id, host, agenthost.TextDelta{RunID: "r9", Delta: "b"})
	emitAndWait(t, f, id, host, agenthost.Done{RunID: "r9"})

	frontier := hubRingLen(liveSession(t, f, id).hub)
	last := sessionSeq(f, id)
	firstKept := last - uint64(frontier) + 1

	// The whole live turn is retained, and the ring starts at the eviction
	// frontier: the oldest surviving frame is the first one kept.
	kept := resumeResult(t, f, lease, hostapi.WireSessionResumeParams{
		SessionID: id, Mode: hostapi.ResumeModeOwner, AfterSeq: ptrUint64(firstKept - 1),
		IncludeHistory: ptrBool(false), Subscribe: ptrBool(false),
	})
	if kept.EventsTruncated {
		t.Fatalf("afterSeq=%d must be covered by the ring", firstKept-1)
	}
	if len(kept.Replay) != frontier {
		t.Fatalf("replay = %d frames, want %d", len(kept.Replay), frontier)
	}
	if kept.Replay[0].Seq != firstKept {
		t.Fatalf("first replayed seq = %d, want the eviction frontier %d", kept.Replay[0].Seq, firstKept)
	}
	if kept.Replay[frontier-1].Type != hostapi.EventTypeDone {
		t.Fatalf("last replayed event = %q, want done", kept.Replay[frontier-1].Type)
	}
	turnStart := -1
	for i, ev := range kept.Replay {
		if ev.Type == hostapi.EventTypeRunStarted {
			turnStart = i
		}
	}
	if turnStart < 0 {
		t.Fatalf("the live turn's run.started was evicted: %v", eventTypes(replayFrames(kept.Replay)))
	}
	wantTurn := []string{hostapi.EventTypeRunStarted, hostapi.EventTypeTextDelta,
		hostapi.EventTypeTextDelta, hostapi.EventTypeDone}
	gotTurn := eventTypes(replayFrames(kept.Replay[turnStart:]))
	if len(gotTurn) != len(wantTurn) {
		t.Fatalf("live turn in the ring = %v, want %v", gotTurn, wantTurn)
	}
	for i, want := range wantTurn {
		if gotTurn[i] != want {
			t.Fatalf("live turn[%d] = %q, want %q", i, gotTurn[i], want)
		}
	}

	// One event earlier is already gone from the ring: truncated.
	gone := resumeResult(t, f, lease, hostapi.WireSessionResumeParams{
		SessionID: id, Mode: hostapi.ResumeModeOwner, AfterSeq: ptrUint64(firstKept - 2),
		IncludeHistory: ptrBool(false), Subscribe: ptrBool(false),
	})
	if !gone.EventsTruncated || len(gone.Replay) != 0 {
		t.Fatalf("afterSeq=%d must be truncated: truncated=%v replay=%d",
			firstKept-2, gone.EventsTruncated, len(gone.Replay))
	}
}

// TestReplayRingStaysWithinItsEventBudget pins the §3.4/§4.4 double bound (count
// and bytes) for a run that produces more than the ring holds: preferring the
// current turn may not turn the bound into a suggestion.
func TestReplayRingStaysWithinItsEventBudget(t *testing.T) {
	t.Run("count", func(t *testing.T) {
		limits := hostapi.DefaultLimits()
		limits.MaxReplayEvents = 4
		f := newFixture(t, func(c *Config) { c.Limits = limits })
		lease := f.localLease()
		created := f.create(lease)
		id := created.Session.ID
		host := f.factory.last()
		hub := liveSession(t, f, id).hub

		emitAndWait(t, f, id, host, agenthost.RunStarted{RunID: "r1", Prompt: "long"})
		for i := 0; i < 20; i++ {
			emitAndWait(t, f, id, host, agenthost.TextDelta{RunID: "r1", Delta: "x"})
		}
		if n := hubRingLen(hub); n > limits.MaxReplayEvents {
			t.Fatalf("replay ring holds %d events, want at most %d (the current turn is preferred, the count bound is hard)", n, limits.MaxReplayEvents)
		}
	})

	t.Run("bytes", func(t *testing.T) {
		limits := hostapi.DefaultLimits()
		limits.MaxReplayBytes = 1 << 10
		f := newFixture(t, func(c *Config) { c.Limits = limits })
		lease := f.localLease()
		created := f.create(lease)
		id := created.Session.ID
		host := f.factory.last()
		hub := liveSession(t, f, id).hub

		emitAndWait(t, f, id, host, agenthost.RunStarted{RunID: "r1", Prompt: "long"})
		for i := 0; i < 40; i++ {
			emitAndWait(t, f, id, host, agenthost.TextDelta{RunID: "r1", Delta: strings.Repeat("x", 200)})
		}
		if b := hubRingBytes(hub); b > limits.MaxReplayBytes {
			t.Fatalf("replay ring accounts %d bytes, want at most %d (the current turn is preferred, the byte bound is hard)", b, limits.MaxReplayBytes)
		}
	})
}

// TestResumeRunningOwnerlessIsObserver is TC-SEQ-007 and the TC-SESSION-007
// running case: an ownerless running session is observable, returns the live
// partial plus replay, and omits every history field for an observer without
// the history capability.
func TestResumeRunningOwnerlessIsObserver(t *testing.T) {
	f := newFixture(t)
	owner := f.localLease()
	created := f.create(owner)
	id := created.Session.ID
	host := f.factory.last()

	emitAndWait(t, f, id, host, agenthost.RunStarted{RunID: "r1", Prompt: "work"})
	emitAndWait(t, f, id, host, agenthost.TextDelta{RunID: "r1", Delta: "partial text"})
	host.mutateSnapshot(func(s *agenthost.Snapshot) {
		s.Busy = true
		s.Running = true
		s.Operation = agenthost.OpPrompt
	})
	f.m.ReleaseLease(owner)

	observer := f.hello(f.m.NewHTTPPrincipal("conn-obs", hostapi.RoleObserver))
	res := resumeResult(t, f, observer, hostapi.WireSessionResumeParams{
		SessionID: id, Mode: hostapi.ResumeModeAuto, AfterSeq: ptrUint64(0),
		Subscribe: ptrBool(true),
	})
	if res.Role != hostapi.RoleObserver {
		t.Fatalf("role = %q, want observer for an ownerless running session", res.Role)
	}
	if !res.State.Snapshot.Running {
		t.Fatalf("state.snapshot.running = false, want true: %+v", res.State.Snapshot)
	}
	if res.Partial == nil || res.Partial.RunID != "r1" || res.Partial.Text != "partial text" {
		t.Fatalf("partial = %+v, want the running turn", res.Partial)
	}
	if len(res.Replay) != 2 || res.EventsTruncated {
		t.Fatalf("replay = %d frames (truncated=%v), want the 2 live events", len(res.Replay), res.EventsTruncated)
	}
	if res.History != nil || res.HistoryNextOffset != nil || res.HistoryComplete != nil || res.HistorySnapshotID != "" {
		t.Fatalf("observer without the history capability must get no history fields: %+v", res)
	}
	sub, ok := f.m.Subscription(res.SubscriptionID)
	if !ok {
		t.Fatal("observer resume returned no subscription")
	}
	emitAndWait(t, f, id, host, agenthost.TextDelta{RunID: "r1", Delta: " more"})
	frame := nextFrame(t, sub)
	if frame.Event.Seq != 3 || frame.Event.Type != hostapi.EventTypeTextDelta {
		t.Fatalf("observer live frame = %+v, want seq 3 text.delta", frame.Event)
	}
}

// TestNewSubscriptionReplacesOld is TC-SEQ-015: a second resume from the same
// lease replaces the old subscription atomically; the old stream is told
// resync.required{reason:"replaced"} and ends, and never sees a later event.
func TestNewSubscriptionReplacesOld(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	host := f.factory.last()
	oldSub, ok := f.m.Subscription(created.SubscriptionID)
	if !ok {
		t.Fatal("create returned no subscription")
	}
	emitAndWait(t, f, id, host, agenthost.RunStarted{RunID: "r1", Prompt: "x"})
	emitAndWait(t, f, id, host, agenthost.TextDelta{RunID: "r1", Delta: "a"})
	drain(t, oldSub, 2)

	replaced := resumeResult(t, f, lease, hostapi.WireSessionResumeParams{
		SessionID: id, Mode: hostapi.ResumeModeOwner, AfterSeq: ptrUint64(2),
		IncludeHistory: ptrBool(false), Subscribe: ptrBool(true),
	})
	if replaced.SubscriptionID == "" || replaced.SubscriptionID == created.SubscriptionID {
		t.Fatalf("resume subscription id = %q, want a fresh one", replaced.SubscriptionID)
	}
	newSub, ok := f.m.Subscription(replaced.SubscriptionID)
	if !ok {
		t.Fatal("replacement subscription missing")
	}
	if newSub.FromSeq() != replaced.ReplayTo+1 {
		t.Fatalf("replacement fromSeq = %d, want %d", newSub.FromSeq(), replaced.ReplayTo+1)
	}

	// The old stream ends with a replaced resync frame and nothing else.
	oldFrames := drainUntilEnd(t, oldSub)
	if len(oldFrames) != 1 || oldFrames[0].Event.Type != hostapi.EventTypeResyncRequired {
		t.Fatalf("old stream frames = %v, want one resync.required", eventTypes(oldFrames))
	}
	var data hostapi.WireResyncRequiredData
	eventData(t, oldFrames[0].Event, &data)
	if data.Reason != hostapi.ResyncReplaced || data.SessionID != id || data.LastSeq != 2 {
		t.Fatalf("resync data = %+v, want replaced/seq 2", data)
	}
	if _, err := oldSub.Next(t.Context()); err == nil {
		t.Fatal("the replaced subscription must stay ended")
	}

	// The new stream takes over seamlessly.
	emitAndWait(t, f, id, host, agenthost.TextDelta{RunID: "r1", Delta: "b"})
	frame := nextFrame(t, newSub)
	if frame.Event.Seq != 3 || frame.Event.Type != hostapi.EventTypeTextDelta {
		t.Fatalf("new stream frame = %+v, want seq 3 text.delta", frame.Event)
	}
	if got := f.m.Stats().Replaced; got != 1 {
		t.Fatalf("replaced counter = %d, want 1", got)
	}
	hub := liveSession(t, f, id).hub
	if hub.SubCount() != 1 {
		t.Fatalf("session holds %d subscriptions, want 1", hub.SubCount())
	}
}

// TestEpochChangeResetsSeqAndRejectsOldCursor is TC-SEQ-008/016: a session
// reloaded from the store is a new epoch whose Seq starts at 1, and a client
// cursor from the old epoch (afterSeq greater than the new lastSeq) is refused.
func TestEpochChangeResetsSeqAndRejectsOldCursor(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()

	// A persisted transcript under its own id (the store the manager loads from).
	persistedID := writePersistedSession(t, f, "persisted-session-1", "persisted-model", "kept prompt")

	// One live session whose epoch we compare against, closed before the reload.
	live := f.create(lease)
	liveHost := f.factory.last()
	emitAndWait(t, f, live.Session.ID, liveHost, agenthost.RunStarted{RunID: "r1", Prompt: "x"})
	emitAndWait(t, f, live.Session.ID, liveHost, agenthost.Done{RunID: "r1"})
	liveSub, _ := f.m.Subscription(live.SubscriptionID)
	f.mustCall(lease, hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: live.Session.ID})
	if frames := drainUntilEnd(t, liveSub); len(frames) == 0 {
		t.Fatal("closing the live session produced no terminal frame")
	}

	// Resume the persisted session: a new assembly, a new epoch, Seq from 1.
	res := resumeResult(t, f, lease, hostapi.WireSessionResumeParams{
		SessionID: persistedID, Mode: hostapi.ResumeModeOwner, Subscribe: ptrBool(true),
	})
	if res.Epoch == "" || res.Epoch == live.Epoch {
		t.Fatalf("resumed epoch = %q, want a fresh epoch (old %q)", res.Epoch, live.Epoch)
	}
	if res.ReplayTo != 0 {
		t.Fatalf("fresh epoch replayTo = %d, want 0", res.ReplayTo)
	}
	cfg := f.factory.lastConfig()
	if !cfg.Resume || cfg.SessionID != persistedID {
		t.Fatalf("factory resume config = %+v, want Resume=true with the persisted id", cfg)
	}
	if cfg.Model != "persisted-model" {
		t.Fatalf("factory model = %q, want the stored header's model", cfg.Model)
	}

	host := f.factory.last()
	sub, ok := f.m.Subscription(res.SubscriptionID)
	if !ok {
		t.Fatal("resume returned no subscription")
	}
	emitAndWait(t, f, persistedID, host, agenthost.RunStarted{RunID: "r1", Prompt: "y"})
	emitAndWait(t, f, persistedID, host, agenthost.Done{RunID: "r1"})
	frames := drain(t, sub, 2)
	if frames[0].Event.Seq != 1 || frames[1].Event.Seq != 2 {
		t.Fatalf("new epoch seqs = %d,%d, want 1,2", frames[0].Event.Seq, frames[1].Event.Seq)
	}
	if frames[0].Event.Epoch != res.Epoch {
		t.Fatalf("frame epoch = %q, want %q", frames[0].Event.Epoch, res.Epoch)
	}

	// An old-epoch cursor beyond the new lastSeq is a parameter error, so the
	// client must rebuild from afterSeq=0.
	_, err := f.call(lease, hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{
		SessionID: persistedID, Mode: hostapi.ResumeModeOwner, AfterSeq: ptrUint64(9),
		IncludeHistory: ptrBool(false), Subscribe: ptrBool(false),
	})
	if got := errCodeOf(t, err); got != hostapi.CodeInvalidParams {
		t.Fatalf("stale afterSeq: code = %d, want %d", got, hostapi.CodeInvalidParams)
	}
}

// TestStateChangedRevMonotonicAndSameSource is TC-SEQ-011: state.changed is
// debounced, carries the snapshot's rev (one source), never repeats a rev and
// stops after the session is finalized.
func TestStateChangedRevMonotonicAndSameSource(t *testing.T) {
	type change struct {
		id      string
		rev     uint64
		inlined bool
	}
	var (
		mu      sync.Mutex
		changes []change
	)
	f := newFixture(t, func(c *Config) {
		c.OnStateChanged = func(id string, rev uint64, inlined bool) {
			mu.Lock()
			changes = append(changes, change{id, rev, inlined})
			mu.Unlock()
		}
	})
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	host := f.factory.last()
	hub := liveSession(t, f, id).hub
	sub, _ := f.m.Subscription(created.SubscriptionID)

	revs := func() []change {
		mu.Lock()
		defer mu.Unlock()
		return append([]change(nil), changes...)
	}

	// Two publishes inside one debounce window coalesce to one frame carrying
	// the rev current when the window closes.
	host.publish(10)
	hub.markDirty()
	host.publish(11)
	hub.markDirty()
	f.clock.Advance(20 * time.Millisecond)
	waitFor(t, func() bool { return len(revs()) == 1 })
	if got := revs()[0]; got.rev != 11 || !got.inlined {
		t.Fatalf("coalesced state.changed = %+v, want rev 11 inlined", got)
	}

	// A bump to the same rev as already emitted publishes nothing.
	host.publish(11)
	hub.markDirty()
	f.clock.Advance(20 * time.Millisecond)
	time.Sleep(2 * time.Millisecond)
	if got := revs(); len(got) != 1 {
		t.Fatalf("same-rev publish emitted another state.changed: %+v", got)
	}

	host.publish(12)
	hub.markDirty()
	f.clock.Advance(20 * time.Millisecond)
	waitFor(t, func() bool { return len(revs()) == 2 })

	frames := drainControl(t, sub, 2)
	for i, fr := range frames {
		if fr.Type != hostapi.EventTypeStateChanged {
			t.Fatalf("frame %d = %q, want state.changed", i, fr.Type)
		}
		var data hostapi.WireStateChangedData
		eventData(t, fr, &data)
		if data.Rev != uint64(11+i) {
			t.Fatalf("frame %d rev = %d, want %d", i, data.Rev, 11+i)
		}
		if data.State == nil {
			t.Fatalf("frame %d omitted an inlinable state", i)
		}
		if data.State.Rev != data.Rev || data.State.Snapshot.Rev != data.Rev {
			t.Fatalf("frame %d rev sources disagree: state.rev=%d snapshot.rev=%d frame.rev=%d",
				i, data.State.Rev, data.State.Snapshot.Rev, data.Rev)
		}
	}

	// Frozen: the terminal frame ends the stream, so a later snapshot change
	// can never reach a client of this epoch.
	user := f.mustCall(lease, hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: id})
	if cr := user.(hostapi.WireCloseResult); !cr.OK {
		t.Fatalf("close result = %+v", cr)
	}
	tail := drainUntilEnd(t, sub)
	if len(tail) == 0 || tail[len(tail)-1].Event.Type != hostapi.EventTypeSessionClosed {
		t.Fatalf("stream tail = %v, want it to end with session.closed", eventTypes(tail))
	}
	host.publish(50)
	hub.markDirty()
	f.clock.Advance(20 * time.Millisecond)
	if _, err := sub.Next(t.Context()); err == nil {
		t.Fatal("a finalized session delivered a frame after session.closed")
	}
	if hub.SubCount() != 0 {
		t.Fatalf("a finalized session holds %d subscriptions, want 0", hub.SubCount())
	}
}

// drainControl reads n unsequenced control frames, skipping nothing: the
// subscription queue must contain only control frames at this point.
func drainControl(t *testing.T, sub *Subscription, n int) []*hostapi.WireEvent {
	t.Helper()
	out := make([]*hostapi.WireEvent, 0, n)
	for i := 0; i < n; i++ {
		fr := nextFrame(t, sub)
		if fr.Event == nil || !fr.Event.IsControl() {
			t.Fatalf("frame %d is not a control notification: %+v", i, fr.Event)
		}
		out = append(out, fr.Event)
	}
	return out
}

// TestPartialImmutableSnapshotConcurrency is TC-SEQ-019: high-frequency delta
// and tool updates run while many goroutines attach; every partial a client
// receives is internally consistent, and a partial captured earlier keeps its
// value after later events (copy-on-write, no data race).
func TestPartialImmutableSnapshotConcurrency(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	host := f.factory.last()
	hub := liveSession(t, f, id).hub

	const deltas = 150
	emitAndWait(t, f, id, host, agenthost.RunStarted{RunID: "r1", Prompt: "go"})

	// Capture an early partial value and its text; later events must not change it.
	emitAndWait(t, f, id, host, agenthost.TextDelta{RunID: "r1", Delta: "a"})
	emitAndWait(t, f, id, host, agenthost.ToolStart{RunID: "r1", ID: "c1", Name: "bash"})
	var early *Partial
	waitFor(t, func() bool {
		p := hubPartial(hub)
		if p == nil || p.Text() != "a" || len(p.tools) != 1 {
			return false
		}
		early = p
		return true
	})
	earlyText := early.Text()
	earlyTools := len(early.tools)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	// Writers: more text deltas and tool end/start pairs.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < deltas; i++ {
			host.emit(agenthost.TextDelta{RunID: "r1", Delta: "a"})
			if i%10 == 9 {
				host.emit(agenthost.ToolEnd{RunID: "r1", ID: "c1", OK: true, Result: "ok"})
			}
		}
		close(stop)
	}()

	// Readers: concurrent attaches while the run streams.
	var readers sync.WaitGroup
	errs := make(chan string, 64)
	for g := 0; g < 8; g++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				out, err := f.call(lease, hostapi.MethodSessionResume, hostapi.WireSessionResumeParams{
					SessionID: id, Mode: hostapi.ResumeModeOwner, AfterSeq: ptrUint64(0),
					IncludeHistory: ptrBool(false), Subscribe: ptrBool(false),
				})
				if err != nil {
					errs <- "attach failed during the run: " + err.Error()
					return
				}
				res, ok := out.(hostapi.WireResumeResult)
				if !ok {
					errs <- "resume returned a non-resume result"
					return
				}
				p := res.Partial
				if p == nil {
					continue
				}
				if p.RunID != "r1" || p.UserPrompt != "go" {
					errs <- "partial run/prompt = " + p.RunID
					return
				}
				for _, c := range p.Text {
					if c != 'a' {
						errs <- "partial text has a foreign rune"
						return
					}
				}
				if len(p.Tools) > 1 {
					errs <- "partial carries duplicate tools"
					return
				}
				for _, tool := range p.Tools {
					if tool.ID != "c1" || (tool.Status != "running" && tool.Status != "done") {
						errs <- "partial tool inconsistent: " + tool.Status
						return
					}
				}
			}
		}()
	}
	readers.Wait()
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Fatalf("concurrent attach saw a torn partial: %s", msg)
	}

	// The early snapshot is unchanged by everything that followed.
	if early.Text() != earlyText || len(early.tools) != earlyTools {
		t.Fatalf("early partial mutated in place: text=%q tools=%d (was %q/%d)",
			early.Text(), len(early.tools), earlyText, earlyTools)
	}

	waitFor(t, func() bool { return sessionSeq(f, id) >= 2+deltas+deltas/10 })
	emitAndWait(t, f, id, host, agenthost.Done{RunID: "r1"})
	waitFor(t, func() bool { return hubPartial(hub) == nil })
	after := resumeResult(t, f, lease, hostapi.WireSessionResumeParams{
		SessionID: id, Mode: hostapi.ResumeModeOwner, AfterSeq: ptrUint64(hub.Seq()),
		IncludeHistory: ptrBool(false), Subscribe: ptrBool(false),
	})
	if after.Partial != nil {
		t.Fatalf("partial after done = %+v, want omitted", after.Partial)
	}
}

// TestPromptAndTurnHistoryShadow is TC-SEQ-020 (prompt/turn half): ViewChanged
// is deferred to the hub with no Seq, the user message shows up in history only
// after the ViewChanged frame, a hook-blocked prompt adds nothing, and the
// per-turn commit clears the partial.
func TestPromptAndTurnHistoryShadow(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	host := f.factory.last()
	hub := liveSession(t, f, id).hub

	// The initial shadow is the host's HistorySnapshot (one "hello" message).
	if n := hubHistoryLen(hub); n != 1 {
		t.Fatalf("initial history shadow = %d messages, want 1", n)
	}

	// RunStarted, then ViewChanged with the appended user message.
	emitAndWait(t, f, id, host, agenthost.RunStarted{RunID: "r1", Prompt: "hi"})
	atStart := resumeResult(t, f, lease, hostapi.WireSessionResumeParams{
		SessionID: id, Mode: hostapi.ResumeModeOwner, AfterSeq: ptrUint64(0),
		IncludeHistory: ptrBool(true), Subscribe: ptrBool(false),
	})
	if atStart.ReplayTo != 1 {
		t.Fatalf("replayTo = %d, want 1 (run.started)", atStart.ReplayTo)
	}
	if got := historyTexts(resumeHistory(t, f, lease, id, atStart)); len(got) != 1 || got[0] != "hello" {
		t.Fatalf("history at replayTo=run.started.seq = %v, want the pre-prompt shadow [hello]", got)
	}

	emitView(host, agenthost.ViewChanged{
		History: agentcore.MessageList{userMsg("hello", 1), userMsg("hi", 2)}, Complete: true, ViewRev: 3,
	})
	waitFor(t, func() bool { return hubHistoryLen(hub) == 2 })
	withPrompt := resumeResult(t, f, lease, hostapi.WireSessionResumeParams{
		SessionID: id, Mode: hostapi.ResumeModeOwner, AfterSeq: ptrUint64(0),
		IncludeHistory: ptrBool(true), Subscribe: ptrBool(false),
	})
	if got := historyTexts(resumeHistory(t, f, lease, id, withPrompt)); len(got) != 2 || got[1] != "hi" {
		t.Fatalf("history after ViewChanged = %v, want [hello hi]", got)
	}
	if withPrompt.Partial == nil || withPrompt.Partial.UserPrompt != "hi" {
		t.Fatalf("partial = %+v, want the live run's prompt", withPrompt.Partial)
	}

	// Delta, then the turn commit: ViewChanged precedes TurnEnd.
	emitAndWait(t, f, id, host, agenthost.TextDelta{RunID: "r1", Delta: "answer"})
	emitView(host, agenthost.ViewChanged{
		History:  agentcore.MessageList{userMsg("hello", 1), userMsg("hi", 2), userMsg("answer", 3)},
		Complete: true, ViewRev: 4,
	})
	waitFor(t, func() bool { return hubHistoryLen(hub) == 3 })
	emitAndWait(t, f, id, host, agenthost.TurnEnd{RunID: "r1"})
	waitFor(t, func() bool {
		p := hubPartial(hub)
		return p != nil && p.Text() == "" && len(p.tools) == 0
	})
	if n := hubHistoryLen(hub); n != 3 {
		t.Fatalf("history after TurnEnd = %d messages, want 3", n)
	}

	// A hook-blocked prompt: Notice + Done, no ViewChanged, no user message.
	emitAndWait(t, f, id, host, agenthost.Notice{Rev: 5, Text: "prompt blocked by hook: denied"})
	emitAndWait(t, f, id, host, agenthost.Done{RunID: "r2", Err: errString("prompt blocked by hook: denied")})
	if n := hubHistoryLen(hub); n != 3 {
		t.Fatalf("a hook-blocked prompt changed history to %d messages, want 3", n)
	}
	if rev := hubViewRev(hub); rev != 4 {
		t.Fatalf("viewRev after a blocked prompt = %d, want 4", rev)
	}
	blocked := resumeResult(t, f, lease, hostapi.WireSessionResumeParams{
		SessionID: id, Mode: hostapi.ResumeModeOwner, AfterSeq: ptrUint64(0),
		IncludeHistory: ptrBool(true), Subscribe: ptrBool(false),
	})
	if got := historyTexts(resumeHistory(t, f, lease, id, blocked)); len(got) != 3 {
		t.Fatalf("history after a blocked prompt = %v, want the 3 committed messages", got)
	}
	if blocked.Partial != nil {
		t.Fatalf("partial after done = %+v, want omitted", blocked.Partial)
	}
}

// TestCompactionRebuildAndReloadHistory is TC-SEQ-020 (maintenance half): a
// successful compaction replaces history and clears the folded partial; a NoOp
// compaction still emits its Compaction frame but leaves history untouched; a
// rebuild updates history without any Compaction frame; and a reload that does
// not change the view leaves both history and pinned snapshots alone.
func TestCompactionRebuildAndReloadHistory(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	host := f.factory.last()
	hub := liveSession(t, f, id).hub
	sub, _ := f.m.Subscription(created.SubscriptionID)

	// Seed three committed messages.
	seed := agentcore.MessageList{userMsg("m1", 1), userMsg("m2", 2), userMsg("m3", 3)}
	emitView(host, agenthost.ViewChanged{History: seed, Complete: true, ViewRev: 6})
	waitFor(t, func() bool { return hubHistoryLen(hub) == 3 })
	pinned := historyResult(t, f, lease, hostapi.WireSessionHistoryParams{SessionID: id, LimitMessages: 10})
	if pinned.SnapshotID == "" || len(pinned.Messages) != 3 {
		t.Fatalf("pinned snapshot = %+v", pinned)
	}

	// NoOp compaction (nothing summarized): the frame goes out, history and
	// ViewRev stay.
	emitAndWait(t, f, id, host, agenthost.Compaction{Ev: agentcore.CompactionEvent{
		Reason: "manual", TokensBefore: 100, TokensAfter: 100, Attempt: 1,
	}})
	drainUntilType(t, sub, hostapi.EventTypeCompaction, "")
	if n := hubHistoryLen(hub); n != 3 {
		t.Fatalf("a NoOp compaction changed history to %d messages, want 3", n)
	}
	if rev := hubViewRev(hub); rev != 6 {
		t.Fatalf("a NoOp compaction changed viewRev to %d, want 6", rev)
	}

	// A failed compaction attempt folds nothing either: the frame goes out, the
	// history and the streaming partial stay exactly as they were.
	emitAndWait(t, f, id, host, agenthost.RunStarted{RunID: "rFail", Prompt: "p"})
	emitAndWait(t, f, id, host, agenthost.TextDelta{RunID: "rFail", Delta: "streaming"})
	waitFor(t, func() bool {
		p := hubPartial(hub)
		return p != nil && p.Text() == "streaming"
	})
	emitAndWait(t, f, id, host, agenthost.Compaction{RunID: "rFail", Ev: agentcore.CompactionEvent{
		Reason: "auto", TokensBefore: 120, TokensAfter: 120,
		ErrorMessage: "summarizer failed", Retrying: true, Attempt: 1,
	}})
	drainUntilType(t, sub, hostapi.EventTypeCompaction, "rFail")
	if n := hubHistoryLen(hub); n != 3 {
		t.Fatalf("a failed compaction changed history to %d messages, want 3", n)
	}
	if rev := hubViewRev(hub); rev != 6 {
		t.Fatalf("a failed compaction changed viewRev to %d, want 6", rev)
	}
	if p := hubPartial(hub); p == nil || p.Text() != "streaming" {
		t.Fatalf("a failed compaction dropped the streaming partial: %+v", p)
	}

	// Successful compaction: ViewChanged first (2 folded messages), then the
	// Compaction frame; the partial's foldable state is cleared.
	emitAndWait(t, f, id, host, agenthost.RunStarted{RunID: "r1", Prompt: "p"})
	emitAndWait(t, f, id, host, agenthost.TextDelta{RunID: "r1", Delta: "streaming"})
	emitView(host, agenthost.ViewChanged{
		History: agentcore.MessageList{userMsg("summary", 9)}, Complete: true, ViewRev: 7,
	})
	waitFor(t, func() bool { return hubHistoryLen(hub) == 1 })
	emitAndWait(t, f, id, host, agenthost.Compaction{RunID: "r1", Ev: agentcore.CompactionEvent{
		Reason: "auto", TokensBefore: 120, TokensAfter: 30, SummarizedCount: 2, KeptCount: 1, Attempt: 1,
	}})
	drainUntilType(t, sub, hostapi.EventTypeCompaction, "r1")
	if n := hubHistoryLen(hub); n != 1 {
		t.Fatalf("history after compaction = %d messages, want the 1-message compacted list", n)
	}
	resumed := resumeResult(t, f, lease, hostapi.WireSessionResumeParams{
		SessionID: id, Mode: hostapi.ResumeModeOwner, AfterSeq: ptrUint64(0),
		IncludeHistory: ptrBool(true), Subscribe: ptrBool(false),
	})
	if got := historyTexts(resumeHistory(t, f, lease, id, resumed)); len(got) != 1 || got[0] != "summary" {
		t.Fatalf("history after compaction = %v, want [summary] (no folded message left)", got)
	}
	if p := hubPartial(hub); p != nil && (p.Text() != "" || len(p.tools) != 0) {
		t.Fatalf("partial kept folded turn state after compaction: %+v", p)
	}

	// Rebuild: history changes with no Compaction frame.
	emitView(host, agenthost.ViewChanged{
		History: agentcore.MessageList{userMsg("rebuilt", 10), userMsg("tail", 11)}, Complete: true, ViewRev: 8,
	})
	waitFor(t, func() bool { return hubHistoryLen(hub) == 2 })
	rebuildSweep := drainAvailable(t, sub)
	if countType(rebuildSweep, hostapi.EventTypeCompaction) != 0 {
		t.Fatalf("a rebuild must not emit a compaction frame: %v", eventTypes(rebuildSweep))
	}

	// Reload does not change history: same ViewRev, same pinned snapshot page.
	beforeRev := hubViewRev(hub)
	reload := f.mustCall(lease, hostapi.MethodSessionReload, hostapi.WireSessionIDParams{SessionID: id}).(hostapi.WireReloadResult)
	if reload.View == nil {
		t.Fatal("reload returned no view for a small session")
	}
	if rev := hubViewRev(hub); rev != beforeRev {
		t.Fatalf("reload changed viewRev to %d, want %d", rev, beforeRev)
	}
	after := historyResult(t, f, lease, hostapi.WireSessionHistoryParams{
		SessionID: id, SnapshotID: pinned.SnapshotID, LimitMessages: 10,
	})
	if len(after.Messages) != len(pinned.Messages) {
		t.Fatalf("pinned snapshot page changed across a reload: %d messages, want %d",
			len(after.Messages), len(pinned.Messages))
	}
	if got := historyTexts(after.Messages); strings.Join(got, ",") != "m1,m2,m3" {
		t.Fatalf("pinned snapshot content = %v, want [m1 m2 m3]", got)
	}
}

// TestResumeHistoryFirstPageUsesTheConfiguredPageBudget pins the §4.4/§4.3
// contract that resume's history page has the same maxBytes semantics as
// session.history: an absent maxBytes means the configured page budget, so a
// small history comes back as one complete page rather than a single message.
func TestResumeHistoryFirstPageUsesTheConfiguredPageBudget(t *testing.T) {
	f := newFixture(t)
	lease := f.localLease()
	created := f.create(lease)
	id := created.Session.ID
	host := f.factory.last()
	hub := liveSession(t, f, id).hub

	emitView(host, agenthost.ViewChanged{
		History:  agentcore.MessageList{userMsg("m1", 1), userMsg("m2", 2), userMsg("m3", 3)},
		Complete: true, ViewRev: 2,
	})
	waitFor(t, func() bool { return hubHistoryLen(hub) == 3 })

	res := resumeResult(t, f, lease, hostapi.WireSessionResumeParams{
		SessionID: id, Mode: hostapi.ResumeModeOwner, AfterSeq: ptrUint64(0),
		IncludeHistory: ptrBool(true), Subscribe: ptrBool(false),
	})
	if res.History == nil {
		t.Fatal("includeHistory=true returned no history page")
	}
	if got := len(*res.History); got != 3 {
		t.Fatalf("resume history first page = %d messages, want all 3 (the configured page budget, not 0 bytes)", got)
	}
	if res.HistoryComplete == nil || !*res.HistoryComplete {
		t.Fatalf("historyComplete = %v, want true for a 3-message history", res.HistoryComplete)
	}
	if res.HistoryNextOffset == nil || *res.HistoryNextOffset != 3 {
		t.Fatalf("historyNextOffset = %v, want 3", res.HistoryNextOffset)
	}
}

// drainAvailable reads every frame currently queued on a subscription without
// blocking.
func drainAvailable(t *testing.T, sub *Subscription) []OutFrame {
	t.Helper()
	var out []OutFrame
	for {
		fr, err := sub.Next(immediateCtx)
		if err != nil {
			return out
		}
		out = append(out, fr)
	}
}

// countType counts the frames of one event type in a frame list.
func countType(frames []OutFrame, typ string) int {
	n := 0
	for _, fr := range frames {
		if fr.Event != nil && fr.Event.Type == typ {
			n++
		}
	}
	return n
}

// drainUntilType reads sequenced frames until one of the given type (and run id,
// when non-empty) arrives, failing if the stream runs dry first.
func drainUntilType(t *testing.T, sub *Subscription, typ, runID string) *hostapi.WireEvent {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), frameTimeout)
	defer cancel()
	for {
		frame, err := sub.Next(ctx)
		if err != nil {
			t.Fatalf("waiting for a %s frame: %v", typ, err)
		}
		if frame.Event != nil && frame.Event.Type == typ && (runID == "" || frame.Event.RunID == runID) {
			return frame.Event
		}
	}
}

// immediateCtx is already cancelled: it makes a drain non-blocking.
var immediateCtx = func() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}()

// errString is a plain error used to script a failed event.
type errString string

func (e errString) Error() string { return string(e) }

// Sub helpers kept in this file because they read the subscription's queue
// depth directly (white-box).

// queueLen returns how many frames are queued (not yet drained).
func (s *Subscription) queueLen() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.queue)
}
