// This file holds the hostconvert contract tests: every agenthost event has a
// wire frame (ViewChanged excepted), the frames decode back, and the done /
// close error mappings use the codes §4.5 fixes.
package hostconvert

import (
	"encoding/json"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
)

// in is the per-session identity every encode uses.
var in = EventInput{SessionID: "s1", Epoch: "e-1", Seq: 7}

// TestEveryAgentHostEventHasAWireFrame is the mapping guard: each concrete
// agenthost.Event type produces exactly the frame hostapi's frozen table names,
// and ViewChanged produces none.
func TestEveryAgentHostEventHasAWireFrame(t *testing.T) {
	cases := []struct {
		ev   agenthost.Event
		want string
	}{
		{agenthost.RunStarted{RunID: "r1", Prompt: "hi"}, hostapi.EventTypeRunStarted},
		{agenthost.TextDelta{RunID: "r1", Delta: "x"}, hostapi.EventTypeTextDelta},
		{agenthost.ThinkingDelta{RunID: "r1", Text: "t"}, hostapi.EventTypeThinkingDelta},
		{agenthost.TurnEnd{RunID: "r1"}, hostapi.EventTypeTurnEnd},
		{agenthost.ToolStart{RunID: "r1", ID: "c1", Name: "bash"}, hostapi.EventTypeToolStart},
		{agenthost.ToolEnd{RunID: "r1", ID: "c1", OK: true}, hostapi.EventTypeToolEnd},
		{agenthost.SubAgentProgress{RunID: "r1", ID: "a1"}, hostapi.EventTypeSubAgentProgress},
		{agenthost.SubAgentEnd{RunID: "r1", ID: "a1"}, hostapi.EventTypeSubAgentEnd},
		{agenthost.CompactionStart{RunID: "r1", Attempt: 1}, hostapi.EventTypeCompactionStart},
		{agenthost.CompactionProgress{RunID: "r1", Attempt: 1}, hostapi.EventTypeCompactionProgress},
		{agenthost.Compaction{RunID: "r1"}, hostapi.EventTypeCompaction},
		{agenthost.Telemetry{RunID: "r1"}, hostapi.EventTypeTelemetry},
		{agenthost.Done{RunID: "r1"}, hostapi.EventTypeDone},
		{agenthost.Notice{Rev: 1, Text: "n"}, hostapi.EventTypeNotice},
		{agenthost.QueueUpdate{Rev: 1}, hostapi.EventTypeQueueUpdate},
		{agenthost.ReloadNotice{Rev: 1, Text: "r"}, hostapi.EventTypeReloadNotice},
	}
	for _, tc := range cases {
		wire, ok := ToWireEvent(in, tc.ev)
		if !ok {
			t.Fatalf("%T produced no frame", tc.ev)
		}
		if wire.Type != tc.want {
			t.Fatalf("%T type = %q, want %q", tc.ev, wire.Type, tc.want)
		}
		if wire.SessionID != "s1" || wire.Epoch != "e-1" || wire.Seq != 7 {
			t.Fatalf("%T envelope = %+v", tc.ev, wire)
		}
		if len(wire.Data) == 0 {
			t.Fatalf("%T has no data payload", tc.ev)
		}
		if _, known := hostapi.EventDataTypes[wire.Type]; !known {
			t.Fatalf("%T maps to an unknown event type %q", tc.ev, wire.Type)
		}
	}

	// ViewChanged is host-internal: it never becomes a wire frame.
	if _, ok := ToWireEvent(in, agenthost.ViewChanged{Complete: true, ViewRev: 1}); ok {
		t.Fatal("ViewChanged must not produce a wire frame")
	}
}

