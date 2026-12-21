// This file tests the exact-once contract of a *local* queue overflow
// (spec-host-standard-interface §1.2 不丢不重, §4.4 partial reconstruction,
// §7.1 overflow ⇒ stream untrusted ⇒ re-resume):
//
//   - the overflow notice suspends live rendering before any surviving event is
//     delivered, so the surviving tail stays buffered until a reconstruction
//     covers it — it can never be printed ahead of the authoritative text that
//     re-states it (the F4 defect);
//   - the partial is appended as a suffix of what the transcript already holds,
//     never re-stated whole, so a partial that shrank, repeats visible text out
//     of order or is applied twice still prints nothing twice;
//   - an overflow that arrives while a resync is in flight keeps rendering
//     suspended and re-subscribes, instead of trusting a reply whose snapshot
//     predates the newer gap;
//   - answering a permission question is not a way around the suspension: the
//     events buffered behind the question go in front of pendingLive and wait
//     for the reconstruction, so the cursor the repair asks afterSeq for never
//     moves past the gap it has to repair (B1);
//   - a failed repair keeps rendering suspended: the surviving fragment of an
//     untrusted stream is never printed after the error.
package hostcmd

import (
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/hostapi"
)

// ---------- partial text: append only the unseen suffix ----------

// TestApplyPartialTextAppendsOnlyTheUnseenSuffix pins the partial's exact-once
// rule at the renderer level: the partial re-states the whole unfinished
// message, and an append-only transcript may only receive the part it does not
// hold yet. The F4 reproduction is the "visible tail out of order" case: a
// surviving tail was printed, the authoritative partial arrives carrying
// HEAD-MIDDLE-TAIL, and the tail must not be printed a second time.
func TestApplyPartialTextAppendsOnlyTheUnseenSuffix(t *testing.T) {
	cases := []struct {
		name    string
		printed string // assistant text already on the transcript (tr.text)
		partial string // the authoritative partial
		want    string // what applying the partial must add
		sep     bool   // the addition starts on its own line
	}{
		{
			name:    "nothing printed yet",
			printed: "",
			partial: "HEAD-MIDDLE-TAIL",
			want:    "HEAD-MIDDLE-TAIL",
		},
		{
			name:    "normal extension",
			printed: "HEAD-",
			partial: "HEAD-MIDDLE-TAIL",
			want:    "MIDDLE-TAIL",
		},
		{
			name:    "identical partial is a no-op",
			printed: "HEAD-MIDDLE-TAIL",
			partial: "HEAD-MIDDLE-TAIL",
			want:    "",
		},
		{
			name:    "partial shrank (compaction folded it)",
			printed: "HEAD-MIDDLE-TAIL",
			partial: "HEAD",
			want:    "",
		},
		{
			name:    "visible tail out of order (F4 repro)",
			printed: "TAIL",
			partial: "HEAD-MIDDLE-TAIL",
			want:    "HEAD-MIDDLE-",
			sep:     true,
		},
		{
			name:    "partial already inside printed text",
			printed: "HEAD-MIDDLE-TAIL",
			partial: "MIDDLE",
			want:    "",
		},
		{
			name:    "overlapping restatement",
			printed: "HEAD-MIDDLE",
			partial: "MIDDLE-TAIL",
			want:    "-TAIL",
		},
		{
			name:    "disjoint restatement",
			printed: "AAA",
			partial: "BBB",
			want:    "BBB",
			sep:     true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := &syncBuffer{}
			a := newRenderAttacher(out)
			a.mu.Lock()
			a.tr.runID = "r-1"
			a.tr.text = tc.printed
			a.atLineStart = false
			a.applyPartialLocked(&hostapi.WirePartial{RunID: "r-1", Text: tc.partial}, nil, false)
			got := out.String()
			gotText := a.tr.text
			a.mu.Unlock()

			want := tc.want
			if tc.sep {
				want = "\n" + want
			}
			if got != want {
				t.Fatalf("printed %q, want %q", got, want)
			}
			if gotText != tc.partial {
				t.Fatalf("tr.text = %q, want the authoritative %q", gotText, tc.partial)
			}
		})
	}
}

// TestApplyPartialTwiceDoesNotDuplicateTextOrTools pins that repeating the same
// reconstruction is a no-op on the transcript: a second resync, or an overflow
// notice racing one in flight, re-applies the partial against the same
// bookkeeping, so neither the text nor a tool card is drawn twice.
func TestApplyPartialTwiceDoesNotDuplicateTextOrTools(t *testing.T) {
	out := &syncBuffer{}
	a := newRenderAttacher(out)
	a.renderAll([]hostapi.WireEvent{
		wireEvent("s", hostapi.EventTypeRunStarted, 1, hostapi.WireRunStartedData{RunID: "r-1", Prompt: "p"}),
		wireEvent("s", hostapi.EventTypeTextDelta, 2, hostapi.WireTextDeltaData{Delta: "HEAD"}),
	})
	partial := &hostapi.WirePartial{
		RunID: "r-1", Text: "HEAD-TAIL", Thinking: "considering",
		Tools: []hostapi.WirePartialTool{
			{ID: "c1", Name: "bash", Status: "running"},
			{ID: "c2", Name: "grep", Status: "done"},
		},
	}
	for i := 0; i < 2; i++ {
		a.mu.Lock()
		a.applyPartialLocked(partial, nil, false)
		a.mu.Unlock()
	}
	const want = "HEAD-TAIL\n  ⚙ bash\n  ⚙ grep → ok\n"
	if got := out.String(); got != want {
		t.Fatalf("transcript after two partials = %q, want %q", got, want)
	}
	if n := strings.Count(out.String(), "  ⚙ bash"); n != 1 {
		t.Fatalf("the running tool card appears %d times, want 1", n)
	}
	if n := strings.Count(out.String(), "  ⚙ grep"); n != 1 {
		t.Fatalf("the finished tool card appears %d times, want 1", n)
	}
}

