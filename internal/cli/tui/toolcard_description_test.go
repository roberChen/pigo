// Tests for the UI contract that goes with the shared call description: the card
// leads with the call's intent and puts the real arguments underneath, and a
// sub-agent's report is laid out as the Markdown the child wrote.
package tui

import (
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
)

// TestToolCardHeaderLeadsWithDescription verifies the header shows what the call
// was for, with the tool name: a reader scanning a transcript asks why something
// ran, and a bare path or command does not answer that.
func TestToolCardHeaderLeadsWithDescription(t *testing.T) {
	card := newToolCard("c1", "read", map[string]any{
		"description": "check the retry tests",
		"path":        "internal/retry_test.go",
	})
	rows := cardBody(cardRender(card))
	head, ok := headerRow(rows)
	if !ok {
		t.Fatalf("card rendered no header row: %v", rows)
	}
	if !strings.Contains(head, "read") {
		t.Errorf("header lost the tool name: %q", head)
	}
	if !strings.Contains(head, "check the retry tests") {
		t.Errorf("header should lead with the call description: %q", head)
	}
}

// TestToolCardBodyShowsRealArguments verifies the description does not swallow the
// arguments: the intent leads, the call's actual inputs follow beneath it, so the
// card is both scannable and auditable.
func TestToolCardBodyShowsRealArguments(t *testing.T) {
	card := newToolCard("c1", "read", map[string]any{
		"description": "check the retry tests",
		"path":        "internal/retry_test.go",
	})
	rows := cardBody(cardRender(card))
	joined := strings.Join(rows, "\n")
	if !strings.Contains(joined, "internal/retry_test.go") {
		t.Errorf("the path argument is not shown:\n%s", joined)
	}
	// The description belongs to the header; repeating it as a body argument makes
	// the card say the same thing twice.
	if strings.Count(joined, "check the retry tests") != 1 {
		t.Errorf("description repeated in the body:\n%s", joined)
	}
}

// TestToolCardHeaderDescriptionWorksForEveryTool verifies the lead is not
// tool-specific: an MCP tool and a tool the card has no case for both show their
// description, which is what makes the contract usable for tools added later.
func TestToolCardHeaderDescriptionWorksForEveryTool(t *testing.T) {
	cases := []struct {
		name string
		tool string
		args map[string]any
	}{
		{"builtin", "grep", map[string]any{"description": "find the timeout constant", "pattern": "TimeoutMs"}},
		{"mcp", "mcp__server__query", map[string]any{"description": "look up the order", "id": "42"}},
		{"unknown", "some_future_tool", map[string]any{"description": "do the new thing", "alpha": "a"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			card := newToolCard("c1", tc.tool, tc.args)
			rows := cardBody(cardRender(card))
			head, ok := headerRow(rows)
			if !ok || !strings.Contains(head, tc.args["description"].(string)) {
				t.Errorf("header does not lead with the description: %v", rows)
			}
		})
	}
}

// TestToolCardFallsBackWithoutDescription verifies an old transcript (or a
// hand-built card) still renders: without a description the header shows the
// salient argument, which is the behavior the contract replaced.
func TestToolCardFallsBackWithoutDescription(t *testing.T) {
	card := newToolCard("c1", "read", map[string]any{"path": "internal/x.go"})
	rows := cardBody(cardRender(card))
	head, ok := headerRow(rows)
	if !ok || !strings.Contains(head, "internal/x.go") {
		t.Errorf("header should fall back to the salient argument: %v", rows)
	}
}

// TestToolCardTaskReportIsMarkdown verifies a sub-agent's report is laid out as
// Markdown rather than shown as its source: the child writes its final message in
// Markdown, and the markers used to reach the screen literally.
func TestToolCardTaskReportIsMarkdown(t *testing.T) {
	previous := markdownStyled
	markdownStyled = func() bool { return true }
	t.Cleanup(func() { markdownStyled = previous })

	report := "## Findings\n\n- **first** issue\n- second issue\n"
	card := newToolCard("c1", "task", map[string]any{"description": "audit the parser"})
	card.completeText(cardSuccess, report, "")

	out := card.render(DefaultTheme(), 64)
	plain := stripANSI(out)

	if strings.Contains(plain, "**first**") || strings.Contains(plain, "- **first**") {
		t.Errorf("Markdown markers reached the screen literally:\n%s", plain)
	}
	if !strings.Contains(plain, "• first issue") {
		t.Errorf("the list was not laid out with bullets:\n%s", plain)
	}
	if !strings.Contains(plain, "Findings") {
		t.Errorf("the heading text was lost:\n%s", plain)
	}
	if !strings.Contains(out, "\x1b[") {
		t.Error("Markdown styling produced no escape sequences")
	}
}

