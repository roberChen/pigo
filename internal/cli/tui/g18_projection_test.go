package tui

// Tests for G18's projection half (spec §9 G18, §8 P5): the same Commands() the
// host publishes, seen through the final projection — the REPL-only builtins
// dropped, the two TUI-only commands appended, everything else untouched and in
// the host's order.
//
// TestVisibleCommands asserts the membership rules entry by entry;
// TestG18_Projection asserts the whole list, so the append order and the
// TUI-only rows' metadata are pinned as well.

import (
	"testing"

	"github.com/roberChen/pigo/internal/agenthost"
)

func TestG18_Projection(t *testing.T) {
	m := newModel(t, testOptions{})
	all := m.h.Commands()
	if len(all) == 0 {
		t.Fatal("the host published no commands at all")
	}

	replOnly := make(map[string]bool, len(replOnlyBuiltins))
	for _, name := range replOnlyBuiltins {
		replOnly[name] = true
	}

	// What the final projection must be: the host's catalog minus the REPL-only
	// builtins, in the host's order, with the two TUI-only rows at the end.
	want := make([]agenthost.CommandInfo, 0, len(all)+len(tuiOnlyCommands))
	dropped := 0
	for _, c := range all {
		if c.SourceLabel == builtinSourceLabel && replOnly[c.Name] {
			dropped++
			continue
		}
		want = append(want, c)
	}
	if dropped != len(replOnlyBuiltins) {
		t.Fatalf("the host's catalog dropped %d REPL-only builtins, want %d: the projection test would not be exercising all of them",
			dropped, len(replOnlyBuiltins))
	}
	want = append(want,
		agenthost.CommandInfo{Name: "rebuild", Description: "rebuild the conversation context", TierLabel: builtinSourceLabel, SourceLabel: builtinSourceLabel, TUIOnly: true},
		agenthost.CommandInfo{Name: "memory", Description: "inspect persistent memory", TierLabel: builtinSourceLabel, SourceLabel: builtinSourceLabel, TUIOnly: true},
	)

	got := visibleCommands(all)
	if len(got) != len(want) {
		t.Fatalf("projection has %d commands, want %d\ngot:  %v\nwant: %v",
			len(got), len(want), commandNames(got), commandNames(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("row %d = %+v, want %+v", i, got[i], want[i])
		}
	}

	// The tail is the two TUI-only rows, in order, and only they carry the mark.
	for i := len(got) - len(tuiOnlyCommands); i < len(got); i++ {
		if !got[i].TUIOnly {
			t.Errorf("row %d (%s) is appended as a TUI-only command but is not marked", i, got[i].Name)
		}
	}
	for _, c := range got[:len(got)-len(tuiOnlyCommands)] {
		if c.TUIOnly {
			t.Errorf("%s came from the host's catalog but is marked TUIOnly", c.Name)
		}
	}

	// The host's own slice is untouched: the projection allocated a new one, so
	// nothing that reads the catalog (the reports, a later reload) sees the
	// filtered view.
	if len(all) == len(got) {
		t.Error("the catalog and the projection have the same length: the projection did not filter")
	}
	for _, c := range all {
		if c.Name == "rebuild" || c.Name == "memory" {
			t.Errorf("%s was injected into the host's catalog; it must stay TUI-only", c.Name)
		}
	}
}

// commandNames lists a projection's command names, for failure messages.
func commandNames(commands []agenthost.CommandInfo) []string {
	out := make([]string, len(commands))
	for i, c := range commands {
		out[i] = c.Name
	}
	return out
}