// TestAttachPartialShrinkPrintsNothingAndDoesNotDuplicate covers the shrink case
// end to end through the renderer: the partial reports a shorter message than
// the one on the transcript (a compaction folded it, or the host reset it), so
// it must print nothing rather than re-state the shorter text.
func TestAttachPartialShrinkPrintsNothingAndDoesNotDuplicate(t *testing.T) {
	out := &syncBuffer{}
	a := newRenderAttacher(out)
	a.renderAll([]hostapi.WireEvent{
		wireEvent("s", hostapi.EventTypeRunStarted, 1, hostapi.WireRunStartedData{RunID: "r-1", Prompt: "p"}),
		wireEvent("s", hostapi.EventTypeTextDelta, 2, hostapi.WireTextDeltaData{Delta: "LONGER-TEXT"}),
	})
	if got := out.String(); got != "LONGER-TEXT" {
		t.Fatalf("live text = %q, want LONGER-TEXT", got)
	}

	partial := &hostapi.WirePartial{RunID: "r-1", Text: "LONG"}
	for i := 0; i < 2; i++ {
		a.mu.Lock()
		a.applyPartialLocked(partial, nil, false)
		got, trText := out.String(), a.tr.text
		a.mu.Unlock()
		if got != "LONGER-TEXT" {
			t.Fatalf("apply #%d of a shrunk partial printed text: transcript=%q, want it untouched", i+1, got)
		}
		if trText != "LONG" {
			t.Fatalf("tr.text = %q, want the shrunk partial %q", trText, "LONG")
		}
	}
	if n := strings.Count(out.String(), "LONGER-TEXT"); n != 1 {
		t.Fatalf("the message appears %d times, want exactly 1; transcript=%q", n, out.String())
	}
}

// ---------- overflow suspends live rendering ----------

// overflowBurst builds the sequenced deltas of one turn, starting at seq
// firstSeq: unique chunks so a duplicated fragment is unmistakable, and a final
// marker chunk that names the burst. It returns the events and the full text.
func overflowBurst(sessionID, prefix string, firstSeq uint64, count int, marker string) ([]hostapi.WireEvent, string) {
	var want strings.Builder
	deltas := make([]hostapi.WireEvent, 0, count)
	for i := 0; i < count; i++ {
		chunk := fmt.Sprintf("%s%d.", prefix, i)
		if i == count-1 {
			chunk = marker
		}
		want.WriteString(chunk)
		deltas = append(deltas, wireEvent(sessionID, hostapi.EventTypeTextDelta, firstSeq+uint64(i), hostapi.WireTextDeltaData{Delta: chunk}))
	}
	return deltas, want.String()
}

func TestAttachOverflowSuspendsRenderingUntilResyncCoversTheStream(t *testing.T) {
	h, dir := startScriptedHost(t)
	const sessionID = "s-overflow-suspended"
	deltas, fullText := overflowBurst(sessionID, "c", 2, localOverflowEvents, "TAILMARK")
	lastSeq := uint64(localOverflowEvents + 1)

	// resumeArrived tells the test the repair resume reached the host; the reply
	// is held until releaseResume, so the test observes the suspended renderer
	// while the reconstruction is still in flight.
	resumeArrived := make(chan struct{}, 1)
	releaseResume := make(chan struct{})
	var mu sync.Mutex
	var conns []*scriptedConn
	seen := recordResumes(h, func(c *scriptedConn, f scriptedFrame, n int, p resumeParams) {
		mu.Lock()
		conns = append(conns, c)
		mu.Unlock()
		if n == 1 {
			c.respond(f, resumeResult(sessionID, t.TempDir(), "e-1", false, userHistory("prompt"), nil))
			return
		}
		select {
		case resumeArrived <- struct{}{}:
		default:
		}
		<-releaseResume
		rr := resumeResult(sessionID, t.TempDir(), "e-1", false, nil, &hostapi.WirePartial{
			RunID: "r-1", UserPrompt: "prompt", Text: fullText,
		})
		rr.History = nil
		rr.HistoryComplete = nil
		rr.HistoryNextOffset = nil
		rr.HistorySnapshotID = ""
		from := uint64(1)
		if p.AfterSeq != nil {
			from = *p.AfterSeq + 1
		}
		rr.ReplayFrom = from
		rr.ReplayTo = lastSeq
		replay := make([]hostapi.WireEvent, 0)
		if from <= 1 {
			replay = append(replay, wireEvent(sessionID, hostapi.EventTypeRunStarted, 1, hostapi.WireRunStartedData{RunID: "r-1", Prompt: "prompt"}))
		}
		for i, ev := range deltas {
			if uint64(i+2) >= from {
				replay = append(replay, ev)
			}
		}
		rr.Replay = replay
		c.respond(f, rr)
	})

	out, errOut := &syncBuffer{}, &syncBuffer{}
	a, pw, done, exited := startReconstructAttach(t, dir, sessionID, out, errOut)
	countOnce(t, out, "> prompt")
	first := waitConn(t, &mu, &conns, 1)

	// Stall the renderer and stream a whole turn past it: the local queue evicts
	// the oldest deltas and raises the overflow notice.
	a.mu.Lock()
	first.pushEvent(wireEvent(sessionID, hostapi.EventTypeRunStarted, 1, hostapi.WireRunStartedData{RunID: "r-1", Prompt: "prompt"}))
	for _, ev := range deltas {
		first.pushEvent(ev)
	}
	time.Sleep(250 * time.Millisecond)
	a.mu.Unlock()

	// The overflow notice suspends rendering and wakes the loop, which sends the
	// repair resume. Its reply is still held, so the surviving events reach the
	// dispatcher while the reconstruction is in flight.
	select {
	case <-resumeArrived:
	case <-time.After(30 * time.Second):
		t.Fatal("the loop never resynced after the local event queue overflowed")
	}
	// Wait for the last surviving event to be buffered: the dispatcher delivers
	// in order, so that event's presence means every survivor reached render.
	waitUntil(t, 30*time.Second, func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return len(a.pendingLive) > 0 && a.pendingLive[len(a.pendingLive)-1].Seq == lastSeq
	}, "the surviving events were never buffered while rendering was suspended")

	// Exact-once demands that nothing from the surviving tail is on the
	// transcript yet: printing it now is the F4 defect, because the
	// authoritative partial below re-states the whole message.
	before := out.String()
	if strings.Contains(before, "TAILMARK") {
		t.Fatalf("the surviving tail was printed before the reconstruction completed: %q", before)
	}
	if strings.Contains(before, fmt.Sprintf("c%d.", localOverflowEvents-2)) {
		t.Fatalf("a surviving delta was printed before the reconstruction completed: %q", before)
	}
	a.mu.Lock()
	suspended := !a.bootstrapped
	buffered := len(a.pendingLive)
	a.mu.Unlock()
	if !suspended {
		t.Fatal("live rendering resumed before the reconstruction completed")
	}
	if buffered < 2 {
		t.Fatalf("buffered surviving events = %d, want the tail of the burst", buffered)
	}

	// Releasing the reply applies the replay and the partial and lifts the
	// suspension; the buffered survivors are floor-filtered away because the
	// replay already applied them.
	close(releaseResume)
	waitForOutputOf(t, out, fullText, 30*time.Second)

	text := out.String()
	if n := strings.Count(text, fullText); n != 1 {
		t.Fatalf("the repaired reply appears %d times, want exactly 1; transcript=%q", n, text)
	}
	for i := 0; i < localOverflowEvents-1; i++ {
		chunk := fmt.Sprintf("c%d.", i)
		if n := strings.Count(text, chunk); n != 1 {
			t.Fatalf("chunk %q appears %d times, want exactly 1; transcript=%q", chunk, n, text)
		}
	}
	if n := strings.Count(text, "TAILMARK"); n != 1 {
		t.Fatalf("the surviving tail marker appears %d times, want exactly 1; transcript=%q", n, text)
	}
	countOnce(t, out, "> prompt")

	// Nothing was resent and the repair did not fail.
	exitAttach(t, pw, done, exited, out, errOut)
	prompts := 0
	for _, m := range h.methodsSeen() {
		if m == hostapi.MethodSessionPrompt {
			prompts++
		}
	}
	if prompts != 0 {
		t.Fatalf("session.prompt calls = %d, want 0 (a resync must never resend one)", prompts)
	}
	if strings.Contains(errOut.String(), "pigo attach: resync ") {
		t.Fatalf("the repair failed: %q", errOut.String())
	}
	if n := seen.count(); n != 2 {
		t.Fatalf("session.resume calls = %d, want 2 (the initial resume and one repair)", n)
	}
}

