package acp

// This file implements independent adversarial tests for the prompt pipeline
// (spec-acp-osc §3.5, §3.8, §4.2, R3-01): the explicit FIFO queue, the cancel
// owner / decision barrier (including the Done-vs-cancel races), the narrow
// targeting of $/cancel_request, the host-idle wait and the submit refusal
// mapping.

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
)

// turnEndEndTurn builds a plain end_turn TurnEnd frame.
func turnEndEndTurn(runID, text string) agenthost.TurnEnd {
	return agenthost.TurnEnd{
		RunID: runID,
		Message: agentcore.AssistantMessage{
			RoleField:  "assistant",
			Content:    agentcore.ContentList{agentcore.NewTextContent(text)},
			StopReason: agentcore.StopReasonEndTurn,
		},
	}
}

func setSubmitErr(h *fakeHost, err error) {
	h.mu.Lock()
	h.submitErr = err
	h.mu.Unlock()
}

func cancelCallCount(h *fakeHost) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.cancelCalls
}

// TestA1FIFOThreePromptsStrictOrder pins the explicit FIFO queue (spec §3.5
// step 2): prompts that have queued behind a running one are dispatched
// strictly in arrival order, one at a time, and each waits for the previous one
// to settle.
func TestA1FIFOThreePromptsStrictOrder(t *testing.T) {
	host := newFakeHost()
	finish := make(chan string, 4)
	host.mu.Lock()
	host.autoRun = func(h *fakeHost, runID string, req agenthost.SubmitRequest) {
		<-finish
		h.emit(turnEndEndTurn(runID, req.Display))
		h.endRun(runID, nil)
	}
	host.mu.Unlock()
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())

	chans := []<-chan rpcMsg{
		p.callAsync2(MethodSessionPrompt, promptText(id, "one")),
	}
	waitFor(t, "the first submit", func() bool { return host.submitCount() == 1 })
	// Queue two more behind the running prompt. They are separated so the test
	// pins the queue order itself rather than the enqueue race covered by
	// TestA1PromptFIFOOrderFollowsArrivalOrder.
	chans = append(chans, p.callAsync2(MethodSessionPrompt, promptText(id, "two")))
	time.Sleep(20 * time.Millisecond)
	chans = append(chans, p.callAsync2(MethodSessionPrompt, promptText(id, "three")))
	// Only one prompt is ever active; the others stay in the ACP queue.
	time.Sleep(30 * time.Millisecond)
	if got := host.submitCount(); got != 1 {
		t.Fatalf("host saw %d submits before the first finished, want 1", got)
	}

	for i, want := range []string{"one", "two", "three"} {
		if i > 0 {
			waitFor(t, "submit "+want, func() bool { return host.submitCount() == i+1 })
		}
		host.mu.Lock()
		gotDisplay := host.submits[i].Display
		var all []string
		for _, sub := range host.submits {
			all = append(all, sub.Display)
		}
		host.mu.Unlock()
		if gotDisplay != want {
			t.Fatalf("submit %d display = %q, want %q (queue order); all submits = %v", i, gotDisplay, want, all)
		}
		finish <- want
		select {
		case m := <-chans[i]:
			mustResult(t, m)
			if got := m.stopReason(t); got != StopReasonEndTurn {
				t.Errorf("prompt %q stopReason = %q, want end_turn", want, got)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("prompt %q did not settle", want)
		}
	}
	// The dispatcher must not have submitted anything speculative.
	if got := host.submitCount(); got != 3 {
		t.Errorf("host saw %d submits, want 3", got)
	}
}

