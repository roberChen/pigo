// This file implements the session shell's extension point: harness-provided
// commands (agent definition and management, configuration, virtual files, ...)
// that the shell resolves before the coreutils and before real programs.
//
// An extension is how the shell becomes a wrapper around the system *for the
// agent* rather than a bare interpreter: the harness teaches the session's shell
// commands that reach into the agent runtime itself, and those commands are
// available everywhere the shell is — a config script, a bash tool call, a hook,
// a sub-agent's forked shell — because they are all the same shell.
//
// An extension is only reached when the command is neither a shell function nor
// a shell builtin, exactly like an external program. A function a config script
// defines therefore still shadows an extension of the same name, which is the
// ordinary shell precedence.
package sessionshell

import (
	"context"
	"io"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/interp"
)

// Extension is one harness-provided command.
type Extension interface {
	// Name is the command word the extension answers to.
	Name() string
	// Run executes the command. Returning nil means exit status 0; return
	// Exit(code) for another status. Any other error is reported to the
	// command's standard error and fails the command with status 1.
	Run(ctx context.Context, inv Invocation) error
}

// Invocation is one call of an extension: the resolved arguments and the
// streams, directory and environment the shell would have given a program.
type Invocation struct {
	// Args is the full argument list, including the command name at Args[0].
	Args   []string
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
	// Dir is the shell's current working directory for this command.
	Dir string
	// Env is the shell's environment for this command, including any per-run
	// overlay.
	Env expand.Environ
	// Shell is the session shell the command runs on. Extensions that manage
	// shell state (or spawn work that needs its own shell) use it.
	Shell *Shell
}

// Exit returns the error an extension returns to end its command with a
// specific status, the way a program exits.
func Exit(code int) error { return interp.ExitStatus(uint8(code & 0xff)) }

// extensionMiddleware resolves the given extensions ahead of the rest of the
// chain.
func (s *Shell) extensionMiddleware(exts []Extension) Middleware {
	byName := make(map[string]Extension, len(exts))
	for _, ext := range exts {
		if ext == nil || ext.Name() == "" {
			continue
		}
		byName[ext.Name()] = ext
	}
	return func(next interp.ExecHandlerFunc) interp.ExecHandlerFunc {
		return func(ctx context.Context, args []string) error {
			ext, ok := byName[args[0]]
			if !ok {
				return next(ctx, args)
			}
			hc := interp.HandlerCtx(ctx)
			return ext.Run(ctx, Invocation{
				Args:   args,
				Stdin:  hc.Stdin,
				Stdout: hc.Stdout,
				Stderr: hc.Stderr,
				Dir:    hc.Dir,
				Env:    hc.Env,
				Shell:  s,
			})
		}
	}
}
