package tui

// Tests for G10's UI half (spec §9 G10, §8 P5): /skill is the one command the
// host cannot refuse. The model intercepts it before the registry — a bare
// /skill opens the picker and "/skill <name>" only seeds a draft prompt — so in
// the two compaction states the refusal has to come from the UI, and it must
// show up as nothing at all reaching the host.
//
// The host's own half of the matrix (Invoke("/skill ...") returning the REPL's
// prompt, and every other method × state) lives in internal/agenthost's
// TestG10_Matrix / TestG10_Slash.

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agenthost"
)

func TestG10_SkillBlocked(t *testing.T) {
	states := []struct {
		name    string
		op      agenthost.Operation
		gate    agenthost.GateSnapshot
		busy    bool
		running bool // an attempt is in flight in this state
	}{
		{
			name:    "compact-attempt",
			op:      agenthost.OpCompactAttempt,
			gate:    agenthost.GateSnapshot{Active: true, Attempt: 2},
			busy:    true,
			running: true,
		},
		{
			name:    "attempts-between",
			op:      agenthost.OpAttemptsBetween,
			gate:    agenthost.GateSnapshot{Active: true, Attempt: 2, LastErr: "summarizer down"},
			busy:    false,
			running: false,
		},
	}

	for _, st := range states {
		t.Run(st.name, func(t *testing.T) {
			m := apply(t, newModel(t, testOptions{}), tea.WindowSizeMsg{Width: 100, Height: 30})
			host := &fakeHost{
				snapshot: agenthost.Snapshot{
					Operation:           st.op,
					Gate:                st.gate,
					Busy:                st.busy,
					InputQueueable:      true,
					CompactOwnsKeyboard: true,
				},
				details: map[string]agenthost.SkillInfo{
					"review": {SkillRef: agenthost.SkillRef{Name: "review"}, Body: "Review $1"},
				},
			}
			m.h = host
			// The sticky compacting state the operator is actually sitting in, and
			// the host's published operation alongside it: the spinner or the retry
			// row is what makes this state visible, the snapshot is what names it.
			m.beginCompact()
			m.compacting.attempt = st.gate.Attempt
			m.compacting.lastErr = st.gate.LastErr
			m.running = st.running
			if !m.compactingOwnsKeyboard() {
				t.Fatal("the fixture is not in the compacting keyboard state")
			}

			m = m.withInputValue("/skill review")
			next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
			got := next.(Model)

			// Nothing reached the host: no prompt (Submit is the only way one
			// leaves), no slash invocation, and the skill was not even looked up —
			// the refusal happens before the UI touches the catalog.
			if len(host.submitted) != 0 {
				t.Errorf("Submit was called %d times: %+v", len(host.submitted), host.submitted)
			}
			if len(host.invoked) != 0 {
				t.Errorf("/skill reached Invoke: %v", host.invoked)
			}
			if len(host.skillLookups) != 0 {
				t.Errorf("the skill was looked up despite the refusal: %v", host.skillLookups)
			}
			if cmd != nil {
				t.Error("a refused command must not schedule work")
			}
			if got.skillPicker.active || got.skillArgForm.active {
				t.Error("the refusal must not open the skill picker or the argument form")
			}

			// The operator gets the host's own busy wording, naming the operation
			// the snapshot published, so the two compaction states read differently.
			want := "command unavailable: " + string(st.op) + " in progress"
			if text := transcriptText(got.transcript); !strings.Contains(text, want) {
				t.Errorf("the refusal does not say %q:\n%s", want, text)
			}
			if text := transcriptText(got.transcript); strings.Contains(text, "review") &&
				!strings.Contains(text, "/skill review") {
				t.Errorf("the refused skill was mentioned beyond the echoed line:\n%s", text)
			}

			// And the state is unchanged: a refused command does not resolve the
			// compaction, which is the whole point of refusing it.
			if !got.compacting.active {
				t.Error("the refusal ended the compacting state")
			}
		})
	}

	// The same wording for the two other things that can hold the session: the UI
	// and the host must say the same sentence in all three cases, since to the
	// operator they are one condition.
	t.Run("the busy wording names the shell or the report window", func(t *testing.T) {
		host := &fakeHost{snapshot: agenthost.Snapshot{ShellBusy: true}}
		m := NewModel(Options{}, host, nil, nil)
		if got, want := m.commandUnavailable(), "command unavailable: shell in progress"; got != want {
			t.Errorf("with /sh in flight: %q, want %q", got, want)
		}
		host = &fakeHost{snapshot: agenthost.Snapshot{}}
		m = NewModel(Options{}, host, nil, nil)
		if got, want := m.commandUnavailable(), "command unavailable: report in progress"; got != want {
			t.Errorf("with a report in flight: %q, want %q", got, want)
		}
	})
}
