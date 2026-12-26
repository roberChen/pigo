package tui

import (
	"fmt"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/cli/ui"
)

func statusTestModel(t *testing.T, width, height, count int) Model {
	t.Helper()
	m := apply(t, newModel(t, testOptions{}), tea.WindowSizeMsg{Width: width, Height: height})
	start := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for i := 0; i < count; i++ {
		id := fmt.Sprintf("job-%d", i+1)
		m.subagents.add(id, fmt.Sprintf("任务-%d", i+1), start.Add(-time.Duration(i)*time.Second))
		m.subagents.observe(agentcore.SubAgentProgressEvent{
			ToolCallID: id, Activity: "Editing", Tokens: 12480 + i, StartedAt: start.Add(-42 * time.Second),
			Blocks: []agentcore.SubAgentBlock{{Seq: 1, Kind: agentcore.SubAgentBlockToolCall, Detail: "internal/auth.go"}},
		}, start)
	}
	if count > 0 {
		m.openSubagentPanel()
	}
	m.relayout()
	return m
}

func TestSubagentStatusRowsAndElapsed(t *testing.T) {
	m := statusTestModel(t, 100, 24, 2)
	layout := m.bottomChromeLayout()
	now := m.subagents.byID["job-1"].start.Add(42 * time.Second)
	got := stripANSI(m.renderSubagentStatus(100, layout, now))
	lines := strings.Split(got, "\n")
	if len(lines) != 2 {
		t.Fatalf("status rows = %d, want 2: %q", len(lines), got)
	}
	for _, want := range []string{"1/2", "任务-1", "Editing internal/auth.go", "00:42", "↓12,480"} {
		if !strings.Contains(lines[0], want) {
			t.Errorf("first row %q missing %q", lines[0], want)
		}
	}
	m.subagents.byID["job-1"].start = now.Add(-time.Hour - 2*time.Minute - 3*time.Second)
	if got := stripANSI(m.renderSubagentStatus(100, layout, now)); !strings.Contains(got, "1:02:03") {
		t.Errorf("hour elapsed format missing: %q", got)
	}
}

func TestSubagentStatusSanitizesAndTruncatesUnicode(t *testing.T) {
	m := statusTestModel(t, 24, 12, 1)
	m.subagents.byID["job-1"].desc = "认证\n模块\t🙂\x00"
	for width := 1; width <= 50; width++ {
		line := m.renderSubagentStatus(width, m.bottomChromeLayout(), time.Now())
		if strings.ContainsAny(line, "\n\r\t\x00") {
			t.Fatalf("width %d emitted control/newline: %q", width, line)
		}
		if got := ui.Width(line); got > width {
			t.Fatalf("width %d: line occupies %d cells: %q", width, got, line)
		}
	}
}

func TestSubagentStatusWindowFollowsSelectionAndOverflow(t *testing.T) {
	m := statusTestModel(t, 100, 60, 9)
	layout := m.bottomChromeLayout()
	if len(layout.visible) != maxSubagentStatusRows || layout.overflow != 3 || layout.overflowRow != 1 {
		t.Fatalf("initial layout visible=%v overflow=%d row=%d", layout.visible, layout.overflow, layout.overflowRow)
	}
	// First press selects index 0; eight more reach the ninth (last) row.
	for i := 0; i < 9; i++ {
		m.subagents.selectDown()
	}
	layout = m.bottomChromeLayout()
	if got := layout.visible[len(layout.visible)-1]; got != "job-9" {
		t.Fatalf("selected last row not in window: %v", layout.visible)
	}
	status := stripANSI(m.renderSubagentStatus(100, layout, time.Now()))
	if !strings.Contains(status, "❯ 9/9") || !strings.Contains(status, "… 还有 3 个运行中") {
		t.Fatalf("window/overflow status:\n%s", status)
	}
	m.relayout()
	// The persistent status bar stays on the last row; the overflow row sits
	// directly above it and the last visible status row is one row higher.
	if id, ok := m.subagentStatusRowAt(m.height - 3); !ok || id != "job-9" {
		t.Fatalf("last visible row hit = %q, %v", id, ok)
	}
	if id, ok := m.subagentStatusRowAt(m.height - 2); ok || id != "" {
		t.Fatalf("overflow row must not be clickable: %q, %v", id, ok)
	}
	if !m.onBottomStatusArea(1, m.height-2) {
		t.Fatal("overflow summary should still own its cell above the bar")
	}
	if m.onBottomStatusArea(1, m.height-1) {
		t.Fatal("the persistent status bar must not be reported as the sub-agent status area")
	}
}

