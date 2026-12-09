// This file implements the session shell's command execution: the handler that
// runs programs the interpreter's builtins, the shell's extensions and the
// pure-Go coreutils do not implement, and the environment flattening both it and
// the coreutils need.
package sessionshell

import (
	"context"
	"errors"
	"fmt"
	"os/exec"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/interp"
)

// execMiddleware runs a program the rest of the chain did not implement. It
// mirrors interp's default handler (PATH lookup, cwd/env/stdio inheritance,
// exit-status mapping) while starting the process in its own process group, so
// a cancel tears down the whole tree instead of orphaning helpers. Start
// failures (ENOEXEC scripts, ETXTBSY races) fall back to the stock handler and
// its canonical diagnostics.
func execMiddleware(next interp.ExecHandlerFunc) interp.ExecHandlerFunc {
	return func(ctx context.Context, args []string) error {
		hc := interp.HandlerCtx(ctx)
		path, err := interp.LookPathDir(hc.Dir, hc.Env, args[0])
		if err != nil {
			fmt.Fprintln(hc.Stderr, err)
			return interp.ExitStatus(127)
		}
		cmd := exec.CommandContext(ctx, path)
		cmd.Args = args
		cmd.Env = environ(hc.Env)
		cmd.Dir = hc.Dir
		cmd.Stdin = hc.Stdin
		cmd.Stdout = hc.Stdout
		cmd.Stderr = hc.Stderr
		isolate(cmd)
		cmd.Cancel = func() error { return killTree(cmd) }
		if err := cmd.Start(); err != nil {
			return next(ctx, args)
		}
		if err := cmd.Wait(); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				return interp.ExitStatus(exitErr.ExitCode())
			}
			return err
		}
		return nil
	}
}

// environ flattens the interpreter environment into os/exec form, exporting
// only variables the shell marked for export, as a shell would.
func environ(env expand.Environ) []string {
	var out []string
	env.Each(func(name string, vr expand.Variable) bool {
		if vr.Set && vr.Exported && vr.Kind == expand.String {
			out = append(out, name+"="+vr.Str)
		}
		return true
	})
	return out
}
