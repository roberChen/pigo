package acp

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

// This file tests the prompt pipeline (spec-acp-osc §3.5, §3.6, §3.8): the FIFO
// queue, the streamed updates, the stopReason / error mapping, the cancel-owner
// decision barrier and the SubmitQueued / SubmitAwaitingReload fallbacks.

// promptText is the simplest valid session/prompt params value.
func promptText(sessionID, text string) map[string]any {
	return map[string]any{
		"sessionId": sessionID,
		"prompt":    []map[string]any{{"type": "text", "text": text}},
	}
}

func TestPromptStreamsUpdates(t *testing.T) {
	host := newFakeHost()
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())

	respCh := p.callAsync2(MethodSessionPrompt, promptText(id, "hello"))
	waitFor(t, "the prompt to reach the host", func() bool { return host.submitCount() == 1 })
	req := host.submits[0]
	if !req.NoQueue {
		t.Errorf("SubmitRequest.NoQueue = false, want true")
	}
	if req.Display != "hello" {
		t.Errorf("SubmitRequest.Display = %q, want the text summary", req.Display)
	}
	if len(req.Content) != 1 {
		t.Fatalf("SubmitRequest.Content = %#v", req.Content)
	}

	runID := "run-1"
	host.emit(agenthost.TextDelta{RunID: runID, Delta: "Hel"})
	host.emit(agenthost.TextDelta{RunID: runID, Delta: "lo"})
	// Cumulative thinking: an extension sends only the suffix, the repeated
	// value sends nothing, and a reset sends the new text whole.
	host.emit(agenthost.ThinkingDelta{RunID: runID, Text: "think"})
	host.emit(agenthost.ThinkingDelta{RunID: runID, Text: "thinking"})
	host.emit(agenthost.ThinkingDelta{RunID: runID, Text: "thinking"})
	host.emit(agenthost.ThinkingDelta{RunID: runID, Text: "restart"})
	host.emit(agenthost.ToolStart{RunID: runID, ID: "call-1", Name: "bash", Input: map[string]any{"command": "go test ./..."}, RawArgs: `{"command":"go test ./..."}`})
	host.emit(agenthost.ToolEnd{RunID: runID, ID: "call-1", OK: true, Result: "ok"})
	host.emit(agenthost.TurnEnd{
		RunID: runID,
		Message: agentcore.AssistantMessage{
			RoleField:  "assistant",
			Content:    agentcore.ContentList{agentcore.NewTextContent("Hello")},
			StopReason: agentcore.StopReasonEndTurn,
		},
		Results: []agentcore.ToolResultMessage{{
			ToolCallID: "call-1",
			ToolName:   "bash",
			Content:    agentcore.ContentList{agentcore.NewTextContent("ok")},
		}},
	})
	host.emit(agenthost.Telemetry{RunID: runID, Ev: agentcore.TelemetryEvent{ContextTokens: 120, ContextWindow: 1000}})
	host.endRun(runID, nil)

	resp := <-respCh
	mustResult(t, resp)
	if got := resp.stopReason(t); got != StopReasonEndTurn {
		t.Fatalf("stopReason = %q, want %q", got, StopReasonEndTurn)
	}

	// The updates must be, in order: two text chunks, three thought chunks (two
	// suffixes and the reset), the tool_call in_progress, the tool_call_update
	// completed, and the usage_update. The TurnEnd catch-up sends nothing since
	// the streamed text already matches.
	type want struct {
		kind string
		text string
	}
	wants := []want{
		{UpdateAgentMessageChunk, "Hel"},
		{UpdateAgentMessageChunk, "lo"},
		{UpdateAgentThoughtChunk, "think"},
		{UpdateAgentThoughtChunk, "ing"},
		{UpdateAgentThoughtChunk, "restart"},
		{UpdateToolCall, ""},
		{UpdateToolCallUpdate, ""},
		{UpdateUsage, ""},
	}
	for i, w := range wants {
		upd := p.nextUpdate()
		if upd["sessionUpdate"] != w.kind {
			t.Fatalf("update %d = %v, want %s", i, upd["sessionUpdate"], w.kind)
		}
		if w.text != "" {
			content, _ := upd["content"].(map[string]any)
			if content["text"] != w.text {
				t.Errorf("update %d text = %v, want %q", i, content["text"], w.text)
			}
		}
		switch w.kind {
		case UpdateToolCall:
			if upd["toolCallId"] != "call-1" || upd["status"] != ToolStatusInProgress || upd["kind"] != ToolKindExecute {
				t.Errorf("tool_call update = %+v", upd)
			}
			if title, _ := upd["title"].(string); !strings.HasPrefix(title, "bash:") {
				t.Errorf("tool_call title = %q, want a 'bash: ...' title", title)
			}
		case UpdateToolCallUpdate:
			if upd["toolCallId"] != "call-1" || upd["status"] != ToolStatusCompleted {
				t.Errorf("tool_call_update = %+v", upd)
			}
		case UpdateUsage:
			if upd["used"] != float64(120) || upd["size"] != float64(1000) {
				t.Errorf("usage_update = %+v", upd)
			}
		}
	}
}

