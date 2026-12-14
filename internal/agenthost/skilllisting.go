package agenthost

import (
	"strings"

	"github.com/roberChen/pigo/internal/cli/ui"
)

// This file implements the exported skill listing of the host's command face
// (spec-tui-host-split §4.3 ListSkills, §8 P4): the textual form a front-end
// prints when "/skill <name>" names an unknown skill.
//
// The renderer is the one that used to live in internal/cli/prompts and now has
// a home here, because cli/prompts may not import agenthost (that would be an
// import cycle). It reads the lightweight SkillRef projection, which is what a
// front-end holds; the shared registry keeps its own private
// skillListingRuntime([]*runtime.Skill) for the same text over the raw slice
// (RegisterSkillCommands still takes one). The two render identically on purpose
// — the REPL and the TUI must not disagree — and can be merged once
// RegisterSkillCommands stops taking the runtime's own skill type.

// SkillListing renders the skill picker's textual equivalent: one
// "name — description" line per skill, in load order, with the parameter hint
// the host froze at assembly. An empty set explains where skills come from
// instead of printing an empty list.
func SkillListing(skills []SkillRef) string {
	color := ui.Enabled()
	var b strings.Builder
	b.WriteString(ui.Colorize(color, ui.Bold, "skills:"))
	if len(skills) == 0 {
		b.WriteString("\n  (none loaded; add SKILL.md under ~/.agents/skills/ or .pigo/skills/)")
		return b.String()
	}
	for _, s := range skills {
		name := s.Name
		if s.DisableModelInvocation {
			name += " (manual)"
		}
		b.WriteString("\n  ")
		b.WriteString(ui.Colorize(color, ui.Cyan, name))
		if desc := strings.TrimSpace(s.Description); desc != "" {
			b.WriteString(ui.Colorize(color, ui.Dim, " - "+firstLine(desc)))
		}
		if s.Hint != "" {
			b.WriteString(ui.Colorize(color, ui.Dim, "  "+s.Hint))
		}
	}
	b.WriteString("\nrun one with /skill <name> [args]; in the TUI, bare /skill opens a picker whose argument form takes the skill's $1/$@ slots")
	return b.String()
}
