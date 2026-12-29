package tui

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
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

// inspectorBlocks is representative metadata for status latest-detail tests and
// for D2's full-transcript work. It is not rendered as inline expansion in D1.
func inspectorBlocks() []agentcore.SubAgentBlock {
	return []agentcore.SubAgentBlock{
		{Seq: 1, Kind: agentcore.SubAgentBlockUser, Detail: "fix the parser", Tokens: 3, Done: true},
		{Seq: 2, Kind: agentcore.SubAgentBlockThinking, Detail: "the tokenizer drops EOF", Tokens: 17},
		{Seq: 3, Kind: agentcore.SubAgentBlockText, Detail: "I'll update the lexer.", Tokens: 6, Done: true},
		{Seq: 4, Kind: agentcore.SubAgentBlockToolCall, ToolName: "edit", ToolCallID: "call-1", Detail: "internal/parse.go", Result: "applied 2 hunks", Tokens: 9, Done: true},
	}
}

func TestSubagentPanelRowShowsLatestDetail(t *testing.T) {
	now := time.Now()
	var p subagentPanel
	p.add("a", "refactor lexer", now)
	p.update("a", "refactor lexer", "Editing", 900, inspectorBlocks(), now)
	if got := p.byID["a"].statusActivity(); got != "Editing internal/parse.go" {
		t.Fatalf("status activity = %q", got)
	}
	var q subagentPanel
	q.add("b", "analyze", now)
	q.update("b", "analyze", "Thinking", 40, []agentcore.SubAgentBlock{
		{Seq: 1, Kind: agentcore.SubAgentBlockUser, Detail: "analyze", Done: true},
		{Seq: 2, Kind: agentcore.SubAgentBlockThinking, Detail: "checking the call sites"},
	}, now)
	if got := q.byID["b"].statusActivity(); got != "Thinking checking the call sites" {
		t.Fatalf("thinking activity = %q", got)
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
	if p.hasSelection() || p.active() != 0 {
		t.Error("last remove did not clear selection/rows")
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

func TestSubagentPanelMigrationPreservesOrderAndSelection(t *testing.T) {
	now := time.Now()
	var p subagentPanel
	p.add("call-a", "A", now)
	p.add("call-b", "B", now)
	p.selectDown()
	p.selectDown()
	start := p.byID["call-b"].start
	migrated, retired := p.migrateID("call-b", "job-b", now.Add(time.Second))
	if !migrated || retired || p.order[1] != "job-b" || p.selected != 1 {
		t.Fatalf("migration order=%v selected=%d migrated=%v retired=%v", p.order, p.selected, migrated, retired)
	}
	row := p.byID["job-b"]
	if row == nil || !row.start.Equal(start) || row.desc != "B" || !row.provisionalUntil.Equal(now.Add(time.Second+startupGrace)) {
		t.Fatalf("migrated row = %+v", row)
	}
	if _, ok := p.retired["call-b"]; !ok {
		t.Fatal("old launching call id was not tombstoned")
	}
}

func TestFormatSubAgentBlockDetailAndOutcome(t *testing.T) {
	cases := []struct {
		name  string
		block agentcore.SubAgentBlock
		want  string
	}{
		{"running call", agentcore.SubAgentBlock{Seq: 1, Kind: agentcore.SubAgentBlockToolCall, ToolName: "bash", Detail: "run the test suite"}, "001 tool bash  run the test suite …"},
		{"finished call", agentcore.SubAgentBlock{Seq: 2, Kind: agentcore.SubAgentBlockToolCall, ToolName: "read", Detail: "check the parser", Result: "package tui", Tokens: 9, Done: true}, "002 tool read  check the parser · 9 tok"},
		{"failed call", agentcore.SubAgentBlock{Seq: 3, Kind: agentcore.SubAgentBlockToolCall, ToolName: "bash", Detail: "build the project", Result: "error: exit status 1", Failed: true, Done: true}, "003 tool bash  build the project  ✗ error: exit status 1"},
		{"text overview", agentcore.SubAgentBlock{Seq: 4, Kind: agentcore.SubAgentBlockText, Detail: "the opening words", Tokens: 12, Done: true}, "004 text  the opening words · 12 tok"},
		{"thinking overview", agentcore.SubAgentBlock{Seq: 5, Kind: agentcore.SubAgentBlockThinking, Detail: "pondering", Tokens: 7}, "005 thinking  pondering … · 7 tok"},
	}
	for _, tc := range cases {
		if got := formatSubAgentBlock(tc.block); got != tc.want {
			t.Errorf("%s: format = %q, want %q", tc.name, got, tc.want)
		}
	}
	for i := 1; i <= 3; i++ {
		got := formatSubAgentBlock(agentcore.SubAgentBlock{Seq: i, Kind: agentcore.SubAgentBlockText, Done: true})
		if !strings.HasPrefix(got, fmt.Sprintf("%03d text", i)) {
			t.Errorf("sequence %d rendered %q", i, got)
		}
	}
}