func TestPromptTurnEndCatchUpAndMessageIDs(t *testing.T) {
	host := newFakeHost()
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())

	respCh := p.callAsync2(MethodSessionPrompt, promptText(id, "hi"))
	waitFor(t, "submit", func() bool { return host.submitCount() == 1 })

	// One delta arrives, the final message has more: only the missing suffix is
	// sent, under the same messageId as the streamed chunk.
	host.emit(agenthost.TextDelta{RunID: "run-1", Delta: "par"})
	host.emit(agenthost.TurnEnd{
		RunID: "run-1",
		Message: agentcore.AssistantMessage{
			Content:    agentcore.ContentList{agentcore.NewTextContent("partial")},
			StopReason: agentcore.StopReasonEndTurn,
		},
	})
	host.endRun("run-1", nil)
	mustResult(t, <-respCh)

	first := p.nextUpdate()
	if first["sessionUpdate"] != UpdateAgentMessageChunk {
		t.Fatalf("first update = %v", first["sessionUpdate"])
	}
	if content, _ := first["content"].(map[string]any); content["text"] != "par" {
		t.Errorf("first text = %v", content["text"])
	}
	second := p.nextUpdate()
	if second["sessionUpdate"] != UpdateAgentMessageChunk {
		t.Fatalf("second update = %v", second["sessionUpdate"])
	}
	if content, _ := second["content"].(map[string]any); content["text"] != "tial" {
		t.Errorf("catch-up text = %v, want %q", content["text"], "tial")
	}
	if first["messageId"] == "" || first["messageId"] != second["messageId"] {
		t.Errorf("messageIds = %v / %v, want the same non-empty id", first["messageId"], second["messageId"])
	}
}

func TestPromptStopReasonMapping(t *testing.T) {
	cases := []struct {
		name         string
		turnEnd      bool
		stopReason   string
		errorMessage string
		doneErr      error
		wantStop     string
		wantCode     int
	}{
		{name: "end_turn", turnEnd: true, stopReason: agentcore.StopReasonEndTurn, wantStop: StopReasonEndTurn},
		{name: "tool_use maps to end_turn", turnEnd: true, stopReason: agentcore.StopReasonToolUse, wantStop: StopReasonEndTurn},
		{name: "empty stop maps to end_turn", turnEnd: true, stopReason: "", wantStop: StopReasonEndTurn},
		{name: "length maps to max_tokens", turnEnd: true, stopReason: agentcore.StopReasonLength, wantStop: StopReasonMaxTokens},
		{name: "error maps to internal", turnEnd: true, stopReason: agentcore.StopReasonError, errorMessage: "provider exploded", wantCode: CodeInternalError},
		{name: "aborted maps to cancelled", turnEnd: true, stopReason: agentcore.StopReasonAborted, wantStop: StopReasonCancelled},
		{name: "no turn end maps to cancelled", turnEnd: false, wantStop: StopReasonCancelled},
		{name: "done err maps to internal", turnEnd: true, stopReason: agentcore.StopReasonEndTurn, doneErr: errors.New("stream broke"), wantCode: CodeInternalError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			host := newFakeHost()
			p := startPeer(t, factoryReturning(host), nil)
			p.initialize(nil)
			id, _ := newTestSession(t, p, t.TempDir())

			respCh := p.callAsync2(MethodSessionPrompt, promptText(id, "hi"))
			waitFor(t, "submit", func() bool { return host.submitCount() == 1 })
			if tc.turnEnd {
				host.emit(agenthost.TurnEnd{
					RunID: "run-1",
					Message: agentcore.AssistantMessage{
						Content:      agentcore.ContentList{agentcore.NewTextContent("answer")},
						StopReason:   tc.stopReason,
						ErrorMessage: tc.errorMessage,
					},
				})
			}
			host.endRun("run-1", tc.doneErr)
			resp := <-respCh
			if tc.wantCode != 0 {
				mustErrorCode(t, resp, tc.wantCode)
				if tc.errorMessage != "" && !strings.Contains(resp.errorMessage(t), tc.errorMessage) {
					t.Errorf("error message = %q, want it to mention %q", resp.errorMessage(t), tc.errorMessage)
				}
				return
			}
			mustResult(t, resp)
			if got := resp.stopReason(t); got != tc.wantStop {
				t.Errorf("stopReason = %q, want %q", got, tc.wantStop)
			}
		})
	}
}

