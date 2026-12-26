package tui

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/cli/ui"
)

func TestTaskDispatchFullParametersAndOrder(t *testing.T) {
	input := map[string]any{
		"mode":           "sync",
		"prompt":         "inspect authentication",
		"description":    "audit the authentication flow",
		"agent":          "explore",
		"model":          "test-model",
		"provider":       "test-provider",
		"thinking_level": "high",
		"isolation":      true,
		"timeout":        float64(120000),
		"context_window": float64(64000),
		"session_id":     "child-session",
		"tools":          []any{"read", "grep", "find"},
		"system_prompt":  "remain read-only",
		"zeta":           "last unknown",
		"alpha":          map[string]any{"enabled": true},
		"empty":          "",
	}
	card := newToolCard("dispatch-all", "task", input)
	if !card.isTaskDispatch() {
		t.Fatal("literal task tool was not recognized as a dispatch")
	}

	want := []string{
		"  mode: sync",
		"  prompt: inspect authentication",
		"  description: audit the authentication flow",
		"  agent: explore",
		"  model: test-model",
		"  provider: test-provider",
		"  thinking_level: high",
		"  isolation: true",
		"  timeout: 120000",
		"  context_window: 64000",
		"  session_id: child-session",
		`  tools: ["read","grep","find"]`,
		"  system_prompt: remain read-only",
		`  alpha: {"enabled":true}`,
		"  empty: ",
		"  zeta: last unknown",
	}
	dispatchRows := card.taskDispatchLines(120)
	got := cardLineTexts(dispatchRows)
	assertTaskDispatchRows(t, got, want)
	for _, row := range dispatchRows {
		if row.kind != lineDim {
			t.Errorf("dispatch row %q has kind %v, want lineDim", row.text, row.kind)
		}
	}

	// The description remains complete in the dispatch even though the header
	// summarizes it, and an empty but present argument is not mistaken for absent.
	plain := stripANSI(card.render(DefaultTheme(), 124))
	if !strings.Contains(plain, "task(audit the authentication flow)") {
		t.Errorf("header lost its description:\n%s", plain)
	}
	if !strings.Contains(plain, "description: audit the authentication flow") {
		t.Errorf("dispatch omitted its full description:\n%s", plain)
	}
}

func TestTaskDispatchOmitsOnlyAbsentOptionalKeys(t *testing.T) {
	card := newToolCard("dispatch-minimal", "task", map[string]any{
		"prompt":       "",
		"tools":        nil,
		"experimental": false,
	})
	got := cardLineTexts(card.taskDispatchLines(80))
	want := []string{
		"  prompt: ",
		"  tools: null",
		"  experimental: false",
	}
	assertTaskDispatchRows(t, got, want)
	joined := strings.Join(got, "\n")
	for _, absent := range []string{"mode:", "description:", "agent:", "model:", "provider:", "thinking_level:", "isolation:", "timeout:", "context_window:", "session_id:", "system_prompt:"} {
		if strings.Contains(joined, absent) {
			t.Errorf("absent optional key %q was synthesized:\n%s", absent, joined)
		}
	}
}

func TestTaskDispatchMultilinePreservesContentAndIndent(t *testing.T) {
	prompt := "  开头保持缩进\n\n第二行是中文内容\n" + strings.Repeat("界", 37) + "尾\n\n"
	systemPrompt := "  read only\n\n  do not edit\n"
	card := newToolCard("dispatch-multiline", "task", map[string]any{
		"prompt":        prompt,
		"system_prompt": systemPrompt,
		"unknown_text":  "first\n  second\n",
	})

	for _, width := range []int{20, 48} {
		t.Run(fmt.Sprintf("inner-%d", width), func(t *testing.T) {
			got := card.taskDispatchLines(width)
			for _, row := range got {
				if uiWidth(row.text) > width {
					t.Errorf("row exceeds inner width %d (%d columns): %q", width, uiWidth(row.text), row.text)
				}
			}

			promptAt := indexTaskDispatchRow(got, "  prompt:")
			if promptAt < 0 {
				t.Fatalf("prompt heading missing: %v", cardLineTexts(got))
			}
			var promptRows []string
			for _, row := range got[promptAt+1:] {
				if !strings.HasPrefix(row.text, "    ") {
					break
				}
				promptRows = append(promptRows, strings.TrimPrefix(row.text, "    "))
			}
			// Unwrap only soft breaks; the explicit source rows retain their
			// original indentation and interior blank line.
			wantPromptRows := strings.Split(strings.TrimRight(WrapToWidth("  开头保持缩进", width-4)+"\n\n"+WrapToWidth("第二行是中文内容", width-4)+"\n"+WrapToWidth(strings.Repeat("界", 37)+"尾", width-4), "\n"), "\n")
			if fmt.Sprintf("%q", promptRows) != fmt.Sprintf("%q", wantPromptRows) {
				t.Errorf("prompt rows = %q, want %q", promptRows, wantPromptRows)
			}
			if !containsTaskDispatchSequence(got, []string{
				"  system_prompt:",
				"      read only",
				"    ",
				"      do not edit",
			}) {
				t.Errorf("system_prompt lost indentation or blank line:\n%s", strings.Join(cardLineTexts(got), "\n"))
			}
			if !containsTaskDispatchSequence(got, []string{
				"  unknown_text:",
				"    first",
				"      second",
			}) {
				t.Errorf("multiline unknown key did not use multiline formatting:\n%s", strings.Join(cardLineTexts(got), "\n"))
			}
			if got[len(got)-1].text != "      second" {
				t.Errorf("terminal newlines should be removed, last row = %q", got[len(got)-1].text)
			}
		})
	}
}