// TestA1PromptFIFOOrderFollowsArrivalOrder pins spec §3.5 step 2 / §4.2: two
// session/prompt requests for the same session must reach the host in the order
// the connection received them, regardless of goroutine scheduling. The first
// request carries a large body so its handler takes measurably longer to decode;
// if the waiter is only enqueued inside the handler goroutine (instead of in the
// read loop), the later, smaller request overtakes it and is submitted first.
//
// Regression guard: this test used to fail (defect A1-TEST-D1 — the waiter was
// only enqueued inside the handler goroutine, so a later, smaller request
// overtook it). It passes now that the read loop records arrival order
// (jsonrpc.ConnConfig.OnInboundArrival + the dispatcher's ticket gate); keep it
// green so the ordering guarantee cannot silently regress.
func TestA1PromptFIFOOrderFollowsArrivalOrder(t *testing.T) {
	host := newFakeHost()
	finish := make(chan string, 4)
	host.mu.Lock()
	host.autoRun = func(h *fakeHost, runID string, req agenthost.SubmitRequest) {
		<-finish
		h.emit(turnEndEndTurn(runID, "ok"))
		h.endRun(runID, nil)
	}
	host.mu.Unlock()
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())

	// The first request is the arrival-first one; its 4 MiB prompt makes its
	// handler decode visibly slower than the second request's.
	first := "first " + strings.Repeat("x", 4<<20)
	ch1 := p.callAsync2(MethodSessionPrompt, promptText(id, first))
	ch2 := p.callAsync2(MethodSessionPrompt, promptText(id, "second"))

	waitFor(t, "the first submit", func() bool { return host.submitCount() >= 1 })
	time.Sleep(150 * time.Millisecond)
	host.mu.Lock()
	var displays []string
	for _, sub := range host.submits {
		d := sub.Display
		if len(d) > 12 {
			d = d[:12] + "..."
		}
		displays = append(displays, d)
	}
	host.mu.Unlock()
	if len(displays) == 0 || !strings.HasPrefix(displays[0], "first") {
		t.Fatalf("host submit order = %v, want the arrival-first prompt first (spec §3.5 step 2: same-session prompts queue in read-loop order)", displays)
	}

	// Drain both prompts so the peer teardown is clean.
	finish <- "first"
	finish <- "second"
	for _, ch := range []<-chan rpcMsg{ch1, ch2} {
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatalf("a prompt did not settle")
		}
	}
}

