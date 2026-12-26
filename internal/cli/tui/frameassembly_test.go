package tui

// This file reconstructs renderContent's pre-clip row count from actual painted
// components. Bottom reservation is taken from bottomChromeLayout, but its
// painted side is counted independently from the preview/status/drawer strings.

import (
	"strconv"
	"strings"
	"time"
)

// frameAssemblyRows returns the number of rows renderContent assembles before
// clipFrameToHeight, with one diagnostic entry per contributing component.
func frameAssemblyRows(m *Model) (int, []string) {
	width := m.contentWidth()
	height := m.height
	if height <= 0 {
		height = 24
	}
	layout := m.bottomChromeLayout()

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
	rowCount := func(text string) int {
		if text == "" {
			return 0
		}
		return strings.Count(text, "\n") + 1
	}

	preview := ""
	bar := m.renderedStatusBar().Render(width, m.activeStatusSection())
	drawer := ""
	if layout.statusDrawer {
		drawer = m.statusPanelView(width)
	}
	substatus := ""
	if layout.statusMode {
		if layout.previewShown {
			preview = m.renderSubagentPreview(width, layout)
		}
		if layout.statusRows > 0 {
			substatus = m.renderSubagentStatus(width, layout, time.Now())
		}
	}
	paintedBottom := rowCount(preview) + rowCount(bar) + rowCount(substatus) + rowCount(drawer)
	if paintedBottom != layout.totalRows() {
		parts = append(parts, "reserved=painted-violation")
	}
	addRowCount("bottomReserved", 0)
	parts[len(parts)-1] = "bottomReserved=" + strconv.Itoa(layout.totalRows()) + ",painted=" + strconv.Itoa(paintedBottom)

	if m.input.Fullscreen() {
		add("input", m.input.View())
		add("preview", preview)
		add("drawer", drawer)
		add("substatus", substatus)
		add("status", bar)
		return total, parts
	}

	if m.width > 0 && m.height > 0 {
		if m.transcript.viewportHeight() > 0 {
			add("transcript", m.transcript.view())
		}
		if m.running {
			add("spinner", m.spinner.view(width))
		} else if m.compacting.active {
			add("compacting", m.compactingStatusLine(width))
		}
		add("ask", m.ask.view(m.theme, width, height))
		add("permission", m.permission.view(m.theme, width, height))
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
	} else if rows := transcriptHeight(height); rows > 0 {
		addRowCount("transcript", rows)
	}

	add("input", m.input.View())
	add("preview", preview)
	add("drawer", drawer)
	add("substatus", substatus)
	add("status", bar)
	return total, parts
}

func frameOverflow(m *Model) int {
	if m.width <= 0 || m.height <= 0 {
		return 0
	}
	rows, _ := frameAssemblyRows(m)
	return max(0, rows-m.height)
}

func frameReservesTranscript(m *Model) bool {
	return m.width > 0 && m.height > 0 && !m.input.Fullscreen() && m.transcript.viewportHeight() > 0
}
