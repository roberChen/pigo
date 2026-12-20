package agenthost

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/cli"
	"github.com/roberChen/pigo/internal/provider"
)

// Tests for the translation table (translate.go): agentcore.AgentEvent →
// agenthost.Event (spec-tui-host-split §4.1). The table used to live in the TUI
// bridge; it moved here with the migration, and so did its coverage.
//
// The phase-1 guard that asserted translate.go declared no function is gone: the
// table is implemented now.

// collect runs a translator and returns every frame it emitted.
func collect(runID string) (*translator, *[]Event) {
	var got []Event
	tr := &translator{runID: runID, emit: func(ev Event) { got = append(got, ev) }}
	return tr, &got
}

// TestG01_TranslateTable walks every agent event the loop can emit and asserts
// the frame it becomes (or that it becomes none).
func TestG01_TranslateTable(t *testing.T) {
	t.Run("text deltas keep their boundaries", func(t *testing.T) {
		tr, got := collect("run-1")
		tr.OnText("Hel")
		tr.OnText("")
		tr.OnText("lo")
		if len(*got) != 2 {
			t.Fatalf("got %d frames, want 2 (an empty delta emits nothing): %#v", len(*got), *got)
		}
		if d, ok := (*got)[0].(TextDelta); !ok || d.Delta != "Hel" || d.RunID != "run-1" {
			t.Fatalf("frame 0 = %#v, want TextDelta{run-1, Hel}", (*got)[0])
		}
		if d, ok := (*got)[1].(TextDelta); !ok || d.Delta != "lo" {
			t.Fatalf("frame 1 = %#v, want TextDelta{lo}", (*got)[1])
		}
	})

	t.Run("thinking delta carries the cumulative text", func(t *testing.T) {
		tr, got := collect("run-2")
		partial := agentcore.AssistantMessage{
			RoleField: agentcore.RoleAssistant,
			Content:   agentcore.ContentList{agentcore.NewThinkingContent("step 1, step 2")},
		}
		tr.OnEvent(agentcore.MessageUpdateEvent{
			Message:               partial,
			AssistantMessageEvent: provider.StreamThinkingEvent{},
		})
		if len(*got) != 1 {
			t.Fatalf("got %d frames, want 1", len(*got))
		}
		td, ok := (*got)[0].(ThinkingDelta)
		if !ok || td.Text != "step 1, step 2" || td.RunID != "run-2" {
			t.Fatalf("frame = %#v, want ThinkingDelta with the cumulative text", (*got)[0])
		}
	})

	t.Run("a text update event produces no frame", func(t *testing.T) {
		tr, got := collect("run-3")
		tr.OnEvent(agentcore.MessageUpdateEvent{
			Message: agentcore.AssistantMessage{
				RoleField: agentcore.RoleAssistant,
				Content:   agentcore.ContentList{agentcore.NewTextContent("hi")},
			},
			AssistantMessageEvent: provider.StreamTextEvent{},
		})
		if len(*got) != 0 {
			t.Fatalf("text updates must not become frames (OnText carries them): %#v", *got)
		}
	})

	t.Run("turn end copies the message and results", func(t *testing.T) {
		tr, got := collect("run-4")
		msg := agentcore.AssistantMessage{
			RoleField: agentcore.RoleAssistant,
			Content:   agentcore.ContentList{agentcore.NewTextContent("answer")},
			Usage:     &agentcore.Usage{InputTokens: 3},
		}
		results := []agentcore.ToolResultMessage{{
			RoleField:  agentcore.RoleToolResult,
			ToolCallID: "call-1",
			Content:    agentcore.ContentList{agentcore.NewTextContent("ok")},
		}}
		tr.OnTurnEnd(msg, results)
		if len(*got) != 1 {
			t.Fatalf("got %d frames, want 1", len(*got))
		}
		te, ok := (*got)[0].(TurnEnd)
		if !ok || te.RunID != "run-4" || len(te.Results) != 1 {
			t.Fatalf("frame = %#v, want TurnEnd", (*got)[0])
		}
		// Mutating the frame must not reach the loop's own values.
		msg.Usage.InputTokens = 99
		if got := te.Message.Usage.InputTokens; got != 3 {
			t.Fatalf("TurnEnd.Message.Usage aliases the source: got %d, want 3", got)
		}
	})

	t.Run("tool start decodes and clones its arguments", func(t *testing.T) {
		tr, got := collect("run-5")
		src := map[string]any{"cmd": "ls", "nested": map[string]any{"k": "v"}}
		raw, _ := json.Marshal(src)
		tr.OnEvent(agentcore.ToolExecutionStartEvent{ToolCallID: "call-1", ToolName: "bash", Args: json.RawMessage(raw)})
		if len(*got) != 1 {
			t.Fatalf("got %d frames, want 1", len(*got))
		}
		ts, ok := (*got)[0].(ToolStart)
		if !ok || ts.ID != "call-1" || ts.Name != "bash" {
			t.Fatalf("frame = %#v, want ToolStart", (*got)[0])
		}
		if ts.Input["cmd"] != "ls" {
			t.Fatalf("Input = %#v, want the decoded map", ts.Input)
		}
		if ts.RawArgs != "" {
			t.Fatalf("RawArgs = %q, want empty when the input decoded", ts.RawArgs)
		}
		// The frame's map is its own: a front-end that edits it cannot reach the
		// executor's map.
		ts.Input["cmd"] = "rm -rf /"
		nested, _ := ts.Input["nested"].(map[string]any)
		nested["k"] = "mutated"
		if src["cmd"] != "ls" || src["nested"].(map[string]any)["k"] != "v" {
			t.Fatalf("ToolStart.Input aliases the source arguments: %#v", src)
		}
	})

	t.Run("raw args are trimmed and rune-truncated", func(t *testing.T) {
		tr, got := collect("run-6")
		long := strings.Repeat("é", rawArgsLimit+10)
		tr.OnEvent(agentcore.ToolExecutionStartEvent{ToolCallID: "c", ToolName: "t", Args: long})
		ts := (*got)[0].(ToolStart)
		if ts.Input != nil {
			t.Fatalf("Input = %#v, want nil for unparseable raw args", ts.Input)
		}
		runes := []rune(ts.RawArgs)
		if len(runes) != rawArgsLimit+1 || !strings.HasSuffix(ts.RawArgs, "…") {
			t.Fatalf("RawArgs has %d runes and suffix %q, want %d + ellipsis",
				len(runes), ts.RawArgs[len(ts.RawArgs)-3:], rawArgsLimit)
		}
		// The empty object and the JSON null are not worth showing.
		for _, empty := range []any{json.RawMessage("{}"), json.RawMessage("null"), "  ", []byte(nil)} {
			tr2, got2 := collect("run-6")
			tr2.OnEvent(agentcore.ToolExecutionStartEvent{ToolCallID: "c", ToolName: "t", Args: empty})
			if r := (*got2)[0].(ToolStart).RawArgs; r != "" {
				t.Fatalf("RawArgs(%#v) = %q, want empty", empty, r)
			}
		}
	})

	t.Run("tool update produces no frame", func(t *testing.T) {
		tr, got := collect("run-7")
		tr.OnEvent(agentcore.ToolExecutionUpdateEvent{
			ToolCallID:    "call-1",
			ToolName:      "bash",
			PartialResult: agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent("progress")}},
		})
		if len(*got) != 0 {
			t.Fatalf("ToolExecutionUpdateEvent must not become a frame (the attachment channel carries it): %#v", *got)
		}
	})

	t.Run("tool end clones details and reports sharing", func(t *testing.T) {
		tr, got := collect("run-8")
		details := map[string]any{"path": "a.go", "lines": []any{"1", "2"}}
		tr.OnEvent(agentcore.ToolExecutionEndEvent{
			ToolCallID: "call-1",
			ToolName:   "edit",
			Result:     agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent("edited")}, Details: details},
		})
		te, ok := (*got)[0].(ToolEnd)
		if !ok || !te.OK || te.Result != "edited" || te.ID != "call-1" {
			t.Fatalf("frame = %#v, want ToolEnd{OK: true, Result: edited}", (*got)[0])
		}
		if te.DetailsShared {
			t.Fatal("DetailsShared = true for a built-in map shape")
		}
		te.Details.(map[string]any)["path"] = "mutated"
		if details["path"] != "a.go" {
			t.Fatalf("ToolEnd.Details aliases the executor's map: %#v", details)
		}

		// An opaque third-party value is passed through and flagged.
		type opaque struct{ X int }
		tr2, got2 := collect("run-8")
		tr2.OnEvent(agentcore.ToolExecutionEndEvent{
			ToolCallID: "call-2",
			Result:     agentcore.AgentToolResult{Details: opaque{X: 1}},
			IsError:    true,
		})
		te2 := (*got2)[0].(ToolEnd)
		if te2.OK {
			t.Fatal("IsError must translate to OK=false")
		}
		if !te2.DetailsShared {
			t.Fatal("DetailsShared = false for an unrecognised type")
		}
	})

	t.Run("sub-agent progress clones its blocks", func(t *testing.T) {
		tr, got := collect("run-9")
		blocks := []agentcore.SubAgentBlock{{Seq: 1, Kind: agentcore.SubAgentBlockText, Detail: "hi"}}
		started := time.Unix(1700000000, 0)
		tr.OnEvent(agentcore.SubAgentProgressEvent{
			ToolCallID: "job-1", Description: "desc", Activity: "Editing",
			Tokens: 42, Blocks: blocks, StartedAt: started,
		})
		p, ok := (*got)[0].(SubAgentProgress)
		if !ok || p.ID != "job-1" || p.Desc != "desc" || p.Tokens != 42 || !p.StartedAt.Equal(started) {
			t.Fatalf("frame = %#v, want SubAgentProgress", (*got)[0])
		}
		blocks[0].Detail = "mutated"
		if p.Blocks[0].Detail != "hi" {
			t.Fatalf("SubAgentProgress.Blocks aliases the source slice: %#v", p.Blocks)
		}
		tr.OnEvent(agentcore.SubAgentEndEvent{ToolCallID: "job-1"})
		if e, ok := (*got)[1].(SubAgentEnd); !ok || e.ID != "job-1" {
			t.Fatalf("frame 1 = %#v, want SubAgentEnd", (*got)[1])
		}
	})

	t.Run("compaction and telemetry frames", func(t *testing.T) {
		tr, got := collect("run-10")
		tr.OnEvent(agentcore.CompactionStartEvent{Reason: "threshold", TokensBefore: 900, Attempt: 2})
		tr.OnEvent(agentcore.CompactionEvent{Reason: "threshold", TokensBefore: 100, TokensAfter: 40, SummarizedCount: 3, KeptCount: 2})
		tr.OnEvent(agentcore.TelemetryEvent{Turns: 1})
		cs, ok := (*got)[0].(CompactionStart)
		if !ok || cs.Attempt != 2 || cs.RunID != "run-10" {
			t.Fatalf("frame 0 = %#v, want CompactionStart{Attempt: 2}", (*got)[0])
		}
		if cs.Reason != "threshold" || cs.TokensBefore != 900 {
			t.Fatalf("CompactionStart = %+v, want Reason=threshold TokensBefore=900", cs)
		}
		cp, ok := (*got)[1].(Compaction)
		if !ok || cp.Ev.TokensAfter != 40 {
			t.Fatalf("frame 1 = %#v, want Compaction", (*got)[1])
		}
		if _, ok := (*got)[2].(Telemetry); !ok {
			t.Fatalf("frame 2 = %#v, want Telemetry", (*got)[2])
		}
	})

	t.Run("telemetry frame deep-copies the tool durations map", func(t *testing.T) {
		tr, got := collect("run-10b")
		holder := cli.NewTelemetryHolder()
		tr.onTelemetry = holder.Fold
		src := map[string]agentcore.ToolTiming{"bash": {Count: 1, TotalMs: 10}}
		tr.OnEvent(agentcore.TelemetryEvent{Turns: 1, ToolDurationsMs: src})
		if len(*got) != 1 {
			t.Fatalf("got %d frames, want 1", len(*got))
		}
		tel, ok := (*got)[0].(Telemetry)
		if !ok {
			t.Fatalf("frame = %#v, want Telemetry", (*got)[0])
		}
		// Mutating the frame's map must not reach the host's folded telemetry:
		// the frame is the front-end's own copy, folded before it was emitted.
		tel.Ev.ToolDurationsMs["bash"] = agentcore.ToolTiming{Count: 99, TotalMs: 999}
		if last := holder.Last(); last == nil || last.ToolDurationsMs["bash"].Count != 1 || last.ToolDurationsMs["bash"].TotalMs != 10 {
			t.Fatalf("Telemetry.Ev.ToolDurationsMs aliases the host's folded event: holder last = %+v", last)
		}
		if got := holder.CumulativeToolDurations()["bash"]; got.Count != 1 || got.TotalMs != 10 {
			t.Fatalf("host cumulative tool timings changed by a frame mutation: %+v", got)
		}
		if got := src["bash"]; got.Count != 1 || got.TotalMs != 10 {
			t.Fatalf("frame map mutation reached the source event: %+v", got)
		}
		// The reverse direction too: mutating the source map must not reach the
		// frame the front-end keeps.
		src["bash"] = agentcore.ToolTiming{Count: 7, TotalMs: 70}
		if got := tel.Ev.ToolDurationsMs["bash"]; got.Count != 99 || got.TotalMs != 999 {
			t.Fatalf("Telemetry.Ev.ToolDurationsMs aliases the source map: got %+v, want the frame's own value", got)
		}
	})

	t.Run("successful compaction flags the persisted cursor", func(t *testing.T) {
		tr, _ := collect("run-11")
		compacted := 0
		tr.onCompacted = func() { compacted++ }
		tr.OnEvent(agentcore.CompactionEvent{TokensBefore: 10, TokensAfter: 10, Retrying: true, ErrorMessage: "boom"})
		if compacted != 0 {
			t.Fatal("a retrying failure must not flag the cursor")
		}
		tr.OnEvent(agentcore.CompactionEvent{TokensBefore: 10, TokensAfter: 4, SummarizedCount: 2})
		if compacted != 1 {
			t.Fatalf("onCompacted calls = %d, want 1 for a successful compaction", compacted)
		}
	})

	t.Run("lifecycle events produce no frame", func(t *testing.T) {
		tr, got := collect("run-12")
		tr.OnEvent(agentcore.AgentStartEvent{SessionID: "s"})
		tr.OnEvent(agentcore.TurnStartEvent{})
		tr.OnEvent(agentcore.MessageStartEvent{})
		tr.OnEvent(agentcore.MessageEndEvent{})
		tr.OnEvent(agentcore.TurnEndEvent{})
		tr.OnEvent(agentcore.AgentEndEvent{})
		if len(*got) != 0 {
			t.Fatalf("lifecycle events must not become frames: %#v", *got)
		}
	})
}

