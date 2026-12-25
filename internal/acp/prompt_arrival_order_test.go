package acp

// Regression tests for defect A1-TEST-D1 (same-session prompts must queue in
// read-loop arrival order, spec-acp-osc §3.5 step 2 / §4.2): the arrival ticket
// is announced on the read loop before the handler goroutine starts, so a
// prompt whose body takes far longer to decode cannot be overtaken by a later,
// smaller one. They also pin the two side conditions the mechanism must not
// break: a request that fails before it reaches the queue must not hold the
// queue up, and session/cancel must still cancel exactly the prompts that
// arrived before it.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
)

// arrivalTurnEnd builds a plain end_turn TurnEnd frame.
func arrivalTurnEnd(runID, text string) agenthost.TurnEnd {
	return agenthost.TurnEnd{
		RunID: runID,
		Message: agentcore.AssistantMessage{
			RoleField:  "assistant",
			Content:    agentcore.ContentList{agentcore.NewTextContent(text)},
			StopReason: agentcore.StopReasonEndTurn,
		},
	}
}

// hostDisplays returns the Display of every Submit the host has seen so far.
func hostDisplays(h *fakeHost) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]string, 0, len(h.submits))
	for _, s := range h.submits {
		d := s.Display
		if len(d) > 24 {
			d = d[:24] + "..."
		}
		out = append(out, d)
	}
	return out
}

// startRunHost builds a fake host whose run stays running until the test
// releases it with finish <- <name>.
func startRunHost() (*fakeHost, chan string) {
	host := newFakeHost()
	finish := make(chan string, 8)
	host.mu.Lock()
	host.autoRun = func(h *fakeHost, runID string, _ agenthost.SubmitRequest) {
		<-finish
		h.emit(arrivalTurnEnd(runID, "ok"))
		h.endRun(runID, nil)
	}
	host.mu.Unlock()
	return host, finish
}

// TestPromptFIFOArrivalOrderBothDirections pins the arrival rule in both
// directions: the prompt the connection received first is the prompt dispatched
// first, whether its body is the larger one or the smaller one.
func TestPromptFIFOArrivalOrderBothDirections(t *testing.T) {
	cases := []struct {
		name   string
		first  string
		second string
	}{
		{"large then small", "first " + strings.Repeat("x", 4<<20), "second"},
		{"small then large", "first", "second " + strings.Repeat("x", 4<<20)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			host, finish := startRunHost()
			p := startPeer(t, factoryReturning(host), nil)
			p.initialize(nil)
			id, _ := newTestSession(t, p, t.TempDir())

			ch1 := p.callAsync2(MethodSessionPrompt, promptText(id, tc.first))
			ch2 := p.callAsync2(MethodSessionPrompt, promptText(id, tc.second))

			waitFor(t, "the first submit", func() bool { return host.submitCount() >= 1 })
			if got := hostDisplays(host); len(got) == 0 || !strings.HasPrefix(got[0], "first") {
				t.Fatalf("host submit order = %v, want the arrival-first prompt first", got)
			}
			// The second prompt stays queued until the first one settles.
			time.Sleep(50 * time.Millisecond)
			if got := host.submitCount(); got != 1 {
				t.Fatalf("host saw %d submits while the first prompt was still running, want 1", got)
			}

			finish <- "first"
			select {
			case m := <-ch1:
				mustResult(t, m)
			case <-time.After(5 * time.Second):
				t.Fatalf("the arrival-first prompt did not settle")
			}
			waitFor(t, "the second submit", func() bool { return host.submitCount() == 2 })
			if got := hostDisplays(host); !strings.HasPrefix(got[1], "second") {
				t.Fatalf("second submit = %v, want the arrival-second prompt", got)
			}
			finish <- "second"
			select {
			case m := <-ch2:
				mustResult(t, m)
			case <-time.After(5 * time.Second):
				t.Fatalf("the arrival-second prompt did not settle")
			}
		})
	}
}

