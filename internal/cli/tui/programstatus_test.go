package tui

// This file implements the OSC 7501 (Program Status Protocol) mapping tests for
// spec-acp-osc §6.2 / §8.2: the state priority table, the View fields that carry
// the report, the guarantee that the per-frame mapping never samples the
// sub-agent registry, and the guarantee that no session text can reach the
// report.
//
// Every case builds a fresh model over a scripted host (or no host at all) and
// asserts the whole tea.ProgramStatus — App, Title, ID, State, Kind, Message,
// progress — rather than just the state, because the protocol's record is what
// the terminal shows and a field that leaks would leak outside pigo.

import (
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
)

// statusCountingHost wraps the package's fakeHost and counts SubAgentsSnapshot
// calls. The status report must read the model's own panel (an O(1) length
// read) instead of sampling the host's sub-agent registry on every frame: that
// call takes the host's state lock plus the job registry lock and deep-copies
// every child's block chain (spec-tui-host-split F-16). The counter makes that
// structural promise testable.
type statusCountingHost struct {
	*fakeHost
	subAgentSamples int
}

func (h *statusCountingHost) SubAgentsSnapshot() ([]agenthost.SubAgentSnapshot, uint64) {
	h.subAgentSamples++
	return h.fakeHost.subAgents, 0
}

// programStatusCase is one row of the mapping matrix.
type programStatusCase struct {
	name string
	// noHost builds the pure-rendering model (m.h == nil) instead of a host.
	noHost bool
	// snap is the snapshot the fake host publishes. nil means idle.
	snap *agenthost.Snapshot
	// setup mutates the model after construction, the way live frames would.
	setup     func(*Model)
	wantState tea.ProgramState
	wantKind  tea.ProgramStatusKind
	wantMsg   string
}

// buildProgramStatusModel builds the model a matrix row describes: a fresh
// fake host with the scripted snapshot (or no host at all), the startup splash
// stripped and the terminal sized so View paints a real frame.
func buildProgramStatusModel(t *testing.T, c programStatusCase) (Model, *statusCountingHost) {
	t.Helper()
	t.Setenv("PIGO_HOME", t.TempDir())
	if c.noHost {
		m := newBareModel(Options{})
		stripBanner(&m)
		m = apply(t, m, tea.WindowSizeMsg{Width: 100, Height: 30})
		if c.setup != nil {
			c.setup(&m)
		}
		return m, nil
	}
	fh := &fakeHost{}
	if c.snap != nil {
		fh.snapshot = *c.snap
	}
	host := &statusCountingHost{fakeHost: fh}
	m := NewModel(Options{}, host, nil, nil)
	stripBanner(&m)
	m = apply(t, m, tea.WindowSizeMsg{Width: 100, Height: 30})
	if c.setup != nil {
		c.setup(&m)
	}
	return m, host
}

// pendingPermission is a permission panel stopped on a side-effect tool call.
// The channels are never closed: nothing reads them in these tests, and a
// leaked channel costs nothing a goroutine would.
func pendingPermission() *permissionPrompt {
	return newPermissionPrompt(agenthost.PermissionRequest{
		CallID:       "call-1",
		ToolName:     "shell",
		InputPreview: "rm -rf build/",
		Cwd:          "/home/dev/project",
	}, make(chan agenthost.PermissionDecision, 1), make(chan struct{}))
}

// pendingAsk is a question panel waiting for a typed answer.
func pendingAsk() *askPrompt {
	return newAskPrompt([]agentcore.AskQuestion{
		{Question: "Deploy now?", Options: []string{"yes", "no"}},
	}, make(chan agentcore.AskResponse, 1))
}

