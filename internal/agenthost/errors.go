package agenthost

import (
	"errors"

	"github.com/roberChen/pigo/internal/agentcore"
)

// This file defines the sentinel errors of the host contract
// (spec-tui-host-split §6). Front-ends dispatch on them with errors.Is and pick
// their own wording; the host never formats a command name into an error and
// never prints one directly.
//
// ErrDetached is the exception: its authoritative definition lives in agentcore,
// because ToolSession.Recv returns it and a tool must be able to match it
// without importing the host. The name here is the very same value, not a
// second error that happens to read the same.
var (
	// ErrBusy means another operation owns the state this call needs: a run, a
	// maintenance operation, a report in flight, or a /sh holding the shell.
	ErrBusy = errors.New("agenthost: host is busy")
	// ErrClosed means the host is closing; queued work is discarded.
	ErrClosed = errors.New("agenthost: host is closed")
	// ErrCloseTimeout means Close gave up waiting for the operations it was
	// draining. The finalizer keeps running, so the host still converges.
	ErrCloseTimeout = errors.New("agenthost: close timed out")
	// ErrNotACommand means the line was not a slash command the host knows.
	// The caller keeps the concrete text it wants to show.
	ErrNotACommand = errors.New("agenthost: not a command")
	// ErrUnsupported means the command exists but this front-end does not
	// implement it (the REPL-only set).
	ErrUnsupported = errors.New("agenthost: unsupported in the TUI")
	// ErrAttached means a front-end already attached to that tool call.
	ErrAttached = errors.New("agenthost: tool call already attached")
	// ErrNoSuchCall means no tool call with that id is registered: it has
	// already ended, or was never announced.
	ErrNoSuchCall = errors.New("agenthost: no such tool call")
	// ErrModelUnresolvable means SetModel could not resolve the requested model
	// id (or provider) to anything runnable, or was handed an empty id. It is
	// returned as an error (not just a failure sentence) so a caller — the ACP
	// server's session/set_config_option, or the remote host's session.set_model
	// — can answer invalid-params instead of an internal error (spec-acp-osc
	// §3.11, §4.1). The command text path (/model <id>) still prints its own
	// sentence.
	ErrModelUnresolvable = errors.New("agenthost: model cannot be resolved")
	// ErrInvalidThinking means SetThinking was handed a value outside the seven
	// agentcore.ThinkingLevel values (or an empty one). It maps to invalid-params
	// (spec-acp-osc §3.11, §4.1).
	ErrInvalidThinking = errors.New("agenthost: invalid thinking level")
	// ErrOwnerDetached is the cancellation cause of an idle sub-agent report run
	// (a synthetic auto-run) stopped because the session owner detached before
	// it completed. It is surfaced on Done.Err and only ever cancels synthetic
	// auto-runs: a human run and a side thread's async children are untouched.
	ErrOwnerDetached = errors.New("agenthost: session owner detached")
)

// ErrDetached is the same value as agentcore.ErrDetached, re-exported so a
// front-end can match a detached tool session without importing agentcore's
// tool types. Do not replace this with a new errors.New: a second value would
// break errors.Is for every tool that matches the sentinel from its own side.
var ErrDetached = agentcore.ErrDetached

var (
	// Transcript lookup sentinels are the very same agentcore values, so a
	// caller can match errors across the local host and runtime without a
	// string comparison or a second, incompatible sentinel.
	ErrNoSuchSubAgent          = agentcore.ErrNoSuchSubAgent
	ErrTranscriptCursorExpired = agentcore.ErrTranscriptCursorExpired
	ErrTranscriptTooLarge      = agentcore.ErrTranscriptTooLarge

	// These two conditions belong to the optional host capability rather than
	// to a transcript registry, so agenthost owns their definitions.
	ErrTranscriptUnsupported = errors.New("agenthost: sub-agent transcript unsupported")
	ErrTranscriptForbidden   = errors.New("agenthost: sub-agent transcript forbidden")
)
