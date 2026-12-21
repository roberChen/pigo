package tui

// Tests for TC-TUI-017 (control-notification reordering and loss) and the
// front-end half of TC-TUI-009 (tool attachment: latest view, idempotent input,
// close signal) on the tool-interaction surface (spec §4.9):
//
//   - an out-of-order or duplicate tool.view (Seq <= lastSeq) is dropped without
//     re-rendering the card, and the reader is re-armed for the next frame;
//   - a tool.view for a call the model never attached to is a no-op and never
//     arms a reader on a dead handle (no panic, no leaked command);
//   - a call whose tool.closed was lost is still cleaned up by tool.end, and the
//     ended card falls back to rendering the tool.end result text;
//   - tool.closed (toolViewsClosedMsg) closes the panel and returns the keyboard
//     to the composer.

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
)

// newToolLifecycleModel builds a model with one started call that attached to a
// scripted host, plus a fresh window size so card rendering is deterministic.
func newToolLifecycleModel(t *testing.T) (Model, *toolPanelHost) {
	t.Helper()
	host := &toolPanelHost{fakeHost: &fakeHost{}, views: make(chan agenthost.ToolViewFrame, 1)}
	m := NewModel(Options{}, host, nil, nil)
	m = apply(t, m, tea.WindowSizeMsg{Width: 80, Height: 24})
	m = apply(t, m, toolStartMsg{id: "call-1", name: "probe", input: map[string]any{}})
	if _, ok := m.attachments["call-1"]; !ok {
		t.Fatal("the model did not keep an attachment for call-1")
	}
	return m, host
}

// TestToolViewOutOfOrderDroppedWithoutRerender covers TC-TUI-017's viewSeq
// dedupe: a frame at or below the newest Seq the model already rendered is
// dropped without touching the card, while the reader is re-armed so the next
// in-order frame still arrives.
func TestToolViewOutOfOrderDroppedWithoutRerender(t *testing.T) {
	m, _ := newToolLifecycleModel(t)
	m = apply(t, m, toolViewMsg{callID: "call-1", frame: agenthost.ToolViewFrame{
		Seq:  5,
		View: agentcore.ToolView{Kind: "terminal", Text: "newest"},
	}})
	card := m.toolCards["call-1"]
	if card.viewText != "newest" || m.lastSeq["call-1"] != 5 {
		t.Fatalf("after seq 5: viewText=%q lastSeq=%d, want newest/5", card.viewText, m.lastSeq["call-1"])
	}
	rev := card.rev

	// An older frame arrives late: it must not re-render the card, and the
	// model keeps its cursor so the next stale frame is dropped too.
	got, cmd := updateModel(t, m, toolViewMsg{callID: "call-1", frame: agenthost.ToolViewFrame{
		Seq:  4,
		View: agentcore.ToolView{Kind: "terminal", Text: "stale"},
	}})
	if got.toolCards["call-1"].viewText != "newest" {
		t.Fatalf("out-of-order seq 4 was rendered: %q", got.toolCards["call-1"].viewText)
	}
	if got.toolCards["call-1"].rev != rev {
		t.Fatal("out-of-order seq 4 re-rendered the card")
	}
	if got.lastSeq["call-1"] != 5 {
		t.Fatalf("cursor after the stale frame = %d, want 5", got.lastSeq["call-1"])
	}
	if cmd == nil {
		t.Fatal("a dropped frame did not re-arm the reader")
	}

	// A duplicate of the newest frame is dropped the same way.
	got, cmd = updateModel(t, m, toolViewMsg{callID: "call-1", frame: agenthost.ToolViewFrame{
		Seq:  5,
		View: agentcore.ToolView{Kind: "terminal", Text: "duplicate"},
	}})
	if got.toolCards["call-1"].viewText != "newest" || got.toolCards["call-1"].rev != rev {
		t.Fatal("duplicate seq 5 was rendered")
	}
	if cmd == nil {
		t.Fatal("a duplicate frame did not re-arm the reader")
	}

	// A genuinely newer frame is rendered.
	got, cmd = updateModel(t, m, toolViewMsg{callID: "call-1", frame: agenthost.ToolViewFrame{
		Seq:  6,
		View: agentcore.ToolView{Kind: "terminal", Text: "fresh"},
	}})
	if got.toolCards["call-1"].viewText != "fresh" || got.lastSeq["call-1"] != 6 {
		t.Fatalf("seq 6: viewText=%q lastSeq=%d, want fresh/6", got.toolCards["call-1"].viewText, got.lastSeq["call-1"])
	}
	if cmd == nil {
		t.Fatal("an accepted frame did not re-arm the reader")
	}
}

