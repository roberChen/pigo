package agenthost

// Tests for the sealed event face (event.go): every frame satisfies Event, the
// interface cannot be implemented outside this package, all eighteen frames
// exist, and the fields the translation and the front-ends depend on are
// present with the right types.

import (
	"reflect"
	"sort"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
)

// Compile-time proof that each of the thirteen run-scoped, three session-scoped
// and two internal / adapter-only (ViewChanged, RebuildReady) frames satisfies
// Event. A frame that loses its isHostEvent marker stops compiling here.
var (
	_ Event = RunStarted{}
	_ Event = TextDelta{}
	_ Event = ThinkingDelta{}
	_ Event = TurnEnd{}
	_ Event = ToolStart{}
	_ Event = ToolEnd{}
	_ Event = SubAgentProgress{}
	_ Event = SubAgentEnd{}
	_ Event = CompactionStart{}
	_ Event = CompactionProgress{}
	_ Event = Compaction{}
	_ Event = Telemetry{}
	_ Event = Done{}
	_ Event = Notice{}
	_ Event = QueueUpdate{}
	_ Event = ReloadNotice{}
	_ Event = ViewChanged{}
	_ Event = RebuildReady{}
)

// TestP1_EventSealed proves the event face is sealed and complete. Note that a
// package-internal test cannot prove sealing by visibility — an unexported
// method is callable from right here — so the check is the reflected method's
// PkgPath, which is non-empty only for an unexported method.
func TestP1_EventSealed(t *testing.T) {
	t.Run("interface has one unexported marker", func(t *testing.T) {
		typ := reflect.TypeOf((*Event)(nil)).Elem()
		if typ.Kind() != reflect.Interface {
			t.Fatalf("Event is %s, want an interface", typ.Kind())
		}
		if typ.NumMethod() != 1 {
			t.Fatalf("Event has %d methods, want exactly one sealing marker", typ.NumMethod())
		}
		m := typ.Method(0)
		if m.Name != "isHostEvent" {
			t.Fatalf("Event's marker method is %q, want isHostEvent", m.Name)
		}
		if m.PkgPath == "" {
			t.Fatal("Event's marker method is exported: any package could add a frame")
		}
		if want := reflect.TypeOf(agentHost{}).PkgPath(); m.PkgPath != want {
			t.Fatalf("marker PkgPath = %q, want %q (the agenthost package)", m.PkgPath, want)
		}
		if m.Type.NumIn() != 0 || m.Type.NumOut() != 0 {
			t.Fatalf("marker signature = %s, want func()", m.Type)
		}
	})

	t.Run("eighteen frames", func(t *testing.T) {
		runScoped := []Event{
			RunStarted{}, TextDelta{}, ThinkingDelta{}, TurnEnd{},
			ToolStart{}, ToolEnd{}, SubAgentProgress{}, SubAgentEnd{},
			CompactionStart{}, CompactionProgress{}, Compaction{}, Telemetry{}, Done{},
		}
		sessionScoped := []Event{Notice{}, QueueUpdate{}, ReloadNotice{}}
		// ViewChanged is the host's internal history projection; RebuildReady is
		// the remote adapter's in-band rebuild fence (rebuild.go).
		internal := []Event{ViewChanged{}, RebuildReady{}}
		if len(runScoped) != 13 {
			t.Fatalf("run-scoped frames = %d, want 13", len(runScoped))
		}
		if len(sessionScoped) != 3 {
			t.Fatalf("session-scoped frames = %d, want 3", len(sessionScoped))
		}
		if len(internal) != 2 {
			t.Fatalf("internal frames = %d, want 2", len(internal))
		}
		seen := map[string]bool{}
		all := append(append(append([]Event{}, runScoped...), sessionScoped...), internal...)
		for _, ev := range all {
			name := reflect.TypeOf(ev).Name()
			if seen[name] {
				t.Fatalf("frame %s is declared twice", name)
			}
			seen[name] = true
			if !reflect.TypeOf(ev).Implements(reflect.TypeOf((*Event)(nil)).Elem()) {
				t.Fatalf("frame %s does not implement Event", name)
			}
		}
		if len(seen) != 18 {
			t.Fatalf("distinct frames = %d, want 18", len(seen))
		}
	})

	t.Run("QueuedPrompt is a payload, not a frame", func(t *testing.T) {
		typ := reflect.TypeOf(QueuedPrompt{})
		if typ.Implements(reflect.TypeOf((*Event)(nil)).Elem()) {
			t.Fatal("QueuedPrompt must not implement Event: it rides inside QueueUpdate and the queue")
		}
		names := structFieldNames(typ)
		// Origin and OutcomeIDs carry harness-injected sub-agent report provenance.
		want := []string{"Content", "Display", "ID", "Origin", "OutcomeIDs", "Text"}
		if !reflect.DeepEqual(names, want) {
			t.Fatalf("QueuedPrompt fields = %v, want %v", names, want)
		}
		id, _ := typ.FieldByName("ID")
		if id.Type.Kind() != reflect.Uint64 {
			t.Fatalf("QueuedPrompt.ID is %s, want uint64", id.Type)
		}
		content, _ := typ.FieldByName("Content")
		if content.Type != reflect.TypeOf(agentcore.ContentList(nil)) {
			t.Fatalf("QueuedPrompt.Content is %s, want agentcore.ContentList", content.Type)
		}
	})

	t.Run("frame fields", func(t *testing.T) {
		// DetailsShared is what tells a front-end that a tool's Details carried a
		// type the host could not copy.
		toolEnd := reflect.TypeOf(ToolEnd{})
		shared, ok := toolEnd.FieldByName("DetailsShared")
		if !ok {
			t.Fatal("ToolEnd has no DetailsShared field")
		}
		if shared.Type.Kind() != reflect.Bool {
			t.Fatalf("ToolEnd.DetailsShared is %s, want bool", shared.Type)
		}
		if d, ok := toolEnd.FieldByName("Details"); !ok || d.Type.Kind() != reflect.Interface {
			t.Fatalf("ToolEnd.Details = %+v, want any", d)
		}

		// Done carries the run error and the save warning separately: a failed
		// session save is not a failed run.
		done := reflect.TypeOf(Done{})
		for _, name := range []string{"Err", "SaveWarning"} {
			f, ok := done.FieldByName(name)
			if !ok {
				t.Fatalf("Done has no %s field", name)
			}
			if f.Type != reflect.TypeOf((*error)(nil)).Elem() {
				t.Fatalf("Done.%s is %s, want error", name, f.Type)
			}
		}

		// The three session-scoped frames carry the sequencer's revision.
		for _, typ := range []reflect.Type{reflect.TypeOf(Notice{}), reflect.TypeOf(QueueUpdate{}), reflect.TypeOf(ReloadNotice{})} {
			f, ok := typ.FieldByName("Rev")
			if !ok {
				t.Fatalf("%s has no Rev field", typ.Name())
			}
			if f.Type.Kind() != reflect.Uint64 {
				t.Fatalf("%s.Rev is %s, want uint64", typ.Name(), f.Type)
			}
			if _, ok := typ.FieldByName("RunID"); ok {
				t.Fatalf("%s must not carry a RunID: it belongs to no run", typ.Name())
			}
		}

		// TurnEnd carries the assistant message and its tool results; the
		// thinking delta is cumulative text.
		turnEnd := reflect.TypeOf(TurnEnd{})
		if f, ok := turnEnd.FieldByName("Message"); !ok || f.Type != reflect.TypeOf(agentcore.AssistantMessage{}) {
			t.Fatalf("TurnEnd.Message = %+v, want agentcore.AssistantMessage", f)
		}
		if f, ok := turnEnd.FieldByName("Results"); !ok || f.Type != reflect.TypeOf([]agentcore.ToolResultMessage(nil)) {
			t.Fatalf("TurnEnd.Results = %+v, want []agentcore.ToolResultMessage", f)
		}

		// The three pass-through frames hold an agentcore value, not a pointer:
		// the front-end gets a copy.
		if f, ok := reflect.TypeOf(Compaction{}).FieldByName("Ev"); !ok || f.Type != reflect.TypeOf(agentcore.CompactionEvent{}) {
			t.Fatalf("Compaction.Ev = %+v, want agentcore.CompactionEvent", f)
		}
		if f, ok := reflect.TypeOf(Telemetry{}).FieldByName("Ev"); !ok || f.Type != reflect.TypeOf(agentcore.TelemetryEvent{}) {
			t.Fatalf("Telemetry.Ev = %+v, want agentcore.TelemetryEvent", f)
		}
		if f, ok := reflect.TypeOf(SubAgentProgress{}).FieldByName("Blocks"); !ok || f.Type != reflect.TypeOf([]agentcore.SubAgentBlock(nil)) {
			t.Fatalf("SubAgentProgress.Blocks = %+v, want []agentcore.SubAgentBlock", f)
		}
		// CompactionProgress carries a cumulative snapshot: the content blocks
		// travel as an agentcore.ContentList, never a pointer the host still owns.
		if f, ok := reflect.TypeOf(CompactionProgress{}).FieldByName("Content"); !ok || f.Type != reflect.TypeOf(agentcore.ContentList(nil)) {
			t.Fatalf("CompactionProgress.Content = %+v, want agentcore.ContentList", f)
		}
	})
}

// structFieldNames returns the sorted field names of a struct type.
func structFieldNames(typ reflect.Type) []string {
	names := make([]string, 0, typ.NumField())
	for i := 0; i < typ.NumField(); i++ {
		names = append(names, typ.Field(i).Name)
	}
	sort.Strings(names)
	return names
}
