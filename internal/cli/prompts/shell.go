// This file implements the /sh slash command: run a shell command on the
// session's shell, by hand. It is the user's counterpart to the model's bash
// tool, and it is deliberately the same shell — the environment the pigorc was
// evaluated in, the one a hook runs on, the one whose state (exported variables,
// functions, aliases, the working directory) carries from command to command.
//
// It is registered by the driver (not by BuildSlashRegistry) because it closes
// over the session's shell, which only the driver's assembly owns — the same
// reason /jobs, /mcp and /trust are installed separately.
package prompts

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/roberChen/pigo/internal/runtime"
	"github.com/roberChen/pigo/internal/sessionshell"
)

// shellCommandTimeout bounds a /sh command. A command typed by hand runs on the
// front-end's goroutine and holds the session shell while it runs, so an
// unbounded one would freeze both; a command that outlives this is stopped like
// Ctrl-C. Long-running work belongs in the model's bash tool with
// run_in_background.
const shellCommandTimeout = 2 * time.Minute

// RegisterShellCommand installs /sh against the session's shell. A nil shell
// (--no-tools, or an embedding with no session) still registers the command, so
// /help stays stable; it then reports that there is no shell to run on.
func RegisterShellCommand(reg *runtime.SlashRegistry, sh *sessionshell.Shell) {
	reg.AddBuiltin(runtime.SlashCommand{
		Name:         "sh",
		ArgumentHint: "<command>",
		Description:  "run a shell command on the session's shell (the same environment the bash tool, hooks and pigorc use)",
		Action: func(args string) string {
			return RunShellCommand(sh, args)
		},
	})
}

// RunShellCommand runs command on the session's shell and returns the block to
// show: the command's combined output, plus its exit status when it failed. It
// is exported so the REPL/TUI tests can assert the result without going through
// the registry.
func RunShellCommand(sh *sessionshell.Shell, command string) string {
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
