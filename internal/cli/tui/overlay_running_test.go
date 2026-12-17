package tui

// This file implements the regression tests for M6 of the TUI review: the
// interactive overlays (/model, /skill, /mcp, /resume) only handle keys while
// !running, so opening one during a run painted a dead layer and the next Esc
// fell through to interruptOrQuit and cancelled the run. The UI now refuses the
// overlay-opening commands with the host's own busy wording, dismisses stale
// idle overlays when a host-started run begins, and drops a late session-list
// result instead of opening the resume picker over a live run.

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agenthost"
)

// waitingOverlayModel builds a running model whose host publishes a prompt run
// and has a catalog for every overlay open path, so a missing guard would be
// observable as an active picker or a host call.
func waitingOverlayModel(t *testing.T) Model {
	t.Helper()
	host := &fakeHost{
		snapshot: agenthost.Snapshot{
			Operation:      agenthost.OpPrompt,
			Busy:           true,
			Running:        true,
			InputQueueable: true,
			MCP:            []agenthost.ServerStatus{{Name: "github", Active: false}},
		},
		models:   []agenthost.ModelChoice{{Provider: "openai", ID: "gpt-4o", Label: "GPT-4o"}},
		sessions: []agenthost.SessionSummary{{ID: "sess-1", Preview: "hello"}},
	}
	host.snapshot.Skills = []agenthost.SkillRef{{Name: "review"}}
	m := apply(t, NewModel(Options{}, host, nil, nil), tea.WindowSizeMsg{Width: 100, Height: 30})
	m.running = true
	return m
}

// TestOverlayCommandsRefusedWhileRunning covers the four overlay-opening forms:
// each is echoed, refused with the shared busy sentence, opens nothing, makes
// no host read, and leaves the composer cleared.
func TestOverlayCommandsRefusedWhileRunning(t *testing.T) {
	cases := []string{"/model", "/models", "/skill", "/skill review", "/mcp", "/resume"}
	for _, line := range cases {
		t.Run(line, func(t *testing.T) {
			m := waitingOverlayModel(t)
			host := m.h.(*fakeHost)
			m.input.SetValue(line)

			next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
			got := next.(Model)
			if cmd != nil {
				t.Error("a refused overlay command must not schedule work")
			}
			if got.modelPicker.active || got.skillPicker.active || got.skillArgForm.active ||
				got.mcpPicker.active || got.picker.active {
				t.Errorf("%s opened an overlay during a run", line)
			}
			if got.input.Value() != "" {
				t.Errorf("composer after refusal = %q, want cleared", got.input.Value())
			}
			if len(host.invoked) != 0 || len(host.setMCP) != 0 || len(host.setModel) != 0 ||
				host.newSession != 0 || len(host.resumed) != 0 || len(host.skillLookups) != 0 {
				t.Errorf("%s reached the host during a run: invoked=%v setMCP=%v setModel=%v",
					line, host.invoked, host.setMCP, host.setModel)
			}
			want := "command unavailable: prompt in progress"
			if text := transcriptText(got.transcript); !strings.Contains(text, want) {
				t.Errorf("refusal does not say %q:\n%s", want, text)
			}
			if !got.running {
				t.Error("a refused overlay command must not change the run state")
			}
		})
	}
}

// TestNonOverlaySkillClearStillWorksWhileRunning verifies the guard is scoped to
// overlays: "/skill clear" drops the chips without opening anything, so it is
// not blocked by the overlay refusal.
func TestNonOverlaySkillClearStillWorksWhileRunning(t *testing.T) {
	m := waitingOverlayModel(t)
	m.setSelectedSkills([]selectedSkill{{Name: "commit"}})

	next, _ := m.runSlash("/skill clear")
	got := next.(Model)
	if len(got.selectedSkills) != 0 {
		t.Errorf("chips after /skill clear = %v, want none", got.selectedSkills)
	}
	if got.skillPicker.active || got.skillArgForm.active {
		t.Error("/skill clear opened an overlay")
	}
	if !strings.Contains(transcriptText(got.transcript), "skill selection cleared") {
		t.Errorf("/skill clear was refused instead of clearing:\n%s", transcriptText(got.transcript))
	}
}

