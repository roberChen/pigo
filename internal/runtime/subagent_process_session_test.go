package runtime

// Tests for process-isolated sub-agent session persistence: the real
// `pigo --subagent-rpc` handler runs in a child binary, compacts a long child
// run against a local Anthropic-wire server, writes checkpoint + anchor into the
// parent's session store, and continues the same child session from the
// reported id.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	goruntime "runtime"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/compaction"
	"github.com/roberChen/pigo/internal/provider"
	"github.com/roberChen/pigo/internal/session"
)

// anthropicTextSSE renders a minimal Anthropic Messages SSE stream with one text
// block and the requested stop reason.
func anthropicTextSSE(text, stopReason string, inputTokens int) string {
	quoted, _ := json.Marshal(text)
	return "event: message_start\n" +
		fmt.Sprintf(`data: {"type":"message_start","message":{"id":"msg_1","model":"claude-test","usage":{"input_tokens":%d,"output_tokens":1}}}`, inputTokens) + "\n\n" +
		"event: content_block_start\n" +
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n" +
		"event: content_block_delta\n" +
		fmt.Sprintf("data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":%s}}\n\n", quoted) +
		"event: content_block_stop\n" +
		`data: {"type":"content_block_stop","index":0}` + "\n\n" +
		"event: message_delta\n" +
		fmt.Sprintf("data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":%q},\"usage\":{\"output_tokens\":10}}\n\n", stopReason) +
		"event: message_stop\n" +
		`data: {"type":"message_stop"}` + "\n\n"
}

// anthropicToolUseSSE renders a text block followed by a read tool_use block,
// ending with stop_reason tool_use.
func anthropicToolUseSSE(text, toolID, toolName, args string, inputTokens int) string {
	quotedText, _ := json.Marshal(text)
	quotedArgs, _ := json.Marshal(args)
	return "event: message_start\n" +
		fmt.Sprintf(`data: {"type":"message_start","message":{"id":"msg_1","model":"claude-test","usage":{"input_tokens":%d,"output_tokens":1}}}`, inputTokens) + "\n\n" +
		"event: content_block_start\n" +
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n" +
		"event: content_block_delta\n" +
		fmt.Sprintf("data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":%s}}\n\n", quotedText) +
		"event: content_block_stop\n" +
		`data: {"type":"content_block_stop","index":0}` + "\n\n" +
		"event: content_block_start\n" +
		fmt.Sprintf("data: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":%q,\"name\":%q}}\n\n", toolID, toolName) +
		"event: content_block_delta\n" +
		fmt.Sprintf("data: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":%s}}\n\n", quotedArgs) +
		"event: content_block_stop\n" +
		`data: {"type":"content_block_stop","index":1}` + "\n\n" +
		"event: message_delta\n" +
		`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":10}}` + "\n\n" +
		"event: message_stop\n" +
		`data: {"type":"message_stop"}` + "\n\n"
}

// buildSubAgentRPCBinary compiles the testdata RPC server (which imports the
// production --subagent-rpc handler) into a temp dir.
func buildSubAgentRPCBinary(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "subagent_rpc")
	if goruntime.GOOS == "windows" {
		bin += ".exe"
	}
	cmd := exec.Command("go", "build", "-o", bin, "./testdata/subagent_rpc")
	cmd.Env = os.Environ()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build subagent rpc helper: %v\n%s", err, out)
	}
	return bin
}

// countUserTextInRequest counts plain user messages (not checkpoint summaries)
// whose text equals want in an Anthropic-wire request body.
func countUserTextInRequest(body, want string) int {
	var req struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		return -1
	}
	n := 0
	for _, m := range req.Messages {
		if m.Role != "user" {
			continue
		}
		var text string
		if json.Unmarshal(m.Content, &text) == nil && text == want {
			n++
		}
	}
	return n
}