func TestPromptSaveWarningDoesNotFail(t *testing.T) {
	host := newFakeHost()
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())

	respCh := p.callAsync2(MethodSessionPrompt, promptText(id, "hi"))
	waitFor(t, "submit", func() bool { return host.submitCount() == 1 })
	host.emit(agenthost.TurnEnd{
		RunID:   "run-1",
		Message: agentcore.AssistantMessage{Content: agentcore.ContentList{agentcore.NewTextContent("ok")}, StopReason: agentcore.StopReasonEndTurn},
	})
	host.mu.Lock()
	host.snap.Busy = false
	host.snap.Running = false
	host.mu.Unlock()
	host.emit(agenthost.Done{RunID: "run-1", SaveWarning: errors.New("disk full")})
	resp := <-respCh
	mustResult(t, resp)
	if got := resp.stopReason(t); got != StopReasonEndTurn {
		t.Errorf("stopReason = %q, want end_turn despite the save warning", got)
	}
}

func TestPromptFIFOQueue(t *testing.T) {
	host := newFakeHost()
	host.cancelDone = make(chan struct{})
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())

	first := p.callAsync2(MethodSessionPrompt, promptText(id, "first"))
	waitFor(t, "first submit", func() bool { return host.submitCount() == 1 })
	second := p.callAsync2(MethodSessionPrompt, promptText(id, "second"))

	// The second prompt must stay queued: no host submit while the first runs.
	time.Sleep(40 * time.Millisecond)
	if got := host.submitCount(); got != 1 {
		t.Fatalf("host saw %d submits while the first prompt is running, want 1", got)
	}

	host.emit(agenthost.TurnEnd{
		RunID:   "run-1",
		Message: agentcore.AssistantMessage{Content: agentcore.ContentList{agentcore.NewTextContent("one")}, StopReason: agentcore.StopReasonEndTurn},
	})
	host.endRun("run-1", nil)
	mustResult(t, <-first)

	waitFor(t, "second submit", func() bool { return host.submitCount() == 2 })
	host.mu.Lock()
	displays := []string{host.submits[0].Display, host.submits[1].Display}
	host.mu.Unlock()
	if displays[0] != "first" || displays[1] != "second" {
		t.Errorf("submit order = %v, want [first second]", displays)
	}
	host.emit(agenthost.TurnEnd{
		RunID:   "run-2",
		Message: agentcore.AssistantMessage{Content: agentcore.ContentList{agentcore.NewTextContent("two")}, StopReason: agentcore.StopReasonEndTurn},
	})
	host.endRun("run-2", nil)
	mustResult(t, <-second)
}

