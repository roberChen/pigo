// This file implements the tool-level tests for log_read and session_log
// (tasks/spec-subagent-dispatch-reliability.md §3.9): JSON envelope validity
// under every bound, scope authorization and descendant lineage, credential
// redaction, oversized/corrupt line wrappers, aggregate scan budgets, tail and
// offset semantics, and job_id resolution. Everything is hermetic under
// t.TempDir().
package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/logging"
	"github.com/roberChen/pigo/internal/session"
)

// --- shared helpers ---------------------------------------------------------

func toolTestCtx(sessionID string) context.Context {
	ctx := context.Background()
	if sessionID != "" {
		ctx = agentcore.WithSessionID(ctx, sessionID)
	}
	return ctx
}

func writeLogPart(t *testing.T, root, processDir, partFile string, lines []string) string {
	t.Helper()
	dir := filepath.Join(root, processDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, partFile)
	data := []byte(strings.Join(lines, "\n"))
	if len(lines) > 0 {
		data = append(data, '\n')
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func logTestLine(t *testing.T, ts time.Time, level, msg string, extra map[string]any) string {
	t.Helper()
	m := map[string]any{
		"time":      ts.UTC().Format(time.RFC3339Nano),
		"level":     level,
		"msg":       msg,
		"component": "subagent",
		"pid":       42,
		"seq":       1,
	}
	for k, v := range extra {
		m[k] = v
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func userTextMsg(text string) agentcore.Message {
	return agentcore.UserMessage{
		RoleField: agentcore.RoleUser,
		Timestamp: 1000,
		Content:   agentcore.ContentList{agentcore.NewTextContent(text)},
	}
}

func assistantTextMsg(text string) agentcore.Message {
	return agentcore.AssistantMessage{
		RoleField: agentcore.RoleAssistant,
		Timestamp: 1001,
		Content:   agentcore.ContentList{agentcore.NewTextContent(text)},
	}
}

func assistantToolMsg(text, callID, toolName, args string) agentcore.Message {
	return agentcore.AssistantMessage{
		RoleField: agentcore.RoleAssistant,
		Timestamp: 1002,
		Content: agentcore.ContentList{
			agentcore.NewTextContent(text),
			agentcore.NewToolCallContent(callID, toolName, json.RawMessage(args)),
		},
	}
}

func toolResultMsg(callID, toolName, text string) agentcore.Message {
	return agentcore.ToolResultMessage{
		RoleField:  agentcore.RoleToolResult,
		ToolCallID: callID,
		ToolName:   toolName,
		Timestamp:  1003,
		Content:    agentcore.ContentList{agentcore.NewTextContent(text)},
	}
}

func saveTestSession(t *testing.T, dir, id, parent, subAgent string, msgs agentcore.MessageList) string {
	t.Helper()
	store, err := session.NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	header := session.SessionHeader{
		Version:       session.SchemaVersion,
		ID:            id,
		CreatedAt:     now,
		UpdatedAt:     now,
		ParentSession: parent,
		SubAgent:      subAgent,
	}
	if err := store.Save(header, msgs); err != nil {
		t.Fatalf("save session %s: %v", id, err)
	}
	return filepath.Join(dir, session.FileName(id))
}

func envelopeOf(t *testing.T, res agentcore.AgentToolResult) (map[string]any, string) {
	t.Helper()
	text := agentcore.ContentToText(res.Content)
	var m map[string]any
	if err := json.Unmarshal([]byte(text), &m); err != nil {
		t.Fatalf("tool output is not one valid JSON value: %v\n%s", err, text)
	}
	return m, text
}

func metaOf(t *testing.T, env map[string]any) map[string]any {
	t.Helper()
	m, ok := env["meta"].(map[string]any)
	if !ok {
		t.Fatalf("envelope meta is %T", env["meta"])
	}
	return m
}

func mustIntField(t *testing.T, m map[string]any, key string) int {
	t.Helper()
	v, ok := m[key].(float64)
	if !ok {
		t.Fatalf("field %q is %T, want number (%v)", key, m[key], m)
	}
	return int(v)
}

func mustBoolField(t *testing.T, m map[string]any, key string) bool {
	t.Helper()
	v, ok := m[key].(bool)
	if !ok {
		t.Fatalf("field %q is %T, want bool (%v)", key, m[key], m)
	}
	return v
}

// --- contracts --------------------------------------------------------------

func TestLogToolsContracts(t *testing.T) {
	var _ agentcore.AgentTool = (*LogReadTool)(nil)
	var _ agentcore.AgentTool = (*SessionLogTool)(nil)
	for _, tc := range []struct {
		name   string
		tool   agentcore.AgentTool
		safety agentcore.ToolSafetyClass
	}{
		{"log_read", &LogReadTool{}, agentcore.ToolSafetyReadOnly},
		{"session_log", &SessionLogTool{}, agentcore.ToolSafetyReadOnly},
	} {
		if got := tc.tool.Name(); got != tc.name {
			t.Errorf("Name() = %q, want %q", got, tc.name)
		}
		if got := tc.tool.ExecutionMode(); got != agentcore.ToolExecutionParallel {
			t.Errorf("%s ExecutionMode() = %q, want parallel", tc.name, got)
		}
		st, ok := tc.tool.(agentcore.ToolSafety)
		if !ok {
			t.Fatalf("%s does not implement ToolSafety", tc.name)
		}
		if got := st.Safety(); got != tc.safety {
			t.Errorf("%s Safety() = %q, want %q", tc.name, got, tc.safety)
		}
		rp, ok := tc.tool.(agentcore.ToolRetryPolicy)
		if !ok || rp.Retryable() {
			t.Errorf("%s Retryable() = %v/%v, want false", tc.name, ok, ok && rp.Retryable())
		}
		if !json.Valid(tc.tool.Schema()) {
			t.Errorf("%s schema is not valid JSON", tc.name)
		}
		if strings.TrimSpace(tc.tool.Description()) == "" {
			t.Errorf("%s description is empty", tc.name)
		}
	}
	// Both schemas must compile in the real registry (with the injected
	// description field) so registering them never fails.
	reg := agenttool.NewToolRegistry()
	if err := reg.Register(&LogReadTool{}); err != nil {
		t.Fatalf("register log_read: %v", err)
	}
	if err := reg.Register(&SessionLogTool{}); err != nil {
		t.Fatalf("register session_log: %v", err)
	}
	if errs := reg.Validate("log_read", json.RawMessage(`{"description":"d","scope":"session","lines":10}`)); len(errs) != 0 {
		t.Fatalf("log_read validate valid args: %v", errs)
	}
	if errs := reg.Validate("session_log", json.RawMessage(`{"description":"d","session_id":"s","format":"json"}`)); len(errs) != 0 {
		t.Fatalf("session_log validate valid args: %v", errs)
	}
	if errs := reg.Validate("log_read", json.RawMessage(`{"description":"d","lines":0,"unknown":1}`)); len(errs) == 0 {
		t.Fatal("log_read accepted schema-invalid args")
	}
}

// --- log_read ---------------------------------------------------------------

func setupLogReadFixture(t *testing.T) (root, sessDir string, base time.Time) {
	t.Helper()
	root = t.TempDir()
	sessDir = t.TempDir()
	saveTestSession(t, sessDir, "parent", "", "", agentcore.MessageList{userTextMsg("p")})
	saveTestSession(t, sessDir, "child", "parent", "task", agentcore.MessageList{userTextMsg("c")})
	saveTestSession(t, sessDir, "other", "", "", agentcore.MessageList{userTextMsg("o")})

	base = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	lines := []string{
		logTestLine(t, base.Add(1*time.Second), "debug", "parent-debug", map[string]any{"session_id": "parent", "seq": 1}),
		logTestLine(t, base.Add(2*time.Second), "info", "parent-info", map[string]any{"session_id": "parent", "seq": 2, "job_id": "job-2", "tool_call_id": "tc-2", "subagent": "task"}),
		logTestLine(t, base.Add(3*time.Second), "warn", "child-warn", map[string]any{"session_id": "child", "parent_session_id": "parent", "seq": 3}),
		logTestLine(t, base.Add(4*time.Second), "error", "other-error", map[string]any{"session_id": "other", "seq": 4}),
		logTestLine(t, base.Add(5*time.Second), "info", "global-info", map[string]any{"seq": 5}),
	}
	writeLogPart(t, root, "p-42-100-r0", logging.PartFileName(1), lines)
	return root, sessDir, base
}

func TestLogReadToolScopesAndFilters(t *testing.T) {
	root, sessDir, base := setupLogReadFixture(t)
	tool := &LogReadTool{LogDir: root, SessionDir: sessDir}
	ctx := toolTestCtx("parent")

	call := func(args string) map[string]any {
		t.Helper()
		res, err := tool.Execute(ctx, "call-1", json.RawMessage(args), nil)
		if err != nil {
			t.Fatalf("log_read %s: %v", args, err)
		}
		env, _ := envelopeOf(t, res)
		return env
	}

	env := call(`{"scope":"session"}`)
	meta := metaOf(t, env)
	if got := mustIntField(t, meta, "returned"); got != 2 {
		t.Fatalf("scope=session returned = %d, want 2 (parent-info, child-warn)", got)
	}
	if got := mustIntField(t, meta, "matched"); got != 2 {
		t.Fatalf("scope=session matched = %d, want 2", got)
	}
	if mustBoolField(t, meta, "truncated") {
		t.Fatal("scope=session truncated = true for a complete result")
	}
	if meta["log_dir"] != root {
		t.Fatalf("log_dir = %v, want %v", meta["log_dir"], root)
	}
	recs, ok := env["records"].([]any)
	if !ok || len(recs) != 2 {
		t.Fatalf("records = %v", env["records"])
	}
	if recs[0].(map[string]any)["msg"] != "parent-info" || recs[1].(map[string]any)["msg"] != "child-warn" {
		t.Fatalf("records not in time order / wrong set: %v", recs)
	}
	if recs[0].(map[string]any)["time"] != base.Add(2*time.Second).Format(time.RFC3339Nano) {
		t.Fatalf("first record time = %v", recs[0].(map[string]any)["time"])
	}

	// min_level debug includes the parent debug line, still within lineage.
	env = call(`{"scope":"session","min_level":"debug"}`)
	if got := mustIntField(t, metaOf(t, env), "returned"); got != 3 {
		t.Fatalf("min_level=debug returned = %d, want 3", got)
	}

	// scope=all sees every shard record.
	env = call(`{"scope":"all","min_level":"debug"}`)
	if got := mustIntField(t, metaOf(t, env), "returned"); got != 5 {
		t.Fatalf("scope=all returned = %d, want 5", got)
	}

	// Explicit descendant session id is allowed; an unrelated one is refused.
	env = call(`{"scope":"session","session_id":"child"}`)
	if got := mustIntField(t, metaOf(t, env), "returned"); got != 1 {
		t.Fatalf("session_id=child returned = %d, want 1", got)
	}
	if _, err := tool.Execute(ctx, "call-x", json.RawMessage(`{"scope":"session","session_id":"other"}`), nil); err == nil {
		t.Fatal("scope=session with unrelated session_id succeeded")
	}

	// Field filters.
	env = call(`{"scope":"session","job_id":"job-2"}`)
	if got := mustIntField(t, metaOf(t, env), "returned"); got != 1 {
		t.Fatalf("job_id filter returned = %d, want 1", got)
	}
	env = call(`{"scope":"session","tool_call_id":"tc-2","subagent":"task"}`)
	if got := mustIntField(t, metaOf(t, env), "returned"); got != 1 {
		t.Fatalf("tool_call_id/subagent filter returned = %d, want 1", got)
	}
	env = call(`{"scope":"session","parent_session_id":"parent"}`)
	if got := mustIntField(t, metaOf(t, env), "returned"); got != 1 {
		t.Fatalf("parent_session_id filter returned = %d, want 1", got)
	}
	env = call(`{"scope":"session","component":"subagent"}`)
	if got := mustIntField(t, metaOf(t, env), "returned"); got != 2 {
		t.Fatalf("component filter returned = %d, want 2", got)
	}
	env = call(`{"scope":"session","component":"other-component"}`)
	if got := mustIntField(t, metaOf(t, env), "returned"); got != 0 {
		t.Fatalf("unknown component returned = %d, want 0", got)
	}

	// Time filters: RFC3339 and unix seconds are both accepted.
	env = call(`{"scope":"all","since":"` + base.Add(3*time.Second).Format(time.RFC3339) + `"}`)
	if got := mustIntField(t, metaOf(t, env), "returned"); got != 3 {
		t.Fatalf("since RFC3339 returned = %d, want 3", got)
	}
	env = call(`{"scope":"all","since":"` + strconv.FormatInt(base.Add(3*time.Second).Unix(), 10) + `"}`)
	if got := mustIntField(t, metaOf(t, env), "returned"); got != 3 {
		t.Fatalf("since unix returned = %d, want 3", got)
	}
	env = call(`{"scope":"all","until":"` + base.Add(3*time.Second).Format(time.RFC3339) + `"}`)
	if got := mustIntField(t, metaOf(t, env), "returned"); got != 2 {
		t.Fatalf("until returned = %d, want 2 (info at +2 and warn at +3; debug filtered)", got)
	}
	meta = metaOf(t, env)
	if meta["time_min"] == nil || meta["time_max"] == nil {
		t.Fatalf("meta time range missing: %v", meta)
	}
}

func TestLogReadToolSessionlessAuthorization(t *testing.T) {
	root, sessDir, base := setupLogReadFixture(t)
	tool := &LogReadTool{LogDir: root, SessionDir: sessDir}
	noSess := toolTestCtx("")

	// A sessionless run cannot read session logs.
	if _, err := tool.Execute(noSess, "c", json.RawMessage(`{"scope":"session"}`), nil); err == nil ||
		!strings.Contains(err.Error(), "no session context") {
		t.Fatalf("sessionless scope=session error = %v, want no-session-context error", err)
	}
	if _, err := tool.Execute(noSess, "c", json.RawMessage(`{"scope":"session","session_id":"parent"}`), nil); err == nil {
		t.Fatal("sessionless explicit session_id succeeded")
	}
	if _, err := tool.Execute(noSess, "c", json.RawMessage(`{"scope":"all","session_id":"parent"}`), nil); err == nil {
		t.Fatal("sessionless scope=all with explicit session_id succeeded")
	}
	// scope=all without a session may see only records with no session evidence.
	res, err := tool.Execute(noSess, "c", json.RawMessage(`{"scope":"all","min_level":"debug"}`), nil)
	if err != nil {
		t.Fatalf("sessionless scope=all: %v", err)
	}
	env, _ := envelopeOf(t, res)
	meta := metaOf(t, env)
	if got := mustIntField(t, meta, "returned"); got != 1 {
		t.Fatalf("sessionless scope=all returned = %d, want only the global record", got)
	}
	rec := env["records"].([]any)[0].(map[string]any)
	if rec["msg"] != "global-info" {
		t.Fatalf("sessionless scope=all record = %v, want global-info", rec["msg"])
	}

	// With a session context, scope=all covers the whole log directory.
	ctx := toolTestCtx("parent")
	res, err = tool.Execute(ctx, "c", json.RawMessage(`{"scope":"all","min_level":"debug"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	env, _ = envelopeOf(t, res)
	if got := mustIntField(t, metaOf(t, env), "returned"); got != 5 {
		t.Fatalf("session scope=all returned = %d, want 5", got)
	}

	// A session that is not an ancestor/descendant cannot use scope=session.
	other := toolTestCtx("other")
	res, err = tool.Execute(other, "c", json.RawMessage(`{"scope":"session"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	env, _ = envelopeOf(t, res)
	if got := mustIntField(t, metaOf(t, env), "returned"); got != 1 {
		t.Fatalf("other session scope=session returned = %d, want 1", got)
	}
	_ = base
}

func TestLogReadToolWrappingAndMaxBytes(t *testing.T) {
	t.Run("oversized valid record wrapped", func(t *testing.T) {
		root := t.TempDir()
		sessDir := t.TempDir()
		saveTestSession(t, sessDir, "parent", "", "", agentcore.MessageList{userTextMsg("p")})
		base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		bigMsg := strings.Repeat("x", 3000)
		line := logTestLine(t, base.Add(9*time.Second), "error", bigMsg, map[string]any{"session_id": "parent", "seq": 9})
		writeLogPart(t, root, "p-43-200-r0", logging.PartFileName(1), []string{line})
		tool := &LogReadTool{LogDir: root, SessionDir: sessDir}
		ctx := toolTestCtx("parent")
		res, err := tool.Execute(ctx, "c", json.RawMessage(`{"scope":"session","max_bytes":1024}`), nil)
		if err != nil {
			t.Fatal(err)
		}
		env, text := envelopeOf(t, res)
		if len(text) > 1024 {
			t.Fatalf("envelope length %d exceeds max_bytes 1024", len(text))
		}
		recs := env["records"].([]any)
		if len(recs) != 1 {
			t.Fatalf("records = %d, want the wrapped oversized record", len(recs))
		}
		wrapped := recs[0].(map[string]any)
		if wrapped["truncated"] != true {
			t.Fatalf("wrapped record missing truncated=true: %v", wrapped)
		}
		sum := sha256.Sum256([]byte(line))
		if wrapped["sha256"] != hex.EncodeToString(sum[:]) {
			t.Fatalf("wrapped sha256 = %v, want %s", wrapped["sha256"], hex.EncodeToString(sum[:]))
		}
		if int(wrapped["bytes"].(float64)) != len(line) {
			t.Fatalf("wrapped bytes = %v, want %d", wrapped["bytes"], len(line))
		}
		if !strings.HasPrefix(wrapped["preview"].(string), `{"component"`) && !strings.Contains(wrapped["preview"].(string), `"msg"`) {
			t.Fatalf("wrapped preview = %q", wrapped["preview"])
		}
		if mustBoolField(t, metaOf(t, env), "truncated") != true {
			t.Fatal("meta.truncated = false with a wrapped record")
		}
	})

	t.Run("corrupt and huge lines wrapped in scope all", func(t *testing.T) {
		root := t.TempDir()
		sessDir := t.TempDir()
		tool := &LogReadTool{LogDir: root, SessionDir: sessDir}
		now := time.Now().UTC()
		corrupt := `{"broken":`
		huge := strings.Repeat("z", 80<<10)
		writeLogPart(t, root, "p-44-300-r0", logging.PartFileName(1), []string{corrupt, huge})
		ctx := toolTestCtx("") // sessionless scope=all sees unattributed lines
		res, err := tool.Execute(ctx, "c", json.RawMessage(`{"scope":"all","max_bytes":1024}`), nil)
		if err != nil {
			t.Fatal(err)
		}
		env, text := envelopeOf(t, res)
		if len(text) > 1024 {
			t.Fatalf("envelope length %d > 1024", len(text))
		}
		recs := env["records"].([]any)
		if len(recs) != 2 {
			t.Fatalf("records = %d, want 2 wrapped lines", len(recs))
		}
		byBytes := map[int]map[string]any{}
		for _, r := range recs {
			m := r.(map[string]any)
			byBytes[int(m["bytes"].(float64))] = m
		}
		c1, ok := byBytes[len(corrupt)]
		if !ok || c1["truncated"] != true {
			t.Fatalf("corrupt wrapper missing: %v", byBytes)
		}
		sum := sha256.Sum256([]byte(corrupt))
		if c1["sha256"] != hex.EncodeToString(sum[:]) {
			t.Fatalf("corrupt wrapper sha256 = %v", c1["sha256"])
		}
		c2, ok := byBytes[len(huge)]
		if !ok || c2["truncated"] != true {
			t.Fatalf("huge wrapper missing: %v", byBytes)
		}
		sum2 := sha256.Sum256([]byte(huge))
		if c2["sha256"] != hex.EncodeToString(sum2[:]) {
			t.Fatalf("huge wrapper sha256 = %v", c2["sha256"])
		}
		if prev := c2["preview"].(string); len(prev) == 0 || len(prev) > 256 {
			t.Fatalf("huge preview length = %d", len(prev))
		}
		_ = now
	})

	t.Run("max_bytes drops oldest records and keeps json valid", func(t *testing.T) {
		root := t.TempDir()
		sessDir := t.TempDir()
		base := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
		var lines []string
		for i := 1; i <= 12; i++ {
			lines = append(lines, logTestLine(t, base.Add(time.Duration(i)*time.Second), "info",
				"rec-"+strconv.Itoa(i)+"-"+strings.Repeat("m", 60), map[string]any{"seq": i}))
		}
		writeLogPart(t, root, "p-45-400-r0", logging.PartFileName(1), lines)
		tool := &LogReadTool{LogDir: root, SessionDir: sessDir}
		res, err := tool.Execute(toolTestCtx("s"), "c", json.RawMessage(`{"scope":"all","max_bytes":1024,"lines":200}`), nil)
		if err != nil {
			t.Fatal(err)
		}
		env, text := envelopeOf(t, res)
		if len(text) > 1024 {
			t.Fatalf("envelope length %d > 1024", len(text))
		}
		meta := metaOf(t, env)
		matched := mustIntField(t, meta, "matched")
		returned := mustIntField(t, meta, "returned")
		if matched != 12 || returned >= matched || returned == 0 {
			t.Fatalf("matched=%d returned=%d, want 0 < returned < 12", matched, returned)
		}
		if !mustBoolField(t, meta, "truncated") {
			t.Fatal("meta.truncated = false after dropping records")
		}
		recs := env["records"].([]any)
		if len(recs) != returned {
			t.Fatalf("len(records)=%d, meta.returned=%d", len(recs), returned)
		}
		last := recs[len(recs)-1].(map[string]any)
		if !strings.HasPrefix(last["msg"].(string), "rec-12-") {
			t.Fatalf("newest record not retained: %v", last["msg"])
		}
	})
}

func TestLogReadToolAggregateBudgetPartialTailAndDiscovery(t *testing.T) {
	t.Run("aggregate max_scan_bytes stops on complete lines", func(t *testing.T) {
		root := t.TempDir()
		sessDir := t.TempDir()
		base := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
		msg := strings.Repeat("b", 800)
		mk := func(part int, startSeq int) {
			var lines []string
			for i := 0; i < 700; i++ {
				lines = append(lines, logTestLine(t, base.Add(time.Duration(startSeq+i)*time.Millisecond), "info",
					msg, map[string]any{"seq": startSeq + i}))
			}
			writeLogPart(t, root, "p-46-500-r0", logging.PartFileName(part), lines)
		}
		mk(1, 1)
		mk(2, 1000)
		tool := &LogReadTool{LogDir: root, SessionDir: sessDir}
		res, err := tool.Execute(toolTestCtx("sess-budget"), "c",
			json.RawMessage(`{"scope":"all","max_scan_bytes":1048576,"lines":200}`), nil)
		if err != nil {
			t.Fatal(err)
		}
		env, text := envelopeOf(t, res)
		if len(text) > logReadDefaultMaxBytes {
			t.Fatalf("envelope %d > default max_bytes", len(text))
		}
		meta := metaOf(t, env)
		if !mustBoolField(t, meta, "scan_truncated") {
			t.Fatal("meta.scan_truncated = false with a 1 MiB aggregate budget")
		}
		if !mustBoolField(t, meta, "truncated") {
			t.Fatal("meta.truncated = false when scan truncated")
		}
		if bs := meta["bytes_scanned"].(float64); bs > 1048576 {
			t.Fatalf("bytes_scanned = %v > budget", bs)
		}
		for _, r := range env["records"].([]any) {
			m, ok := r.(map[string]any)
			if !ok || m["msg"] == nil {
				t.Fatalf("record is not a complete JSON object: %v", r)
			}
		}
	})

	t.Run("partial tail line is skipped", func(t *testing.T) {
		root := t.TempDir()
		sessDir := t.TempDir()
		dir := filepath.Join(root, "p-47-600-r0")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		complete := logTestLine(t, now, "info", "complete-line", map[string]any{"seq": 1})
		path := filepath.Join(dir, logging.PartFileName(1))
		if err := os.WriteFile(path, []byte(complete+"\n"+`{"time":"2026-01-01T00:00:00Z","msg":"half`), 0o600); err != nil {
			t.Fatal(err)
		}
		tool := &LogReadTool{LogDir: root, SessionDir: sessDir}
		res, err := tool.Execute(toolTestCtx("s"), "c", json.RawMessage(`{"scope":"all"}`), nil)
		if err != nil {
			t.Fatal(err)
		}
		env, _ := envelopeOf(t, res)
		meta := metaOf(t, env)
		if !mustBoolField(t, meta, "partial_tail_skipped") {
			t.Fatal("meta.partial_tail_skipped = false")
		}
		recs := env["records"].([]any)
		if len(recs) != 1 || recs[0].(map[string]any)["msg"] != "complete-line" {
			t.Fatalf("records = %v, want only the complete line", recs)
		}
	})

	t.Run("discovery uses logging.RootDir when LogDir is empty", func(t *testing.T) {
		root := t.TempDir()
		if err := logging.ConfigureForTest(t, logging.Options{Dir: root, Level: slog.LevelDebug}); err != nil {
			t.Fatalf("ConfigureForTest: %v", err)
		}
		logging.Logger("subagent").Info("configured-log", "session_id", "sess-cfg", "job_id", "job-cfg")
		tool := &LogReadTool{SessionDir: t.TempDir()}
		res, err := tool.Execute(toolTestCtx("sess-cfg"), "c", json.RawMessage(`{"scope":"session","job_id":"job-cfg"}`), nil)
		if err != nil {
			t.Fatal(err)
		}
		env, _ := envelopeOf(t, res)
		meta := metaOf(t, env)
		if meta["log_dir"] != root {
			t.Fatalf("log_dir = %v, want configured root %v", meta["log_dir"], root)
		}
		recs := env["records"].([]any)
		if len(recs) != 1 || recs[0].(map[string]any)["msg"] != "configured-log" {
			t.Fatalf("records = %v, want configured-log", recs)
		}
	})
}

func TestLogReadToolValidationAndSecurity(t *testing.T) {
	root, sessDir, _ := setupLogReadFixture(t)
	ctx := toolTestCtx("parent")

	for _, args := range []string{
		`{"lines":0}`,
		`{"lines":2001}`,
		`{"min_level":"verbose"}`,
		`{"scope":"everything"}`,
		`{"since":"not-a-time"}`,
		`{"max_scan_bytes":1024}`,
		`{"max_scan_bytes":70000000}`,
		`{"max_bytes":512}`,
		`{"max_bytes":2000000}`,
		`{"scope":"all","since":"2026-02-01T00:00:00Z","until":"2026-01-01T00:00:00Z"}`,
	} {
		tool := &LogReadTool{LogDir: root, SessionDir: sessDir}
		if _, err := tool.Execute(ctx, "c", json.RawMessage(args), nil); err == nil {
			t.Errorf("log_read %s succeeded, want error", args)
		}
	}

	// Missing log directory is an empty, valid envelope rather than an error.
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	tool := &LogReadTool{LogDir: missing, SessionDir: sessDir}
	res, err := tool.Execute(ctx, "c", json.RawMessage(`{"scope":"session"}`), nil)
	if err != nil {
		t.Fatalf("missing log dir: %v", err)
	}
	env, _ := envelopeOf(t, res)
	if got := mustIntField(t, metaOf(t, env), "returned"); got != 0 {
		t.Fatalf("missing log dir returned = %d, want 0", got)
	}

	// A symlinked log root is refused.
	realRoot := t.TempDir()
	linkRoot := filepath.Join(t.TempDir(), "logs-link")
	if err := os.Symlink(realRoot, linkRoot); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	tool = &LogReadTool{LogDir: linkRoot, SessionDir: sessDir}
	if _, err := tool.Execute(ctx, "c", json.RawMessage(`{"scope":"all"}`), nil); err == nil {
		t.Fatal("symlinked log root was accepted")
	}
}

// --- session_log ------------------------------------------------------------

func sessionLogFixture(t *testing.T) (sessDir string) {
	t.Helper()
	sessDir = t.TempDir()
	saveTestSession(t, sessDir, "cur-sess", "", "", agentcore.MessageList{
		userTextMsg("hello"),
		assistantToolMsg("checking", "tc-1", "read", `{"path":"a.go"}`),
		toolResultMsg("tc-1", "read", "file content"),
		assistantTextMsg("done"),
	})
	saveTestSession(t, sessDir, "child-sess", "cur-sess", "task", agentcore.MessageList{userTextMsg("child hello")})
	saveTestSession(t, sessDir, "grand-sess", "child-sess", "task", agentcore.MessageList{userTextMsg("grand hello")})
	saveTestSession(t, sessDir, "other-sess", "", "", agentcore.MessageList{userTextMsg("other hello")})
	return sessDir
}

func TestSessionLogToolForwardTailAndFilters(t *testing.T) {
	sessDir := sessionLogFixture(t)
	tool := &SessionLogTool{SessionDir: sessDir}
	ctx := toolTestCtx("cur-sess")

	res, err := tool.Execute(ctx, "c", json.RawMessage(`{"format":"json","limit":2}`), nil)
	if err != nil {
		t.Fatalf("session_log forward: %v", err)
	}
	env, _ := envelopeOf(t, res)
	meta := metaOf(t, env)
	if meta["session_id"] != "cur-sess" {
		t.Fatalf("meta.session_id = %v", meta["session_id"])
	}
	if meta["header"] == nil {
		t.Fatal("meta.header missing")
	}
	if hdr := meta["header"].(map[string]any); hdr["id"] != "cur-sess" || hdr["version"] == nil {
		t.Fatalf("meta.header = %v", hdr)
	}
	if mustIntField(t, meta, "returned") != 2 {
		t.Fatalf("forward returned = %v, want 2", meta["returned"])
	}
	entries := env["entries"].([]any)
	if len(entries) != 2 {
		t.Fatalf("forward entries = %d, want 2", len(entries))
	}
	if roleOfEntry(entries[0]) != "user" {
		t.Fatalf("entries[0] role = %v, want user", roleOfEntry(entries[0]))
	}
	if !mustBoolField(t, meta, "truncated") {
		t.Fatal("forward limit=2 on 4 entries must be truncated")
	}
	nextOffset := int(meta["next_byte_offset"].(float64))
	if nextOffset <= 0 {
		t.Fatalf("next_byte_offset = %d, want > 0", nextOffset)
	}
	if int(meta["next_offset"].(float64)) != nextOffset {
		t.Fatalf("next_offset %v != next_byte_offset %d", meta["next_offset"], nextOffset)
	}

	// Second page from next_byte_offset.
	res, err = tool.Execute(ctx, "c", json.RawMessage(`{"format":"json","limit":2,"offset":`+strconv.Itoa(nextOffset)+`}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	env, _ = envelopeOf(t, res)
	meta = metaOf(t, env)
	entries = env["entries"].([]any)
	if len(entries) != 2 || mustIntField(t, meta, "returned") != 2 {
		t.Fatalf("page 2 entries = %d returned=%v", len(entries), meta["returned"])
	}
	if mustBoolField(t, meta, "truncated") {
		t.Fatal("page 2 truncated = true at EOF")
	}

	// Tail returns newest entries in file order.
	res, err = tool.Execute(ctx, "c", json.RawMessage(`{"format":"json","tail":2}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	env, _ = envelopeOf(t, res)
	entries = env["entries"].([]any)
	if len(entries) != 2 {
		t.Fatalf("tail entries = %d, want 2", len(entries))
	}
	if roleOfEntry(entries[0]) != "toolResult" || roleOfEntry(entries[1]) != "assistant" {
		t.Fatalf("tail roles = %v,%v want toolResult,assistant", roleOfEntry(entries[0]), roleOfEntry(entries[1]))
	}

	// include_tools=false filters toolResult and assistant tool-call entries.
	res, err = tool.Execute(ctx, "c", json.RawMessage(`{"format":"json","tail":2,"include_tools":false}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	env, _ = envelopeOf(t, res)
	entries = env["entries"].([]any)
	if len(entries) != 2 {
		t.Fatalf("tail include_tools=false entries = %d, want 2 (user, assistant done)", len(entries))
	}
	if roleOfEntry(entries[0]) != "user" || roleOfEntry(entries[1]) != "assistant" {
		t.Fatalf("filtered roles = %v,%v", roleOfEntry(entries[0]), roleOfEntry(entries[1]))
	}
	if hasToolCall(entries[1]) {
		t.Fatal("include_tools=false returned an assistant tool call entry")
	}

	// Forward pagination applies include_tools before the limit.
	res, err = tool.Execute(ctx, "c", json.RawMessage(`{"format":"json","limit":2,"include_tools":false}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	env, _ = envelopeOf(t, res)
	entries = env["entries"].([]any)
	if len(entries) != 2 || roleOfEntry(entries[0]) != "user" || roleOfEntry(entries[1]) != "assistant" {
		t.Fatalf("forward include_tools=false roles = %v", entryRoles(entries))
	}

	// format=text renders the untrusted wrapper inside a JSON envelope.
	res, err = tool.Execute(ctx, "c", json.RawMessage(`{"tail":4}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	env, text := envelopeOf(t, res)
	txt, ok := env["text"].(string)
	if !ok {
		t.Fatalf("format=text envelope has no text string: %v", env)
	}
	if !strings.Contains(txt, `<session-content untrusted="true"`) {
		t.Fatalf("text missing untrusted wrapper: %q", txt)
	}
	for _, want := range []string{"hello", "done", "tool_result", "checking"} {
		if !strings.Contains(txt, want) {
			t.Fatalf("text missing %q: %q", want, txt)
		}
	}
	if !json.Valid([]byte(text)) {
		t.Fatal("text envelope is not valid JSON")
	}
}

func roleOfEntry(v any) string {
	m, ok := v.(map[string]any)
	if !ok {
		return ""
	}
	msg, ok := m["message"].(map[string]any)
	if !ok {
		return ""
	}
	role, _ := msg["role"].(string)
	return role
}

func entryRoles(entries []any) []string {
	out := make([]string, len(entries))
	for i := range entries {
		out[i] = roleOfEntry(entries[i])
	}
	return out
}

func hasToolCall(entry any) bool {
	m, ok := entry.(map[string]any)
	if !ok {
		return false
	}
	msg, ok := m["message"].(map[string]any)
	if !ok {
		return false
	}
	content, ok := msg["content"].([]any)
	if !ok {
		return false
	}
	for _, c := range content {
		cm, ok := c.(map[string]any)
		if ok && cm["type"] == "toolCall" {
			return true
		}
	}
	return false
}

func TestSessionLogToolOversizedEntryOmitted(t *testing.T) {
	sessDir := t.TempDir()
	big := strings.Repeat("q", 4000)
	saveTestSession(t, sessDir, "big-sess", "", "", agentcore.MessageList{userTextMsg(big), userTextMsg("small")})
	tool := &SessionLogTool{SessionDir: sessDir}
	ctx := toolTestCtx("big-sess")

	res, err := tool.Execute(ctx, "c", json.RawMessage(`{"format":"json","max_entry_bytes":1024}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	env, _ := envelopeOf(t, res)
	entries := env["entries"].([]any)
	if len(entries) != 2 {
		t.Fatalf("entries = %d, want 2", len(entries))
	}
	omitted, ok := entries[0].(map[string]any)
	if !ok || omitted["omitted"] != true {
		t.Fatalf("first entry not omitted: %v", entries[0])
	}
	if got := int(omitted["bytes"].(float64)); got < len(big) {
		t.Fatalf("omitted bytes = %d, want >= %d", got, len(big))
	}
	if sha, _ := omitted["sha256"].(string); len(sha) != 64 {
		t.Fatalf("omitted sha256 = %q, want 64 hex chars", sha)
	}
	if _, hasRaw := omitted["message"]; hasRaw {
		t.Fatal("omitted entry leaked its message")
	}
	if !strings.Contains(string(mustJSON(t, env)), "small") {
		t.Fatal("small entry lost")
	}
	if meta := metaOf(t, env); !mustBoolField(t, meta, "truncated") {
		t.Fatal("meta.truncated = false with an omitted entry")
	}

	// format=text also reports the omission.
	res, err = tool.Execute(ctx, "c", json.RawMessage(`{"max_entry_bytes":1024}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	env, _ = envelopeOf(t, res)
	if txt := env["text"].(string); !strings.Contains(txt, "omitted oversized entry") {
		t.Fatalf("text = %q, want omitted marker", txt)
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestSessionLogToolTinyMaxBytesValidJSON(t *testing.T) {
	sessDir := t.TempDir()
	var msgs agentcore.MessageList
	for i := 0; i < 8; i++ {
		msgs = append(msgs, userTextMsg("message-"+strconv.Itoa(i)+"-"+strings.Repeat("y", 120)))
	}
	saveTestSession(t, sessDir, "tiny-sess", "", "", msgs)
	tool := &SessionLogTool{SessionDir: sessDir}
	ctx := toolTestCtx("tiny-sess")

	for _, args := range []string{
		`{"format":"json","max_bytes":1024}`,
		`{"format":"text","max_bytes":1024}`,
		`{"format":"json","max_bytes":1024,"tail":200}`,
	} {
		res, err := tool.Execute(ctx, "c", json.RawMessage(args), nil)
		if err != nil {
			t.Fatalf("%s: %v", args, err)
		}
		env, text := envelopeOf(t, res)
		if len(text) > 1024 {
			t.Fatalf("%s: envelope length %d > 1024", args, len(text))
		}
		meta := metaOf(t, env)
		if got := mustIntField(t, meta, "bytes"); got != len(text) {
			t.Fatalf("%s: meta.bytes = %d, envelope len = %d", args, got, len(text))
		}
		if !mustBoolField(t, meta, "truncated") {
			t.Fatalf("%s: meta.truncated = false after tiny max_bytes", args)
		}
		if args == `{"format":"json","max_bytes":1024}` {
			entries := env["entries"].([]any)
			if len(entries) != mustIntField(t, meta, "returned") {
				t.Fatalf("returned mismatch: %d vs %d", len(entries), mustIntField(t, meta, "returned"))
			}
		} else if args == `{"format":"text","max_bytes":1024}` {
			txt, ok := env["text"].(string)
			if !ok || !strings.Contains(txt, `<session-content untrusted="true"`) {
				t.Fatalf("text wrapper lost under tiny max_bytes: %q", txt)
			}
		}
	}
}

func TestSessionLogToolTextTruncatesHugeEntryKeepingWrapper(t *testing.T) {
	sessDir := t.TempDir()
	big := strings.Repeat("w", 5000)
	saveTestSession(t, sessDir, "text-big-sess", "", "", agentcore.MessageList{userTextMsg(big)})
	tool := &SessionLogTool{SessionDir: sessDir}
	ctx := toolTestCtx("text-big-sess")
	res, err := tool.Execute(ctx, "c", json.RawMessage(`{"format":"text","max_bytes":1024}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	env, text := envelopeOf(t, res)
	if len(text) > 1024 {
		t.Fatalf("envelope length %d > 1024", len(text))
	}
	txt := env["text"].(string)
	if !strings.Contains(txt, `<session-content untrusted="true"`) || !strings.Contains(txt, `</session-content>`) {
		t.Fatalf("truncated text lost the untrusted wrapper boundaries: %q", txt)
	}
	if !strings.Contains(txt, "wwww") {
		t.Fatalf("truncated text lost the entry content prefix: %q", txt)
	}
	if strings.Contains(txt, big) {
		t.Fatal("truncated text still contains the full oversized entry")
	}
	if meta := metaOf(t, env); !mustBoolField(t, meta, "truncated") {
		t.Fatal("meta.truncated = false after text truncation")
	}
}

func TestSessionLogToolTailBudgetCut(t *testing.T) {
	if testing.Short() {
		t.Skip("1+ MiB tail budget test skipped in -short")
	}
	sessDir := t.TempDir()
	big := strings.Repeat("a", 380<<10)
	var msgs agentcore.MessageList
	msgs = append(msgs, userTextMsg("one-"+big), userTextMsg("two-"+big), userTextMsg("three-"+big))
	saveTestSession(t, sessDir, "tail-budget-sess", "", "", msgs)
	tool := &SessionLogTool{SessionDir: sessDir}
	ctx := toolTestCtx("tail-budget-sess")

	res, err := tool.Execute(ctx, "c", json.RawMessage(`{"format":"json","tail":3,"max_entry_bytes":1048576,"max_scan_bytes":1048576,"max_bytes":1048576}`), nil)
	if err != nil {
		t.Fatalf("tail budget: %v", err)
	}
	env, _ := envelopeOf(t, res)
	meta := metaOf(t, env)
	if !mustBoolField(t, meta, "scan_truncated") {
		t.Fatal("meta.scan_truncated = false for a >1 MiB tail with a 1 MiB budget")
	}
	if !mustBoolField(t, meta, "partial_line_omitted") {
		t.Fatal("meta.partial_line_omitted = false for a mid-line budget cut")
	}
	entries := env["entries"].([]any)
	if len(entries) < 1 || len(entries) > 2 {
		t.Fatalf("tail budget entries = %d, want 1..2 complete entries", len(entries))
	}
	for _, e := range entries {
		m, ok := e.(map[string]any)
		if !ok || m["omitted"] == true {
			t.Fatalf("partial entry emitted: %v", e)
		}
	}
	if got := int(meta["next_byte_offset"].(float64)); got <= 0 || got >= int(meta["next_byte_offset"].(float64))+1 {
		t.Fatalf("next_byte_offset = %d", got)
	}
}

func TestSessionLogToolAuthorizationAndValidation(t *testing.T) {
	sessDir := sessionLogFixture(t)
	tool := &SessionLogTool{SessionDir: sessDir}
	ctx := toolTestCtx("cur-sess")

	// Descendant lineage is allowed (child and grandchild), unrelated is refused.
	for _, tc := range []struct {
		id   string
		want string
	}{
		{"child-sess", "child hello"},
		{"grand-sess", "grand hello"},
	} {
		res, err := tool.Execute(ctx, "c", json.RawMessage(`{"session_id":"`+tc.id+`","format":"json"}`), nil)
		if err != nil {
			t.Fatalf("session_id=%s: %v", tc.id, err)
		}
		env, text := envelopeOf(t, res)
		if metaOf(t, env)["session_id"] != tc.id {
			t.Fatalf("session_id=%s meta.session_id = %v", tc.id, metaOf(t, env)["session_id"])
		}
		if !strings.Contains(text, tc.want) {
			t.Fatalf("session_id=%s output missing %q", tc.id, tc.want)
		}
	}
	if _, err := tool.Execute(ctx, "c", json.RawMessage(`{"session_id":"other-sess"}`), nil); err == nil {
		t.Fatal("unrelated session_id succeeded")
	}
	if _, err := tool.Execute(ctx, "c", json.RawMessage(`{"session_id":"does-not-exist"}`), nil); err == nil {
		t.Fatal("unknown session_id succeeded")
	}
	if _, err := tool.Execute(ctx, "c", json.RawMessage(`{"session_id":"../evil"}`), nil); err == nil {
		t.Fatal("path-like session_id succeeded")
	}

	// No session context: deny everything, including an explicit session id.
	noSess := toolTestCtx("")
	for _, args := range []string{`{}`, `{"session_id":"cur-sess"}`, `{"job_id":"job-1"}`, `{"tail":1}`} {
		if _, err := tool.Execute(noSess, "c", json.RawMessage(args), nil); err == nil {
			t.Errorf("sessionless session_log %s succeeded", args)
		}
	}

	// Invalid argument combinations produce clear errors.
	for _, args := range []string{
		`{"offset":-1}`,
		`{"limit":0}`,
		`{"limit":201}`,
		`{"tail":0}`,
		`{"tail":201}`,
		`{"offset":0,"tail":5}`,
		`{"limit":5,"tail":5}`,
		`{"format":"xml"}`,
		`{"max_entry_bytes":512}`,
		`{"max_scan_bytes":512}`,
		`{"max_bytes":512}`,
		`{"session_id":"cur-sess","job_id":"job-1"}`,
	} {
		if _, err := tool.Execute(ctx, "c", json.RawMessage(args), nil); err == nil {
			t.Errorf("session_log %s succeeded, want error", args)
		}
	}

	// job_id without a registry is a clear unsupported error.
	if _, err := tool.Execute(ctx, "c", json.RawMessage(`{"job_id":"job-1"}`), nil); err == nil ||
		!strings.Contains(err.Error(), "job_id") {
		t.Fatalf("job_id without registry error = %v", err)
	}

	// job_id with a registry resolves the child session and still enforces lineage.
	jobs := NewSubAgentJobs()
	t.Cleanup(jobs.Shutdown)
	job := jobs.Start("task", "child job", "prompt", ctx, func(context.Context, string) (string, string, error) {
		return "report", "child-sess", nil
	})
	waitCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if !job.wait(waitCtx) {
		t.Fatal("test job did not settle")
	}
	withJobs := &SessionLogTool{SessionDir: sessDir, Jobs: jobs}
	res, err := withJobs.Execute(ctx, "c", json.RawMessage(`{"job_id":"`+job.ID()+`","format":"json"}`), nil)
	if err != nil {
		t.Fatalf("job_id resolve: %v", err)
	}
	env, _ := envelopeOf(t, res)
	if metaOf(t, env)["session_id"] != "child-sess" {
		t.Fatalf("job_id meta.session_id = %v, want child-sess", metaOf(t, env)["session_id"])
	}
	if _, err := withJobs.Execute(ctx, "c", json.RawMessage(`{"job_id":"job-unknown"}`), nil); err == nil {
		t.Fatal("unknown job_id succeeded")
	}

	// A header naming another session is refused even when the file name matches.
	badDir := t.TempDir()
	now := time.Now().UTC()
	otherHeader, _ := json.Marshal(session.SessionHeader{Version: session.SchemaVersion, ID: "different", CreatedAt: now, UpdatedAt: now})
	badPath := filepath.Join(badDir, session.FileName("mismatch-a"))
	if err := os.WriteFile(badPath, append(otherHeader, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	badTool := &SessionLogTool{SessionDir: badDir}
	if _, err := badTool.Execute(toolTestCtx("mismatch-a"), "c", json.RawMessage(`{"format":"json"}`), nil); err == nil {
		t.Fatal("header id mismatch was accepted")
	}

	// A symlinked session file is refused.
	realDir := t.TempDir()
	saveTestSession(t, realDir, "real-sess", "", "", agentcore.MessageList{userTextMsg("real")})
	linkDir := t.TempDir()
	if err := os.Symlink(filepath.Join(realDir, session.FileName("real-sess")), filepath.Join(linkDir, session.FileName("link-sess"))); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	linkTool := &SessionLogTool{SessionDir: linkDir}
	if _, err := linkTool.Execute(toolTestCtx("link-sess"), "c", json.RawMessage(`{"format":"json"}`), nil); err == nil {
		t.Fatal("symlinked session file was accepted")
	}
}

func TestSessionLogToolRedactionAndUntrustedBoundary(t *testing.T) {
	sessDir := t.TempDir()
	secret := "sk-abcdefghijklmnop1234"
	now := time.Now().UTC()
	msgs := agentcore.MessageList{
		agentcore.UserMessage{
			RoleField: agentcore.RoleUser,
			Timestamp: now.UnixMilli(),
			Origin:    agentcore.UserMessageOriginSubAgentReport,
			OutcomeIDs: []string{
				"out-abc123",
			},
			Content: agentcore.ContentList{agentcore.NewTextContent("Authorization: Bearer " + secret + " hello")},
		},
		agentcore.AssistantMessage{
			RoleField:    agentcore.RoleAssistant,
			Timestamp:    now.UnixMilli() + 1,
			StopReason:   agentcore.StopReasonError,
			ErrorMessage: "api_key=supersecretvalue rejected",
			Content:      agentcore.ContentList{agentcore.NewTextContent("failed with token=" + secret)},
		},
		assistantToolMsg("calling", "tc-secret", "fetch", `{"api_key":"supersecretarg","url":"https://example.test"}`),
	}
	saveTestSession(t, sessDir, "redact-sess", "", "", msgs)
	tool := &SessionLogTool{SessionDir: sessDir}
	ctx := toolTestCtx("redact-sess")

	// format=text: untrusted wrapper plus redacted secrets, Origin/OutcomeIDs kept.
	res, err := tool.Execute(ctx, "c", json.RawMessage(`{"format":"text"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	env, text := envelopeOf(t, res)
	if strings.Contains(text, secret) || strings.Contains(text, "supersecretvalue") || strings.Contains(text, "supersecretarg") {
		t.Fatalf("text output leaked a credential: %s", text)
	}
	txt := env["text"].(string)
	for _, want := range []string{"<session-content untrusted=\"true\"", "[REDACTED]", "origin=subagent_report", "outcome_ids=out-abc123", "stop_reason=error", "failed"} {
		if !strings.Contains(txt, want) {
			t.Fatalf("text output missing %q: %q", want, txt)
		}
	}

	// format=json: the entry JSON is also redacted and keeps Origin/OutcomeIDs.
	res, err = tool.Execute(ctx, "c", json.RawMessage(`{"format":"json"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	env, text = envelopeOf(t, res)
	if strings.Contains(text, secret) || strings.Contains(text, "supersecretvalue") || strings.Contains(text, "supersecretarg") {
		t.Fatalf("json output leaked a credential: %s", text)
	}
	entries := env["entries"].([]any)
	first := entries[0].(map[string]any)
	msg := first["message"].(map[string]any)
	if msg["origin"] != "subagent_report" {
		t.Fatalf("entry JSON origin = %v", msg["origin"])
	}
	ids, ok := msg["outcomeIds"].([]any)
	if !ok || len(ids) != 1 || ids[0] != "out-abc123" {
		t.Fatalf("entry JSON outcomeIds = %v", msg["outcomeIds"])
	}
}