// assertProgramStatus checks every field of one report: the protocol identity
// fields, the mapping's answer, and the fields the baseline deliberately leaves
// unset (no progress, no error state, root record).
func assertProgramStatus(t *testing.T, label string, ps *tea.ProgramStatus, wantState tea.ProgramState, wantKind tea.ProgramStatusKind, wantMsg string) {
	t.Helper()
	if ps == nil {
		t.Fatalf("%s: programStatus() = nil, want a report", label)
	}
	if ps.State != wantState {
		t.Errorf("%s: State = %q, want %q", label, ps.State, wantState)
	}
	if ps.Kind != wantKind {
		t.Errorf("%s: Kind = %q, want %q", label, ps.Kind, wantKind)
	}
	if ps.Message != wantMsg {
		t.Errorf("%s: Message = %q, want %q", label, ps.Message, wantMsg)
	}
	if ps.App != "pigo" {
		t.Errorf("%s: App = %q, want %q", label, ps.App, "pigo")
	}
	if ps.Title != "pigo" {
		t.Errorf("%s: Title = %q, want %q", label, ps.Title, "pigo")
	}
	if ps.ID != "" {
		t.Errorf("%s: ID = %q, want the root record (empty)", label, ps.ID)
	}
	if ps.HasProgress {
		t.Errorf("%s: HasProgress = true, want false (none of these states has a percentage)", label)
	}
	if ps.Progress != 0 {
		t.Errorf("%s: Progress = %d, want 0", label, ps.Progress)
	}
	if ps.State == tea.ProgramStateError {
		t.Errorf("%s: State = error, which the baseline never reports", label)
	}
	// A kind is only meaningful with blocked; anywhere else it would be a
	// contradiction the terminal has to resolve.
	if ps.Kind != "" && ps.State != tea.ProgramStateBlocked {
		t.Errorf("%s: Kind = %q with State = %q, want no kind outside blocked", label, ps.Kind, ps.State)
	}
	// The report must serialize: an invalid state/ID/App makes x/ansi return an
	// empty sequence, which would silently drop the record on the terminal.
	seq := ansi.SetProgramStatus(*ps)
	if seq == "" {
		t.Errorf("%s: ansi.SetProgramStatus(%+v) = \"\", want a reportable sequence", label, *ps)
	}
	if !strings.HasPrefix(seq, "\x1b]7501;state="+string(wantState)) {
		t.Errorf("%s: sequence = %q, want the OSC 7501 prefix with state=%s", label, seq, wantState)
	}
}

