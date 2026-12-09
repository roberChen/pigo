// This file implements the Dispatcher: for one event it matches the configured
// hooks, runs them in order via the Runner, and merges their outputs into a
// single HookDecision. It owns the fail-open policy (a hook that fails to run
// is warned about and skipped, never blocking the agent) and the PreToolUse
// short-circuit (the first block stops further hooks so a blocked call is not
// also rewritten).
package hooks

import (
	"context"
	"io"
	"strings"
	"sync"

	"github.com/roberChen/pigo/internal/sessionshell"
)

// EventPreToolUse is the one event whose first block short-circuits the rest of
// the chain. Declared here (rather than importing a shared constants file) so
// the hooks package stays a leaf; the string must match what callers dispatch.
const EventPreToolUse = "PreToolUse"

// Dispatcher runs the hooks configured for an event and merges their results.
// A nil *Dispatcher is a valid no-op (Dispatch returns an empty decision), so
// callers can hold a possibly-nil dispatcher without guarding every call.
type Dispatcher struct {
	// mu guards set, which a live configuration change replaces while the
	// session is running.
	mu      sync.RWMutex
	set     HookSet
	runner  *Runner
	warnLog io.Writer
}

// SetSet replaces the hook set the dispatcher matches against. It is how a hook
// added or removed by a configuration command in the running session takes
// effect: the next dispatch sees the new set, with no reassembly. A nil
// dispatcher is a no-op.
func (d *Dispatcher) SetSet(set HookSet) {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.set = set
	d.mu.Unlock()
}

// hookSet returns the current set.
func (d *Dispatcher) hookSet() HookSet {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.set
}

// DispatcherOption configures a Dispatcher at construction.
type DispatcherOption func(*Dispatcher)

// WithShell makes every hook command run on the session's shell, so a hook sees
// what the session exported and defined and what it leaves behind is there for
// the next command. Without it each command gets a throwaway shell.
func WithShell(sh *sessionshell.Shell) DispatcherOption {
	return func(d *Dispatcher) {
		if d != nil {
			d.runner.Session = sh
		}
	}
}

// NewDispatcher builds a dispatcher over the given hook set. It returns nil when
// the set is empty, so the common no-hooks case costs nothing and callers can
// treat nil as "hooks disabled" (FR-18). projectDir is where hook commands run;
// warnLog receives isolation warnings (may be nil).
func NewDispatcher(set HookSet, projectDir string, warnLog io.Writer, opts ...DispatcherOption) *Dispatcher {
	if len(set) == 0 {
		return nil
	}
	d := &Dispatcher{
		set:     set,
		runner:  &Runner{ProjectDir: projectDir, WarnLog: warnLog},
		warnLog: warnLog,
	}
	for _, opt := range opts {
		opt(d)
	}
	return d
}

// Dispatch runs every hook matching (eventType, toolName) in order and returns
// the merged decision. On a nil dispatcher or no matched hooks it returns the
// zero HookDecision. A hook that fails to run is warned about and skipped
// (fail-open, FR-15). For PreToolUse the first block stops the chain so a
// blocked call is not subsequently rewritten.
func (d *Dispatcher) Dispatch(ctx context.Context, eventType, toolName string, input HookInput) HookDecision {
	var dec HookDecision
	if d == nil {
		return dec
	}
	matched := d.hookSet().MatchHooks(eventType, toolName, d.warnLog)
	for _, h := range matched {
		out, err := d.runner.Run(ctx, h, input)
		if err != nil {
			warnf(d.warnLog, "pigo: hooks: %s: %v\n", eventType, err)
			continue // fail-open
		}
		if out.blocks() {
			dec.Block = true
			dec.Reason = joinNonEmpty(dec.Reason, out.Reason, "\n")
		}
		if out.AdditionalContext != "" {
			dec.AdditionalContext = joinNonEmpty(dec.AdditionalContext, out.AdditionalContext, "\n")
		}
		if len(out.UpdatedInput) > 0 {
			dec.UpdatedInput = out.UpdatedInput // last writer wins (§5.4)
		}
		if dec.Block && eventType == EventPreToolUse {
			break // blocked tool call is not also rewritten
		}
	}
	return dec
}

// joinNonEmpty joins a and b with sep, dropping empty operands so the result
// never has a leading or dangling separator.
func joinNonEmpty(a, b, sep string) string {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	switch {
	case a == "":
		return b
	case b == "":
		return a
	default:
		return a + sep + b
	}
}
