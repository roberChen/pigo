package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agenthost"
)

// TestSlashMenuOpensOnSlash verifies that typing a bare "/" opens the popup with
// the built-in commands present (/model, /help among them).
func TestSlashMenuOpensOnSlash(t *testing.T) {
	m := typeInto(t, newModel(t, testOptions{}), "/").(Model)
	if !m.menu.active {
		t.Fatalf("menu should be active after typing '/'")
	}
	names := menuNames(m)
	if !containsAll(names, "/model", "/help") {
		t.Errorf("candidate set %v missing /model or /help", names)
	}
}

// TestSlashMenuFiltersByPrefix verifies the popup narrows to the typed prefix:
// "/mo" keeps /model and /models but drops /help.
func TestSlashMenuFiltersByPrefix(t *testing.T) {
	m := typeInto(t, newModel(t, testOptions{}), "/mo").(Model)
	if !m.menu.active {
		t.Fatalf("menu should be active for '/mo'")
	}
	names := menuNames(m)
	if !containsAll(names, "/model", "/models") {
		t.Errorf("candidate set %v missing /model or /models", names)
	}
	for _, n := range names {
		if !strings.HasPrefix(n, "/mo") {
			t.Errorf("candidate %q does not match prefix /mo (set %v)", n, names)
		}
	}
}

// TestSlashMenuClosesOnSpace verifies name-completion stops once the buffer moves
// on to arguments (a space after the command name closes the popup).
func TestSlashMenuClosesOnSpace(t *testing.T) {
	m := typeInto(t, newModel(t, testOptions{}), "/model ").(Model)
	if m.menu.active {
		t.Errorf("menu should close once the command name is complete (buffer %q)", m.input.Value())
	}
}

// TestSlashMenuNavigation verifies arrow keys move the highlighted candidate and
// wrap at the ends.
func TestSlashMenuNavigation(t *testing.T) {
	m := typeInto(t, newModel(t, testOptions{}), "/").(Model)
	n := len(m.menu.filtered)
	if n < 2 {
		t.Fatalf("need at least two candidates to test navigation, got %d", n)
	}
	next, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	if got := next.(Model).menu.selected; got != 1 {
		t.Errorf("after Down, selected = %d, want 1", got)
	}
	// Up from index 0 wraps to the last candidate.
	back, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyUp})
	if got := back.(Model).menu.selected; got != n-1 {
		t.Errorf("after Up from 0, selected = %d, want %d (wrap)", got, n-1)
	}
}

// TestSlashTabCompletes verifies Tab fills the buffer with the highlighted
// command and closes the popup (ready for arguments).
func TestSlashTabCompletes(t *testing.T) {
	m := typeInto(t, newModel(t, testOptions{}), "/hel").(Model)
	got, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	gm := got.(Model)
	if gm.input.Value() != "/help " {
		t.Errorf("after Tab, buffer = %q, want %q", gm.input.Value(), "/help ")
	}
	if gm.menu.active {
		t.Errorf("menu should close after Tab completion")
	}
}

// TestSlashHelpExecutesIntoTranscript verifies executing a built-in action
// command (/help) renders its output into the transcript as a system block —
// listing the available commands — without requiring a live provider.
func TestSlashHelpExecutesIntoTranscript(t *testing.T) {
	m := typeInto(t, newModel(t, testOptions{}), "/help").(Model)
	got, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	gm := got.(Model)
	// No run is started for an action command.
	if cmd != nil {
		if msg := cmd(); msg != nil {
			if _, isQuit := msg.(tea.QuitMsg); isQuit {
				t.Fatalf("/help should not quit")
			}
		}
	}
	if gm.running {
		t.Errorf("/help is an action command; model should stay idle")
	}
	joined := strings.Join(blockTexts(gm.transcript), "\n")
	if !strings.Contains(joined, "/help") || !strings.Contains(joined, "/model") {
		t.Errorf("/help output should list commands (/help, /model); transcript:\n%s", joined)
	}
	if gm.input.Value() != "" {
		t.Errorf("after executing /help, input = %q, want cleared", gm.input.Value())
	}
}

// TestSlashUnknownCommandReported verifies an unknown "/name" surfaces the
// resolver error into the transcript rather than being sent to the agent.
func TestSlashUnknownCommandReported(t *testing.T) {
	m := typeInto(t, newModel(t, testOptions{}), "/definitelynotacommand").(Model)
	// The popup filters to nothing, so it is inactive; Enter routes through submit.
	got, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	gm := pumpSlash(t, got.(Model), cmd)
	if gm.running {
		t.Errorf("an unknown command must not start a run")
	}
	joined := strings.Join(blockTexts(gm.transcript), "\n")
	if !strings.Contains(joined, "unknown command") {
		t.Errorf("expected an unknown-command notice in transcript, got:\n%s", joined)
	}
}