// TestEventRoundTrip decodes each encoded frame back into the agenthost value.
func TestEventRoundTrip(t *testing.T) {
	assistant := agentcore.AssistantMessage{
		RoleField:  agentcore.RoleAssistant,
		Content:    agentcore.ContentList{agentcore.NewTextContent("answer")},
		Timestamp:  1700000000000,
		StopReason: "stop",
	}
	result := agentcore.ToolResultMessage{
		RoleField:  agentcore.RoleToolResult,
		ToolCallID: "c1",
		ToolName:   "bash",
		Content:    agentcore.ContentList{agentcore.NewTextContent("out")},
		Timestamp:  1700000000001,
	}
	cases := []agenthost.Event{
		agenthost.RunStarted{RunID: "r1", Prompt: "hi", Content: agentcore.ContentList{agentcore.NewTextContent("hi")}},
		agenthost.TextDelta{RunID: "r1", Delta: "abc"},
		agenthost.ThinkingDelta{RunID: "r1", Text: "deep"},
		agenthost.TurnEnd{RunID: "r1", Message: assistant, Results: []agentcore.ToolResultMessage{result}},
		agenthost.ToolStart{RunID: "r1", ID: "c1", Name: "bash", Input: map[string]any{"cmd": "ls"}, RawArgs: `{"cmd":"ls"}`},
		agenthost.ToolEnd{RunID: "r1", ID: "c1", OK: true, Result: "done", Details: map[string]any{"lines": float64(2)}},
		agenthost.SubAgentProgress{RunID: "r1", ID: "a1", Desc: "d", Activity: "working", Tokens: 12,
			Blocks: []agentcore.SubAgentBlock{{Seq: 1, Kind: "tool", ToolName: "bash"}}},
		agenthost.SubAgentEnd{RunID: "r1", ID: "a1"},
		agenthost.CompactionStart{RunID: "r1", Attempt: 2, Reason: "auto", TokensBefore: 100},
		agenthost.CompactionProgress{RunID: "r1", Attempt: 2, Thinking: "plan", Text: "draft",
			Content: agentcore.ContentList{agentcore.NewThinkingContent("plan"), agentcore.NewTextContent("draft")}},
		agenthost.Compaction{RunID: "r1", Ev: agentcore.CompactionEvent{
			Reason: "auto", TokensBefore: 100, TokensAfter: 40, SummarizedCount: 3, KeptCount: 1, Attempt: 1,
		}},
		agenthost.Telemetry{RunID: "r1", Ev: agentcore.TelemetryEvent{
			Turns: 2, ToolDurationsMs: map[string]agentcore.ToolTiming{"bash": {Count: 2, TotalMs: 30}},
			TruncationCount: 1, CompactionCount: 1, ContextUtilization: 0.5, ContextTokens: 10, ContextWindow: 20,
		}},
		agenthost.Done{RunID: "r1"},
		agenthost.Notice{Rev: 3, Text: "note"},
		agenthost.QueueUpdate{Rev: 4, Items: []agenthost.QueuedPrompt{{ID: 9, Text: "q", Display: "q",
			Content: agentcore.ContentList{agentcore.NewTextContent("q")}}}},
		agenthost.ReloadNotice{Rev: 5, Text: "reloaded"},
	}
	for _, ev := range cases {
		wire, ok := ToWireEvent(in, ev)
		if !ok {
			t.Fatalf("%T produced no frame", ev)
		}
		back, ok, err := FromWireEvent(wire)
		if err != nil || !ok {
			t.Fatalf("%T decode: ok=%v err=%v", ev, ok, err)
		}
		if got, want := typeName(back), typeName(ev); got != want {
			t.Fatalf("%T decoded as %s", ev, got)
		}
	}

	// Spot-check the fields a decoder must preserve.
	wire, _ := ToWireEvent(in, agenthost.TextDelta{RunID: "r1", Delta: "hey"})
	back, _, _ := FromWireEvent(wire)
	if td, ok := back.(agenthost.TextDelta); !ok || td.Delta != "hey" || td.RunID != "r1" {
		t.Fatalf("text.delta round trip = %+v", back)
	}

	wire, _ = ToWireEvent(in, agenthost.ToolEnd{RunID: "r1", ID: "c1", OK: false, Result: "boom",
		Details: map[string]any{"code": "E"}})
	back, _, _ = FromWireEvent(wire)
	te, ok := back.(agenthost.ToolEnd)
	if !ok || te.ID != "c1" || te.OK || te.Result != "boom" {
		t.Fatalf("tool.end round trip = %+v", back)
	}
	details, ok := te.Details.(map[string]any)
	if !ok || details["code"] != "E" {
		t.Fatalf("tool.end details round trip = %#v", te.Details)
	}

	// turn.end carries the assistant message and the tool results as messages.
	wire, _ = ToWireEvent(in, agenthost.TurnEnd{RunID: "r1", Message: assistant,
		Results: []agentcore.ToolResultMessage{result}})
	back, _, _ = FromWireEvent(wire)
	turn, ok := back.(agenthost.TurnEnd)
	if !ok {
		t.Fatalf("turn.end round trip = %T", back)
	}
	if turn.Message.StopReason != "stop" {
		t.Fatalf("turn.end message = %#v", turn.Message)
	}
	if len(turn.Results) != 1 {
		t.Fatalf("turn.end results = %d, want 1", len(turn.Results))
	}
	if turn.Results[0].ToolCallID != "c1" {
		t.Fatalf("turn.end result = %#v", turn.Results[0])
	}
}

