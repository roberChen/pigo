package tui

// This file wires the front-end half of the tool-interaction surface (spec
// §4.9, P7 step 5): the model attaches to every tool call the moment its start
// frame arrives, keeps one blocking reader per attachment re-armed on the tea
// loop, and hands the keyboard to the focused attachment.
//
// The defaults matter more than the interaction: attaching costs one channel of
// capacity one, so a front-end does it without the operator asking. A tool that
// waits for a front-end (WaitAttached) then finds one instead of degrading just
// because nobody clicked.
//
// Nothing here is tool-specific. The host never reads ToolView.Kind and neither
// does this file beyond recording it: a Kind with no widget falls back to
// View.Text, which is the whole contract.

import (
	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
)

// toolViewMsg carries one view frame for one tool call.
type toolViewMsg struct {
	callID string
	frame  agenthost.ToolViewFrame
}

// toolViewsClosedMsg reports that a tool call's view stream closed: the call
// ended, the front-end detached, or the host closed.
type toolViewsClosedMsg struct{ callID string }

// waitToolView reads one frame and re-arms itself from Update — the standard
// Bubble Tea pattern of one blocking read per command. A closed channel is the
// end-of-life signal, so it turns into toolViewsClosedMsg rather than a frame.
func waitToolView(callID string, ch <-chan agenthost.ToolViewFrame) tea.Cmd {
	return func() tea.Msg {
		f, ok := <-ch
		if !ok {
			return toolViewsClosedMsg{callID: callID}
		}
		return toolViewMsg{callID: callID, frame: f}
	}
}

// attachTool attaches the model to one tool call and starts its reader.
//
// Every failure is silent on purpose: ErrNoSuchCall (the call already ended),
// ErrAttached (somebody else has it) and ErrClosed (the host is closing) all
// mean "this front-end simply has no panel for that call", which is not worth a
// line in the transcript. A pure-rendering test model has no host at all.
func (m *Model) attachTool(callID string) tea.Cmd {
	if m.h == nil {
		return nil
	}
	att, err := m.h.AttachTool(callID)
	if err != nil {
		// A rebuild that restates a call this front-end is already attached to
		// gets ErrAttached: the fresh card still has to look interactive, and the
		// reader chain already running keeps consuming the same Views.
		if _, held := m.attachments[callID]; held {
			if card, ok := m.toolCards[callID]; ok {
				card.setInteractive(true)
				card.setKeyboard(false)
			}
		}
		return nil
	}
	if m.attachments == nil {
		m.attachments = make(map[string]agenthost.ToolAttachment)
	}
	if m.lastSeq == nil {
		m.lastSeq = make(map[string]uint64)
	}
	m.attachments[callID] = att
	// Newest first: the focus migration rule is "the most recently attached call
	// that is still alive", which a map's iteration order cannot express.
	m.attachOrder = append([]string{callID}, m.attachOrder...)
	if card, ok := m.toolCards[callID]; ok {
		card.setInteractive(true)
		card.setKeyboard(false)
	}
	// Attaching alone never takes the keyboard: ordinary tools publish plain
	// progress views. Only a view that opts in (Focus or the "input" Kind) can
	// become focusCall, in renderToolView once that frame arrives.
	m.ensureToolFocus()
	return waitToolView(callID, att.Views)
}

// dropAttachment is the single cleanup point for one call: the closed-stream
// message, the end frame and a user detach all go through it, so the four
// pieces of state can never drift apart. Deleting the map entry is what stops a
// late frame from re-arming a reader on a dead handle.
func (m *Model) dropAttachment(callID string) {
	delete(m.attachments, callID)
	delete(m.lastSeq, callID)
	for i, id := range m.attachOrder {
		if id == callID {
			m.attachOrder = append(m.attachOrder[:i], m.attachOrder[i+1:]...)
			break
		}
	}
	if card, ok := m.toolCards[callID]; ok {
		card.setInteractive(false)
		card.setFocused(false)
		card.setKeyboard(false)
	}
	// Focus falls back to the most recently attached surviving call whose view
	// still wants the keyboard, and to the composer when there is none left.
	m.ensureToolFocus()
}

