// Tests for the pending-input preview: the queue itself lives in the host
// (spec-tui-host-split §4.4), so what is left for the UI is that a prompt sent
// during a run reaches the host, stays out of the composer, and that the queue it
// publishes is what the preview draws (spec-host-standard-interface §7.2,
// TC-TUI-005).
package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agenthost"
)

// TestModelQueuesInputWhileAgentRuns verifies a prompt sent during a run is handed
// to the host (which queues it), the composer clears and stays focused, and the
// host's published queue becomes the preview above the composer.
func TestModelQueuesInputWhileAgentRuns(t *testing.T) {
	m := newModel(t, testOptions{})
	host := &fakeHost{submitRes: agenthost.SubmitResult{State: agenthost.SubmitQueued, QueueID: 1}}
	m.h = host
	m = apply(t, m, tea.WindowSizeMsg{Width: 100, Height: 30})
	m.running = true

	m.input.SetValue("follow up")
	next, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(Model)
	if len(host.submitted) != 1 || host.submitted[0].Raw != "follow up" {
		t.Fatalf("the prompt did not reach the host: %+v", host.submitted)
	}
	if got := m.input.Value(); got != "" {
		t.Fatalf("input = %q, want cleared", got)
	}
	if !m.input.Focused() {
		t.Fatal("composer must stay focused while the agent runs")
	}
	// The host publishes the queue as a session-scoped frame; the UI mirrors it.
	m = apply(t, m, hostEventMsg{ev: agenthost.QueueUpdate{Items: []agenthost.QueuedPrompt{
		{ID: 1, Text: "follow up", Display: "follow up"},
	}}})
	items := m.queuedPrompts()
	if len(items) != 1 || items[0].Display != "follow up" {
		t.Fatalf("queue = %+v", items)
	}
	view := screenTextOf(m)
	if !strings.Contains(view, "Queued messages (1)") || !strings.Contains(view, "1. follow up") {
		t.Fatalf("queue preview missing:\n%s", view)
	}
}

// TestQueueUpdateReplacesTheWholePreview verifies the frame carries the whole
// queue rather than a delta: a later, shorter list must not leave stale rows.
func TestQueueUpdateReplacesTheWholePreview(t *testing.T) {
	m := apply(t, newModel(t, testOptions{}), tea.WindowSizeMsg{Width: 100, Height: 30})
	m = apply(t, m, hostEventMsg{ev: agenthost.QueueUpdate{Items: []agenthost.QueuedPrompt{
		{ID: 1, Display: "first"}, {ID: 2, Display: "second"},
	}}})
	if got := len(m.queuedPrompts()); got != 2 {
		t.Fatalf("queue length = %d, want 2", got)
	}
	m = apply(t, m, hostEventMsg{ev: agenthost.QueueUpdate{Items: []agenthost.QueuedPrompt{
		{ID: 2, Display: "second"},
	}}})
	if got := m.queuedPrompts(); len(got) != 1 || got[0].Display != "second" {
		t.Fatalf("queue = %+v, want only the surviving item", got)
	}
	m = apply(t, m, hostEventMsg{ev: agenthost.QueueUpdate{Items: nil}})
	if got := m.queuedPrompts(); len(got) != 0 {
		t.Fatalf("queue = %+v, want empty", got)
	}
}
