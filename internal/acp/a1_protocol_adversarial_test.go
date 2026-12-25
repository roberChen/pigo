package acp

// This file implements independent adversarial tests for the ACP server surface
// (spec-acp-osc §3.1–§3.4, §4.1, §4.2, §8.1): inbound concurrency while a
// handler waits on an outbound request, the strict wire shape (no internal Go
// types, update-before-response ordering), the session/new build lifecycle
// (loading admission, $/cancel_request vs session/cancel, pre-allocated id,
// factory request contents, MCP validation, failure cleanup).
//
// It is deliberately separate from the implementation's own tests so a
// regression cannot be masked by editing one file.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
// raw wire recorder: every byte the server writes, unparsed
// ---------------------------------------------------------------------------

type rawRecorder struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (r *rawRecorder) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.buf.Write(p)
}

func (r *rawRecorder) lines() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	raw := strings.TrimRight(r.buf.String(), "\n")
	if raw == "" {
		return nil
	}
	return strings.Split(raw, "\n")
}

// parsedLines returns every complete line decoded as a JSON object, failing the
// test on any line that is not a JSON object (stdout must be JSON-RPC only).
func (r *rawRecorder) parsedLines(t *testing.T) []map[string]json.RawMessage {
	t.Helper()
	var out []map[string]json.RawMessage
	for i, line := range r.lines() {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal([]byte(trimmed), &obj); err != nil {
			t.Fatalf("stdout line %d is not a JSON object: %q (%v)", i, trimmed, err)
		}
		out = append(out, obj)
	}
	return out
}

// rawClient drives a real Server over pipes and keeps the raw output.
type rawClient struct {
	t      *testing.T
	inW    *io.PipeWriter
	rec    *rawRecorder
	nextID int64
	writeM sync.Mutex
}

func startRawClient(t *testing.T, factory HostFactory, mutate func(*Options)) *rawClient {
	t.Helper()
	inR, inW := io.Pipe()
	rec := &rawRecorder{}
	opts := Options{Version: "test-version", Factory: factory, CloseGrace: 500 * time.Millisecond}
	if mutate != nil {
		mutate(&opts)
	}
	srv, err := NewServer(opts)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ctx, inR, rec) }()
	c := &rawClient{t: t, inW: inW, rec: rec}
	t.Cleanup(func() {
		cancel()
		_ = inW.Close()
		select {
		case <-served:
		case <-time.After(3 * time.Second):
			t.Errorf("raw server did not stop")
		}
	})
	return c
}

func (c *rawClient) send(v any) {
	c.t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		c.t.Fatalf("marshal: %v", err)
	}
	c.writeM.Lock()
	defer c.writeM.Unlock()
	if _, err := c.inW.Write(append(raw, '\n')); err != nil {
		c.t.Fatalf("write to server: %v", err)
	}
}

// request sends one request and returns its raw id.
func (c *rawClient) request(method string, params any) json.RawMessage {
	c.t.Helper()
	c.writeM.Lock()
	c.nextID++
	id := c.nextID
	c.writeM.Unlock()
	rawID, _ := json.Marshal(id)
	msg := map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(rawID), "method": method}
	if params != nil {
		msg["params"] = params
	}
	c.send(msg)
	return rawID
}

func (c *rawClient) notify(method string, params any) {
	c.t.Helper()
	msg := map[string]any{"jsonrpc": "2.0", "method": method}
	if params != nil {
		msg["params"] = params
	}
	c.send(msg)
}

// waitLine polls the recorded output until a line matches pred. It returns the
// 1-based line index and the decoded object.
func (c *rawClient) waitLine(what string, pred func(obj map[string]json.RawMessage) bool) (int, map[string]json.RawMessage) {
	c.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for i, obj := range c.rec.parsedLines(c.t) {
			if pred(obj) {
				return i + 1, obj
			}
		}
		time.Sleep(2 * time.Millisecond)
	}
	c.t.Fatalf("timed out waiting for %s; output so far:\n%s", what, strings.Join(c.rec.lines(), "\n"))
	return 0, nil
}

// waitResponse waits for the response whose id raw-equals rawID.
func (c *rawClient) waitResponse(rawID json.RawMessage, what string) map[string]json.RawMessage {
	c.t.Helper()
	want := strings.TrimSpace(string(rawID))
	_, obj := c.waitLine(what, func(o map[string]json.RawMessage) bool {
		_, isReq := o["method"]
		id, hasID := o["id"]
		if isReq || !hasID {
			return false
		}
		return strings.TrimSpace(string(id)) == want
	})
	return obj
}

// call performs one request and returns its response object.
func (c *rawClient) call(method string, params any) map[string]json.RawMessage {
	c.t.Helper()
	return c.waitResponse(c.request(method, params), "the response to "+method)
}

func responseJSON(t *testing.T, obj map[string]json.RawMessage) string {
	t.Helper()
	if raw, ok := obj["result"]; ok {
		return string(raw)
	}
	if raw, ok := obj["error"]; ok {
		return string(raw)
	}
	t.Fatalf("message has neither result nor error: %v", obj)
	return ""
}

