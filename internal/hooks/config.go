// Package hooks implements pigo's user-extensible lifecycle hook system: a
// config-driven way to run shell commands at agent lifecycle points (tool
// calls, prompt submission, session start/end, etc.) without writing Go or
// compiling a plugin. It is a leaf package depending only on the standard
// library, so it can be composed into the runtime/cli layers without creating
// an import cycle.
//
// This file defines the configuration types and their validation. A hook is a
// single shell command; a matcher binds a group of hooks to an event (and,
// for tool events, a tool-name pattern); a HookSet maps each event type to its
// matchers. The types carry JSON tags so they can live directly in the layered
// config.json.
package hooks

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode"
)

// DefaultTimeoutSeconds is the per-hook execution timeout when HookConfig.Timeout
// is nil (FR-11). A slow or hung hook is killed after this many seconds and
// treated as a failure (fail-open for blocking hooks).
const DefaultTimeoutSeconds = 60

// CommandType is the only hook type supported in v1: a shell command. Other
// types (embedded script engines, WASM) are explicitly out of scope.
const CommandType = "command"

// HookConfig is a single hook command.
type HookConfig struct {
	Type    string `json:"type"`              // v1: fixed "command"
	Command string `json:"command"`           // handed to the system shell
	Timeout *int   `json:"timeout,omitempty"` // seconds; nil = DefaultTimeoutSeconds

	// Function names the shell function this hook calls, when it was declared as
	// one (a pigorc `PreToolUse() { ... }`) rather than as a command. It is not
	// serialized: only a pigorc can declare a function hook, so the resolved
	// config.json layers never carry one. It exists so a dispatcher can tell the
	// two kinds apart — a function hook has to run where that function was
	// defined, which is the session's shell.
	Function string `json:"-"`
}

// HookMatcherConfig binds a group of hooks to a matcher. An empty (or "*")
// matcher applies to every trigger of the event; otherwise it is matched
// against the tool name (see matcher.go).
type HookMatcherConfig struct {
	Matcher string       `json:"matcher,omitempty"`
	Hooks   []HookConfig `json:"hooks"`
}

// HookSet maps an event type (e.g. "PreToolUse") to its matcher list. It is
// the shape stored in a ConfigLayer and in the resolved Config.
type HookSet map[string][]HookMatcherConfig

// TimeoutSeconds returns the effective timeout for the hook: its own Timeout
// when set to a positive value, otherwise DefaultTimeoutSeconds. A non-positive
// override is ignored so a misconfigured 0/negative value cannot disable the
// timeout guard.
func (h HookConfig) TimeoutSeconds() int {
	if h.Timeout != nil && *h.Timeout > 0 {
		return *h.Timeout
	}
	return DefaultTimeoutSeconds
}

// Validate reports whether the hook is well-formed: the type must be "command"
// (empty is accepted and treated as "command" for convenience) and the command
// must be non-empty. An invalid hook is rejected at load time and skipped with
// a warning rather than executed.
func (h HookConfig) Validate() error {
	if h.Type != "" && h.Type != CommandType {
		return errors.New("hook type must be \"command\"")
	}
	if strings.TrimSpace(h.Command) == "" {
		return errors.New("hook command must not be empty")
	}
	return nil
}

// warnf writes a formatted warning to w when w is non-nil. Hook failures and
// misconfigurations are surfaced this way (mirroring plugin.EventNotifier's
// warnLog) so a bad hook never interrupts the agent.
func warnf(w io.Writer, format string, args ...any) {
	if w == nil {
		return
	}
	fmt.Fprintf(w, format, args...)
}

// AllEvents lists the lifecycle events a hook can subscribe to, in the order the
// user documentation presents them. A hook config keyed by any other name is a
// configuration mistake; CanonicalEvent is the tolerant lookup used by
// generators such as the pigorc Bash DSL.
var AllEvents = []string{
	"PreToolUse",
	"PostToolUse",
	"UserPromptSubmit",
	"Stop",
	"SubagentStop",
	"SessionStart",
	"SessionEnd",
	"PreCompact",
	"Notification",
}

// CanonicalEvent resolves an event name written in any of the accepted forms to
// its canonical spelling. Matching ignores case and separators, so
// "PreToolUse", "pretooluse" and "pre_tool_use" all resolve to "PreToolUse". It
// returns false for a name that is not a hook event.
func CanonicalEvent(name string) (string, bool) {
	norm := normalizeEventName(name)
	if norm == "" {
		return "", false
	}
	for _, ev := range AllEvents {
		if normalizeEventName(ev) == norm {
			return ev, true
		}
	}
	return "", false
}

// normalizeEventName lowercases s and drops underscores and hyphens, the
// normalization CanonicalEvent matches on.
func normalizeEventName(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch r {
		case '_', '-':
			continue
		case ' ', '\t':
			continue
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}
