// This file implements the TUI's /new command: start a fresh, empty session
// without leaving pigo.
//
// It is the counterpart of /resume: the host assembles a new session exactly as
// a launch would (new id, empty context, SessionStart dispatched for the new
// id), while the outgoing session's unsaved tail is persisted first and its save
// failure reported without blocking the switch. The configuration that is in
// effect now — which may have been reloaded since launch — is what the new
// session runs with, so /new never silently resurrects the launch-time tool set.
package tui

import (
	"context"
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agenthost"
)

// newSession handles /new: ask the host to switch to a fresh session, then reset
// the screen to it. An argument is rejected rather than ignored, so "/new hello"
// does not look like it started a conversation.
func (m Model) newSession(line string) (tea.Model, tea.Cmd) {
	m.transcript.addUser(line)
	m.input.Clear()
	m.menu.close()
	if m.h == nil {
		m.transcript.addSystem("(new session unavailable: no active session)")
		m.relayout()
		return m, nil
	}
	if arg := trimSlashArg(line, "/new"); arg != "" {
		m.transcript.addSystem("usage: /new (takes no arguments; send your first message afterwards)")
		m.relayout()
		return m, nil
	}
	oldSID := m.currentSessionID()
	res, err := m.h.NewSession(context.Background())
	if err != nil {
		m.transcript.addSystem(m.sessionErrorMessage("new session", err))
		m.relayout()
		return m, nil
	}
	m, swapCmd := m.swapToSession(oldSID, res)
	m.transcript.addSystem(fmt.Sprintf("new session %s (empty)", res.View.Snapshot.Session.ID))
	m.relayout()
	return m, tea.Batch(swapCmd, m.input.Focus())
}

// trimSlashArg returns the argument written after the command, without the leading
// "/name" and surrounding whitespace.
func trimSlashArg(line, command string) string {
	arg := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), command))
	return arg
}

// sessionSwitchedNote renders the transcript line a successful switch prints,
// naming the session, how much was replayed, and — when the session was recorded
// in another directory — that the tools still operate on the launch directory
// (pigo does not cd).
func sessionSwitchedNote(res agenthost.SessionResult, replayLen int, cwd string) string {
	note := fmt.Sprintf("resumed session %s (%d messages)", res.View.Snapshot.Session.ID, replayLen)
	if scwd := res.View.Snapshot.Session.Cwd; scwd != "" && cwd != "" && scwd != cwd {
		note += fmt.Sprintf(" (recorded in %s; tools still run in %s)", scwd, cwd)
	}
	return note
}
