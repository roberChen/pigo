// This file tests the /sh slash command: it runs on the session's shell (so it
// sees what earlier commands left behind), reports a failing command's status,
// and degrades to a message when the session has no shell.
package prompts

import (
	"context"
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/sessionshell"
)

func TestRunShellCommandUsesTheSessionShell(t *testing.T) {
	sh, err := sessionshell.New(sessionshell.Options{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer sh.Close()

	// A command the session ran earlier is still there for /sh.
	if code := sh.Run(context.Background(), `export GREETING=hello; cd /tmp`, sessionshell.RunOptions{}); code != 0 {
		t.Fatalf("setup command failed: %d", code)
	}
	if got := RunShellCommand(sh, `echo "$GREETING from $(pwd)"`); !strings.Contains(got, "hello from /tmp") {
		t.Errorf("output = %q, want the session's state", got)
	}
}

func TestRunShellCommandReportsStatus(t *testing.T) {
	sh, err := sessionshell.New(sessionshell.Options{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer sh.Close()

	if got := RunShellCommand(sh, `echo nope >&2; exit 3`); !strings.Contains(got, "nope") || !strings.Contains(got, "exit status 3") {
		t.Errorf("output = %q, want the output and the status", got)
	}
	if got := RunShellCommand(sh, `true`); got != "(no output)" {
		t.Errorf("output = %q", got)
	}
}

func TestRunShellCommandUsageAndNoShell(t *testing.T) {
	if got := RunShellCommand(nil, "echo hi"); !strings.Contains(got, "no shell") {
		t.Errorf("output = %q", got)
	}
	sh, err := sessionshell.New(sessionshell.Options{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer sh.Close()
	if got := RunShellCommand(sh, "   "); !strings.Contains(got, "usage: /sh") {
		t.Errorf("output = %q", got)
	}
}
