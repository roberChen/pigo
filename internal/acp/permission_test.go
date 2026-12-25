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

// This file tests the permission adapter and the interaction gate
// (spec-acp-osc §3.9, §4.3): the pending card that precedes the request, the
// fixed option set, the nested outcome mapping with fail-closed handling of
// every malformed shape, the ctx-aware interaction slot and the outbound
// $/cancel_request sent when the waiting run is cancelled.

// captureHostRequest wires a factory that records the HostRequest so the test
// can call the injected Approver / Prompter.
func captureHostRequest(t *testing.T, host agenthost.Host) (HostFactory, <-chan HostRequest) {
	t.Helper()
	ch := make(chan HostRequest, 8)
	factory := func(ctx context.Context, req HostRequest) (agenthost.Host, error) {
		ch <- req
		return host, nil
	}
	return factory, ch
}

// permissionRequestParams decodes a session/request_permission request.
func permissionRequestParams(t *testing.T, m rpcMsg) RequestPermissionRequest {
	t.Helper()
	if m.Method != MethodSessionRequestPermission {
		t.Fatalf("server request method = %q, want %q", m.Method, MethodSessionRequestPermission)
	}
	var out RequestPermissionRequest
	if err := json.Unmarshal(m.Params, &out); err != nil {
		t.Fatalf("decode request_permission params: %v (%s)", err, m.Params)
	}
	return out
}

// approveInRun calls ApproveTool from inside the scripted run and returns the
// decision/error over channels.
func approveInRun(h *fakeHost, approver agenthost.Approver, req agenthost.PermissionRequest) (<-chan agenthost.PermissionDecision, <-chan error) {
	dec := make(chan agenthost.PermissionDecision, 1)
	errCh := make(chan error, 1)
	go func() {
		d, err := approver.ApproveTool(context.Background(), req)
		if err != nil {
			errCh <- err
			return
		}
		dec <- d
	}()
	return dec, errCh
}