// TestPromptArrivalOfFailedRequestDoesNotBlock pins the release side of the
// arrival bookkeeping: a session/prompt that fails before its waiter reaches
// the queue (malformed body, unknown session, closed session) must not hold a
// later prompt of the same session back.
func TestPromptArrivalOfFailedRequestDoesNotBlock(t *testing.T) {
	t.Run("malformed prompt body", func(t *testing.T) {
		host, finish := startRunHost()
		p := startPeer(t, factoryReturning(host), nil)
		p.initialize(nil)
		id, _ := newTestSession(t, p, t.TempDir())

		// Bad body for a live session: its sessionId is readable, so the read
		// loop announced its ticket, and its handler fails on the prompt field.
		badCh := p.callAsync2(MethodSessionPrompt, map[string]any{
			"sessionId": id,
			"prompt":    "not-an-array",
		})
		goodCh := p.callAsync2(MethodSessionPrompt, promptText(id, "good"))

		select {
		case m := <-badCh:
			mustErrorCode(t, m, CodeInvalidParams)
		case <-time.After(5 * time.Second):
			t.Fatalf("the malformed prompt did not answer")
		}
		waitFor(t, "the good prompt to be submitted", func() bool { return host.submitCount() >= 1 })
		time.Sleep(30 * time.Millisecond)
		if got := hostDisplays(host); len(got) != 1 || !strings.HasPrefix(got[0], "good") {
			t.Fatalf("host submits = %v, want only the good prompt", got)
		}
		finish <- "good"
		select {
		case m := <-goodCh:
			mustResult(t, m)
		case <-time.After(5 * time.Second):
			t.Fatalf("the good prompt never settled (a failed arrival blocked the queue)")
		}
	})

	t.Run("unknown and closed session ids", func(t *testing.T) {
		host, finish := startRunHost()
		p := startPeer(t, factoryReturning(host), nil)
		p.initialize(nil)
		id, _ := newTestSession(t, p, t.TempDir())

		// A prompt for a session that does not exist, then one for a live
		// session: the failure must not delay the live prompt.
		unknown := p.callAsync2(MethodSessionPrompt, promptText("20260101-000000-000000-ffffffff", "nobody"))
		good := p.callAsync2(MethodSessionPrompt, promptText(id, "good"))
		select {
		case m := <-unknown:
			mustErrorCode(t, m, CodeResourceNotFound)
		case <-time.After(5 * time.Second):
			t.Fatalf("the unknown-session prompt did not answer")
		}
		waitFor(t, "the live prompt", func() bool { return host.submitCount() >= 1 })
		finish <- "good"
		select {
		case m := <-good:
			mustResult(t, m)
		case <-time.After(5 * time.Second):
			t.Fatalf("the live prompt never settled")
		}
	})
}

