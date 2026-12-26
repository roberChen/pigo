package tui

import (
	"strings"
	"testing"
)

// This file covers the unbounded/interrupted tool-card contract: interruption
// and the settled-body regression here, with the row-source, unbounded field
// and budget assertions pinned in rowsource_test.go and inspection tests.

func TestToolCardInterruptedUsesPlainBodyAndNoFalseSuccess(t *testing.T) {
	previous := markdownStyled
	markdownStyled = func() bool { return true }
	t.Cleanup(func() { markdownStyled = previous })

	card := newToolCard("interrupted-task", "task", map[string]any{
		"description": "interrupted dispatch",
		"prompt":      "inspect the pending call",
	})
	card.state = cardInterrupted
	card.complete(cardInterrupted, parseToolResult("## Partial report\n- **unfinished**"), "")

	if card.markdownBody() {
		t.Fatal("an interrupted body must render as plain text")
	}
	if got := card.statusIcon(); got != "⊘" {
		t.Errorf("interrupted icon = %q, want ⊘", got)
	}
	if got := card.styledIcon(DefaultTheme()); got != DefaultTheme().Warn.Render("⊘") {
		t.Errorf("interrupted icon style = %q, want warning style", got)
	}
	plain := stripANSI(card.render(DefaultTheme(), 80))
	for _, want := range []string{"⊘", "## Partial report", "- **unfinished**", "prompt: inspect the pending call"} {
		if !strings.Contains(plain, want) {
			t.Errorf("interrupted card missing %q:\n%s", want, plain)
		}
	}
	if strings.Contains(plain, "✓") || strings.Contains(plain, "• unfinished") {
		t.Errorf("interrupted card looked successful or rendered Markdown:\n%s", plain)
	}
}

func TestToolCardInterruptedCompactionIsPlain(t *testing.T) {
	card := newCompactionCard("interrupted-compaction", "10 → 2 tokens", "## Goal\n- unfinished", false)
	card.state = cardInterrupted
	if card.markdownBody() {
		t.Fatal("cardInterrupted must precede the compaction Markdown rule")
	}
	plain := stripANSI(card.render(DefaultTheme(), 70))
	for _, want := range []string{"## Goal", "- unfinished"} {
		if !strings.Contains(plain, want) {
			t.Errorf("plain interrupted compaction missing %q:\n%s", want, plain)
		}
	}
}

func TestToolCardInterruptedRawArgsRemainComplete(t *testing.T) {
	raw := "raw-line-000\n" + strings.Repeat("raw payload line\n", cardExpandedLines+20) + "raw-tail\n"
	card := toolCard{
		name:    "task",
		rawArgs: raw,
		state:   cardInterrupted,
		response: parseToolResult(
			"partial result",
		),
	}
	rows := card.taskDispatchLines(100)
	if rows[0].kind != lineDim || rows[0].text != "args (unparsed)" {
		t.Fatalf("unparsed heading = %+v, want lineDim", rows[0])
	}
	for i, row := range rows[1:] {
		if row.kind != lineBad {
			t.Fatalf("unparsed row %d kind = %v, want lineBad", i, row.kind)
		}
	}
	plain := stripANSI(card.render(DefaultTheme(), 104))
	for _, want := range []string{"args (unparsed)", "raw-line-000", "raw-tail", "partial result"} {
		if !strings.Contains(plain, want) {
			t.Errorf("interrupted unparsed card missing %q", want)
		}
	}
	if strings.Contains(plain, "more lines") || strings.Contains(plain, "more args") {
		t.Errorf("interrupted dispatch truncated raw arguments:\n%s", plain)
	}
}

func TestTaskCardSettledBodyRemainsVerbatimResult(t *testing.T) {
	result := "## Findings\n\n  indented Markdown detail\n- **complete**\n"
	card := newToolCard("settled-task", "task", map[string]any{"prompt": "audit"})
	if !card.markdownBody() {
		t.Fatal("running task must still select Markdown before applyToolEnd sets its state")
	}
	card.completeText(cardSuccess, result, "")
	if card.body != result {
		t.Errorf("settled task body = %q, want exact result %q", card.body, result)
	}
	if !card.markdownBody() {
		t.Fatal("successful task must retain Markdown rendering")
	}

	// Mirror applyToolEnd/replay's ordering explicitly: markdownBody is queried
	// while running, then completeText changes the state and stores the source.
	m := newModel(t, testOptions{})
	next, _ := m.Update(toolStartMsg{id: "settled-through-model", name: "task", input: map[string]any{"prompt": "audit"}})
	m = next.(Model)
	next, _ = m.Update(toolEndMsg{id: "settled-through-model", ok: true, result: result})
	m = next.(Model)
	settled := m.toolCards["settled-through-model"]
	if settled == nil {
		t.Fatal("model did not create settled task card")
	}
	if settled.body != result {
		t.Errorf("applyToolEnd body = %q, want exact result %q", settled.body, result)
	}
	if !settled.markdownBody() {
		t.Error("applyToolEnd turned a successful task body into plain text")
	}
}

func TestToolCardFailedTaskStillUsesPlainError(t *testing.T) {
	card := newToolCard("failed-task", "task", map[string]any{"description": "failure"})
	result := "sub-agent failed: provider unavailable"
	card.completeText(cardWarn, result, "")
	if card.markdownBody() {
		t.Fatal("warning-state task must keep its plain error rendering")
	}
	if card.body != result {
		t.Errorf("failed task body = %q, want %q", card.body, result)
	}
	plain := stripANSI(card.render(DefaultTheme(), 80))
	if !strings.Contains(plain, result) || !strings.Contains(plain, "description: failure") {
		t.Errorf("failed task lost error or dispatch:\n%s", plain)
	}
}
