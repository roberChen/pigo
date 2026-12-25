package acp

// This file implements independent adversarial tests for the event pump, the
// translation rules, the permission adapter's concurrency and the close /
// shutdown paths (spec-acp-osc §3.6, §3.8, §3.9, §3.10, §4.2, §4.3).

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
)

// ---------------------------------------------------------------------------
// pump translation
// ---------------------------------------------------------------------------

// TestA1TurnCatchUpThinkingAndMultiTurnMessageIDs pins the streaming cursors
// (spec §3.6): cumulative thinking only sends the new suffix, TurnEnd catches up
// text and thinking the stream missed, and each TurnEnd advances the message id.
func TestA1TurnCatchUpThinkingAndMultiTurnMessageIDs(t *testing.T) {
	host := newFakeHost()
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())

	ch := p.callAsync2(MethodSessionPrompt, promptText(id, "hi"))
	waitFor(t, "submit", func() bool { return host.submitCount() == 1 })

	// Turn 1: cumulative thinking extends twice, then a repeated value sends
	// nothing; the streamed text is shorter than the final message.
	host.emit(agenthost.ThinkingDelta{RunID: "run-1", Text: "a"})
	host.emit(agenthost.ThinkingDelta{RunID: "run-1", Text: "ab"})
	host.emit(agenthost.ThinkingDelta{RunID: "run-1", Text: "ab"})
	host.emit(agenthost.TextDelta{RunID: "run-1", Delta: "hel"})
	host.emit(agenthost.TurnEnd{
		RunID: "run-1",
		Message: agentcore.AssistantMessage{
			Content: agentcore.ContentList{
				agentcore.NewTextContent("hello"),
				agentcore.NewThinkingContent("abcd"),
			},
			StopReason: agentcore.StopReasonToolUse,
		},
	})
	// Turn 2 in the same run: a fresh cursor and a fresh message id.
	host.emit(agenthost.TextDelta{RunID: "run-1", Delta: "second"})
	host.emit(agenthost.TurnEnd{
		RunID:   "run-1",
		Message: agentcore.AssistantMessage{Content: agentcore.ContentList{agentcore.NewTextContent("second")}, StopReason: agentcore.StopReasonEndTurn},
	})
	host.endRun("run-1", nil)
	mustResult(t, <-ch)

	type chunk struct {
		kind string
		text string
		id   string
	}
	var got []chunk
	for {
		upd, ok := nextUpdateWithin(p, 80*time.Millisecond)
		if !ok {
			break
		}
		kind, _ := upd["sessionUpdate"].(string)
		text := ""
		if content, ok := upd["content"].(map[string]any); ok {
			text, _ = content["text"].(string)
		}
		mid, _ := upd["messageId"].(string)
		got = append(got, chunk{kind: kind, text: text, id: mid})
	}
	// Expected: thought "a", "b"; (repeat sends nothing); text "hel"; TurnEnd
	// catch-up text "lo" and thinking "cd"; turn 2 text "second".
	want := []chunk{
		{UpdateAgentThoughtChunk, "a", ""},
		{UpdateAgentThoughtChunk, "b", ""},
		{UpdateAgentMessageChunk, "hel", ""},
		{UpdateAgentMessageChunk, "lo", ""},
		{UpdateAgentThoughtChunk, "cd", ""},
		{UpdateAgentMessageChunk, "second", ""},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d chunks %+v, want %d %+v", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i].kind != want[i].kind || got[i].text != want[i].text {
			t.Errorf("chunk %d = %s %q, want %s %q", i, got[i].kind, got[i].text, want[i].kind, want[i].text)
		}
		if got[i].id == "" {
			t.Errorf("chunk %d has no messageId", i)
		}
	}
	if got[0].id != got[1].id || got[0].id != got[2].id || got[0].id != got[3].id || got[0].id != got[4].id {
		t.Errorf("turn 1 chunks must share one messageId, got %q %q %q %q %q", got[0].id, got[1].id, got[2].id, got[3].id, got[4].id)
	}
	if got[5].id == got[0].id {
		t.Errorf("turn 2 reused turn 1's messageId %q", got[5].id)
	}
}

// nextUpdateWithin returns the next session/update within timeout, or ok=false.
func nextUpdateWithin(p *testPeer, timeout time.Duration) (map[string]any, bool) {
	m, ok := p.nextNote(timeout)
	if !ok {
		return nil, false
	}
	if m.Method != MethodSessionUpdate {
		return nil, false
	}
	var params struct {
		Update map[string]any `json:"update"`
	}
	if err := json.Unmarshal(m.Params, &params); err != nil {
		return nil, false
	}
	return params.Update, true
}

