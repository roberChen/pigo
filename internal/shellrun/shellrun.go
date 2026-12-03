// This package runs shell scripts in-process with a built-in Bash interpreter,
// so pigo never depends on a system bash/sh: parse, expansion, pipes,
// redirections, loops, functions and conditionals come from mvdan.cc/sh, and the
// common Unix utilities (cat, grep, sed, find, ls, sort, head, mkdir, rm, ...)
// come from charm.land/turtle. Programs neither of them implement (git, go, npm,
// ...) are still resolved on PATH, in the script's own directory and
// environment, so delegating to a real tool keeps working without handing the
// script itself to an external shell.
package shellrun

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"

	"charm.land/turtle/shcoreutils"
	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/interp"
	"mvdan.cc/sh/v3/syntax"
)

// Options configures one script run. The zero value runs in the process's
// working directory with its environment, a closed stdin and discarded output.
type Options struct {
	// Dir is the working directory. Empty means the process's current directory.
	Dir string
	// Env is the script's environment (os.Environ form). Nil inherits the
	// process environment.
	Env []string
	// Stdin is the script's standard input. Nil means no input.
	Stdin io.Reader
	// Stdout and Stderr receive the script's output. Nil discards it; both may be
	// the same writer to interleave, as a terminal does.
	Stdout io.Writer
	Stderr io.Writer
}

// Run executes script to completion and returns its exit status (0 on success).
// A non-zero status is a normal shell outcome, not a Go error: callers inspect
// the status and the captured output. When ctx is canceled the run stops and
// reports 130, the status a shell uses for SIGINT.
func Run(ctx context.Context, script string, opts Options) int {
	file, err := syntax.NewParser().Parse(strings.NewReader(script), "bash")
	if err != nil {
		fmt.Fprintln(errWriter(opts), err)
		return 2 // like bash on a syntax error
	}

	env := opts.Env
	if env == nil {
		env = os.Environ()
	}
	// Callers routinely pass one writer for both streams (pigorc captures a single
	// transcript), and the interpreter may write stdout and stderr from different
	// goroutines when a script backgrounds work or runs external programs. One
	// shared mutex keeps any such aliasing race-free without changing the callers.
	mu := &sync.Mutex{}
	runner, err := interp.New(
		interp.Dir(opts.Dir),
		interp.Env(expand.ListEnviron(env...)),
		interp.StdIO(opts.Stdin, &lockedWriter{mu: mu, w: outWriter(opts)}, &lockedWriter{mu: mu, w: errWriter(opts)}),
		interp.ExecHandlers(shcoreutils.New(), execHandler),
	)
	if err != nil {
		fmt.Fprintf(errWriter(opts), "shell: could not start interpreter: %v\n", err)
		return 1
	}
	err = runner.Run(ctx, file)
	if err == nil {
		return 0
	}
	if code, ok := interp.IsExitStatus(err); ok {
		return int(code)
	}
	if ctx.Err() != nil {
		return 130
	}
	fmt.Fprintln(errWriter(opts), err)
	return 1
}

// lockedWriter serialises writes to w. A script may emit on both streams (and
// from background goroutines) at once, and the sinks are often the same
// non-thread-safe buffer.
type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// outWriter is the script's stdout sink (discarded when unset).
func outWriter(opts Options) io.Writer {
	if opts.Stdout != nil {
		return opts.Stdout
	}
	return io.Discard
}

// errWriter is the script's stderr sink (discarded when unset).
func errWriter(opts Options) io.Writer {
	if opts.Stderr != nil {
		return opts.Stderr
	}
	return io.Discard
}

// execHandler runs a program the interpreter's builtins and the built-in
// utilities do not implement. It mirrors interp's default handler (PATH lookup,
// cwd/env/stdio inheritance, exit-status mapping) while starting the process in
// its own process group, so a cancel tears down the whole tree instead of
// orphaning helpers. Start failures (ENOEXEC scripts, ETXTBSY races) fall back
// to the stock handler and its canonical diagnostics.
func execHandler(next interp.ExecHandlerFunc) interp.ExecHandlerFunc {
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
// only variables the script marked for export, as a shell would.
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

// Process is one running script. Its output has already been written to the
// Options writers; callers observe ExitCode after Done closes.
type Process struct {
	cancel context.CancelFunc
	done   chan struct{}
	code   int
	once   sync.Once
}

// Start runs script on its own goroutine. Cancellation is the caller's grant:
// Start derives its context from ctx, so canceling ctx or calling Cancel stops
// every program and background job the script started.
func Start(ctx context.Context, script string, opts Options) *Process {
	runCtx, cancel := context.WithCancel(ctx)
	p := &Process{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(p.done)
		p.code = Run(runCtx, script, opts)
		cancel()
	}()
	return p
}

// Done closes when the script has finished.
func (p *Process) Done() <-chan struct{} { return p.done }

// ExitCode reports the finished script's status. It is only meaningful after
// Done.
func (p *Process) ExitCode() int { return p.code }

// Cancel stops the script and everything it started.
func (p *Process) Cancel() { p.once.Do(p.cancel) }
