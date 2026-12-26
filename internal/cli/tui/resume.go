// This file implements the /resume session picker for the full-screen TUI
// (FR-16): an overlay listing the stored sessions that loads the chosen one in
// place. It is the TUI counterpart to `pigo --resume <id>` and the REPL's
// /resume, and it reuses the same session descriptions (cli.DescribeSession) and
// argument resolution (cli.ResolveSessionArg) so both surfaces behave alike.
package tui

import (
	"context"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/cli"
)

// resumeListLimit caps how many recent sessions the picker offers, so a long
// session history stays a short, scannable list.
const resumeListLimit = 20

// maxPickerRows caps how many session rows the overlay shows at once; a longer
// list scrolls a window around the selection so the shell layout stays bounded.
const maxPickerRows = 10

// sessionListMsg carries the result of loading the resumable sessions. The load
// runs as a tea.Cmd (loadSessionsCmd) because it reads a file per session, and
// blocking the Update loop on that would stall the UI.
type sessionListMsg struct {
	sums []agenthost.SessionSummary
	err  error
}

// loadSessionsCmd reads the recent sessions — headers plus first-prompt
// previews — off the tea loop, through the host. The rows are the host's value
// DTO, so the picker never touches the session store.
func loadSessionsCmd(h agenthost.Host) tea.Cmd {
	return func() tea.Msg {
		sums, err := h.ListSessions(context.Background(), resumeListLimit)
		return sessionListMsg{sums: sums, err: err}
	}
}

// sessionPicker is the /resume overlay state: the candidate sessions, the
// highlighted row, and whether the overlay is up. It renders nothing while
// inactive, so the shell layout is unchanged when it is closed.
type sessionPicker struct {
	theme    Theme
	active   bool
	sums     []agenthost.SessionSummary
	selected int
	// currentID is the session the TUI is on now, so its row can be tagged and
	// the user can tell where they already are.
	currentID string
}

// newSessionPicker builds an inactive picker bound to the theme used for its
// rows.
func newSessionPicker(theme Theme) sessionPicker { return sessionPicker{theme: theme} }

// open shows the picker over the given sessions with the newest one
// highlighted. currentID is the session currently loaded ("" when none).
func (p *sessionPicker) open(sums []agenthost.SessionSummary, currentID string) {
	p.sums = sums
	p.currentID = currentID
	p.selected = 0
	p.active = len(sums) > 0
}

// close hides the picker and drops its candidates.
func (p *sessionPicker) close() {
	p.active = false
	p.sums = nil
	p.selected = 0
	p.currentID = ""
}

// moveUp / moveDown cycle the highlighted row, wrapping at the ends so arrow
// navigation is continuous.
func (p *sessionPicker) moveUp() {
	if len(p.sums) == 0 {
		return
	}
	p.selected--
	if p.selected < 0 {
		p.selected = len(p.sums) - 1
	}
}

func (p *sessionPicker) moveDown() {
	if len(p.sums) == 0 {
		return
	}
	p.selected++
	if p.selected >= len(p.sums) {
		p.selected = 0
	}
}

// current returns the highlighted session, or ok=false when the picker is
// inactive or empty.
func (p sessionPicker) current() (agenthost.SessionSummary, bool) {
	if !p.active || p.selected < 0 || p.selected >= len(p.sums) {
		return agenthost.SessionSummary{}, false
	}
	return p.sums[p.selected], true
}

// rows reports how many terminal rows the overlay occupies, so the model can
// reserve that space above the input line during relayout.
func (p sessionPicker) rows() int {
	if !p.active {
		return 0
	}
	if len(p.sums) > maxPickerRows {
		return maxPickerRows
	}
	return len(p.sums)
}