// nextSessionUpdate waits for the next session/update, skipping the
// $/cancel_request notifications a cancel sweep may interleave.
func nextSessionUpdate(t *testing.T, p *testPeer, timeout time.Duration) map[string]any {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		m, ok := p.nextNote(time.Until(deadline))
		if !ok {
			t.Fatalf("timed out waiting for a session/update notification")
		}
		if m.Method == MethodCancelRequest {
			continue
		}
		if m.Method != MethodSessionUpdate {
			t.Fatalf("unexpected notification %q: %s", m.Method, m.Params)
		}
		var params struct {
			Update map[string]any `json:"update"`
		}
		if err := json.Unmarshal(m.Params, &params); err != nil {
			t.Fatalf("bad session/update params: %v", err)
		}
		return params.Update
	}
	t.Fatalf("timed out waiting for a session/update notification")
	return nil
}

// TestA1ToolCardStateMachine pins the card idempotence rules (spec §3.6):
// duplicate ToolStart/ToolEnd never re-announce a tool_call, a ToolEnd without a
// ToolStart still opens a card, and a TurnEnd result for a card created by a
// permission request patches it instead of announcing a second card.
func TestA1ToolCardStateMachine(t *testing.T) {
	host := newFakeHost()
	factory, reqs := captureHostRequest(t, host)
	p := startPeer(t, factory, nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())
	req := <-reqs

	ch := p.callAsync2(MethodSessionPrompt, promptText(id, "tools"))
	waitFor(t, "submit", func() bool { return host.submitCount() == 1 })

	// Duplicate ToolStart for one id: announce once, then patch.
	host.emit(agenthost.ToolStart{RunID: "run-1", ID: "call-dup", Name: "read", Input: map[string]any{"path": "a.go"}})
	host.emit(agenthost.ToolStart{RunID: "run-1", ID: "call-dup", Name: "read", Input: map[string]any{"path": "a.go"}})
	host.emit(agenthost.ToolEnd{RunID: "run-1", ID: "call-dup", OK: true, Result: "package a"})
	host.emit(agenthost.ToolEnd{RunID: "run-1", ID: "call-dup", OK: false, Result: "late duplicate"})

	// A ToolEnd with no ToolStart still opens a card with its result.
	host.emit(agenthost.ToolEnd{RunID: "run-1", ID: "call-orphan-end", OK: false, Result: "boom"})

	// A permission card is pending, then the policy result arrives in
	// TurnEnd.Results: it must patch that card, not announce a second one.
	permErr := make(chan error, 1)
	go func() {
		_, err := req.Approver.ApproveTool(context.Background(), agenthost.PermissionRequest{
			CallID: "call-perm", ToolName: "write", InputPreview: "write a.go",
		})
		permErr <- err
	}()
	pendingCard := p.nextUpdate() // the pending card for call-perm
	permReq := p.nextServerRequest()
	p.respond(permReq.ID, map[string]any{"outcome": map[string]any{"outcome": OutcomeSelected, "optionId": OptionIDRejectOnce}})
	if err := <-permErr; err != nil {
		t.Fatalf("reject_once must return a decision, not an error: %v", err)
	}

	host.emit(agenthost.TurnEnd{
		RunID:   "run-1",
		Message: agentcore.AssistantMessage{Content: agentcore.ContentList{agentcore.NewTextContent("done")}, StopReason: agentcore.StopReasonEndTurn},
		Results: []agentcore.ToolResultMessage{{
			ToolCallID: "call-perm",
			ToolName:   "write",
			IsError:    true,
			Content:    agentcore.ContentList{agentcore.NewTextContent("tool call blocked: permission denied")},
		}},
	})
	host.endRun("run-1", nil)
	mustResult(t, <-ch)

	type upd struct {
		kind       string
		callID     string
		status     string
		hasContent bool
	}
	var got []upd
	got = append(got, upd{
		kind:   fmt.Sprint(pendingCard["sessionUpdate"]),
		callID: fmt.Sprint(pendingCard["toolCallId"]),
		status: fmt.Sprint(pendingCard["status"]),
	})
	for {
		u, ok := nextUpdateWithin(p, 80*time.Millisecond)
		if !ok {
			break
		}
		kind, _ := u["sessionUpdate"].(string)
		cid, _ := u["toolCallId"].(string)
		status, _ := u["status"].(string)
		_, hc := u["content"]
		got = append(got, upd{kind: kind, callID: cid, status: status, hasContent: hc})
	}

	counts := map[string]int{}
	for _, u := range got {
		if u.kind == UpdateToolCall {
			counts[u.callID]++
		}
	}
	for _, cid := range []string{"call-dup", "call-orphan-end", "call-perm"} {
		if counts[cid] != 1 {
			t.Errorf("tool_call announcements for %s = %d (updates: %+v), want exactly 1", cid, counts[cid], got)
		}
	}
	// call-dup must end completed (the duplicate failed ToolEnd is ignored). A
	// card opened by its final update (no separate ToolStart) takes its status
	// from the tool_call announcement unless a later update supersedes it.
	finalStatus := map[string]string{}
	for _, u := range got {
		if u.kind == UpdateToolCall {
			if _, seen := finalStatus[u.callID]; !seen {
				finalStatus[u.callID] = u.status
			}
			if u.status == ToolStatusCompleted || u.status == ToolStatusFailed {
				finalStatus[u.callID] = u.status
			}
		}
		if u.kind == UpdateToolCallUpdate {
			finalStatus[u.callID] = u.status
		}
	}
	if finalStatus["call-dup"] != ToolStatusCompleted {
		t.Errorf("call-dup final status = %q, want completed (duplicate ToolEnd ignored)", finalStatus["call-dup"])
	}
	if finalStatus["call-orphan-end"] != ToolStatusFailed {
		t.Errorf("call-orphan-end final status = %q, want failed", finalStatus["call-orphan-end"])
	}
	// call-perm was announced once by the permission card; its TurnEnd result
	// must be a tool_call_update failed.
	if finalStatus["call-perm"] != ToolStatusFailed {
		t.Errorf("call-perm final status = %q, want failed", finalStatus["call-perm"])
	}
}