// TestAttachOverflowDuringResyncKeepsRenderingSuspended covers the second
// overflow: while the repair resume is in flight, the local queue overflows
// again. The reply in hand was snapshotted before the newer gap, so it cannot
// cover the events that gap dropped; rendering must stay suspended (nothing
// printed) and the loop must re-subscribe again, so the transcript still ends
// up with the whole reply exactly once and in order.
func TestAttachOverflowDuringResyncKeepsRenderingSuspended(t *testing.T) {
	h, dir := startScriptedHost(t)
	const sessionID = "s-double-overflow"
	// Sequences are contiguous across both bursts (the run.started is seq 1).
	firstDeltas, firstText := overflowBurst(sessionID, "a", 2, localOverflowEvents, "FIRSTTAIL")
	firstLast := uint64(localOverflowEvents + 1)
	secondDeltas, secondText := overflowBurst(sessionID, "b", firstLast+1, localOverflowEvents, "SECONDTAIL")
	secondLast := firstLast + localOverflowEvents

	// The repair reply for the *first* overflow is held so the test can overflow
	// the queue a second time while it is in flight.
	resume2Arrived := make(chan struct{}, 1)
	releaseResume2 := make(chan struct{})
	var mu sync.Mutex
	var conns []*scriptedConn
	seen := recordResumes(h, func(c *scriptedConn, f scriptedFrame, n int, p resumeParams) {
		mu.Lock()
		conns = append(conns, c)
		mu.Unlock()
		from := uint64(1)
		if p.AfterSeq != nil {
			from = *p.AfterSeq + 1
		}
		switch n {
		case 1:
			c.respond(f, resumeResult(sessionID, t.TempDir(), "e-1", false, userHistory("prompt"), nil))
		case 2:
			// Snapshot taken before the second overflow: it carries only the
			// first burst.
			select {
			case resume2Arrived <- struct{}{}:
			default:
			}
			<-releaseResume2
			rr := resumeResult(sessionID, t.TempDir(), "e-1", false, nil, &hostapi.WirePartial{
				RunID: "r-1", UserPrompt: "prompt", Text: firstText,
			})
			rr.History = nil
			rr.HistoryComplete = nil
			rr.HistoryNextOffset = nil
			rr.HistorySnapshotID = ""
			rr.ReplayFrom = from
			rr.ReplayTo = firstLast
			for i, ev := range firstDeltas {
				if uint64(i+2) >= from {
					rr.Replay = append(rr.Replay, ev)
				}
			}
			c.respond(f, rr)
		default:
			// The second repair sees both bursts.
			rr := resumeResult(sessionID, t.TempDir(), "e-1", false, nil, &hostapi.WirePartial{
				RunID: "r-1", UserPrompt: "prompt", Text: firstText + secondText,
			})
			rr.History = nil
			rr.HistoryComplete = nil
			rr.HistoryNextOffset = nil
			rr.HistorySnapshotID = ""
			rr.ReplayFrom = from
			rr.ReplayTo = secondLast
			for i, ev := range firstDeltas {
				if uint64(i+2) >= from {
					rr.Replay = append(rr.Replay, ev)
				}
			}
			for _, ev := range secondDeltas {
				if ev.Seq >= from {
					rr.Replay = append(rr.Replay, ev)
				}
			}
			c.respond(f, rr)
		}
	})

	out, errOut := &syncBuffer{}, &syncBuffer{}
	a, pw, done, exited := startReconstructAttach(t, dir, sessionID, out, errOut)
	countOnce(t, out, "> prompt")
	first := waitConn(t, &mu, &conns, 1)

	// First overflow.
	a.mu.Lock()
	first.pushEvent(wireEvent(sessionID, hostapi.EventTypeRunStarted, 1, hostapi.WireRunStartedData{RunID: "r-1", Prompt: "prompt"}))
	for _, ev := range firstDeltas {
		first.pushEvent(ev)
	}
	time.Sleep(250 * time.Millisecond)
	a.mu.Unlock()

	select {
	case <-resume2Arrived:
	case <-time.After(30 * time.Second):
		t.Fatal("the loop never resynced after the first local event queue overflow")
	}

	// Second overflow while that repair is in flight: stall the renderer again
	// and stream a second burst past it.
	a.mu.Lock()
	for _, ev := range secondDeltas {
		first.pushEvent(ev)
	}
	time.Sleep(250 * time.Millisecond)
	a.mu.Unlock()

	// Release the outdated repair. It applies the first burst, but cannot cover
	// the events the second overflow dropped, so rendering must stay suspended
	// and the loop must resubscribe again.
	close(releaseResume2)
	waitUntil(t, 30*time.Second, func() bool { return seen.count() >= 3 },
		"the loop never resubscribed after the overflow that hit during the resync")

	// The whole reply — both bursts, in order — is on the transcript once. The
	// second repair replays the second burst and floor-filters every survivor
	// buffered behind the suspension. The loop's input prompt markers are
	// stripped before matching the reply (the loop redraws "> " between the two
	// resyncs); the session's prompt is "prompt", which neither burst can
	// contain, so the stripped marker cannot have supplied any reply text.
	want := firstText + secondText
	waitForOutputOf(t, out, secondText, 30*time.Second)
	text := out.String()
	matchReplyOnce(t, out, want, "prompt")
	for i := 0; i < localOverflowEvents-1; i++ {
		for _, chunk := range []string{fmt.Sprintf("a%d.", i), fmt.Sprintf("b%d.", i)} {
			if n := strings.Count(text, chunk); n != 1 {
				t.Fatalf("chunk %q appears %d times, want exactly 1; transcript=%q", chunk, n, text)
			}
		}
	}
	for _, marker := range []string{"FIRSTTAIL", "SECONDTAIL"} {
		if n := strings.Count(text, marker); n != 1 {
			t.Fatalf("tail marker %q appears %d times, want exactly 1; transcript=%q", marker, n, text)
		}
	}

	exitAttach(t, pw, done, exited, out, errOut)
	for _, m := range h.methodsSeen() {
		if m == hostapi.MethodSessionPrompt {
			t.Fatalf("resync sent a prompt: %v", h.methodsSeen())
		}
	}
	if strings.Contains(errOut.String(), "pigo attach: resync ") {
		t.Fatalf("the repair failed: %q", errOut.String())
	}
}

