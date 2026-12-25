package acp

// Independent post-fix verification for defect A1-TEST-D1 (same-session prompts
// must queue in read-loop arrival order, spec-acp-osc §3.5 step 2 / §4.2) and
// for the side conditions the fix must not break: ticket release on every
// failure path, narrow $/cancel_request against a prompt that is still being
// decoded, session/cancel with a prompt in flight, cross-session independence
// and id reuse after a response.
//
// Written by the independent test agent after the implementation's fix
// (the implementation's own regressions live in prompt_arrival_order_test.go).

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agenthost"
)

// a1FixDisplays returns the Display of every Submit the host has seen so far.
func a1FixDisplays(h *fakeHost) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]string, 0, len(h.submits))
	for _, s := range h.submits {
		out = append(out, s.Display)
	}
	return out
}

// a1FixGatedHost builds a fake host whose run stays in flight until a token is
// sent on the returned channel, so the prompt queued behind it can only be
// dispatched once it settles. A long safety valve keeps a mistake in a test
// from hanging the suite (the run ends on its own after 5s).
func a1FixGatedHost() (*fakeHost, chan string) {
	host := newFakeHost()
	finish := make(chan string, 32)
	host.mu.Lock()
	host.autoRun = func(h *fakeHost, runID string, _ agenthost.SubmitRequest) {
		answer := "late"
		select {
		case answer = <-finish:
		case <-time.After(5 * time.Second):
		}
		h.emit(turnEndEndTurn(runID, answer))
		h.endRun(runID, nil)
	}
	host.mu.Unlock()
	return host, finish
}

// a1FixCallID sends one request under an explicit wire id, so a test can reuse
// an id or target it with $/cancel_request.
func a1FixCallID(t *testing.T, p *testPeer, id any, method string, params any) <-chan rpcMsg {
	t.Helper()
	idRaw, err := json.Marshal(id)
	if err != nil {
		t.Fatalf("marshal id: %v", err)
	}
	key := string(idRaw)
	ch := make(chan rpcMsg, 1)
	p.mu.Lock()
	p.pending[key] = ch
	p.mu.Unlock()
	p.writeLine(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(idRaw), "method": method, "params": params})
	return ch
}

// settlePrompt waits for one prompt response and asserts it is a successful
// end_turn result.
func a1FixSettleEndTurn(t *testing.T, ch <-chan rpcMsg, what string, timeout time.Duration) {
	t.Helper()
	select {
	case m := <-ch:
		mustResult(t, m)
		if got := m.stopReason(t); got != StopReasonEndTurn {
			t.Fatalf("%s stopReason = %q, want end_turn", what, got)
		}
	case <-time.After(timeout):
		t.Fatalf("%s did not settle within %s", what, timeout)
	}
}

// TestA1FixArrivalOrderFiveMixedPayloads is the multi-request form of the
// defect test: five same-session prompts with payload sizes that alternate
// large/small must reach the host in exactly the order the connection received
// them, and one at a time.
func TestA1FixArrivalOrderFiveMixedPayloads(t *testing.T) {
	host, finish := a1FixGatedHost()
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())

	texts := []string{
		"p1 " + strings.Repeat("x", 3<<20),
		"p2",
		"p3 " + strings.Repeat("y", 2<<20),
		"p4",
		"p5",
	}
	chs := make([]<-chan rpcMsg, 0, len(texts))
	for _, text := range texts {
		chs = append(chs, p.callAsync2(MethodSessionPrompt, promptText(id, text)))
	}

	for i, text := range texts {
		waitFor(t, fmt.Sprintf("submit %d", i+1), func() bool { return host.submitCount() == i+1 })
		got := a1FixDisplays(host)
		if want := text[:2]; len(got) <= i || !strings.HasPrefix(got[i], want) {
			t.Fatalf("submit %d = %v, want the prompt that arrived %s", i+1, got, want)
		}
		// FIFO serial: nothing else may be submitted while this one is running.
		time.Sleep(25 * time.Millisecond)
		if n := host.submitCount(); n != i+1 {
			t.Fatalf("while prompt %d was running the host saw %d submits, want %d", i+1, n, i+1)
		}
		finish <- fmt.Sprintf("answer-%d", i)
		a1FixSettleEndTurn(t, chs[i], fmt.Sprintf("prompt %d", i+1), 15*time.Second)
	}
}

