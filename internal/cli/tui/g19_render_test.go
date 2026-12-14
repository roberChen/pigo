package tui

// Tests for G19's rendering half (spec §9 G19, §8 P5): the host's SkillParam
// renders exactly as the runtime's own value does, slot for slot, and the text
// the argument form prints is that same rendering.
//
// The equivalence is what lets the TUI stop importing internal/runtime: the
// expansion still happens in the runtime, and the form must offer the slots the
// expansion will read. Every comparison carries all three fields (Index, Rest,
// Default), because a slot that lost its Rest flag or its default would still
// render a plausible "$1" while asking the operator for the wrong thing.

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/runtime"
)

func TestG19_Render(t *testing.T) {
	// The pairs are written out twice on purpose: the DTO's value and the
	// runtime's, so a field the DTO dropped shows up as a difference rather than as
	// a compile error that would have caught itself.
	pairs := []struct {
		name    string
		param   agenthost.SkillParam
		runtime runtime.SkillParam
	}{
		{"first positional", agenthost.SkillParam{Index: 1}, runtime.SkillParam{Index: 1}},
		{
			"positional with default",
			agenthost.SkillParam{Index: 2, Default: "main"},
			runtime.SkillParam{Index: 2, Default: "main"},
		},
		{"rest slot", agenthost.SkillParam{Rest: true}, runtime.SkillParam{Rest: true}},
		{
			"rest slot with default",
			agenthost.SkillParam{Rest: true, Default: "the whole list"},
			runtime.SkillParam{Rest: true, Default: "the whole list"},
		},
		{
			"double-digit positional with a spaced default",
			agenthost.SkillParam{Index: 12, Default: "a b"},
			runtime.SkillParam{Index: 12, Default: "a b"},
		},
	}

	t.Run("SkillParam fields and Syntax match the runtime", func(t *testing.T) {
		for _, tc := range pairs {
			if tc.param.Index != tc.runtime.Index || tc.param.Rest != tc.runtime.Rest ||
				tc.param.Default != tc.runtime.Default {
				t.Fatalf("%s: the pair itself disagrees: %+v vs %+v", tc.name, tc.param, tc.runtime)
			}
			got, want := tc.param.Syntax(), tc.runtime.Syntax()
			if got != want {
				t.Errorf("%s: SkillParam%+v.Syntax() = %q, want the runtime's %q",
					tc.name, tc.param, got, want)
			}
		}
	})

	t.Run("parsed slots match the runtime", func(t *testing.T) {
		bodies := []string{
			"Review $1 against ${2:-main}.",
			"no slots at all",
			"$@ only the list",
			"${1:-first} $1 ${@:2}",
			"$ARGUMENTS and $3 and ${4:-last}",
		}
		for _, body := range bodies {
			got := agenthost.SkillParams(body)
			want := runtime.SkillParams(body)
			if len(got) != len(want) {
				t.Fatalf("SkillParams(%q) = %d slots, want the runtime's %d", body, len(got), len(want))
			}
			for i := range want {
				g, w := got[i], want[i]
				if g.Index != w.Index || g.Rest != w.Rest || g.Default != w.Default {
					t.Errorf("SkillParams(%q)[%d] = %+v, want %+v", body, i, g, w)
				}
				if g.Syntax() != w.Syntax() {
					t.Errorf("SkillParams(%q)[%d].Syntax() = %q, want %q", body, i, g.Syntax(), w.Syntax())
				}
			}
		}
	})

	t.Run("filled values tokenize like the runtime", func(t *testing.T) {
		body := "Review $1 against ${2:-main}. $@"
		params := agenthost.SkillParams(body)
		rtParams := runtime.SkillParams(body)
		valueSets := [][]string{
			{"fix dev", "", "please be quick"},
			{"fix dev", "release", `"two words" tail`},
			{"fix dev", "", ""},
			{"fix dev", "", `"unterminated`},
		}
		for _, values := range valueSets {
			got := agenthost.SkillParamArgs(params, values)
			want := runtime.SkillParamArgs(rtParams, values)
			if strings.Join(got, "|") != strings.Join(want, "|") || len(got) != len(want) {
				t.Errorf("SkillParamArgs(%v) = %v, want the runtime's %v", values, got, want)
			}
		}
	})

	t.Run("argument strings split like the runtime", func(t *testing.T) {
		for _, s := range []string{"", "   ", "one", `one "two three"`, `'a b' c`, `"unterminated`} {
			got, gotErr := agenthost.SplitArgs(s)
			want, wantErr := runtime.SplitArgs(s)
			if (gotErr == nil) != (wantErr == nil) {
				t.Errorf("SplitArgs(%q) error = %v, want the runtime's %v", s, gotErr, wantErr)
				continue
			}
			if strings.Join(got, "|") != strings.Join(want, "|") || len(got) != len(want) {
				t.Errorf("SplitArgs(%q) = %v, want the runtime's %v", s, got, want)
			}
		}
	})

	// The rendered text: the hint the picker shows and the slots the argument
	// form prints are the runtime's own rendering, character for character.
	t.Run("rendered text matches the runtime", func(t *testing.T) {
		body := "Review $1 against ${2:-main}. $@"
		skills := []*runtime.Skill{{
			Frontmatter: runtime.SkillFrontmatter{Name: "review", Description: "review a change"},
			Body:        body,
		}}
		m := apply(t, newModel(t, testOptions{Skills: skills}), tea.WindowSizeMsg{Width: 100, Height: 30})
		want := skills[0].ParamHint()
		if want == "" {
			t.Fatal("the fixture declares slots, so its hint must not be empty")
		}

		snap := m.h.Snapshot()
		if len(snap.Skills) != 1 {
			t.Fatalf("snapshot carries %d skills, want 1", len(snap.Skills))
		}
		if snap.Skills[0].Hint != want {
			t.Errorf("SkillRef.Hint = %q, want (*runtime.Skill).ParamHint() = %q", snap.Skills[0].Hint, want)
		}
		if listing := agenthost.SkillListing(m.h.ListSkills()); !strings.Contains(listing, want) {
			t.Errorf("the skill listing does not render the runtime's hint %q:\n%s", want, listing)
		}

		// The argument form renders one row per slot, labelled with the slot's
		// syntax and prefilled with its default — both straight from the DTO.
		next, _ := m.runSlash("/skill review")
		form := next.(Model)
		if !form.skillArgForm.active {
			t.Fatal("the argument form did not open for /skill review")
		}
		view := stripANSI(form.skillArgForm.view(80))
		wantSyntax := make([]string, len(runtime.SkillParams(body)))
		for i, p := range runtime.SkillParams(body) {
			wantSyntax[i] = p.Syntax()
		}
		for _, syntax := range wantSyntax {
			if !strings.Contains(view, "review · "+syntax) {
				t.Errorf("the form does not label the slot %q:\n%s", syntax, view)
			}
		}
		if !strings.Contains(view, "main") {
			t.Errorf("the form did not prefill the default:\n%s", view)
		}
	})
}