// TestSettleReconstructionFloorFiltersLiveAndPermissionBuffers covers an
// overflow that happens behind a permission question: the survivors sit in
// pendingPerm (buffered behind the question) and in pendingLive (buffered
// behind the overflow suspension). The reconstruction's floor drops the events
// it already covers from both buffers, the rest stay in arrival order, and
// nothing is printed onto the question line; answering the question then
// flushes exactly the uncovered remainder.
func TestSettleReconstructionFloorFiltersLiveAndPermissionBuffers(t *testing.T) {
	out := &syncBuffer{}
	a := newRenderAttacher(out)
	ask := &permissionAsk{}
	a.mu.Lock()
	a.permOnScreen = 1
	// Buffered behind the question before the overflow: seq 3 is covered by a
	// reconstruction at floor 6, seq 8 is not.
	a.pendingPerm = []hostapi.WireEvent{
		wireEvent("s", hostapi.EventTypeTextDelta, 3, hostapi.WireTextDeltaData{Delta: "COVERED-Q"}),
		wireEvent("s", hostapi.EventTypeTextDelta, 8, hostapi.WireTextDeltaData{Delta: "KEPT-1"}),
	}
	// Buffered behind the overflow suspension: seq 5 coverage, seq 9 kept.
	a.bootstrapped = false
	a.pendingLive = []hostapi.WireEvent{
		wireEvent("s", hostapi.EventTypeTextDelta, 5, hostapi.WireTextDeltaData{Delta: "COVERED-L"}),
		wireEvent("s", hostapi.EventTypeTextDelta, 9, hostapi.WireTextDeltaData{Delta: "KEPT-2"}),
	}
	gen := a.overflowGen
	a.mu.Unlock()

	if !a.settleReconstruction(6, gen) {
		t.Fatal("settleReconstruction did not resume live rendering for a covered stream")
	}
	a.mu.Lock()
	live, perm, suspended := a.pendingLive, a.pendingPerm, !a.bootstrapped
	a.mu.Unlock()
	if suspended {
		t.Fatal("rendering is still suspended after a reconstruction that covered the stream")
	}
	if len(live) != 0 {
		t.Fatalf("pendingLive = %d events, want them flushed", len(live))
	}
	if len(perm) != 2 || perm[0].Seq != 8 || perm[1].Seq != 9 {
		t.Fatalf("pendingPerm = %v, want the two uncovered events in arrival order", perm)
	}
	if got := out.String(); got != "" {
		t.Fatalf("text was printed while a permission question was on screen: %q", got)
	}

	// Answering the question flushes what the reconstruction did not cover.
	a.mu.Lock()
	a.resolveAskLocked(ask)
	a.mu.Unlock()
	if got := out.String(); got != "KEPT-1KEPT-2" {
		t.Fatalf("flushed transcript = %q, want the two uncovered deltas in order", got)
	}

	// A newer overflow (stale generation) keeps rendering suspended: the reply
	// in flight cannot cover the events the newer gap dropped, so only what it
	// does cover is discarded and the rest stays buffered.
	a.mu.Lock()
	a.overflowGen++
	a.bootstrapped = false
	a.pendingLive = []hostapi.WireEvent{
		wireEvent("s", hostapi.EventTypeTextDelta, 7, hostapi.WireTextDeltaData{Delta: "COVERED"}),
		wireEvent("s", hostapi.EventTypeTextDelta, 12, hostapi.WireTextDeltaData{Delta: "KEPT"}),
	}
	a.mu.Unlock()
	if a.settleReconstruction(10, gen) {
		t.Fatal("settleReconstruction resumed rendering for a stale overflow generation")
	}
	a.mu.Lock()
	suspended = !a.bootstrapped
	left := append([]hostapi.WireEvent(nil), a.pendingLive...)
	a.mu.Unlock()
	if !suspended {
		t.Fatal("rendering resumed although a newer overflow is not covered")
	}
	if len(left) != 1 || left[0].Seq != 12 {
		t.Fatalf("pendingLive = %v, want only the uncovered seq 12 event", left)
	}
	if got := out.String(); got != "KEPT-1KEPT-2" {
		t.Fatalf("a suspended reconstruction printed %q, want the transcript untouched", got)
	}
}

