// This file bridges the session-scoped live-child registry to the TUI. The
// registry owns synchronization; the model receives immutable snapshots on its
// frame clock and never reads a child's AgentContext.
package tui

import (
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
)

// refreshLiveChildren applies one registry snapshot and retires rows whose child
// has settled. It covers synchronous and background children alike: both are
// registered for the whole run, so no id-format heuristic is involved. It
// reports whether the panel changed, and relayouts in that case so reserved rows
// are reclaimed on the same frame the row disappears.
func (m *Model) refreshLiveChildren() bool {
	if m.h == nil {
		return false
	}
	items, _ := m.h.SubAgentsSnapshot()
	present := make(map[string]struct{}, len(items))
	changed := false
	for _, snapshot := range items {
		present[snapshot.ID] = struct{}{}
		if m.subagents.observe(agentcore.SubAgentProgressEvent{
			ToolCallID: snapshot.ID, Description: snapshot.Desc, Activity: snapshot.Activity,
			Tokens: snapshot.Tokens, Blocks: snapshot.Blocks, StartedAt: snapshot.StartedAt,
		}, time.Now()) {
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
		if m.subagents.retire(id) {
			changed = true
		}
	}
	m.liveSeen = present
	if changed {
		m.relayout()
	}
	return changed
}

// retireUnregisteredRows drops every row the live registry does not report.
// Called at run end: a normal synchronous child is already retired by its tool
// end, but one whose tool never reported (interrupt, failed batch) would linger.
// Process-isolated children never register, and their tool call has certainly
// returned by run end, so they are covered by the same rule.
func (m *Model) retireUnregisteredRows() {
	for _, id := range append([]string(nil), m.subagents.order...) {
		if _, live := m.liveSeen[id]; !live {
			m.subagents.retire(id)
		}
	}
}

// subagentAtScreenY resolves a click against the same reserved panel rows that
// renderContent paints. The full-screen composer paints no transcript or panel,
// so it must not accept panel clicks even though rows are reserved.
func (m Model) subagentAtScreenY(y int) (string, bool) {
	if m.input.Fullscreen() || m.width <= 0 || m.height <= 0 || m.subagents.active() == 0 {
		return "", false
	}
	return m.subagents.statusRowAt(y-m.transcript.viewportHeight(), m.contentWidth())
}