// TestDoneErrorCodes pins the §4.5 mapping of the done frame.
func TestDoneErrorCodes(t *testing.T) {
	// A cancelled run: the hub passes Cancelled, the frame carries 1015.
	wire, ok := ToWireEvent(EventInput{SessionID: "s1", Epoch: "e-1", Seq: 1, Cancelled: true},
		agenthost.Done{RunID: "r1"})
	if !ok {
		t.Fatal("done produced no frame")
	}
	var data hostapi.WireDoneData
	mustUnmarshal(t, wire.Data, &data)
	if data.Error == nil || data.Error.Code != hostapi.ErrCodeCancelled {
		t.Fatalf("cancelled done error = %+v, want 1015", data.Error)
	}

	// A run failure: 1019, and a save warning: 1020, both on the same frame.
	wire, _ = ToWireEvent(in, agenthost.Done{RunID: "r1", Err: errString("provider exploded"),
		SaveWarning: errString("disk full")})
	mustUnmarshal(t, wire.Data, &data)
	if data.Error == nil || data.Error.Code != hostapi.ErrCodeRunFailed {
		t.Fatalf("failed done error = %+v, want 1019", data.Error)
	}
	if data.SaveWarning == nil || data.SaveWarning.Code != hostapi.ErrCodePersistFailed {
		t.Fatalf("done saveWarning = %+v, want 1020", data.SaveWarning)
	}

	// A clean run carries neither.
	wire, _ = ToWireEvent(in, agenthost.Done{RunID: "r1"})
	data = hostapi.WireDoneData{}
	mustUnmarshal(t, wire.Data, &data)
	if data.Error != nil || data.SaveWarning != nil {
		t.Fatalf("clean done = %+v, want no error and no warning", data)
	}
}

// TestCloseResultPrefersPersistErr pins §6.4 step 3.
func TestCloseResultPrefersPersistErr(t *testing.T) {
	res := ToWireCloseResult(agenthost.CloseResult{
		Closed:      true,
		ResumeHint:  "pigo --resume s1",
		SaveWarning: errString("earlier warning"),
		PersistErr:  errString("final write failed"),
	})
	if !res.OK || res.ResumeHint != "pigo --resume s1" {
		t.Fatalf("close result = %+v", res)
	}
	if res.SaveWarning == nil || res.SaveWarning.Code != hostapi.ErrCodePersistFailed {
		t.Fatalf("saveWarning = %+v, want 1020", res.SaveWarning)
	}
	if got := res.SaveWarning.Message; !contains(got, "final write failed") {
		t.Fatalf("saveWarning message = %q, want the PersistErr text", got)
	}

	clean := ToWireCloseResult(agenthost.CloseResult{Closed: true, ResumeHint: "h"})
	if clean.SaveWarning != nil {
		t.Fatalf("clean close = %+v, want no saveWarning", clean)
	}
}

