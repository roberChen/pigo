// This file holds the encoding-convention contract tests of hostconvert and the
// DTOs it produces (spec-host-standard-interface §4.9.2 JSON conventions, §4.4
// event table, §4.9.3 messages):
//
//   - an empty list serializes as `[]`, never `null` (including WireContentList,
//     message content, tool-result content, event blocks/items/results and the
//     snapshot's projected collections);
//   - tool details that cannot be encoded, or that exceed the budget, degrade to
//     `detailsOmitted=true` with no panic — a func/chan-bearing or cyclic value
//     never takes the process down;
//   - timestamps are RFC3339Nano normalized to UTC, and a zero time is the empty
//     string so the field stays omitted;
//   - SkillParam.Placeholder is pre-rendered through Syntax();
//   - the event map is total on the encoder side, and the decoder ignores wire
//     types that have no agenthost counterpart (control notifications,
//     session.closed, future types) while refusing malformed payloads.
package hostconvert

import (
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostwire"
)

// dataOf encodes one frame and returns its decoded data object.
func dataOf(t *testing.T, ev agenthost.Event) map[string]json.RawMessage {
	t.Helper()
	wire, ok := ToWireEvent(in, ev)
	if !ok {
		t.Fatalf("%T produced no wire frame", ev)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(wire.Data, &obj); err != nil {
		t.Fatalf("%T data %s: %v", ev, wire.Data, err)
	}
	return obj
}

// rawOf returns the raw JSON text of one key of an encoded data object.
func rawOf(t *testing.T, obj map[string]json.RawMessage, key string) string {
	t.Helper()
	raw, ok := obj[key]
	if !ok {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

// assertNoNull lists traverse an encoded object and fail on any JSON null.
func assertNoNull(t *testing.T, label string, raw []byte) {
	t.Helper()
	if !json.Valid(raw) {
		t.Fatalf("%s: invalid JSON %s", label, raw)
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	var walk func(path string) error
	walk = func(path string) error {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		switch v := tok.(type) {
		case nil:
			t.Fatalf("%s: %s is JSON null, want [] or an omitted field", label, path)
		case json.Delim:
			switch v {
			case '{':
				for dec.More() {
					keyTok, err := dec.Token()
					if err != nil {
						return err
					}
					key, _ := keyTok.(string)
					if err := walk(path + "." + key); err != nil {
						return err
					}
				}
				if _, err := dec.Token(); err != nil {
					return err
				}
			case '[':
				idx := 0
				for dec.More() {
					if err := walk(path + "[" + itoa(idx) + "]"); err != nil {
						return err
					}
					idx++
				}
				if _, err := dec.Token(); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk("$"); err != nil {
		t.Fatalf("%s: walk %s: %v", label, raw, err)
	}
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var digits []byte
	for i > 0 {
		digits = append([]byte{byte('0' + i%10)}, digits...)
		i /= 10
	}
	return string(digits)
}

// TestEmptyListsSerializeAsArrays is the §4.9.2 list rule: an empty collection
// encodes as `[]` (or is omitted when the field is optional), never as `null`,
// so a client can iterate without a nil check on either shape.
func TestEmptyListsSerializeAsArrays(t *testing.T) {
	// TurnEnd with no results and empty messages: both lists are required fields
	// and must be present as [].
	turn := dataOf(t, agenthost.TurnEnd{RunID: "r1"})
	if got := rawOf(t, turn, "results"); got != "[]" {
		t.Fatalf("turn.end results = %q, want []", got)
	}
	var msg map[string]json.RawMessage
	if err := json.Unmarshal(turn["message"], &msg); err != nil {
		t.Fatalf("turn.end message: %v", err)
	}
	if got := strings.TrimSpace(string(msg["content"])); got != "[]" {
		t.Fatalf("assistant message content = %q, want []", got)
	}

	// A tool result with no content blocks: "content": [].
	result := agentcore.ToolResultMessage{RoleField: agentcore.RoleToolResult, ToolCallID: "c1", ToolName: "bash"}
	turn = dataOf(t, agenthost.TurnEnd{RunID: "r1", Results: []agentcore.ToolResultMessage{result}})
	var results []hostapi.WireToolResult
	if err := json.Unmarshal(turn["results"], &results); err != nil {
		t.Fatalf("turn.end results: %v", err)
	}
	if len(results) != 1 {
		t.Fatalf("turn.end results = %d, want 1", len(results))
	}
	if got, _ := json.Marshal(results[0].Content); string(got) != "[]" {
		t.Fatalf("tool result content = %s, want []", got)
	}

	// queue.update with no items, and an item with no content.
	queue := dataOf(t, agenthost.QueueUpdate{Rev: 2})
	if got := rawOf(t, queue, "items"); got != "[]" {
		t.Fatalf("queue.update items = %q, want []", got)
	}
	queue = dataOf(t, agenthost.QueueUpdate{Rev: 3, Items: []agenthost.QueuedPrompt{{ID: 1, Text: "q"}}})
	var items []hostapi.WireQueuedPrompt
	if err := json.Unmarshal(queue["items"], &items); err != nil {
		t.Fatalf("queue.update items: %v", err)
	}
	if got, _ := json.Marshal(items[0].Content); string(got) != "[]" {
		t.Fatalf("queued prompt content = %s, want []", got)
	}

	// A sub-agent with no blocks yet.
	sub := dataOf(t, agenthost.SubAgentProgress{RunID: "r1", ID: "a1"})
	if got := rawOf(t, sub, "blocks"); got != "[]" {
		t.Fatalf("subagent.progress blocks = %q, want []", got)
	}

	// run.started without content: the field is optional and omitted, or empty.
	started := dataOf(t, agenthost.RunStarted{RunID: "r1", Prompt: "hi"})
	if got := rawOf(t, started, "content"); got == "null" {
		t.Fatalf("run.started content = null, want omitted or []")
	}

	// telemetry: the tool timings map is always an object, never null.
	tel := dataOf(t, agenthost.Telemetry{RunID: "r1"})
	if got := rawOf(t, tel, "toolDurationsMs"); got != "{}" {
		t.Fatalf("telemetry toolDurationsMs = %q, want {}", got)
	}

	// Every sequenced frame must marshal without a single JSON null.
	for _, ev := range []agenthost.Event{
		agenthost.RunStarted{RunID: "r1"},
		agenthost.TextDelta{RunID: "r1"},
		agenthost.ThinkingDelta{RunID: "r1"},
		agenthost.TurnEnd{RunID: "r1"},
		agenthost.ToolStart{RunID: "r1"},
		agenthost.ToolEnd{RunID: "r1"},
		agenthost.SubAgentProgress{RunID: "r1"},
		agenthost.SubAgentEnd{RunID: "r1"},
		agenthost.CompactionStart{RunID: "r1"},
		agenthost.CompactionProgress{RunID: "r1"},
		agenthost.Compaction{RunID: "r1"},
		agenthost.Telemetry{RunID: "r1"},
		agenthost.Done{RunID: "r1"},
		agenthost.Notice{},
		agenthost.QueueUpdate{},
		agenthost.ReloadNotice{},
	} {
		wire, _ := ToWireEvent(in, ev)
		assertNoNull(t, typeName(ev), wire.Data)
	}

	// Projections: every list a conversion builds is non-nil and marshals to [].
	empty := agenthost.Snapshot{
		Session: agenthost.SessionInfo{ID: "s1"},
		Model:   agenthost.ModelInfo{ID: "m"},
	}
	snap := ToWireSnapshot(SnapshotInput{Snapshot: empty})
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	assertNoNull(t, "WireSnapshot", raw)
	var snapObj map[string]json.RawMessage
	_ = json.Unmarshal(raw, &snapObj)
	for _, key := range []string{"tools", "skills", "mcp"} {
		if got := rawOf(t, snapObj, key); got != "[]" {
			t.Fatalf("snapshot %s = %q, want []", key, got)
		}
	}
	var reloadObj map[string]json.RawMessage
	_ = json.Unmarshal(snapObj["reload"], &reloadObj)
	if got := rawOf(t, reloadObj, "summary"); got != "[]" {
		t.Fatalf("snapshot reload.summary = %q, want []", got)
	}

	state := ToWireState(SnapshotInput{Snapshot: empty})
	rawState, _ := json.Marshal(state)
	assertNoNull(t, "WireState", rawState)

	for name, list := range map[string]any{
		"SubAgentSnapshots": ToWireSubAgentSnapshots(nil),
		"ComposedPrompt.Used": func() []string {
			return ToWireComposedPrompt(agenthost.ComposedPrompt{}).Used
		}(),
		"ComposedPrompt.Missing": func() []string {
			return ToWireComposedPrompt(agenthost.ComposedPrompt{}).Missing
		}(),
		"SkillInfo.Params": func() []hostapi.WireSkillParam {
			return ToWireSkillInfo(agenthost.SkillInfo{Name: "x"}).Params
		}(),
		"Commands":     ToWireCommands(nil),
		"ModelChoices": ToWireModelChoices(nil),
	} {
		got, _ := json.Marshal(list)
		if string(got) != "[]" {
			t.Fatalf("%s marshals to %s, want [] (a nil slice would be null)", name, got)
		}
	}

	// And the decoders work on those empty lists without inventing entries.
	if got := FromWireSubAgentSnapshots(nil); got == nil || len(got) != 0 {
		t.Fatalf("FromWireSubAgentSnapshots(nil) = %#v, want an empty non-nil slice", got)
	}
	if got := FromWireCommands(nil); got == nil || len(got) != 0 {
		t.Fatalf("FromWireCommands(nil) = %#v, want an empty non-nil slice", got)
	}
	if got := FromWireModelChoices(nil); got == nil || len(got) != 0 {
		t.Fatalf("FromWireModelChoices(nil) = %#v, want an empty non-nil slice", got)
	}
}

// unencodableDetails carries a func and a chan: json.Marshal refuses it, and a
// naive encoder that ignored the error would emit a half-filled DTO.
type unencodableDetails struct {
	Fn   func()
	Ch   chan int
	Name string
}

// cyclicDetails is a self-referential map: encoding it either errors or hangs
// unless the encoder bounds the work.
type cyclicDetails struct {
	Self any
}

// TestDetailsDegradeWithoutPanic pins §4.9.13 (TC-TUI-012's Details tolerance):
// an unencodable, cyclic or over-budget details payload never panics and never
// leaks type names or values. It becomes a short JSON note with
// detailsOmitted=true, and the decoder does not mistake that note for the
// original payload.
func TestDetailsDegradeWithoutPanic(t *testing.T) {
	cases := []struct {
		name    string
		details any
		max     int
		// secret, when set, must not appear anywhere in the encoded details.
		secret string
	}{
		{"func field", unencodableDetails{Fn: func() {}, Name: "secret-name"}, 0, "secret-name"},
		{"chan field", unencodableDetails{Ch: make(chan int), Name: "secret-name"}, 0, "secret-name"},
		{"cycle", func() any {
			m := map[string]any{}
			m["self"] = m
			return m
		}(), 0, ""},
		{"oversize map", map[string]any{"blob": strings.Repeat("x", 2048)}, 64, "xxxx"},
	}
	for i, tc := range cases {
		ev := agenthost.ToolEnd{RunID: "r1", ID: "c1", OK: true, Result: "ok", Details: tc.details}
		wire, ok := ToWireEvent(EventInput{SessionID: "s1", Epoch: "e-1", Seq: uint64(i + 1), MaxDetailsBytes: tc.max}, ev)
		if !ok {
			t.Fatalf("%s: tool.end produced no frame", tc.name)
		}
		var data hostapi.WireToolEndData
		mustUnmarshal(t, wire.Data, &data)
		if !data.DetailsOmitted {
			t.Fatalf("%s: detailsOmitted = false, want true for a withheld payload (details=%s)", tc.name, data.Details)
		}
		if len(data.Details) == 0 || !json.Valid(data.Details) {
			t.Fatalf("%s: details = %s, want a valid JSON note", tc.name, data.Details)
		}
		var note string
		if err := json.Unmarshal(data.Details, &note); err != nil {
			t.Fatalf("%s: details note is not a JSON string: %s", tc.name, data.Details)
		}
		if !strings.HasPrefix(note, hostwire.DetailsOmittedPrefix) {
			t.Fatalf("%s: note %q lacks the %q prefix", tc.name, note, hostwire.DetailsOmittedPrefix)
		}
		if tc.secret != "" && strings.Contains(note, tc.secret) {
			t.Fatalf("%s: note %q echoed the withheld value %q", tc.name, note, tc.secret)
		}

		// The decoder must not hand the note back as the tool's details.
		back, ok, err := FromWireEvent(wire)
		if err != nil || !ok {
			t.Fatalf("%s: decode ok=%v err=%v", tc.name, ok, err)
		}
		te, ok := back.(agenthost.ToolEnd)
		if !ok {
			t.Fatalf("%s: decoded %T, want ToolEnd", tc.name, back)
		}
		if te.Details != nil {
			t.Fatalf("%s: decoded details = %#v, want nil for an omitted payload", tc.name, te.Details)
		}
		if te.Result != "ok" || te.ID != "c1" || !te.OK {
			t.Fatalf("%s: the rest of the frame must survive: %+v", tc.name, te)
		}
	}

	// A plain value that fits is encoded verbatim with detailsOmitted=false.
	wire, _ := ToWireEvent(EventInput{SessionID: "s1", Epoch: "e-1", Seq: 9, MaxDetailsBytes: 4096},
		agenthost.ToolEnd{RunID: "r1", ID: "c1", OK: true, Details: map[string]any{"lines": 2}})
	var data hostapi.WireToolEndData
	mustUnmarshal(t, wire.Data, &data)
	if data.DetailsOmitted {
		t.Fatalf("detailsOmitted = true for a small payload: %s", data.Details)
	}
	if got := strings.TrimSpace(string(data.Details)); got != `{"lines":2}` {
		t.Fatalf("details = %s, want the encoded payload", got)
	}

	// A tool result message in history follows the same rule.
	msg := agentcore.ToolResultMessage{
		RoleField: agentcore.RoleToolResult, ToolCallID: "c1", ToolName: "bash",
		Details: unencodableDetails{Fn: func() {}},
	}
	turn := dataOf(t, agenthost.TurnEnd{RunID: "r1", Results: []agentcore.ToolResultMessage{msg}})
	var results []hostapi.WireToolResult
	if err := json.Unmarshal(turn["results"], &results); err != nil {
		t.Fatalf("turn.end results: %v", err)
	}
	if len(results) != 1 || !results[0].DetailsOmitted {
		t.Fatalf("turn.end result detailsOmitted = %+v, want true", results)
	}
}

// TestTimestampsAreRFC3339NanoUTC pins the §4.9.2 time rule: every wire time is
// RFC3339Nano normalized to UTC; a zero time is the empty string so the field
// stays omitted; a timestamp supplied with a non-UTC zone is the same instant
// expressed in Z.
func TestTimestampsAreRFC3339NanoUTC(t *testing.T) {
	zone := time.FixedZone("CST", 8*3600)
	local := time.Date(2026, 3, 4, 12, 30, 45, 123456789, zone)
	wantUTC := "2026-03-04T04:30:45.123456789Z"

	// subagent.progress.startedAt is a string: UTC-normalized, omitted when zero.
	sub := dataOf(t, agenthost.SubAgentProgress{RunID: "r1", ID: "a1", StartedAt: local})
	if got := unquoteRaw(rawOf(t, sub, "startedAt")); got != wantUTC {
		t.Fatalf("subagent.progress startedAt = %q, want %q", got, wantUTC)
	}
	sub = dataOf(t, agenthost.SubAgentProgress{RunID: "r1", ID: "a1"})
	if _, present := sub["startedAt"]; present {
		t.Fatalf("zero startedAt must be omitted from subagent.progress: %s", sub["startedAt"])
	}
	back, ok, err := FromWireEvent(func() hostapi.WireEvent {
		w, _ := ToWireEvent(in, agenthost.SubAgentProgress{RunID: "r1", ID: "a1", StartedAt: local})
		return w
	}())
	if err != nil || !ok {
		t.Fatalf("decode subagent.progress: ok=%v err=%v", ok, err)
	}
	if got := back.(agenthost.SubAgentProgress).StartedAt; !got.Equal(local) {
		t.Fatalf("decoded startedAt = %v, want the same instant %v", got, local)
	}

	// The sub-agent snapshot's startedAt is a required time.Time: still UTC.
	snapJSON, err := json.Marshal(ToWireSubAgentSnapshot(agenthost.SubAgentSnapshot{ID: "a1", StartedAt: local}))
	if err != nil {
		t.Fatalf("sub-agent snapshot: %v", err)
	}
	var snapObj map[string]json.RawMessage
	_ = json.Unmarshal(snapJSON, &snapObj)
	if got := unquoteRaw(rawOf(t, snapObj, "startedAt")); got != wantUTC {
		t.Fatalf("sub-agent snapshot startedAt = %q, want %q (UTC-normalized)", got, wantUTC)
	}

	// The decoder reads the normalized form back to the same instant, even when
	// the encoder was handed an offset time (the sub-agent snapshot is UTC-stamped
	// above, so decoding its JSON form yields the same instant).
	snapBack := FromWireSubAgentSnapshot(hostapi.WireSubAgentSnapshot{
		ID: "a1", StartedAt: time.Date(2026, 3, 4, 12, 30, 45, 123456789, zone),
	})
	if !snapBack.StartedAt.Equal(local) {
		t.Fatalf("decoded sub-agent startedAt = %v, want the same instant %v", snapBack.StartedAt, local)
	}
}

// TestSnapshotWireTimesAreUTCNormalized pins §4.9.2 for the snapshot projection:
// every time.Time the session snapshot and session.list row carry must be
// normalized to UTC before it reaches the wire, exactly as the sub-agent
// snapshot and the string timestamps already are. A host running in a non-UTC
// zone (time.Now() carries the local offset) or a session file written elsewhere
// must not put an offset into a wire time.
func TestSnapshotWireTimesAreUTCNormalized(t *testing.T) {
	zone := time.FixedZone("CST", 8*3600)
	local := time.Date(2026, 3, 4, 12, 30, 45, 123456789, zone)
	wantUTC := "2026-03-04T04:30:45.123456789Z"

	snapshot := ToWireSnapshot(SnapshotInput{Snapshot: agenthost.Snapshot{
		Rev: 3,
		Session: agenthost.SessionInfo{
			ID: "s1", CreatedAt: local, UpdatedAt: local,
		},
		Model:  agenthost.ModelInfo{ID: "m"},
		Reload: agenthost.ReloadState{Summary: []string{}, At: local},
		Usage: agenthost.UsageInfo{
			Known: true,
			LastCompaction: &agenthost.CompactionInfo{
				Reason: "auto", Before: 100, After: 40, At: local,
			},
		},
	}})
	rawSnap, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	obj := map[string]json.RawMessage{}
	_ = json.Unmarshal(rawSnap, &obj)
	var sessionObj map[string]json.RawMessage
	_ = json.Unmarshal(obj["session"], &sessionObj)
	for _, key := range []string{"createdAt", "updatedAt"} {
		if got := unquoteRaw(rawOf(t, sessionObj, key)); got != wantUTC {
			t.Errorf("WireSnapshot.session.%s = %q, want %q (RFC3339Nano UTC)", key, got, wantUTC)
		}
	}
	var reloadObj map[string]json.RawMessage
	_ = json.Unmarshal(obj["reload"], &reloadObj)
	if got := unquoteRaw(rawOf(t, reloadObj, "at")); got != wantUTC {
		t.Errorf("WireSnapshot.reload.at = %q, want %q (RFC3339Nano UTC)", got, wantUTC)
	}
	var usageObj map[string]json.RawMessage
	_ = json.Unmarshal(obj["usage"], &usageObj)
	if lc, ok := usageObj["lastCompaction"]; ok {
		var lcObj map[string]json.RawMessage
		_ = json.Unmarshal(lc, &lcObj)
		if got := unquoteRaw(rawOf(t, lcObj, "at")); got != wantUTC {
			t.Errorf("WireSnapshot.usage.lastCompaction.at = %q, want %q (RFC3339Nano UTC)", got, wantUTC)
		}
	}

	// The session.list row's updatedAt is a wire time too.
	row, err := json.Marshal(ToWireSessionSummary(agenthost.SessionSummary{ID: "s1", UpdatedAt: local}))
	if err != nil {
		t.Fatalf("session summary: %v", err)
	}
	rowObj := map[string]json.RawMessage{}
	_ = json.Unmarshal(row, &rowObj)
	if got := unquoteRaw(rawOf(t, rowObj, "updatedAt")); got != wantUTC {
		t.Errorf("WireSessionSummary.updatedAt = %q, want %q (RFC3339Nano UTC)", got, wantUTC)
	}

	// The session header (session.create / resume) goes through the same
	// encoder: its createdAt/updatedAt must be UTC on the wire as well.
	info, err := json.Marshal(ToWireSessionInfo(SnapshotInput{
		Snapshot: agenthost.Snapshot{
			Session: agenthost.SessionInfo{ID: "s1", CreatedAt: local, UpdatedAt: local},
			Model:   agenthost.ModelInfo{ID: "m", Provider: "p"},
		},
		Meta: SnapshotMeta{Title: "t"},
	}))
	if err != nil {
		t.Fatalf("session info: %v", err)
	}
	infoObj := map[string]json.RawMessage{}
	_ = json.Unmarshal(info, &infoObj)
	for _, key := range []string{"createdAt", "updatedAt"} {
		if got := unquoteRaw(rawOf(t, infoObj, key)); got != wantUTC {
			t.Errorf("WireSessionInfo.%s = %q, want %q (RFC3339Nano UTC)", key, got, wantUTC)
		}
	}
	if got := unquoteRaw(rawOf(t, infoObj, "provider")); got != "p" {
		t.Errorf("WireSessionInfo.provider = %q, want p", got)
	}

	// The decoder still reads the same instant from the normalized form.
	decoded := FromWireSnapshot(snapshot)
	if !decoded.Session.CreatedAt.Equal(local) || !decoded.Reload.At.Equal(local) {
		t.Errorf("decoded snapshot times = %v / %v, want %v", decoded.Session.CreatedAt, decoded.Reload.At, local)
	}
}

// unquoteRaw decodes a JSON string raw value ("" when absent).
func unquoteRaw(raw string) string {
	if raw == "" {
		return ""
	}
	var s string
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		return raw
	}
	return s
}

// TestSkillParamPlaceholderIsPreRendered pins §4.9.7: the wire skill parameter
// carries the placeholder text rendered through Syntax(), so the wire type needs
// no method; the decoder restores the slots by index and Syntax() reproduces
// the same placeholder.
func TestSkillParamPlaceholderIsPreRendered(t *testing.T) {
	info := agenthost.SkillInfo{
		SkillRef: agenthost.SkillRef{Name: "review", Description: "d"},
		Body:     "Review $1 and $@",
		Params: []agenthost.SkillParam{
			{Index: 1, Default: "HEAD~1"},
			{Index: 2},
			{Rest: true},
		},
	}
	wire := ToWireSkillInfo(info)
	if len(wire.Params) != len(info.Params) {
		t.Fatalf("wire params = %d, want %d", len(wire.Params), len(info.Params))
	}
	for i, p := range info.Params {
		if got, want := wire.Params[i].Placeholder, p.Syntax(); got != want {
			t.Fatalf("param %d placeholder = %q, want Syntax() = %q", i, got, want)
		}
		if wire.Params[i].Index != p.Index || wire.Params[i].Rest != p.Rest || wire.Params[i].Default != p.Default {
			t.Fatalf("param %d slots = %+v, want %+v", i, wire.Params[i], p)
		}
	}
	if wire.Params[0].Placeholder != "$1" || wire.Params[1].Placeholder != "$2" || wire.Params[2].Placeholder != "$@" {
		t.Fatalf("placeholders = %q/%q/%q, want $1/$2/$@",
			wire.Params[0].Placeholder, wire.Params[1].Placeholder, wire.Params[2].Placeholder)
	}
	// The placeholder is a plain JSON string, not null.
	raw, err := json.Marshal(wire)
	if err != nil {
		t.Fatalf("skill info: %v", err)
	}
	assertNoNull(t, "WireSkillInfo", raw)

	// Round trip: the slots survive, and Syntax() regenerates the placeholder.
	back := FromWireSkillInfo(wire)
	if len(back.Params) != len(info.Params) {
		t.Fatalf("decoded params = %d, want %d", len(back.Params), len(info.Params))
	}
	for i, p := range back.Params {
		if got, want := p.Syntax(), wire.Params[i].Placeholder; got != want {
			t.Fatalf("decoded param %d Syntax() = %q, want the wire placeholder %q", i, got, want)
		}
		if p.Index != info.Params[i].Index || p.Rest != info.Params[i].Rest || p.Default != info.Params[i].Default {
			t.Fatalf("decoded param %d = %+v, want %+v", i, p, info.Params[i])
		}
	}
}

// TestEncoderEventMapIsTotal pins the encoding half of the mapping guard: every
// sequenced wire type except `session.closed` (which the manager owns; agenthost
// has no such frame) is produced by exactly one agenthost event type, and a
// value with no counterpart — including a nil event — yields ok=false instead
// of a bogus frame.
func TestEncoderEventMapIsTotal(t *testing.T) {
	produced := map[string]int{}
	for _, ev := range []agenthost.Event{
		agenthost.RunStarted{}, agenthost.TextDelta{}, agenthost.ThinkingDelta{},
		agenthost.TurnEnd{}, agenthost.ToolStart{}, agenthost.ToolEnd{},
		agenthost.SubAgentProgress{}, agenthost.SubAgentEnd{},
		agenthost.CompactionStart{}, agenthost.CompactionProgress{}, agenthost.Compaction{}, agenthost.Telemetry{},
		agenthost.Done{}, agenthost.Notice{}, agenthost.QueueUpdate{},
		agenthost.ReloadNotice{},
	} {
		wire, ok := ToWireEvent(in, ev)
		if !ok {
			t.Fatalf("%T produced no frame", ev)
		}
		produced[wire.Type]++
	}
	for typ := range hostapi.SequencedEventTypes {
		if typ == hostapi.EventTypeSessionClosed {
			if produced[typ] != 0 {
				t.Fatalf("%s must be produced by the manager, not by hostconvert", typ)
			}
			continue
		}
		if produced[typ] != 1 {
			t.Fatalf("%s produced by %d agenthost events, want exactly 1", typ, produced[typ])
		}
	}
	for typ := range produced {
		if !hostapi.SequencedEventTypes[typ] {
			t.Fatalf("hostconvert produced %q, which is not a sequenced wire type", typ)
		}
	}

	// No counterpart → ok=false, never a frame.
	if _, ok := ToWireEvent(in, nil); ok {
		t.Fatal("a nil event must not produce a wire frame")
	}
	if _, ok := ToWireEvent(in, agenthost.ViewChanged{Complete: true, ViewRev: 1}); ok {
		t.Fatal("ViewChanged is host-internal and must not produce a wire frame")
	}

	// The same totals hold for the decoder: every sequenced type except
	// session.closed is understood.
	decoded := map[string]bool{}
	for typ := range hostapi.SequencedEventTypes {
		if typ == hostapi.EventTypeSessionClosed {
			continue
		}
		minimal := map[string]string{
			hostapi.EventTypeRunStarted:         `{"prompt":"p","runId":"r"}`,
			hostapi.EventTypeTextDelta:          `{"delta":"d"}`,
			hostapi.EventTypeThinkingDelta:      `{"text":"t"}`,
			hostapi.EventTypeTurnEnd:            `{"message":{"role":"assistant","content":[],"timestamp":0},"results":[]}`,
			hostapi.EventTypeToolStart:          `{"id":"c","name":"n","input":{},"rawArgs":""}`,
			hostapi.EventTypeToolEnd:            `{"id":"c","ok":true,"result":"r"}`,
			hostapi.EventTypeSubAgentProgress:   `{"id":"a","desc":"d","activity":"x","tokens":0,"blocks":[]}`,
			hostapi.EventTypeSubAgentEnd:        `{"id":"a"}`,
			hostapi.EventTypeCompactionStart:    `{"attempt":1}`,
			hostapi.EventTypeCompactionProgress: `{"attempt":1}`,
			hostapi.EventTypeCompaction:         `{"reason":"manual"}`,
			hostapi.EventTypeTelemetry:          `{"turns":1}`,
			hostapi.EventTypeDone:               `{}`,
			hostapi.EventTypeNotice:             `{"rev":1,"text":"n"}`,
			hostapi.EventTypeQueueUpdate:        `{"rev":1,"items":[]}`,
			hostapi.EventTypeReloadNotice:       `{"rev":1,"text":"r"}`,
		}[typ]
		if minimal == "" {
			t.Fatalf("%s has no minimal payload in this test; add it", typ)
		}
		ev, ok, err := FromWireEvent(hostapi.WireEvent{Type: typ, SessionID: "s1", Epoch: "e-1", Seq: 1, Data: json.RawMessage(minimal)})
		if err != nil || !ok || ev == nil {
			t.Fatalf("%s decode: ev=%v ok=%v err=%v", typ, ev, ok, err)
		}
		decoded[typ] = true
	}
	if len(decoded) != len(hostapi.SequencedEventTypes)-1 {
		t.Fatalf("decoded %d sequenced types, want %d", len(decoded), len(hostapi.SequencedEventTypes)-1)
	}
}

// TestDecoderIgnoresUnknownAndControlTypes pins §4.4 rule 6 on the decode side
// (TC-TUI-012, TC-SEQ-010): a wire type with no agenthost counterpart (the
// control notifications, the manager's session.closed, and any future type) is
// ignored without an error, while a known type with a missing or malformed
// payload is an INVALID_PARAMS error rather than a half-filled frame.
func TestDecoderIgnoresUnknownAndControlTypes(t *testing.T) {
	ignored := []string{hostapi.EventTypeSessionClosed, "future.event.type", "", "run.started.v2"}
	for typ := range hostapi.ControlEventTypes {
		ignored = append(ignored, typ)
	}
	sort.Strings(ignored)
	for _, typ := range ignored {
		ev, ok, err := FromWireEvent(hostapi.WireEvent{
			Type: typ, SessionID: "s1", Epoch: "e-1", Seq: 0,
			Data: json.RawMessage(`{"anything":true}`),
		})
		if err != nil || ok || ev != nil {
			t.Fatalf("%s: ev=%v ok=%v err=%v, want ignored (ok=false, nil error)", typ, ev, ok, err)
		}
	}

	// A known type with no payload, or a payload of the wrong shape, errors.
	for _, tc := range []struct {
		name string
		ev   hostapi.WireEvent
	}{
		{"missing payload", hostapi.WireEvent{Type: hostapi.EventTypeTextDelta, RunID: "r1"}},
		{"malformed payload", hostapi.WireEvent{Type: hostapi.EventTypeTextDelta, RunID: "r1", Data: json.RawMessage(`{"delta":`)}},
		{"wrong payload type", hostapi.WireEvent{Type: hostapi.EventTypeTextDelta, RunID: "r1", Data: json.RawMessage(`{"delta":7}`)}},
		{"malformed turn.end", hostapi.WireEvent{Type: hostapi.EventTypeTurnEnd, RunID: "r1", Data: json.RawMessage(`{"message":"not-an-object"}`)}},
	} {
		ev, ok, err := FromWireEvent(tc.ev)
		if err == nil {
			t.Fatalf("%s: expected a decode error, got ev=%v ok=%v", tc.name, ev, ok)
		}
		var we *hostapi.WireError
		if !errors.As(err, &we) || we.Code != hostapi.CodeInvalidParams {
			t.Fatalf("%s: error = %v, want a *WireError with INVALID_PARAMS", tc.name, err)
		}
		if ok || ev != nil {
			t.Fatalf("%s: an errored decode must not also return a frame", tc.name)
		}
	}
}

// TestDecodeInverseProjections covers the remaining reverse conversions: they
// are the exact inverse of the forward projection for the fields the wire
// carries, and an unknown enum value degrades instead of erroring.
func TestDecodeInverseProjections(t *testing.T) {
	// Outcome with a reload result (view + skills + summary) round-trips.
	view := hostapi.WireSessionView{
		Snapshot: hostapi.WireSnapshot{Rev: 5, Session: hostapi.WireSessionInfo{ID: "s1"}, Model: hostapi.WireModelInfo{ID: "m"}},
		History: []hostapi.WireMessage{{
			Role:      agentcore.RoleUser,
			Content:   hostapi.WireContentList{{Type: agentcore.ContentTypeText, Text: "hi"}},
			Timestamp: 1700000000000,
		}},
	}
	wire := ToWireOutcome(OutcomeInput{MaxDetailsBytes: 4096, MaxViewBytes: 1 << 20}, agenthost.Outcome{
		Text:   "reloaded",
		Action: true,
		Reload: &agenthost.ReloadResult{
			Summary: []string{"ok"},
			Removed: []string{"mcp-x"},
			Skills:  []agenthost.SkillInfo{{SkillRef: agenthost.SkillRef{Name: "s"}, Body: "b"}},
			View:    agenthost.SessionView{Snapshot: agenthost.Snapshot{Rev: 5, Session: agenthost.SessionInfo{ID: "s1"}}},
		},
		Rebuild: &agenthost.RebuildResult{Summary: "rebuilt", Body: "context"},
	})
	if wire.Reload == nil || wire.Rebuild == nil {
		t.Fatalf("outcome projection dropped a section: %+v", wire)
	}
	back, err := FromWireOutcome(wire)
	if err != nil {
		t.Fatalf("FromWireOutcome: %v", err)
	}
	if back.Reload == nil || len(back.Reload.Summary) != 1 || back.Reload.Summary[0] != "ok" {
		t.Fatalf("decoded reload = %+v", back.Reload)
	}
	if len(back.Reload.Removed) != 1 || back.Reload.Removed[0] != "mcp-x" {
		t.Fatalf("decoded reload removed = %+v", back.Reload.Removed)
	}
	if len(back.Reload.Skills) != 1 || back.Reload.Skills[0].Name != "s" || back.Reload.Skills[0].Body != "b" {
		t.Fatalf("decoded reload skills = %+v", back.Reload.Skills)
	}
	if back.Rebuild == nil || back.Rebuild.Body != "context" {
		t.Fatalf("decoded rebuild = %+v", back.Rebuild)
	}
	//
	// The view's history survives the round trip.
	decodedView, err := FromWireSessionView(view)
	if err != nil {
		t.Fatalf("FromWireSessionView: %v", err)
	}
	if len(decodedView.View.History) != 1 {
		t.Fatalf("decoded history = %d messages, want 1", len(decodedView.View.History))
	}
	if decodedView.View.Snapshot.Rev != 5 || decodedView.View.Snapshot.Session.ID != "s1" {
		t.Fatalf("decoded snapshot = %+v", decodedView.View.Snapshot)
	}

	// Small projections: command catalog, model catalog, summary, skill ref,
	// composed prompt, queued prompt, close result, cancel result, state.
	cmds := FromWireCommands(ToWireCommands([]agenthost.CommandInfo{{Name: "/status", Description: "d", TierLabel: "core", SourceLabel: "builtin", TUIOnly: true}}))
	if len(cmds) != 1 || cmds[0].Name != "/status" || !cmds[0].TUIOnly || cmds[0].SourceLabel != "builtin" {
		t.Fatalf("decoded commands = %+v", cmds)
	}
	models := FromWireModelChoices(ToWireModelChoices([]agenthost.ModelChoice{{Provider: "p", ID: "m", Label: "l"}}))
	if len(models) != 1 || models[0].Provider != "p" || models[0].Label != "l" {
		t.Fatalf("decoded models = %+v", models)
	}
	summary := FromWireSessionSummary(ToWireSessionSummary(agenthost.SessionSummary{ID: "s1", Cwd: "/w", Model: "m", Preview: "p"}))
	if summary.ID != "s1" || summary.Cwd != "/w" || summary.Model != "m" || summary.Preview != "p" {
		t.Fatalf("decoded summary = %+v", summary)
	}
	ref := FromWireSkillRef(ToWireSkillRef(agenthost.SkillRef{Name: "n", Description: "d", Builtin: true, DisableModelInvocation: true, Hint: "h"}))
	if ref.Name != "n" || !ref.Builtin || !ref.DisableModelInvocation || ref.Hint != "h" {
		t.Fatalf("decoded skill ref = %+v", ref)
	}
	composed := FromWireComposedPrompt(ToWireComposedPrompt(agenthost.ComposedPrompt{Prompt: "p", Used: []string{"a"}, Missing: []string{"b"}}))
	if composed.Prompt != "p" || len(composed.Used) != 1 || composed.Used[0] != "a" || len(composed.Missing) != 1 || composed.Missing[0] != "b" {
		t.Fatalf("decoded composed prompt = %+v", composed)
	}
	queued, err := FromWireQueuedPrompt(ToWireQueuedPrompt(agenthost.QueuedPrompt{
		ID: 4, Text: "q", Display: "Q", Content: agentcore.ContentList{agentcore.NewTextContent("q")},
	}))
	if err != nil {
		t.Fatalf("FromWireQueuedPrompt: %v", err)
	}
	if queued.ID != 4 || queued.Text != "q" || queued.Display != "Q" || len(queued.Content) != 1 {
		t.Fatalf("decoded queued prompt = %+v", queued)
	}
	// An unsupported content block type in a queued prompt is an error, not a
	// silent drop.
	if _, err := FromWireQueuedPrompt(hostapi.WireQueuedPrompt{ID: 1, Content: hostapi.WireContentList{{Type: "hologram"}}}); err == nil {
		t.Fatal("FromWireQueuedPrompt accepted an unknown content type")
	}

	closeBack := FromWireCloseResult(ToWireCloseResult(agenthost.CloseResult{
		Closed: true, ResumeHint: "pigo --resume s1", PersistErr: errString("disk full"),
	}))
	if !closeBack.Closed || closeBack.ResumeHint != "pigo --resume s1" {
		t.Fatalf("decoded close = %+v", closeBack)
	}
	if closeBack.SaveWarning == nil || closeBack.PersistErr == nil {
		t.Fatalf("decoded close must expose the warning on both fields: %+v", closeBack)
	}

	// State: the decoded snapshot keeps an unknown operation string as-is (no
	// errant mapping), and the sub-agent list survives.
	stateWire := hostapi.WireState{
		Snapshot: hostapi.WireSnapshot{
			Rev:       7,
			Session:   hostapi.WireSessionInfo{ID: "s1"},
			Model:     hostapi.WireModelInfo{ID: "m", Provider: "p"},
			Tools:     []hostapi.WireToolInfo{{Name: "bash", Description: "run"}},
			Skills:    []hostapi.WireSkillRef{{Name: "sk"}},
			MCP:       []hostapi.WireServerStatus{{Name: "srv", Active: true, Tools: 2}},
			Trust:     hostapi.WireTrustInfo{Enabled: true, Decision: "undecided"},
			Operation: "prompt",
		},
		SubAgents:        []hostapi.WireSubAgentSnapshot{{ID: "a1", Desc: "d", Blocks: []hostapi.WireSubAgentBlock{{Seq: 1, Kind: "tool"}}}},
		SubAgentsVersion: 9,
		Rev:              7,
		ResumeHint:       "hint",
	}
	dec := FromWireState(stateWire)
	if dec.Rev != 7 || dec.Snapshot.Rev != 7 || dec.SubAgentsVersion != 9 || dec.ResumeHint != "hint" {
		t.Fatalf("decoded state = %+v", dec)
	}
	if len(dec.Snapshot.Tools) != 1 || len(dec.Snapshot.Skills) != 1 || len(dec.Snapshot.MCP) != 1 {
		t.Fatalf("decoded snapshot collections = %+v", dec.Snapshot)
	}
	if len(dec.SubAgents) != 1 || dec.SubAgents[0].ID != "a1" || len(dec.SubAgents[0].Blocks) != 1 {
		t.Fatalf("decoded sub-agents = %+v", dec.SubAgents)
	}
	if dec.Snapshot.Operation != agenthost.OpPrompt {
		t.Fatalf("decoded operation = %q, want %q", dec.Snapshot.Operation, agenthost.OpPrompt)
	}
}
