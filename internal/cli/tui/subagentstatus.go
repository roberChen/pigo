package tui

import (
	"fmt"
	"strings"
	"time"

	"github.com/roberChen/pigo/internal/cli/ui"
)

// subagentVisibleIDs returns the status window before capacity degradation. The
// actual visible ids for a frame always come from bottomChromeLayout.visible.
func (m Model) subagentVisibleIDs() (ids []string, start int) {
	return m.subagentStatusWindowStart(min(m.subagents.active(), maxSubagentStatusRows, max(1, m.height/3)))
}

func (m Model) subagentStatusWindow(limit int) []string {
	ids, _ := m.subagentStatusWindowStart(limit)
	return ids
}

func (m Model) subagentStatusWindowStart(limit int) ([]string, int) {
	order := m.subagents.order
	if limit <= 0 || len(order) == 0 {
		return nil, 0
	}
	limit = min(limit, len(order))
	target := -1
	if m.subagents.hasSelection() {
		target = m.subagents.selected
	}
	if m.inspector.mode != inspectorNone && m.inspector.targetID != "" {
		for i, id := range order {
			if id == m.inspector.targetID {
				target = i
				break
			}
		}
	}
	start := 0
	if target >= limit {
		start = target - limit + 1
	}
	if start > len(order)-limit {
		start = len(order) - limit
	}
	return append([]string(nil), order[start:start+limit]...), start
}

func formatSubagentElapsed(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	seconds := int64(d / time.Second)
	if seconds >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", seconds/3600, (seconds/60)%60, seconds%60)
	}
	return fmt.Sprintf("%02d:%02d", seconds/60, seconds%60)
}

func (r subagentRow) description() string {
	if desc := sanitizeRowText(r.desc); desc != "" {
		return desc
	}
	if r.agent != "" {
		if r.program != "" && r.program != r.agent {
			return sanitizeRowText(r.program + "/" + r.agent)
		}
		return sanitizeRowText(r.agent)
	}
	if r.program != "" {
		return sanitizeRowText(r.program)
	}
	return r.id
}

func (r subagentRow) statusActivity() string {
	activity := sanitizeRowText(r.activity)
	if detail := r.latestDetail(); detail != "" && !strings.Contains(activity, detail) {
		activity = strings.TrimSpace(activity + " " + detail)
	}
	return activity
}

// renderSubagentStatus emits exactly layout.statusRows lines. No row wraps:
// this function, relayout, and clicks all consume the same layout value.
func (m Model) renderSubagentStatus(width int, layout bottomChromeLayout, now time.Time) string {
	if !layout.statusMode || layout.statusRows <= 0 || width <= 0 {
		return ""
	}
	lines := make([]string, 0, layout.statusRows)
	start := 0
	if len(layout.visible) > 0 {
		for i, id := range m.subagents.order {
			if id == layout.visible[0] {
				start = i
				break
			}
		}
	}
	for j, id := range layout.visible {
		row := m.subagents.byID[id]
		if row == nil {
			continue
		}
		selected := m.inspector.mode != inspectorNone && m.inspector.targetID == id
		if !selected && m.subagents.hasSelection() {
			selected = m.subagents.order[m.subagents.selected] == id
		}
		prefix := "⏺"
		if len(spinnerFrames) > 0 {
			prefix = spinnerFrames[m.spinner.frame%len(spinnerFrames)]
		}
		if selected {
			prefix = "❯"
		}
		line := renderSubagentStatusRow(*row, start+j+1, m.subagents.active(), prefix, now, width)
		if selected {
			line = m.theme.Accent.Render(line)
		} else {
			line = m.theme.System.Render(line)
		}
		lines = append(lines, line)
	}
	if layout.overflowRow > 0 && layout.overflow > 0 {
		lines = append(lines, m.theme.System.Render(TruncateToWidth(fmt.Sprintf("… 还有 %d 个运行中", layout.overflow), width)))
	}
	return strings.Join(lines, "\n")
}

// renderSubagentStatusRow drops optional fields in this order: tokens, elapsed,
// activity, then description. The global sequence and description are retained
// whenever the terminal has cells for them.
func renderSubagentStatusRow(row subagentRow, index, total int, prefix string, now time.Time, width int) string {
	desc := row.description()
	activity := row.statusActivity()
	elapsed := formatSubagentElapsed(now.Sub(row.start))
	tokens := ""
	if row.tokens > 0 {
		tokens = "↓" + humanizeInt(row.tokens)
	}
	base := fmt.Sprintf("%s %d/%d", prefix, index, total)
	for _, drop := range []int{0, 1, 2, 3} {
		parts := []string{base}
		if drop < 3 && desc != "" {
			parts = append(parts, desc)
		}
		if drop < 2 && activity != "" {
			if len(parts) > 1 {
				parts[len(parts)-1] += " · " + activity
			} else {
				parts = append(parts, activity)
			}
		}
		if drop < 1 {
			parts = append(parts, elapsed)
			if tokens != "" {
				parts = append(parts, tokens)
			}
		}
		line := strings.Join(parts, " · ")
		if ui.Width(line) <= width {
			return line
		}
	}
	return TruncateToWidth(base+" "+desc, width)
}

// subagentStatusRowAt maps a screen row through the same geometry used to paint
// the bottom area. The overflow summary is deliberately not clickable.
func (m Model) subagentStatusRowAt(screenY int) (id string, ok bool) {
	layout := m.bottomChromeLayout()
	if !layout.statusMode || m.height <= 0 || screenY < 0 {
		return "", false
	}
	// Bottom-anchored rows always sit at the bottom of the painted screen: a
	// top-clipped frame still ends with the same bottom rows, so screen
	// coordinates map directly (adding frameClipDrop would double-count).
	top := m.height - layout.totalRows() + layout.previewRows()
	idx := screenY - top
	if idx < 0 || idx >= len(layout.visible) {
		return "", false
	}
	id = layout.visible[idx]
	if row := m.subagents.byID[id]; row == nil {
		return "", false
	}
	return id, true
}

// onBottomStatusArea reports whether a pointer is over any status row, including
// the non-clickable overflow summary. It uses the same bottom reservation as
// rendering, including fullscreen-composer layouts.
func (m Model) onBottomStatusArea(x, y int) bool {
	layout := m.bottomChromeLayout()
	if !layout.statusMode || layout.statusRows == 0 || x < 0 || x >= m.contentWidth() || m.height <= 0 {
		return false
	}
	top := m.height - layout.totalRows() + layout.previewRows()
	return y >= top && y < top+layout.statusRows
}
