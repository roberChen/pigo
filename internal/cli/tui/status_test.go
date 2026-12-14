package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
)

// typeCommand feeds "/name" into the model and presses Enter, mirroring how a
// user runs a slash command from the composer (the popup is open at Enter, so it
// routes through submitSlashSelected, exactly like the REPL path).
func typeCommand(t *testing.T, m Model, cmd string) Model {
	t.Helper()
	m = typeInto(t, m, cmd).(Model)
	got, c := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if c != nil {
		if msg := c(); msg != nil {
			if _, isQuit := msg.(tea.QuitMsg); isQuit {
				t.Fatalf("%s should not quit", cmd)
			}
		}
	}
	return got.(Model)
}

// TestStatusRendersHostReport drives /status and asserts the host's report lands
// in the transcript verbatim, the composer clears, and no run starts. The report
// text itself is the host's (and shared with the REPL), so the UI test only owns
// the transport: ask the host, print what it says.
func TestStatusRendersHostReport(t *testing.T) {
	m := newModel(t, testOptions{})
	host := &fakeHost{reportText: "runtime config:\nmodel: status-model"}
	m.h = host
	m = typeCommand(t, m, "/status")

	if m.running {
		t.Error("/status is an action command; model should stay idle")
	}
	if m.input.Value() != "" {
		t.Errorf("after executing /status, input = %q, want cleared", m.input.Value())
	}
	if len(host.reports) != 1 || host.reports[0] != "status" {
		t.Fatalf("StatusReport calls = %v, want [status]", host.reports)
	}
	joined := strings.Join(blockTexts(m.transcript), "\n")
	if !strings.Contains(joined, "runtime config:\nmodel: status-model") {
		t.Errorf("/status output did not reach the transcript:\n%s", joined)
	}
}

// TestStatusWithoutHostNotice verifies a host-less model reports the unavailable
// notice rather than panicking on nil collaborators, and still clears the input.
func TestStatusWithoutHostNotice(t *testing.T) {
	m := newBareModel(Options{})
	m = typeCommand(t, m, "/status")

	if m.running {
		t.Error("/status must not start a run without a host")
	}
	if m.input.Value() != "" {
		t.Errorf("after executing /status, input = %q, want cleared", m.input.Value())
	}
	joined := strings.Join(blockTexts(m.transcript), "\n")
	if !strings.Contains(joined, "status unavailable: no active session") {
		t.Errorf("expected an unavailable notice in transcript, got:\n%s", joined)
	}
}

// TestSessionCommandRendersSummary drives /session and asserts the host's
// summary lands in the transcript and no run starts.
func TestSessionCommandRendersSummary(t *testing.T) {
	m := newModel(t, testOptions{})
	host := &fakeHost{reportText: "session:      20260710-120000-000001\nmessages:     4"}
	m.h = host
	m = typeCommand(t, m, "/session")

	if m.running {
		t.Error("/session is an action command; model should stay idle")
	}
	if len(host.reports) != 1 || host.reports[0] != "session" {
		t.Fatalf("SessionReport calls = %v, want [session]", host.reports)
	}
	joined := strings.Join(blockTexts(m.transcript), "\n")
	if !strings.Contains(joined, "messages:     4") {
		t.Errorf("/session output did not reach the transcript:\n%s", joined)
	}
}

// TestSessionWithoutHostNotice verifies a host-less model reports the
// unavailable notice for /session.
func TestSessionWithoutHostNotice(t *testing.T) {
	m := newBareModel(Options{})
	m = typeCommand(t, m, "/session")

	joined := strings.Join(blockTexts(m.transcript), "\n")
	if !strings.Contains(joined, "session unavailable: no active session") {
		t.Errorf("expected an unavailable notice in transcript, got:\n%s", joined)
	}
}

// TestTelemetryFeedsContextMeter verifies a telemetryMsg from the bridge updates
// the context readout the drawer and status bar draw from. The session-side
// folding that /status reports on happens in the host, which receives the same
// event.
func TestTelemetryFeedsContextMeter(t *testing.T) {
	m := newModel(t, testOptions{})
	m = apply(t, m, tea.WindowSizeMsg{Width: 100, Height: 30})
	m = apply(t, m, telemetryMsg{ev: agentcore.TelemetryEvent{
		Turns:              3,
		TruncationCount:    1,
		CompactionCount:    1,
		ContextTokens:      1000,
		ContextWindow:      200000,
		ContextUtilization: 0.005,
	}})

	if got := m.ctxMeter.view(); !got.known || got.window != 200000 || got.tokens != 1000 {
		t.Errorf("context readout = %+v, want 1000 tokens of a 200000 window", got)
	}
}

// TestStatusNotInterceptedForStatusFoo verifies "/statusfoo" is NOT intercepted
// as /status (mirroring the REPL's guard), so it resolves as an unknown command
// rather than rendering the status report.
func TestStatusNotInterceptedForStatusFoo(t *testing.T) {
	m := newModel(t, testOptions{})
	host := &fakeHost{invokeErr: agenthost.ErrNotACommand}
	m.h = host

	m = typeCommand(t, m, "/statusfoo")

	if len(host.reports) != 0 {
		t.Errorf("/statusfoo must not request the status report: %v", host.reports)
	}
	joined := strings.Join(blockTexts(m.transcript), "\n")
	if !strings.Contains(joined, "unknown command") {
		t.Errorf("unknown command should be reported:\n%s", joined)
	}
}