// TestOutcomeRoundTrip covers the session.invoke outcome projection.
func TestOutcomeRoundTrip(t *testing.T) {
	in := OutcomeInput{MaxDetailsBytes: 4096, MaxViewBytes: 1 << 20}
	orig := agenthost.Outcome{
		Text:   "compacted",
		Prompt: "",
		Action: true,
		Compact: &agenthost.CompactResult{
			Applied: true, Summary: "done",
			Event: &agentcore.CompactionEvent{Reason: "manual", TokensBefore: 10, TokensAfter: 4, SummarizedCount: 2},
		},
	}
	wire := ToWireOutcome(in, orig)
	if wire.Text != "compacted" || !wire.Action || wire.Compact == nil {
		t.Fatalf("wire outcome = %+v", wire)
	}
	if wire.Compact.Event == nil || wire.Compact.Event.TokensAfter != 4 {
		t.Fatalf("compact event = %+v", wire.Compact.Event)
	}
	back, err := FromWireOutcome(wire)
	if err != nil {
		t.Fatalf("FromWireOutcome: %v", err)
	}
	if back.Text != orig.Text || back.Action != orig.Action || back.Compact == nil {
		t.Fatalf("decoded outcome = %+v", back)
	}
	if back.Compact.Event == nil || back.Compact.Event.TokensAfter != 4 || back.Compact.Event.SummarizedCount != 2 {
		t.Fatalf("decoded compaction event = %+v", back.Compact.Event)
	}
}

// TestCancelAndSubmitProjections pins the two small result mappings.
func TestCancelAndSubmitProjections(t *testing.T) {
	cr := ToWireCancelResult(agenthost.CancelResult{Stopped: true, Running: true, Operation: "run", RunID: "r1"})
	if !cr.Cancelled || !cr.Running || cr.Operation != "run" || cr.RunID != "r1" {
		t.Fatalf("cancel result = %+v", cr)
	}
	back := FromWireCancelResult(cr)
	if !back.Stopped || back.Operation != "run" {
		t.Fatalf("decoded cancel = %+v", back)
	}

	started, ok := ToWireSubmitResult(agenthost.SubmitResult{State: agenthost.SubmitStarted, RunID: "r9"})
	if !ok || started.State != hostapi.SubmitStateStarted || started.RunID != "r9" {
		t.Fatalf("started submit = %+v ok=%v", started, ok)
	}
	queued, ok := ToWireSubmitResult(agenthost.SubmitResult{State: agenthost.SubmitQueued, QueueID: 3})
	if !ok || queued.State != hostapi.SubmitStateQueued || queued.QueueID != 3 {
		t.Fatalf("queued submit = %+v ok=%v", queued, ok)
	}
	if _, ok := ToWireSubmitResult(agenthost.SubmitResult{State: agenthost.SubmitRefused}); ok {
		t.Fatal("SubmitRefused must never reach the wire")
	}
}

// ---------- helpers ----------

func mustUnmarshal(t *testing.T, raw []byte, dst any) {
	t.Helper()
	if err := json.Unmarshal(raw, dst); err != nil {
		t.Fatalf("unmarshal %s: %v", raw, err)
	}
}

func typeName(v any) string {
	switch v.(type) {
	case agenthost.RunStarted:
		return "run.started"
	case agenthost.TextDelta:
		return "text.delta"
	case agenthost.ThinkingDelta:
		return "thinking.delta"
	case agenthost.TurnEnd:
		return "turn.end"
	case agenthost.ToolStart:
		return "tool.start"
	case agenthost.ToolEnd:
		return "tool.end"
	case agenthost.SubAgentProgress:
		return "subagent.progress"
	case agenthost.SubAgentEnd:
		return "subagent.end"
	case agenthost.CompactionStart:
		return "compaction.start"
	case agenthost.CompactionProgress:
		return "compaction.progress"
	case agenthost.Compaction:
		return "compaction"
	case agenthost.Telemetry:
		return "telemetry"
	case agenthost.Done:
		return "done"
	case agenthost.Notice:
		return "notice"
	case agenthost.QueueUpdate:
		return "queue.update"
	case agenthost.ReloadNotice:
		return "reload.notice"
	default:
		return "unknown"
	}
}

// errString is a plain error with a message.
type errString string

func (e errString) Error() string { return string(e) }

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
