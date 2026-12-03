package tui

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/cli/ui"
)

func TestSubagentPanelLifecycle(t *testing.T) {
	now := time.Now()
	var p subagentPanel
	p.add("a", "task A", now)
	p.add("b", "task B", now)
	p.update("a", "task A", "Editing", 120, nil, now)
	if row := p.byID["a"]; row.activity != "Editing" || row.tokens != 120 {
		t.Errorf("row a after update = %+v", row)
	}
	p.update("c", "task C", "Reading", 0, nil, now)
	if got := p.active(); got != 3 || p.order[2] != "c" {
		t.Fatalf("late progress: active=%d order=%v", got, p.order)
	}
	p.remove("a")
	if got := p.active(); got != 2 || p.order[0] != "b" || p.order[1] != "c" {
		t.Fatalf("after remove: active=%d order=%v", got, p.order)
	}
	p.remove("zzz")
	if got := p.active(); got != 2 {
		t.Errorf("absent remove changed active = %d", got)
	}
}

func TestSubagentPanelEmptyAndTruncatedView(t *testing.T) {
	var p subagentPanel
	if got := p.view(DefaultTheme(), 80, time.Now()); got != "" {
		t.Errorf("empty panel view = %q", got)
	}
	p.add("a", strings.Repeat("very long description ", 10), time.Now())
	if got := p.view(DefaultTheme(), 0, time.Now()); got != "" {
		t.Errorf("zero-width view = %q", got)
	}
	p.update("a", "", "Searching", 42, nil, time.Now())
	for _, line := range strings.Split(p.view(DefaultTheme(), 30, time.Now()), "\n") {
		if w := ui.Width(line); w > 30 {
			t.Errorf("line width = %d, want <= 30: %q", w, line)
		}
	}
}