func TestTaskDispatchSingleLineWrapsWithoutTruncation(t *testing.T) {
	tail := "完整TAIL"
	value := strings.Repeat("long value ", 20) + tail
	card := newToolCard("dispatch-wrap", "task", map[string]any{"prompt": value})
	rows := card.taskDispatchLines(32)
	const prefix = "  prompt: "
	var joined string
	for i, row := range rows {
		if uiWidth(row.text) > 32 {
			t.Errorf("wrapped row exceeds width: %q", row.text)
		}
		wantPrefix := strings.Repeat(" ", uiWidth(prefix))
		if i == 0 {
			wantPrefix = prefix
		}
		if !strings.HasPrefix(row.text, wantPrefix) {
			t.Fatalf("wrapped row lost its inline/continuation prefix: %q", row.text)
		}
		joined += strings.TrimPrefix(row.text, wantPrefix)
	}
	if joined != value {
		t.Errorf("wrapped prompt changed content:\n got %q\nwant %q", joined, value)
	}
	if !strings.Contains(joined, tail) {
		t.Errorf("wrapped prompt lost its tail: %q", joined)
	}
}

func TestTaskDispatchRawArgsAreCompleteAndStyled(t *testing.T) {
	var raw strings.Builder
	for i := 0; i < cardExpandedLines+25; i++ {
		fmt.Fprintf(&raw, "bad-%03d: {\"prompt\":\n", i)
	}
	// ToolStart/replay decoding applies its own historical rawArgs byte cap;
	// retain the full payload directly here to exercise the dispatch row rule.
	card := &toolCard{id: "dispatch-raw", name: "task", rawArgs: raw.String(), state: cardRunning}
	rows := card.taskDispatchLines(120)
	if len(rows) != cardExpandedLines+26 { // title plus every raw source row
		t.Fatalf("raw dispatch rows = %d, want %d", len(rows), cardExpandedLines+26)
	}
	if rows[0].text != "args (unparsed)" || rows[0].kind != lineDim {
		t.Errorf("raw title = %+v, want lineDim args (unparsed)", rows[0])
	}
	for i, row := range rows[1:] {
		want := fmt.Sprintf("  bad-%03d: {\"prompt\":", i)
		if row.text != want || row.kind != lineBad {
			t.Fatalf("raw row %d = %+v, want %q with lineBad", i, row, want)
		}
	}
	for _, expanded := range []bool{false, true} {
		card.expanded = expanded
		plain := stripANSI(card.render(DefaultTheme(), 124))
		if !strings.Contains(plain, fmt.Sprintf("bad-%03d", cardExpandedLines+24)) {
			t.Errorf("expanded=%v raw payload was truncated:\n%s", expanded, plain)
		}
		if strings.Contains(plain, "more lines") || strings.Contains(plain, "more args") {
			t.Errorf("expanded=%v raw payload emitted an elision hint:\n%s", expanded, plain)
		}
	}
}

func TestTaskDispatchCollapsedAndExpandedShowSameCompleteArguments(t *testing.T) {
	card := newToolCard("dispatch-budget", "task", map[string]any{
		"prompt":    "complete prompt\nwith every line",
		"agent":     "explore",
		"unknown_a": strings.Repeat("x", 300),
		"unknown_b": true,
	})
	card.completeText(cardSuccess, "report", "")
	collapsed := cardLineTexts(card.taskDispatchLines(54))
	card.expanded = true
	expanded := cardLineTexts(card.taskDispatchLines(54))
	assertTaskDispatchRows(t, expanded, collapsed)

	plain := stripANSI(card.render(DefaultTheme(), 58))
	if !strings.Contains(plain, "with every line") || !strings.Contains(plain, strings.Repeat("x", 40)) {
		t.Errorf("expanded card lost dispatch content:\n%s", plain)
	}
	if strings.Contains(plain, "more args") || strings.Contains(plain, "more argument lines") {
		t.Errorf("dispatch used an ordinary argument budget:\n%s", plain)
	}
}

