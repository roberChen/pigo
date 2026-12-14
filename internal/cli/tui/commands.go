// This file owns the UI's view of the host's command catalog: which entries the
// operator is offered, and what /help prints for them (spec-tui-host-split §4.3,
// §8 P5).
//
// The visible set is a projection, not the host's catalog: the shared registry
// exists for both front-ends, so it also carries the commands only the line REPL
// can run (/fork, /clone, /tree, /rewind, /export, /import, /copy, /dream,
// /goal, /btw). The TUI does not implement them, so it neither lists nor
// completes them; typing one is refused with "unsupported in the TUI" by the
// host's Invoke. Conversely two commands the TUI does implement (/rebuild,
// /memory) are not registry entries at all, so they are appended here.
//
// Both consumers read the projection, never the model's raw copy: the slash
// autocomplete popup (refreshMenu) and /help. Keeping them on one function is
// what makes "the commands the menu completes" and "the commands /help lists"
// the same set by construction rather than by discipline.
//
// The projection filters built-ins only. A dynamic command (a plugin command, a
// user template, a settings/CLI/project prompt template) passes through
// untouched: it is executed through the host's Invoke like any other, and
// dropping it here would silently remove an operator's own command from the
// menu and from /help.

package tui

import (
	"strings"

	"github.com/roberChen/pigo/internal/agenthost"
)

// builtinSourceLabel is the CommandInfo.SourceLabel the host stamps on a
// registry builtin. The projection keys off it: only builtins are filtered,
// everything else is a command the operator installed.
const builtinSourceLabel = "builtin"

// implementedByTUI is the set of registry builtins the TUI actually runs. Every
// other builtin in the host's catalog is a REPL-only entry and is dropped from
// the projection. The list is exhaustive on purpose — a builtin missing from it
// disappears from /help and completion, so TestVisibleCommands walks the real
// catalog and fails on any builtin that is in neither set.
var implementedByTUI = map[string]bool{
	"help":    true,
	"model":   true,
	"models":  true,
	"think":   true,
	"effect":  true,
	"skill":   true,
	"mcp":     true,
	"status":  true,
	"session": true,
	"perf":    true,
	"compact": true,
	"reload":  true,
	"resume":  true,
	"new":     true,
	"trust":   true,
	"sh":      true,
	"jobs":    true,
	"quit":    true,
	"exit":    true,
}

// tuiOnlyCommands are the commands the TUI implements but the shared registry
// does not know about: /rebuild and /memory are intercepted by the UI and by the
// host's dispatch table, and register nothing. They are metadata only — nothing
// here is injected into internal/cli/prompts, because that registry is shared
// with the REPL, whose /help must not grow two commands it cannot run either.
// TierLabel is "builtin" for the same reason SourceLabel is: these rows describe
// commands that ship with pigo, and /help prints the tier as the "(source: ...)"
// tail, so leaving it empty would print a blank source for the two rows.
var tuiOnlyCommands = []agenthost.CommandInfo{
	{Name: "rebuild", Description: "rebuild the conversation context", TierLabel: builtinSourceLabel, SourceLabel: builtinSourceLabel, TUIOnly: true},
	{Name: "memory", Description: "inspect persistent memory", TierLabel: builtinSourceLabel, SourceLabel: builtinSourceLabel, TUIOnly: true},
}

// visibleCommands returns the host's commands as the operator may see them: the
// builtins the TUI implements, every dynamic command, and the TUI-only entries
// appended at the end.
//
// The result is a fresh slice: a caller that sorts or truncates what it gets
// must not reorder the catalog the host published, and /status (which counts the
// full catalog through the host's own report) must not be affected by what the
// UI hides.
func visibleCommands(commands []agenthost.CommandInfo) []agenthost.CommandInfo {
	out := make([]agenthost.CommandInfo, 0, len(commands)+len(tuiOnlyCommands))
	for _, c := range commands {
		// Dynamic commands (plugin / user template / settings / CLI / project)
		// are always kept: they run through Invoke and were always listed.
		if c.SourceLabel != builtinSourceLabel || implementedByTUI[c.Name] {
			out = append(out, c)
		}
	}
	return append(out, tuiOnlyCommands...)
}

// renderCommandHelp formats the catalog the way the host's own /help formats its
// registry, one row per command:
//
//	/name <argument-hint> - description (source: <tier>)
//
// with the hint and the description omitted when the command has none. The shape
// is the REPL's (repl.formatHelpLine) on purpose: the two front-ends list the
// same catalog, so a line the operator reads in the TUI is the line the line
// REPL prints. The tier comes from CommandInfo.TierLabel, which the host
// pre-rendered — the UI never touches the runtime enum behind it.
func renderCommandHelp(commands []agenthost.CommandInfo) string {
	const head = "available commands:"
	var b strings.Builder
	b.WriteString(head)
	for _, c := range commands {
		b.WriteString("\n  /")
		b.WriteString(c.Name)
		if c.ArgumentHint != "" {
			b.WriteString(" ")
			b.WriteString(c.ArgumentHint)
		}
		if c.Description != "" {
			b.WriteString(" - ")
			b.WriteString(c.Description)
		}
		b.WriteString(" (source: ")
		b.WriteString(c.TierLabel)
		b.WriteString(")")
	}
	return b.String()
}