func TestSessionCancelCancelsQueuedAndActive(t *testing.T) {
	host := newFakeHost()
	host.cancelDone = make(chan struct{})
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())

	// A run that only ends when the host is told to cancel (no TurnEnd).
	host.mu.Lock()
	host.autoRun = func(h *fakeHost, runID string, req agenthost.SubmitRequest) {
		<-h.cancelDone
		h.endRun(runID, nil)
	}
	host.mu.Unlock()

	first := p.callAsync2(MethodSessionPrompt, promptText(id, "first"))
	waitFor(t, "first submit", func() bool { return host.submitCount() == 1 })
	second := p.callAsync2(MethodSessionPrompt, promptText(id, "second"))
	time.Sleep(30 * time.Millisecond)

	p.notify(MethodSessionCancel, map[string]any{"sessionId": id})

	// The queued prompt returns cancelled at once without ever reaching the host.
	select {
	case resp := <-second:
		mustResult(t, resp)
		if got := resp.stopReason(t); got != StopReasonCancelled {
			t.Errorf("queued prompt stopReason = %q, want cancelled", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("queued prompt did not return after session/cancel")
	}
	select {
	case resp := <-first:
		mustResult(t, resp)
		if got := resp.stopReason(t); got != StopReasonCancelled {
			t.Errorf("active prompt stopReason = %q, want cancelled", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("active prompt did not return after session/cancel")
	}
	if got := host.submitCount(); got != 1 {
		t.Errorf("host submits = %d, want 1 (the queued prompt must never be submitted)", got)
	}
	host.mu.Lock()
	cancels := host.cancelCalls
	host.mu.Unlock()
	if cancels < 1 {
		t.Errorf("host.CancelDetailed calls = %d, want at least 1", cancels)
	}

	// After a cancel a new prompt runs normally.
	third := p.callAsync2(MethodSessionPrompt, promptText(id, "third"))
	waitFor(t, "third submit", func() bool { return host.submitCount() == 2 })
	host.emit(agenthost.TurnEnd{
		RunID:   "run-2",
		Message: agentcore.AssistantMessage{Content: agentcore.ContentList{agentcore.NewTextContent("ok")}, StopReason: agentcore.StopReasonEndTurn},
	})
	host.endRun("run-2", nil)
	mustResult(t, <-third)
}

func TestCancelRequestTargetsOnePrompt(t *testing.T) {
	host := newFakeHost()
	host.cancelDone = make(chan struct{})
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())

	first := p.callAsync2(MethodSessionPrompt, promptText(id, "first"))
	waitFor(t, "first submit", func() bool { return host.submitCount() == 1 })
	secondID, second := p.callAsync(MethodSessionPrompt, promptText(id, "second"))
	time.Sleep(30 * time.Millisecond)

	// $/cancel_request naming the QUEUED prompt removes only that waiter: the
	// active run keeps running and CancelDetailed is never called.
	p.notify(MethodCancelRequest, map[string]any{"requestId": json.RawMessage(secondID)})
	select {
	case resp := <-second:
		mustResult(t, resp)
		if got := resp.stopReason(t); got != StopReasonCancelled {
			t.Errorf("targeted cancel stopReason = %q, want cancelled", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("targeted queued prompt did not return")
	}
	host.mu.Lock()
	cancelsAfterQueued := host.cancelCalls
	host.mu.Unlock()
	if cancelsAfterQueued != 0 {
		t.Errorf("CancelDetailed called %d times for a queued-waiter cancel, want 0", cancelsAfterQueued)
	}

	// Unknown request ids are ignored (no response, no side effect).
	p.notify(MethodCancelRequest, map[string]any{"requestId": 999999})
	time.Sleep(20 * time.Millisecond)

	// The first run completes normally.
	host.emit(agenthost.TurnEnd{
		RunID:   "run-1",
		Message: agentcore.AssistantMessage{Content: agentcore.ContentList{agentcore.NewTextContent("done")}, StopReason: agentcore.StopReasonEndTurn},
	})
	host.endRun("run-1", nil)
	mustResult(t, <-first)
}

func TestLengthStopReasonAfterDone(t *testing.T) {
	host := newFakeHost()
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())

	respCh := p.callAsync2(MethodSessionPrompt, promptText(id, "hi"))
	waitFor(t, "submit", func() bool { return host.submitCount() == 1 })

	// The run ends before the cancel: Done is queued, then session/cancel runs.
	host.emit(agenthost.TurnEnd{
		RunID:   "run-1",
		Message: agentcore.AssistantMessage{Content: agentcore.ContentList{agentcore.NewTextContent("ok")}, StopReason: agentcore.StopReasonLength},
	})
	host.mu.Lock()
	host.snap.Busy = false
	host.snap.Running = false
	host.mu.Unlock()
	host.emit(agenthost.Done{RunID: "run-1"})

	resp := <-respCh
	mustResult(t, resp)
	if got := resp.stopReason(t); got != StopReasonMaxTokens {
		t.Errorf("stopReason = %q, want max_tokens (the natural result must be kept)", got)
	}
}

func TestCancelDuringSubmittingWindow(t *testing.T) {
	// The Submit call is in flight when the cancel arrives: the dispatcher owns
	// the cancel once Submit returns, cancels the run it just started and the
	// prompt still ends cancelled (never end_turn).
	host := newFakeHost()
	host.cancelDone = make(chan struct{})
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())

	submitted := make(chan struct{})
	releaseSubmit := make(chan struct{})
	var once sync.Once
	host.mu.Lock()
	host.autoRun = func(h *fakeHost, runID string, req agenthost.SubmitRequest) {
		<-h.cancelDone
		h.endRun(runID, nil)
	}
	host.mu.Unlock()
	// Wrap the host's Submit with a gate by replacing the factory's host with a
	// gated wrapper.
	gated := &gatedSubmitHost{fakeHost: host, entered: submitted, release: releaseSubmit, once: &once}
	p2 := startPeer(t, factoryFunc(func(ctx context.Context, req HostRequest) (agenthost.Host, error) {
		return &gated2Host{Host: gated}, nil
	}), nil)
	p2.initialize(nil)
	id2, _ := newTestSession(t, p2, t.TempDir())
	_ = id

	respCh := p2.callAsync2(MethodSessionPrompt, promptText(id2, "hi"))
	select {
	case <-submitted:
	case <-time.After(5 * time.Second):
		t.Fatalf("Submit never started")
	}
	// Cancel while Submit is still blocked.
	p2.notify(MethodSessionCancel, map[string]any{"sessionId": id2})
	time.Sleep(20 * time.Millisecond)
	// Let Submit return SubmitStarted; the dispatcher must cancel the new run.
	close(releaseSubmit)
	// The run ends as the cancel hook closed cancelDone.
	select {
	case resp := <-respCh:
		mustResult(t, resp)
		if got := resp.stopReason(t); got != StopReasonCancelled {
			t.Errorf("stopReason = %q, want cancelled", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("prompt did not finish after the submitting-window cancel")
	}
	host.mu.Lock()
	cancels := host.cancelCalls
	host.mu.Unlock()
	if cancels < 1 {
		t.Errorf("CancelDetailed calls = %d, want at least 1 from the dispatcher", cancels)
	}
}

// gatedSubmitHost blocks Submit until release is closed.
type gatedSubmitHost struct {
	*fakeHost
	entered chan struct{}
	release chan struct{}
	once    *sync.Once
}

func (g *gatedSubmitHost) Submit(ctx context.Context, req agenthost.SubmitRequest) (agenthost.SubmitResult, error) {
	g.once.Do(func() { close(g.entered) })
	<-g.release
	return g.fakeHost.Submit(ctx, req)
}

// gated2Host hides nothing: it forwards the Host interface so the factory
// return type is the wrapper (not *fakeHost).
type gated2Host struct {
	agenthost.Host
}

func TestSubmitQueuedFallbackWithdraws(t *testing.T) {
	host := newFakeHost()
	host.forceQueue = true
	host.queueID = 7
	host.withdrawResult = true
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())

	resp := p.call(MethodSessionPrompt, promptText(id, "hi"))
	mustErrorCode(t, resp, CodeSessionBusy)
	host.mu.Lock()
	withdraws := append([]uint64(nil), host.withdrawCalls...)
	host.mu.Unlock()
	if len(withdraws) != 1 || withdraws[0] != 7 {
		t.Errorf("WithdrawQueued calls = %v, want [7]", withdraws)
	}
}

func TestSubmitQueuedWithoutWithdrawerIsInternal(t *testing.T) {
	host := newFakeHost()
	host.forceQueue = true
	host.queueID = 9
	p := startPeer(t, factoryFunc(func(ctx context.Context, req HostRequest) (agenthost.Host, error) {
		// A host without the optional WithdrawQueued capability.
		return noWithdrawHost{Host: host}, nil
	}), nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())

	resp := p.call(MethodSessionPrompt, promptText(id, "hi"))
	mustErrorCode(t, resp, CodeInternalError)
}

func TestSubmitQueuedWithdrawFailsIsInternal(t *testing.T) {
	host := newFakeHost()
	host.forceQueue = true
	host.queueID = 11
	host.withdrawResult = false
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())

	resp := p.call(MethodSessionPrompt, promptText(id, "hi"))
	mustErrorCode(t, resp, CodeInternalError)
}

func TestSubmitAwaitingReloadIsInternal(t *testing.T) {
	host := newFakeHost()
	host.forceReload = true
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())

	resp := p.call(MethodSessionPrompt, promptText(id, "hi"))
	mustErrorCode(t, resp, CodeInternalError)
}

func TestSubmitRefusedMapping(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code int
	}{
		{agenthost.ErrBusy, CodeSessionBusy},
		{agenthost.ErrClosed, CodeResourceNotFound},
		{errors.New("weird"), CodeInternalError},
	} {
		t.Run(tc.err.Error(), func(t *testing.T) {
			host := newFakeHost()
			host.submitErr = tc.err
			p := startPeer(t, factoryReturning(host), nil)
			p.initialize(nil)
			id, _ := newTestSession(t, p, t.TempDir())
			resp := p.call(MethodSessionPrompt, promptText(id, "hi"))
			mustErrorCode(t, resp, tc.code)
		})
	}
}