// TestPromptArrivalOrderWithSessionCancel pins that the queue the cancel sweeps
// is the arrival-ordered queue: prompts that arrived before the cancel are all
// cancelled, none of them reaches the host out of order, and a prompt sent
// afterwards runs normally.
func TestPromptArrivalOrderWithSessionCancel(t *testing.T) {
	host, finish := startRunHost()
	host.cancelDone = make(chan struct{})
	host.mu.Lock()
	host.autoRun = func(h *fakeHost, runID string, req agenthost.SubmitRequest) {
		if strings.HasPrefix(req.Display, "one") {
			<-h.cancelDone // the first run ends only when the cancel confirms it
			h.endRun(runID, nil)
			return
		}
		h.emit(arrivalTurnEnd(runID, "ok"))
		h.endRun(runID, nil)
	}
	host.mu.Unlock()

	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())

	one := p.callAsync2(MethodSessionPrompt, promptText(id, "one"))
	waitFor(t, "the first submit", func() bool { return host.submitCount() == 1 })

	// Two more prompts arrive in order: the big one first, then the small one.
	two := p.callAsync2(MethodSessionPrompt, promptText(id, "two "+strings.Repeat("y", 4<<20)))
	three := p.callAsync2(MethodSessionPrompt, promptText(id, "three"))
	time.Sleep(30 * time.Millisecond)

	p.notify(MethodSessionCancel, map[string]any{"sessionId": id})

	for i, ch := range []<-chan rpcMsg{one, two, three} {
		select {
		case m := <-ch:
			mustResult(t, m)
			if got := m.stopReason(t); got != StopReasonCancelled {
				t.Errorf("prompt %d stopReason = %q, want cancelled", i+1, got)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("prompt %d did not settle after session/cancel", i+1)
		}
	}
	// The queued prompts were cancelled, never submitted: the host saw exactly
	// the one run that was already active.
	if got := hostDisplays(host); len(got) != 1 || !strings.HasPrefix(got[0], "one") {
		t.Fatalf("host submits = %v, want only the first prompt", got)
	}
	// The session stays usable: a prompt sent after the cancel runs.
	after := p.callAsync2(MethodSessionPrompt, promptText(id, "four"))
	waitFor(t, "the post-cancel submit", func() bool { return host.submitCount() == 2 })
	select {
	case m := <-after:
		mustResult(t, m)
		if got := m.stopReason(t); got != StopReasonEndTurn {
			t.Errorf("post-cancel prompt stopReason = %q, want end_turn", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("the post-cancel prompt did not settle")
	}
	_ = finish
}

// TestCancelRequestTargetsPromptStillDecoding pins the narrow $/cancel_request
// (spec §3.5) against a waiter whose body is still being decoded: it is
// cancelled without ever reaching the host, and the prompt queued behind it is
// dispatched normally once the running prompt settles.
func TestCancelRequestTargetsPromptStillDecoding(t *testing.T) {
	host, finish := startRunHost()
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())

	first := p.callAsync2(MethodSessionPrompt, promptText(id, "first"))
	waitFor(t, "the first submit", func() bool { return host.submitCount() == 1 })

	bigID, bigCh := p.callAsync(MethodSessionPrompt, promptText(id, "big "+strings.Repeat("z", 4<<20)))
	smallCh := p.callAsync2(MethodSessionPrompt, promptText(id, "small"))

	// Cancel the big prompt by its request id while its body is still decoding.
	p.notify(MethodCancelRequest, map[string]any{"requestId": json.RawMessage(bigID)})
	select {
	case m := <-bigCh:
		mustResult(t, m)
		if got := m.stopReason(t); got != StopReasonCancelled {
			t.Fatalf("cancelled prompt stopReason = %q, want cancelled", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("the cancelled prompt did not settle")
	}

	finish <- "first"
	select {
	case m := <-first:
		mustResult(t, m)
	case <-time.After(5 * time.Second):
		t.Fatalf("the first prompt did not settle")
	}
	// The small prompt, queued behind the cancelled one, must still run.
	waitFor(t, "the small submit", func() bool { return host.submitCount() == 2 })
	finish <- "small"
	select {
	case m := <-smallCh:
		mustResult(t, m)
		if got := m.stopReason(t); got != StopReasonEndTurn {
			t.Fatalf("small prompt stopReason = %q, want end_turn", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("the small prompt did not settle")
	}
	if got := hostDisplays(host); len(got) != 2 || strings.HasPrefix(got[1], "big") {
		t.Fatalf("host submits = %v, want the cancelled prompt never submitted", got)
	}
}

// TestPromptArrivalIsPerSession pins that arrival ordering never blocks another
// session: a prompt for session B is dispatched while session A's big prompt is
// still being decoded.
func TestPromptArrivalIsPerSession(t *testing.T) {
	hostA, finishA := startRunHost()
	hostB, finishB := startRunHost()
	hosts := []*fakeHost{hostA, hostB}
	var next int
	factory := factoryFunc(func(context.Context, HostRequest) (agenthost.Host, error) {
		h := hosts[next]
		next++
		return h, nil
	})
	p := startPeer(t, factory, nil)
	p.initialize(nil)
	idA, _ := newTestSession(t, p, t.TempDir())
	idB, _ := newTestSession(t, p, t.TempDir())

	bigA := p.callAsync2(MethodSessionPrompt, promptText(idA, "A "+strings.Repeat("x", 4<<20)))
	smallB := p.callAsync2(MethodSessionPrompt, promptText(idB, "B"))

	waitFor(t, "session B's submit", func() bool { return hostB.submitCount() >= 1 })
	finishB <- "B"
	select {
	case m := <-smallB:
		mustResult(t, m)
	case <-time.After(5 * time.Second):
		t.Fatalf("session B's prompt was blocked behind session A's arrival")
	}
	waitFor(t, "session A's submit", func() bool { return hostA.submitCount() >= 1 })
	finishA <- "A"
	select {
	case m := <-bigA:
		mustResult(t, m)
	case <-time.After(5 * time.Second):
		t.Fatalf("session A's prompt did not settle")
	}
}