// TestSubAgentProcessCompactionPersistsAndContinues is the process-isolation
// counterpart of TestSubAgentCompactionPersistsAndContinues: a real subprocess
// speaks the RPC protocol, compacts against a forwarded policy/window, writes
// checkpoint + anchor to the parent's session store, and continues from the
// reported session id with the checkpoint and anchor still in the request.
func TestSubAgentProcessCompactionPersistsAndContinues(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "data.txt"), []byte(strings.Repeat("F", 1600)), 0o644); err != nil {
		t.Fatalf("write data file: %v", err)
	}

	var mu sync.Mutex
	var bodies []string
	mainCalls, summaryCalls := 0, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		mu.Lock()
		bodies = append(bodies, body)
		isSummary := strings.Contains(body, "context summarization assistant")
		// Usage blocks are the loop's preferred context measurement, so make the
		// scripted usage grow with each pre-compaction turn (crossing the 5500
		// trigger after turn 6) and drop once the request carries the checkpoint.
		postCompaction := strings.Contains(body, "PROCESS_CHILD_CHECKPOINT")
		var resp string
		if isSummary {
			summaryCalls++
			resp = anthropicTextSSE("## Goal\nPROCESS_CHILD_CHECKPOINT", "end_turn", 100)
		} else {
			mainCalls++
			inputTokens := 1000 * mainCalls
			if postCompaction {
				inputTokens = 100
			}
			switch {
			case mainCalls <= 7:
				args, _ := json.Marshal(map[string]string{"path": "data.txt", "description": "read the data"})
				resp = anthropicToolUseSSE(strings.Repeat("A", 1600), fmt.Sprintf("toolu_%d", mainCalls), "read", string(args), inputTokens)
			case mainCalls == 8:
				resp = anthropicTextSSE("child final report", "end_turn", inputTokens)
			default:
				resp = anthropicTextSSE("continued reply after checkpoint", "end_turn", inputTokens)
			}
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, resp)
	}))
	defer srv.Close()

	policy := compaction.CompactionSettings{
		Enabled:          true,
		ReserveTokens:    500,
		KeepRecentTokens: 500,
		TriggerFraction:  0,
	}
	sub := NewSubAgentTool(SubAgentSpec{
		Name:         "proc",
		Isolation:    SubAgentIsolationProcess,
		SystemPrompt: "you are a process child",
		Process: SubAgentProcessConfig{
			Command:       buildSubAgentRPCBinary(t),
			Model:         "claude-test",
			BaseURL:       srv.URL,
			Protocol:      "anthropic",
			ContextWindow: 10000,
			Compaction:    &policy,
			Dir:           dir,
			Env: provider.ScrubEnv(os.Environ(), map[string]string{
				"ANTHROPIC_API_KEY": "sk-test",
				"NO_PROXY":          "127.0.0.1,localhost",
			}),
		},
	})
	ctx := agentcore.WithSessionID(context.Background(), "parent-process-session")
	first, err := sub.Execute(ctx, "call-1", json.RawMessage(`{"prompt":"DELEGATE_PROCESS_TASK","mode":"sync"}`), nil)
	if err != nil {
		t.Fatalf("first process run: %v", err)
	}
	firstText := agentcore.ContentToText(first.Content)
	if !strings.Contains(firstText, "child final report") {
		t.Fatalf("first result missing child report:\n%s", firstText)
	}
	details, _ := first.Details.(map[string]any)
	childID, _ := details["sessionId"].(string)
	if childID == "" {
		t.Fatalf("first result details missing sessionId: %#v (text: %s)", first.Details, firstText)
	}
	if !strings.Contains(firstText, "[sub-agent session: "+childID+"]") {
		t.Errorf("first result should report the child session id:\n%s", firstText)
	}
	mu.Lock()
	gotMain, gotSummary := mainCalls, summaryCalls
	mu.Unlock()
	if gotSummary == 0 {
		t.Fatalf("child never compacted (main calls=%d, summary calls=%d)", gotMain, gotSummary)
	}

	store, err := session.OpenDefaultStore()
	if err != nil {
		t.Fatalf("OpenDefaultStore: %v", err)
	}
	header, path, err := store.LoadPath(childID)
	if err != nil {
		t.Fatalf("LoadPath(%s): %v", childID, err)
	}
	if header.ParentSession != "parent-process-session" || header.SubAgent != "proc" {
		t.Errorf("child header = parent %q agent %q, want parent-process-session/proc", header.ParentSession, header.SubAgent)
	}
	cpIdx, anchorIdx := -1, -1
	cpSummary := ""
	tip := ""
	anchors := 0
	for i, e := range path {
		if cp, ok := e.Message.(agentcore.CompactionMessage); ok {
			cpIdx = i
			cpSummary = cp.Summary
		}
		if u, ok := e.Message.(agentcore.UserMessage); ok && u.IsCompactionCarryForward() {
			anchors++
			if strings.Contains(agentcore.ContentToText(u.Content), "DELEGATE_PROCESS_TASK") {
				anchorIdx = i
			}
		}
		if a, ok := e.Message.(agentcore.AssistantMessage); ok {
			tip = agentcore.ContentToText(a.Content)
		}
	}
	if cpIdx < 0 || !strings.Contains(cpSummary, "PROCESS_CHILD_CHECKPOINT") {
		t.Fatalf("child active path has no PROCESS_CHILD_CHECKPOINT checkpoint (cpIdx=%d summary=%q)", cpIdx, cpSummary)
	}
	if anchorIdx != cpIdx+1 {
		t.Fatalf("child checkpoint anchor at %d, want %d (immediately after the checkpoint): %+v", anchorIdx, cpIdx+1, path)
	}
	if anchors != 1 {
		t.Errorf("child active path has %d carry-forward anchors, want 1", anchors)
	}
	if !strings.Contains(tip, "child final report") {
		t.Fatalf("child active-path tip = %q, want the final report", tip)
	}

	// Continue the same child session from the reported id.
	summariesBefore := gotSummary
	contArgs := fmt.Sprintf(`{"prompt":"CONTINUE_AFTER_COMPACT","mode":"sync","session_id":%q}`, childID)
	second, err := sub.Execute(ctx, "call-2", json.RawMessage(contArgs), nil)
	if err != nil {
		t.Fatalf("continuation process run: %v", err)
	}
	secondText := agentcore.ContentToText(second.Content)
	if !strings.Contains(secondText, "continued reply after checkpoint") {
		t.Fatalf("continuation result = %q, want the continued reply", secondText)
	}
	details2, _ := second.Details.(map[string]any)
	if details2["sessionId"] != childID {
		t.Errorf("continuation details sessionId = %v, want %q", details2["sessionId"], childID)
	}

	mu.Lock()
	lastBody := ""
	for i := len(bodies) - 1; i >= 0; i-- {
		if !strings.Contains(bodies[i], "context summarization assistant") {
			lastBody = bodies[i]
			break
		}
	}
	afterSummaryCalls := summaryCalls
	afterMainCalls := mainCalls
	mu.Unlock()
	for _, want := range []string{"PROCESS_CHILD_CHECKPOINT", "DELEGATE_PROCESS_TASK", "CONTINUE_AFTER_COMPACT"} {
		if !strings.Contains(lastBody, want) {
			t.Errorf("continuation request lost %q:\n%s", want, lastBody)
		}
	}
	if got := countUserTextInRequest(lastBody, "DELEGATE_PROCESS_TASK"); got != 1 {
		t.Errorf("continuation request plain user anchor count = %d, want exactly 1", got)
	}
	if afterMainCalls <= gotMain {
		t.Errorf("continuation made no provider request (main calls stayed at %d)", afterMainCalls)
	}
	if afterSummaryCalls != summariesBefore {
		t.Errorf("continuation re-compacted (summary calls %d -> %d), want the checkpoint context to stay under the trigger", summariesBefore, afterSummaryCalls)
	}

	_, path2, err := store.LoadPath(childID)
	if err != nil {
		t.Fatalf("LoadPath after continuation: %v", err)
	}
	anchors2 := 0
	tip2 := ""
	for _, e := range path2 {
		if u, ok := e.Message.(agentcore.UserMessage); ok && u.IsCompactionCarryForward() {
			anchors2++
		}
		if a, ok := e.Message.(agentcore.AssistantMessage); ok {
			tip2 = agentcore.ContentToText(a.Content)
		}
	}
	if anchors2 != 1 {
		t.Errorf("after continuation active path anchors = %d, want 1", anchors2)
	}
	if !strings.Contains(tip2, "continued reply after checkpoint") {
		t.Errorf("after continuation active-path tip = %q, want the continued reply", tip2)
	}
}