// TestA1CancelOwnerIsUniqueUnderConcurrentCancel hammers one running prompt
// with concurrent session/cancel and $/cancel_request notifications (spec §3.5
// step 6): at most one owner may ever call CancelDetailed, and the prompt still
// settles with cancelled.
func TestA1CancelOwnerIsUniqueUnderConcurrentCancel(t *testing.T) {
	for round := 0; round < 5; round++ {
		host := newFakeHost()
		host.cancelDone = make(chan struct{})
		host.mu.Lock()
		host.autoRun = func(h *fakeHost, runID string, _ agenthost.SubmitRequest) {
			<-h.cancelDone
			h.endRun(runID, nil) // no TurnEnd: the confirmed cancel wins
		}
		host.mu.Unlock()
		p := startPeer(t, factoryReturning(host), nil)
		p.initialize(nil)
		id, _ := newTestSession(t, p, t.TempDir())

		promptID, promptCh := p.callAsync(MethodSessionPrompt, promptText(id, "go"))
		waitFor(t, "submit", func() bool { return host.submitCount() == 1 })

		var wg sync.WaitGroup
		for i := 0; i < 3; i++ {
			wg.Add(2)
			go func() {
				defer wg.Done()
				p.notify(MethodSessionCancel, map[string]any{"sessionId": id})
			}()
			go func() {
				defer wg.Done()
				p.notify(MethodCancelRequest, map[string]any{"requestId": json.RawMessage(promptID)})
			}()
		}
		wg.Wait()

		select {
		case m := <-promptCh:
			mustResult(t, m)
			if got := m.stopReason(t); got != StopReasonCancelled {
				t.Fatalf("round %d: stopReason = %q, want cancelled", round, got)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("round %d: the prompt hung after concurrent cancels", round)
		}
		// Give a racing second owner a moment to show up before asserting.
		time.Sleep(10 * time.Millisecond)
		if got := cancelCallCount(host); got != 1 {
			t.Errorf("round %d: CancelDetailed calls = %d, want exactly 1 (one owner)", round, got)
		}
	}
}

// TestA1CancelRequestOnQueuedWaiterLeavesRunningPromptAlone pins the narrow
// targeting of $/cancel_request (spec §3.5): cancelling a queued prompt removes
// only that waiter — no CancelDetailed, no effect on the running run, and the
// cancelled waiter is never submitted to the host.
func TestA1CancelRequestOnQueuedWaiterLeavesRunningPromptAlone(t *testing.T) {
	host := newFakeHost()
	finishFirst := make(chan struct{})
	host.mu.Lock()
	host.autoRun = func(h *fakeHost, runID string, req agenthost.SubmitRequest) {
		<-finishFirst
		h.emit(turnEndEndTurn(runID, "first answer"))
		h.endRun(runID, nil)
	}
	host.mu.Unlock()
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())

	firstCh := p.callAsync2(MethodSessionPrompt, promptText(id, "first"))
	waitFor(t, "first submit", func() bool { return host.submitCount() == 1 })
	secondID, secondCh := p.callAsync(MethodSessionPrompt, promptText(id, "second"))
	// Give the second waiter time to enqueue (it must not be dispatched).
	time.Sleep(30 * time.Millisecond)
	if got := host.submitCount(); got != 1 {
		t.Fatalf("the second prompt was submitted while the first ran")
	}

	p.notify(MethodCancelRequest, map[string]any{"requestId": json.RawMessage(secondID)})

	select {
	case m := <-secondCh:
		mustResult(t, m)
		if got := m.stopReason(t); got != StopReasonCancelled {
			t.Fatalf("queued prompt stopReason = %q, want cancelled", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("the queued prompt did not settle after $/cancel_request")
	}
	if got := cancelCallCount(host); got != 0 {
		t.Errorf("CancelDetailed calls = %d, want 0 (a queued waiter is removed, not cancelled on the host)", got)
	}
	// The running prompt is untouched.
	select {
	case m := <-firstCh:
		t.Fatalf("the running prompt settled prematurely: %s", m.Result)
	default:
	}
	close(finishFirst)
	select {
	case m := <-firstCh:
		mustResult(t, m)
		if got := m.stopReason(t); got != StopReasonEndTurn {
			t.Fatalf("running prompt stopReason = %q, want end_turn", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("the running prompt did not finish")
	}
	// The cancelled waiter never reached the host, and nothing was dispatched
	// after it either.
	time.Sleep(20 * time.Millisecond)
	if got := host.submitCount(); got != 1 {
		t.Errorf("host saw %d submits, want 1 (the cancelled queued prompt must never be submitted)", got)
	}
}

// TestA1CancelTargetsOneSessionOnly pins session isolation: session/cancel on
// one session cancels its own run and never cancels another session's run.
func TestA1CancelTargetsOneSessionOnly(t *testing.T) {
	host1 := newFakeHost()
	host2 := newFakeHost()
	host1.cancelDone = make(chan struct{})
	finishTwo := make(chan struct{})
	host1.mu.Lock()
	host1.autoRun = func(h *fakeHost, runID string, _ agenthost.SubmitRequest) {
		<-h.cancelDone
		h.endRun(runID, nil)
	}
	host1.mu.Unlock()
	host2.mu.Lock()
	host2.autoRun = func(h *fakeHost, runID string, _ agenthost.SubmitRequest) {
		<-finishTwo
		h.emit(turnEndEndTurn(runID, "two"))
		h.endRun(runID, nil)
	}
	host2.mu.Unlock()

	queue := []agenthost.Host{host1, host2}
	var mu sync.Mutex
	next := 0
	factory := factoryFunc(func(ctx context.Context, req HostRequest) (agenthost.Host, error) {
		mu.Lock()
		defer mu.Unlock()
		h := queue[next]
		next++
		return h, nil
	})
	p := startPeer(t, factory, nil)
	p.initialize(nil)
	id1, _ := newTestSession(t, p, t.TempDir())
	id2, _ := newTestSession(t, p, t.TempDir())

	p1 := p.callAsync2(MethodSessionPrompt, promptText(id1, "one"))
	waitFor(t, "session 1 submit", func() bool { return host1.submitCount() == 1 })
	p2 := p.callAsync2(MethodSessionPrompt, promptText(id2, "two"))
	waitFor(t, "session 2 submit", func() bool { return host2.submitCount() == 1 })

	p.notify(MethodSessionCancel, map[string]any{"sessionId": id1})
	select {
	case m := <-p1:
		mustResult(t, m)
		if got := m.stopReason(t); got != StopReasonCancelled {
			t.Fatalf("session 1 stopReason = %q, want cancelled", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("session 1 did not settle")
	}
	if got := cancelCallCount(host2); got != 0 {
		t.Errorf("session 2 host saw %d CancelDetailed calls, want 0", got)
	}
	select {
	case m := <-p2:
		t.Fatalf("session 2 settled when session 1 was cancelled: %s", m.Result)
	default:
	}
	close(finishTwo)
	select {
	case m := <-p2:
		mustResult(t, m)
		if got := m.stopReason(t); got != StopReasonEndTurn {
			t.Fatalf("session 2 stopReason = %q, want end_turn", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("session 2 did not finish")
	}
}

// runCancelRace drives one running prompt whose CancelDetailed result is
// scripted, emitting a natural end_turn completion from inside CancelDetailed
// (the tightest possible Done-vs-cancel race, spec §3.5 step 6 / R3-01).
func runCancelRace(t *testing.T, cancelRes agenthost.CancelResult) rpcMsg {
	t.Helper()
	host := newFakeHost()
	host.cancelDone = make(chan struct{})
	host.mu.Lock()
	host.cancelResults = []agenthost.CancelResult{cancelRes}
	host.cancelHook = func() {
		// The run finishes naturally at the same instant the cancel is decided.
		host.emit(turnEndEndTurn("run-1", "completed"))
		host.endRun("run-1", nil)
	}
	host.mu.Unlock()
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())

	ch := p.callAsync2(MethodSessionPrompt, promptText(id, "race"))
	waitFor(t, "submit", func() bool { return host.submitCount() == 1 })
	p.notify(MethodSessionCancel, map[string]any{"sessionId": id})
	select {
	case m := <-ch:
		return m
	case <-time.After(5 * time.Second):
		t.Fatalf("the prompt hung in the cancel/Done race")
		return rpcMsg{}
	}
}

// TestA1CancelBarrierConfirmedBeatsDoneEndTurn pins the decision barrier: when
// CancelDetailed confirms this run was stopped, a Done(end_turn) that arrives
// concurrently must not turn the result into end_turn.
func TestA1CancelBarrierConfirmedBeatsDoneEndTurn(t *testing.T) {
	for i := 0; i < 10; i++ {
		m := runCancelRace(t, agenthost.CancelResult{
			Stopped: true, Running: true, Operation: agenthost.CancelOpRun, RunID: "run-1",
		})
		mustResult(t, m)
		if got := m.stopReason(t); got != StopReasonCancelled {
			t.Fatalf("iteration %d: stopReason = %q, want cancelled (confirmed cancel must win)", i, got)
		}
	}
}

// TestA1UnconfirmedCancelPreservesRealResult pins the other side: when
// CancelDetailed reports Stopped=false the run had already ended, so the real
// result (end_turn) must be preserved rather than rewritten to cancelled.
func TestA1UnconfirmedCancelPreservesRealResult(t *testing.T) {
	for i := 0; i < 10; i++ {
		m := runCancelRace(t, agenthost.CancelResult{Stopped: false})
		mustResult(t, m)
		if got := m.stopReason(t); got != StopReasonEndTurn {
			t.Fatalf("iteration %d: stopReason = %q, want end_turn (an unconfirmed cancel keeps the real result)", i, got)
		}
	}
}

// TestA1CancelOfAnotherOperationDoesNotRewriteResult pins the confirmation
// predicate: a stopped operation that is not this waiter's run (wrong
// operation or wrong run id) must not confirm the cancel.
func TestA1CancelOfAnotherOperationDoesNotRewriteResult(t *testing.T) {
	cases := []struct {
		name string
		res  agenthost.CancelResult
	}{
		{"other operation", agenthost.CancelResult{Stopped: true, Running: true, Operation: agenthost.CancelOpCompactAttempt, RunID: "run-1"}},
		{"other run", agenthost.CancelResult{Stopped: true, Running: true, Operation: agenthost.CancelOpRun, RunID: "run-other"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := runCancelRace(t, tc.res)
			mustResult(t, m)
			if got := m.stopReason(t); got != StopReasonEndTurn {
				t.Fatalf("stopReason = %q, want end_turn (only this waiter's own run confirms a cancel)", got)
			}
		})
	}
}

// TestA1PromptAfterCancelWorks pins that a cancelled session accepts a new
// prompt and completes it normally (no sticky cancel state).
func TestA1PromptAfterCancelWorks(t *testing.T) {
	host := newFakeHost()
	host.cancelDone = make(chan struct{})
	var mu sync.Mutex
	submits := 0
	host.mu.Lock()
	host.autoRun = func(h *fakeHost, runID string, _ agenthost.SubmitRequest) {
		mu.Lock()
		submits++
		n := submits
		mu.Unlock()
		if n == 1 {
			<-h.cancelDone
			h.endRun(runID, nil)
			return
		}
		h.emit(turnEndEndTurn(runID, "second"))
		h.endRun(runID, nil)
	}
	host.mu.Unlock()
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())

	first := p.callAsync2(MethodSessionPrompt, promptText(id, "one"))
	waitFor(t, "first submit", func() bool { return host.submitCount() == 1 })
	p.notify(MethodSessionCancel, map[string]any{"sessionId": id})
	mustResult(t, <-first)
	host.mu.Lock()
	firstDisplay := host.submits[0].Display
	host.mu.Unlock()
	if firstDisplay != "one" {
		t.Fatalf("first display = %q", firstDisplay)
	}

	second := p.callAsync2(MethodSessionPrompt, promptText(id, "two"))
	waitFor(t, "second submit", func() bool { return host.submitCount() == 2 })
	select {
	case m := <-second:
		mustResult(t, m)
		if got := m.stopReason(t); got != StopReasonEndTurn {
			t.Fatalf("prompt after cancel stopReason = %q, want end_turn", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("the prompt after a cancel hung")
	}
}

// TestA1DoneErrorsMapToInternal pins the Done.Err mapping (spec §3.5 step 6,
// §3.8): any host/stream error is -32603 unless a cancel was confirmed.
func TestA1DoneErrorsMapToInternal(t *testing.T) {
	t.Run("stream incomplete is internal", func(t *testing.T) {
		host := newFakeHost()
		p := startPeer(t, factoryReturning(host), nil)
		p.initialize(nil)
		id, _ := newTestSession(t, p, t.TempDir())
		ch := p.callAsync2(MethodSessionPrompt, promptText(id, "hi"))
		waitFor(t, "submit", func() bool { return host.submitCount() == 1 })
		host.emit(turnEndEndTurn("run-1", "partial"))
		host.endRun("run-1", errors.New("stream ended without a result"))
		resp := <-ch
		if got := resp.errorCode(t); got != CodeInternalError {
			t.Fatalf("Done.Err code = %d, want -32603", got)
		}
	})

	t.Run("done error with confirmed cancel is cancelled", func(t *testing.T) {
		host := newFakeHost()
		host.cancelDone = make(chan struct{})
		host.mu.Lock()
		host.autoRun = func(h *fakeHost, runID string, _ agenthost.SubmitRequest) {
			<-h.cancelDone
			h.endRun(runID, errors.New("run aborted after cancel"))
		}
		host.mu.Unlock()
		p := startPeer(t, factoryReturning(host), nil)
		p.initialize(nil)
		id, _ := newTestSession(t, p, t.TempDir())
		ch := p.callAsync2(MethodSessionPrompt, promptText(id, "hi"))
		waitFor(t, "submit", func() bool { return host.submitCount() == 1 })
		p.notify(MethodSessionCancel, map[string]any{"sessionId": id})
		resp := <-ch
		mustResult(t, resp)
		if got := resp.stopReason(t); got != StopReasonCancelled {
			t.Fatalf("stopReason = %q, want cancelled (confirmed cancel beats Done.Err)", got)
		}
	})
}

// TestA1WaitHostIdleDelayedSnapshot pins spec §3.5 step 4: the dispatcher waits
// for the host's derived idle state before submitting the next prompt (the host
// publishes an idle snapshot a beat after Done), and never submits while busy.
func TestA1WaitHostIdleDelayedSnapshot(t *testing.T) {
	host := newFakeHost()
	// No autoRun: the test drives both runs by hand.
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())

	first := p.callAsync2(MethodSessionPrompt, promptText(id, "one"))
	waitFor(t, "first submit", func() bool { return host.submitCount() == 1 })
	host.emit(turnEndEndTurn("run-1", "one"))
	// Done without publishing an idle snapshot first: the host is still busy.
	host.emit(agenthost.Done{RunID: "run-1"})
	mustResult(t, <-first)

	second := p.callAsync2(MethodSessionPrompt, promptText(id, "two"))
	time.Sleep(60 * time.Millisecond)
	if got := host.submitCount(); got != 1 {
		t.Fatalf("the second prompt was submitted while the host snapshot was still busy (%d submits)", got)
	}
	// Now publish the idle snapshot: the dispatcher must pick it up.
	host.mu.Lock()
	host.snap.Busy = false
	host.snap.Running = false
	host.mu.Unlock()
	waitFor(t, "second submit after the idle snapshot", func() bool { return host.submitCount() == 2 })
	host.emit(turnEndEndTurn(host.currentRun, "two"))
	host.mu.Lock()
	host.snap.Busy = false
	host.snap.Running = false
	host.mu.Unlock()
	host.emit(agenthost.Done{RunID: host.currentRun})
	select {
	case m := <-second:
		mustResult(t, m)
		if got := m.stopReason(t); got != StopReasonEndTurn {
			t.Fatalf("second stopReason = %q, want end_turn", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("the second prompt did not settle")
	}
}

// TestA1CancelWhileWaitingHostIdle pins the cancel branch of the idle wait: a
// waiter parked on a busy host is settled cancelled immediately and is never
// submitted, even after the host turns idle.
func TestA1CancelWhileWaitingHostIdle(t *testing.T) {
	host := newFakeHost()
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())

	first := p.callAsync2(MethodSessionPrompt, promptText(id, "one"))
	waitFor(t, "first submit", func() bool { return host.submitCount() == 1 })
	host.emit(turnEndEndTurn("run-1", "one"))
	host.emit(agenthost.Done{RunID: "run-1"}) // snapshot stays busy
	mustResult(t, <-first)

	second := p.callAsync2(MethodSessionPrompt, promptText(id, "two"))
	time.Sleep(40 * time.Millisecond)
	p.notify(MethodSessionCancel, map[string]any{"sessionId": id})
	select {
	case m := <-second:
		mustResult(t, m)
		if got := m.stopReason(t); got != StopReasonCancelled {
			t.Fatalf("parked prompt stopReason = %q, want cancelled", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("a prompt parked on the host idle wait was not settled by session/cancel")
	}
	// Even once the host is idle, the cancelled waiter must never be submitted.
	host.mu.Lock()
	host.snap.Busy = false
	host.snap.Running = false
	host.mu.Unlock()
	time.Sleep(50 * time.Millisecond)
	if got := host.submitCount(); got != 1 {
		t.Errorf("host saw %d submits, want 1 (the cancelled waiter must not be submitted)", got)
	}
}

// TestA1SubmitRefusalsMapToProtocolCodes pins the Submit error mapping (spec
// §3.5 step 4): ErrBusy → -32900, ErrClosed → -32002, anything else → -32603,
// and no refusal leaves the waiter hanging.
func TestA1SubmitRefusalsMapToProtocolCodes(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want int
	}{
		{"busy", agenthost.ErrBusy, CodeSessionBusy},
		{"closed", agenthost.ErrClosed, CodeResourceNotFound},
		{"other", errors.New("host exploded"), CodeInternalError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			host := newFakeHost()
			setSubmitErr(host, tc.err)
			p := startPeer(t, factoryReturning(host), nil)
			p.initialize(nil)
			id, _ := newTestSession(t, p, t.TempDir())
			ch := p.callAsync2(MethodSessionPrompt, promptText(id, "hi"))
			select {
			case m := <-ch:
				if got := m.errorCode(t); got != tc.want {
					t.Fatalf("code = %d, want %d (%s)", got, tc.want, m.errorMessage(t))
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("a refused Submit left the prompt hanging")
			}
			// The session is usable again once the refusal is gone.
			setSubmitErr(host, nil)
			host.mu.Lock()
			host.autoRun = func(h *fakeHost, runID string, _ agenthost.SubmitRequest) {
				h.emit(turnEndEndTurn(runID, "ok"))
				h.endRun(runID, nil)
			}
			host.mu.Unlock()
			next := p.callAsync2(MethodSessionPrompt, promptText(id, "again"))
			select {
			case m := <-next:
				mustResult(t, m)
				if got := m.stopReason(t); got != StopReasonEndTurn {
					t.Fatalf("follow-up stopReason = %q, want end_turn", got)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("the follow-up prompt hung after a refusal")
			}
		})
	}
}

// TestA1NoQueueQueuedFallbackWithdrawFailureDoesNotHang pins the SubmitQueued
// fallback when the host cannot withdraw (spec §3.5 step 4): the prompt fails
// explicitly (-32603), never waits for the host queue, and the session stays
// usable.
func TestA1NoQueueQueuedFallbackWithdrawFailureDoesNotHang(t *testing.T) {
	host := newFakeHost()
	host.forceQueue = true
	host.queueID = 42
	host.withdrawResult = false
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())
	ch := p.callAsync2(MethodSessionPrompt, promptText(id, "hi"))
	select {
	case m := <-ch:
		if got := m.errorCode(t); got != CodeInternalError {
			t.Fatalf("code = %d, want -32603", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("an unwithdrawable SubmitQueued hung the prompt")
	}
	host.mu.Lock()
	host.forceQueue = false
	host.mu.Unlock()
	// WithdrawQueued was attempted with the reported queue id.
	host.mu.Lock()
	calls := append([]uint64(nil), host.withdrawCalls...)
	host.mu.Unlock()
	if len(calls) != 1 || calls[0] != 42 {
		t.Errorf("WithdrawQueued calls = %v, want [42]", calls)
	}
	// And the session recovers: the next prompt runs.
	host.mu.Lock()
	host.autoRun = func(h *fakeHost, runID string, _ agenthost.SubmitRequest) {
		h.emit(turnEndEndTurn(runID, "ok"))
		h.endRun(runID, nil)
	}
	host.mu.Unlock()
	next := p.callAsync2(MethodSessionPrompt, promptText(id, "again"))
	select {
	case m := <-next:
		mustResult(t, m)
	case <-time.After(5 * time.Second):
		t.Fatalf("the prompt after a SubmitQueued fallback hung")
	}
}

// TestA1PromptAndCancelChurnNeverHangs runs short prompt/cancel cycles back to
// back: every prompt must settle (end_turn or cancelled) and the session must
// remain usable, with no CancelDetailed pile-up.
func TestA1PromptAndCancelChurnNeverHangs(t *testing.T) {
	host := newFakeHost()
	host.mu.Lock()
	host.autoRun = func(h *fakeHost, rid string, _ agenthost.SubmitRequest) {
		h.emit(turnEndEndTurn(rid, "ok"))
		h.endRun(rid, nil)
	}
	host.mu.Unlock()
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())

	for i := 0; i < 25; i++ {
		ch := p.callAsync2(MethodSessionPrompt, promptText(id, "round"))
		if i%2 == 0 {
			p.notify(MethodSessionCancel, map[string]any{"sessionId": id})
		}
		select {
		case m := <-ch:
			if len(m.Error) > 0 {
				t.Fatalf("round %d returned an error: %s", i, m.Error)
			}
			got := m.stopReason(t)
			if got != StopReasonEndTurn && got != StopReasonCancelled {
				t.Fatalf("round %d stopReason = %q, want end_turn or cancelled", i, got)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("round %d hung", i)
		}
	}
}
