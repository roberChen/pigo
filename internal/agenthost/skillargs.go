// This file implements the pure-value skill-argument helpers the TUI's /skill
// argument form needs (spec-tui-host-split §4.3 SkillParam, §8 P5): splitting a
// raw argument string, discovering the slots a skill body declares, and turning
// filled form values back into the token list the template expander consumes.
//
// They exist so a front-end can work with the host's SkillParam DTO and never
// import internal/runtime. Each one converts to the runtime's own value and
// calls it: the form, the hint and the expansion must not disagree about the
// grammar, so this is a conversion at one boundary rather than a second parser.
package agenthost

import "github.com/roberChen/pigo/internal/runtime"

// SplitArgs tokenizes a raw argument string using shell-style quoting rules:
// double and single quotes each group one argument, surrounding quotes are
// stripped and internal whitespace is preserved. An empty (or all-whitespace)
// input yields an empty non-nil slice and no error; an unterminated quote yields
// an error, so the caller can fall back to treating the whole string as the
// arguments slot rather than feeding a malformed list to the expander.
func SplitArgs(s string) ([]string, error) {
	return runtime.SplitArgs(s)
}

// SkillParams returns the argument slots a skill body declares, ordered:
// positional slots 1..N ascending, then the all-arguments slot when the body
// joins every argument ($@, $ARGUMENTS, ${@:N}, ${@:N:L}). A body without
// placeholders returns nil. When a slot is defaulted more than once, the first
// non-empty default wins.
func SkillParams(body string) []SkillParam {
	params := runtime.SkillParams(body)
	if params == nil {
		return nil
	}
	out := make([]SkillParam, len(params))
	for i, p := range params {
		out[i] = SkillParam{Index: p.Index, Rest: p.Rest, Default: p.Default}
	}
	return out
}

// SkillParamArgs converts form values (one per SkillParam, same order) into the
// token list the template expander consumes. Positional values fill their slot
// and holes are padded with empty strings so later slots keep their index; the
// rest value is shell-tokenized, falling back to one literal token when it
// cannot be parsed.
func SkillParamArgs(params []SkillParam, values []string) []string {
	converted := make([]runtime.SkillParam, len(params))
	for i, p := range params {
		converted[i] = runtime.SkillParam{Index: p.Index, Rest: p.Rest, Default: p.Default}
	}
	return runtime.SkillParamArgs(converted, values)
}