// TestToolCardPlainToolsStayPlain verifies the Markdown path is limited to bodies
// that are authored Markdown. Command output must keep its exact bytes — "##" in a
// shell log is a comment, not a heading, and a diff must not be reflowed.
func TestToolCardPlainToolsStayPlain(t *testing.T) {
	previous := markdownStyled
	markdownStyled = func() bool { return true }
	t.Cleanup(func() { markdownStyled = previous })

	for _, tool := range []string{"bash", "read", "edit"} {
		t.Run(tool, func(t *testing.T) {
			card := newToolCard("c1", tool, map[string]any{"description": "run it", "command": "cat notes.md", "path": "notes.md"})
			card.complete(cardSuccess, parseToolResult("## not a heading\n- not a list"), "")
			plain := stripANSI(card.render(DefaultTheme(), 64))
			if !strings.Contains(plain, "## not a heading") {
				t.Errorf("%s output was rewritten as Markdown:\n%s", tool, plain)
			}
		})
	}
}

// TestToolCardFailedTaskReportStaysPlainError verifies a failed delegation is drawn
// as an error, not as prose: its body is the failure message and its job is to be
// read in the warn color.
func TestToolCardFailedTaskReportStaysPlainError(t *testing.T) {
	previous := markdownStyled
	markdownStyled = func() bool { return true }
	t.Cleanup(func() { markdownStyled = previous })

	card := newToolCard("c1", "task", map[string]any{"description": "audit the parser"})
	card.completeText(cardWarn, "sub-agent task failed (error): provider rejected the request", "")
	plain := stripANSI(card.render(DefaultTheme(), 64))
	if !strings.Contains(plain, "provider rejected the request") {
		t.Errorf("failure message lost:\n%s", plain)
	}
}

// TestTaskCardMarkdownSourceReconstructsFromNodes verifies a card built without the
// verbatim body (a replay path, a fixture) still renders: the parsed nodes invert
// parseToolResult exactly, so the Markdown renderer has source to lay out.
func TestTaskCardMarkdownSourceReconstructsFromNodes(t *testing.T) {
	card := newToolCard("c1", "task", map[string]any{"description": "audit the parser"})
	card.complete(cardSuccess, parseToolResult("## Findings\n- one\n- two"), "")
	if got := card.markdownSource(); !strings.Contains(got, "## Findings") {
		t.Errorf("markdownSource = %q, want the result text reconstructed", got)
	}
}

// TestSubAgentToolBlockLeadsWithDescription pins the inspector's tool row: the
// description, then the token cost, with no body preview — the output belongs to
// the child.
func TestSubAgentToolBlockLeadsWithDescription(t *testing.T) {
	block := agentcore.SubAgentBlock{
		Seq: 7, Kind: agentcore.SubAgentBlockToolCall, ToolName: "grep",
		Detail: "find the timeout constant", Result: "TimeoutMs = 120000", Tokens: 42, Done: true,
	}
	got := formatSubAgentBlock(block)
	if !strings.Contains(got, "find the timeout constant") {
		t.Errorf("tool row lost its description: %q", got)
	}
	if !strings.Contains(got, "42 tok") {
		t.Errorf("tool row lost its cost: %q", got)
	}
	if strings.Contains(got, "TimeoutMs = 120000") {
		t.Errorf("tool row should not repeat the child's output: %q", got)
	}
}

// TestSubAgentTextAndThinkingShowDescription pins the overview contract: a
// text or reasoning block shows its bounded description and its actual token
// count. Full bodies are never placed in SubAgentBlock.Detail.
func TestSubAgentTextAndThinkingShowDescription(t *testing.T) {
	for _, kind := range []string{agentcore.SubAgentBlockText, agentcore.SubAgentBlockThinking} {
		block := agentcore.SubAgentBlock{Seq: 3, Kind: kind, Detail: "the opening words of a long answer", Tokens: 128, Done: true}
		got := formatSubAgentBlock(block)
		if !strings.Contains(got, "opening words") {
			t.Errorf("%s row lost its description: %q", kind, got)
		}
		if !strings.Contains(got, "128 tok") {
			t.Errorf("%s row lost its cost: %q", kind, got)
		}
	}
}

// headerRow returns a rendered card's header row: the first row that is not part of
// the rounded border. cardBody keeps the top and bottom rules, so index 0 is never
// the header.
func headerRow(rows []string) (string, bool) {
	for _, row := range rows {
		if strings.ContainsAny(row, "╭╰╮╯") {
			continue
		}
		return row, true
	}
	return "", false
}
