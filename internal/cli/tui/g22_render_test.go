package tui

// Tests for the front-end half of the tool-interaction surface (spec §4.9, §9
// G22②; TC-TOOL-009, TC-TUI-009): a view whose Kind this front-end does not
// know must still be rendered through ToolView.Text. Dropping it would silently
// blank the panel exactly when a tool speaks a dialect the UI was never taught —
// and the framework promise is that an unknown Kind degrades, never disappears.
//
// The host here is a fake consumer: it hands the model one scripted attachment
// and records what the model did with it (attached, sent, detached).

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
)

// toolPanelHost is the fake host for the tool-panel cases. It embeds the
// package's fakeHost so the model's other host reads keep working, and any
// method the test did not script still panics — which is what shows the model
// reached for something unexpected.
type toolPanelHost struct {
	*fakeHost
	views     chan agenthost.ToolViewFrame
	attached  []string
	sent      []agentcore.ToolInput
	detached  int
	attachErr error
}

func (h *toolPanelHost) AttachTool(callID string) (agenthost.ToolAttachment, error) {
	h.attached = append(h.attached, callID)
	if h.attachErr != nil {
		return agenthost.ToolAttachment{}, h.attachErr
	}
	return agenthost.ToolAttachment{
		Views: h.views,
		Send: func(in agentcore.ToolInput) error {
			h.sent = append(h.sent, in)
			return nil
		},
		Detach: func() { h.detached++ },
	}, nil
}

// TestG22_Render covers G22②: the unknown Kind renders its text, both on the
// card itself and in the frame the operator sees.
func TestG22_Render(t *testing.T) {
	host := &toolPanelHost{fakeHost: &fakeHost{}, views: make(chan agenthost.ToolViewFrame, 1)}
	m := NewModel(Options{}, host, nil, nil)
	m = apply(t, m, tea.WindowSizeMsg{Width: 80, Height: 24})

	// A tool call starts: the front-end attaches without being asked, because a
	// tool that waits for a panel must find one.
	m = apply(t, m, toolStartMsg{id: "call-1", name: "probe", input: map[string]any{"description": "probe"}})
	if len(host.attached) != 1 || host.attached[0] != "call-1" {
		t.Fatalf("ToolStart did not attach the call: attached = %v", host.attached)
	}
	att, ok := m.attachments["call-1"]
	if !ok || att.Views == nil {
		t.Fatal("the model did not keep the attachment for the call")
	}

	// The fake consumer publishes one frame with a Kind the front-end has never
	// heard of and an explicit focus request. The reader turns it into a message
	// and Update folds it in.
	host.views <- agenthost.ToolViewFrame{
		Seq:  1,
		View: agentcore.ToolView{Kind: "nope", Text: "hi", Focus: true},
	}
	msg := waitToolView("call-1", att.Views)()
	view, ok := msg.(toolViewMsg)
	if !ok {
		t.Fatalf("the reader produced %T, want toolViewMsg", msg)
	}
	m = apply(t, m, view)

	card := m.toolCards["call-1"]
	if card == nil {
		t.Fatal("no card for the call")
	}
	out := stripANSI(card.render(DefaultTheme(), 70))
	if !strings.Contains(out, "hi") {
		t.Fatalf("a Kind the front-end does not know must render View.Text:\n%s", out)
	}
	// And the operator actually sees it: the card is a transcript block.
	if frame := screenTextOf(m); !strings.Contains(frame, "hi") {
		t.Fatalf("the rendered frame does not carry the view text:\n%s", frame)
	}

	// The keyboard belongs to the focused panel while it is attached, and the key
	// reaches the tool as opaque bytes.
	m = apply(t, m, tea.KeyPressMsg{Code: 'x', Text: "x"})
	if len(host.sent) != 1 {
		t.Fatalf("keys sent to the tool = %d, want 1", len(host.sent))
	}
	if in := host.sent[0]; in.Kind != "key" || string(in.Data.([]byte)) != "x" {
		t.Fatalf("the tool received %#v, want the key as opaque bytes", in)
	}

	// Esc leaves the panel: the attachment is detached and the keyboard returns to
	// the composer.
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEscape})
	if host.detached != 1 {
		t.Fatalf("Detach calls = %d, want 1", host.detached)
	}
	if m.focusCall != "" {
		t.Fatalf("focusCall = %q after leaving the panel, want the composer", m.focusCall)
	}
	if len(m.attachments) != 0 {
		t.Fatalf("attachments left after leaving the panel: %v", m.attachments)
	}

	// The end frame cleans up even with no stream close: the host does not order
	// the two faces, so a front-end that only saw the end must still let go.
	m = apply(t, m, toolEndMsg{id: "call-1", ok: true, result: "done"})
	if m.focusCall != "" || len(m.attachments) != 0 || len(m.attachOrder) != 0 {
		t.Fatalf("ToolEnd left the panel behind: focus=%q attachments=%d order=%d",
			m.focusCall, len(m.attachments), len(m.attachOrder))
	}
}