// programStatusMatrix is the priority table of spec-acp-osc §6.2, one row per
// condition, plus the rows that pin the precedence between them.
func programStatusMatrix() []programStatusCase {
	return []programStatusCase{
		// --- row 6: idle ---------------------------------------------------
		{name: "no host, idle", noHost: true,
			wantState: tea.ProgramStateIdle, wantMsg: programStatusMsgReady},
		{name: "host idle", snap: &agenthost.Snapshot{Operation: agenthost.OpIdle, InputQueueable: true},
			wantState: tea.ProgramStateIdle, wantMsg: programStatusMsgReady},

		// --- row 5: working ------------------------------------------------
		{name: "no host, running", noHost: true,
			setup:     func(m *Model) { m.running = true },
			wantState: tea.ProgramStateWorking, wantMsg: programStatusMsgWorking},
		{name: "running flag", snap: &agenthost.Snapshot{Operation: agenthost.OpIdle, InputQueueable: true},
			setup:     func(m *Model) { m.running = true },
			wantState: tea.ProgramStateWorking, wantMsg: programStatusMsgWorking},
		{name: "snapshot busy", snap: &agenthost.Snapshot{Operation: agenthost.OpIdle, Busy: true},
			wantState: tea.ProgramStateWorking, wantMsg: programStatusMsgWorking},
		{name: "snapshot shell busy", snap: &agenthost.Snapshot{Operation: agenthost.OpIdle, ShellBusy: true},
			wantState: tea.ProgramStateWorking, wantMsg: programStatusMsgWorking},
		{name: "background sub-agent", snap: &agenthost.Snapshot{Operation: agenthost.OpIdle, InputQueueable: true},
			setup: func(m *Model) {
				m.subagents.add("task-1", "inspect parser", time.Now())
			},
			wantState: tea.ProgramStateWorking, wantMsg: programStatusMsgWorking},
		{name: "background sub-agent while idle and not running", snap: &agenthost.Snapshot{},
			setup: func(m *Model) {
				m.subagents.add("job-7", "watch build", time.Now())
				m.running = false
			},
			wantState: tea.ProgramStateWorking, wantMsg: programStatusMsgWorking},

		// --- row 2: blocked, permission ------------------------------------
		{name: "permission panel", snap: &agenthost.Snapshot{Operation: agenthost.OpIdle, InputQueueable: true},
			setup:     func(m *Model) { m.permission = pendingPermission() },
			wantState: tea.ProgramStateBlocked, wantKind: tea.ProgramStatusKindPermission, wantMsg: programStatusMsgPermission},
		{name: "no host, permission panel", noHost: true,
			setup:     func(m *Model) { m.permission = pendingPermission() },
			wantState: tea.ProgramStateBlocked, wantKind: tea.ProgramStatusKindPermission, wantMsg: programStatusMsgPermission},

		// --- row 3: blocked, question --------------------------------------
		{name: "question panel", snap: &agenthost.Snapshot{Operation: agenthost.OpIdle, InputQueueable: true},
			setup:     func(m *Model) { m.ask = pendingAsk() },
			wantState: tea.ProgramStateBlocked, wantKind: tea.ProgramStatusKindQuestion, wantMsg: programStatusMsgQuestion},

		// --- row 4: blocked, compaction gate -------------------------------
		{name: "host attempts-between gate", snap: &agenthost.Snapshot{
			Operation:           agenthost.OpAttemptsBetween,
			InputQueueable:      true,
			CompactOwnsKeyboard: true,
			Gate:                agenthost.GateSnapshot{Active: true, Attempt: 1, LastErr: "boom"},
		}, wantState: tea.ProgramStateBlocked, wantMsg: programStatusMsgCompaction},
		{name: "host gate owns keyboard without an attempt", snap: &agenthost.Snapshot{
			Operation:           agenthost.OpIdle,
			CompactOwnsKeyboard: true,
		}, wantState: tea.ProgramStateBlocked, wantMsg: programStatusMsgCompaction},
		{name: "front-end manual compact waiting for retry", snap: &agenthost.Snapshot{Operation: agenthost.OpIdle},
			setup: func(m *Model) {
				m.compacting = compactState{active: true, attempt: 2, lastErr: "boom"}
				m.running = false
			},
			wantState: tea.ProgramStateBlocked, wantMsg: programStatusMsgCompaction},
		{name: "front-end auto compact waiting after the run ended", snap: &agenthost.Snapshot{Operation: agenthost.OpIdle},
			setup: func(m *Model) {
				m.compacting = compactState{active: true, automatic: true, attempt: 1, lastErr: "boom"}
				m.running = false
			},
			wantState: tea.ProgramStateBlocked, wantMsg: programStatusMsgCompaction},

		// --- row 4 vs row 5: an attempt in flight is work, not a block -----
		{name: "host compact attempt in flight", snap: &agenthost.Snapshot{
			Operation:           agenthost.OpCompactAttempt,
			Busy:                true,
			InputQueueable:      true,
			CompactOwnsKeyboard: true,
			Gate:                agenthost.GateSnapshot{Active: true, Attempt: 1},
		}, wantState: tea.ProgramStateWorking, wantMsg: programStatusMsgWorking},
		{name: "host auto-compact attempt in flight", snap: &agenthost.Snapshot{
			Operation:      agenthost.OpAutoCompact,
			Busy:           true,
			Running:        true,
			InputQueueable: true,
			Gate:           agenthost.GateSnapshot{Active: true, Automatic: true, Attempt: 2},
		}, setup: func(m *Model) { m.compacting.lastErr = "boom" },
			wantState: tea.ProgramStateWorking, wantMsg: programStatusMsgWorking},
		{name: "front-end manual compact attempt in flight", snap: &agenthost.Snapshot{Operation: agenthost.OpIdle},
			setup: func(m *Model) {
				m.compacting = compactState{active: true, attempt: 1}
				m.running = true
			},
			wantState: tea.ProgramStateWorking, wantMsg: programStatusMsgWorking},
		{name: "front-end auto compact with its run still active", snap: &agenthost.Snapshot{Operation: agenthost.OpIdle},
			setup: func(m *Model) {
				m.compacting = compactState{active: true, automatic: true, attempt: 1}
				m.running = true
			},
			wantState: tea.ProgramStateWorking, wantMsg: programStatusMsgWorking},

		// --- row 1: done ---------------------------------------------------
		{name: "quitting", snap: &agenthost.Snapshot{Operation: agenthost.OpIdle},
			setup:     func(m *Model) { m.quitting = true },
			wantState: tea.ProgramStateDone, wantMsg: programStatusMsgClosed},
		{name: "no host, quitting", noHost: true,
			setup:     func(m *Model) { m.quitting = true },
			wantState: tea.ProgramStateDone, wantMsg: programStatusMsgClosed},

		// --- precedence ----------------------------------------------------
		{name: "quitting beats permission, question and running", snap: &agenthost.Snapshot{Operation: agenthost.OpPrompt, Busy: true},
			setup: func(m *Model) {
				m.permission = pendingPermission()
				m.ask = pendingAsk()
				m.running = true
				m.quitting = true
			},
			wantState: tea.ProgramStateDone, wantMsg: programStatusMsgClosed},
		{name: "permission beats question", snap: &agenthost.Snapshot{Operation: agenthost.OpIdle},
			setup: func(m *Model) {
				m.permission = pendingPermission()
				m.ask = pendingAsk()
			},
			wantState: tea.ProgramStateBlocked, wantKind: tea.ProgramStatusKindPermission, wantMsg: programStatusMsgPermission},
		{name: "question beats the compaction gate", snap: &agenthost.Snapshot{
			Operation: agenthost.OpAttemptsBetween, CompactOwnsKeyboard: true,
		}, setup: func(m *Model) { m.ask = pendingAsk() },
			wantState: tea.ProgramStateBlocked, wantKind: tea.ProgramStatusKindQuestion, wantMsg: programStatusMsgQuestion},
		{name: "compaction gate beats running", snap: &agenthost.Snapshot{
			Operation: agenthost.OpAttemptsBetween, CompactOwnsKeyboard: true, InputQueueable: true,
		}, setup: func(m *Model) { m.running = true },
			wantState: tea.ProgramStateBlocked, wantMsg: programStatusMsgCompaction},
	}
}

