package acp

// This file tests the inactive half of the A2 session lifecycle (spec-acp-osc
// §3.4, §3.7, §4.1, §4.4) over a real connection: session/load rebuilds a
// persisted session, replays its history before the response, and only then
// publishes it; session/resume rebuilds it without a replay; the loading
// placeholder refuses every concurrent session request; $/cancel_request and
// session/close abort a build and clean up.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	sessionstore "github.com/roberChen/pigo/internal/session"
)

// seedPersisted writes one session file into store and returns its header. The
// header carries a created-at an hour before updatedAt so a listing test can
// tell the two apart.
func seedPersisted(t *testing.T, store *sessionstore.Store, id, cwd, title string, updatedAt time.Time, msgs agentcore.MessageList) sessionstore.SessionHeader {
	t.Helper()
	hdr := sessionstore.SessionHeader{
		ID:        id,
		CreatedAt: updatedAt.Add(-time.Hour),
		UpdatedAt: updatedAt,
		Cwd:       cwd,
		Title:     title,
	}
	if err := store.Save(hdr, msgs); err != nil {
		t.Fatalf("seed session %s: %v", id, err)
	}
	return hdr
}

// withStore pins one test store onto the server options.
func withStore(store *sessionstore.Store) func(*Options) {
	return func(o *Options) { o.Store = store }
}

// newTestStore opens a throwaway session store.
func newTestStore(t *testing.T) *sessionstore.Store {
	t.Helper()
	store, err := sessionstore.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	return store
}

// drainUpdates reads every session/update notification that has already arrived
// and decodes its update object. The server writes every replay update before
// the response on the same connection, so once a response has been received the
// updates are already queued; the short wait only covers the reader goroutine.
func drainUpdates(t *testing.T, p *testPeer, wait time.Duration) []map[string]any {
	t.Helper()
	var out []map[string]any
	deadline := time.Now().Add(wait)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return out
		}
		m, ok := p.nextNote(remaining)
		if !ok {
			return out
		}
		if m.Method != MethodSessionUpdate {
			continue
		}
		var params struct {
			Update map[string]any `json:"update"`
		}
		if err := json.Unmarshal(m.Params, &params); err != nil {
			t.Fatalf("bad session/update params: %v", err)
		}
		out = append(out, params.Update)
	}
}

// updateKinds collects the sessionUpdate discriminator of each update.
func updateKinds(updates []map[string]any) []string {
	out := make([]string, 0, len(updates))
	for _, u := range updates {
		kind, _ := u["sessionUpdate"].(string)
		out = append(out, kind)
	}
	return out
}

// decodeSessionIDData reads the data.sessionId payload of a -32002 error.
func decodeSessionIDData(t *testing.T, resp rpcMsg) string {
	t.Helper()
	var data struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(resp.errorData(t), &data); err != nil {
		t.Fatalf("decode error data: %v (%s)", err, resp.errorData(t))
	}
	return data.SessionID
}

// loadReportHistory is the conversation several load tests replay: a user turn,
// one of each harness-injected user turn, an assistant turn with thinking, text
// and a tool call, a paired tool result, a compaction checkpoint and a final
// unpaired tool call.
func loadReportHistory() agentcore.MessageList {
	return agentcore.MessageList{
		agentcore.UserMessage{Content: agentcore.ContentList{agentcore.TextContent{Text: "hello"}}},
		agentcore.UserMessage{Origin: agentcore.UserMessageOriginSubAgentReport, Content: agentcore.ContentList{agentcore.TextContent{Text: "sub-agent report"}}},
		agentcore.UserMessage{Origin: agentcore.UserMessageOriginHookGuidance, Content: agentcore.ContentList{agentcore.TextContent{Text: "hook guidance"}}},
		agentcore.UserMessage{Origin: agentcore.UserMessageOriginGoalContinuation, Content: agentcore.ContentList{agentcore.TextContent{Text: "keep going"}}},
		agentcore.AssistantMessage{Content: agentcore.ContentList{
			agentcore.ThinkingContent{Thinking: "weigh"},
			agentcore.TextContent{Text: "hi"},
			agentcore.ToolCallContent{ID: "c1", Name: "bash", Arguments: json.RawMessage(`{"command":"ls"}`)},
		}},
		agentcore.ToolResultMessage{ToolCallID: "c1", ToolName: "bash", Content: agentcore.ContentList{agentcore.TextContent{Text: "a\nb"}}},
		agentcore.CompactionMessage{Summary: "earlier turns"},
		agentcore.AssistantMessage{Content: agentcore.ContentList{
			agentcore.ToolCallContent{ID: "c2", Name: "read", Arguments: json.RawMessage(`{"path":"x.go"}`)},
		}},
	}
}

