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
	if id, ok := m.subagentStatusRowAt(m.height - 2); !ok || id != "job-9" {
		t.Fatalf("last visible row hit = %q, %v", id, ok)
	}
	if id, ok := m.subagentStatusRowAt(m.height - 1); ok || id != "" {
		t.Fatalf("overflow row must not be clickable: %q, %v", id, ok)
	}
	if !m.onBottomStatusArea(1, m.height-1) {
		t.Fatal("overflow summary should still own its bottom cell")
	}
}

func TestSubagentStatusSmallHeightFallback(t *testing.T) {
	for height := 0; height <= 15; height++ {
		m := statusTestModel(t, 80, height, 9)
		layout := m.bottomChromeLayout()
		if layout.totalRows() != layout.statusRows+layout.previewRows()+layout.drawerRows {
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
		if fixed := m.input.Height() + m.bottomChromeFixedRows(); fixed <= height && fixed+layout.totalRows() > height {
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

func TestSubagentStatusClassicRestoreByteForByte(t *testing.T) {
	m := statusTestModel(t, 80, 20, 0)
	m.statusBar.SetModel("openai/gpt-test")
	m.statusBar.SetThinking("high")
	m.statusBar.SetContext(telemetryEventView{util: 0.12345, window: 100000, tokens: 12345, known: true})
	beforeBar := m.statusBar.Render(80, m.statusPanel.section)
	beforeLayout := m.bottomChromeLayout()
	beforeTranscriptRows := m.transcript.viewportHeight()

	m.statusPanel.section = sectionModel
	m.relayout()
	m = apply(t, m, toolStartMsg{id: "job-1", name: "task", input: map[string]any{"description": "background"}})
	if m.statusPanel.open() {
		t.Fatal("status mode entry did not close classic drawer")
	}
	m.statusBar.SetModel("openai/gpt-test-updated")
	m = apply(t, m, toolEndMsg{id: "job-1", ok: true, result: "done"})
	m.statusBar.SetModel("openai/gpt-test")
	afterBar := m.statusBar.Render(80, m.statusPanel.section)
	if afterBar != beforeBar {
		t.Fatalf("classic status bytes changed\nbefore=%q\nafter =%q", beforeBar, afterBar)
	}
	afterLayout := m.bottomChromeLayout()
	if afterLayout.statusMode || afterLayout.totalRows() != beforeLayout.totalRows() {
		t.Fatalf("classic geometry changed: before=%+v after=%+v", beforeLayout, afterLayout)
	}
	if got := m.transcript.viewportHeight(); got != beforeTranscriptRows {
		t.Fatalf("classic transcript rows changed: before=%d after=%d", beforeTranscriptRows, got)
	}
	if got, want := classicStatusOracle(m), afterBar; got != want {
		t.Fatalf("classic closed bottom differs: got=%q want=%q", got, want)
	}

	never := statusTestModel(t, 80, 20, 0)
	never.statusBar.SetModel("openai/gpt-test")
	never.statusBar.SetThinking("high")
	never.statusBar.SetContext(telemetryEventView{util: 0.12345, window: 100000, tokens: 12345, known: true})
	// Same settled tool card in the transcript as m: only the bottom area
	// differed (m entered and left status mode).
	card := newToolCard("job-1", "task", map[string]any{"description": "background"})
	card.completeText(cardSuccess, "done", "")
	never.toolCards = map[string]*toolCard{"job-1": card}
	never.transcript.addToolCard(card)
	never.relayout()
	m.running = false
	m.spinner.stop()
	if got, want := m.renderContent(), never.renderContent(); got != want {
		t.Fatalf("restored frame differs from never-status model\ngot:\n%s\nwant:\n%s", got, want)
	}
}
