package agenthost

import "strings"

// This file implements the host-side admission predicates behind Invoke
// (spec-tui-host-split §4.3 "invokeGate", §4.4 gate, §4.7): which slash
// commands a derived state admits, and whether a command mutates host state.
//
// They live in the host, not the front-end, for one reason: only the host knows
// the derived state the answers depend on (a run in flight and its phase, a
// maintenance op and its kind, the compaction gate, a report window, /sh). A
// front-end keeps no copy of those rules, so the two cannot drift.
//
// Three predicates, three different questions:
//
//   - commandWrites: would this command write host state? Used only for the
//     report-window downgrade (a report reads the registry, telemetry and store
//     off-lock, so a write during one would race it).
//   - compactingAllows: the allow-list of the two compaction states, which is
//     deliberately its own list (a compacting session keeps /help and — between
//     two attempts — the read-only reports and a /compact retry).
//   - idleOnly: the commands that need an idle context while a run is in
//     flight. It applies only to prompt/auto-compact; the compaction states are
//     decided by compactingAllows.
//
// invokeGate is the single entry: one critical section decides all of them, so
// a state change between two checks cannot admit a command that then runs in a
// state it was refused for.
//
// One deliberate difference from the spec's sketch: idleOnly is evaluated in
// invokeGate rather than in dispatchCommand. The spec puts the check just after
// a dispatch-table hit, which covers only the commands whose work the host does
// itself; /model, /think and the template commands are resolved by the temporary
// registry, and a /model typed mid-run must be admitted (it writes only the
// desired configuration), while a /status typed mid-run must not read a message
// list the run owns. Deciding it here covers both paths with one rule and keeps
// it in the same critical section as the closing/report/compaction checks, so
// there is no window between two admission decisions.

// commandWrites reports whether a slash line mutates host state (spec §4.3).
//
// Writes: /model /think /effect /mcp /new /resume /reload /rebuild /compact
// /trust /sh and /models fetch. Reads (false): /models, /status, /session,
// /memory, /perf, /help, /exit and unknown lines.
//
// /trust is a write because it changes the trust store, which the snapshot
// reports. /sh is a write because it mutates the shared shell state (variables,
// cwd, functions) and blocks for up to two minutes. /models itself is a read;
// only its fetch form writes the desired catalog.
func commandWrites(line string) bool {
	name, rest := splitSlash(line)
	switch name {
	case "model", "think", "effect", "mcp", "new", "resume", "reload", "rebuild", "compact", "trust", "sh":
		return true
	case "models":
		return rest == "fetch"
	}
	return false
}

// compactingAllows reports whether a slash command line is admitted in a
// compaction state: attemptInFlight is the compact-attempt state (an attempt is
// running), !attemptInFlight is attempts-between (the sticky gate after a failed
// or cancelled attempt).
//
// /help (and /exit /quit, which the front-end handles locally) are always
// admitted. The read-only reports and /compact are admitted between attempts
// only: /compact there is the retry, and while an attempt is running there is
// nothing to retry. Everything else is refused in both states.
//
// The name is lower-cased here, unlike the command matching itself: this
// predicate asks "which command is this", and the sticky compacting state this
// was lifted from folded case, so /HELP stays admitted while compacting.
func CompactingAllows(line string, attemptInFlight bool) bool {
	name, _ := splitSlash(line)
	switch strings.ToLower(name) {
	case "exit", "quit", "help":
		return true
	case "status", "session", "memory", "perf", "compact", "reload", "model", "think":
		return !attemptInFlight
	}
	return false
}

// compactingAllows is retained for same-package tests and callers.
func compactingAllows(line string, attemptInFlight bool) bool {
	return CompactingAllows(line, attemptInFlight)
}

// idleOnlyCommands are the commands that need an idle context while a run is in
// flight: they read or rewrite what the run owns (the message list, the tool
// registry, the binding). /model, /think, /effect, /trust, /jobs, /sh, /help and
// /models are not on the list: they either write only the desired configuration
// (taking effect on the next run) or touch nothing the run holds.
var idleOnlyCommands = map[string]bool{
	"mcp":     true,
	"memory":  true,
	"status":  true,
	"perf":    true,
	"session": true,
	"compact": true,
	"rebuild": true,
	"reload":  true,
	"resume":  true,
	"new":     true,
}

// idleOnly reports whether line is one of the commands that need an idle
// context. It is consulted only while a run is in flight (prompt or
// auto-compact); the two compaction states are decided by compactingAllows.
func idleOnly(line string) bool {
	name, _ := splitSlash(line)
	return idleOnlyCommands[name]
}

// invokeGate decides whether one slash line may run right now, in one critical
// section, and returns a release function the caller defers. It never leases a
// report window: a write command that takes the maintenance slot checks
// reporting itself, and leasing here would make /compact, /reload, /rebuild,
// /mcp or /models fetch refuse themselves as "a report is in flight".
//
// The cases are ordered so the strongest reason wins, which is what makes the
// error a front-end prints meaningful: a closing host answers ErrClosed even for
// a read-only command, and /sh in flight refuses writes before the report
// window is even considered.
func (h *agentHost) invokeGate(line string) (release func(), err error) {
	h.stateMu.Lock()
	defer h.stateMu.Unlock()
	switch {
	case h.closing:
		return nil, ErrClosed
	case h.shell != nil && commandWrites(line):
		// A /sh in flight owns the shared shell; only commands that write host
		// state are refused, so /help, /models, /status and /jobs keep working.
		return nil, ErrBusy
	case h.maint != nil && h.maint.kind != maintCompactAttempt:
		// reload / auto-reload / rebuild / mcp / fetch / new-resume and the
		// auto-reload are not receiving commands at all.
		return nil, ErrBusy
	case h.maint != nil || (h.gate.Active && h.run == nil):
		// The two compaction states, and only they, use the allow-list.
		// attemptInFlight is decided by the maintenance kind alone: the gate's
		// Attempt counter survives a failure, so it cannot stand in for it.
		inFlight := h.maint != nil && h.maint.kind == maintCompactAttempt
		if !compactingAllows(line, inFlight) {
			return nil, ErrBusy
		}
	case h.run != nil && idleOnly(line):
		// prompt and auto-compact share this column: an auto-compaction
		// inherits the turn's context, so the run still owns the message list.
		// Only a run refuses here — the two compaction states were decided
		// above by compactingAllows, which is why this case sits last but one.
		return nil, ErrBusy
	case h.reporting > 0 && commandWrites(line):
		// A report is reading the registry, telemetry and store off-lock; a
		// write would race it. Read-only commands are unaffected.
		return nil, ErrBusy
	}
	// The release is a no-op for now. A future gate that leases a resource must
	// resume through maybeResumeLocked, never start a run on its own.
	return func() {}, nil
}