// TestA1NoticeTitleFallback pins the notice schema minimum (spec §3.6): a notice
// whose text is empty after folding still sends a non-empty title.
func TestA1NoticeTitleFallback(t *testing.T) {
	host := newFakeHost()
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(map[string]any{"session": map[string]any{"notices": map[string]any{}}})
	id, _ := newTestSession(t, p, t.TempDir())

	ch := p.callAsync2(MethodSessionPrompt, promptText(id, "hi"))
	waitFor(t, "submit", func() bool { return host.submitCount() == 1 })
	host.emit(agenthost.Notice{Text: " \n\t "})
	host.emit(agenthost.TurnEnd{RunID: "run-1", Message: agentcore.AssistantMessage{StopReason: agentcore.StopReasonEndTurn}})
	host.endRun("run-1", nil)
	mustResult(t, <-ch)

	var notice map[string]any
	for {
		u, ok := nextUpdateWithin(p, 80*time.Millisecond)
		if !ok {
			break
		}
		if u["sessionUpdate"] == UpdateNotice {
			notice = u
		}
	}
	if notice == nil {
		t.Fatalf("no notice update was sent")
	}
	if title, _ := notice["title"].(string); strings.TrimSpace(title) == "" {
		t.Errorf("notice title = %q, want a non-empty fallback (schema minLength 1)", title)
	}
	if notice["severity"] != NoticeSeverityWarning {
		t.Errorf("notice severity = %v, want %q", notice["severity"], NoticeSeverityWarning)
	}
}

// ---------------------------------------------------------------------------
// permission concurrency
// ---------------------------------------------------------------------------

