package tui

// Tests for the UI's command-list projection (commands.go): which catalog
// entries the operator is offered, the refusal of the commands the TUI does not
// implement, and the row format /help prints (spec-tui-host-split §8 P5, G18).

import (
	"context"
	"errors"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agenthost"
)

// tuiImplementedBuiltins is the registry builtins the TUI runs, spelled out here
// as well as in commands.go on purpose: the set is stated twice so a command
// dropped from either copy fails the test instead of silently disappearing from
// /help and from completion.
var tuiImplementedBuiltins = []string{
	"help", "model", "models", "think", "effect", "skill", "mcp", "status",
	"session", "perf", "compact", "reload", "resume", "new", "trust", "sh",
	"jobs", "quit", "exit",
}

// replOnlyBuiltins are the shared registry's builtins that only the line REPL
// runs. They stay in the registry — the REPL lists and executes them — and are
// dropped from the TUI's projection.
var replOnlyBuiltins = []string{
	"copy", "import", "export", "tree", "rewind", "fork", "clone", "dream",
	"goal", "btw",
}

// TestVisibleCommands is the P5 projection test (spec §8 P5). It walks the whole
// catalog the host actually publishes — the shared registry plus the four
// late-installed commands — and asserts, entry by entry, whether it survives the
// projection; then it asserts the six entries the walk cannot catch on its own.
//
// Two classes of failure are only reachable by name, which is why the walk alone
// would be a false green:
//
//   - /rebuild and /memory are not registry entries at all, so no walk over the
//     catalog can notice them missing;
//   - /mcp, /jobs, /sh and /trust are not in BuildSlashRegistry either — they are
//     appended by the late-install passes, so a projection that dropped them
//     would still look right to a walk over the registry.
func TestVisibleCommands(t *testing.T) {
	m := newModel(t, testOptions{})
	all := m.h.Commands()
	if len(all) == 0 {
		t.Fatal("the host published no commands at all")
	}
	visible := visibleCommands(all)
	inVisible := make(map[string]bool, len(visible))
	for _, c := range visible {
		inVisible[c.Name] = true
	}
	inCatalog := make(map[string]bool, len(all))
	for _, c := range all {
		inCatalog[c.Name] = true
	}

	// The walk: every entry of the real catalog is in the projection exactly when
	// the rule says so.
	t.Run("every catalog entry is in or out by rule", func(t *testing.T) {
		for _, c := range all {
			want := c.SourceLabel != builtinSourceLabel || implementedByTUI[c.Name]
			if got := inVisible[c.Name]; got != want {
				t.Errorf("/%s (source %q, tier %q): in projection = %v, want %v",
					c.Name, c.SourceLabel, c.TierLabel, got, want)
			}
		}
	})

	// Nothing beyond the catalog plus the TUI-only pair: a projection that grew a
	// command from nowhere is just as wrong as one that lost one.
	t.Run("no command appears that the host never published", func(t *testing.T) {
		allowed := map[string]bool{}
		for name := range inCatalog {
			allowed[name] = true
		}
		for _, c := range tuiOnlyCommands {
			allowed[c.Name] = true
		}
		for _, c := range visible {
			if !allowed[c.Name] {
				t.Errorf("/%s is in the projection but neither in the host's catalog nor TUI-only", c.Name)
			}
		}
	})

	// Every builtin the host publishes must be classified. A new registry builtin
	// that is in neither list would be dropped from the menu silently; failing
	// here makes the omission a decision someone has to take.
	t.Run("every published builtin is classified", func(t *testing.T) {
		known := make(map[string]bool, len(tuiImplementedBuiltins)+len(replOnlyBuiltins))
		for _, n := range tuiImplementedBuiltins {
			known[n] = true
		}
		for _, n := range replOnlyBuiltins {
			known[n] = true
		}
		for _, c := range all {
			if c.SourceLabel != builtinSourceLabel {
				continue
			}
			if !known[c.Name] {
				t.Errorf("builtin /%s is in neither the TUI nor the REPL-only list: the projection drops it silently",
					c.Name)
			}
		}
	})

	t.Run("the implemented builtins are visible", func(t *testing.T) {
		if len(implementedByTUI) != len(tuiImplementedBuiltins) {
			t.Errorf("implementedByTUI has %d entries, want %d: %v",
				len(implementedByTUI), len(tuiImplementedBuiltins), tuiImplementedBuiltins)
		}
		for _, name := range tuiImplementedBuiltins {
			if !implementedByTUI[name] {
				t.Errorf("/%s is missing from implementedByTUI", name)
			}
			if !inVisible[name] {
				t.Errorf("/%s is implemented by the TUI but not in the projection", name)
			}
			if !inCatalog[name] {
				t.Errorf("/%s is implemented by the TUI but the host publishes no such command", name)
			}
		}
	})

	// The six by name. The first two are not in the registry at all; the last four
	// only arrive through the late-install passes, so neither group is discoverable
	// by comparing the projection against BuildSlashRegistry.
	t.Run("the TUI-only and late-installed commands are visible by name", func(t *testing.T) {
		for _, name := range []string{"rebuild", "memory"} {
			if inCatalog[name] {
				t.Errorf("/%s is a TUI-only entry: it must not be in the shared registry (the REPL's /help would grow a command it cannot run)",
					name)
			}
			if !inVisible[name] {
				t.Errorf("/%s is missing from the projection", name)
			}
		}
		for _, name := range []string{"mcp", "jobs", "sh", "trust"} {
			if !inCatalog[name] {
				t.Errorf("/%s is installed late and must be in the host's catalog", name)
			}
			if !inVisible[name] {
				t.Errorf("/%s is missing from the projection", name)
			}
		}
		// The metadata the two TUI-only rows carry: they are described and marked,
		// so a renderer can tell them from a registry builtin without a lookup.
		for _, c := range visible {
			switch c.Name {
			case "rebuild", "memory":
				if !c.TUIOnly {
					t.Errorf("/%s is not marked TUIOnly", c.Name)
				}
				if c.SourceLabel != builtinSourceLabel {
					t.Errorf("/%s SourceLabel = %q, want %q", c.Name, c.SourceLabel, builtinSourceLabel)
				}
				if c.Description == "" {
					t.Errorf("/%s has no description, so /help would print a bare row", c.Name)
				}
			}
		}
	})

	t.Run("the REPL-only builtins are hidden", func(t *testing.T) {
		for _, name := range replOnlyBuiltins {
			if !inCatalog[name] {
				t.Errorf("/%s must still be registered: the line REPL runs it", name)
			}
			if inVisible[name] {
				t.Errorf("/%s is REPL-only and must not be in the TUI projection", name)
			}
			if implementedByTUI[name] {
				t.Errorf("/%s is REPL-only and must not be in implementedByTUI", name)
			}
		}
	})

	// Dynamic commands (plugin / user template / settings / CLI / project) pass
	// through untouched: they run through Invoke like any other and were always in
	// /help, so hiding them would remove the operator's own commands.
	t.Run("dynamic commands pass through", func(t *testing.T) {
		scripted := []agenthost.CommandInfo{
			{Name: "fork", TierLabel: "builtin", SourceLabel: builtinSourceLabel}, // REPL-only builtin
			{Name: "help", TierLabel: "builtin", SourceLabel: builtinSourceLabel}, // implemented builtin
			{Name: "ship", TierLabel: "project", SourceLabel: "user"},             // user template
			{Name: "deploy", TierLabel: "global", SourceLabel: "plugin"},          // plugin command
			{Name: "wd", TierLabel: "cli"},                                        // --prompt-template
			{Name: "tidy", TierLabel: "settings", SourceLabel: "user"},            // config.toml prompts
			{Name: "mystery", TierLabel: "builtin", SourceLabel: builtinSourceLabel},
		}
		host := &fakeHost{commands: scripted}
		m := NewModel(Options{}, host, nil, nil)
		got := visibleCommands(m.commands)

		var names []string
		for _, c := range got {
			names = append(names, c.Name)
		}
		want := []string{"help", "ship", "deploy", "wd", "tidy", "rebuild", "memory"}
		if strings.Join(names, ",") != strings.Join(want, ",") {
			t.Fatalf("projection of the scripted catalog = %v, want %v", names, want)
		}
	})

	// /status keeps its own semantics: the report counts the registry's full list
	// (SourcePlugin / SourceUser), which is a different question from "what may the
	// operator type here". A report derived from the projection would lose the
	// count of installed commands and start counting /rebuild and /memory, which
	// are not registry entries at all.
	t.Run("/status still counts the full catalog", func(t *testing.T) {
		real := newModel(t, testOptions{UserCommands: map[string]string{
			"greet": "Say hello to $1!",
		}})
		report, err := real.h.StatusReport()
		if err != nil {
			t.Fatalf("StatusReport: %v", err)
		}
		if !strings.Contains(report, "user commands: 1 (greet)") {
			t.Errorf("the report does not count the template on disk:\n%s", report)
		}
		for _, name := range []string{"rebuild", "memory"} {
			if strings.Contains(report, name) {
				t.Errorf("the report mentions /%s, which exists only in the projection:\n%s", name, report)
			}
		}
		// The two views really do differ on this host: the projection drops the
		// REPL-only builtins and adds the TUI-only pair.
		full, vis := len(real.h.Commands()), len(visibleCommands(real.h.Commands()))
		if want := full - len(replOnlyBuiltins) + len(tuiOnlyCommands); vis != want {
			t.Errorf("projection has %d commands, want %d (catalog %d, %d hidden, %d TUI-only)",
				vis, want, full, len(replOnlyBuiltins), len(tuiOnlyCommands))
		}

		// And the model asks the host for it rather than counting anything itself.
		host := &fakeHost{reportText: "user commands: 1 (greet)"}
		mm := apply(t, NewModel(Options{}, host, nil, nil), tea.WindowSizeMsg{Width: 120, Height: 30})
		next, _ := mm.runSlash("/status")
		model := next.(Model)
		if len(host.reports) != 1 || host.reports[0] != "status" {
			t.Fatalf("the model did not ask the host for the report: %v", host.reports)
		}
		if !strings.Contains(transcriptText(model.transcript), "user commands: 1 (greet)") {
			t.Errorf("the report did not reach the transcript:\n%s", transcriptText(model.transcript))
		}
	})

	// The same projection is what /help prints, so the two consumers cannot drift:
	// every row /help prints names a command the operator may type here.
	t.Run("/help prints the projection", func(t *testing.T) {
		typed := apply(t, newModel(t, testOptions{}), tea.WindowSizeMsg{Width: 120, Height: 40})
		next, _ := typed.runSlash("/help")
		help := transcriptText(next.(Model).transcript)
		listed := map[string]bool{}
		for _, line := range strings.Split(help, "\n") {
			line = strings.TrimSpace(line)
			if !strings.HasPrefix(line, "/") {
				continue
			}
			name := strings.TrimPrefix(line, "/")
			if i := strings.IndexAny(name, " \t"); i >= 0 {
				name = name[:i]
			}
			listed[name] = true
		}
		for _, name := range []string{"rebuild", "memory", "mcp", "jobs", "sh", "trust"} {
			if !listed[name] {
				t.Errorf("/help does not list /%s (listed: %v)", name, listed)
			}
		}
		// The two TUI-only rows carry a tier like any other builtin: a blank
		// "(source: )" tail would read as a missing field rather than as a command
		// that ships with pigo.
		for _, row := range []string{
			"/rebuild - rebuild the conversation context (source: builtin)",
			"/memory - inspect persistent memory (source: builtin)",
		} {
			if !strings.Contains(help, row) {
				t.Errorf("/help row %q missing:\n%s", row, help)
			}
		}
		for _, name := range replOnlyBuiltins {
			if listed[name] {
				t.Errorf("/help lists the REPL-only /%s", name)
			}
		}
	})
}