// TestSlashMenuRendersAboveInput verifies the popup appears in the View while
// active, so the candidate list is visible above the input line.
func TestSlashMenuRendersAboveInput(t *testing.T) {
	m := newModel(t, testOptions{})
	next, _ := m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	m = typeInto(t, next, "/mo").(Model)
	view := m.View()
	if !strings.Contains(view.Content, "/model") {
		t.Errorf("active popup should render /model in the view content")
	}
}

// TestSlashPromptCommandStartsRun verifies a prompt-producing command's outcome
// is handed straight to the host as a submission, not shown as a bare status.
// The host resolves the command (and expands it); the model only carries the
// resulting prompt into Submit.
func TestSlashPromptCommandStartsRun(t *testing.T) {
	m := newModel(t, testOptions{})
	host := &fakeHost{
		invokeOut: agenthost.Outcome{Prompt: "hello world"},
		submitRes: agenthost.SubmitResult{State: agenthost.SubmitStarted},
	}
	m.h = host
	gm := runSlashNow(t, m, "/greet world")
	if len(host.invoked) != 1 || host.invoked[0] != "/greet world" {
		t.Fatalf("the command did not reach the host: %+v", host.invoked)
	}
	if len(host.submitted) != 1 || host.submitted[0].Raw != "hello world" {
		t.Fatalf("the expanded prompt was not submitted: %+v", host.submitted)
	}
	if !gm.running {
		t.Errorf("model should be running after a prompt command")
	}
}

// TestSlashExitQuits verifies that /exit and /quit typed in the TUI input box
// terminate the program (tea.Quit + quitting flag), mirroring the REPL loop
// which intercepts them before slash resolution.
func TestSlashExitQuits(t *testing.T) {
	for _, cmd := range []string{"/exit", "/quit"} {
		got, teaCmd := newModel(t, testOptions{}).runSlash(cmd)
		gm := got.(Model)
		if !gm.quitting {
			t.Errorf("%s: model should be marked quitting", cmd)
		}
		if teaCmd == nil {
			t.Fatalf("%s: expected a tea.Quit command, got nil", cmd)
		}
		if _, isQuit := teaCmd().(tea.QuitMsg); !isQuit {
			t.Errorf("%s: cmd should be tea.Quit", cmd)
		}
	}
}

// TestSlashFallbackShowsReportText verifies a text-only command outcome lands in
// the transcript, and that an action outcome (no prompt) does not start a run.
func TestSlashFallbackShowsReportText(t *testing.T) {
	m := newModel(t, testOptions{})
	host := &fakeHost{invokeOut: agenthost.Outcome{Text: "usage: /jobs", Action: true}}
	m.h = host
	gm := runSlashNow(t, m, "/jobs")
	if len(host.submitted) != 0 {
		t.Errorf("an action command must not submit a prompt: %+v", host.submitted)
	}
	if gm.running {
		t.Error("an action command must not start a run")
	}
	if !strings.Contains(transcriptText(gm.transcript), "usage: /jobs") {
		t.Errorf("command output missing from the transcript:\n%s", transcriptText(gm.transcript))
	}
}

// TestSlashSubmissionCleanup pins the shared submission cleanup for slash
// commands: like a prompt, a slash line dismisses an open status drawer,
// records the typed line, and consumes paste/image placeholders after
// expansion. Routing the command before that cleanup left the drawer painted
// and the next ordinary prompt with stale paste state.
func TestSlashSubmissionCleanup(t *testing.T) {
	m := statusPanelTestModel(t, "openai/gpt-4o")
	m = clickBar(t, m, sectionModel)
	if !m.statusPanel.open() {
		t.Fatal("test setup: drawer did not open")
	}
	m.pastes = map[int]string{0: "pasted body"}
	m.images = map[int]string{0: "/tmp/x.png"}
	m.input.SetValue("/help")
	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.statusPanel.open() {
		t.Error("a slash command left the status drawer open")
	}
	if len(m.pastes) != 0 || len(m.images) != 0 {
		t.Errorf("slash submission kept paste/image state: pastes=%v images=%v", m.pastes, m.images)
	}
	if len(m.history) == 0 || m.history[len(m.history)-1] != "/help" {
		t.Errorf("slash line was not recorded in input history: %v", m.history)
	}
}
