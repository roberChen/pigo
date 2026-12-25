package acp

// Independent adversarial tests for the human-interaction path shared by the
// permission adapter and the question (elicitation) adapter (spec-acp-osc §3.9,
// §3.10, §9, §8.1):
//
//   - both adapters take the same per-session interaction slot, so a pending
//     permission request and a pending question never sit on the wire at the
//     same time — in either order;
//   - cancelling a run while a question is pending gives the outbound
//     elicitation/create a best-effort $/cancel_request, fails the question
//     closed and silently drops the late answer (the connection stays usable);
//   - a question parked behind a permission request is woken by the cancel
//     (never left parked, never sent afterwards).

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
)

// formCaps is the minimal client capability block that enables form
// elicitation (spec §3.2).
func formCaps() map[string]any {
	return map[string]any{"elicitation": map[string]any{"form": map[string]any{}}}
}

// askOne builds the single-question AskRequest these tests use.
func askOne() agentcore.AskRequest {
	return agentcore.AskRequest{Questions: []agentcore.AskQuestion{{Question: "Which colour?", Options: []string{"red", "blue"}}}}
}

// outboundID renders a server request id as a trimmed string for comparisons.
func outboundID(id json.RawMessage) string {
	var s string
	if err := json.Unmarshal(id, &s); err == nil {
		return s
	}
	return strings.TrimSpace(string(id))
}

