package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
)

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

// TestReportInterceptsRejectExtraArgs pins the UI half of the §9.10 tightening:
// /status, /memory and /perf used to accept and silently ignore any argument
// because the TUI intercepted them before the host's usage policy. The
// intercepts must reject a stray argument with the same usage wording the host
// produces, and must not ask the host for a report.
func TestReportInterceptsRejectExtraArgs(t *testing.T) {
	cases := []struct {
		line string
		want string
	}{
		{"/status foo", "usage: /status (takes no arguments)"},
		{"/memory foo", "usage: /memory (takes no arguments)"},
		{"/perf foo", "usage: /perf [reset]"},
	}
	for _, c := range cases {
		m := newModel(t, testOptions{})
		host := &fakeHost{reportText: "should not run"}
		m.h = host
		m = typeCommand(t, m, c.line)
		if len(host.reports) != 0 {
			t.Errorf("%s: requested a report despite the rejected argument: %v", c.line, host.reports)
		}
		if got := strings.Join(blockTexts(m.transcript), "\n"); !strings.Contains(got, c.want) {
			t.Errorf("%s: transcript missing %q:\n%s", c.line, c.want, got)
		}
	}

	// /perf reset is the one allowed argument and still reaches the host.
	m := newModel(t, testOptions{})
	host := &fakeHost{reportText: "perf: ok"}
	m.h = host
	m = typeCommand(t, m, "/perf reset")
	if len(host.reports) != 1 {
		t.Errorf("/perf reset: PerfReport calls = %v, want 1", host.reports)
	}
	if got := strings.Join(blockTexts(m.transcript), "\n"); !strings.Contains(got, "perf: ok") {
		t.Errorf("/perf reset did not render the report:\n%s", got)
	}
}