func TestPromptEmptyAndBadBlocks(t *testing.T) {
	p := startPeer(t, factoryReturning(newFakeHost()), nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())
	bad := []map[string]any{
		{"sessionId": id, "prompt": []map[string]any{}},
		{"sessionId": id, "prompt": []map[string]any{{"type": "audio", "data": "AA==", "mimeType": "audio/wav"}}},
		{"sessionId": id, "prompt": []map[string]any{{"type": "video"}}},
		{"sessionId": id, "prompt": []map[string]any{{"type": ""}}},
		{"sessionId": id, "prompt": []map[string]any{{"type": "image", "data": "AA==", "mimeType": "text/plain"}}},
		{"sessionId": id, "prompt": []map[string]any{{"type": "resource"}}},
	}
	for i, params := range bad {
		resp := p.call(MethodSessionPrompt, params)
		if len(resp.Error) == 0 || resp.errorCode(t) != CodeInvalidParams {
			t.Errorf("bad prompt %d = %s, want -32602", i, resp.Result)
		}
	}
}

func TestNoticeOnlyWithCapability(t *testing.T) {
	host := newFakeHost()
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(map[string]any{"session": map[string]any{"notices": map[string]any{}}})
	id, _ := newTestSession(t, p, t.TempDir())

	respCh := p.callAsync2(MethodSessionPrompt, promptText(id, "hi"))
	waitFor(t, "submit", func() bool { return host.submitCount() == 1 })
	host.emit(agenthost.Notice{Text: "hook blocked something"})
	host.emit(agenthost.TurnEnd{
		RunID:   "run-1",
		Message: agentcore.AssistantMessage{Content: agentcore.ContentList{agentcore.NewTextContent("ok")}, StopReason: agentcore.StopReasonEndTurn},
	})
	host.endRun("run-1", nil)
	mustResult(t, <-respCh)

	upd := p.nextMatchingUpdate(UpdateNotice)
	if upd["severity"] != NoticeSeverityWarning || upd["title"] != "hook blocked something" {
		t.Errorf("notice update = %+v", upd)
	}
}