// ensureToolFocus re-evaluates which attached card owns the keyboard. A call
// is eligible only when its view opted in (wantsKeyboard): plain progress views
// stay attached without trapping typing. An existing eligible focus is kept
// (a second panel never steals the keyboard); when it goes away the newest
// eligible attachment inherits focus, and with none the composer gets it back.
func (m *Model) ensureToolFocus() {
	if m.focusCall != "" {
		if _, ok := m.attachments[m.focusCall]; ok {
			if card := m.toolCards[m.focusCall]; card != nil && card.wantsKeyboard() {
				card.setFocused(true)
				card.setKeyboard(true)
				return
			}
		}
	}
	for _, id := range m.attachOrder {
		if card := m.toolCards[id]; card != nil {
			card.setFocused(false)
			card.setKeyboard(false)
		}
	}
	m.focusCall = ""
	for _, id := range m.attachOrder {
		if card := m.toolCards[id]; card != nil && card.wantsKeyboard() {
			m.focusCall = id
			card.setFocused(true)
			card.setKeyboard(true)
			return
		}
	}
}

// detachTool leaves one call's panel: the attachment is detached (which closes
// its channels), the state is dropped and the keyboard returns to the composer.
// It is the front-end's local decision — the run is untouched.
func (m *Model) detachTool(callID string) {
	if att, ok := m.attachments[callID]; ok && att.Detach != nil {
		att.Detach()
	}
	m.dropAttachment(callID)
}

// handleToolViewKey routes one keystroke to the focused attachment.
//
// A tool panel takes the keyboard while one is focused, and the global keys keep
// their meaning: the exits still work, the card navigation still works, and Esc
// leaves the panel (which is how the keyboard gets back to the composer). The
// key itself is carried as opaque bytes — the front-end does not know, and does
// not care, what the tool makes of them.
func (m Model) handleToolViewKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd, bool) {
	if m.focusCall == "" {
		return m, nil, false
	}
	att, ok := m.attachments[m.focusCall]
	if !ok || att.Send == nil {
		return m, nil, false
	}
	switch msg.String() {
	case "ctrl+c", "ctrl+d", "ctrl+o", "alt+up", "alt+down", "pgup", "pgdown":
		// The exits, the card navigation and the transcript paging stay global: an
		// interactive panel must never be a keyboard trap, and quitting or copying
		// output has to keep working while a tool is live.
		return m, nil, false
	case "esc":
		// Leaving the panel is a local decision: the keyboard goes back to the
		// composer and the run carries on (Ctrl+C is what interrupts).
		m.detachTool(m.focusCall)
		m.relayout()
		return m, nil, true
	}
	if err := att.Send(agentcore.ToolInput{Kind: "key", Data: toolKeyBytes(msg)}); err != nil {
		// The call ended or the attachment went away under us: drop the panel and
		// let the key go nowhere this once, rather than wedging the keyboard.
		m.dropAttachment(m.focusCall)
		m.relayout()
		return m, nil, true
	}
	return m, nil, true
}

// toolKeyBytes turns a key press into the opaque bytes a tool receives: the
// text for a printable key, and the key's own name for anything else (enter,
// tab, an arrow). It is deliberately not a terminal emulation — turning bytes
// into signals or escape sequences is the tool's business, not the framework's.
func toolKeyBytes(msg tea.KeyPressMsg) []byte {
	if msg.Text != "" {
		return []byte(msg.Text)
	}
	return []byte(msg.String())
}

// renderToolView hands one frame to the call's card and re-flows the transcript
// so the panel repaints in place. The card keeps the newest view; the frame's
// Seq is the model's, not the card's business.
func (m *Model) renderToolView(callID string, frame agenthost.ToolViewFrame) {
	card, ok := m.toolCards[callID]
	if !ok {
		return
	}
	card.applyView(frame.View)
	m.ensureToolFocus()
	m.transcript.reflow()
	// A view can grow or shrink the card below the transcript. Recompute the
	// transcript's viewport so the composer and input panel are never pushed past
	// the terminal height; plain reflow keeps the old viewport and clips at the
	// bottom.
	if card.bodyChanged {
		m.relayout()
	}
}
