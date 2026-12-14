package tui

import (
	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agenthost"
)

// This file bridges the host's two event faces to Bubble Tea
// (spec-tui-host-split §4.1, §4.5): the forward frame stream and the reverse ask
// channel.
//
// The loop no longer lives here. It runs inside the host's pump, which turns
// agentcore events into agenthost.Event frames (see internal/agenthost's
// translate.go); this side only waits on the host's channel one frame at a time
// and re-dispatches into the model's own tea messages, so every state change
// still happens on the tea goroutine and the producer never touches the model.
//
// Back-pressure is the host channel's own (bounded at 64, blocking): no frame is
// dropped while the UI catches up.

// hostEventMsg delivers one host frame into the tea loop.
type hostEventMsg struct{ ev agenthost.Event }

// waitHostEvent returns the Cmd that blocks for the next host frame. The model
// re-issues it after every frame — including Done — because Done ends a run, not
// the stream: a QueueUpdate or the next RunStarted may follow it.
//
// A closed channel (the host finished closing) returns nil so the loop stops
// re-arming instead of spinning on zero values.
func (m Model) waitHostEvent() tea.Cmd {
	if m.h == nil {
		return nil
	}
	ch := m.h.Events()
	if ch == nil {
		return nil
	}
	return func() tea.Msg {
		ev, ok := <-ch
		if !ok {
			return nil
		}
		return hostEventMsg{ev: ev}
	}
}

// waitAsk returns the Cmd that blocks for the next question batch. It is the
// read side of the long-lived ask channel Run created; the model re-arms it
// after every batch (see the questionAskedMsg case in Update), so a second
// question — from a later run or another child — is still delivered.
//
// A closed channel returns nil, which is also how a run that ends while a
// question is queued stops the chain.
func (m Model) waitAsk() tea.Cmd {
	if m.askCh == nil {
		return nil
	}
	ch := m.askCh
	return func() tea.Msg {
		msg, ok := <-ch
		if !ok {
			return nil
		}
		return questionAskedMsg{questions: msg.Req.Questions, reply: msg.Reply}
	}
}