func TestNoticeDroppedWithoutCapability(t *testing.T) {
	host := newFakeHost()
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(map[string]any{})
	id, _ := newTestSession(t, p, t.TempDir())

	respCh := p.callAsync2(MethodSessionPrompt, promptText(id, "hi"))
	waitFor(t, "submit", func() bool { return host.submitCount() == 1 })
	host.emit(agenthost.Notice{Text: "dropped"})
	host.emit(agenthost.TurnEnd{
		RunID:   "run-1",
		Message: agentcore.AssistantMessage{Content: agentcore.ContentList{agentcore.NewTextContent("ok")}, StopReason: agentcore.StopReasonEndTurn},
	})
	host.endRun("run-1", nil)
	mustResult(t, <-respCh)

	// The only update is the text chunk; no notice arrived.
	for {
		m, ok := p.nextNote(100 * time.Millisecond)
		if !ok {
			break
		}
		if strings.Contains(string(m.Params), `"notice"`) {
			t.Fatalf("a notice was sent without the client capability: %s", m.Params)
		}
	}
}

func TestBlockedToolFromTurnEndResults(t *testing.T) {
	host := newFakeHost()
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())

	respCh := p.callAsync2(MethodSessionPrompt, promptText(id, "hi"))
	waitFor(t, "submit", func() bool { return host.submitCount() == 1 })
	// A permission-blocked tool call has no ToolStart/ToolEnd: it only appears
	// in TurnEnd.Results as an error result.
	host.emit(agenthost.TurnEnd{
		RunID:   "run-1",
		Message: agentcore.AssistantMessage{Content: agentcore.ContentList{agentcore.NewTextContent("done")}, StopReason: agentcore.StopReasonEndTurn},
		Results: []agentcore.ToolResultMessage{{
			ToolCallID: "blocked-1",
			ToolName:   "write",
			Content:    agentcore.ContentList{agentcore.NewTextContent("permission denied")},
			IsError:    true,
		}},
	})
	host.endRun("run-1", nil)
	mustResult(t, <-respCh)

	upd := p.nextMatchingUpdate(UpdateToolCall)
	if upd["toolCallId"] != "blocked-1" || upd["status"] != ToolStatusFailed || upd["kind"] != ToolKindEdit {
		t.Errorf("blocked tool_call = %+v", upd)
	}
}