// TestLoadInactiveReplaysHistoryBeforeResponse pins spec §3.4/§3.7: the
// session/load response is written after every replayed session/update, the
// message kinds match the replay table, synthetic user turns are replayed and
// the compaction checkpoint is skipped.
func TestLoadInactiveReplaysHistoryBeforeResponse(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	id := "20260101-000000-000000-load0001"
	seedPersisted(t, store, id, cwd, "", time.Now().UTC(), nil)

	host := newFakeHost()
	host.setHistory(loadReportHistory())
	factory, reqs := captureHostRequest(t, host)
	c := startRawClient(t, factory, withStore(store))
	c.call(MethodInitialize, map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}})

	rawID := c.request(MethodSessionLoad, map[string]any{"sessionId": id, "cwd": cwd, "mcpServers": []any{}})
	resp := c.waitResponse(rawID, "session/load")
	if _, bad := resp["error"]; bad {
		t.Fatalf("session/load failed: %s", responseJSON(t, resp))
	}
	assertKeys(t, "session/load", topLevelKeys(t, resp, "session/load"), []string{"configOptions", "modes"})
	var out LoadSessionResponse
	if err := json.Unmarshal(resp["result"], &out); err != nil {
		t.Fatalf("decode session/load: %v", err)
	}
	if out.Modes == nil || out.Modes.CurrentModeID != ModeDefault {
		t.Errorf("modes = %+v, want the default mode", out.Modes)
	}
	if len(out.ConfigOptions) == 0 {
		t.Errorf("configOptions are empty")
	}

	// The factory was asked to resume the persisted session in the request cwd,
	// with a fresh Approver/Prompter for the new host.
	select {
	case req := <-reqs:
		if !req.Resume {
			t.Errorf("HostRequest.Resume = false, want true for session/load")
		}
		if req.SessionID != id || req.Cwd != cwd {
			t.Errorf("HostRequest = {%q, %q}, want {%q, %q}", req.SessionID, req.Cwd, id, cwd)
		}
		if req.Approver == nil || req.Prompter == nil {
			t.Errorf("HostRequest approver/prompter = %v/%v, want both set", req.Approver, req.Prompter)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("the factory was never called")
	}

	// Every session/update for this session must appear before the response line.
	lines := c.rec.parsedLines(t)
	respIdx := -1
	var kinds []string
	updateIdx := -1
	for i, obj := range lines {
		if raw, ok := obj["id"]; ok && strings.TrimSpace(string(raw)) == strings.TrimSpace(string(rawID)) {
			respIdx = i
			continue
		}
		var method string
		if raw, ok := obj["method"]; ok {
			_ = json.Unmarshal(raw, &method)
		}
		if method != MethodSessionUpdate {
			continue
		}
		var params struct {
			SessionID string         `json:"sessionId"`
			Update    map[string]any `json:"update"`
		}
		if err := json.Unmarshal(obj["params"], &params); err != nil {
			t.Fatalf("bad session/update params: %v", err)
		}
		if params.SessionID != id {
			continue
		}
		updateIdx = i
		kind, _ := params.Update["sessionUpdate"].(string)
		kinds = append(kinds, kind)
	}
	if respIdx < 0 {
		t.Fatalf("the response line was not found in the recorded output")
	}
	if updateIdx > respIdx {
		t.Fatalf("a replayed update appeared after the response (update %d, response %d)", updateIdx, respIdx)
	}
	want := []string{
		UpdateUserMessageChunk, // hello
		UpdateUserMessageChunk, // subagent_report
		UpdateUserMessageChunk, // hook_guidance
		UpdateUserMessageChunk, // goal_continuation
		UpdateAgentThoughtChunk,
		UpdateAgentMessageChunk,
		UpdateToolCall,       // c1
		UpdateToolCallUpdate, // c1 completed
		UpdateToolCall,       // c2 (unfinished)
		UpdateToolCallUpdate, // c2 failed at end of history
	}
	if len(kinds) != len(want) {
		t.Fatalf("replayed %d updates %v, want %d %v", len(kinds), kinds, len(want), want)
	}
	for i := range want {
		if kinds[i] != want[i] {
			t.Fatalf("replayed kinds = %v, want %v", kinds, want)
		}
	}
	// The compaction checkpoint produced nothing, which is the deliberate
	// deviation recorded in replay.go (no session.compaction capability).
	for i, k := range kinds {
		if strings.Contains(k, "compact") {
			t.Errorf("update %d has the compaction kind %q, want it skipped", i, k)
		}
	}
}

