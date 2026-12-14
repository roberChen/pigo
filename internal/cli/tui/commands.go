// This file owns the UI's view of the host's command catalog: which entries the
// operator is offered, and what /help prints for them.
//
// Both consumers read the projection, never the model's raw copy: the slash
// autocomplete popup (refreshMenu) and /help. Keeping them on one function is
// what makes "the commands the menu completes" and "the commands /help lists"
// the same set by construction rather than by discipline.

package tui

import (
	"strings"

	"github.com/roberChen/pigo/internal/agenthost"
)

// visibleCommands returns the host's commands as the operator may see them.
//
// Today it is the identity: the host publishes the catalog it built, and every
// entry in it is offered. The function exists so the filtering rule has one
// home. A front-end that hides entries (the host's own repl-only commands, a
// disabled feature) drops them here, and no caller has to learn the rule: the
// menu, /help and anything added later all read this.
func visibleCommands(commands []agenthost.CommandInfo) []agenthost.CommandInfo {
	return commands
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