// TestProgramStatusMatrix walks the spec-acp-osc §6.2 priority table: every
// condition in it, plus the rows that prove precedence, asserted on the whole
// report (see assertProgramStatus) and on the frame's View.
//
// It also proves the mapping is per-frame cheap in the one way a test can: the
// host it reads is a statusCountingHost, and no row may have sampled
// SubAgentsSnapshot — the report must come from the model's own panel.
func TestProgramStatusMatrix(t *testing.T) {
	for _, c := range programStatusMatrix() {
		c := c
		t.Run(c.name, func(t *testing.T) {
			m, host := buildProgramStatusModel(t, c)
			// pendingPermission needs a *testing.T; the setup closures capture
			// the one the subtest runs under.
			assertProgramStatus(t, c.name, m.programStatus(), c.wantState, c.wantKind, c.wantMsg)

			if host != nil && host.subAgentSamples != 0 {
				t.Errorf("%s: SubAgentsSnapshot called %d times, want 0 (the report reads m.subagents.active())",
					c.name, host.subAgentSamples)
			}

			// programStatus is pure: calling it again must yield an equal value
			// (and a fresh report — the renderer keeps the previous frame's).
			first, second := m.programStatus(), m.programStatus()
			if first == nil || second == nil || first == second || *first != *second {
				t.Errorf("%s: programStatus is not stable across calls: %+v vs %+v", c.name, first, second)
			}

			view := m.View()
			assertProgramStatus(t, c.name+" (View)", view.ProgramStatus, c.wantState, c.wantKind, c.wantMsg)
			if view.ProgramResume != nil {
				t.Errorf("%s: View().ProgramResume = %+v, want nil (OSC 7577 is not reported yet)", c.name, view.ProgramResume)
			}
			if view.ProgressBar != nil {
				t.Errorf("%s: View().ProgressBar = %+v, want nil (OSC 9;4 is not in the baseline)", c.name, view.ProgressBar)
			}
			if !view.AltScreen {
				t.Errorf("%s: View().AltScreen = false, want true", c.name)
			}
			if c.wantState == tea.ProgramStateDone {
				// The quitting frame paints nothing: only the status reports that
				// the program is going away.
				if view.Content != "" {
					t.Errorf("%s: quitting View().Content = %q, want empty", c.name, view.Content)
				}
				return
			}
			if view.MouseMode != tea.MouseModeCellMotion {
				t.Errorf("%s: View().MouseMode = %v, want MouseModeCellMotion", c.name, view.MouseMode)
			}
			if view.Content == "" {
				t.Errorf("%s: View().Content is empty on a live frame", c.name)
			}
		})
	}
}

