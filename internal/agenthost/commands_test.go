package agenthost

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/cli/perfcmd"
	"github.com/roberChen/pigo/internal/trust"
)

// Tests for the command surface (commands.go): the frozen catalog, the four
// late-installed commands it must contain, and the Invoke outcome mapping.
//
// These run against a host assembled from an empty Spec in a temp PIGO_HOME, so
// they read nothing from the real ~/.pigo and touch no network.

// newTestHost builds a minimal host for the command-surface tests.
func newTestHost(t *testing.T) *agentHost {
	t.Helper()
	t.Setenv("PIGO_HOME", t.TempDir())
	h, err := New(Spec{Model: "test-model", ProviderName: "test-provider"}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return h.(*agentHost)
}

// TestP3_CommandCatalog proves the catalog is complete: the four commands the
// assembly installs itself (/mcp /jobs /sh /trust) are entries too. Leaving them
// out would silently shrink /help and completion, and a check that only walked
// Commands() could never notice — which is exactly why this test names them.
func TestP3_CommandCatalog(t *testing.T) {
	h := newTestHost(t)
	cmds := h.Commands()
	if len(cmds) == 0 {
		t.Fatal("Commands() is empty")
	}
	byName := make(map[string]CommandInfo, len(cmds))
	for _, c := range cmds {
		if c.Name == "" {
			t.Fatalf("catalog entry with an empty name: %#v", c)
		}
		if c.TierLabel == "" {
			t.Fatalf("catalog entry %q has no tier label", c.Name)
		}
		if c.SourceLabel == "" {
			t.Fatalf("catalog entry %q has no source label", c.Name)
		}
		byName[c.Name] = c
	}
	for _, want := range []string{"mcp", "jobs", "sh", "trust"} {
		if _, ok := byName[want]; !ok {
			t.Errorf("Commands() is missing the late-installed command %q", want)
		}
	}
	for _, want := range []string{"help", "model", "models", "think", "effect", "skill", "compact", "reload", "resume", "new", "status", "session", "perf"} {
		if _, ok := byName[want]; !ok {
			t.Errorf("Commands() is missing the built-in command %q", want)
		}
	}
	// The catalog is sorted by name, so /help's order is stable.
	for i := 1; i < len(cmds); i++ {
		if cmds[i-1].Name > cmds[i].Name {
			t.Fatalf("catalog is not sorted: %q before %q", cmds[i-1].Name, cmds[i].Name)
		}
	}
}

// TestP3_InvokeOutcomes pins the outcome mapping: a non-command, an unknown
// command, a REPL-only command and the three fields of a successful Outcome
// (Text from SlashOutcome.Message, Prompt, and Action from SlashKind).
func TestP3_InvokeOutcomes(t *testing.T) {
	h := newTestHost(t)
	ctx := context.Background()

	t.Run("non-commands are ErrNotACommand", func(t *testing.T) {
		for _, line := range []string{"", "/", "   ", "hello", "/   ", "/unknown-command"} {
			if _, err := h.Invoke(ctx, line); !errors.Is(err, ErrNotACommand) {
				t.Fatalf("Invoke(%q) error = %v, want ErrNotACommand", line, err)
			}
		}
	})

	t.Run("repl-only commands are ErrUnsupported", func(t *testing.T) {
		for name := range replOnly {
			if _, ok := lookupCatalog(h, name); !ok {
				// Not every repl-only name has to be registered; only the ones
				// that are must be refused rather than silently returning "".
				continue
			}
			_, err := h.Invoke(ctx, "/"+name)
			if !errors.Is(err, ErrUnsupported) {
				t.Fatalf("Invoke(/%s) error = %v, want ErrUnsupported", name, err)
			}
		}
	})

	t.Run("help is an action returning text", func(t *testing.T) {
		out, err := h.Invoke(ctx, "/help")
		if err != nil {
			t.Fatalf("Invoke(/help): %v", err)
		}
		if !out.Action {
			t.Fatal("/help must report Action=true (it produced a message, not a prompt)")
		}
		if !strings.Contains(out.Text, "available commands:") {
			t.Fatalf("/help text = %q, want the command listing", out.Text)
		}
		if !strings.Contains(out.Text, "/jobs") {
			t.Fatalf("/help does not list the late-installed /jobs command")
		}
	})

	t.Run("the report commands dispatch to the host", func(t *testing.T) {
		// /status and /session are in the shared registry, so they are in the P3
		// catalog. /memory and /rebuild are dispatch-table entries too, but the
		// catalog does not list them until P5 adds them to the visible set — the
		// front-end intercepts them locally in the meantime.
		for _, line := range []string{"/status", "/session"} {
			out, err := h.Invoke(ctx, line)
			if err != nil {
				t.Fatalf("Invoke(%s): %v", line, err)
			}
			if strings.TrimSpace(out.Text) == "" {
				t.Fatalf("Invoke(%s) returned an empty report", line)
			}
			if !out.Action {
				t.Fatalf("Invoke(%s) must be an action", line)
			}
		}
	})

	t.Run("parameterised host commands reject stray arguments", func(t *testing.T) {
		out, err := h.Invoke(ctx, "/compact now")
		if err != nil {
			t.Fatalf("Invoke(/compact now): %v", err)
		}
		if !strings.Contains(out.Text, "usage: /compact") {
			t.Fatalf("Invoke(/compact now) = %q, want the usage line", out.Text)
		}
		if !out.Action {
			t.Error("a host command's usage rejection still ran as an action; Outcome.Action = false")
		}
		out, err = h.Invoke(ctx, "/perf bogus")
		if err != nil {
			t.Fatalf("Invoke(/perf bogus): %v", err)
		}
		if !strings.Contains(out.Text, "usage: /perf") {
			t.Fatalf("Invoke(/perf bogus) = %q, want the usage line", out.Text)
		}
		if !out.Action {
			t.Error("a usage rejection still ran as an action; Outcome.Action = false")
		}
	})

	t.Run("unknown mcp server is reported without toggling", func(t *testing.T) {
		out, err := h.Invoke(ctx, "/mcp nosuch on")
		if err != nil {
			t.Fatalf("Invoke(/mcp nosuch on): %v", err)
		}
		if !strings.Contains(out.Text, `unknown server "nosuch"`) {
			t.Fatalf("Invoke(/mcp nosuch on) = %q, want the unknown-server message", out.Text)
		}
	})
}

// lookupCatalog reports whether name is in the host's catalog.
func lookupCatalog(h *agentHost, name string) (CommandInfo, bool) {
	for _, c := range h.Commands() {
		if c.Name == name {
			return c, true
		}
	}
	return CommandInfo{}, false
}

// TestP3_ResetArgParity proves the host's pure-value ResetArg agrees with
// perfcmd.ResetArg on every shape /perf takes: it is the moved-up single
// implementation, and the two must not drift.
func TestP3_ResetArgParity(t *testing.T) {
	for _, line := range []string{
		"/perf", "/perf reset", "/perf  reset", " /perf reset ", "/perf reset now",
		"/perf resetextra", "reset", "", "/perfreset", "/perf\treset", "/PERF reset",
	} {
		if got, want := ResetArg(line), perfcmd.ResetArg(line); got != want {
			t.Errorf("ResetArg(%q) = %v, perfcmd.ResetArg = %v", line, got, want)
		}
	}
}

// TestHostLoadsProjectPromptTemplates pins the project prompt tier on the host
// path: a trusted working directory's .pigo/prompts templates are part of the
// command catalog and Invoke surface, matching the REPL's discovery.
func TestHostLoadsProjectPromptTemplates(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PIGO_HOME", home)
	dir := t.TempDir()
	t.Chdir(dir)

	prompts := filepath.Join(dir, ".pigo", "prompts")
	if err := os.MkdirAll(prompts, 0o755); err != nil {
		t.Fatalf("mkdir prompts: %v", err)
	}
	body := "---\ndescription: project template\n---\nproject body: $ARGUMENTS\n"
	if err := os.WriteFile(filepath.Join(prompts, "proj.md"), []byte(body), 0o644); err != nil {
		t.Fatalf("write project template: %v", err)
	}
	mgr, err := trust.NewManager(trust.DefaultPath())
	if err != nil {
		t.Fatalf("trust.NewManager: %v", err)
	}
	if err := mgr.SetDecision(dir, trust.Trusted); err != nil {
		t.Fatalf("trust.SetDecision: %v", err)
	}

	h, err := New(Spec{Model: "test-model", ProviderName: "test-provider"}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, ok := lookupCatalog(h.(*agentHost), "proj"); !ok {
		t.Fatal("project prompt template /proj missing from the host command catalog")
	}
	out, err := h.Invoke(context.Background(), "/proj hello")
	if err != nil {
		t.Fatalf("Invoke(/proj hello): %v", err)
	}
	if strings.TrimSpace(out.Prompt) == "" || !strings.Contains(out.Prompt, "project body: hello") {
		t.Fatalf("Invoke(/proj hello).Prompt = %q, want the expanded project template", out.Prompt)
	}
}
