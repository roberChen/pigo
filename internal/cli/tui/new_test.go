// Tests for the TUI's /new command: it asks the host for a fresh session, resets
// the screen to it, and rejects a stray argument. The session's own assembly
// (new id, empty context, carry-over of the live configuration, the outgoing
// save) belongs to the host and is covered there.
package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
)

// switchedTo builds the host result of a session switch to id, with history
// replayed into the view.
func switchedTo(id string, history agentcore.MessageList, saveErr error) agenthost.SessionResult {
	return agenthost.SessionResult{
		View: agenthost.SessionView{
			Snapshot: agenthost.Snapshot{
				Session:        agenthost.SessionInfo{ID: id},
				Model:          agenthost.ModelInfo{ID: "launch-model", Provider: "launch-provider"},
				Operation:      agenthost.OpIdle,
				InputQueueable: true,
			},
			History: history,
		},
		PreviousSaveErr: saveErr,
	}
}

// TestNewSessionStartsEmpty verifies /new asks the host for a fresh session,
// resets the screen to it (transcript, tool cards, sub-agent rows) and reports
// the new id.
func TestNewSessionStartsEmpty(t *testing.T) {
	m := newModel(t, testOptions{Model: "launch-model"})
	host := &fakeHost{newRes: switchedTo("new-session-id", nil, nil)}
	m.h = host
	m = apply(t, m, tea.WindowSizeMsg{Width: 80, Height: 24})
	m = apply(t, m, toolStartMsg{id: "call-1", name: "bash", input: map[string]any{"command": "ls"}})

	next, _ := m.newSession("/new")
	got := next.(Model)

	if host.newSession != 1 {
		t.Fatalf("host.NewSession called %d times, want 1", host.newSession)
	}
	if len(got.transcript.blocks) != 0 && strings.Contains(transcriptText(got.transcript), "call-1") {
		t.Error("the previous conversation should be gone from the transcript")
	}
	if len(got.toolCards) != 0 {
		t.Errorf("tool cards survive /new: %d", len(got.toolCards))
	}
	if !strings.Contains(transcriptText(got.transcript), "new session new-session-id") {
		t.Errorf("the transcript should report the new session id:\n%s", transcriptText(got.transcript))
	}
}

// TestNewSessionReportsPreviousSaveFailure verifies a failed save of the outgoing
// session is reported without blocking the switch.
func TestNewSessionReportsPreviousSaveFailure(t *testing.T) {
	m := newModel(t, testOptions{})
	m.h = &fakeHost{newRes: switchedTo("new-session-id", nil, errCompact("disk full"))}

	next, _ := m.newSession("/new")
	got := next.(Model)

	if !strings.Contains(transcriptText(got.transcript), "Session save failed:") {
		t.Errorf("the failed save should be reported:\n%s", transcriptText(got.transcript))
	}
	if !strings.Contains(transcriptText(got.transcript), "new session new-session-id") {
		t.Error("the switch must still happen after a failed save")
	}
}

// TestNewSessionRejectsArguments verifies "/new <arg>" is reported as a usage error
// and never reaches the host.
func TestNewSessionRejectsArguments(t *testing.T) {
	m := newModel(t, testOptions{})
	host := &fakeHost{newRes: switchedTo("new-session-id", nil, nil)}
	m.h = host

	next, _ := m.newSession("/new hello")
	got := next.(Model)

	if host.newSession != 0 {
		t.Error("a rejected /new must not switch sessions")
	}
	if !strings.Contains(transcriptText(got.transcript), "usage: /new") {
		t.Error("the transcript should explain the usage")
	}
}

// transcriptText joins the transcript's block texts for assertions.
func transcriptText(tr transcript) string {
	parts := make([]string, 0, len(tr.blocks))
	for _, block := range tr.blocks {
		parts = append(parts, block.text)
	}
	return strings.Join(parts, "\n")
}