// TestProgramStatusOperationRows pins the maintenance / compaction half of row 5
// one operation at a time: each of the nine operations that mean "the host is
// doing something" reports working even when the model's own running flag has
// not caught up, because a snapshot read right after attaching has no frame
// history behind it.
func TestProgramStatusOperationRows(t *testing.T) {
	working := []agenthost.Operation{
		agenthost.OpPrompt,
		agenthost.OpAutoCompact,
		agenthost.OpCompactAttempt,
		agenthost.OpReload,
		agenthost.OpAutoReload,
		agenthost.OpRebuild,
		agenthost.OpMCP,
		agenthost.OpFetch,
		agenthost.OpNewResume,
	}
	for _, op := range working {
		op := op
		t.Run(string(op), func(t *testing.T) {
			m, _ := buildProgramStatusModel(t, programStatusCase{
				snap: &agenthost.Snapshot{Operation: op, Busy: true, InputQueueable: true},
				// Clear what attaching to the host adopted, so the assertion is
				// about the operation alone and not about m.running.
				setup: func(m *Model) {
					m.running = false
					m.compacting = compactState{}
				},
			})
			assertProgramStatus(t, string(op), m.programStatus(),
				tea.ProgramStateWorking, "", programStatusMsgWorking)
		})
	}
	// The two operations that are NOT work: idle is row 6, attempts-between is
	// the compaction block of row 4. The complement is asserted so a future
	// operation added to the working set cannot quietly swallow either.
	for _, op := range []agenthost.Operation{agenthost.OpIdle, agenthost.OpAttemptsBetween} {
		op := op
		t.Run("not-work/"+string(op), func(t *testing.T) {
			m, _ := buildProgramStatusModel(t, programStatusCase{
				snap:  &agenthost.Snapshot{Operation: op, InputQueueable: true},
				setup: func(m *Model) { m.running = false; m.compacting = compactState{} },
			})
			if got := m.programStatus().State; got == tea.ProgramStateWorking {
				t.Errorf("operation %q reported working; want idle or blocked", op)
			}
		})
	}
}

// TestProgramStatusNeverSamplesSubAgents pins the F-16 performance contract:
// a per-frame status report must not reach Host.SubAgentsSnapshot. The model's
// panel already carries the live children (refreshed on the frame clock), so
// the report reads its length — and the counting host proves the registry was
// never touched, in every state, from both programStatus() and View().
func TestProgramStatusNeverSamplesSubAgents(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	host := &statusCountingHost{fakeHost: &fakeHost{snapshot: agenthost.Snapshot{
		Operation: agenthost.OpIdle, InputQueueable: true,
	}}}
	m := NewModel(Options{}, host, nil, nil)
	stripBanner(&m)
	m = apply(t, m, tea.WindowSizeMsg{Width: 100, Height: 30})
	// A live background sub-agent: the row the report must see without asking
	// the registry for it.
	m.subagents.add("job-1", "watch build", time.Now())
	if m.subagents.active() == 0 {
		t.Fatal("fixture has no active sub-agent row")
	}

	states := []struct {
		name  string
		apply func()
		reset func()
	}{
		{"subagent only", func() {}, func() {}},
		{"running", func() { m.running = true }, func() { m.running = false }},
		{"permission", func() { m.permission = pendingPermission() }, func() { m.permission = nil }},
		{"question", func() { m.ask = pendingAsk() }, func() { m.ask = nil }},
		{"compaction", func() { m.compacting = compactState{active: true, attempt: 1} }, func() { m.compacting = compactState{} }},
		{"quitting", func() { m.quitting = true }, func() { m.quitting = false }},
	}
	for _, s := range states {
		s.apply()
		if ps := m.programStatus(); ps == nil {
			t.Fatalf("%s: programStatus() = nil", s.name)
		}
		_ = m.View()
		if host.subAgentSamples != 0 {
			t.Errorf("%s: SubAgentsSnapshot sampled %d times, want 0", s.name, host.subAgentSamples)
		}
		s.reset()
	}

	// The sub-agent row is what makes the idle snapshot working: without the
	// panel read the state would be idle, so the assertion above is load-bearing.
	m.subagents = subagentPanel{}
	m.subagents.add("job-2", "watch build", time.Now())
	if got := m.programStatus().State; got != tea.ProgramStateWorking {
		t.Errorf("with an active sub-agent row and an idle host: State = %q, want working", got)
	}
}

