package tui

// This file implements the test-side reconstruction of the shell's row count
// before clipFrameToHeight trims it (soak follow-up). clipFrameToHeight top-trims
// any over-tall assembly, so "the frame has exactly height rows" is true by
// construction whenever the layout overflows: a soak that only counted the rows
// of View() could no longer see the class of defect it caught the first time
// (the status-bar drawer ignoring the composer rows). Re-adding what each
// component renders gives the pre-clip total, and that is what an overflow
// assertion needs.

import (
	"strconv"
	"strings"
	"time"
)

// frameAssemblyRows returns the number of rows renderContent assembles for m
// before clipFrameToHeight trims the top, together with one "name=rows" entry
// per contributing component for diagnostics.
//
// It mirrors renderContent's component list rather than calling it, because the
// clip happens inside renderContent and the dropped rows are not observable
// afterwards. A component added to renderContent and not here makes the check
// weaker (an overflow it does not see), never wrong in the other direction.
func frameAssemblyRows(m *Model) (int, []string) {
	width := m.width
	if width <= 0 {
		width = 80
	}
	height := m.height
	if height <= 0 {
		height = 24
	}

	status := m.statusBar.Render(width, m.statusPanel.section)
	drawer := m.statusPanelView(width)

	var parts []string
	total := 0
	addRowCount := func(name string, rows int) {
		total += rows
		parts = append(parts, name+"="+strconv.Itoa(rows))
	}
	add := func(name, text string) {
		if text == "" {
			return
		}
		addRowCount(name, strings.Count(text, "\n")+1)
	}

	// The full-screen composer owns the screen on its own: the transcript,
	// spinner, sub-agents and overlays step aside (renderContent returns here).
	if m.input.Fullscreen() {
		add("input", m.input.View())
		add("drawer", drawer)
		add("status", status)
		return total, parts
	}

	if m.width > 0 && m.height > 0 {
		// A zero-height transcript renders nothing and emits no separator row;
		// that is one of the two defects the frame-height tests pin.
		if m.transcript.viewportHeight() > 0 {
			add("transcript", m.transcript.view())
		}
		now := time.Now()
		add("subagents", m.subagents.view(m.theme, width, now))
		if m.running {
			add("spinner", m.spinner.view(width))
		} else if m.compacting.active {
			add("compacting", m.compactingStatusLine(width))
		}
		add("ask", m.ask.view(m.theme, width, height))
		add("picker", m.picker.view(width))
		add("model", m.modelPicker.view(width))
		add("skill", m.skillPicker.view(width))
		add("arg", m.skillArgForm.view(width))
		add("mcp", m.mcpPicker.view(width))
		add("menu", m.menu.view(width))
		if queue := promptQueueView(m.queuedPrompts(), width, m.compacting.active); queue != "" {
			add("queue", m.theme.System.Render(queue))
		}
		add("chips", m.skillChips(width))
	} else {
		// Before the first size message the transcript is a block of blank rows
		// and nothing else is resolved yet.
		if rows := transcriptHeight(height); rows > 0 {
			addRowCount("transcript", rows)
		}
	}

	add("input", m.input.View())
	add("drawer", drawer)
	add("status", status)
	return total, parts
}

// frameOverflow reports how many rows clipFrameToHeight has to drop for m: zero
// when the assembly fits the terminal.
func frameOverflow(m *Model) int {
	if m.width <= 0 || m.height <= 0 {
		return 0
	}
	rows, _ := frameAssemblyRows(m)
	if rows <= m.height {
		return 0
	}
	return rows - m.height
}

// frameReservesTranscript reports whether relayout gave the transcript at least
// one row. When it did, every other component was already reserved out of the
// same height, so the assembly must fit exactly: an overflow there is a
// component rendering more rows than relayout reserved for it (the drawer bug),
// not a terminal too short for its chrome.
func frameReservesTranscript(m *Model) bool {
	if m.width <= 0 || m.height <= 0 || m.input.Fullscreen() {
		return false
	}
	return m.transcript.viewportHeight() > 0
}