// TestUnsupported covers the other half of the projection: a REPL-only command
// is not merely hidden from the menu, it is refused. The host answers
// ErrUnsupported and the UI says so — both halves are asserted, because an error
// the transcript words as "unknown command" would leave the operator thinking
// pigo had never heard of /fork.
func TestUnsupported(t *testing.T) {
	ctx := context.Background()

	t.Run("Invoke answers ErrUnsupported", func(t *testing.T) {
		m := newModel(t, testOptions{})
		for _, name := range replOnlyBuiltins {
			out, err := m.h.Invoke(ctx, "/"+name)
			if !errors.Is(err, agenthost.ErrUnsupported) {
				t.Errorf("Invoke(/%s) = (%+v, %v), want ErrUnsupported", name, out, err)
			}
		}
	})

	t.Run("the UI says unsupported in the TUI", func(t *testing.T) {
		real := newModel(t, testOptions{})
		for _, name := range replOnlyBuiltins {
			spy := &submitSpy{Host: real.h, onSubmit: func(agenthost.SubmitRequest) (agenthost.SubmitResult, error) {
				t.Errorf("/%s started a prompt; a REPL-only command must be refused before Submit", name)
				return agenthost.SubmitResult{State: agenthost.SubmitStarted}, nil
			}}
			m := NewModel(Options{}, spy, nil, nil)
			next, _ := m.runSlash("/" + name)
			got := next.(Model)
			text := transcriptText(got.transcript)
			if !strings.Contains(text, "unsupported in the TUI") {
				t.Errorf("/%s: the transcript does not say unsupported in the TUI:\n%s", name, text)
			}
			if strings.Contains(text, "unknown command") {
				t.Errorf("/%s is reported as an unknown command instead of unsupported:\n%s", name, text)
			}
			if got.running {
				t.Errorf("/%s started a run", name)
			}
		}
	})

	t.Run("dynamic commands are unaffected", func(t *testing.T) {
		real := newModel(t, testOptions{UserCommands: map[string]string{
			"greet": "Say hello to $1!",
		}})
		out, err := real.h.Invoke(ctx, "/greet world")
		if err != nil {
			t.Fatalf("Invoke(/greet world) error = %v, want the template to run", err)
		}
		if out.Prompt == "" {
			t.Fatal("the template produced no prompt")
		}

		var seen agenthost.SubmitRequest
		spy := &submitSpy{Host: real.h, onSubmit: func(req agenthost.SubmitRequest) (agenthost.SubmitResult, error) {
			seen = req
			return agenthost.SubmitResult{State: agenthost.SubmitStarted}, nil
		}}
		m := NewModel(Options{}, spy, nil, nil)
		next, _ := m.runSlash("/greet world")
		got := next.(Model)
		if !strings.Contains(seen.Raw, "Say hello to world!") {
			t.Errorf("the expanded template did not reach Submit: %q", seen.Raw)
		}
		if got.running == false {
			t.Error("a dynamic prompt command should start a run")
		}
		if text := transcriptText(got.transcript); strings.Contains(text, "unsupported in the TUI") {
			t.Errorf("a dynamic command was refused:\n%s", text)
		}
	})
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
