package acp

// Wire-shape tests for the response DTOs: the exact set of top-level members
// each method returns (spec-acp-osc §3.2, §3.4, §3.6, §3.11). The spec freezes
// the schema per method and a generated client reacts badly to an unexpected
// member, so these tests pin the member *set*, not just the values the decoded
// DTOs happen to carry. They are also what catches a Go field added to a
// response struct without `omitempty`, or an internal field leaking onto the
// wire — neither of which a decode-into-struct assertion can see.

import (
	"encoding/json"
	"sort"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/agenthost"
)

// topLevelKeys decodes the result object of one response and returns its sorted
// top-level member names. It fails when the method answered an error.
func topLevelKeys(t *testing.T, obj map[string]json.RawMessage, what string) []string {
	t.Helper()
	raw, ok := obj["result"]
	if !ok {
		t.Fatalf("%s answered an error: %s", what, obj["error"])
	}
	trimmed := strings.TrimSpace(string(raw))
	if !strings.HasPrefix(trimmed, "{") {
		t.Fatalf("%s result is not an object: %s", what, trimmed)
	}
	var decoded map[string]json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &decoded); err != nil {
		t.Fatalf("%s result is not a JSON object: %v (%s)", what, err, trimmed)
	}
	keys := make([]string, 0, len(decoded))
	for k := range decoded {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// assertKeys fails unless got is exactly want, member for member.
func assertKeys(t *testing.T, what string, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s members = %v, want exactly %v", what, got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("%s members = %v, want exactly %v", what, got, want)
		}
	}
}

// TestResponseMemberSets pins every response's exact member set over a real
// connection (the raw recorder keeps the bytes the server actually wrote).
func TestResponseMemberSets(t *testing.T) {
	host := newFakeHost()
	factory, _ := captureHostRequest(t, host)
	c := startRawClient(t, factory, nil)

	// initialize: exactly four members (spec §3.2) — protocolVersion,
	// agentCapabilities, agentInfo, authMethods — and nothing else.
	init := c.call(MethodInitialize, map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}})
	assertKeys(t, "initialize", topLevelKeys(t, init, "initialize"),
		[]string{"agentCapabilities", "agentInfo", "authMethods", "protocolVersion"})

	// authenticate: the empty object (spec §3.2) — no members at all.
	auth := c.call(MethodAuthenticate, map[string]any{})
	assertKeys(t, "authenticate", topLevelKeys(t, auth, "authenticate"), nil)

	// session/new: sessionId plus the legacy modes block and configOptions
	// (spec §3.4, §3.11); those two structures are frozen by protocol_test.go.
	newRaw := c.request(MethodSessionNew, map[string]any{"cwd": t.TempDir(), "mcpServers": []any{}})
	newResp := c.waitResponse(newRaw, "session/new")
	assertKeys(t, "session/new", topLevelKeys(t, newResp, "session/new"),
		[]string{"configOptions", "modes", "sessionId"})
	var newDecoded NewSessionResponse
	if err := json.Unmarshal(newResp["result"], &newDecoded); err != nil {
		t.Fatalf("decode session/new: %v", err)
	}
	sid := newDecoded.SessionID

	// session/prompt: stopReason alone (spec §3.6).
	host.mu.Lock()
	host.autoRun = func(h *fakeHost, runID string, _ agenthost.SubmitRequest) {
		h.emit(turnEndEndTurn(runID, "done"))
		h.endRun(runID, nil)
	}
	host.mu.Unlock()
	prompt := c.call(MethodSessionPrompt, promptText(sid, "hi"))
	assertKeys(t, "session/prompt", topLevelKeys(t, prompt, "session/prompt"), []string{"stopReason"})

	// session/set_mode answers the empty object; session/set_config_option
	// answers the refreshed option list and nothing else (spec §3.11).
	setMode := c.call(MethodSessionSetMode, map[string]any{"sessionId": sid, "modeId": ModePlan})
	assertKeys(t, "session/set_mode", topLevelKeys(t, setMode, "session/set_mode"), nil)
	setCfg := c.call(MethodSessionSetConfigOption, map[string]any{"sessionId": sid, "configId": "mode", "value": ModeDefault})
	assertKeys(t, "session/set_config_option", topLevelKeys(t, setCfg, "session/set_config_option"), []string{"configOptions"})

	// session/close: the empty object, idempotently (D16) — twice, so the
	// already-closed path is pinned to the same shape.
	closed := c.call(MethodSessionClose, map[string]any{"sessionId": sid})
	assertKeys(t, "session/close", topLevelKeys(t, closed, "session/close"), nil)
	again := c.call(MethodSessionClose, map[string]any{"sessionId": sid})
	assertKeys(t, "repeated session/close", topLevelKeys(t, again, "repeated session/close"), nil)

	// The A2 methods now answer real responses, so pin their member sets too
	// (spec §3.4, §3.12): the ids above are closed by now, so the lifecycle
	// calls are made against a fresh session and an unknown id.
	//
	// A genuinely unimplemented method still answers -32601.
	if got := errorCodeOf(t, c.call("session/options", map[string]any{})); got != CodeMethodNotFound {
		t.Fatalf("session/options error code = %d, want %d", got, CodeMethodNotFound)
	}
	if got := errorCodeOf(t, c.call("session/fork", map[string]any{"sessionId": sid})); got != CodeMethodNotFound {
		t.Fatalf("session/fork error code = %d, want %d", got, CodeMethodNotFound)
	}

	// session/list: sessions (always an array), plus nextCursor only when
	// another page exists; an empty cwd-filtered list has exactly sessions.
	list := c.call(MethodSessionList, map[string]any{"cwd": t.TempDir()})
	assertKeys(t, "session/list", topLevelKeys(t, list, "session/list"), []string{"sessions"})

	// session/delete of an unknown session is the idempotent empty object.
	del := c.call(MethodSessionDelete, map[string]any{"sessionId": "20260101-000000-000000-deadbeef"})
	assertKeys(t, "session/delete", topLevelKeys(t, del, "session/delete"), nil)

	// session/resume of a live session answers modes + configOptions only (no
	// sessionId — the schema's ResumeSessionResponse has none).
	liveHost := newFakeHost()
	liveFactory, _ := captureHostRequest(t, liveHost)
	lc := startRawClient(t, liveFactory, nil)
	lc.call(MethodInitialize, map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}})
	liveCwd := t.TempDir()
	newRaw2 := lc.request(MethodSessionNew, map[string]any{"cwd": liveCwd, "mcpServers": []any{}})
	newResp2 := lc.waitResponse(newRaw2, "session/new")
	var id2 NewSessionResponse
	if err := json.Unmarshal(newResp2["result"], &id2); err != nil {
		t.Fatalf("decode session/new: %v", err)
	}
	resumed := lc.call(MethodSessionResume, map[string]any{"sessionId": id2.SessionID, "cwd": liveCwd})
	assertKeys(t, "session/resume", topLevelKeys(t, resumed, "session/resume"), []string{"configOptions", "modes"})

	// session/set_title answers exactly {title}.
	titleResp := lc.call(MethodSessionSetTitle, map[string]any{"sessionId": id2.SessionID, "title": "  A   title  "})
	assertKeys(t, "session/set_title", topLevelKeys(t, titleResp, "session/set_title"), []string{"title"})
	var titleOut SetSessionTitleResponse
	if err := json.Unmarshal(titleResp["result"], &titleOut); err != nil {
		t.Fatalf("decode session/set_title: %v", err)
	}
	if titleOut.Title != "A title" {
		t.Fatalf("session/set_title title = %q, want the normalized %q", titleOut.Title, "A title")
	}
}
