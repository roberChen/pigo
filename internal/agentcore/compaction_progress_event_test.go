// This file is the independent contract test for the agentcore side of
// compaction streaming: CompactionProgressEvent must satisfy the sealed
// AgentEvent interface, report the compaction_progress discriminant, and carry
// the attempt number, cumulative thinking/text and ordered Content snapshot the
// runtime and every front-end rely on.
package agentcore

import (
	"context"
	"reflect"
	"testing"
)

func TestCompactionProgressEventImplementsAgentEvent(t *testing.T) {
	const wantType = "compaction_progress"
	if EventCompactionProgress != wantType {
		t.Fatalf("EventCompactionProgress = %q, want %q", EventCompactionProgress, wantType)
	}

	// Compile-time proof that the event satisfies AgentEvent (the sealed
	// interface every loop/front-end switch ranges over).
	var ev AgentEvent = CompactionProgressEvent{}
	if got := ev.EventType(); got != wantType {
		t.Fatalf("EventType() = %q, want %q", got, wantType)
	}

	// Every field a consumer reads must exist with the agreed type.
	typ := reflect.TypeOf(CompactionProgressEvent{})
	wantFields := map[string]reflect.Type{
		"Attempt":  reflect.TypeOf(int(0)),
		"Thinking": reflect.TypeOf(""),
		"Text":     reflect.TypeOf(""),
		"Content":  reflect.TypeOf(ContentList(nil)),
	}
	for name, want := range wantFields {
		f, ok := typ.FieldByName(name)
		if !ok {
			t.Errorf("CompactionProgressEvent is missing field %s", name)
			continue
		}
		if f.Type != want {
			t.Errorf("CompactionProgressEvent.%s = %v, want %v", name, f.Type, want)
		}
	}

	// The event carries a cumulative snapshot through an AgentEvent stream
	// unchanged: attempt, both text halves and the ordered blocks.
	sent := CompactionProgressEvent{
		Attempt:  2,
		Thinking: "plan",
		Text:     "draft",
		Content:  ContentList{NewThinkingContent("plan"), NewTextContent("draft")},
	}
	s := NewEventStream[AgentEvent, []AgentMessage](1)
	ctx := context.Background()
	go func() {
		_ = s.Emit(ctx, sent)
		s.Close()
	}()
	var got CompactionProgressEvent
	seen := 0
	for e := range s.Events() {
		seen++
		cp, ok := e.(CompactionProgressEvent)
		if !ok {
			t.Fatalf("streamed event = %T, want CompactionProgressEvent", e)
		}
		got = cp
	}
	if seen != 1 {
		t.Fatalf("events = %d, want 1", seen)
	}
	if got.Attempt != 2 || got.Thinking != "plan" || got.Text != "draft" {
		t.Errorf("streamed event = %+v, want attempt 2 / plan / draft", got)
	}
	if len(got.Content) != 2 {
		t.Fatalf("Content = %d blocks, want 2", len(got.Content))
	}
	if _, ok := got.Content[0].(ThinkingContent); !ok {
		t.Errorf("Content[0] = %T, want ThinkingContent (order preserved)", got.Content[0])
	}
	if tc, ok := got.Content[1].(TextContent); !ok || tc.Text != "draft" {
		t.Errorf("Content[1] = %#v, want TextContent{draft}", got.Content[1])
	}
}