// TestProgramStatusCarriesNoSessionText pins the privacy half of spec §6.2: the
// report's Title and Message are fixed strings, so a prompt, a command, a path
// or a credential in the session can never reach the terminal's status chrome
// (which outlives the process, because a done record is not cleared on exit).
func TestProgramStatusCarriesNoSessionText(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	host := &statusCountingHost{fakeHost: &fakeHost{snapshot: agenthost.Snapshot{
		Operation: agenthost.OpIdle, InputQueueable: true,
	}}}
	m := NewModel(Options{}, host, nil, nil)
	stripBanner(&m)
	m = apply(t, m, tea.WindowSizeMsg{Width: 100, Height: 30})

	const (
		promptMarker  = "summarize /home/dev/private-project/secrets.txt"
		commandMarker = "curl -H 'Authorization: Bearer sk-live-secret-token' https://api.example.test"
		pathMarker    = "/home/dev/private-project"
		credMarker    = "sk-live-secret-token"
	)
	// The session is full of things that must not leak: a typed prompt, a
	// transcript turn, a pending permission whose preview is a shell command and
	// a pending question.
	m = typeText(t, m, promptMarker)
	m.transcript.addUser(promptMarker)
	reply := make(chan agenthost.PermissionDecision, 1)
	settled := make(chan struct{})
	t.Cleanup(func() { close(settled) })
	m.permission = newPermissionPrompt(agenthost.PermissionRequest{
		CallID: "call-1", ToolName: "shell", InputPreview: commandMarker, Cwd: pathMarker,
	}, reply, settled)
	m.ask = newAskPrompt([]agentcore.AskQuestion{
		{Question: promptMarker, Options: []string{"yes", "no"}},
	}, make(chan agentcore.AskResponse, 1))

	// Walk the states the model can reach from here and check every one.
	steps := []struct {
		name  string
		apply func()
		reset func()
	}{
		{"permission", func() {}, func() { m.permission = nil }},
		{"question", func() {}, func() { m.ask = nil }},
		{"working", func() { m.running = true }, func() { m.running = false }},
		{"idle", func() {}, func() {}},
		{"done", func() { m.quitting = true }, func() { m.quitting = false }},
	}
	for _, s := range steps {
		s.apply()
		ps := m.programStatus()
		if ps == nil {
			t.Fatalf("%s: programStatus() = nil", s.name)
		}
		// The fixed fields are exact, not merely filtered: a future change that
		// started building a message from session state would fail here.
		if ps.Title != "pigo" {
			t.Errorf("%s: Title = %q, want the constant %q", s.name, ps.Title, "pigo")
		}
		if ps.App != "pigo" || ps.ID != "" {
			t.Errorf("%s: App/ID = %q/%q, want %q/empty", s.name, ps.App, ps.ID, "pigo")
		}
		if !isFixedProgramStatusMessage(ps.Message) {
			t.Errorf("%s: Message = %q, want one of the fixed status messages", s.name, ps.Message)
		}
		// Neither the fields nor the sequence the renderer writes may carry any
		// of the session's text.
		seq := ansi.SetProgramStatus(*ps)
		for _, marker := range []string{promptMarker, commandMarker, pathMarker, credMarker, "Authorization", "Bearer"} {
			if strings.Contains(ps.Title, marker) || strings.Contains(ps.Message, marker) || strings.Contains(seq, marker) {
				t.Errorf("%s: report carries session text %q: title=%q msg=%q seq=%q",
					s.name, marker, ps.Title, ps.Message, seq)
			}
		}
		s.reset()
	}
}

// isFixedProgramStatusMessage reports whether msg is one of the constant
// descriptions the mapping may carry.
func isFixedProgramStatusMessage(msg string) bool {
	for _, fixed := range []string{
		programStatusMsgClosed,
		programStatusMsgPermission,
		programStatusMsgQuestion,
		programStatusMsgCompaction,
		programStatusMsgWorking,
		programStatusMsgReady,
	} {
		if msg == fixed {
			return true
		}
	}
	return false
}

// TestProgramStatusPointerIsFreshPerCall pins the purity of the mapping at the
// one place Go can observe it: each call allocates its own report, so a value
// the renderer keeps (it compares the previous frame against the current one)
// can never be mutated from under it by the next frame.
func TestProgramStatusPointerIsFreshPerCall(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	m := newBareModel(Options{})
	stripBanner(&m)
	first := m.programStatus()
	second := m.programStatus()
	if first == second {
		t.Fatal("programStatus returned the same pointer twice, want a fresh report per frame")
	}
	if first == nil || second == nil || *first != *second {
		t.Fatalf("programStatus reports differ across calls: %+v vs %+v", first, second)
	}
	first.Message = "mutated"
	if got := m.programStatus().Message; got != programStatusMsgReady {
		t.Errorf("mutating a returned report changed the next frame's Message to %q, want %q",
			got, programStatusMsgReady)
	}
}