func TestDoneFailsOpenCards(t *testing.T) {
	host := newFakeHost()
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())

	respCh := p.callAsync2(MethodSessionPrompt, promptText(id, "hi"))
	waitFor(t, "submit", func() bool { return host.submitCount() == 1 })
	host.emit(agenthost.ToolStart{RunID: "run-1", ID: "open-1", Name: "bash", Input: map[string]any{"command": "sleep 100"}})
	host.emit(agenthost.TurnEnd{
		RunID:   "run-1",
		Message: agentcore.AssistantMessage{StopReason: agentcore.StopReasonEndTurn},
	})
	host.endRun("run-1", nil)
	mustResult(t, <-respCh)

	open := p.nextMatchingUpdate(UpdateToolCall)
	if open["status"] != ToolStatusInProgress {
		t.Fatalf("tool_call status = %v", open["status"])
	}
	final := p.nextMatchingUpdate(UpdateToolCallUpdate)
	if final["toolCallId"] != "open-1" || final["status"] != ToolStatusFailed {
		t.Errorf("final card update = %+v, want failed", final)
	}
}

func TestDuplicateToolEndDoesNotRepatch(t *testing.T) {
	host := newFakeHost()
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())

	respCh := p.callAsync2(MethodSessionPrompt, promptText(id, "hi"))
	waitFor(t, "submit", func() bool { return host.submitCount() == 1 })
	host.emit(agenthost.ToolStart{RunID: "run-1", ID: "c1", Name: "read", Input: map[string]any{"path": "a.go"}})
	host.emit(agenthost.ToolEnd{RunID: "run-1", ID: "c1", OK: true, Result: "package a"})
	host.emit(agenthost.ToolEnd{RunID: "run-1", ID: "c1", OK: false, Result: "late duplicate"})
	host.emit(agenthost.TurnEnd{RunID: "run-1", Message: agentcore.AssistantMessage{StopReason: agentcore.StopReasonEndTurn}})
	host.endRun("run-1", nil)
	mustResult(t, <-respCh)

	// Expect: tool_call, one tool_call_update (completed). Nothing else.
	first := p.nextMatchingUpdate(UpdateToolCall)
	if first["toolCallId"] != "c1" {
		t.Fatalf("tool_call = %+v", first)
	}
	second := p.nextUpdate()
	if second["sessionUpdate"] != UpdateToolCallUpdate || second["status"] != ToolStatusCompleted {
		t.Fatalf("second update = %+v", second)
	}
	if m, ok := p.nextNote(100 * time.Millisecond); ok {
		t.Fatalf("unexpected extra update after a duplicate ToolEnd: %s", m.Params)
	}
}