// TestToolViewUnknownCallIsNoOp covers the loss half of TC-TUI-017: a tool.view
// for a call the model never attached to (its tool.start was lost) is ignored
// without arming a reader on a dead handle and without panicking.
func TestToolViewUnknownCallIsNoOp(t *testing.T) {
	m, host := newToolLifecycleModel(t)
	beforeSeq := m.lastSeq["call-1"]

	got, cmd := updateModel(t, m, toolViewMsg{callID: "ghost", frame: agenthost.ToolViewFrame{
		Seq:  1,
		View: agentcore.ToolView{Kind: "terminal", Text: "phantom"},
	}})
	if cmd != nil {
		t.Fatal("a view for an unknown call armed a reader on a dead handle")
	}
	if len(got.attachments) != 1 {
		t.Fatalf("attachments after the unknown-call view = %d, want the untouched call-1", len(got.attachments))
	}
	if got.toolCards["ghost"] != nil {
		t.Fatal("a view for an unknown call created a card")
	}
	if got.lastSeq["ghost"] != 0 {
		t.Fatalf("a view for an unknown call advanced a cursor: %d", got.lastSeq["ghost"])
	}
	if got.lastSeq["call-1"] != beforeSeq {
		t.Fatalf("a view for an unknown call disturbed call-1's cursor: %d -> %d", beforeSeq, got.lastSeq["call-1"])
	}
	if len(host.sent) != 0 {
		t.Fatalf("an unknown-call view sent input: %+v", host.sent)
	}

	// The model keeps working after the ignored frame: the live call still
	// renders its next view.
	got = apply(t, got, toolViewMsg{callID: "call-1", frame: agenthost.ToolViewFrame{
		Seq:  1,
		View: agentcore.ToolView{Kind: "terminal", Text: "real"},
	}})
	if got.toolCards["call-1"].viewText != "real" {
		t.Fatalf("live view after the ignored frame = %q, want real", got.toolCards["call-1"].viewText)
	}
}