// TestA1FixArrivalSurvivesMalformedPromptInTheMiddle pins the release side of
// the arrival bookkeeping end to end: a session/prompt whose body fails to
// decode is announced on the read loop (its sessionId is a valid one) and its
// handler must release the ticket, or the prompt queued behind it would never
// be dispatched.
func TestA1FixArrivalSurvivesMalformedPromptInTheMiddle(t *testing.T) {
	host, finish := a1FixGatedHost()
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())

	first := p.callAsync2(MethodSessionPrompt, promptText(id, "first "+strings.Repeat("x", 3<<20)))
	_, badCh := p.callAsync(MethodSessionPrompt, map[string]any{"sessionId": id, "prompt": "not-an-array"})
	second := p.callAsync2(MethodSessionPrompt, promptText(id, "second"))

	select {
	case m := <-badCh:
		if len(m.Error) == 0 {
			t.Fatalf("a malformed prompt body was accepted: %s", m.Result)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("the malformed prompt never answered")
	}

	waitFor(t, "the first submit", func() bool { return host.submitCount() >= 1 })
	if got := a1FixDisplays(host); !strings.HasPrefix(got[0], "first") {
		t.Fatalf("first submit = %q, want the arrival-first prompt", got[0])
	}
	time.Sleep(50 * time.Millisecond)
	if n := host.submitCount(); n != 1 {
		t.Fatalf("host saw %d submits, want 1: the malformed prompt must never reach it", n)
	}

	finish <- "a"
	a1FixSettleEndTurn(t, first, "the first prompt", 15*time.Second)

	// The prompt that arrived after the malformed one must now be dispatched:
	// the ticket the malformed request held has to have been released.
	waitFor(t, "the prompt queued behind the malformed one", func() bool { return host.submitCount() == 2 })
	if got := a1FixDisplays(host); !strings.HasPrefix(got[1], "second") {
		t.Fatalf("second submit = %q, want the prompt that arrived after the malformed one", got[1])
	}
	finish <- "b"
	a1FixSettleEndTurn(t, second, "the second prompt", 15*time.Second)
}

// TestA1FixUnusableSessionPromptsDoNotWedge pins that prompts which name an
// unknown or syntactically invalid session (each carrying a large body) leave
// nothing behind: a later prompt on the healthy session still runs.
func TestA1FixUnusableSessionPromptsDoNotWedge(t *testing.T) {
	host, finish := a1FixGatedHost()
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())

	body := strings.Repeat("z", 1<<20)
	var unknownChs []<-chan rpcMsg
	for i := 0; i < 4; i++ {
		unknownID := fmt.Sprintf("20260101-000000-000000-unknown%d", i)
		unknownChs = append(unknownChs, p.callAsync2(MethodSessionPrompt, promptText(unknownID, body)))
	}
	// Invalid id syntax (a path-traversal shape ValidateID rejects).
	badSyntax := p.callAsync2(MethodSessionPrompt, promptText("..", body))

	for i, ch := range unknownChs {
		select {
		case m := <-ch:
			mustErrorCode(t, m, CodeResourceNotFound)
		case <-time.After(10 * time.Second):
			t.Fatalf("unknown-session prompt %d never answered", i)
		}
	}
	select {
	case m := <-badSyntax:
		mustErrorCode(t, m, CodeInvalidParams)
	case <-time.After(10 * time.Second):
		t.Fatalf("the invalid-session prompt never answered")
	}
	if n := host.submitCount(); n != 0 {
		t.Fatalf("host saw %d submits for prompts that cannot run, want 0", n)
	}

	ch := p.callAsync2(MethodSessionPrompt, promptText(id, "healthy"))
	waitFor(t, "the healthy prompt", func() bool { return host.submitCount() == 1 })
	finish <- "ok"
	a1FixSettleEndTurn(t, ch, "the healthy prompt", 15*time.Second)
}

