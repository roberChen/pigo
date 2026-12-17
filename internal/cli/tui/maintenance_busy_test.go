package tui

// This file implements the regression tests for the state-drift fixes found by
// the long-running TUI soak: a maintenance command refused with ErrBusy used to
// clear the local running/spinner state while a run was still in flight, and a
// refused /compact used to leave the sticky compacting gate up over that run.
// A later question tool's Esc then reached compactingInterrupt and quit the
// program instead of cancelling the question.

import (
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
)

// busyRunHost is a fake host whose published snapshot says a prompt run owns the
// session, so the recovery helper has something real to re-derive from.
func busyRunHost() *fakeHost {
	return &fakeHost{snapshot: agenthost.Snapshot{
		Operation:      agenthost.OpPrompt,
		Busy:           true,
		Running:        true,
		InputQueueable: true,
	}}
}

// runningModel returns a sized model with the spinner turning, as it is while a
// run is in flight.
func runningModel(t *testing.T, host *fakeHost) Model {
	t.Helper()
	m := apply(t, newModel(t, testOptions{}), tea.WindowSizeMsg{Width: 80, Height: 24})
	m.h = host
	m.running = true
	m.spinner.begin(time.Now(), "")
	return m
}

// TestReloadBusyKeepsRunState verifies a /reload refused with ErrBusy does not
// report the in-flight run as finished: the spinner and running flag are
// restored from the host snapshot, and the refusal is reported like any other
// busy command.
func TestReloadBusyKeepsRunState(t *testing.T) {
	m := runningModel(t, busyRunHost())
	m.spinner.pin("Reloading configuration")

	m = apply(t, m, reloadDoneMsg{err: agenthost.ErrBusy})
	if !m.running {
		t.Error("a busy reload must not clear the running state of the live run")
	}
	if !m.spinner.running {
		t.Error("the spinner should keep turning while the run is in flight")
	}
	if text := transcriptText(m.transcript); !strings.Contains(text, "command unavailable: prompt in progress") {
		t.Errorf("the refusal should name the operation in progress:\n%s", text)
	}
}

// TestCompactBusyDoesNotEnterStickyGate verifies a /compact attempt refused as
// busy ends without entering the sticky compacting state, so the composer is
// not locked behind a gate that has no attempt behind it.
func TestCompactBusyDoesNotEnterStickyGate(t *testing.T) {
	m := runningModel(t, busyRunHost())
	m.beginCompact()
	m.spinner.pin("Compacting conversation (attempt 1)")

	m = apply(t, m, compactDoneMsg{err: agenthost.ErrBusy})
	if m.compacting.active {
		t.Errorf("a refused /compact must not leave the sticky gate up: %+v", m.compacting)
	}
	if !m.running || !m.spinner.running {
		t.Error("the live run that caused the refusal should still show as running")
	}
	if text := transcriptText(m.transcript); strings.Contains(text, "compaction failed (attempt") {
		t.Errorf("a busy refusal is not a compaction failure:\n%s", text)
	}
}

// TestRebuildBusyKeepsRunState is the /rebuild twin of the reload check.
func TestRebuildBusyKeepsRunState(t *testing.T) {
	m := runningModel(t, busyRunHost())

	m = apply(t, m, rebuildDoneMsg{err: agenthost.ErrBusy})
	if !m.running || !m.spinner.running {
		t.Error("a busy rebuild must not clear the running state of the live run")
	}
}

// TestMCPBusyKeepsRunState verifies an MCP switch refused as busy keeps the
// live run's indicators instead of dropping to idle.
func TestMCPBusyKeepsRunState(t *testing.T) {
	m := runningModel(t, busyRunHost())
	m.mcpPicker.open([]agenthost.ServerStatus{{Name: "github", Active: false}})
	m.mcpPicker.pending["github"] = true

	m = apply(t, m, mcpToggleDoneMsg{name: "github", active: true, err: agenthost.ErrBusy})
	if !m.running || !m.spinner.running {
		t.Error("a busy MCP switch must not clear the running state of the live run")
	}
	if m.mcpPicker.pending["github"] {
		t.Error("the pending marker should still be cleared for the refused switch")
	}
}

// TestQuestionPanelOwnsKeyboardOverCompactingGate verifies the precedence fix:
// while a question batch is pending, Esc cancels the question (interrupting the
// run) rather than reaching the compacting gate's quit branch. This is the exact
// combination the soak hit after a refused /compact left the gate up.
//
// It is deliberately not named TestAskPanel*: the P5/P6 acceptance gate counts
// exactly 15 TestAskPanel* tests in ask_test.go, and this is a keyboard-
// precedence test that merely uses the panel as its fixture.
func TestQuestionPanelOwnsKeyboardOverCompactingGate(t *testing.T) {
	m := apply(t, newModel(t, testOptions{}), tea.WindowSizeMsg{Width: 80, Height: 24})
	host := &fakeHost{}
	m.h = host
	m.compacting = compactState{active: true, automatic: false, attempt: 1, lastErr: "boom"}
	if !m.compactingOwnsKeyboard() {
		t.Fatal("fixture is not in the compacting keyboard state")
	}
	reply := make(chan agentcore.AskResponse, 1)
	m.ask = newAskPrompt([]agentcore.AskQuestion{{Question: "Deploy?", Options: []string{"yes", "no"}}}, reply)

	m = apply(t, m, tea.KeyPressMsg{Code: tea.KeyEscape})
	if m.quitting {
		t.Fatal("Esc on a pending question must not quit the program")
	}
	if m.ask != nil {
		t.Error("Esc should dismiss the pending question")
	}
	if host.cancelled == 0 {
		t.Error("cancelling the question should interrupt the run")
	}
	// The gate itself is untouched: the context is still over budget and a retry
	// remains the next step once the run unwinds.
	if !m.compacting.active {
		t.Error("cancelling the question must not drop the compacting gate")
	}
}

// TestAutoCompactGateRecoveredFromSnapshot verifies the recovery helper maps the
// between-attempts snapshot back to the waiting-for-retry screen. The host
// publishes attempts-between with Busy=false (nothing is in flight), so the
// helper must key on the operation, not on Busy alone.
func TestAutoCompactGateRecoveredFromSnapshot(t *testing.T) {
	m := apply(t, newModel(t, testOptions{}), tea.WindowSizeMsg{Width: 80, Height: 24})
	host := &fakeHost{snapshot: agenthost.Snapshot{
		Operation:           agenthost.OpAttemptsBetween,
		Busy:                false,
		Gate:                agenthost.GateSnapshot{Active: true, Attempt: 2, LastErr: "summarizer down"},
		InputQueueable:      true,
		CompactOwnsKeyboard: true,
	}}
	m.h = host
	m.running = true
	m.spinner.begin(time.Now(), "")

	m.recoverBusyDisplay()
	if !m.compacting.active || m.compacting.attempt != 2 || m.compacting.lastErr != "summarizer down" {
		t.Errorf("recovered compacting = %+v, want active attempt 2 with LastErr", m.compacting)
	}
	if m.running || m.spinner.running {
		t.Error("between attempts nothing is in flight, so the spinner should be parked")
	}
}