func errorCodeOf(t *testing.T, obj map[string]json.RawMessage) int {
	t.Helper()
	raw, ok := obj["error"]
	if !ok {
		t.Fatalf("expected an error response, got %s", responseJSON(t, obj))
	}
	var e struct {
		Code int `json:"code"`
	}
	if err := json.Unmarshal(raw, &e); err != nil {
		t.Fatalf("error is not a JSON-RPC error object: %s", raw)
	}
	return e.Code
}

// ---------------------------------------------------------------------------
// wire discipline
// ---------------------------------------------------------------------------

// TestA1WireShapeAndNoInternalTypesLeak walks one session through the whole
// protocol surface while recording every byte the server writes: each line must
// be one JSON-RPC 2.0 message with only the legal top-level members, the
// update payloads must carry exactly the schema fields (never a Go type name or
// an internal struct dump), and nothing internal may appear anywhere on stdout.
func TestA1WireShapeAndNoInternalTypesLeak(t *testing.T) {
	host := newFakeHost()
	factory, reqs := captureHostRequest(t, host)
	c := startRawClient(t, factory, nil)

	init := c.call(MethodInitialize, map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{
		"elicitation": map[string]any{"form": map[string]any{}},
		"session":     map[string]any{"notices": map[string]any{}},
	}})
	if _, bad := init["error"]; bad {
		t.Fatalf("initialize failed: %s", responseJSON(t, init))
	}
	newRaw := c.request(MethodSessionNew, map[string]any{"cwd": t.TempDir(), "mcpServers": []any{}})
	newResp := c.waitResponse(newRaw, "session/new")
	if _, bad := newResp["error"]; bad {
		t.Fatalf("session/new failed: %s", responseJSON(t, newResp))
	}
	var newOut NewSessionResponse
	if err := json.Unmarshal(newResp["result"], &newOut); err != nil {
		t.Fatalf("decode session/new: %v", err)
	}
	sessionID := newOut.SessionID
	req := <-reqs

	// Kick off a prompt that uses permission + tool + thinking + notice + usage.
	promptRaw := c.request(MethodSessionPrompt, map[string]any{
		"sessionId": sessionID,
		"prompt":    []map[string]any{{"type": "text", "text": "wire"}},
	})
	waitFor(t, "the prompt to reach the host", func() bool { return host.submitCount() == 1 })
	runID := "run-1"
	host.emit(agenthost.RunStarted{RunID: runID, Prompt: "wire"})
	host.emit(agenthost.ThinkingDelta{RunID: runID, Text: "weigh"})
	host.emit(agenthost.TextDelta{RunID: runID, Delta: "hel"})
	host.emit(agenthost.ToolStart{RunID: runID, ID: "call-1", Name: "bash", Input: map[string]any{"command": "ls"}})
	host.emit(agenthost.ToolEnd{RunID: runID, ID: "call-1", OK: true, Result: "a\nb"})
	host.emit(agenthost.Telemetry{RunID: runID, Ev: agentcore.TelemetryEvent{ContextTokens: 10, ContextWindow: 100}})
	host.emit(agenthost.Notice{Text: "heads up"})

	// A permission round trip from inside the run: answer it once it arrives.
	permErr := make(chan error, 1)
	go func() {
		_, err := req.Approver.ApproveTool(context.Background(), agenthost.PermissionRequest{
			CallID: "call-2", ToolName: "write", InputPreview: "write x",
		})
		permErr <- err
	}()
	_, permReq := c.waitLine("the permission request", func(o map[string]json.RawMessage) bool {
		var method string
		if raw, ok := o["method"]; ok {
			_ = json.Unmarshal(raw, &method)
		}
		_, hasID := o["id"]
		return method == MethodSessionRequestPermission && hasID
	})
	select {
	case err := <-permErr:
		t.Fatalf("the permission wait returned before it was answered: %v", err)
	default:
	}
	c.send(map[string]any{
		"jsonrpc": "2.0",
		"id":      json.RawMessage(permReq["id"]),
		"result":  map[string]any{"outcome": map[string]any{"outcome": OutcomeSelected, "optionId": OptionIDAllowOnce}},
	})
	select {
	case err := <-permErr:
		if err != nil {
			t.Fatalf("permission with allow_once returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("the permission answer was not delivered")
	}

	host.emit(agenthost.TurnEnd{
		RunID: runID,
		Message: agentcore.AssistantMessage{
			RoleField:  "assistant",
			Content:    agentcore.ContentList{agentcore.NewTextContent("hello")},
			StopReason: agentcore.StopReasonEndTurn,
		},
	})
	host.endRun(runID, nil)
	resp := c.waitResponse(promptRaw, "the prompt response")
	if raw, ok := resp["error"]; ok {
		t.Fatalf("prompt failed: %s", raw)
	}

	objs := c.rec.parsedLines(t)
	if len(objs) == 0 {
		t.Fatalf("no output recorded")
	}
	allowedUpdateKeys := map[string]map[string]bool{
		UpdateAgentMessageChunk: {"sessionUpdate": true, "content": true, "messageId": true},
		UpdateAgentThoughtChunk: {"sessionUpdate": true, "content": true, "messageId": true},
		UpdateToolCall:          {"sessionUpdate": true, "toolCallId": true, "title": true, "kind": true, "status": true, "rawInput": true, "locations": true, "content": true},
		UpdateToolCallUpdate:    {"sessionUpdate": true, "toolCallId": true, "title": true, "kind": true, "status": true, "rawInput": true, "locations": true, "content": true},
		UpdateUsage:             {"sessionUpdate": true, "used": true, "size": true},
		UpdateNotice:            {"sessionUpdate": true, "severity": true, "title": true},
		UpdateCurrentMode:       {"sessionUpdate": true, "currentModeId": true},
	}
	for i, obj := range objs {
		raw, _ := json.Marshal(obj)
		for _, forbidden := range []string{
			"promptWaiter", "HostRequest", "CancelDetailed", "agentHost", "agenthost",
			"acpApprover", "acpPrompter", "interactionGate", "json.RawMessage", "Go struct", "internal/",
		} {
			if strings.Contains(string(raw), forbidden) {
				t.Errorf("line %d leaks %q: %s", i+1, forbidden, raw)
			}
		}
		if string(obj["jsonrpc"]) != `"2.0"` {
			t.Errorf("line %d jsonrpc = %s, want \"2.0\": %s", i+1, obj["jsonrpc"], raw)
		}
		methodRaw, hasMethod := obj["method"]
		_, hasID := obj["id"]
		switch {
		case hasMethod && hasID:
			// server-initiated request: only the two interactive methods.
			var method string
			_ = json.Unmarshal(methodRaw, &method)
			if method != MethodSessionRequestPermission && method != MethodElicitationCreate {
				t.Errorf("line %d unexpected server request %q", i+1, method)
			}
			for k := range obj {
				if k != "jsonrpc" && k != "id" && k != "method" && k != "params" {
					t.Errorf("line %d server request has unexpected member %q", i+1, k)
				}
			}
		case hasMethod:
			var method string
			_ = json.Unmarshal(methodRaw, &method)
			if method != MethodSessionUpdate && method != MethodCancelRequest {
				t.Errorf("line %d unexpected notification %q: %s", i+1, method, raw)
			}
			for k := range obj {
				if k != "jsonrpc" && k != "method" && k != "params" {
					t.Errorf("line %d notification has unexpected member %q", i+1, k)
				}
			}
			if method == MethodSessionUpdate {
				var params struct {
					SessionID string                     `json:"sessionId"`
					Update    map[string]json.RawMessage `json:"update"`
				}
				if err := json.Unmarshal(obj["params"], &params); err != nil {
					t.Errorf("line %d bad session/update params: %s", i+1, obj["params"])
					continue
				}
				if params.SessionID != sessionID {
					t.Errorf("line %d session/update sessionId = %q, want %q", i+1, params.SessionID, sessionID)
				}
				var kind string
				_ = json.Unmarshal(params.Update["sessionUpdate"], &kind)
				allowed, ok := allowedUpdateKeys[kind]
				if !ok {
					t.Errorf("line %d unexpected sessionUpdate %q", i+1, kind)
					continue
				}
				for k, v := range params.Update {
					if !allowed[k] {
						t.Errorf("line %d %s has unexpected member %q = %s", i+1, kind, k, v)
					}
				}
			}
		default:
			// response: exactly one of result/error, plus id.
			_, hasResult := obj["result"]
			_, hasError := obj["error"]
			if hasResult == hasError {
				t.Errorf("line %d response has result=%v error=%v: %s", i+1, hasResult, hasError, raw)
			}
			if !hasID {
				t.Errorf("line %d response has no id: %s", i+1, raw)
			}
			for k := range obj {
				if k != "jsonrpc" && k != "id" && k != "result" && k != "error" {
					t.Errorf("line %d response has unexpected member %q", i+1, k)
				}
			}
		}
	}

	// The permission request itself must stream the pending tool card first, use
	// the fixed option set and never offer reject_always.
	var sawPermission bool
	for _, obj := range objs {
		if string(obj["method"]) != `"`+MethodSessionRequestPermission+`"` {
			continue
		}
		sawPermission = true
		var params RequestPermissionRequest
		if err := json.Unmarshal(obj["params"], &params); err != nil {
			t.Fatalf("decode permission params: %v", err)
		}
		if params.SessionID != sessionID {
			t.Errorf("permission sessionId = %q, want %q", params.SessionID, sessionID)
		}
		if params.ToolCall.ToolCallID != "call-2" || params.ToolCall.Status != ToolStatusPending {
			t.Errorf("permission toolCall = %+v", params.ToolCall)
		}
		if len(params.Options) != 3 {
			t.Fatalf("permission options = %+v, want the fixed three", params.Options)
		}
		ids := []string{params.Options[0].OptionID, params.Options[1].OptionID, params.Options[2].OptionID}
		want := []string{OptionIDAllowOnce, OptionIDAllowAlways, OptionIDRejectOnce}
		for i := range want {
			if ids[i] != want[i] {
				t.Errorf("option %d = %q, want %q", i, ids[i], want[i])
			}
		}
		for _, opt := range params.Options {
			if opt.OptionID == PermissionRejectAlways {
				t.Errorf("reject_always must never be offered")
			}
		}
	}
	if !sawPermission {
		t.Fatalf("no session/request_permission was recorded")
	}
}

// TestA1UpdatesPrecedePromptResponse asserts the wire order: every session/update
// of a run (including the Done-time card cleanup) is written before the
// session/prompt response.
func TestA1UpdatesPrecedePromptResponse(t *testing.T) {
	host := newFakeHost()
	c := startRawClient(t, factoryReturning(host), nil)
	c.call(MethodInitialize, map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}})
	newResp := c.call(MethodSessionNew, map[string]any{"cwd": t.TempDir()})
	var out NewSessionResponse
	if err := json.Unmarshal(newResp["result"], &out); err != nil {
		t.Fatalf("decode session/new: %v", err)
	}
	promptRaw := c.request(MethodSessionPrompt, map[string]any{
		"sessionId": out.SessionID,
		"prompt":    []map[string]any{{"type": "text", "text": "order"}},
	})
	waitFor(t, "submit", func() bool { return host.submitCount() == 1 })

	host.emit(agenthost.TextDelta{RunID: "run-1", Delta: "one"})
	host.emit(agenthost.ToolStart{RunID: "run-1", ID: "open-call", Name: "bash", Input: map[string]any{"command": "sleep"}})
	host.emit(agenthost.TurnEnd{
		RunID:   "run-1",
		Message: agentcore.AssistantMessage{Content: agentcore.ContentList{agentcore.NewTextContent("one")}, StopReason: agentcore.StopReasonEndTurn},
	})
	// Done closes the still-open card with a failed update, then settles.
	host.endRun("run-1", nil)

	respIdx, _ := c.waitLine("the prompt response", func(o map[string]json.RawMessage) bool {
		id, hasID := o["id"]
		_, isReq := o["method"]
		return hasID && !isReq && strings.TrimSpace(string(id)) == strings.TrimSpace(string(promptRaw))
	})
	objs := c.rec.parsedLines(t)
	if len(objs) < respIdx {
		t.Fatalf("recorded %d lines, response claimed index %d", len(objs), respIdx)
	}
	// Every session/update for this session must sit before the response line.
	lastUpdate := 0
	for i, obj := range objs[:respIdx-1] {
		if string(obj["method"]) == `"`+MethodSessionUpdate+`"` {
			lastUpdate = i + 1
		}
	}
	if lastUpdate == 0 {
		t.Fatalf("no session/update arrived before the prompt response")
	}
	// After the response there must be no further update for this turn.
	for i := respIdx; i < len(objs); i++ {
		if string(objs[i]["method"]) == `"`+MethodSessionUpdate+`"` {
			t.Errorf("session/update written after the prompt response at line %d", i+1)
		}
	}
	// And the response error/result check: it must be end_turn.
	var result struct {
		StopReason string `json:"stopReason"`
	}
	if err := json.Unmarshal(objs[respIdx-1]["result"], &result); err != nil {
		t.Fatalf("prompt result: %v", err)
	}
	if result.StopReason != StopReasonEndTurn {
		t.Errorf("stopReason = %q, want end_turn", result.StopReason)
	}
}