// TestResolveAskWhileSuspendedMovesBufferedEventsToPendingLive pins the rule for
// a permission answer that lands while rendering is suspended (B1): the events
// buffered behind the question are the older half of the same stream, so they
// must go in front of pendingLive and wait for the reconstruction, not be
// printed. Printing them would advance lastSeq past the gap the reconstruction
// in flight is repairing — its afterSeq is lastSeq, so the missing events would
// never be asked for again (§1.2 不丢不重, §4.4, §7.1).
func TestResolveAskWhileSuspendedMovesBufferedEventsToPendingLive(t *testing.T) {
	out := &syncBuffer{}
	a := newRenderAttacher(out)
	ask := &permissionAsk{}
	a.mu.Lock()
	a.permOnScreen = 1
	// The cursor of a stream whose seq 4..7 were dropped: the repair must ask
	// afterSeq=3.
	a.lastSeq = 3
	// Buffered behind the question while live rendering was on.
	a.pendingPerm = []hostapi.WireEvent{
		wireEvent("s", hostapi.EventTypeTextDelta, 8, hostapi.WireTextDeltaData{Delta: "Q-8"}),
		wireEvent("s", hostapi.EventTypeTextDelta, 9, hostapi.WireTextDeltaData{Delta: "Q-9"}),
	}
	// The local overflow suspends rendering; the surviving tail is newer than
	// everything the question held back.
	a.bootstrapped = false
	a.overflowGen++
	gen := a.overflowGen
	a.pendingLive = []hostapi.WireEvent{
		wireEvent("s", hostapi.EventTypeTextDelta, 12, hostapi.WireTextDeltaData{Delta: "L-12"}),
	}
	a.mu.Unlock()

	// The operator answers while the repair reply is still in flight.
	a.mu.Lock()
	a.resolveAskLocked(ask)
	printed := out.String()
	onScreen := a.permOnScreen
	perm := len(a.pendingPerm)
	live := seqsOf(a.pendingLive)
	lastSeq, suspended := a.lastSeq, !a.bootstrapped
	a.mu.Unlock()

	if printed != "" {
		t.Fatalf("answering while suspended printed %q, want nothing", printed)
	}
	if onScreen != 0 {
		t.Fatalf("permOnScreen = %d, want the question resolved", onScreen)
	}
	if perm != 0 {
		t.Fatalf("pendingPerm = %d events, want them handed to the suspension", perm)
	}
	if !suspended {
		t.Fatal("rendering resumed on a permission answer, want it still suspended")
	}
	if lastSeq != 3 {
		t.Fatalf("lastSeq = %d, want 3 untouched: the repair's afterSeq is lastSeq, so advancing it here skips the gap", lastSeq)
	}
	if want := []uint64{8, 9, 12}; !equalSeqs(live, want) {
		t.Fatalf("pendingLive seqs = %v, want %v (the question's events in front of the surviving tail)", live, want)
	}

	// A reconstruction that covers seq 8 prints only what is still uncovered,
	// in arrival order, exactly once.
	if !a.settleReconstruction(8, gen) {
		t.Fatal("settleReconstruction did not resume live rendering for a covered stream")
	}
	a.mu.Lock()
	after, last, resumed := out.String(), a.lastSeq, a.bootstrapped
	remaining := seqsOf(a.pendingLive)
	a.mu.Unlock()
	if after != "Q-9L-12" {
		t.Fatalf("transcript after the reconstruction = %q, want the uncovered events in order exactly once", after)
	}
	if last != 12 {
		t.Fatalf("lastSeq = %d, want 12 once the uncovered events were applied", last)
	}
	if !resumed {
		t.Fatal("rendering is still suspended after a reconstruction that covered the stream")
	}
	if len(remaining) != 0 {
		t.Fatalf("pendingLive = %v, want it flushed", remaining)
	}

	// A second question still on screen keeps the buffer behind it: the
	// early return for permOnScreen > 0 must not drop the events.
	out2 := &syncBuffer{}
	b := newRenderAttacher(out2)
	b.mu.Lock()
	b.permOnScreen = 2
	b.bootstrapped = false
	b.pendingPerm = []hostapi.WireEvent{
		wireEvent("s", hostapi.EventTypeTextDelta, 20, hostapi.WireTextDeltaData{Delta: "STILL-ASKING"}),
	}
	b.pendingLive = []hostapi.WireEvent{
		wireEvent("s", hostapi.EventTypeTextDelta, 21, hostapi.WireTextDeltaData{Delta: "LIVE-1"}),
	}
	b.resolveAskLocked(&permissionAsk{})
	onScreen = b.permOnScreen
	permEvents, liveEvents := seqsOf(b.pendingPerm), seqsOf(b.pendingLive)
	b.mu.Unlock()
	if onScreen != 1 {
		t.Fatalf("permOnScreen = %d, want 1 question left on screen", onScreen)
	}
	if want := []uint64{20}; !equalSeqs(permEvents, want) {
		t.Fatalf("pendingPerm seqs = %v, want %v kept behind the remaining question", permEvents, want)
	}
	if want := []uint64{21}; !equalSeqs(liveEvents, want) {
		t.Fatalf("pendingLive seqs = %v, want %v untouched", liveEvents, want)
	}
	if got := out2.String(); got != "" {
		t.Fatalf("resolving one of two questions printed %q, want nothing", got)
	}

	// The disconnect shape (handlePermission releases its question when the
	// connection dies: the question line is still unterminated) goes through the
	// same helper, so it must not print a newline into a suspended transcript
	// either: the reconstruction owns the line state.
	out3 := &syncBuffer{}
	c := newRenderAttacher(out3)
	c.mu.Lock()
	c.permOnScreen = 1
	c.atLineStart = false
	c.bootstrapped = false
	c.lastSeq = 3
	c.pendingPerm = []hostapi.WireEvent{
		wireEvent("s", hostapi.EventTypeTextDelta, 8, hostapi.WireTextDeltaData{Delta: "DIED"}),
	}
	c.resolveAskLocked(&permissionAsk{})
	printedOnDisconnect := out3.String()
	liveOnDisconnect := seqsOf(c.pendingLive)
	lastOnDisconnect, suspendedOnDisconnect, lineStart := c.lastSeq, !c.bootstrapped, c.atLineStart
	c.mu.Unlock()
	if printedOnDisconnect != "" {
		t.Fatalf("the disconnect path printed %q into a suspended transcript, want nothing (no newline either)", printedOnDisconnect)
	}
	if want := []uint64{8}; !equalSeqs(liveOnDisconnect, want) {
		t.Fatalf("pendingLive seqs = %v, want %v handed to the suspension by the disconnect path", liveOnDisconnect, want)
	}
	if lastOnDisconnect != 3 || !suspendedOnDisconnect || lineStart {
		t.Fatalf("disconnect path left lastSeq=%d suspended=%v atLineStart=%v, want 3, true, false",
			lastOnDisconnect, suspendedOnDisconnect, lineStart)
	}
}