// TestViewProgramStatusQuittingPath pins the quitting branch of View: the
// program status says done, the resume record is explicitly cleared (Bubble Tea
// keeps the last non-nil one across exit unless the last view is nil), and the
// content stays empty so the alt-screen tears down without painting again.
func TestViewProgramStatusQuittingPath(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	m := newBareModel(Options{})
	stripBanner(&m)
	m = apply(t, m, tea.WindowSizeMsg{Width: 100, Height: 30})
	if m.View().Content == "" {
		t.Fatal("a live frame should paint content; the quitting assertions below would be vacuous")
	}

	m.quitting = true
	view := m.View()
	if view.Content != "" {
		t.Errorf("quitting View().Content = %q, want empty", view.Content)
	}
	if !view.AltScreen {
		t.Error("quitting View().AltScreen = false, want true")
	}
	if view.MouseMode != tea.MouseModeNone {
		t.Errorf("quitting View().MouseMode = %v, want MouseModeNone (the frame paints nothing)", view.MouseMode)
	}
	if view.ProgramStatus == nil {
		t.Fatal("quitting View().ProgramStatus = nil, want the done report")
	}
	if view.ProgramStatus.State != tea.ProgramStateDone {
		t.Errorf("quitting View().ProgramStatus.State = %q, want %q", view.ProgramStatus.State, tea.ProgramStateDone)
	}
	if view.ProgramStatus.Message != programStatusMsgClosed {
		t.Errorf("quitting View().ProgramStatus.Message = %q, want %q", view.ProgramStatus.Message, programStatusMsgClosed)
	}
	if ps := m.programStatus(); view.ProgramStatus != nil && *view.ProgramStatus != *ps {
		t.Errorf("quitting View().ProgramStatus = %+v, want the same report as programStatus() = %+v", *view.ProgramStatus, *ps)
	}
	if view.ProgramResume != nil {
		t.Errorf("quitting View().ProgramResume = %+v, want nil (clear the record)", view.ProgramResume)
	}
	if view.ProgressBar != nil {
		t.Errorf("quitting View().ProgressBar = %+v, want nil", view.ProgressBar)
	}
}

// TestViewProgramStatusNormalPath pins the other View branch: the frame keeps
// its content, alt-screen and mouse semantics (OSC fields are additive), and
// carries the report for whatever state the model is in.
func TestViewProgramStatusNormalPath(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	m := newBareModel(Options{})
	stripBanner(&m)
	m = apply(t, m, tea.WindowSizeMsg{Width: 100, Height: 30})

	view := m.View()
	if !view.AltScreen || view.MouseMode != tea.MouseModeCellMotion {
		t.Errorf("View() AltScreen=%v MouseMode=%v, want true/CellMotion", view.AltScreen, view.MouseMode)
	}
	if view.Content == "" {
		t.Error("View().Content is empty, want the rendered shell")
	}
	if view.ProgramStatus == nil {
		t.Fatal("View().ProgramStatus = nil, want a report on every frame")
	}
	if *view.ProgramStatus != *m.programStatus() {
		t.Errorf("View().ProgramStatus = %+v, want the same report as programStatus() = %+v",
			*view.ProgramStatus, *m.programStatus())
	}
	if view.ProgramStatus.State != tea.ProgramStateIdle {
		t.Errorf("fresh model View().ProgramStatus.State = %q, want idle", view.ProgramStatus.State)
	}
	if view.ProgramResume != nil {
		t.Errorf("View().ProgramResume = %+v, want nil at B1", view.ProgramResume)
	}
	if view.ProgressBar != nil {
		t.Errorf("View().ProgressBar = %+v, want nil", view.ProgressBar)
	}

	// The content is unchanged by the report: the same model renders the same
	// frame whether or not the status is attached.
	if got := stripANSI(view.Content); !strings.Contains(got, "pigo") {
		t.Errorf("View().Content lost the status bar: %q", got)
	}
}