// ---------------------------------------------------------------------------
// inbound concurrency
// ---------------------------------------------------------------------------

// TestA1InboundRequestsNotBlockedByPendingOutbound pins the core transport rule
// (spec §3.1): a session/prompt handler waiting on an outbound
// session/request_permission must not stop the read loop from answering other
// inbound requests or delivering the outbound response.
func TestA1InboundRequestsNotBlockedByPendingOutbound(t *testing.T) {
	var mu sync.Mutex
	var hosts []*fakeHost
	requests := make(chan HostRequest, 8)
	factory := factoryFunc(func(ctx context.Context, req HostRequest) (agenthost.Host, error) {
		h := newFakeHost()
		mu.Lock()
		hosts = append(hosts, h)
		mu.Unlock()
		requests <- req
		return h, nil
	})
	p := startPeer(t, factory, nil)
	p.initialize(nil)
	id, _ := newTestSession(t, p, t.TempDir())
	req := <-requests
	mu.Lock()
	first := hosts[0]
	mu.Unlock()

	permErr := make(chan error, 1)
	first.mu.Lock()
	first.autoRun = func(h *fakeHost, runID string, _ agenthost.SubmitRequest) {
		_, err := req.Approver.ApproveTool(context.Background(), agenthost.PermissionRequest{
			CallID: "call-block", ToolName: "bash", InputPreview: "rm -rf",
		})
		permErr <- err
		h.emit(agenthost.TurnEnd{RunID: runID, Message: agentcore.AssistantMessage{
			Content: agentcore.ContentList{agentcore.NewTextContent("done")}, StopReason: agentcore.StopReasonEndTurn}})
		h.endRun(runID, nil)
	}
	first.mu.Unlock()

	promptCh := p.callAsync2(MethodSessionPrompt, promptText(id, "go"))
	_ = p.nextUpdate()               // pending tool card
	permReq := p.nextServerRequest() // blocked on the client's answer

	// While the prompt handler is parked on the outbound call, unrelated inbound
	// requests must still be answered promptly.
	authDone := make(chan rpcMsg, 1)
	go func() { authDone <- p.call(MethodAuthenticate, map[string]any{}) }()
	select {
	case m := <-authDone:
		mustResult(t, m)
	case <-time.After(2 * time.Second):
		t.Fatalf("authenticate was blocked behind the pending permission request")
	}

	newDone := p.callAsync2(MethodSessionNew, map[string]any{"cwd": t.TempDir()})
	select {
	case m := <-newDone:
		mustResult(t, m)
	case <-time.After(2 * time.Second):
		t.Fatalf("session/new was blocked behind the pending permission request")
	}

	modeDone := p.callAsync2(MethodSessionSetMode, map[string]any{"sessionId": id, "modeId": ModePlan})
	select {
	case m := <-modeDone:
		mustResult(t, m)
	case <-time.After(2 * time.Second):
		t.Fatalf("session/set_mode was blocked behind the pending permission request")
	}

	// Answering the outbound request must still be read by the same loop.
	p.respond(permReq.ID, map[string]any{"outcome": map[string]any{"outcome": OutcomeSelected, "optionId": OptionIDAllowOnce}})
	select {
	case err := <-permErr:
		if err != nil {
			t.Fatalf("permission with allow_once returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("the permission answer was never delivered while the prompt handler waited")
	}
	resp := <-promptCh
	mustResult(t, resp)
	if got := resp.stopReason(t); got != StopReasonEndTurn {
		t.Errorf("stopReason = %q, want end_turn", got)
	}
	mu.Lock()
	n := len(hosts)
	mu.Unlock()
	if n != 2 {
		t.Errorf("factory built %d hosts, want 2", n)
	}
}

// ---------------------------------------------------------------------------
// session/new lifecycle
// ---------------------------------------------------------------------------

// TestA1PromptAndConfigDuringLoadingAreBusy pins the loading admission rule
// (spec §4.2): while session/new's factory is still building, every session
// request for that id other than close is -32900.
func TestA1PromptAndConfigDuringLoadingAreBusy(t *testing.T) {
	entered := make(chan HostRequest, 1)
	release := make(chan struct{})
	factory := factoryFunc(func(ctx context.Context, req HostRequest) (agenthost.Host, error) {
		entered <- req
		select {
		case <-release:
			return newFakeHost(), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	p := startPeer(t, factory, nil)
	p.initialize(nil)

	newCh := p.callAsync2(MethodSessionNew, map[string]any{"cwd": t.TempDir()})
	var req HostRequest
	select {
	case req = <-entered:
	case <-time.After(3 * time.Second):
		t.Fatalf("the factory was never called")
	}

	for _, tc := range []struct {
		name   string
		method string
		params map[string]any
	}{
		{"prompt", MethodSessionPrompt, promptText(req.SessionID, "hi")},
		{"set_mode", MethodSessionSetMode, map[string]any{"sessionId": req.SessionID, "modeId": ModePlan}},
		{"set_config_option", MethodSessionSetConfigOption, map[string]any{"sessionId": req.SessionID, "configId": ConfigIDThinking, "value": ThinkingLow}},
	} {
		resp := p.call(tc.method, tc.params)
		if got := resp.errorCode(t); got != CodeSessionBusy {
			t.Errorf("%s while loading: code = %d, want -32900 (%s)", tc.name, got, resp.errorMessage(t))
		}
	}
	// authenticate is not a session request and stays available.
	mustResult(t, p.call(MethodAuthenticate, map[string]any{}))

	close(release)
	resp := <-newCh
	mustResult(t, resp)
}

// TestA1CancelRequestAbortsSessionNewBuild pins spec §3.1/§3.4: a
// $/cancel_request naming the in-flight session/new cancels the factory context
// and answers -32800, and the loading placeholder is gone afterwards.
func TestA1CancelRequestAbortsSessionNewBuild(t *testing.T) {
	entered := make(chan HostRequest, 1)
	cancelled := make(chan struct{}, 1)
	factory := factoryFunc(func(ctx context.Context, req HostRequest) (agenthost.Host, error) {
		entered <- req
		<-ctx.Done()
		cancelled <- struct{}{}
		return nil, ctx.Err()
	})
	p := startPeer(t, factory, nil)
	p.initialize(nil)

	newID, newCh := p.callAsync(MethodSessionNew, map[string]any{"cwd": t.TempDir()})
	var req HostRequest
	select {
	case req = <-entered:
	case <-time.After(3 * time.Second):
		t.Fatalf("the factory was never called")
	}

	p.notify(MethodCancelRequest, map[string]any{"requestId": json.RawMessage(newID)})

	resp := <-newCh
	if got := resp.errorCode(t); got != CodeRequestCancelled {
		t.Fatalf("session/new after $/cancel_request: code = %d, want -32800 (%s)", got, resp.errorMessage(t))
	}
	select {
	case <-cancelled:
	case <-time.After(3 * time.Second):
		t.Fatalf("the factory context was not cancelled by $/cancel_request")
	}

	// The placeholder is gone: close is idempotent, and a prompt names an
	// unknown session rather than a busy or hung one.
	mustResult(t, p.call(MethodSessionClose, map[string]any{"sessionId": req.SessionID}))
	promptResp := p.call(MethodSessionPrompt, promptText(req.SessionID, "hi"))
	if got := promptResp.errorCode(t); got != CodeResourceNotFound {
		t.Errorf("prompt after a cancelled build: code = %d, want -32002", got)
	}
}

// TestA1SessionCancelDoesNotAbortNewBuild pins spec §3.4: session/cancel is a
// prompt-turn cancel and must not abort a loading build (only close,
// $/cancel_request or a dropped connection may).
func TestA1SessionCancelDoesNotAbortNewBuild(t *testing.T) {
	entered := make(chan HostRequest, 1)
	release := make(chan struct{})
	factory := factoryFunc(func(ctx context.Context, req HostRequest) (agenthost.Host, error) {
		entered <- req
		select {
		case <-release:
			return newFakeHost(), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	p := startPeer(t, factory, nil)
	p.initialize(nil)

	newCh := p.callAsync2(MethodSessionNew, map[string]any{"cwd": t.TempDir()})
	var req HostRequest
	select {
	case req = <-entered:
	case <-time.After(3 * time.Second):
		t.Fatalf("the factory was never called")
	}
	// Both the real id and an unrelated one: neither may abort the build.
	p.notify(MethodSessionCancel, map[string]any{"sessionId": req.SessionID})
	p.notify(MethodSessionCancel, map[string]any{"sessionId": "20260101-000000-000000-ffffffff"})
	time.Sleep(40 * time.Millisecond)
	close(release)

	resp := <-newCh
	mustResult(t, resp)
	var out NewSessionResponse
	if err := json.Unmarshal(resp.Result, &out); err != nil {
		t.Fatalf("decode session/new: %v", err)
	}
	if out.SessionID != req.SessionID {
		t.Errorf("sessionId = %q, want the pre-allocated %q", out.SessionID, req.SessionID)
	}
}

// TestA1NewPassesPreallocatedIDAndRequestDetails pins the HostRequest contract
// (spec §4.1, D3): the factory receives the very id session/new returns, the
// cleaned cwd, the converted MCP servers, ReadOnly and both interaction
// adapters.
func TestA1NewPassesPreallocatedIDAndRequestDetails(t *testing.T) {
	dir := t.TempDir()
	sub := dir + "/sub"
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	host := newFakeHost()
	factory, reqs := captureHostRequest(t, host)
	p := startPeer(t, factory, func(o *Options) { o.ReadOnly = false })
	p.initialize(nil)

	resp := p.call(MethodSessionNew, map[string]any{
		"cwd": sub + "/../sub/.",
		"mcpServers": []map[string]any{
			{"name": "local", "command": "/bin/echo", "args": []string{"hi"}, "env": []map[string]any{{"name": "K", "value": "V"}}},
			{"name": "typed", "type": "stdio", "command": "/bin/true"},
			{"name": "remote-http", "type": "http", "url": "https://example.invalid/mcp", "headers": []map[string]any{{"name": "Authorization", "value": "Bearer x"}}},
			{"name": "remote-sse", "type": "sse", "url": "http://127.0.0.1:1/sse"},
		},
	})
	mustResult(t, resp)
	var out NewSessionResponse
	if err := json.Unmarshal(resp.Result, &out); err != nil {
		t.Fatalf("decode session/new: %v", err)
	}
	req := <-reqs
	if req.SessionID != out.SessionID {
		t.Errorf("HostRequest.SessionID = %q, but session/new answered %q", req.SessionID, out.SessionID)
	}
	if req.Resume {
		t.Errorf("session/new must not ask for a resume")
	}
	if req.Cwd != sub {
		t.Errorf("HostRequest.Cwd = %q, want the cleaned %q", req.Cwd, sub)
	}
	if req.ReadOnly {
		t.Errorf("HostRequest.ReadOnly = true, want false")
	}
	if req.Approver == nil || req.Prompter == nil {
		t.Errorf("HostRequest adapters = %v/%v, want both non-nil", req.Approver, req.Prompter)
	}
	if len(req.MCPServers) != 4 {
		t.Fatalf("HostRequest.MCPServers = %+v, want 4", req.MCPServers)
	}
	want := []struct {
		name      string
		transport string
		command   string
		url       string
	}{
		{"local", "", "/bin/echo", ""},
		{"typed", "", "/bin/true", ""},
		{"remote-http", "", "", "https://example.invalid/mcp"},
		{"remote-sse", "sse", "", "http://127.0.0.1:1/sse"},
	}
	for i, w := range want {
		got := req.MCPServers[i]
		if got.Name != w.name || got.Transport != w.transport || got.Command != w.command || got.URL != w.url {
			t.Errorf("MCPServers[%d] = %+v, want name=%q transport=%q command=%q url=%q", i, got, w.name, w.transport, w.command, w.url)
		}
	}
	if req.MCPServers[0].Env["K"] != "V" || len(req.MCPServers[0].Args) != 1 {
		t.Errorf("stdio server env/args = %+v", req.MCPServers[0])
	}
	if req.MCPServers[2].Headers["Authorization"] != "Bearer x" {
		t.Errorf("http server headers = %+v", req.MCPServers[2].Headers)
	}

	// A read-only server passes ReadOnly=true through to the factory.
	p2, reqs2 := startReadOnlyPeer(t)
	p2.initialize(nil)
	resp = p2.call(MethodSessionNew, map[string]any{"cwd": t.TempDir()})
	mustResult(t, resp)
	if got := (<-reqs2).ReadOnly; !got {
		t.Errorf("--read-only HostRequest.ReadOnly = false, want true")
	}
}

// TestA1NewRejectsUnsupportedFieldsAndBadMCP pins the session/new validation
// matrix (spec §3.4): the three capability-gated seeds pigo does not implement,
// a bad cwd, and every malformed MCP definition are InvalidParams before any
// host is built.
func TestA1NewRejectsUnsupportedFieldsAndBadMCP(t *testing.T) {
	cwd := t.TempDir()
	file := cwd + "/plain.txt"
	if err := writeFile(file, "x"); err != nil {
		t.Fatalf("write file: %v", err)
	}
	built := 0
	factory := factoryFunc(func(ctx context.Context, req HostRequest) (agenthost.Host, error) {
		built++
		return newFakeHost(), nil
	})
	p := startPeer(t, factory, nil)
	p.initialize(nil)

	cases := []struct {
		name    string
		params  map[string]any
		wantSub string
	}{
		{"additionalDirectories", map[string]any{"cwd": cwd, "additionalDirectories": []string{"/tmp"}}, "additionalDirectories"},
		{"systemPrompt", map[string]any{"cwd": cwd, "systemPrompt": map[string]any{"mode": "append", "content": "x"}}, "systemPrompt"},
		{"configOptions", map[string]any{"cwd": cwd, "configOptions": []map[string]any{{"id": "mode", "value": "plan"}}}, "configOptions"},
		{"relative cwd", map[string]any{"cwd": "relative/dir"}, "cwd"},
		{"missing cwd", map[string]any{}, "cwd"},
		{"nonexistent cwd", map[string]any{"cwd": cwd + "/nope"}, "cwd"},
		{"cwd is a file", map[string]any{"cwd": file}, "cwd"},
		{"mcp missing name", map[string]any{"cwd": cwd, "mcpServers": []map[string]any{{"command": "/bin/true"}}}, "name"},
		{"mcp bad name", map[string]any{"cwd": cwd, "mcpServers": []map[string]any{{"name": "bad name", "command": "/bin/true"}}}, "name"},
		{"mcp duplicate name", map[string]any{"cwd": cwd, "mcpServers": []map[string]any{
			{"name": "a", "command": "/bin/true"}, {"name": "a", "command": "/bin/false"},
		}}, "duplicate"},
		{"mcp stdio without command", map[string]any{"cwd": cwd, "mcpServers": []map[string]any{{"name": "a"}}}, "command"},
		{"mcp command and url", map[string]any{"cwd": cwd, "mcpServers": []map[string]any{{"name": "a", "command": "/bin/true", "url": "https://x"}}}, "mutually exclusive"},
		{"mcp unknown type", map[string]any{"cwd": cwd, "mcpServers": []map[string]any{{"name": "a", "type": "websocket", "url": "ws://x"}}}, "unsupported type"},
		{"mcp http without url", map[string]any{"cwd": cwd, "mcpServers": []map[string]any{{"name": "a", "type": "http"}}}, "url"},
		{"mcp http bad scheme", map[string]any{"cwd": cwd, "mcpServers": []map[string]any{{"name": "a", "type": "http", "url": "ftp://x"}}}, "http"},
		{"mcp env without name", map[string]any{"cwd": cwd, "mcpServers": []map[string]any{
			{"name": "a", "command": "/bin/true", "env": []map[string]any{{"value": "v"}}},
		}}, "env"},
		{"mcp header without name", map[string]any{"cwd": cwd, "mcpServers": []map[string]any{
			{"name": "a", "type": "http", "url": "https://x", "headers": []map[string]any{{"value": "v"}}},
		}}, "header"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := p.call(MethodSessionNew, tc.params)
			if len(resp.Error) == 0 {
				t.Fatalf("session/new accepted %v: %s", tc.params, resp.Result)
			}
			if got := resp.errorCode(t); got != CodeInvalidParams {
				t.Fatalf("code = %d, want -32602 (%s)", got, resp.errorMessage(t))
			}
			if tc.wantSub != "" && !strings.Contains(strings.ToLower(resp.errorMessage(t)), strings.ToLower(tc.wantSub)) {
				t.Errorf("error message %q does not mention %q", resp.errorMessage(t), tc.wantSub)
			}
		})
	}
	if built != 0 {
		t.Errorf("the factory was called %d times for invalid session/new requests, want 0", built)
	}
}

// TestA1NewConcurrentDistinctSessions pins that concurrent session/new requests
// each get their own placeholder and id without blocking one another.
func TestA1NewConcurrentDistinctSessions(t *testing.T) {
	var mu sync.Mutex
	built := 0
	factory := factoryFunc(func(ctx context.Context, req HostRequest) (agenthost.Host, error) {
		time.Sleep(5 * time.Millisecond)
		mu.Lock()
		built++
		mu.Unlock()
		return newFakeHost(), nil
	})
	p := startPeer(t, factory, nil)
	p.initialize(nil)

	const n = 5
	chans := make([]<-chan rpcMsg, n)
	for i := range chans {
		chans[i] = p.callAsync2(MethodSessionNew, map[string]any{"cwd": t.TempDir()})
	}
	seen := make(map[string]bool, n)
	for i, ch := range chans {
		select {
		case m := <-ch:
			mustResult(t, m)
			var out NewSessionResponse
			if err := json.Unmarshal(m.Result, &out); err != nil {
				t.Fatalf("session/new %d decode: %v", i, err)
			}
			if seen[out.SessionID] {
				t.Fatalf("session/new %d reused id %q", i, out.SessionID)
			}
			seen[out.SessionID] = true
		case <-time.After(5 * time.Second):
			t.Fatalf("session/new %d timed out", i)
		}
	}
	if built != n {
		t.Errorf("factory built %d hosts, want %d", built, n)
	}
}

// TestA1FactoryErrorCleansPlaceholderAndMapsCode pins the failure path
// (spec §3.4): a factory error is -32603 (a context error -32800), the loading
// placeholder is removed, and later requests for that id are ResourceNotFound.
func TestA1FactoryErrorCleansPlaceholderAndMapsCode(t *testing.T) {
	sentID := make(chan string, 4)
	factory := factoryFunc(func(ctx context.Context, req HostRequest) (agenthost.Host, error) {
		sentID <- req.SessionID
		return nil, errors.New("assembly exploded")
	})
	p := startPeer(t, factory, nil)
	p.initialize(nil)

	resp := p.call(MethodSessionNew, map[string]any{"cwd": t.TempDir()})
	if got := resp.errorCode(t); got != CodeInternalError {
		t.Fatalf("factory error code = %d, want -32603", got)
	}
	if !strings.Contains(resp.errorMessage(t), "assembly exploded") {
		t.Errorf("error message = %q, want it to carry the factory failure", resp.errorMessage(t))
	}
	id := <-sentID
	if got := p.call(MethodSessionPrompt, promptText(id, "hi")).errorCode(t); got != CodeResourceNotFound {
		t.Errorf("prompt on a failed build: code = %d, want -32002", got)
	}
	// Closing a never-published id is idempotent.
	mustResult(t, p.call(MethodSessionClose, map[string]any{"sessionId": id}))

	// A factory returning a context error maps to -32800.
	cancelFactory := factoryFunc(func(ctx context.Context, req HostRequest) (agenthost.Host, error) {
		return nil, context.Canceled
	})
	p2 := startPeer(t, cancelFactory, nil)
	p2.initialize(nil)
	resp = p2.call(MethodSessionNew, map[string]any{"cwd": t.TempDir()})
	if got := resp.errorCode(t); got != CodeRequestCancelled {
		t.Fatalf("factory context.Canceled code = %d, want -32800", got)
	}
}

// TestA1CancelRequestUnknownIDProducesNoOutput pins that a $/cancel_request
// naming no in-flight request and no pending interaction is ignored without any
// response or crash.
func TestA1CancelRequestUnknownIDProducesNoOutput(t *testing.T) {
	host := newFakeHost()
	p := startPeer(t, factoryReturning(host), nil)
	p.initialize(nil)
	_ = newTestSessionForPeers(t, p)

	p.notify(MethodCancelRequest, map[string]any{"requestId": 987654})
	p.notify(MethodCancelRequest, map[string]any{"requestId": "not-a-request"})
	p.notify(MethodCancelRequest, map[string]any{"requestId": nil})
	// The connection is still healthy and emits no error frames.
	mustResult(t, p.call(MethodAuthenticate, map[string]any{}))
	if m, ok := p.nextNote(60 * time.Millisecond); ok {
		t.Fatalf("a stray message was written for an unknown $/cancel_request: %s", m.Method)
	}
}

// newTestSessionForPeers runs session/new over p using a fresh temp dir.
func newTestSessionForPeers(t *testing.T, p *testPeer) string {
	t.Helper()
	id, _ := newTestSession(t, p, t.TempDir())
	return id
}

// startReadOnlyPeer starts a peer with Options.ReadOnly set and returns the
// factory request channel so a test can assert what the factory was told.
func startReadOnlyPeer(t *testing.T) (*testPeer, <-chan HostRequest) {
	t.Helper()
	host := newFakeHost()
	factory, reqs := captureHostRequest(t, host)
	p := startPeer(t, factory, func(o *Options) { o.ReadOnly = true })
	return p, reqs
}