// TestResumeInactiveDoesNotReplay pins spec §3.4: session/resume rebuilds the
// session without writing any history, and the session is serviceable
// afterwards.
func TestResumeInactiveDoesNotReplay(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	id := "20260101-000000-000000-resu0001"
	seedPersisted(t, store, id, cwd, "", time.Now().UTC(), nil)

	host := newFakeHost()
	host.setHistory(loadReportHistory())
	factory, reqs := captureHostRequest(t, host)
	p := startPeer(t, factory, withStore(store))
	p.initialize(nil)

	resp := p.call(MethodSessionResume, map[string]any{"sessionId": id, "cwd": cwd})
	mustResult(t, resp)
	var out ResumeSessionResponse
	if err := json.Unmarshal(resp.Result, &out); err != nil {
		t.Fatalf("decode session/resume: %v", err)
	}
	if out.Modes == nil || out.Modes.CurrentModeID != ModeDefault {
		t.Errorf("modes = %+v", out.Modes)
	}
	if len(out.ConfigOptions) == 0 {
		t.Errorf("configOptions are empty")
	}
	if got := drainUpdates(t, p, 30*time.Millisecond); len(got) != 0 {
		t.Errorf("session/resume wrote %d session/update notifications, want none", len(got))
	}
	select {
	case req := <-reqs:
		if !req.Resume || req.SessionID != id || req.Cwd != cwd {
			t.Errorf("HostRequest = %+v, want a resume of %q in %q", req, id, cwd)
		}
	default:
		t.Fatalf("the factory was never called")
	}
	// The session is published as idle and serviceable.
	waitFor(t, "the resumed session to be idle", func() bool {
		sess := p.server.findSession(id)
		return sess != nil && sess.runStateString() == "idle"
	})
	mustResult(t, p.call(MethodSessionResume, map[string]any{"sessionId": id, "cwd": cwd}))
}