func TestTaskDispatchMarkdownReportKeepsTenAndFortyLineBudgets(t *testing.T) {
	var report strings.Builder
	for i := 0; i < cardTaskExpanded+20; i++ {
		fmt.Fprintf(&report, "report-line-%03d\n", i)
	}
	card := newToolCard("dispatch-report", "task", map[string]any{
		"description": "budget regression",
		"prompt":      "return every report line",
	})
	card.completeText(cardSuccess, report.String(), "")

	// Disable Markdown styling so one source paragraph is exactly one rendered
	// row; this tests the card's row budget rather than glamour's layout.
	previous := markdownStyled
	markdownStyled = func() bool { return false }
	t.Cleanup(func() { markdownStyled = previous })

	collapsed := stripANSI(card.render(DefaultTheme(), 100))
	if !strings.Contains(collapsed, "prompt: return every report line") {
		t.Errorf("Markdown branch skipped dispatch:\n%s", collapsed)
	}
	if !strings.Contains(collapsed, "report-line-000") || !strings.Contains(collapsed, "report-line-009") {
		t.Errorf("collapsed report lost its ten-row head:\n%s", collapsed)
	}
	if strings.Contains(collapsed, "report-line-010") || !strings.Contains(collapsed, "more lines") {
		t.Errorf("collapsed report did not retain its ten-row cap:\n%s", collapsed)
	}

	card.expanded = true
	expanded := stripANSI(card.render(DefaultTheme(), 100))
	for _, want := range []string{"report-line-000", "report-line-039", "lines omitted"} {
		if !strings.Contains(expanded, want) {
			t.Errorf("expanded report missing %q:\n%s", want, expanded)
		}
	}
	if strings.Contains(expanded, "report-line-040") || strings.Contains(expanded, "report-line-059") {
		t.Errorf("expanded report exceeded its forty-row cap:\n%s", expanded)
	}
	// The dispatch itself is independent of both report budgets.
	if !strings.Contains(expanded, "description: budget regression") || !strings.Contains(expanded, "prompt: return every report line") {
		t.Errorf("expanded report displaced dispatch parameters:\n%s", expanded)
	}
}

func TestTaskDispatchReplayShowsFullParameters(t *testing.T) {
	args := json.RawMessage(`{"mode":"sync","prompt":"first line\n  second line","description":"replayed dispatch","tools":["read"],"future_option":{"full":true}}`)
	tr := newTranscript(DefaultTheme())
	tr.setSize(100, 80)
	last := seedTranscript(&tr, []agentcore.Message{
		agentcore.AssistantMessage{
			RoleField: agentcore.RoleAssistant,
			Content:   agentcore.ContentList{agentcore.NewToolCallContent("replay-task", "task", args)},
		},
		agentcore.ToolResultMessage{
			RoleField:  agentcore.RoleToolResult,
			ToolCallID: "replay-task",
			ToolName:   "task",
			Content:    agentcore.ContentList{agentcore.NewTextContent("## Replayed report\n\ncomplete")},
		},
	})
	if last == nil || last.name != "task" {
		t.Fatalf("replayed card = %+v, want task", last)
	}
	if last.body != "## Replayed report\n\ncomplete" {
		t.Errorf("replayed task body = %q, want verbatim result", last.body)
	}
	plain := stripANSI(last.render(DefaultTheme(), 100))
	for _, want := range []string{
		"mode: sync", "prompt:", "first line", "  second line",
		"description: replayed dispatch", `tools: ["read"]`,
		`future_option: {"full":true}`, "Replayed report",
	} {
		if !strings.Contains(plain, want) {
			t.Errorf("replay missing %q:\n%s", want, plain)
		}
	}
}

func TestTaskDispatchDoesNotApplyToNamedAgentsOrTaskOutput(t *testing.T) {
	for _, name := range []string{"researcher", "task_output"} {
		t.Run(name, func(t *testing.T) {
			input := map[string]any{
				"description": "named agent call",
				"prompt":      "first line\nsecond line",
				"unknown_z":   "value",
			}
			card := newToolCard("named-"+name, name, input)
			if card.isTaskDispatch() {
				t.Fatalf("%s must not use the literal task dispatch branch", name)
			}
			got := stripANSI(card.render(DefaultTheme(), 70))
			wantCard := toolCard{id: card.id, name: name, input: input, state: cardRunning, bodyChanged: true}
			want := stripANSI(wantCard.render(DefaultTheme(), 70))
			if got != want {
				t.Errorf("named/non-dispatch card changed:\n got:\n%s\nwant:\n%s", got, want)
			}
			if strings.Contains(got, "  prompt:\n") || strings.Contains(got, "  description: named agent call") {
				t.Errorf("%s unexpectedly used dispatch formatting:\n%s", name, got)
			}
		})
	}
}

func cardLineTexts(lines []cardLine) []string {
	out := make([]string, len(lines))
	for i, line := range lines {
		out[i] = line.text
	}
	return out
}

func assertTaskDispatchRows(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("dispatch row count = %d, want %d\n got: %q\nwant: %q", len(got), len(want), got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("dispatch row %d = %q, want %q", i, got[i], want[i])
		}
	}
}

func indexTaskDispatchRow(rows []cardLine, text string) int {
	for i, row := range rows {
		if row.text == text {
			return i
		}
	}
	return -1
}

func containsTaskDispatchSequence(rows []cardLine, want []string) bool {
	got := cardLineTexts(rows)
	for start := 0; start+len(want) <= len(got); start++ {
		match := true
		for i := range want {
			if got[start+i] != want[i] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

// uiWidth is kept local to these tests so all width assertions use the same
// terminal-cell measurement as the renderer without exposing another helper in
// production code.
func uiWidth(s string) int { return ui.Width(s) }
