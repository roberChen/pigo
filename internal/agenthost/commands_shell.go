package agenthost

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/roberChen/pigo/internal/runtime"
	"github.com/roberChen/pigo/internal/sessionshell"
)

// This file is the host's copy of the /sh registration (spec-tui-host-split §8
// P3 3a). In the host the argument form runs through the dispatch table
// (runShell), which owns the context so a closing host can cancel it; the
// registry entry stays so /help lists the command and a front-end that reaches
// the registry still gets the usage text.

// shellCommandTimeout bounds a /sh command. A command typed by hand runs on the
// front-end's goroutine and holds the session shell while it runs, so an
// unbounded one would freeze both; a command that outlives this is stopped like
// Ctrl-C. Long-running work belongs in the model's bash tool with
// run_in_background.
const shellCommandTimeout = 2 * time.Minute

// registerShellCommand installs /sh against the session's shell. A nil shell
// (--no-tools, or an embedding with no session) still registers the command, so
// /help stays stable; it then reports that there is no shell to run on.
func registerShellCommand(reg *runtime.SlashRegistry, sh *sessionshell.Shell) {
	reg.AddBuiltin(runtime.SlashCommand{
		Name:         "sh",
		ArgumentHint: "<command>",
		Description:  "run a shell command on the session's shell (the same environment the bash tool, hooks and pigorc use)",
		Action: func(args string) string {
			return runShellCommand(sh, args)
		},
	})
}

// runShellCommand runs command on the session's shell and returns the block to
// show: the command's combined output, plus its exit status when it failed. It
// is exported so the REPL/TUI tests can assert the result without going through
// the registry.
func runShellCommand(sh *sessionshell.Shell, command string) string {
	command = strings.TrimSpace(command)
	if command == "" {
		return "usage: /sh <command>"
	}
	if sh == nil {
		return "/sh: this session has no shell (tools are disabled)"
	}
	ctx, cancel := context.WithTimeout(context.Background(), shellCommandTimeout)
	defer cancel()

	var out bytes.Buffer
	code := sh.Run(ctx, command, sessionshell.RunOptions{Stdout: &out, Stderr: &out})

	text := strings.TrimRight(out.String(), "\n")
	switch {
	case ctx.Err() != nil:
		return fmt.Sprintf("%s\n[timed out after %s; the command was stopped, and whatever it already did to the shell stands]", text, shellCommandTimeout)
	case code == 0 && text == "":
		return "(no output)"
	case code == 0:
		return text
	default:
		return fmt.Sprintf("%s\n[exit status %d]", text, code)
	}
}