func TestSubagentStatusSmallHeightFallback(t *testing.T) {
	for height := 0; height <= 15; height++ {
		m := statusTestModel(t, 80, height, 9)
		layout := m.bottomChromeLayout()
		if layout.totalRows() != layout.barRows()+layout.statusRows+layout.previewRows()+layout.drawerRows {
			t.Fatalf("height %d: total mismatch: %+v", height, layout)
		}
		if layout.statusMode && layout.statusRows != len(layout.visible)+layout.overflowRow {
			t.Fatalf("height %d: statusRows=%d visible=%d overflowRow=%d", height, layout.statusRows, len(layout.visible), layout.overflowRow)
		}
		painted := m.renderSubagentStatus(80, layout, time.Now())
		paintedRows := 0
		if painted != "" {
			paintedRows = strings.Count(painted, "\n") + 1
		}
		if paintedRows != layout.statusRows {
			t.Fatalf("height %d: painted=%d reserved=%d: %q", height, paintedRows, layout.statusRows, painted)
		}
		if fixed := m.input.Height() + m.bottomChromeFixedRows(); height > 0 && fixed+layout.barRows() <= height && fixed+layout.totalRows() > height {
			t.Fatalf("height %d: fixed=%d + chrome=%d exceeds height", height, fixed, layout.totalRows())
		}
	}
}

// classicStatusOracle is the pre-D1 bottom assembly, deliberately independent of
// bottomChrome. Entering and leaving status mode must not alter its bytes.
func classicStatusOracle(m Model) string {
	width := m.contentWidth()
	input := m.input.View()
	status := m.statusBar.Render(width, m.statusPanel.section)
	drawer := m.statusPanelView(width)
	if m.input.Fullscreen() {
		if drawer != "" {
			return input + "\n" + drawer + "\n" + status
		}
		return input + "\n" + status
	}
	if drawer != "" {
		return drawer + "\n" + status
	}
	return status
}

// TestSubagentStatusClassicRestoreByteForByte pins the persistent-bar contract:
// a running sub-agent shows up as a clickable item on the bar while the bar
// itself never disappears or changes layout, the sub-agent drawer stays closed
// until clicked, and after the last child retires the bar is byte-identical to
// a model that never had a sub-agent at all.
func TestSubagentStatusClassicRestoreByteForByte(t *testing.T) {
	m := statusTestModel(t, 80, 20, 0)
	m.statusBar.SetModel("openai/gpt-test")
	m.statusBar.SetThinking("high")
	m.statusBar.SetContext(telemetryEventView{util: 0.12345, window: 100000, tokens: 12345, known: true})
	m.relayout()
	beforeBar := m.renderedStatusBar().Render(80, m.statusPanel.section)
	beforeLayout := m.bottomChromeLayout()

	// The classic drawer stays open when a child starts: only a click changes it,
	// and the persistent bar remains the last row.
	m.statusPanel.section = sectionModel
	m.relayout()
	m = apply(t, m, toolStartMsg{id: "job-1", name: "task", input: map[string]any{"description": "background"}})
	if !m.statusPanel.open() {
		t.Fatal("a starting child closed the classic drawer the user opened")
	}
	if m.subagents.panelOpen {
		t.Fatal("a starting child opened the sub-agent drawer without a click")
	}
	if m.subagents.active() != 1 {
		t.Fatalf("active children = %d, want 1", m.subagents.active())
	}
	rows := screenRows(m)
	if got := rows[len(rows)-1]; !strings.Contains(got, "openai/gpt-test") || !strings.Contains(got, glyphSubagent+" 1") {
		t.Fatalf("bar last row = %q, want it to carry the model and the sub-agent item", got)
	}
	if got := m.bottomChromeLayout(); !got.statusDrawer || got.totalRows() <= beforeLayout.totalRows() {
		t.Fatalf("classic drawer geometry = %+v, want the bar plus the open drawer", got)
	}

	// Clicking the sub-agent item closes the classic drawer and opens the
	// sub-agent drawer above the persistent bar.
	m = clickSubagentBar(t, m)
	if m.statusPanel.open() {
		t.Fatal("opening the sub-agent drawer did not close the classic drawer")
	}
	if !m.subagents.panelOpen || !m.bottomChromeLayout().statusMode {
		t.Fatalf("sub-agent drawer did not open: panelOpen=%v layout=%+v", m.subagents.panelOpen, m.bottomChromeLayout())
	}

	// The child ends: the drawer closes, the item disappears and the bar returns
	// byte-for-byte to the pre-sub-agent rendering.
	m = apply(t, m, toolEndMsg{id: "job-1", ok: true, result: "done"})
	if m.subagents.panelOpen {
		t.Fatal("sub-agent drawer stayed open after the last child ended")
	}
	afterBar := m.renderedStatusBar().Render(80, m.statusPanel.section)
	if afterBar != beforeBar {
		t.Fatalf("status bar bytes changed\nbefore=%q\nafter =%q", beforeBar, afterBar)
	}
	if afterLayout := m.bottomChromeLayout(); afterLayout.statusMode || afterLayout.totalRows() != 1 {
		t.Fatalf("classic geometry after all children ended = %+v", afterLayout)
	}

	never := statusTestModel(t, 80, 20, 0)
	never.statusBar.SetModel("openai/gpt-test")
	never.statusBar.SetThinking("high")
	never.statusBar.SetContext(telemetryEventView{util: 0.12345, window: 100000, tokens: 12345, known: true})
	// Same settled tool card in the transcript as m: only the bottom area
	// differed (m had a child come and go).
	card := newToolCard("job-1", "task", map[string]any{"description": "background"})
	card.completeText(cardSuccess, "done", "")
	never.toolCards = map[string]*toolCard{"job-1": card}
	never.transcript.addToolCard(card)
	never.relayout()
	m.running = false
	m.spinner.stop()
	if got, want := m.renderContent(), never.renderContent(); got != want {
		t.Fatalf("restored frame differs from never-subagent model\ngot:\n%s\nwant:\n%s", got, want)
	}
}