func TestTelemetryWithoutWindowSendsNoUsage(t *testing.T) {
	host := newFakeHost()
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())

	respCh := p.callAsync2(MethodSessionPrompt, promptText(id, "hi"))
	waitFor(t, "submit", func() bool { return host.submitCount() == 1 })
	host.emit(agenthost.Telemetry{RunID: "run-1", Ev: agentcore.TelemetryEvent{ContextTokens: 55, ContextWindow: 0}})
	host.emit(agenthost.TurnEnd{RunID: "run-1", Message: agentcore.AssistantMessage{StopReason: agentcore.StopReasonEndTurn}})
	host.endRun("run-1", nil)
	mustResult(t, <-respCh)

	if m, ok := p.nextNote(100 * time.Millisecond); ok {
		t.Fatalf("unexpected update when the context window is unknown: %s", m.Params)
	}
}

func TestEventsCloseTerminatesWaiters(t *testing.T) {
	host := newFakeHost()
	host.cancelDone = make(chan struct{})
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())

	host.mu.Lock()
	host.autoRun = func(h *fakeHost, runID string, req agenthost.SubmitRequest) {
		<-h.cancelDone
		h.endRun(runID, nil)
	}
	host.mu.Unlock()

	respCh := p.callAsync2(MethodSessionPrompt, promptText(id, "hi"))
	waitFor(t, "submit", func() bool { return host.submitCount() == 1 })

	// The channel closes without a Done (a host finalizer can drain it): the
	// pump's terminal state must settle the waiter as cancelled.
	host.closeEvents()

	select {
	case resp := <-respCh:
		mustResult(t, resp)
		if got := resp.stopReason(t); got != StopReasonCancelled {
			t.Errorf("stopReason = %q, want cancelled", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("prompt did not settle when Events() closed")
	}
}

func TestSetModeRejectedWhileSessionClosing(t *testing.T) {
	host := newFakeHost()
	host.cancelDone = make(chan struct{})
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())

	host.mu.Lock()
	host.autoRun = func(h *fakeHost, runID string, req agenthost.SubmitRequest) {
		<-h.cancelDone
		h.endRun(runID, nil)
	}
	host.mu.Unlock()

	first := p.callAsync2(MethodSessionPrompt, promptText(id, "hi"))
	waitFor(t, "submit", func() bool { return host.submitCount() == 1 })

	// Closing puts the session in closing: any other session request is busy.
	closeCh := p.callAsync2(MethodSessionClose, map[string]any{"sessionId": id})
	time.Sleep(30 * time.Millisecond)
	resp := p.call(MethodSessionSetMode, map[string]any{"sessionId": id, "modeId": ModePlan})
	if len(resp.Error) == 0 {
		// The close may already have finished and removed the session, which
		// answers ResourceNotFound instead — both prove admission was refused.
		t.Fatalf("set_mode on a closing session succeeded")
	}
	code := resp.errorCode(t)
	if code != CodeSessionBusy && code != CodeResourceNotFound {
		t.Errorf("set_mode on a closing session code = %d, want -32900 or -32002", code)
	}
	mustResult(t, <-first)
	mustResult(t, <-closeCh)
}

// callAsync2 is callAsync discarding the wire id.
func (p *testPeer) callAsync2(method string, params any) <-chan rpcMsg {
	_, ch := p.callAsync(method, params)
	return ch
}