// TestG22_RenderLateFrameIsDropped covers the other half of the same contract:
// a frame that arrives after the call ended is dropped rather than re-arming a
// read on a dead handle (which would park a command on a nil channel forever).
func TestG22_RenderLateFrameIsDropped(t *testing.T) {
	host := &toolPanelHost{fakeHost: &fakeHost{}, views: make(chan agenthost.ToolViewFrame, 1)}
	m := NewModel(Options{}, host, nil, nil)
	m = apply(t, m, tea.WindowSizeMsg{Width: 80, Height: 24})
	m = apply(t, m, toolStartMsg{id: "call-1", name: "probe", input: map[string]any{}})
	m = apply(t, m, toolEndMsg{id: "call-1", ok: true, result: "done"})

	next, cmd := m.Update(toolViewMsg{callID: "call-1", frame: agenthost.ToolViewFrame{Seq: 2, View: agentcore.ToolView{Text: "late"}}})
	if cmd != nil {
		t.Fatal("a late frame re-armed a reader on a call that is gone")
	}
	if got := next.(Model); got.toolCards["call-1"].viewText != "" {
		t.Fatalf("the late frame was rendered: %q", got.toolCards["call-1"].viewText)
	}
}

// TestG22_PlainViewKeepsComposerFocus pins the keyboard rule: attaching to a
// call or receiving an ordinary progress view must not take typing away from
// the composer. Only a view that opts in (Focus, or the "input" Kind) becomes
// the focused panel; otherwise an ordinary running bash/edit call would swallow
// every keystroke.
func TestG22_PlainViewKeepsComposerFocus(t *testing.T) {
	host := &toolPanelHost{fakeHost: &fakeHost{}}
	m := NewModel(Options{}, host, nil, nil)
	m = apply(t, m, tea.WindowSizeMsg{Width: 80, Height: 24})
	m = apply(t, m, toolStartMsg{id: "call-1", name: "probe", input: map[string]any{}})

	// Attaching alone does not focus; neither does a plain view.
	m = apply(t, m, toolViewMsg{callID: "call-1", frame: agenthost.ToolViewFrame{
		Seq:  1,
		View: agentcore.ToolView{Kind: "terminal", Text: "working"},
	}})
	if m.focusCall != "" {
		t.Fatalf("focusCall = %q after a plain view, want the composer", m.focusCall)
	}
	card := m.toolCards["call-1"]
	if card == nil || card.viewText != "working" {
		t.Fatalf("plain view not rendered: card = %+v", card)
	}
	if card.focused || card.keyboard {
		t.Fatalf("plain view took focus: focused=%v keyboard=%v", card.focused, card.keyboard)
	}
	m = apply(t, m, tea.KeyPressMsg{Code: 'x', Text: "x"})
	if len(host.sent) != 0 {
		t.Fatalf("plain view received keys %v, want none", host.sent)
	}

	// A later frame that opts in takes the keyboard; "input" implies Focus.
	m = apply(t, m, toolViewMsg{callID: "call-1", frame: agenthost.ToolViewFrame{
		Seq:  2,
		View: agentcore.ToolView{Kind: "input", Text: "ready"},
	}})
	if m.focusCall != "call-1" || !card.focused || !card.keyboard {
		t.Fatalf("focus after opt-in = %q focused=%v keyboard=%v, want call-1", m.focusCall, card.focused, card.keyboard)
	}
	m = apply(t, m, tea.KeyPressMsg{Code: 'y', Text: "y"})
	if len(host.sent) != 1 {
		t.Fatalf("keys sent after opt-in = %d, want 1", len(host.sent))
	}

	// A following plain frame drops the focus request and gives the keyboard back.
	m = apply(t, m, toolViewMsg{callID: "call-1", frame: agenthost.ToolViewFrame{
		Seq:  3,
		View: agentcore.ToolView{Kind: "terminal", Text: "running"},
	}})
	if m.focusCall != "" || card.focused || card.keyboard {
		t.Fatalf("focus survived a plain frame: focusCall=%q focused=%v keyboard=%v", m.focusCall, card.focused, card.keyboard)
	}
}
