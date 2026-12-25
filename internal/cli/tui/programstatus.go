// This file implements the terminal-facing program status report (OSC 7501,
// Program Status Protocol): a pure mapping from the model's own state and the
// host's published snapshot to one tea.ProgramStatus per frame, which View
// attaches to the alt-screen View Bubble Tea renders.
//
// The report is a summary for the terminal's tab/window UI, not a transcript:
// it says whether pigo is idle, working, waiting on the operator, or done, and
// nothing else. Title and Message are fixed strings — no prompt, file content,
// command, path or credential can ever reach them — and the mapping is
// read-only, so calling it from View neither changes state nor takes a host
// lock beyond the Snapshot read the frame already pays.
//
// Background sub-agents are read from the panel the model already maintains
// (m.subagents.active(), an O(1) length read) instead of sampling
// Host.SubAgentsSnapshot(): that call takes the host's state lock plus the job
// registry lock and deep-copies every child's block chain, which a per-frame
// status report must never do (spec-tui-host-split F-16). The registry is still
// sampled on the frame clock by refreshLiveChildren (subagent_jobs.go), so the
// panel — and therefore this report — stays current.
package tui

import (
	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agenthost"
)

const (
	// programStatusApp is the stable machine-readable program name the report
	// carries. It matches the x/ansi segment grammar ([A-Za-z0-9_.+-]{1,32}), so
	// the terminal keeps it in the record instead of dropping it.
	programStatusApp = "pigo"
	// programStatusTitle is the record's short human-readable label. It is a
	// constant on purpose: the title is shown on terminal chrome that outlives
	// the process (a done record is not cleared on exit), so it must not carry
	// anything about the session.
	programStatusTitle = "pigo"
)

// The fixed one-line descriptions the report carries per state. Every one of
// them is a constant: the terminal's program-status UI is not a place for user
// text, and a constant is the strongest way to prove none gets there.
const (
	programStatusMsgClosed     = "Session closed"
	programStatusMsgPermission = "Waiting for permission"
	programStatusMsgQuestion   = "Waiting for your answer"
	programStatusMsgCompaction = "Compaction needs attention"
	programStatusMsgWorking    = "Working"
	programStatusMsgReady      = "Ready"
)

// programStatus maps the model's state to the OSC 7501 report for this frame.
//
// It is pure: it reads the Model and m.snapshot() and writes nothing, so View
// can call it on every frame. The precedence is fixed (spec-acp-osc §6.2):
//
//  1. quitting                     → done     "Session closed"
//  2. a pending permission request → blocked  kind=permission
//  3. a pending question           → blocked  kind=question
//  4. the compaction gate waiting  → blocked  (no kind) "Compaction needs attention"
//  5. a run, maintenance, shell or background sub-agent in flight → working "Working"
//  6. otherwise                    → idle     "Ready"
//
// The root record (empty ID) is always the target: pigo is one program, not a
// tree of them. HasProgress stays false — none of these states has a percentage
// to report, and the protocol reads an unset flag as indeterminate. The error
// state is deliberately unused: a failed run leaves the TUI usable and the host
// idle, so reporting error would describe a dead program that is still running.
func (m Model) programStatus() *tea.ProgramStatus {
	state, kind, msg := m.programStatusFields()
	return &tea.ProgramStatus{
		State:   state,
		ID:      "", // the root record
		App:     programStatusApp,
		Kind:    kind,
		Title:   programStatusTitle,
		Message: msg,
	}
}

// programStatusFields resolves the (state, kind, message) triple the report is
// built from. Splitting it out keeps the priority table readable as one switch
// and keeps the kind out of the states that have none: a kind is only ever set
// alongside blocked, which is what the protocol requires.
func (m Model) programStatusFields() (state tea.ProgramState, kind tea.ProgramStatusKind, msg string) {
	// The first three states belong to the front-end alone: they are decided
	// without asking the host, so a blocked or quitting frame costs no snapshot
	// read at all.
	switch {
	case m.quitting:
		// The protocol does not clear the record on exit, so the last report is
		// what the terminal keeps showing: finish with done rather than leaving
		// working or blocked behind for a program that is gone.
		return tea.ProgramStateDone, "", programStatusMsgClosed
	case m.permission != nil:
		// A side-effect tool is blocked until the operator answers the panel.
		return tea.ProgramStateBlocked, tea.ProgramStatusKindPermission, programStatusMsgPermission
	case m.ask != nil:
		// The question tool is waiting for a typed answer.
		return tea.ProgramStateBlocked, tea.ProgramStatusKindQuestion, programStatusMsgQuestion
	}

	snap := m.snapshot()
	switch {
	case m.compactionNeedsAttention(snap):
		return tea.ProgramStateBlocked, "", programStatusMsgCompaction
	case m.running || snap.Busy || snap.ShellBusy ||
		operationIsWork(snap.Operation) || m.subagents.active() > 0:
		return tea.ProgramStateWorking, "", programStatusMsgWorking
	default:
		return tea.ProgramStateIdle, "", programStatusMsgReady
	}
}

// compactionNeedsAttention reports whether the compaction gate is holding the
// session and waiting for the operator — retry with Enter, or leave with Esc —
// rather than summarizing. It is the one blocked state with no kind, because
// the protocol's kinds (permission, question, auth) name things the operator
// answers, and this is a gate the operator retries or exits.
func (m Model) compactionNeedsAttention(snap agenthost.Snapshot) bool {
	// The host says so outright: the sticky gate, no attempt running.
	if snap.Operation == agenthost.OpAttemptsBetween {
		return true
	}
	// CompactOwnsKeyboard covers {compact-attempt, attempts-between}. With an
	// attempt in flight the gate is summarizing, which is work; without one it
	// is holding the session for the operator.
	if snap.CompactOwnsKeyboard && !compactOperationInFlight(snap.Operation) {
		return true
	}
	// The front-end's own sticky state gates the composer independently of the
	// snapshot (compactstate.go): a manual /compact that has not succeeded yet,
	// or a loop-owned auto-compaction whose run ended. An attempt in flight is
	// work — compactAttemptInFlight() is the front-end's own answer to "is one
	// running right now" — so only the waiting half is a block.
	return m.compactingOwnsKeyboard() && !m.compactAttemptInFlight()
}

// compactOperationInFlight reports whether the host's published operation is a
// compaction attempt actually summarizing.
func compactOperationInFlight(op agenthost.Operation) bool {
	return op == agenthost.OpCompactAttempt || op == agenthost.OpAutoCompact
}

// operationIsWork reports whether the host's published operation is a run, a
// compaction attempt, or maintenance — the operations that make the program
// "working" even when the model's own running flag has not caught up (a
// snapshot read right after attaching, or a remote adapter whose frames are in
// flight). OpIdle and OpAttemptsBetween are excluded: neither is work, and
// attempts-between is the compaction block handled before this check.
func operationIsWork(op agenthost.Operation) bool {
	switch op {
	case agenthost.OpPrompt, agenthost.OpAutoCompact, agenthost.OpCompactAttempt,
		agenthost.OpReload, agenthost.OpAutoReload, agenthost.OpRebuild,
		agenthost.OpMCP, agenthost.OpFetch, agenthost.OpNewResume:
		return true
	case agenthost.OpIdle, agenthost.OpAttemptsBetween:
		return false
	default:
		// An operation this build does not know about is something the host is
		// doing: reporting it as work is the honest answer, because idle would
		// claim the session is free.
		return op != ""
	}
}