func TestPermissionOutcomeMapping(t *testing.T) {
	cases := []struct {
		name       string
		outcome    map[string]any
		wantAllow  bool
		wantAlways bool
	}{
		{"allow_once", map[string]any{"outcome": OutcomeSelected, "optionId": OptionIDAllowOnce}, true, false},
		{"allow_always", map[string]any{"outcome": OutcomeSelected, "optionId": OptionIDAllowAlways}, true, true},
		{"reject_once", map[string]any{"outcome": OutcomeSelected, "optionId": OptionIDRejectOnce}, false, false},
		{"reject_always is a denial", map[string]any{"outcome": OutcomeSelected, "optionId": PermissionRejectAlways}, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			host := newFakeHost()
			factory, reqs := captureHostRequest(t, host)
			p := startPeer(t, factory, nil)
			p.initialize(nil)
			id, _ := newTestSession(t, p, t.TempDir())
			req := <-reqs

			decCh, errCh := make(chan agenthost.PermissionDecision, 1), make(chan error, 1)
			host.mu.Lock()
			host.autoRun = func(h *fakeHost, runID string, _ agenthost.SubmitRequest) {
				d, err := req.Approver.ApproveTool(context.Background(), agenthost.PermissionRequest{
					CallID: "call-1", ToolName: "bash", InputPreview: "rm -rf /tmp/x", Cwd: "/tmp",
				})
				if err != nil {
					errCh <- err
					return
				}
				decCh <- d
				h.endRun(runID, nil)
			}
			host.mu.Unlock()

			promptCh := p.callAsync2(MethodSessionPrompt, promptText(id, "do it"))

			// The pending card is announced before the permission request.
			card := p.nextUpdate()
			if card["sessionUpdate"] != UpdateToolCall {
				t.Fatalf("first update = %v, want the pending tool_call card", card["sessionUpdate"])
			}
			if card["toolCallId"] != "call-1" || card["status"] != ToolStatusPending || card["kind"] != ToolKindExecute {
				t.Errorf("pending card = %+v", card)
			}
			if title, _ := card["title"].(string); !strings.HasPrefix(title, "bash:") {
				t.Errorf("pending card title = %q", title)
			}
			if raw, _ := card["rawInput"].(map[string]any); raw["preview"] != "rm -rf /tmp/x" {
				t.Errorf("pending card rawInput = %v", card["rawInput"])
			}

			srvReq := p.nextServerRequest()
			params := permissionRequestParams(t, srvReq)
			if params.SessionID != id {
				t.Errorf("request_permission sessionId = %q, want %q", params.SessionID, id)
			}
			if params.ToolCall.ToolCallID != "call-1" || params.ToolCall.Status != ToolStatusPending {
				t.Errorf("request_permission toolCall = %+v", params.ToolCall)
			}
			if len(params.Options) != 3 {
				t.Fatalf("options = %+v, want exactly 3", params.Options)
			}
			gotIDs := []string{params.Options[0].OptionID, params.Options[1].OptionID, params.Options[2].OptionID}
			if gotIDs[0] != OptionIDAllowOnce || gotIDs[1] != OptionIDAllowAlways || gotIDs[2] != OptionIDRejectOnce {
				t.Errorf("option ids = %v", gotIDs)
			}
			for _, opt := range params.Options {
				if opt.Kind == PermissionRejectAlways || opt.OptionID == PermissionRejectAlways {
					t.Errorf("reject_always must never be offered: %+v", opt)
				}
			}
			if bad, _ := json.Marshal(params); strings.Contains(string(bad), "reject_always") {
				t.Errorf("request_permission carries reject_always: %s", bad)
			}

			p.respond(srvReq.ID, map[string]any{"outcome": tc.outcome})
			select {
			case d := <-decCh:
				if d.Allow != tc.wantAllow || d.Always != tc.wantAlways {
					t.Errorf("decision = %+v, want Allow=%v Always=%v", d, tc.wantAllow, tc.wantAlways)
				}
			case err := <-errCh:
				t.Fatalf("ApproveTool error: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatalf("ApproveTool did not return")
			}
			mustResult(t, <-promptCh)
		})
	}
}

func TestPermissionMalformedOutcomesFailClosed(t *testing.T) {
	cases := []struct {
		name string
		body map[string]any // nil means an error response instead of a result
	}{
		{"cancelled outcome", map[string]any{"outcome": map[string]any{"outcome": OutcomeCancelled}}},
		{"flat outcome string", map[string]any{"outcome": OptionIDAllowOnce}},
		{"flat selected object", map[string]any{"outcome": "selected", "optionId": OptionIDAllowOnce}},
		{"missing outcome", map[string]any{}},
		{"empty outcome object", map[string]any{"outcome": map[string]any{}}},
		{"selected without optionId", map[string]any{"outcome": map[string]any{"outcome": OutcomeSelected}}},
		{"unknown optionId", map[string]any{"outcome": map[string]any{"outcome": OutcomeSelected, "optionId": "allow_forever"}}},
		{"unknown outcome discriminator", map[string]any{"outcome": map[string]any{"outcome": "weird", "optionId": OptionIDAllowOnce}}},
		{"json-rpc error response", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			host := newFakeHost()
			factory, reqs := captureHostRequest(t, host)
			p := startPeer(t, factory, nil)
			p.initialize(nil)
			id, _ := newTestSession(t, p, t.TempDir())
			req := <-reqs

			errCh := make(chan error, 1)
			host.mu.Lock()
			host.autoRun = func(h *fakeHost, runID string, _ agenthost.SubmitRequest) {
				_, err := req.Approver.ApproveTool(context.Background(), agenthost.PermissionRequest{
					CallID: "call-1", ToolName: "write", InputPreview: "write main.go",
				})
				errCh <- err
				h.endRun(runID, nil)
			}
			host.mu.Unlock()

			promptCh := p.callAsync2(MethodSessionPrompt, promptText(id, "go"))
			_ = p.nextUpdate() // pending card
			srvReq := p.nextServerRequest()
			if tc.body == nil {
				p.respondError(srvReq.ID, CodeInternalError, "peer failed")
			} else {
				p.respond(srvReq.ID, tc.body)
			}
			select {
			case err := <-errCh:
				if err == nil {
					t.Fatalf("ApproveTool accepted a malformed/denied response: %s", tc.name)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("ApproveTool did not return")
			}
			mustResult(t, <-promptCh)
		})
	}
}