// TestRunStartedDismissesIdleOverlays verifies the symmetric half: an overlay
// already painted when a host-started run begins (a queued prompt popped after
// Done) is closed, so it cannot swallow the run's keys or leak Esc into cancel.
func TestRunStartedDismissesIdleOverlays(t *testing.T) {
	m := waitingOverlayModel(t)
	m.running = false
	m.modelPicker.open([]agenthost.ModelChoice{{ID: "gpt-4o"}}, "gpt-4o")
	m.skillPicker.open([]agenthost.SkillRef{{Name: "review"}}, nil)
	m.mcpPicker.open([]agenthost.ServerStatus{{Name: "github"}})
	m.picker.open([]agenthost.SessionSummary{{ID: "sess-1"}}, "")

	next, _ := m.Update(hostEventMsg{ev: agenthost.RunStarted{RunID: "run-2", Prompt: "queued"}})
	got := next.(Model)
	if got.modelPicker.active || got.skillPicker.active || got.mcpPicker.active || got.picker.active {
		t.Error("a host-started run left an idle overlay painted")
	}
	if !got.running {
		t.Error("RunStarted should mark the model running")
	}
}

// TestLateSessionListDoesNotOpenPickerOverRun verifies the async half of /resume:
// the list load runs off the tea loop, so its result can land after a queued
// prompt already started a run. The picker must not open over that run.
func TestLateSessionListDoesNotOpenPickerOverRun(t *testing.T) {
	m := waitingOverlayModel(t)
	next, _ := m.Update(sessionListMsg{sums: []agenthost.SessionSummary{{ID: "sess-1", Preview: "hello"}}})
	got := next.(Model)
	if got.picker.active {
		t.Error("a session list that arrived during a run opened the resume picker")
	}
	want := "command unavailable: prompt in progress"
	if text := transcriptText(got.transcript); !strings.Contains(text, want) {
		t.Errorf("late session list refusal does not say %q:\n%s", want, text)
	}
}

// TestSessionSwitchBusyUsesSharedWording verifies /new and /resume report the
// host's busy/closed sentinels with the same sentence every other command uses,
// while a real failure keeps its operation prefix.
func TestSessionSwitchBusyUsesSharedWording(t *testing.T) {
	cases := []struct {
		name string
		run  func(m Model) (tea.Model, tea.Cmd)
		want string
	}{
		{
			name: "/new busy",
			run: func(m Model) (tea.Model, tea.Cmd) {
				m.h.(*fakeHost).newErr = agenthost.ErrBusy
				return m.runSlash("/new")
			},
			want: "(command unavailable: prompt in progress)",
		},
		{
			name: "/resume busy",
			run: func(m Model) (tea.Model, tea.Cmd) {
				m.h.(*fakeHost).resumeErr = agenthost.ErrBusy
				return m.runSlash("/resume sess-1")
			},
			want: "(command unavailable: prompt in progress)",
		},
		{
			name: "/new real failure",
			run: func(m Model) (tea.Model, tea.Cmd) {
				m.h.(*fakeHost).newErr = errSave("disk full")
				return m.runSlash("/new")
			},
			want: "new session failed: disk full",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := waitingOverlayModel(t)
			// The session-switch calls themselves are direct host calls (no
			// overlay), so let them through to the host; only the guard is bypassed.
			m.running = false
			next, _ := tc.run(m)
			got := next.(Model)
			if text := transcriptText(got.transcript); !strings.Contains(text, tc.want) {
				t.Errorf("transcript missing %q:\n%s", tc.want, text)
			}
		})
	}
}