// TestA2PermissionAndElicitationShareOneInteractionSlot pins spec §3.9/§3.10: a
// pending permission request holds the interaction slot, so a question asked at
// the same time does not reach the client until the permission is answered.
func TestA2PermissionAndElicitationShareOneInteractionSlot(t *testing.T) {
	host := newFakeHost()
	factory, reqs := captureHostRequest(t, host)
	p := startPeer(t, factory, nil)
	p.initialize(formCaps())
	id, _ := newTestSession(t, p, t.TempDir())
	req := <-reqs

	startAsk := make(chan struct{})
	permErr := make(chan error, 1)
	askResp := make(chan agentcore.AskResponse, 1)
	askErr := make(chan error, 1)
	host.mu.Lock()
	host.autoRun = func(h *fakeHost, runID string, _ agenthost.SubmitRequest) {
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, err := req.Approver.ApproveTool(context.Background(), agenthost.PermissionRequest{
				CallID: "call-1", ToolName: "write", InputPreview: "x",
			})
			permErr <- err
		}()
		go func() {
			defer wg.Done()
			<-startAsk
			resp, err := req.Prompter.Ask(context.Background(), askOne())
			if err != nil {
				askErr <- err
				return
			}
			askResp <- resp
		}()
		wg.Wait()
		h.endRun(runID, nil)
	}
	host.mu.Unlock()

	promptCh := p.callAsync2(MethodSessionPrompt, promptText(id, "go"))
	permReq := p.nextServerRequest()
	if permReq.Method != MethodSessionRequestPermission {
		t.Fatalf("first server request = %q, want %q", permReq.Method, MethodSessionRequestPermission)
	}
	// The question starts while the permission is still unanswered; it must park
	// on the slot rather than appear on the wire.
	close(startAsk)
	select {
	case extra := <-p.reqs:
		t.Fatalf("a second server request (%s) was sent while a permission request was pending", extra.Method)
	case <-time.After(120 * time.Millisecond):
	}

	p.respond(permReq.ID, map[string]any{"outcome": map[string]any{"outcome": OutcomeSelected, "optionId": OptionIDAllowOnce}})
	select {
	case err := <-permErr:
		if err != nil {
			t.Fatalf("ApproveTool: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("the permission request did not settle")
	}

	askReq := p.nextServerRequest()
	if askReq.Method != MethodElicitationCreate {
		t.Fatalf("server request after the permission = %q, want %q", askReq.Method, MethodElicitationCreate)
	}
	var form CreateElicitationRequest
	if err := json.Unmarshal(askReq.Params, &form); err != nil {
		t.Fatalf("decode elicitation/create: %v", err)
	}
	if !strings.Contains(form.Message, "Which colour?") {
		t.Errorf("elicitation message = %q, want the question text", form.Message)
	}
	p.respond(askReq.ID, map[string]any{
		"action":  ElicitationActionAccept,
		"content": map[string]any{"q1": "red"},
	})
	select {
	case err := <-askErr:
		t.Fatalf("Ask failed: %v", err)
	case resp := <-askResp:
		if len(resp.Answers) != 1 || len(resp.Answers[0].Selected) != 1 || resp.Answers[0].Selected[0] != "red" {
			t.Errorf("answer = %+v, want the selected option red", resp.Answers)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("the question did not settle")
	}
	mustResult(t, <-promptCh)
}

// TestA2ElicitationFirstBlocksAPermissionBehindIt is the same rule the other
// way round: a pending question holds the slot, so the permission request does
// not reach the client until the question is answered.
func TestA2ElicitationFirstBlocksAPermissionBehindIt(t *testing.T) {
	host := newFakeHost()
	factory, reqs := captureHostRequest(t, host)
	p := startPeer(t, factory, nil)
	p.initialize(formCaps())
	id, _ := newTestSession(t, p, t.TempDir())
	req := <-reqs

	startPerm := make(chan struct{})
	askResp := make(chan agentcore.AskResponse, 1)
	askErr := make(chan error, 1)
	permErr := make(chan error, 1)
	host.mu.Lock()
	host.autoRun = func(h *fakeHost, runID string, _ agenthost.SubmitRequest) {
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			resp, err := req.Prompter.Ask(context.Background(), askOne())
			if err != nil {
				askErr <- err
				return
			}
			askResp <- resp
		}()
		go func() {
			defer wg.Done()
			<-startPerm
			_, err := req.Approver.ApproveTool(context.Background(), agenthost.PermissionRequest{
				CallID: "call-2", ToolName: "write", InputPreview: "x",
			})
			permErr <- err
		}()
		wg.Wait()
		h.endRun(runID, nil)
	}
	host.mu.Unlock()

	promptCh := p.callAsync2(MethodSessionPrompt, promptText(id, "go"))
	askReq := p.nextServerRequest()
	if askReq.Method != MethodElicitationCreate {
		t.Fatalf("first server request = %q, want %q", askReq.Method, MethodElicitationCreate)
	}
	close(startPerm)
	select {
	case extra := <-p.reqs:
		t.Fatalf("a second server request (%s) was sent while a question was pending", extra.Method)
	case <-time.After(120 * time.Millisecond):
	}

	p.respond(askReq.ID, map[string]any{
		"action":  ElicitationActionAccept,
		"content": map[string]any{"q1": "blue"},
	})
	select {
	case err := <-askErr:
		t.Fatalf("Ask failed: %v", err)
	case resp := <-askResp:
		if len(resp.Answers) != 1 || len(resp.Answers[0].Selected) != 1 || resp.Answers[0].Selected[0] != "blue" {
			t.Errorf("answer = %+v, want the selected option blue", resp.Answers)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("the question did not settle")
	}

	permReq := p.nextServerRequest()
	if permReq.Method != MethodSessionRequestPermission {
		t.Fatalf("server request after the question = %q, want %q", permReq.Method, MethodSessionRequestPermission)
	}
	p.respond(permReq.ID, map[string]any{"outcome": map[string]any{"outcome": OutcomeSelected, "optionId": OptionIDAllowOnce}})
	select {
	case err := <-permErr:
		if err != nil {
			t.Fatalf("ApproveTool: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("the permission request did not settle")
	}
	mustResult(t, <-promptCh)
}

// TestA2CancelWhileQuestionPendingCancelsTheOutboundCall pins spec §3.5/§3.10:
// cancelling a run while a question is pending must fail the question closed,
// send a best-effort $/cancel_request naming the outbound elicitation/create,
// answer the prompt cancelled, and silently drop the late answer the client may
// still send — the connection stays usable afterwards.
func TestA2CancelWhileQuestionPendingCancelsTheOutboundCall(t *testing.T) {
	host := newFakeHost()
	host.cancelDone = make(chan struct{})
	factory, reqs := captureHostRequest(t, host)
	p := startPeer(t, factory, nil)
	p.initialize(formCaps())
	id, _ := newTestSession(t, p, t.TempDir())
	req := <-reqs

	runCtx, runCancel := context.WithCancel(context.Background())
	defer runCancel()
	firstErr := make(chan error, 1)
	secondResp := make(chan agentcore.AskResponse, 1)
	secondErr := make(chan error, 1)

	host.mu.Lock()
	host.cancelHook = runCancel
	host.autoRun = func(h *fakeHost, runID string, _ agenthost.SubmitRequest) {
		// The run ends only when the host is told to cancel; the question wait is
		// ended by the adapter's own outbound cancellation.
		go func() {
			<-h.cancelDone
			h.endRun(runID, nil)
		}()
		_, err := req.Prompter.Ask(runCtx, askOne())
		firstErr <- err
	}
	host.mu.Unlock()

	promptCh := p.callAsync2(MethodSessionPrompt, promptText(id, "go"))
	elicReq := p.nextServerRequest()
	if elicReq.Method != MethodElicitationCreate {
		t.Fatalf("server request = %q, want %q", elicReq.Method, MethodElicitationCreate)
	}

	p.notify(MethodSessionCancel, map[string]any{"sessionId": id})
	select {
	case err := <-firstErr:
		if err == nil {
			t.Fatalf("Ask accepted a cancelled wait")
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("Ask did not return after the run was cancelled")
	}

	// The outbound elicitation/create gets a best-effort $/cancel_request.
	wantID := outboundID(elicReq.ID)
	found := false
	for i := 0; i < 12 && !found; i++ {
		m, ok := p.nextNote(300 * time.Millisecond)
		if !ok {
			break
		}
		if m.Method != MethodCancelRequest {
			continue
		}
		var note struct {
			RequestID json.RawMessage `json:"requestId"`
		}
		if err := json.Unmarshal(m.Params, &note); err != nil {
			t.Fatalf("decode $/cancel_request: %v", err)
		}
		if outboundID(note.RequestID) == wantID {
			found = true
		}
	}
	if !found {
		t.Errorf("no $/cancel_request named the pending elicitation request %s", wantID)
	}

	select {
	case m := <-promptCh:
		mustResult(t, m)
		if got := m.stopReason(t); got != StopReasonCancelled {
			t.Errorf("stopReason = %q, want cancelled", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("the prompt did not settle after the cancel")
	}

	// The client answers anyway: the late response is dropped silently and the
	// connection keeps working.
	p.respond(elicReq.ID, map[string]any{
		"action":  ElicitationActionAccept,
		"content": map[string]any{"q1": "red"},
	})
	mustResult(t, p.call(MethodAuthenticate, map[string]any{}))

	// A later run asks again with a fresh outbound id and its answer is honoured.
	host.mu.Lock()
	host.autoRun = func(h *fakeHost, runID string, _ agenthost.SubmitRequest) {
		resp, err := req.Prompter.Ask(context.Background(), askOne())
		if err != nil {
			secondErr <- err
			h.endRun(runID, nil)
			return
		}
		secondResp <- resp
		h.endRun(runID, nil)
	}
	host.mu.Unlock()

	secondPrompt := p.callAsync2(MethodSessionPrompt, promptText(id, "again"))
	next := p.nextServerRequest()
	if next.Method != MethodElicitationCreate {
		t.Fatalf("second server request = %q, want %q", next.Method, MethodElicitationCreate)
	}
	if outboundID(next.ID) == wantID {
		t.Errorf("the retried question reused the cancelled outbound id %s", wantID)
	}
	p.respond(next.ID, map[string]any{
		"action":  ElicitationActionAccept,
		"content": map[string]any{"q1": "blue"},
	})
	select {
	case err := <-secondErr:
		t.Fatalf("the second question failed: %v", err)
	case resp := <-secondResp:
		if len(resp.Answers) != 1 || resp.Answers[0].Selected[0] != "blue" {
			t.Errorf("second answer = %+v, want blue", resp.Answers)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("the second question did not settle")
	}
	mustResult(t, <-secondPrompt)
}

// TestA2CancelWakesQuestionWaiterQueuedBehindPermission pins spec §3.9/§3.10
// together with §9: a question parked behind a pending permission request is
// woken by the cancel (its ctx is the run's), fails closed, and is never sent
// to a client that can no longer answer it.
func TestA2CancelWakesQuestionWaiterQueuedBehindPermission(t *testing.T) {
	host := newFakeHost()
	host.cancelDone = make(chan struct{})
	factory, reqs := captureHostRequest(t, host)
	p := startPeer(t, factory, nil)
	p.initialize(formCaps())
	id, _ := newTestSession(t, p, t.TempDir())
	req := <-reqs

	runCtx, runCancel := context.WithCancel(context.Background())
	defer runCancel()
	permErr := make(chan error, 1)
	askErr := make(chan error, 1)
	startAsk := make(chan struct{})

	host.mu.Lock()
	host.cancelHook = runCancel
	host.autoRun = func(h *fakeHost, runID string, _ agenthost.SubmitRequest) {
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, err := req.Approver.ApproveTool(runCtx, agenthost.PermissionRequest{
				CallID: "call-3", ToolName: "write", InputPreview: "x",
			})
			permErr <- err
		}()
		go func() {
			defer wg.Done()
			<-startAsk
			_, err := req.Prompter.Ask(runCtx, askOne())
			askErr <- err
		}()
		wg.Wait()
		h.endRun(runID, nil)
	}
	host.mu.Unlock()

	promptCh := p.callAsync2(MethodSessionPrompt, promptText(id, "go"))
	permReq := p.nextServerRequest()
	if permReq.Method != MethodSessionRequestPermission {
		t.Fatalf("first server request = %q, want %q", permReq.Method, MethodSessionRequestPermission)
	}
	// Park the question on the slot, then cancel the run.
	close(startAsk)
	time.Sleep(40 * time.Millisecond)
	p.notify(MethodSessionCancel, map[string]any{"sessionId": id})

	select {
	case err := <-permErr:
		if err == nil {
			t.Fatalf("ApproveTool accepted a cancelled wait")
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("the pending permission request was not cancelled")
	}
	select {
	case err := <-askErr:
		if err == nil {
			t.Fatalf("the parked question was answered after the cancel")
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("cancelling the run left a question waiter parked on the interaction slot")
	}
	select {
	case m := <-promptCh:
		mustResult(t, m)
		if got := m.stopReason(t); got != StopReasonCancelled {
			t.Errorf("stopReason = %q, want cancelled", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("the prompt did not settle after the cancel")
	}
	// No elicitation/create was ever written for the parked question.
	deadline := time.After(200 * time.Millisecond)
	for {
		select {
		case m := <-p.reqs:
			t.Fatalf("a parked question was sent after the cancel: %s", m.Params)
		case <-deadline:
			return
		}
	}
}
