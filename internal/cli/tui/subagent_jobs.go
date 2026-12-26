// This file bridges the session-scoped live-child registry to the TUI. The
// registry owns synchronization; the model receives immutable snapshots on its
// frame clock and never reads a child's AgentContext.
package tui

import (
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agentcore"
)

// refreshLiveChildren applies one registry snapshot and retires rows whose child
// has settled. It reports visible changes and returns every inspector Release
// command produced by retirement; callers must batch that command into Update.
func (m *Model) refreshLiveChildren() (bool, tea.Cmd) {
	if m.h == nil {
		return false, nil
	}
	items, _ := m.h.SubAgentsSnapshot()
	present := make(map[string]struct{}, len(items))
	changed := false
	var cmds []tea.Cmd
	for _, snapshot := range items {
		if snapshot.ID == "" {
			continue
		}
		present[snapshot.ID] = struct{}{}
		if m.everLive == nil {
			m.everLive = make(map[string]bool)
		}
		m.everLive[snapshot.ID] = true
		if m.subagents.active() == 0 && m.subagents.byID[snapshot.ID] == nil {
			m.statusPanel.close()
		}
		if m.subagents.observe(agentcore.SubAgentProgressEvent{
			ToolCallID: snapshot.ID, Description: snapshot.Desc, Activity: snapshot.Activity,
			Tokens: snapshot.Tokens, Blocks: snapshot.Blocks, StartedAt: snapshot.StartedAt,
		}, time.Now()) {
			changed = true
		}
		if m.inspector.mode != inspectorNone && m.inspector.targetID == snapshot.ID &&
			m.inspector.terminalErr == subagentNotRegisteredMsg {
			m.inspector.terminalErr = ""
			m.inspector.starting = time.Time{}
			m.inspector.errMsg = ""
			m.inspector.retry = 0
			changed = true
		}
	}
	// Only ids seen live before can be "gone": a row opened by its tool start
	// exists before the child registers, and retiring it here would tombstone a
	// child that is about to report.
	for id := range m.liveSeen {
		if _, ok := present[id]; ok {
			continue
		}
		before := m.subagents.active()
		cmds = append(cmds, m.onSubagentRetired(id, retireObserved))
		changed = changed || m.subagents.active() != before
	}
	m.liveSeen = present
	if changed {
		m.relayout()
	}
	return changed, tea.Batch(cmds...)
}

// retireUnregisteredRows sweeps expired startup rows the live registry does not
// report. A newly started/migrated row gets startupGrace before it can be swept;
// a never-live sweep removes only the row and leaves late registration open.
func (m *Model) retireUnregisteredRows() tea.Cmd {
	now := time.Now()
	var cmds []tea.Cmd
	for _, id := range append([]string(nil), m.subagents.order...) {
		if _, live := m.liveSeen[id]; live {
			continue
		}
		if row := m.subagents.byID[id]; row != nil && now.Before(row.provisionalUntil) {
			continue
		}
		cmds = append(cmds, m.onSubagentRetired(id, retireSweep))
	}
	return tea.Batch(cmds...)
}
