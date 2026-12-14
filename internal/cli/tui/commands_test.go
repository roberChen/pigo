package tui

// Tests for the UI's command-list projection (commands.go): the P3 baseline that
// keeps the visible set whole, and the row format /help prints.

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agenthost"
)

// TestVisibleCommands_P3Identity is the P3 baseline (spec §8 P3): the visible
// command set is still the host's whole catalog, in the host's order. Filtering
// lands in P5, and this is what makes "nobody filtered early, and nobody forgot
// to filter later" a testable statement rather than a promise.
//
// It can be satisfied by a `visibleCommands` that returns its argument
// unchanged — that is the point of a baseline. The P5 round replaces this test
// with one that asserts the filtered set.
func TestVisibleCommands_P3Identity(t *testing.T) {
	// The real host's catalog: assembled from the shared registry plus the
	// late-installed MCP/jobs/shell/trust commands, so it is the list the operator
	// actually gets.
	m := newModel(t, testOptions{})
	all := m.h.Commands()
	if len(all) == 0 {
		t.Fatal("the host published no commands at all")
	}
	got := visibleCommands(all)
	if len(got) != len(all) {
		t.Fatalf("visibleCommands returned %d of %d commands: the P3 set is the whole catalog",
			len(got), len(all))
	}
	for i := range all {
		if got[i] != all[i] {
			t.Errorf("command %d changed: got %+v, want %+v", i, got[i], all[i])
		}
	}

	// The projection is not the host's slice: a caller that sorts or truncates
	// what it gets must not reorder the catalog the host published.
	scripted := []agenthost.CommandInfo{
		{Name: "zeta", TierLabel: "builtin"},
		{Name: "alpha", TierLabel: "project"},
	}
	host := &fakeHost{commands: scripted}
	bare := NewModel(Options{}, host, nil, nil)
	got = visibleCommands(bare.commands)
	if len(got) != 2 || got[0].Name != "zeta" || got[1].Name != "alpha" {
		t.Fatalf("visibleCommands reordered the catalog: %+v", got)
	}
}

// TestRenderCommandHelpRows pins the /help row format against the same cases the
// line REPL's formatHelpLine is tested with, so the two front-ends list one
// catalog the same way: hint and description are omitted when absent, and the
// tier is always shown as the source.
func TestRenderCommandHelpRows(t *testing.T) {
	commands := []agenthost.CommandInfo{
		{Name: "review", ArgumentHint: "<PR-URL>", Description: "Review PRs", TierLabel: "global"},
		{Name: "help", Description: "list commands", TierLabel: "builtin"},
		{Name: "wr", ArgumentHint: "[instructions]", TierLabel: "cli"},
		{Name: "deploy", TierLabel: "project"},
	}
	got := renderCommandHelp(commands)
	want := strings.Join([]string{
		"available commands:",
		"  /review <PR-URL> - Review PRs (source: global)",
		"  /help - list commands (source: builtin)",
		"  /wr [instructions] (source: cli)",
		"  /deploy (source: project)",
	}, "\n")
	if got != want {
		t.Errorf("renderCommandHelp:\n%s\nwant:\n%s", got, want)
	}

	// An empty catalog still prints the heading: /help with no commands is a fact
	// to state, not a blank line.
	if got := renderCommandHelp(nil); got != "available commands:" {
		t.Errorf("renderCommandHelp(nil) = %q", got)
	}
}

// TestReloadNoticeRefreshesCatalog covers the automatic reload's path into the
// model. An explicit /reload comes back as a reloadDoneMsg carrying the result;
// the automatic one the host runs before a turn arrives as a ReloadNotice frame
// and nothing else, so the command catalog the UI caches has to be refreshed
// there too — otherwise a template or plugin command that appeared on disk since
// launch exists in the host and is missing from the menu and from /help.
func TestReloadNoticeRefreshesCatalog(t *testing.T) {
	host := &fakeHost{commands: []agenthost.CommandInfo{{Name: "old", TierLabel: "builtin"}}}
	m := apply(t, NewModel(Options{}, host, nil, nil), tea.WindowSizeMsg{Width: 100, Height: 24})
	if got := len(m.commands); got != 1 {
		t.Fatalf("catalog at launch = %d commands, want 1", got)
	}

	// The config changed on disk: the host rebuilt its catalog before publishing
	// the notice.
	host.commands = []agenthost.CommandInfo{
		{Name: "old", TierLabel: "builtin"},
		{Name: "fresh", ArgumentHint: "<file>", Description: "a new template", TierLabel: "project"},
	}
	m = apply(t, m, hostEventMsg{ev: agenthost.ReloadNotice{Text: "configuration reloaded"}})

	if got := len(m.commands); got != 2 || m.commands[1].Name != "fresh" {
		t.Fatalf("catalog after the reload notice = %+v, want the host's new generation", m.commands)
	}
	if !strings.Contains(transcriptText(m.transcript), "configuration reloaded") {
		t.Errorf("the notice itself was not reported:\n%s", transcriptText(m.transcript))
	}
	// The refreshed catalog is what the menu completes: the operator's new command
	// is offered without an explicit /reload.
	typed := typeInto(t, m, "/fre").(Model)
	names := menuNames(typed)
	if len(names) != 1 || names[0] != "/fresh" {
		t.Fatalf("menu after the reload notice = %v, want [/fresh]", names)
	}
}