// seqsOf returns the sequence numbers of evs, for order assertions.
func seqsOf(evs []hostapi.WireEvent) []uint64 {
	out := make([]uint64, 0, len(evs))
	for _, ev := range evs {
		out = append(out, ev.Seq)
	}
	return out
}

// equalSeqs reports whether two sequence lists are identical.
func equalSeqs(got, want []uint64) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// TestAttachPermissionAnswerDuringOverflowSuspensionKeepsTheStreamOrdered is the
// end-to-end shape of B1 (spec §1.2 不丢不重, §4.4, §7.1): a permission question
// is on screen while the local event queue overflows, and the operator answers
// it before the repair resume's reply arrives.
//
// The answer must not be a back door into the transcript. While rendering is
// suspended the events buffered behind the question are the surviving half of
// an untrusted stream, so they go in front of pendingLive and wait for the
// reconstruction — printing them would advance the cursor the repair asks
// afterSeq for past the gap it has to repair, and would show text the
// reconstruction is about to state authoritatively.
func TestAttachPermissionAnswerDuringOverflowSuspensionKeepsTheStreamOrdered(t *testing.T) {
	h, dir := startScriptedHost(t)
	const sessionID = "s-perm-overflow"
	const headText = "HEAD-MIDDLE-"
	const behindText = "q0.q1.q2.QTAIL"
	// seq 1 is the run.started, seq 2..3 the head printed live before the
	// question, seq 4..7 the deltas that arrive while the question is on screen,
	// and the burst is what evicts the local queue.
	behind := []hostapi.WireEvent{
		wireEvent(sessionID, hostapi.EventTypeTextDelta, 4, hostapi.WireTextDeltaData{Delta: "q0."}),
		wireEvent(sessionID, hostapi.EventTypeTextDelta, 5, hostapi.WireTextDeltaData{Delta: "q1."}),
		wireEvent(sessionID, hostapi.EventTypeTextDelta, 6, hostapi.WireTextDeltaData{Delta: "q2."}),
		wireEvent(sessionID, hostapi.EventTypeTextDelta, 7, hostapi.WireTextDeltaData{Delta: "QTAIL"}),
	}
	const burstFirst = uint64(8)
	burst, burstText := overflowBurst(sessionID, "b", burstFirst, localOverflowEvents, "BURSTTAIL")
	burstLast := burstFirst + uint64(localOverflowEvents) - 1
	fullText := headText + behindText + burstText

	// resumeArrived reports that the repair reached the host; its reply is held
	// until releaseRepair, so the test can answer the question while the
	// reconstruction is still in flight.
	resumeArrived := make(chan struct{}, 1)
	releaseRepair := make(chan struct{})
	var releaseOnce sync.Once
	releaseGate := func() { releaseOnce.Do(func() { close(releaseRepair) }) }
	var conn *scriptedConn
	settled := false
	// A failed assertion must not leave the scripted host's resume handler
	// blocked on the gate (its cleanup waits for every handler to return) or the
	// loop waiting for a turn that will never settle.
	defer func() {
		releaseGate()
		if conn != nil && !settled {
			conn.pushEvent(wireEvent(sessionID, hostapi.EventTypeDone, burstLast+3, hostapi.WireDoneData{}))
		}
	}()
	var mu sync.Mutex
	var conns []*scriptedConn
	seen := recordResumes(h, func(c *scriptedConn, f scriptedFrame, n int, p resumeParams) {
		mu.Lock()
		conns = append(conns, c)
		mu.Unlock()
		if n == 1 {
			c.respond(f, resumeResult(sessionID, t.TempDir(), "e-1", false, userHistory("prompt"), nil))
			return
		}
		select {
		case resumeArrived <- struct{}{}:
		default:
		}
		<-releaseRepair
		// The repair: the cursor decides what replays and the partial restates
		// the unfinished turn's whole accumulated text.
		from := uint64(1)
		if p.AfterSeq != nil {
			from = *p.AfterSeq + 1
		}
		rr := resumeResult(sessionID, t.TempDir(), "e-1", false, nil, &hostapi.WirePartial{
			RunID: "r-1", UserPrompt: "go", Text: fullText,
		})
		rr.History = nil
		rr.HistoryComplete = nil
		rr.HistoryNextOffset = nil
		rr.HistorySnapshotID = ""
		rr.ReplayFrom = from
		rr.ReplayTo = burstLast
		replay := make([]hostapi.WireEvent, 0, localOverflowEvents)
		if from <= 1 {
			replay = append(replay, wireEvent(sessionID, hostapi.EventTypeRunStarted, 1, hostapi.WireRunStartedData{RunID: "r-1", Prompt: "go"}))
		}
		for _, ev := range behind {
			if ev.Seq >= from {
				replay = append(replay, ev)
			}
		}
		for _, ev := range burst {
			if ev.Seq >= from {
				replay = append(replay, ev)
			}
		}
		rr.Replay = replay
		c.respond(f, rr)
	})
	promptConn := make(chan *scriptedConn, 1)
	h.on(hostapi.MethodSessionPrompt, func(c *scriptedConn, f scriptedFrame) {
		c.respond(f, hostapi.WireSubmitResult{State: hostapi.SubmitStateStarted, RunID: "r-1"})
		select {
		case promptConn <- c:
		default:
		}
	})

	out, errOut := &syncBuffer{}, &syncBuffer{}
	a, pw, done, exited := startReconstructAttach(t, dir, sessionID, out, errOut)
	countOnce(t, out, "> prompt")
	first := waitConn(t, &mu, &conns, 1)

	// A turn starts and its head is printed live.
	if _, err := io.WriteString(pw, "go\n"); err != nil {
		t.Fatalf("write stdin: %v", err)
	}
	select {
	case conn = <-promptConn:
	case <-time.After(15 * time.Second):
		t.Fatal("the scripted host never received the prompt")
	}
	if conn == nil {
		conn = first
	}
	conn.pushEvent(wireEvent(sessionID, hostapi.EventTypeRunStarted, 1, hostapi.WireRunStartedData{RunID: "r-1", Prompt: "go"}))
	conn.pushEvent(wireEvent(sessionID, hostapi.EventTypeTextDelta, 2, hostapi.WireTextDeltaData{Delta: "HEAD-"}))
	conn.pushEvent(wireEvent(sessionID, hostapi.EventTypeTextDelta, 3, hostapi.WireTextDeltaData{Delta: "MIDDLE-"}))
	waitForOutput(t, out, headText)

	// A permission question goes on screen and the loop takes it: from here the
	// loop waits on stdin for the answer, so the overflow below cannot let the
	// resync consume the loop before the operator has answered.
	conn.serverRequest("srv-perm-1", hostapi.MethodPermissionRequest, hostapi.WirePermissionRequest{
		SessionID: sessionID, RequestID: "perm-1", CallID: "c1",
		ToolName: "write", Summary: "edit x", TimeoutMs: 60000,
	})
	waitForOutput(t, out, "allow? [y]es / [a]lways / [N]o:")
	waitUntil(t, 15*time.Second, func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return a.permOnScreen == 1 && len(a.permQueue) == 0
	}, "the loop never took the permission question")

	// The rest of the head arrives while the question is on screen: it buffers
	// behind it instead of landing on the question line.
	for _, ev := range behind {
		conn.pushEvent(ev)
	}
	waitUntil(t, 15*time.Second, func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return len(a.pendingPerm) == len(behind)
	}, "the deltas behind the permission question were never buffered")

	// Stall the renderer and stream the burst past it: the local queue evicts
	// the oldest deltas and raises the overflow notice, which suspends rendering.
	a.mu.Lock()
	for _, ev := range burst {
		conn.pushEvent(ev)
	}
	time.Sleep(250 * time.Millisecond)
	a.mu.Unlock()

	waitUntil(t, 30*time.Second, func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return !a.bootstrapped && len(a.pendingLive) > 0 && a.pendingLive[len(a.pendingLive)-1].Seq == burstLast
	}, "the surviving events were never buffered while rendering was suspended")

	a.mu.Lock()
	suspended, lastSeq := !a.bootstrapped, a.lastSeq
	permSeqs, printed := seqsOf(a.pendingPerm), out.String()
	a.mu.Unlock()
	if !suspended {
		t.Fatal("live rendering resumed after the overflow")
	}
	if lastSeq != 3 {
		t.Fatalf("lastSeq = %d, want 3: nothing after the head was applied", lastSeq)
	}
	if len(permSeqs) < len(behind) || !equalSeqs(permSeqs[:len(behind)], []uint64{4, 5, 6, 7}) {
		t.Fatalf("pendingPerm seqs = %v, want the question's events 4..7 first", permSeqs)
	}
	for i := len(behind); i < len(permSeqs); i++ {
		if permSeqs[i] <= permSeqs[i-1] {
			t.Fatalf("pendingPerm seqs = %v, want them in arrival order", permSeqs)
		}
	}
	if strings.Contains(printed, "QTAIL") || strings.Contains(printed, "b0.") {
		t.Fatalf("a buffered event was printed while rendering was suspended: %q", printed)
	}

	// The operator answers while the repair reply is still held. Answering must
	// not print the buffered events: they are the surviving half of a stream with
	// a hole in it, and the repair in flight is about to state them.
	if _, err := io.WriteString(pw, "y\n"); err != nil {
		t.Fatalf("write answer: %v", err)
	}
	waitForOutput(t, out, "allowed once")
	a.mu.Lock()
	afterAnswer, permLeft := out.String(), len(a.pendingPerm)
	liveSeqs := seqsOf(a.pendingLive)
	lastSeq, suspended = a.lastSeq, !a.bootstrapped
	a.mu.Unlock()
	if strings.Contains(afterAnswer, "q0.") || strings.Contains(afterAnswer, "QTAIL") {
		t.Fatalf("answering the permission question printed events buffered behind the suspension: %q", afterAnswer)
	}
	if permLeft != 0 {
		t.Fatalf("pendingPerm = %d events after the answer, want them handed to the suspension", permLeft)
	}
	if !suspended {
		t.Fatal("answering the permission question resumed rendering while the stream is untrusted")
	}
	if lastSeq != 3 {
		t.Fatalf("lastSeq = %d after the answer, want 3: the repair asks afterSeq for lastSeq, so advancing it here skips seq 4..7",
			lastSeq)
	}
	if len(liveSeqs) == 0 || liveSeqs[0] != 4 {
		t.Fatalf("pendingLive seqs = %v, want the question's events in front of the surviving tail", liveSeqs[:min(len(liveSeqs), 8)])
	}
	for i := 1; i < len(liveSeqs); i++ {
		if liveSeqs[i] <= liveSeqs[i-1] {
			t.Fatalf("pendingLive seqs are out of arrival order after the answer: %v", liveSeqs[:min(len(liveSeqs), 12)])
		}
	}

	// The loop answers the question, resyncs, and asks the host for the stream
	// from the cursor that was never advanced.
	select {
	case <-resumeArrived:
	case <-time.After(30 * time.Second):
		t.Fatal("the loop never resynced after the permission answer")
	}
	resumes := seen.snapshot()
	if len(resumes) < 2 {
		t.Fatalf("session.resume calls = %d, want the initial resume and one repair", len(resumes))
	}
	if resumes[1].AfterSeq == nil || *resumes[1].AfterSeq != 3 {
		t.Fatalf("repair afterSeq = %v, want 3 (the pre-gap cursor): it must not skip the events the answer did not apply",
			resumes[1].AfterSeq)
	}
	if resumes[1].IncludeHistory == nil || *resumes[1].IncludeHistory {
		t.Fatalf("repair includeHistory = %v, want false (the incremental path)", resumes[1].IncludeHistory)
	}

	// Releasing the reply replays the gap, appends only the unseen part of the
	// partial and floor-filters every buffered survivor. The head was already
	// printed live before the question, so the reconstruction owes the operator
	// exactly the suffix the transcript does not hold — once, in order.
	releaseGate()
	waitForOutputOf(t, out, "BURSTTAIL", 30*time.Second)
	suffix := behindText + burstText
	matchReplyOnce(t, out, suffix, "prompt", "go")
	countOnce(t, out, headText)
	text := out.String()
	for _, marker := range []string{behindText, "QTAIL", "BURSTTAIL"} {
		if n := strings.Count(text, marker); n != 1 {
			t.Fatalf("%q appears %d times, want exactly 1; transcript=%q", marker, n, text)
		}
	}
	for i := 0; i < localOverflowEvents-1; i++ {
		chunk := fmt.Sprintf("b%d.", i)
		if n := strings.Count(text, chunk); n != 1 {
			t.Fatalf("chunk %q appears %d times, want exactly 1; transcript=%q", chunk, n, text)
		}
	}
	if i, j, k := strings.Index(text, headText), strings.Index(text, behindText), strings.Index(text, burstText); !(i >= 0 && i < j && j < k) {
		t.Fatalf("the reply is out of order (head %d, question batch %d, burst %d); transcript=%q", i, j, k, text)
	}

	// The live stream continues after replayTo+1, and the loop still exits
	// cleanly without ever resending a prompt.
	conn.pushEvent(wireEvent(sessionID, hostapi.EventTypeTextDelta, burstLast+1, hostapi.WireTextDeltaData{Delta: "|AFTER-REPAIR"}))
	conn.pushEvent(wireEvent(sessionID, hostapi.EventTypeTurnEnd, burstLast+2, hostapi.WireTurnEndData{
		Message: hostapi.WireAssistantMessage{Role: "assistant", StopReason: "end_turn"},
	}))
	conn.pushEvent(wireEvent(sessionID, hostapi.EventTypeDone, burstLast+3, hostapi.WireDoneData{}))
	settled = true
	waitForOutput(t, out, "|AFTER-REPAIR")
	countOnce(t, out, "|AFTER-REPAIR")
	exitAttach(t, pw, done, exited, out, errOut)
	prompts := 0
	for _, m := range h.methodsSeen() {
		if m == hostapi.MethodSessionPrompt {
			prompts++
		}
	}
	if prompts != 1 {
		t.Fatalf("session.prompt calls = %d, want 1 (the resync must never resend one)", prompts)
	}
	if strings.Contains(errOut.String(), "pigo attach: resync ") {
		t.Fatalf("the repair failed: %q", errOut.String())
	}
}