// TestToolEndWithoutToolClosedClosesPanelAndKeepsResult covers TC-TUI-017's
// missing-notification fallback: when tool.closed never arrives (it was lost or
// the peer never sent it) the call's panel is still cleaned up by tool.end and
// the ended card renders the tool.end result text.
func TestToolEndWithoutToolClosedClosesPanelAndKeepsResult(t *testing.T) {
	m, host := newToolLifecycleModel(t)

	// A focused live panel: the "input" Kind asks for the keyboard.
	m = apply(t, m, toolViewMsg{callID: "call-1", frame: agenthost.ToolViewFrame{
		Seq:  1,
		View: agentcore.ToolView{Kind: "input", Text: "live view"},
	}})
	if m.focusCall != "call-1" {
		t.Fatalf("focusCall after the input view = %q, want call-1", m.focusCall)
	}
	card := m.toolCards["call-1"]
	if !card.interactive || !card.keyboard {
		t.Fatalf("input view did not attach/focus the card: interactive=%v keyboard=%v", card.interactive, card.keyboard)
	}

	// tool.end arrives with no toolViewsClosedMsg before it.
	m = apply(t, m, toolEndMsg{id: "call-1", ok: true, result: "result line from tool.end"})

	if m.focusCall != "" {
		t.Fatalf("focusCall after the end frame = %q, want the composer", m.focusCall)
	}
	if len(m.attachments) != 0 || len(m.attachOrder) != 0 {
		t.Fatalf("tool.end left an attachment behind: attachments=%d order=%d", len(m.attachments), len(m.attachOrder))
	}
	if _, ok := m.lastSeq["call-1"]; ok {
		t.Fatal("the view cursor survived the call end")
	}
	if card.interactive || card.focused || card.keyboard {
		t.Fatalf("the ended card is still interactive: interactive=%v focused=%v keyboard=%v",
			card.interactive, card.focused, card.keyboard)
	}
	if card.state != cardSuccess {
		t.Fatalf("ended card state = %v, want cardSuccess", card.state)
	}

	// The card falls back to the tool.end text: the operator still sees the
	// call's outcome with no tool.closed and no live view update.
	out := stripANSI(card.render(DefaultTheme(), 70))
	if !strings.Contains(out, "result line from tool.end") {
		t.Fatalf("the ended card does not render the tool.end result text:\n%s", out)
	}
	if frame := screenTextOf(m); !strings.Contains(frame, "result line from tool.end") {
		t.Fatalf("the rendered frame does not carry the tool.end result text:\n%s", frame)
	}

	// A late frame for the ended call is a no-op: nothing is re-armed and the
	// card keeps its recorded view.
	got, cmd := updateModel(t, m, toolViewMsg{callID: "call-1", frame: agenthost.ToolViewFrame{
		Seq:  2,
		View: agentcore.ToolView{Kind: "input", Text: "late view"},
	}})
	if cmd != nil {
		t.Fatal("a late frame re-armed a reader on the ended call")
	}
	if got.toolCards["call-1"].viewText != "live view" {
		t.Fatalf("the late frame changed the ended card: %q", got.toolCards["call-1"].viewText)
	}
	if len(host.sent) != 0 {
		t.Fatalf("the ended call sent input: %+v", host.sent)
	}
}

// TestToolViewsClosedClosesPanel covers TC-TUI-017's tool.closed handling: the
// closed-stream message drops the attachment and returns the keyboard to the
// composer, and a later view for the closed call changes nothing.
func TestToolViewsClosedClosesPanel(t *testing.T) {
	m, _ := newToolLifecycleModel(t)
	m = apply(t, m, toolViewMsg{callID: "call-1", frame: agenthost.ToolViewFrame{
		Seq:  1,
		View: agentcore.ToolView{Kind: "input", Text: "ready"},
	}})
	if m.focusCall != "call-1" {
		t.Fatalf("focusCall after the input view = %q, want call-1", m.focusCall)
	}
	card := m.toolCards["call-1"]

	got, cmd := updateModel(t, m, toolViewsClosedMsg{callID: "call-1"})
	if cmd != nil {
		t.Fatal("closing the view stream armed another read")
	}
	if len(got.attachments) != 0 || len(got.attachOrder) != 0 {
		t.Fatalf("tool.closed left an attachment behind: attachments=%d order=%d",
			len(got.attachments), len(got.attachOrder))
	}
	if got.focusCall != "" {
		t.Fatalf("focusCall after tool.closed = %q, want the composer", got.focusCall)
	}
	if card.interactive || card.focused || card.keyboard {
		t.Fatalf("card after tool.closed: interactive=%v focused=%v keyboard=%v, want a detached panel",
			card.interactive, card.focused, card.keyboard)
	}
	if _, ok := got.lastSeq["call-1"]; ok {
		t.Fatal("the view cursor survived tool.closed")
	}

	// A frame that arrives after the close is a no-op and arms nothing.
	next, cmd := updateModel(t, got, toolViewMsg{callID: "call-1", frame: agenthost.ToolViewFrame{
		Seq:  2,
		View: agentcore.ToolView{Kind: "input", Text: "after close"},
	}})
	if cmd != nil {
		t.Fatal("a frame after tool.closed re-armed a reader")
	}
	if next.toolCards["call-1"].viewText != "ready" {
		t.Fatalf("the frame after tool.closed was rendered: %q", next.toolCards["call-1"].viewText)
	}
}