// TestA1FixCancelRequestWhileDecoding pins the narrow $/cancel_request against
// a prompt whose body is still being decoded: it is cancelled without reaching
// the host, and the session keeps working afterwards.
func TestA1FixCancelRequestWhileDecoding(t *testing.T) {
	host, finish := a1FixGatedHost()
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())

	// 16 MiB body: its decode takes far longer than reading the one-line cancel
	// that follows it on the same connection.
	bigID, bigCh := p.callAsync(MethodSessionPrompt, promptText(id, "big "+strings.Repeat("x", 16<<20)))
	p.notify(MethodCancelRequest, map[string]any{"requestId": json.RawMessage(bigID)})

	select {
	case m := <-bigCh:
		mustResult(t, m)
		if got := m.stopReason(t); got != StopReasonCancelled {
			t.Fatalf("stopReason = %q, want cancelled", got)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("the cancelled prompt never settled")
	}
	for _, d := range a1FixDisplays(host) {
		if strings.HasPrefix(d, "big") {
			t.Errorf("the cancelled prompt reached the host (display %q); $/cancel_request must stop it before submit", d)
		}
	}

	// The session is still usable after the cancelled arrival.
	ch := p.callAsync2(MethodSessionPrompt, promptText(id, "after"))
	waitFor(t, "the follow-up submit", func() bool { return host.submitCount() >= 1 })
	finish <- "ok"
	a1FixSettleEndTurn(t, ch, "the follow-up prompt", 15*time.Second)
}

// TestA1FixSessionCancelWithDecodingPrompt pins session/cancel while an earlier
// prompt is still being decoded: an accepted prompt that arrived before the
// cancel is cancelled even though its waiter never reached the queue, the
// prompt queued behind it is cancelled too, neither is dispatched, and a prompt
// sent after the cancel runs normally.
func TestA1FixSessionCancelWithDecodingPrompt(t *testing.T) {
	host, finish := a1FixGatedHost()
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())

	big := p.callAsync2(MethodSessionPrompt, promptText(id, "biggest "+strings.Repeat("x", 16<<20)))
	small := p.callAsync2(MethodSessionPrompt, promptText(id, "small"))
	p.notify(MethodSessionCancel, map[string]any{"sessionId": id})

	for name, ch := range map[string]<-chan rpcMsg{"the decoding prompt": big, "the queued prompt": small} {
		select {
		case m := <-ch:
			mustResult(t, m)
			if got := m.stopReason(t); got != StopReasonCancelled {
				t.Fatalf("%s stopReason = %q, want cancelled", name, got)
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("%s never settled after session/cancel", name)
		}
	}
	for _, d := range a1FixDisplays(host) {
		if strings.HasPrefix(d, "small") {
			t.Errorf("the queued prompt reached the host (display %q) despite session/cancel", d)
		}
	}

	// A prompt sent after the cancel is unaffected.
	ch := p.callAsync2(MethodSessionPrompt, promptText(id, "fresh"))
	waitFor(t, "the fresh submit", func() bool { return host.submitCount() >= 1 })
	finish <- "ok"
	a1FixSettleEndTurn(t, ch, "the prompt sent after the cancel", 15*time.Second)
}

// TestA1FixInterleavedNonPromptRequestsKeepOrder pins that other requests
// between two prompts neither shift their tickets nor block the queue: the
// arrival-first prompt is still dispatched first, and the prompt behind it runs
// as soon as it settles.
func TestA1FixInterleavedNonPromptRequestsKeepOrder(t *testing.T) {
	host, finish := a1FixGatedHost()
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())

	first := p.callAsync2(MethodSessionPrompt, promptText(id, "alpha "+strings.Repeat("x", 3<<20)))
	modeChs := make([]<-chan rpcMsg, 0, 20)
	for i := 0; i < 20; i++ {
		mode := ModePlan
		if i%2 == 1 {
			mode = ModeDefault
		}
		modeChs = append(modeChs, p.callAsync2(MethodSessionSetMode, map[string]any{"sessionId": id, "modeId": mode}))
	}
	second := p.callAsync2(MethodSessionPrompt, promptText(id, "beta"))

	waitFor(t, "the first submit", func() bool { return host.submitCount() >= 1 })
	if got := a1FixDisplays(host); !strings.HasPrefix(got[0], "alpha") {
		t.Fatalf("first submit = %q, want the arrival-first prompt", got[0])
	}
	time.Sleep(50 * time.Millisecond)
	if n := host.submitCount(); n != 1 {
		t.Fatalf("host saw %d submits while the first prompt was running, want 1", n)
	}
	finish <- "a"
	a1FixSettleEndTurn(t, first, "the first prompt", 15*time.Second)

	waitFor(t, "the second submit", func() bool { return host.submitCount() == 2 })
	if got := a1FixDisplays(host); !strings.HasPrefix(got[1], "beta") {
		t.Fatalf("second submit = %q, want the prompt queued behind the interleaved requests", got[1])
	}
	finish <- "b"
	a1FixSettleEndTurn(t, second, "the second prompt", 15*time.Second)

	for i, ch := range modeChs {
		select {
		case m := <-ch:
			mustResult(t, m)
		case <-time.After(10 * time.Second):
			t.Fatalf("set_mode %d never answered", i)
		}
	}
}