// TestAttachResyncFailureKeepsRenderingSuspended covers the recovery gap beside
// B1: when the repair resume itself fails, the stream is still untrusted
// (§7.1 — the reconstruction never happened). The events buffered behind the
// suspension are the surviving fragment of a stream with a hole in it, so they
// must not be printed after the error: the operator would see a truncated reply
// tail with nothing left to repair it. The loop reports the failure and exits,
// and the buffer is dropped with the connection.
func TestAttachResyncFailureKeepsRenderingSuspended(t *testing.T) {
	h, dir := startScriptedHost(t)
	const sessionID = "s-resync-failure"
	deltas, fullText := overflowBurst(sessionID, "c", 2, localOverflowEvents, "TAILMARK")
	lastSeq := uint64(localOverflowEvents + 1)

	var mu sync.Mutex
	var conns []*scriptedConn
	seen := recordResumes(h, func(c *scriptedConn, f scriptedFrame, n int, p resumeParams) {
		mu.Lock()
		conns = append(conns, c)
		mu.Unlock()
		if n == 1 {
			c.respond(f, resumeResult(sessionID, t.TempDir(), "e-1", false, userHistory("prompt"), nil))
			return
		}
		// The repair is refused: the client cannot reconstruct the stream.
		c.respondError(f.ID, hostapi.NewError(hostapi.ErrCodeUnavailable, "host is going away"))
	})

	out, errOut := &syncBuffer{}, &syncBuffer{}
	a, _, done, exited := startReconstructAttach(t, dir, sessionID, out, errOut)
	countOnce(t, out, "> prompt")
	first := waitConn(t, &mu, &conns, 1)

	// Stall the renderer and stream a whole turn past it: the local queue evicts
	// the oldest deltas and raises the overflow notice, which suspends rendering
	// and asks the loop to resync.
	a.mu.Lock()
	first.pushEvent(wireEvent(sessionID, hostapi.EventTypeRunStarted, 1, hostapi.WireRunStartedData{RunID: "r-1", Prompt: "prompt"}))
	for _, ev := range deltas {
		first.pushEvent(ev)
	}
	time.Sleep(250 * time.Millisecond)
	a.mu.Unlock()

	// The loop reports the failed repair and leaves.
	select {
	case code := <-done:
		<-exited
		if code != 0 {
			t.Fatalf("exit = %d, want 0 (stdout %q, stderr %q)", code, out.String(), errOut.String())
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("the loop did not exit after the failed resync; stdout=%q stderr=%q", out.String(), errOut.String())
	}

	if got := seen.count(); got != 2 {
		t.Fatalf("session.resume calls = %d, want 2 (the initial resume and the failed repair)", got)
	}
	if !strings.Contains(errOut.String(), "pigo attach: resync "+sessionID+":") {
		t.Fatalf("the failed repair was not reported: %q", errOut.String())
	}

	// Nothing the suspension held back was printed after the error, and the
	// renderer was never switched back into live mode.
	text := out.String()
	if strings.Contains(text, "TAILMARK") {
		t.Fatalf("the surviving tail was printed after the failed resync: %q", text)
	}
	if strings.Contains(text, fullText) || strings.Contains(text, "c4097.") {
		t.Fatalf("buffered events were flushed onto the transcript by the failed resync: %q", text)
	}
	a.mu.Lock()
	suspended, live, last := !a.bootstrapped, len(a.pendingLive), a.lastSeq
	a.mu.Unlock()
	if !suspended {
		t.Fatal("rendering resumed although the reconstruction failed and the stream is still untrusted")
	}
	if live == 0 {
		t.Fatal("pendingLive is empty, want the surviving events still buffered behind the suspension")
	}
	if last >= lastSeq {
		t.Fatalf("lastSeq = %d, want the cursor still behind the surviving tail (seq %d)", last, lastSeq)
	}
	for _, m := range h.methodsSeen() {
		if m == hostapi.MethodSessionPrompt {
			t.Fatalf("the failed resync sent a prompt: %v", h.methodsSeen())
		}
	}
}
