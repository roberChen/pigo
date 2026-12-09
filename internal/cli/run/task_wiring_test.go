package run

// Tests for the generic task tool wiring (US-004, #454): the nesting guard.
// BuiltinToolsExcept backs the child sub-agent registry, from which "task" is
// removed so a child cannot spawn further sub-agents.

import (
	"testing"

	"github.com/roberChen/pigo/internal/sessionshell"
)

// TestBuiltinToolsExceptExcludesTask verifies the child tool set produced for a
// task sub-agent (builtins minus "task") never contains "task", and that
// excluding a name actually present removes it.
func TestBuiltinToolsExceptExcludesTask(t *testing.T) {
	child := BuiltinToolsExcept("/tmp", false, "task")
	if len(child) == 0 {
		t.Fatal("expected builtin tools in the child set")
	}
	for _, tl := range child {
		if tl.Name() == "task" {
			t.Fatal("child tool set must not contain 'task'")
		}
	}
	// Excluding a name that IS present shrinks the set by exactly that tool.
	full := BuiltinToolsExcept("/tmp", false)
	dropped := BuiltinToolsExcept("/tmp", false, full[0].Name())
	if len(dropped) != len(full)-1 {
		t.Errorf("excluding %q: got %d tools, want %d", full[0].Name(), len(dropped), len(full)-1)
	}
}

// TestBuiltinToolsExceptNoExcept verifies that with no except names the result
// matches BuiltinTools, and that a disabled tool set stays empty.
func TestBuiltinToolsExceptNoExcept(t *testing.T) {
	if got, want := len(BuiltinToolsExcept("/tmp", false)), len(BuiltinTools("/tmp", false)); got != want {
		t.Errorf("no-except size = %d, want %d", got, want)
	}
	if got := BuiltinToolsExcept("/tmp", true, "task"); got != nil {
		t.Errorf("disabled tools should be nil, got %v", got)
	}
}

// TestChildShellIsForkedFromTheSession verifies the shell tree: a sub-agent's
// tools run on a shell forked from the session's shell — so the child sees what
// the session exported, and the session owns (and closes) it.
func TestChildShellIsForkedFromTheSession(t *testing.T) {
	root, err := sessionshell.New(sessionshell.Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer root.Close()

	child := ChildToolSetIn(t.TempDir(), ToolPolicy{}, root.Fork())
	if len(child) == 0 {
		t.Fatal("child tool set is empty")
	}
	childShell := ShellFromTools(child)
	if childShell == nil {
		t.Fatal("child tool set has no shell")
	}
	if childShell == root {
		t.Fatal("the child reuses the session shell instead of a fork")
	}
	if childShell.Parent() != root {
		t.Errorf("child shell's parent is not the session shell")
	}
	if got := root.ChildCount(); got != 1 {
		t.Errorf("root child count = %d, want 1", got)
	}
}