// TestG01_ArgsToMap pins the argument coercion the tool card depends on.
func TestG01_ArgsToMap(t *testing.T) {
	if got := argsToMap(map[string]any{"a": 1.0}); got["a"] != 1.0 {
		t.Fatalf("map passthrough = %#v", got)
	}
	if got := argsToMap(json.RawMessage(`{"b":"x"}`)); got["b"] != "x" {
		t.Fatalf("RawMessage decode = %#v", got)
	}
	if got := argsToMap([]byte(`{"c":true}`)); got["c"] != true {
		t.Fatalf("[]byte decode = %#v", got)
	}
	if got := argsToMap(`{"d":2}`); got["d"] != 2.0 {
		t.Fatalf("string decode = %#v", got)
	}
	for _, bad := range []any{nil, 42, json.RawMessage(`[1,2]`), json.RawMessage(``), json.RawMessage(`not json`)} {
		if got := argsToMap(bad); got != nil {
			t.Fatalf("argsToMap(%#v) = %#v, want nil", bad, got)
		}
	}
}

// TestG11_CloneIsolation proves the deep-copy boundary: a front-end mutating a
// frame or a snapshot cannot reach host state.
func TestG11_CloneIsolation(t *testing.T) {
	t.Run("tool end details copy built-in containers", func(t *testing.T) {
		src := map[string]any{
			"list":   []any{map[string]any{"deep": "v"}},
			"todos":  []agenttool.TodoItem{{Content: "x"}},
			"labels": []string{"a"},
		}
		got, shared := cloneDetails(src)
		if shared {
			t.Fatal("shared = true for built-in containers")
		}
		m := got.(map[string]any)
		m["list"].([]any)[0].(map[string]any)["deep"] = "mutated"
		m["todos"].([]agenttool.TodoItem)[0].Content = "mutated"
		m["labels"].([]string)[0] = "mutated"
		if src["list"].([]any)[0].(map[string]any)["deep"] != "v" {
			t.Fatal("nested map aliased")
		}
		if src["todos"].([]agenttool.TodoItem)[0].Content != "x" {
			t.Fatal("todo slice aliased")
		}
		if src["labels"].([]string)[0] != "a" {
			t.Fatal("string slice aliased")
		}
	})

	t.Run("snapshot values cannot be mutated into host state", func(t *testing.T) {
		t.Setenv("PIGO_HOME", t.TempDir())
		h, err := New(Spec{}, nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		snap := h.Snapshot()
		if len(snap.Tools) > 0 {
			snap.Tools[0].Name = "mutated"
		}
		// Commands() hands out a copy, not the catalog itself.
		cmds := h.Commands()
		if len(cmds) == 0 {
			t.Fatal("Commands() is empty: the catalog did not build")
		}
		cmds[0].Name = "mutated"
		if got := h.Commands()[0].Name; got == "mutated" {
			t.Fatal("Commands() returned the catalog's own slice")
		}
		// The host state was never touched.
		for _, ti := range h.Snapshot().Tools {
			if ti.Name == "mutated" {
				t.Fatal("Snapshot.Tools aliases the host's tool snapshot")
			}
		}
	})
}

// TestG01_RawToolArgs pins which payloads survive into RawArgs for display: a
// call whose arguments decoded needs no raw fallback, the empty-object forms are
// not noise, and a long malformed payload is clipped with an ellipsis.
func TestG01_RawToolArgs(t *testing.T) {
	parsed := map[string]any{"path": "a.go"}
	if got := rawToolArgs(map[string]any{"path": "a.go"}, parsed); got != "" {
		t.Errorf("parsed arguments should not keep raw text, got %q", got)
	}
	for _, empty := range []any{[]byte(`{}`), `null`, json.RawMessage("  "), nil} {
		if got := rawToolArgs(empty, nil); got != "" {
			t.Errorf("rawToolArgs(%v) = %q, want empty", empty, got)
		}
	}
	if got := rawToolArgs(`{"path":`, nil); got != `{"path":` {
		t.Errorf("rawToolArgs = %q, want the payload verbatim", got)
	}
	long := strings.Repeat("x", rawArgsLimit+50)
	got := rawToolArgs(long, nil)
	if runes := []rune(got); len(runes) != rawArgsLimit+1 || runes[len(runes)-1] != '…' {
		t.Errorf("long payload not clipped with an ellipsis: len=%d", len(runes))
	}
}