// TestLoadValidation pins the shared argument validation of session/load and
// session/resume (spec §3.4): the id syntax, the capability-gated fields, the
// cwd and the client MCP definitions.
func TestLoadValidation(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	id := "20260101-000000-000000-valid001"
	seedPersisted(t, store, id, cwd, "", time.Now().UTC(), nil)
	p := startPeer(t, factoryReturning(newFakeHost()), withStore(store))
	p.initialize(nil)

	filePath := filepath.Join(cwd, "file.txt")
	if err := os.WriteFile(filePath, []byte("x"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	cases := []struct {
		name   string
		method string
		params map[string]any
	}{
		{"load: missing sessionId", MethodSessionLoad, map[string]any{"cwd": cwd}},
		{"load: unsafe sessionId", MethodSessionLoad, map[string]any{"sessionId": "../evil", "cwd": cwd}},
		{"load: relative cwd", MethodSessionLoad, map[string]any{"sessionId": id, "cwd": "relative/path"}},
		{"load: missing cwd", MethodSessionLoad, map[string]any{"sessionId": id}},
		{"load: cwd is a file", MethodSessionLoad, map[string]any{"sessionId": id, "cwd": filePath}},
		{"load: cwd does not exist", MethodSessionLoad, map[string]any{"sessionId": id, "cwd": filepath.Join(cwd, "nope")}},
		{"load: additionalDirectories", MethodSessionLoad, map[string]any{"sessionId": id, "cwd": cwd, "additionalDirectories": []string{"/tmp"}}},
		{"load: systemPrompt", MethodSessionLoad, map[string]any{"sessionId": id, "cwd": cwd, "systemPrompt": map[string]any{"mode": "replace", "content": "x"}}},
		{"load: configOptions", MethodSessionLoad, map[string]any{"sessionId": id, "cwd": cwd, "configOptions": []map[string]any{{"configId": "mode", "value": "plan"}}}},
		{"load: bad MCP server", MethodSessionLoad, map[string]any{"sessionId": id, "cwd": cwd, "mcpServers": []map[string]any{{"name": "x", "type": "websocket", "url": "http://x"}}}},
		{"resume: unsafe sessionId", MethodSessionResume, map[string]any{"sessionId": "a/b", "cwd": cwd}},
		{"resume: additionalDirectories", MethodSessionResume, map[string]any{"sessionId": id, "cwd": cwd, "additionalDirectories": []string{"/tmp"}}},
		{"resume: bad cwd", MethodSessionResume, map[string]any{"sessionId": id, "cwd": "rel"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mustErrorCode(t, p.call(tc.method, tc.params), CodeInvalidParams)
		})
	}
}

// TestLoadResumeSessionLookupErrors pins the lookup errors of spec §3.4: an
// unknown session is -32002 with data.sessionId, a sub-agent transcript is
// -32602 and a persisted cwd that disagrees with the request is -32602.
func TestLoadResumeSessionLookupErrors(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	other := t.TempDir()

	unknown := "20260101-000000-000000-absent01"
	sub := "20260101-000000-000000-subagent"
	subHdr := sessionstore.SessionHeader{
		ID: sub, Cwd: cwd, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(), SubAgent: "explorer",
	}
	if err := store.Save(subHdr, nil); err != nil {
		t.Fatalf("seed sub-agent: %v", err)
	}
	movedID := "20260101-000000-000000-moved001"
	seedPersisted(t, store, movedID, other, "", time.Now().UTC(), nil)

	p := startPeer(t, factoryReturning(newFakeHost()), withStore(store))
	p.initialize(nil)

	for _, method := range []string{MethodSessionLoad, MethodSessionResume} {
		t.Run(method+"/unknown", func(t *testing.T) {
			resp := p.call(method, map[string]any{"sessionId": unknown, "cwd": cwd})
			mustErrorCode(t, resp, CodeResourceNotFound)
			if got := decodeSessionIDData(t, resp); got != unknown {
				t.Errorf("data.sessionId = %q, want %q", got, unknown)
			}
		})
		t.Run(method+"/sub-agent", func(t *testing.T) {
			mustErrorCode(t, p.call(method, map[string]any{"sessionId": sub, "cwd": cwd}), CodeInvalidParams)
		})
		t.Run(method+"/cwd mismatch", func(t *testing.T) {
			mustErrorCode(t, p.call(method, map[string]any{"sessionId": movedID, "cwd": cwd}), CodeInvalidParams)
		})
	}
}

// TestLoadAcceptsLegacyEmptyCwd pins spec §3.4: an old session whose header has
// no recorded cwd accepts the request cwd and hands it to the host, which adopts
// it (spec §4.1 buildBinding).
func TestLoadAcceptsLegacyEmptyCwd(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	id := "20260101-000000-000000-legacy01"
	hdr := sessionstore.SessionHeader{ID: id, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
	if err := store.Save(hdr, nil); err != nil {
		t.Fatalf("seed legacy session: %v", err)
	}
	host := newFakeHost()
	factory, reqs := captureHostRequest(t, host)
	p := startPeer(t, factory, withStore(store))
	p.initialize(nil)

	mustResult(t, p.call(MethodSessionLoad, map[string]any{"sessionId": id, "cwd": cwd}))
	req := <-reqs
	if req.Cwd != cwd {
		t.Errorf("HostRequest.Cwd = %q, want the request cwd %q", req.Cwd, cwd)
	}
	if !req.Resume {
		t.Errorf("HostRequest.Resume = false, want true")
	}
}

// TestLoadValidatesMCPServerInjection pins spec §4.4: the client servers a load
// names reach the host factory as converted mcp.ServerConfig values.
func TestLoadValidatesMCPServerInjection(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	id := "20260101-000000-000000-mcp00001"
	seedPersisted(t, store, id, cwd, "", time.Now().UTC(), nil)
	host := newFakeHost()
	factory, reqs := captureHostRequest(t, host)
	p := startPeer(t, factory, withStore(store))
	p.initialize(nil)

	resp := p.call(MethodSessionLoad, map[string]any{
		"sessionId": id,
		"cwd":       cwd,
		"mcpServers": []map[string]any{
			{"name": "local", "command": "/bin/echo", "args": []string{"hi"}, "env": []map[string]any{{"name": "A", "value": "1"}}},
			{"name": "remote", "type": "sse", "url": "https://example.test/sse", "headers": []map[string]any{{"name": "X-K", "value": "v"}}},
		},
	})
	mustResult(t, resp)
	req := <-reqs
	if len(req.MCPServers) != 2 {
		t.Fatalf("HostRequest.MCPServers = %+v, want two servers", req.MCPServers)
	}
	byName := map[string]int{}
	for i, srv := range req.MCPServers {
		byName[srv.Name] = i
	}
	local := req.MCPServers[byName["local"]]
	if local.Command != "/bin/echo" || len(local.Args) != 1 || local.Args[0] != "hi" || local.Env["A"] != "1" {
		t.Errorf("local server = %+v", local)
	}
	remote := req.MCPServers[byName["remote"]]
	if remote.URL != "https://example.test/sse" || remote.Transport != MCPTypeSSE || remote.Headers["X-K"] != "v" {
		t.Errorf("remote server = %+v", remote)
	}
}

// TestLoadLoadingPlaceholderRejectsConcurrentRequests pins spec §3.4: while an
// inactive load is building its host the placeholder answers every other
// session request with -32900 (not -32002), and session/list does not show it.
func TestLoadLoadingPlaceholderRejectsConcurrentRequests(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	id := "20260101-000000-000000-busy0001"
	seedPersisted(t, store, id, cwd, "", time.Now().UTC(), nil)

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	factory := factoryFunc(func(ctx context.Context, req HostRequest) (agenthost.Host, error) {
		entered <- struct{}{}
		select {
		case <-release:
			return newFakeHost(), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	p := startPeer(t, factory, withStore(store))
	p.initialize(nil)

	loadCh := p.callAsync2(MethodSessionLoad, map[string]any{"sessionId": id, "cwd": cwd})
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatalf("the factory was never called")
	}

	busy := []struct {
		name   string
		method string
		params map[string]any
	}{
		{"second load", MethodSessionLoad, map[string]any{"sessionId": id, "cwd": cwd}},
		{"resume", MethodSessionResume, map[string]any{"sessionId": id, "cwd": cwd}},
		{"prompt", MethodSessionPrompt, promptText(id, "hi")},
		{"set_mode", MethodSessionSetMode, map[string]any{"sessionId": id, "modeId": ModePlan}},
		{"set_config_option", MethodSessionSetConfigOption, map[string]any{"sessionId": id, "configId": ConfigIDMode, "value": ModePlan}},
		{"set_title", MethodSessionSetTitle, map[string]any{"sessionId": id, "title": "x"}},
	}
	for _, tc := range busy {
		t.Run(tc.name, func(t *testing.T) {
			mustErrorCode(t, p.call(tc.method, tc.params), CodeSessionBusy)
		})
	}

	// session/list never shows a loading placeholder.
	listResp := p.call(MethodSessionList, map[string]any{})
	mustResult(t, listResp)
	var page ListSessionsResponse
	if err := json.Unmarshal(listResp.Result, &page); err != nil {
		t.Fatalf("decode session/list: %v", err)
	}
	for _, row := range page.Sessions {
		if row.SessionID == id {
			t.Errorf("session/list listed the loading placeholder %q", id)
		}
	}

	close(release)
	mustResult(t, <-loadCh)
}

// TestLoadCancelRequestAbortsBuild pins spec §3.1/§3.4: $/cancel_request naming
// the in-flight session/load cancels the factory context, answers -32800 and
// tears the loading placeholder down.
func TestLoadCancelRequestAbortsBuild(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	id := "20260101-000000-000000-cancel01"
	seedPersisted(t, store, id, cwd, "", time.Now().UTC(), nil)

	entered := make(chan HostRequest, 1)
	cancelled := make(chan struct{}, 1)
	factory := factoryFunc(func(ctx context.Context, req HostRequest) (agenthost.Host, error) {
		entered <- req
		<-ctx.Done()
		cancelled <- struct{}{}
		return nil, ctx.Err()
	})
	p := startPeer(t, factory, withStore(store))
	p.initialize(nil)

	rawID, ch := p.callAsync(MethodSessionLoad, map[string]any{"sessionId": id, "cwd": cwd})
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatalf("the factory was never called")
	}
	p.notify(MethodCancelRequest, map[string]any{"requestId": json.RawMessage(rawID)})
	resp := <-ch
	mustErrorCode(t, resp, CodeRequestCancelled)
	select {
	case <-cancelled:
	case <-time.After(3 * time.Second):
		t.Fatalf("the factory context was not cancelled")
	}
	// The placeholder is gone: the id is unknown to prompts again and closing it
	// is the idempotent success of a non-active session.
	if sess := p.server.findSession(id); sess != nil {
		t.Errorf("the loading placeholder %q is still in the session table", id)
	}
	mustErrorCode(t, p.call(MethodSessionPrompt, promptText(id, "hi")), CodeResourceNotFound)
	mustResult(t, p.call(MethodSessionClose, map[string]any{"sessionId": id}))
}

// TestResumeCancelRequestAbortsBuild is the same contract for session/resume.
func TestResumeCancelRequestAbortsBuild(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	id := "20260101-000000-000000-cancel02"
	seedPersisted(t, store, id, cwd, "", time.Now().UTC(), nil)

	entered := make(chan struct{}, 1)
	factory := factoryFunc(func(ctx context.Context, req HostRequest) (agenthost.Host, error) {
		entered <- struct{}{}
		<-ctx.Done()
		return nil, ctx.Err()
	})
	p := startPeer(t, factory, withStore(store))
	p.initialize(nil)

	rawID, ch := p.callAsync(MethodSessionResume, map[string]any{"sessionId": id, "cwd": cwd})
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatalf("the factory was never called")
	}
	p.notify(MethodCancelRequest, map[string]any{"requestId": json.RawMessage(rawID)})
	mustErrorCode(t, <-ch, CodeRequestCancelled)
	if sess := p.server.findSession(id); sess != nil {
		t.Errorf("the loading placeholder %q is still in the session table", id)
	}
}

// TestLoadCloseDuringBuildCleansUp pins spec §3.4: session/close on a loading
// placeholder cancels the build, waits for the placeholder teardown and answers
// {} while the load answers -32800.
func TestLoadCloseDuringBuildCleansUp(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	id := "20260101-000000-000000-close001"
	seedPersisted(t, store, id, cwd, "", time.Now().UTC(), nil)

	entered := make(chan struct{}, 1)
	factory := factoryFunc(func(ctx context.Context, req HostRequest) (agenthost.Host, error) {
		entered <- struct{}{}
		<-ctx.Done()
		return nil, ctx.Err()
	})
	p := startPeer(t, factory, withStore(store))
	p.initialize(nil)

	loadCh := p.callAsync2(MethodSessionLoad, map[string]any{"sessionId": id, "cwd": cwd})
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatalf("the factory was never called")
	}
	mustResult(t, p.call(MethodSessionClose, map[string]any{"sessionId": id}))
	mustErrorCode(t, <-loadCh, CodeRequestCancelled)
	if sess := p.server.findSession(id); sess != nil {
		t.Errorf("the placeholder %q survived the close", id)
	}
	mustErrorCode(t, p.call(MethodSessionPrompt, promptText(id, "hi")), CodeResourceNotFound)
}

// TestLoadFactoryFailureCleansUp pins spec §3.4: a factory failure answers
// -32603 (not -32800) and removes the placeholder.
func TestLoadFactoryFailureCleansUp(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	id := "20260101-000000-000000-fail0001"
	seedPersisted(t, store, id, cwd, "", time.Now().UTC(), nil)

	factory := factoryFunc(func(ctx context.Context, req HostRequest) (agenthost.Host, error) {
		return nil, os.ErrPermission
	})
	p := startPeer(t, factory, withStore(store))
	p.initialize(nil)

	mustErrorCode(t, p.call(MethodSessionLoad, map[string]any{"sessionId": id, "cwd": cwd}), CodeInternalError)
	if sess := p.server.findSession(id); sess != nil {
		t.Errorf("the placeholder %q survived the factory failure", id)
	}
}

// TestResumeFactoryFailureCleansUp is the same contract for session/resume.
func TestResumeFactoryFailureCleansUp(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	id := "20260101-000000-000000-fail0002"
	seedPersisted(t, store, id, cwd, "", time.Now().UTC(), nil)
	factory := factoryFunc(func(ctx context.Context, req HostRequest) (agenthost.Host, error) {
		return nil, os.ErrPermission
	})
	p := startPeer(t, factory, withStore(store))
	p.initialize(nil)
	mustErrorCode(t, p.call(MethodSessionResume, map[string]any{"sessionId": id, "cwd": cwd}), CodeInternalError)
	if sess := p.server.findSession(id); sess != nil {
		t.Errorf("the placeholder %q survived the factory failure", id)
	}
}

// TestLoadPublishesServiceableSession pins the tail of the inactive load: after
// the response the session is idle, its pump is running and requests are served.
func TestLoadPublishesServiceableSession(t *testing.T) {
	store := newTestStore(t)
	cwd := t.TempDir()
	id := "20260101-000000-000000-serve001"
	seedPersisted(t, store, id, cwd, "", time.Now().UTC(), nil)

	host := newFakeHost()
	host.setHistory(agentcore.MessageList{
		agentcore.UserMessage{Content: agentcore.ContentList{agentcore.TextContent{Text: "hello"}}},
	})
	p := startPeer(t, factoryReturning(host), withStore(store))
	p.initialize(nil)

	mustResult(t, p.call(MethodSessionLoad, map[string]any{"sessionId": id, "cwd": cwd}))
	_ = drainUpdates(t, p, 20*time.Millisecond)
	sess := p.server.findSession(id)
	if sess == nil {
		t.Fatalf("the loaded session is not in the session table")
	}
	if got := sess.runStateString(); got != "idle" {
		t.Errorf("state after load = %q, want idle", got)
	}
	// A prompt on the loaded session reaches the host (the pump is running and
	// the session is serviceable).
	host.mu.Lock()
	host.autoRun = func(h *fakeHost, runID string, _ agenthost.SubmitRequest) {
		h.emit(turnEndEndTurn(runID, "done"))
		h.endRun(runID, nil)
	}
	host.mu.Unlock()
	respCh := p.callAsync2(MethodSessionPrompt, promptText(id, "again"))
	waitFor(t, "the prompt to reach the resumed host", func() bool { return host.submitCount() == 1 })
	mustResult(t, <-respCh)
}