// TestA1ParallelPermissionRequestsAreSerialized pins spec §4.3: two parallel
// tool calls entering the permission gate produce one request at a time — the
// second is only sent after the first is answered.
func TestA1ParallelPermissionRequestsAreSerialized(t *testing.T) {
	host := newFakeHost()
	factory, reqs := captureHostRequest(t, host)
	p := startPeer(t, factory, nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())
	req := <-reqs

	type res struct {
		dec agenthost.PermissionDecision
		err error
	}
	results := make(chan res, 2)
	collected := make(chan []res, 1)
	host.mu.Lock()
	host.autoRun = func(h *fakeHost, runID string, _ agenthost.SubmitRequest) {
		for _, call := range []struct{ id, tool string }{{"call-a", "write"}, {"call-b", "bash"}} {
			call := call
			go func() {
				dec, err := req.Approver.ApproveTool(context.Background(), agenthost.PermissionRequest{
					CallID: call.id, ToolName: call.tool, InputPreview: "run " + call.id,
				})
				results <- res{dec, err}
			}()
		}
		go func() {
			// Both approvals settle in the order the requests were answered; the
			// run only ends once both have returned.
			got := make([]res, 0, 2)
			for i := 0; i < 2; i++ {
				got = append(got, <-results)
			}
			collected <- got
			h.emit(turnEndEndTurn(runID, "both"))
			h.endRun(runID, nil)
		}()
	}
	host.mu.Unlock()

	ch := p.callAsync2(MethodSessionPrompt, promptText(id, "go"))

	// Both pending cards may be announced up front (they are not gated).
	first := p.nextServerRequest()
	var firstCallID string
	var params RequestPermissionRequest
	if err := json.Unmarshal(first.Params, &params); err != nil {
		t.Fatalf("decode permission params: %v", err)
	}
	firstCallID = params.ToolCall.ToolCallID

	// The second request must not be on the wire while the first is unanswered.
	select {
	case m := <-p.reqs:
		t.Fatalf("a second permission request was sent while the first was pending: %s", m.Params)
	case <-time.After(80 * time.Millisecond):
	}
	// Answer the first with allow_once.
	p.respond(first.ID, map[string]any{"outcome": map[string]any{"outcome": OutcomeSelected, "optionId": OptionIDAllowOnce}})

	// Now the second must arrive; answer it with allow_always.
	second := p.nextServerRequest()
	var params2 RequestPermissionRequest
	if err := json.Unmarshal(second.Params, &params2); err != nil {
		t.Fatalf("decode second permission params: %v", err)
	}
	if params2.ToolCall.ToolCallID == firstCallID {
		t.Fatalf("the second permission request repeated call id %q", firstCallID)
	}
	p.respond(second.ID, map[string]any{"outcome": map[string]any{"outcome": OutcomeSelected, "optionId": OptionIDAllowAlways}})

	select {
	case m := <-ch:
		mustResult(t, m)
	case <-time.After(5 * time.Second):
		t.Fatalf("the prompt did not settle after both permissions were answered")
	}

	// Sanity: no stray permission request beyond the two.
	select {
	case m := <-p.reqs:
		t.Fatalf("an unexpected extra server request arrived: %s", m.Method)
	default:
	}

	// The answers were mapped back to the right decisions, in answer order.
	got := <-collected
	if len(got) != 2 {
		t.Fatalf("got %d decisions, want 2", len(got))
	}
	if got[0].err != nil || got[1].err != nil {
		t.Fatalf("Approver errors: %v, %v", got[0].err, got[1].err)
	}
	if want := (agenthost.PermissionDecision{Allow: true}); got[0].dec != want {
		t.Errorf("allow_once mapped to %+v, want %+v", got[0].dec, want)
	}
	if want := (agenthost.PermissionDecision{Allow: true, Always: true}); got[1].dec != want {
		t.Errorf("allow_always mapped to %+v, want %+v", got[1].dec, want)
	}
}