func TestPermissionCardAfterToolStartIsPatch(t *testing.T) {
	host := newFakeHost()
	factory, reqs := captureHostRequest(t, host)
	p := startPeer(t, factory, nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())
	req := <-reqs

	startApprove := make(chan struct{})
	host.mu.Lock()
	host.autoRun = func(h *fakeHost, runID string, _ agenthost.SubmitRequest) {
		h.emit(agenthost.ToolStart{RunID: runID, ID: "call-9", Name: "bash", Input: map[string]any{"command": "ls"}})
		go func() {
			<-startApprove
			_, _ = req.Approver.ApproveTool(context.Background(), agenthost.PermissionRequest{
				CallID: "call-9", ToolName: "bash", InputPreview: "ls",
			})
		}()
	}
	host.mu.Unlock()

	promptCh := p.callAsync2(MethodSessionPrompt, promptText(id, "go"))

	first := p.nextUpdate()
	if first["sessionUpdate"] != UpdateToolCall || first["status"] != ToolStatusInProgress {
		t.Fatalf("first update = %+v, want the in_progress tool_call", first)
	}
	// The card exists now: the permission request patches it, never announcing
	// a second tool_call.
	close(startApprove)
	second := p.nextUpdate()
	if second["sessionUpdate"] != UpdateToolCallUpdate || second["status"] != ToolStatusPending || second["toolCallId"] != "call-9" {
		t.Fatalf("second update = %+v, want a pending tool_call_update", second)
	}
	srvReq := p.nextServerRequest()
	p.respond(srvReq.ID, map[string]any{"outcome": map[string]any{"outcome": OutcomeSelected, "optionId": OptionIDRejectOnce}})
	host.endRun("run-1", nil)
	mustResult(t, <-promptCh)
}