// clickSubagentBar clicks the status bar's sub-agent item, using the bar's own
// hit map so the test clicks exactly where the UI says the item is.
func clickSubagentBar(t *testing.T, m Model) Model {
	t.Helper()
	width := m.contentWidth()
	bar := m.renderedStatusBar()
	for x := 0; x < width; x++ {
		if got, ok := bar.sectionAt(x, width, m.activeStatusSection()); ok && got == sectionSubagent {
			return apply(t, m, tea.MouseClickMsg{X: x, Y: m.height - 1, Button: tea.MouseLeft})
		}
	}
	t.Fatalf("no status bar column opens the sub-agent drawer")
	return m
}

// TestSubagentDrawerWheelMovesSelectionNotTranscript pins the wheel contract for
// the sub-agent drawer: the wheel over the drawer or the bar walks its selection
// (the window follows, and an open preview follows the target) while the
// transcript behind it stays put; the wheel over the transcript body still
// scrolls the transcript and leaves the selection alone.
func TestSubagentDrawerWheelMovesSelectionNotTranscript(t *testing.T) {
	m := statusTestModel(t, 80, 20, 7)
	for i := 0; i < 80; i++ {
		m.transcript.addSystem(fmt.Sprintf("filler line %02d", i))
	}
	m.relayout()
	if !m.transcript.overflowing() {
		t.Fatal("fixture transcript does not overflow")
	}
	m.transcript.vp.SetYOffset(0)
	layout := m.bottomChromeLayout()
	if !layout.statusMode || layout.statusRows == 0 {
		t.Fatalf("fixture sub-agent drawer not open: %+v", layout)
	}
	top := m.height - layout.totalRows()
	beforeOff := m.transcript.vp.YOffset()

	// Wheel down over the status drawer selects the first row, then advances.
	for want := 0; want < 3; want++ {
		m = apply(t, m, tea.MouseWheelMsg{X: 4, Y: top, Button: tea.MouseWheelDown})
		if !m.subagents.hasSelection() || m.subagents.selected != want {
			t.Fatalf("wheel down #%d selected=%d selecting=%v, want %d",
				want+1, m.subagents.selected, m.subagents.selecting, want)
		}
	}
	if got := m.transcript.vp.YOffset(); got != beforeOff {
		t.Fatalf("wheel over the sub-agent drawer scrolled the transcript: %d -> %d", beforeOff, got)
	}

	// Wheel down over the bar itself also walks the drawer, not the transcript.
	m = apply(t, m, tea.MouseWheelMsg{X: 4, Y: m.height - 1, Button: tea.MouseWheelDown})
	if m.subagents.selected != 3 {
		t.Fatalf("wheel over the bar selected=%d, want 3", m.subagents.selected)
	}
	if got := m.transcript.vp.YOffset(); got != beforeOff {
		t.Fatalf("wheel over the bar scrolled the transcript: %d -> %d", beforeOff, got)
	}

	// Wheel up walks back.
	m = apply(t, m, tea.MouseWheelMsg{X: 4, Y: top, Button: tea.MouseWheelUp})
	if m.subagents.selected != 2 {
		t.Fatalf("wheel up selected=%d, want 2", m.subagents.selected)
	}

	// The wheel over the transcript body still scrolls the transcript and keeps
	// the drawer selection where it was.
	sel := m.subagents.selected
	m = apply(t, m, tea.MouseWheelMsg{X: 4, Y: 0, Button: tea.MouseWheelDown})
	if got := m.transcript.vp.YOffset(); got <= beforeOff {
		t.Fatalf("wheel over the transcript did not scroll it: %d -> %d", beforeOff, got)
	}
	if m.subagents.selected != sel {
		t.Fatalf("wheel over the transcript moved the drawer selection: %d -> %d", sel, m.subagents.selected)
	}

	// With the drawer closed the same wheel over the bar is the transcript's.
	closed := clickSubagentBar(t, m)
	if closed.subagents.panelOpen {
		t.Fatal("click did not close the drawer")
	}
	off := closed.transcript.vp.YOffset()
	closed = apply(t, closed, tea.MouseWheelMsg{X: 4, Y: closed.height - 1, Button: tea.MouseWheelDown})
	if closed.transcript.vp.YOffset() <= off {
		t.Fatalf("closed drawer swallowed the wheel over the bar: %d -> %d", off, closed.transcript.vp.YOffset())
	}
}