// TestA1CancelWakesPermissionWaiterQueuedBehindSlot pins spec §4.3: a second
// permission request parked behind the session's interaction slot is woken and
// refused when the run is cancelled — it never sends a request of its own.
func TestA1CancelWakesPermissionWaiterQueuedBehindSlot(t *testing.T) {
	host := newFakeHost()
	host.cancelDone = make(chan struct{})
	factory, reqs := captureHostRequest(t, host)
	p := startPeer(t, factory, nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())
	req := <-reqs

	runCtx, runCancel := context.WithCancel(context.Background())
	host.mu.Lock()
	host.cancelHook = runCancel
	host.autoRun = func(h *fakeHost, runID string, _ agenthost.SubmitRequest) {
		var wg sync.WaitGroup
		errs := make(chan error, 2)
		for _, callID := range []string{"call-first", "call-second"} {
			callID := callID
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := req.Approver.ApproveTool(runCtx, agenthost.PermissionRequest{
					CallID: callID, ToolName: "write", InputPreview: "run",
				})
				errs <- err
			}()
		}
		wg.Wait()
		close(errs)
		h.endRun(runID, nil)
	}
	host.mu.Unlock()

	ch := p.callAsync2(MethodSessionPrompt, promptText(id, "go"))
	// Wait for the pending cards and the first permission request.
	_ = p.nextUpdate()
	_ = p.nextUpdate()
	_ = p.nextServerRequest()

	// The second tool's permission is parked on the interaction slot. Cancelling
	// the run must wake it (ctx) and withdraw the pending outbound request.
	p.notify(MethodSessionCancel, map[string]any{"sessionId": id})

	select {
	case m := <-ch:
		mustResult(t, m)
		if got := m.stopReason(t); got != StopReasonCancelled {
			t.Fatalf("stopReason = %q, want cancelled", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("cancelling the run left a permission waiter parked")
	}
	// No second permission request was ever sent to the client.
	deadline := time.After(200 * time.Millisecond)
	for {
		select {
		case m := <-p.reqs:
			t.Fatalf("a parked permission request was sent after the cancel: %s", m.Params)
		case <-deadline:
			return
		}
	}
}

// TestA1NextPermissionRequestWorksAfterCancelledOne pins that a withdrawn
// permission request does not poison the next one: a new run asks again with a
// new outbound id and the answer is honoured.
func TestA1NextPermissionRequestWorksAfterCancelledOne(t *testing.T) {
	host := newFakeHost()
	host.cancelDone = make(chan struct{})
	factory, reqs := captureHostRequest(t, host)
	p := startPeer(t, factory, nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())
	req := <-reqs

	var mu sync.Mutex
	n := 0
	host.mu.Lock()
	host.autoRun = func(h *fakeHost, runID string, _ agenthost.SubmitRequest) {
		mu.Lock()
		n++
		which := n
		mu.Unlock()
		go func() {
			_, err := req.Approver.ApproveTool(context.Background(), agenthost.PermissionRequest{
				CallID: fmt.Sprintf("call-%d", which), ToolName: "write", InputPreview: "run",
			})
			if which == 1 {
				// The first run is cancelled while the permission is pending.
				h.endRun(runID, nil)
				return
			}
			if err == nil {
				h.emit(turnEndEndTurn(runID, "allowed"))
				h.endRun(runID, nil)
			} else {
				h.endRun(runID, err)
			}
		}()
	}
	host.mu.Unlock()

	first := p.callAsync2(MethodSessionPrompt, promptText(id, "one"))
	_ = p.nextUpdate()
	firstReq := p.nextServerRequest()
	p.notify(MethodSessionCancel, map[string]any{"sessionId": id})
	mustResult(t, <-first)
	// Late answer for the withdrawn request must be dropped harmlessly.
	p.respond(firstReq.ID, map[string]any{"outcome": map[string]any{"outcome": OutcomeSelected, "optionId": OptionIDAllowOnce}})

	second := p.callAsync2(MethodSessionPrompt, promptText(id, "two"))
	_ = nextSessionUpdate(t, p, 5*time.Second)
	secondReq := p.nextServerRequest()
	if strings.TrimSpace(string(secondReq.ID)) == strings.TrimSpace(string(firstReq.ID)) {
		t.Fatalf("the second permission reused outbound id %s", secondReq.ID)
	}
	p.respond(secondReq.ID, map[string]any{"outcome": map[string]any{"outcome": OutcomeSelected, "optionId": OptionIDAllowOnce}})
	select {
	case m := <-second:
		mustResult(t, m)
		if got := m.stopReason(t); got != StopReasonEndTurn {
			t.Fatalf("stopReason = %q, want end_turn", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("the second prompt did not settle")
	}
}

// TestA1OrphanInteractionRegistrationRaceStress hammers the window between an
// interactive request going on the wire and its registration (the race the
// implementer fixed): the run is ended at the same instant the approver asks.
// Every approval must return promptly — a hang here is the symptom the fix
// removed — and the session must stay usable.
func TestA1OrphanInteractionRegistrationRaceStress(t *testing.T) {
	host := newFakeHost()
	factory, reqs := captureHostRequest(t, host)
	p := startPeer(t, factory, nil)
	// Auto-answer any permission request that reaches the wire so the test never
	// waits on a client answer.
	p.onRequest = func(m rpcMsg) {
		p.respond(m.ID, map[string]any{"outcome": map[string]any{"outcome": OutcomeSelected, "optionId": OptionIDAllowOnce}})
	}
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())
	req := <-reqs

	const rounds = 40
	for i := 0; i < rounds; i++ {
		callID := fmt.Sprintf("call-%d", i)
		approverDone := make(chan error, 1)
		start := make(chan struct{})
		host.mu.Lock()
		host.autoRun = func(h *fakeHost, runID string, _ agenthost.SubmitRequest) {
			go func() {
				<-start
				_, err := req.Approver.ApproveTool(context.Background(), agenthost.PermissionRequest{
					CallID: callID, ToolName: "write", InputPreview: "race",
				})
				approverDone <- err
			}()
			go func() {
				<-start
				// End the run at the same moment the approver starts asking.
				h.emit(turnEndEndTurn(runID, "racing"))
				h.endRun(runID, nil)
			}()
		}
		host.mu.Unlock()

		ch := p.callAsync2(MethodSessionPrompt, promptText(id, callID))
		waitFor(t, "submit", func() bool { return host.submitCount() == i+1 })
		close(start)
		select {
		case m := <-ch:
			if len(m.Error) > 0 {
				t.Fatalf("round %d: prompt error: %s", i, m.Error)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("round %d: prompt hung while the approver raced the run end", i)
		}
		select {
		case <-approverDone:
		case <-time.After(3 * time.Second):
			t.Fatalf("round %d: ApproveTool hung after the run ended (orphan interaction)", i)
		}
	}
}

// TestA1CloseWithPendingInteractionCancelsIt pins that session/close withdraws a
// pending permission request (best-effort $/cancel_request + cancelled wait)
// and that the close still settles.
func TestA1CloseWithPendingInteractionCancelsIt(t *testing.T) {
	host := newFakeHost()
	factory, reqs := captureHostRequest(t, host)
	p := startPeer(t, factory, nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())
	req := <-reqs

	approverDone := make(chan error, 1)
	host.mu.Lock()
	host.autoRun = func(h *fakeHost, runID string, _ agenthost.SubmitRequest) {
		_, err := req.Approver.ApproveTool(context.Background(), agenthost.PermissionRequest{
			CallID: "call-close", ToolName: "write", InputPreview: "close me",
		})
		approverDone <- err
	}
	host.mu.Unlock()

	ch := p.callAsync2(MethodSessionPrompt, promptText(id, "go"))
	_ = p.nextUpdate()
	permReq := p.nextServerRequest()

	closeCh := p.callAsync2(MethodSessionClose, map[string]any{"sessionId": id})
	select {
	case err := <-approverDone:
		if err == nil {
			t.Fatalf("a permission request pending across session/close was granted")
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("session/close did not withdraw the pending permission request")
	}
	select {
	case m := <-ch:
		mustResult(t, m)
		if got := m.stopReason(t); got != StopReasonCancelled {
			t.Errorf("prompt stopReason = %q, want cancelled", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("the prompt did not settle on close")
	}
	select {
	case m := <-closeCh:
		mustResult(t, m)
	case <-time.After(5 * time.Second):
		t.Fatalf("session/close did not return")
	}
	// A best-effort $/cancel_request naming the outbound request was written.
	var sawCancel bool
	for {
		m, ok := p.nextNote(100 * time.Millisecond)
		if !ok {
			break
		}
		if m.Method == MethodCancelRequest {
			var note struct {
				RequestID json.RawMessage `json:"requestId"`
			}
			if err := json.Unmarshal(m.Params, &note); err != nil {
				t.Fatalf("decode $/cancel_request: %v", err)
			}
			if strings.TrimSpace(string(note.RequestID)) == strings.TrimSpace(string(permReq.ID)) {
				sawCancel = true
			}
		}
	}
	if !sawCancel {
		t.Errorf("no $/cancel_request named the pending permission request %s", permReq.ID)
	}
}

// TestA1AllowAlwaysDoesNotWriteTrust pins spec §3.9/D6: the adapter only returns
// Always=true; it never writes trust.json itself.
func TestA1AllowAlwaysDoesNotWriteTrust(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PIGO_HOME", home)
	host := newFakeHost()
	factory, reqs := captureHostRequest(t, host)
	p := startPeer(t, factory, nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())
	req := <-reqs

	decCh := make(chan agenthost.PermissionDecision, 1)
	errCh := make(chan error, 1)
	host.mu.Lock()
	host.autoRun = func(h *fakeHost, runID string, _ agenthost.SubmitRequest) {
		dec, err := req.Approver.ApproveTool(context.Background(), agenthost.PermissionRequest{
			CallID: "call-always", ToolName: "bash", InputPreview: "ls",
		})
		decCh <- dec
		errCh <- err
		h.emit(turnEndEndTurn(runID, "ok"))
		h.endRun(runID, nil)
	}
	host.mu.Unlock()

	ch := p.callAsync2(MethodSessionPrompt, promptText(id, "go"))
	_ = p.nextUpdate()
	permReq := p.nextServerRequest()
	p.respond(permReq.ID, map[string]any{"outcome": map[string]any{"outcome": OutcomeSelected, "optionId": OptionIDAllowAlways}})
	mustResult(t, <-ch)
	if err := <-errCh; err != nil {
		t.Fatalf("allow_always returned an error: %v", err)
	}
	dec := <-decCh
	if !dec.Allow || !dec.Always {
		t.Errorf("decision = %+v, want {Allow:true Always:true}", dec)
	}
	// The adapter must not persist anything to the trust store.
	if _, err := os.Stat(home + "/trust.json"); !os.IsNotExist(err) {
		t.Errorf("the ACP adapter wrote trust.json (stat err = %v); allow_always must stay session-scoped", err)
	}
}

// ---------------------------------------------------------------------------
// close and shutdown
// ---------------------------------------------------------------------------

// TestA1CloseTimeoutKeepsClosingAndRetrySucceeds pins spec §3.4: a close that
// exceeds the grace answers -32603, the session stays closing (busy, not
// not-found), the finalizer keeps running, and a later close waits again and
// succeeds.
func TestA1CloseTimeoutKeepsClosingAndRetrySucceeds(t *testing.T) {
	host := newFakeHost()
	release := make(chan struct{})
	var hookCalls sync.Mutex
	calls := 0
	host.mu.Lock()
	host.closeHook = func(ctx context.Context) error {
		hookCalls.Lock()
		calls++
		my := calls
		hookCalls.Unlock()
		if my == 1 {
			select {
			case <-ctx.Done():
				return agenthost.ErrCloseTimeout
			case <-release:
				return nil
			}
		}
		<-release
		return nil
	}
	host.mu.Unlock()
	p := startPeer(t, factoryReturning(host), func(o *Options) { o.CloseGrace = 60 * time.Millisecond })
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())

	resp := p.call(MethodSessionClose, map[string]any{"sessionId": id})
	if got := resp.errorCode(t); got != CodeInternalError {
		t.Fatalf("timed-out close code = %d, want -32603 (%s)", got, resp.errorMessage(t))
	}
	// Still closing: session requests are busy, not not-found.
	if got := p.call(MethodSessionSetMode, map[string]any{"sessionId": id, "modeId": ModePlan}).errorCode(t); got != CodeSessionBusy {
		t.Errorf("set_mode while closing: code = %d, want -32900", got)
	}
	if got := p.call(MethodSessionPrompt, promptText(id, "hi")).errorCode(t); got != CodeSessionBusy {
		t.Errorf("prompt while closing: code = %d, want -32900", got)
	}

	// Release the finalizer and close again: it waits and succeeds.
	closeCh := p.callAsync2(MethodSessionClose, map[string]any{"sessionId": id})
	time.Sleep(30 * time.Millisecond)
	close(release)
	select {
	case m := <-closeCh:
		mustResult(t, m)
	case <-time.After(5 * time.Second):
		t.Fatalf("the retried close did not return")
	}
	host.mu.Lock()
	n := host.closeCount
	host.mu.Unlock()
	if n != 2 {
		t.Errorf("host.Close calls = %d, want 2 (the retry waits on the same finalizer)", n)
	}
	// After a successful close the session is gone.
	if got := p.call(MethodSessionPrompt, promptText(id, "hi")).errorCode(t); got != CodeResourceNotFound {
		t.Errorf("prompt after close: code = %d, want -32002", got)
	}
}

// TestA1ClosePersistErrIsDiagnosticOnly pins spec §3.4: a CloseResult.PersistErr
// or SaveWarning does not fail session/close.
func TestA1ClosePersistErrIsDiagnosticOnly(t *testing.T) {
	host := newFakeHost()
	host.mu.Lock()
	host.closeResult = agenthost.CloseResult{
		PersistErr:  errors.New("disk full"),
		SaveWarning: errors.New("truncated transcript"),
	}
	host.mu.Unlock()
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())

	resp := p.call(MethodSessionClose, map[string]any{"sessionId": id})
	mustResult(t, resp)
	if strings.TrimSpace(string(resp.Result)) != "{}" {
		t.Errorf("close result = %s, want {}", resp.Result)
	}
	// A repeated close is an idempotent {} and the host is not closed twice.
	mustResult(t, p.call(MethodSessionClose, map[string]any{"sessionId": id}))
	host.mu.Lock()
	n := host.closeCount
	host.mu.Unlock()
	if n != 1 {
		t.Errorf("host.Close calls = %d, want 1", n)
	}
}

// TestA1CloseDuringRunningPromptCancelsEverything pins spec §3.4/§4.2: closing a
// session with a running prompt and a queued prompt settles both as cancelled,
// closes the host once and leaves nothing behind.
func TestA1CloseDuringRunningPromptCancelsEverything(t *testing.T) {
	host := newFakeHost()
	host.cancelDone = make(chan struct{})
	host.mu.Lock()
	host.autoRun = func(h *fakeHost, runID string, _ agenthost.SubmitRequest) {
		<-h.cancelDone
		h.endRun(runID, nil)
	}
	host.mu.Unlock()
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())

	first := p.callAsync2(MethodSessionPrompt, promptText(id, "one"))
	waitFor(t, "first submit", func() bool { return host.submitCount() == 1 })
	second := p.callAsync2(MethodSessionPrompt, promptText(id, "two"))
	time.Sleep(30 * time.Millisecond)

	closeCh := p.callAsync2(MethodSessionClose, map[string]any{"sessionId": id})
	for i, ch := range []<-chan rpcMsg{first, second} {
		select {
		case m := <-ch:
			mustResult(t, m)
			if got := m.stopReason(t); got != StopReasonCancelled {
				t.Errorf("prompt %d stopReason = %q, want cancelled", i, got)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("prompt %d did not settle on close", i)
		}
	}
	select {
	case m := <-closeCh:
		mustResult(t, m)
	case <-time.After(5 * time.Second):
		t.Fatalf("session/close did not return")
	}
	host.mu.Lock()
	n := host.closeCount
	host.mu.Unlock()
	if n != 1 {
		t.Errorf("host.Close calls = %d, want 1", n)
	}
	if got := host.submitCount(); got != 1 {
		t.Errorf("host saw %d submits, want 1 (the queued prompt must not be submitted after a close)", got)
	}
	if got := p.call(MethodSessionPrompt, promptText(id, "three")).errorCode(t); got != CodeResourceNotFound {
		t.Errorf("prompt after close: code = %d, want -32002", got)
	}
}

// TestA1ConnectionCloseDrainsSessions pins the shutdown sweep (spec §5): when
// the client disappears, every live session is closed, its running prompt is
// cancelled, and a pending outbound interaction is refused rather than leaked.
func TestA1ConnectionCloseDrainsSessions(t *testing.T) {
	host := newFakeHost()
	factory, reqs := captureHostRequest(t, host)

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	opts := Options{Version: "test-version", Factory: factory, CloseGrace: 400 * time.Millisecond}
	srv, err := NewServer(opts)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ctx, inR, outW) }()

	lines := make(chan string, 4096)
	go func() {
		defer close(lines)
		sc := bufio.NewScanner(outR)
		sc.Buffer(make([]byte, 0, 64*1024), 8<<20)
		for sc.Scan() {
			lines <- sc.Text()
		}
	}()
	awaitLine := func(what, substr string) string {
		t.Helper()
		deadline := time.After(5 * time.Second)
		for {
			select {
			case line, ok := <-lines:
				if !ok {
					t.Fatalf("server output closed while waiting for %s", what)
				}
				if strings.Contains(line, substr) {
					return line
				}
			case <-deadline:
				t.Fatalf("timed out waiting for %s (%q)", what, substr)
			}
		}
	}
	write := func(line string) {
		if _, err := inW.Write([]byte(line + "\n")); err != nil {
			t.Fatalf("write: %v", err)
		}
	}

	write(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1,"clientCapabilities":{}}}`)
	awaitLine("the initialize response", `"protocolVersion"`)

	write(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"` + t.TempDir() + `"}}`)
	newLine := awaitLine("the session/new response", `"id":2`)
	var envelope struct {
		Result NewSessionResponse `json:"result"`
	}
	if err := json.Unmarshal([]byte(newLine), &envelope); err != nil {
		t.Fatalf("decode session/new response: %v (%s)", err, newLine)
	}
	id := envelope.Result.SessionID
	if id == "" {
		t.Fatalf("session/new returned no id: %s", newLine)
	}

	req := <-reqs // the factory request carries the session's approver
	approverDone := make(chan error, 1)
	host.mu.Lock()
	host.cancelDone = make(chan struct{})
	host.autoRun = func(h *fakeHost, runID string, _ agenthost.SubmitRequest) {
		_, err := req.Approver.ApproveTool(context.Background(), agenthost.PermissionRequest{
			CallID: "call-drop", ToolName: "write", InputPreview: "drop",
		})
		approverDone <- err
		<-h.cancelDone
		h.endRun(runID, nil)
	}
	host.mu.Unlock()
	write(`{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"` + id + `","prompt":[{"type":"text","text":"go"}]}}`)
	awaitLine("the pending permission request", `"`+MethodSessionRequestPermission+`"`)

	// Drop the client: the shutdown sweep must close the host and refuse the
	// pending interaction.
	_ = inW.Close()
	_ = outR.Close()
	select {
	case err := <-approverDone:
		if err == nil {
			t.Errorf("a permission request across a dropped connection was granted")
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("the pending permission request was not refused after the connection dropped")
	}
	select {
	case <-served:
	case <-time.After(5 * time.Second):
		t.Fatalf("Serve did not return after the client disconnected")
	}
	waitFor(t, "the session host to be closed", func() bool {
		host.mu.Lock()
		defer host.mu.Unlock()
		return host.closeCount >= 1
	})
}