func TestCancelSendsCancelRequestForPendingInteraction(t *testing.T) {
	host := newFakeHost()
	host.cancelDone = make(chan struct{})
	factory, reqs := captureHostRequest(t, host)
	p := startPeer(t, factory, nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())
	req := <-reqs

	errCh := make(chan error, 1)
	host.mu.Lock()
	host.autoRun = func(h *fakeHost, runID string, _ agenthost.SubmitRequest) {
		// The run ends when the host is told to cancel; the permission wait
		// itself is ended by the adapter's own outbound cancellation.
		go func() {
			<-h.cancelDone
			h.endRun(runID, nil)
		}()
		_, err := req.Approver.ApproveTool(context.Background(), agenthost.PermissionRequest{
			CallID: "call-1", ToolName: "bash", InputPreview: "rm",
		})
		errCh <- err
	}
	host.mu.Unlock()

	promptCh := p.callAsync2(MethodSessionPrompt, promptText(id, "go"))
	_ = p.nextUpdate()              // pending card
	srvReq := p.nextServerRequest() // the permission request stays unanswered

	// session/cancel: the run is cancelled, the permission wait's ctx is
	// cancelled and the client gets a best-effort $/cancel_request naming the
	// outbound permission request id.
	p.notify(MethodSessionCancel, map[string]any{"sessionId": id})

	select {
	case err := <-errCh:
		if err == nil {
			t.Fatalf("ApproveTool accepted the cancelled wait")
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("ApproveTool did not return after cancel")
	}

	var cancelReqID string
	found := false
	for i := 0; i < 8; i++ {
		m, ok := p.nextNote(500 * time.Millisecond)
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
		cancelReqID = strings.TrimSpace(string(note.RequestID))
		found = true
		break
	}
	if !found {
		t.Fatalf("no $/cancel_request was sent for the pending permission request")
	}
	if cancelReqID != strings.TrimSpace(string(srvReq.ID)) {
		t.Errorf("$/cancel_request requestId = %s, want the outbound permission id %s", cancelReqID, srvReq.ID)
	}

	resp := <-promptCh
	mustResult(t, resp)
	if got := resp.stopReason(t); got != StopReasonCancelled {
		t.Errorf("stopReason = %q, want cancelled", got)
	}
	// A late answer to the cancelled request is dropped without breaking the
	// connection.
	p.respond(srvReq.ID, map[string]any{"outcome": map[string]any{"outcome": OutcomeSelected, "optionId": OptionIDAllowOnce}})
	auth := p.call(MethodAuthenticate, map[string]any{})
	mustResult(t, auth)
}

func TestPermissionWithoutConnectionFailsClosed(t *testing.T) {
	// An approver whose session has no connection must refuse without hanging.
	srv := &Server{opts: Options{}}
	sess := newSession(srv, "id", "/tmp")
	sess.conn = nil
	a := &acpApprover{sess: sess}
	_, err := a.ApproveTool(context.Background(), agenthost.PermissionRequest{CallID: "c", ToolName: "bash"})
	if err == nil {
		t.Fatalf("ApproveTool without a session/connection must fail")
	}
}

func TestPermissionClosedConnectionFailsClosed(t *testing.T) {
	host := newFakeHost()
	factory, reqs := captureHostRequest(t, host)
	p := startPeer(t, factory, nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())
	req := <-reqs

	errCh := make(chan error, 1)
	host.mu.Lock()
	host.autoRun = func(h *fakeHost, runID string, _ agenthost.SubmitRequest) {
		_, err := req.Approver.ApproveTool(context.Background(), agenthost.PermissionRequest{
			CallID: "call-1", ToolName: "bash", InputPreview: "rm",
		})
		errCh <- err
	}
	host.mu.Unlock()

	promptCh := p.callAsync2(MethodSessionPrompt, promptText(id, "go"))
	_ = p.nextUpdate()
	_ = p.nextServerRequest()
	// Drop the connection without answering: the pending call must fail closed.
	_ = p.c2sW.Close()

	select {
	case err := <-errCh:
		if err == nil {
			t.Fatalf("ApproveTool must fail when the connection closes")
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("ApproveTool did not fail after the connection closed")
	}
	// The response cannot be delivered once the connection is gone; the handler
	// goroutine unwinds and the server shutdown settles the session.
	_ = promptCh
}

// TestOrphanInteractionIsRefusedNotHung covers the registration race the cancel
// sweep cannot see: the run's waiter is already settled when the outbound
// request is registered (the sweep ran while the request was on the wire, or
// the run ended before the adapter recorded it). With no timeout by design
// (spec §3.9) such an interaction would wait forever, so registration must
// withdraw it at once and fail closed.
func TestOrphanInteractionIsRefusedNotHung(t *testing.T) {
	host := newFakeHost()
	factory, reqs := captureHostRequest(t, host)
	p := startPeer(t, factory, nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())
	req := <-reqs

	// A complete run that ends on its own: afterwards there is no active
	// waiter left in the session.
	host.mu.Lock()
	host.autoRun = func(h *fakeHost, runID string, _ agenthost.SubmitRequest) { h.endRun(runID, nil) }
	host.mu.Unlock()
	promptCh := p.callAsync2(MethodSessionPrompt, promptText(id, "go"))
	mustResult(t, <-promptCh)

	errCh := make(chan error, 1)
	go func() {
		_, err := req.Approver.ApproveTool(context.Background(), agenthost.PermissionRequest{
			CallID: "call-orphan", ToolName: "bash", InputPreview: "rm",
		})
		errCh <- err
	}()
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatalf("an orphan permission request was granted")
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("an orphan permission request hung instead of failing closed")
	}
	// Nothing reached the wire: the refusal happens before the card and before
	// the outbound request, so the editor is not asked about a run that is gone.
	select {
	case m := <-p.reqs:
		t.Fatalf("an orphan permission request was sent to the client: %s", m.Method)
	default:
	}
	// The same rule holds for the question tool.
	qErr := make(chan error, 1)
	go func() {
		_, err := req.Prompter.Ask(context.Background(), agentcore.AskRequest{
			Questions: []agentcore.AskQuestion{{Question: "Q"}},
		})
		qErr <- err
	}()
	select {
	case err := <-qErr:
		if err == nil {
			t.Fatalf("an orphan question was answered")
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("an orphan question hung instead of failing closed")
	}
}

// ---------------------------------------------------------------------------
// interactionGate
// ---------------------------------------------------------------------------

func TestInteractionGateSerializes(t *testing.T) {
	g := newInteractionGate()
	release, err := g.Acquire(context.Background())
	if err != nil {
		t.Fatalf("first Acquire: %v", err)
	}

	acquired := make(chan func(), 1)
	go func() {
		r, err := g.Acquire(context.Background())
		if err != nil {
			t.Errorf("second Acquire: %v", err)
			return
		}
		acquired <- r
	}()

	select {
	case <-acquired:
		t.Fatalf("second Acquire succeeded while the slot was held")
	case <-time.After(50 * time.Millisecond):
	}

	release()
	release() // idempotent
	select {
	case r := <-acquired:
		r()
	case <-time.After(5 * time.Second):
		t.Fatalf("second Acquire did not proceed after the release")
	}
}

func TestInteractionGateCancelWakesWaiter(t *testing.T) {
	g := newInteractionGate()
	release, err := g.Acquire(context.Background())
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	defer release()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := g.Acquire(ctx)
		done <- err
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Acquire error = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("cancelled Acquire did not return")
	}
	// The cancelled waiter must not have consumed the slot or the waiters cap.
	release()
	release2, err := g.Acquire(context.Background())
	if err != nil {
		t.Fatalf("Acquire after a cancelled waiter: %v", err)
	}
	release2()
}

func TestInteractionGateWaiterCap(t *testing.T) {
	g := newInteractionGate()
	release, err := g.Acquire(context.Background())
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}

	var wg sync.WaitGroup
	acquiredCh := make(chan func(), g.maxWaiters)
	for i := 0; i < g.maxWaiters; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := g.Acquire(context.Background())
			if err != nil {
				t.Errorf("waiter Acquire: %v", err)
				return
			}
			acquiredCh <- r
		}()
	}
	// Wait until all maxWaiters are parked on the slot.
	waitFor(t, "the waiters to park", func() bool {
		g.mu.Lock()
		defer g.mu.Unlock()
		return g.waiters == g.maxWaiters
	})
	// One more is refused (fail-closed) instead of queueing forever.
	if _, err := g.Acquire(context.Background()); !errors.Is(err, errInteractionQueueFull) {
		t.Fatalf("Acquire past the waiter cap = %v, want errInteractionQueueFull", err)
	}
	release()
	for i := 0; i < g.maxWaiters; i++ {
		select {
		case r := <-acquiredCh:
			r()
		case <-time.After(5 * time.Second):
			t.Fatalf("parked waiter %d never acquired the slot", i)
		}
	}
	wg.Wait()
}

func TestInteractionGatePreCancelledCtx(t *testing.T) {
	g := newInteractionGate()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := g.Acquire(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Acquire with a cancelled ctx = %v, want context.Canceled", err)
	}
	// The slot is still free.
	release, err := g.Acquire(context.Background())
	if err != nil {
		t.Fatalf("Acquire after a pre-cancelled attempt: %v", err)
	}
	release()
}

var _ = agentcore.ThinkingOff