func TestSubagentPanelViewLines(t *testing.T) {
	now := time.Now()
	var p subagentPanel
	p.add("a", "build parser", now)
	p.update("a", "build parser", "Editing", 1200, nil, now)
	p.add("b", "", now)
	p.update("b", "", "Running bash", 0, nil, now)
	view := p.view(DefaultTheme(), 200, now.Add(65*time.Second))
	lines := strings.Split(view, "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], "build parser") ||
		!strings.Contains(lines[0], "Editing") || !strings.Contains(lines[0], "1m 5s") ||
		!strings.Contains(lines[0], "1,200 tok") || !strings.Contains(lines[1], "Running bash") {
		t.Fatalf("view = %q", view)
	}
	if strings.Contains(lines[1], " · Thinking") || strings.Contains(lines[1], "tok") {
		t.Errorf("blank/zero-token row = %q", lines[1])
	}
}

func TestSubagentPanelSelection(t *testing.T) {
	var p subagentPanel
	for _, id := range []string{"a", "b", "c"} {
		p.add(id, id, time.Now())
	}
	if p.hasSelection() {
		t.Fatal("fresh panel has selection")
	}
	p.selectDown()
	p.selectDown()
	p.selectDown()
	p.selectDown()
	if p.selected != 2 {
		t.Errorf("selected after clamp down = %d", p.selected)
	}
	p.selectUp()
	p.selectUp()
	p.selectUp()
	if p.selected != 0 {
		t.Errorf("selected after clamp up = %d", p.selected)
	}
	p.clearSelection()
	p.selectUp()
	if !p.hasSelection() || p.selected != 2 {
		t.Errorf("first up from none: selected=%d hasSelection=%v", p.selected, p.hasSelection())
	}
}

func inspectorBlocks() []agentcore.SubAgentBlock {
	return []agentcore.SubAgentBlock{
		{Seq: 1, Kind: agentcore.SubAgentBlockUser, Tokens: 3, Done: true},
		{Seq: 2, Kind: agentcore.SubAgentBlockThinking, Tokens: 17},
		{Seq: 3, Kind: agentcore.SubAgentBlockToolCall, ToolName: "read", ToolCallID: "call-1", Done: true},
		{Seq: 4, Kind: agentcore.SubAgentBlockToolResult, ToolName: "read", ToolCallID: "call-1", Tokens: 9, Done: true},
	}
}

func TestSubagentPanelExpandShowsOnlyMetadata(t *testing.T) {
	now := time.Now()
	var p subagentPanel
	p.add("a", "task A", now)
	p.add("b", "task B", now)
	p.update("b", "", "Thinking", 120, inspectorBlocks(), now)
	p.selectDown()
	p.selectDown()
	p.toggleExpand()
	if id := p.expandedID(); id != "b" {
		t.Fatalf("expandedID = %q", id)
	}
	const width = 80
	view := p.view(DefaultTheme(), width, now)
	lines := strings.Split(view, "\n")
	if len(lines) != 6 || p.lineCount(width) != len(lines) {
		t.Fatalf("expanded lines=%d lineCount=%d:\n%s", len(lines), p.lineCount(width), view)
	}
	for _, want := range []string{"001 user · 3 tok", "002 thinking … · 17 tok", "003 tool read", "004 result read · 9 tok"} {
		if !strings.Contains(view, want) {
			t.Errorf("expanded view missing %q:\n%s", want, view)
		}
	}
	// The panel has no output accumulator: tool-update bodies cannot leak here.
	if strings.Contains(view, "call-1") {
		t.Errorf("expanded view should omit internal tool call ids: %s", view)
	}
	p.toggleExpand()
	if got := p.lineCount(width); got != 2 {
		t.Errorf("lineCount after collapse = %d", got)
	}
}

func TestSubagentPanelExpandCapsMetadataWithoutWrapping(t *testing.T) {
	now := time.Now()
	var p subagentPanel
	p.add("a", "task A", now)
	blocks := make([]agentcore.SubAgentBlock, 40)
	for i := range blocks {
		blocks[i] = agentcore.SubAgentBlock{Seq: i + 1, Kind: agentcore.SubAgentBlockThinking, Tokens: i + 1, Done: true}
	}
	p.update("a", "", "Thinking", 500, blocks, now)
	p.selectDown()
	p.toggleExpand()
	const width = 40
	lines := strings.Split(p.view(DefaultTheme(), width, now), "\n")
	if len(lines) != 1+maxExpandedLines || p.lineCount(width) != len(lines) {
		t.Fatalf("expanded lines=%d lineCount=%d", len(lines), p.lineCount(width))
	}
	if !strings.Contains(lines[1], "29 earlier blocks") {
		t.Errorf("omission marker = %q", lines[1])
	}
	for _, line := range lines {
		if w := ui.Width(line); w > width {
			t.Errorf("line width = %d: %q", w, line)
		}
	}
	// A complete snapshot replaces rather than appends to the old chain.
	p.update("a", "", "Thinking", 20, inspectorBlocks(), now)
	if got := len(p.byID["a"].blocks); got != 4 {
		t.Errorf("replacement snapshot left %d blocks", got)
	}
}

func TestSubagentPanelMouseSelectionAndHitMap(t *testing.T) {
	var p subagentPanel
	p.add("a", "A", time.Now())
	p.add("b", "B", time.Now())
	p.update("a", "", "Thinking", 10, inspectorBlocks(), time.Now())
	if id, ok := p.statusRowAt(1, 80); !ok || id != "b" {
		t.Fatalf("collapsed row 1 = %q, %v", id, ok)
	}
	if !p.toggleID("a") || p.expandedID() != "a" {
		t.Fatal("click did not expand a")
	}
	if id, ok := p.statusRowAt(1+len(p.expandedLines(p.byID["a"], 80)), 80); !ok || id != "b" {
		t.Fatalf("expanded row map did not reach b: %q, %v", id, ok)
	}
	if id, ok := p.statusRowAt(2, 80); !ok || id != "a" {
		t.Fatalf("metadata row map = %q, %v", id, ok)
	}
	if !p.toggleID("b") || p.expandedID() != "b" || p.selected != 1 {
		t.Fatal("clicking b should move selection and expansion")
	}
	p.toggleID("b")
	if p.expandedID() != "" {
		t.Fatal("second click did not collapse")
	}
}

func TestSubagentPanelRemoveAndRetire(t *testing.T) {
	now := time.Now()
	var p subagentPanel
	p.add("a", "A", now)
	p.add("b", "B", now)
	p.selectDown()
	p.selectDown()
	p.remove("b")
	if !p.hasSelection() || p.selected != 0 {
		t.Errorf("selection after remove = %d, %v", p.selected, p.hasSelection())
	}
	p.remove("a")
	if p.hasSelection() || p.lineCount(80) != 0 {
		t.Error("last remove did not clear selection/height")
	}
	p.retire("ghost")
	p.update("ghost", "G", "Thinking", 0, nil, now)
	if p.active() != 0 {
		t.Error("retired ghost resurrected")
	}
	p.add("a", "A", now)
	p.retire("a")
	p.update("a", "A", "Thinking", 0, nil, now)
	if p.active() != 0 {
		t.Error("late progress resurrected retired row")
	}
	p.add("a", "A", now)
	if p.active() != 1 {
		t.Error("explicit add did not revive id")
	}
}

func TestFormatSubAgentBlockUsesOneBasedSequence(t *testing.T) {
	got := formatSubAgentBlock(agentcore.SubAgentBlock{Seq: 1, Kind: agentcore.SubAgentBlockToolCall, ToolName: "bash", Done: true})
	if got != "001 tool bash" {
		t.Fatalf("format = %q", got)
	}
	for i := 1; i <= 3; i++ {
		if got := formatSubAgentBlock(agentcore.SubAgentBlock{Seq: i, Kind: agentcore.SubAgentBlockText, Done: true}); !strings.HasPrefix(got, fmt.Sprintf("%03d", i)) {
			t.Errorf("sequence %d rendered %q", i, got)
		}
	}
}