// TestA1FixArrivalOrderIsPerSession pins that the arrival gate is per session: a
// prompt for session B is dispatched and settles while session A's prompt is
// still in flight (and, in the other direction, A's big body never holds B
// back).
func TestA1FixArrivalOrderIsPerSession(t *testing.T) {
	var mu sync.Mutex
	hosts := map[string]*fakeHost{}
	factory := factoryFunc(func(_ context.Context, req HostRequest) (agenthost.Host, error) {
		h := newFakeHost()
		mu.Lock()
		hosts[req.SessionID] = h
		mu.Unlock()
		return h, nil
	})
	p := startPeer(t, factory, nil)
	p.initialize(nil)
	idA, _ := newTestSession(t, p, t.TempDir())
	idB, _ := newTestSession(t, p, t.TempDir())

	mu.Lock()
	hostA, hostB := hosts[idA], hosts[idB]
	mu.Unlock()
	if hostA == nil || hostB == nil || hostA == hostB {
		t.Fatalf("the factory did not produce two distinct hosts (%p, %p)", hostA, hostB)
	}
	// Session A's prompt is held in flight; session B's must still complete.
	hostA.mu.Lock()
	hostA.autoRun = func(h *fakeHost, runID string, _ agenthost.SubmitRequest) {
		<-h.cancelDone // only a cancel/close ends it: the run stays in flight
		h.emit(turnEndEndTurn(runID, "a-done"))
		h.endRun(runID, nil)
	}
	hostA.cancelDone = make(chan struct{})
	hostA.mu.Unlock()
	hostB.mu.Lock()
	hostB.autoRun = func(h *fakeHost, runID string, _ agenthost.SubmitRequest) {
		h.emit(turnEndEndTurn(runID, "b-done"))
		h.endRun(runID, nil)
	}
	hostB.mu.Unlock()

	chA := p.callAsync2(MethodSessionPrompt, promptText(idA, "a "+strings.Repeat("x", 4<<20)))
	waitFor(t, "session A's submit", func() bool { return hostA.submitCount() == 1 })

	chB := p.callAsync2(MethodSessionPrompt, promptText(idB, "b"))
	a1FixSettleEndTurn(t, chB, "session B's prompt", 15*time.Second)
	if n := hostA.submitCount(); n != 1 {
		t.Fatalf("session A saw %d submits, want 1 (still in flight)", n)
	}

	// End session A's run by cancelling the session.
	p.notify(MethodSessionCancel, map[string]any{"sessionId": idA})
	select {
	case m := <-chA:
		mustResult(t, m)
		if got := m.stopReason(t); got != StopReasonCancelled {
			t.Fatalf("session A's cancelled prompt stopReason = %q, want cancelled", got)
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("session A's prompt never settled after the cancel")
	}
}

// TestA1FixPromptIDReuseAfterResponse pins that reusing a prompt's wire id once
// its response has been written stays legal and still orders correctly: the id
// is a fresh arrival with a higher ticket.
func TestA1FixPromptIDReuseAfterResponse(t *testing.T) {
	host, finish := a1FixGatedHost()
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())

	const wireID = 4242
	first := a1FixCallID(t, p, wireID, MethodSessionPrompt, promptText(id, "one"))
	waitFor(t, "the first submit", func() bool { return host.submitCount() == 1 })
	finish <- "a"
	a1FixSettleEndTurn(t, first, "the first prompt", 15*time.Second)

	// Same id again, after the response went out.
	second := a1FixCallID(t, p, wireID, MethodSessionPrompt, promptText(id, "two"))
	waitFor(t, "the reused-id submit", func() bool { return host.submitCount() == 2 })
	if got := a1FixDisplays(host); !strings.HasPrefix(got[1], "two") {
		t.Fatalf("second submit = %q, want the reused-id prompt", got[1])
	}
	finish <- "b"
	a1FixSettleEndTurn(t, second, "the reused-id prompt", 15*time.Second)
}