// view renders the overlay as a block of session rows, the highlighted one
// marked with a "›" caret. Each row is the shared one-line session description,
// truncated to the width so it never wraps. It returns "" when inactive.
func (p sessionPicker) view(width int) string {
	if !p.active || len(p.sums) == 0 {
		return ""
	}
	start, end := p.window()
	rowWidth := width - 2 // reserve the caret / indent column
	if rowWidth < 1 {
		rowWidth = width
	}
	now := time.Now()
	var b strings.Builder
	for i := start; i < end; i++ {
		label := cli.DescribeSessionParts(p.sums[i].UpdatedAt, p.sums[i].Cwd, p.sums[i].Model, p.sums[i].Preview, now)
		if p.currentID != "" && p.sums[i].ID == p.currentID {
			label += " (current)"
		}
		line := TruncateToWidth(label, rowWidth)
		if i == p.selected {
			b.WriteString(p.theme.Accent.Render("› " + line))
		} else {
			b.WriteString(p.theme.System.Render("  " + line))
		}
		if i < end-1 {
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// window returns the [start,end) slice of candidates to display, scrolled to
// keep the selection visible when the list is taller than maxPickerRows.
func (p sessionPicker) window() (int, int) {
	n := len(p.sums)
	if n <= maxPickerRows {
		return 0, n
	}
	start := p.selected - maxPickerRows + 1
	if start < 0 {
		start = 0
	}
	if start > n-maxPickerRows {
		start = n - maxPickerRows
	}
	return start, start + maxPickerRows
}

// runResume implements /resume: bare "/resume" loads the stored sessions and
// opens the picker, while "/resume <n|id>" switches straight to that session.
// Both paths are gated on a session being bound (the pure constructor used by
// tests has none) and echoed to the transcript like every other slash command.
func (m Model) runResume(line string) (tea.Model, tea.Cmd) {
	m.transcript.addUser(line)
	m.input.Clear()
	m.menu.close()
	m.picker.close()
	m.relayout()
	if m.h == nil {
		m.transcript.addSystem("(resume unavailable: no active session)")
		m.relayout()
		return m, nil
	}
	arg := strings.TrimSpace(strings.TrimPrefix(line, "/resume"))
	if arg != "" {
		return m.resumeByArg(arg)
	}
	return m, loadSessionsCmd(m.h)
}

// applySessionList folds the loaded session list into the model: it either opens
// the picker or reports why nothing can be resumed.
func (m Model) applySessionList(msg sessionListMsg) (tea.Model, tea.Cmd) {
	if msg.err != nil {
		m.transcript.addSystem(m.sessionErrorMessage("resume", msg.err))
		m.relayout()
		return m, nil
	}
	if m.running {
		// The list finished loading after a run took the keyboard: the picker
		// only handles keys while idle, so opening it now would paint a dead
		// layer whose Esc cancels the run instead of closing the overlay.
		m.transcript.addSystem("(" + m.commandUnavailable() + ")")
		m.relayout()
		return m, nil
	}
	if len(msg.sums) == 0 {
		m.transcript.addSystem("no stored sessions to resume")
		m.relayout()
		return m, nil
	}
	currentID := m.snapshot().Session.ID
	m.picker.open(msg.sums, currentID)
	m.transcript.addSystem("select a session to resume (↑/↓ to move, Enter to load, Esc to cancel)")
	m.relayout()
	return m, nil
}

// resumeByArg resolves a /resume argument (a 1-based index into the recent list,
// a session id, or a unique id prefix) and switches to it.
func (m Model) resumeByArg(arg string) (tea.Model, tea.Cmd) {
	sums, err := m.h.ListSessions(context.Background(), resumeListLimit)
	if err != nil {
		m.transcript.addSystem(m.sessionErrorMessage("resume", err))
		m.relayout()
		return m, nil
	}
	ids := make([]string, 0, len(sums))
	for _, s := range sums {
		ids = append(ids, s.ID)
	}
	id, ok := cli.ResolveSessionID(arg, ids)
	if !ok {
		m.transcript.addSystem(fmt.Sprintf("no session %q — run /resume to choose from %d stored sessions", arg, len(sums)))
		m.relayout()
		return m, nil
	}
	return m.resumeSession(id)
}

// submitSessionPick loads the highlighted session and closes the overlay.
func (m Model) submitSessionPick() (tea.Model, tea.Cmd) {
	choice, ok := m.picker.current()
	m.picker.close()
	if !ok {
		m.relayout()
		return m, nil
	}
	return m.resumeSession(choice.ID)
}

func (m Model) resumeSession(id string) (tea.Model, tea.Cmd) {
	oldSID := m.currentSessionID()
	// The host persists the outgoing session's unsaved tail before switching (a
	// no-op when everything was already written) and reports a save failure
	// alongside the switch, so switching never drops a turn silently.
	res, err := m.h.Resume(context.Background(), id)
	if err != nil {
		m.transcript.addSystem(m.sessionErrorMessage("resume", err))
		m.relayout()
		return m, nil
	}
	m, swapCmd := m.swapToSession(oldSID, res)
	m.transcript.addSystem(sessionSwitchedNote(res, len(res.View.History), m.cwd))
	m.relayout()
	return m, tea.Batch(swapCmd, m.input.Focus())
}

// swapToSession resets the screen for the session the host just switched to.
// Everything that belonged to the conversation being left — tool cards, sub-agent
// rows, mouse selection, the pending-input preview, the context readout — is
// dropped, while the session itself (tools, hooks, memory, skills, the slash
// catalog) already came from the host's new binding. A failure to save the
// outgoing session is reported without blocking the switch.
func (m Model) swapToSession(oldSID string, res agenthost.SessionResult) (Model, tea.Cmd) {
	// Capture Release while the old target/watch identity is intact, and address
	// the explicitly captured old session even though the host has already moved.
	// The condition is the target identity, not the mode: an open target with a
	// minted watchID owes the host a Release regardless of preview/fullscreen.
	var rel tea.Cmd
	if m.inspector.targetID != "" {
		m.inspector.pinSeq++
		rel = m.releaseSubAgentPin(oldSID, m.inspector.targetID, m.inspector.watchID, m.inspector.pinSeq)
	}
	m.resetSubagentInspector()
	m.inspector.sessionGen++
	m.endCompact()
	m.transcript = newTranscript(m.theme)
	m.transcript.addBanner(renderBanner(m.theme, m.opts.Version, res.View.Snapshot, m.cwd))
	m.toolCards = make(map[string]*toolCard)
	// Any tool panel belonged to the conversation being left. Nothing can be
	// attached across a session switch (the switch needs no run in flight), but a
	// stale entry would keep the keyboard pointed at a call that no longer exists.
	for id := range m.attachments {
		m.detachTool(id)
	}
	m.lastToolCard = nil
	m.selectedCardID = ""
	m.pressedTarget = rowTarget{}
	m.draggingScrollbar = false
	m.subagents = subagentPanel{}
	m.liveSeen = nil
	m.everLive = nil
	m.sel = selection{}
	m.picker.close()
	m.modelPicker.close()
	m.menu.close()
	m.running = false
	// A session switch leaves the previous session's conversation behind, so no
	// manual compaction or rebuild of it can still be in flight here.
	m.manualMaintInFlight = false
	m.queueItems = nil
	m.spinner.stop()
	// The command catalog and the configuration generation belong to the session
	// the host just assembled.
	m.commands = m.commandsOfHost()
	m.syncFromSnapshot()
	// The recall list belongs to the conversation being entered — the same ↑/↓
	// history a launch resume seeds. It is set here rather than in the resume path
	// because /new enters a session too: an empty one, whose recall list must come
	// out empty. Offering a prompt typed in the session the operator just left
	// would be offering a prompt belonging to somebody else's conversation.
	m = m.seedInputHistory(res.View.History)
	// Everything above was reset for the session being entered, so the screen is
	// now exactly as fresh as a construction: whatever the host is doing for this
	// session is what it has to show.
	m.adoptHostOperation()
	// The context-usage readout belongs to the conversation being left, so re-seed
	// it from the conversation being entered.
	m.seedContextMeter()
	// Replay the conversation, tool cards included, and leave Ctrl+O pointing at
	// the last replayed call as a live run would.
	if len(res.View.History) > 0 {
		m.lastToolCard = seedTranscript(&m.transcript, res.View.History)
		m.indexTranscriptCards()
	}
	m.refreshStatusCounts()
	m.relayout()
	if res.PreviousSaveErr != nil {
		m.transcript.addSystem("Session save failed: " + res.PreviousSaveErr.Error())
	}
	// A local jobs registry survives /new and /resume. Re-adopt its still-running
	// children immediately so the bar's sub-agent item and open drawer refresh in
	// this frame.
	_, refreshCmd := m.refreshLiveChildren()
	return m, tea.Batch(rel, refreshCmd)
}
