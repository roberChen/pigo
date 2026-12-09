// This file implements Runner.Run: executing a single hook command with the
// event payload on stdin, a per-hook timeout, bounded output capture, and
// exit-code classification. Commands run on the session's shell
// (internal/sessionshell) unless an explicit Shell is configured, so hooks need
// no system sh or coreutils and see the same environment every other command of
// the session sees. All isolation guarantees (timeout stop, output cap, error
// containment) live here.
package hooks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/roberChen/pigo/internal/sessionshell"
)

// MaxOutputBytes caps the bytes captured from a hook's stdout and stderr each
// (FR-13). Output beyond this is dropped and the truncation is flagged; the
// captured prefix is still parsed so a hook that prints a small JSON decision
// followed by noise still works.
const MaxOutputBytes = 1 << 20 // 1 MB

// blockExitCode is the exit code that signals a block (Claude Code semantics):
// the command exited 2, stderr carries the reason.
const blockExitCode = 2

// Runner executes hook commands. Shell optionally names a system shell; empty
// (the default) runs the command on the session's shell, or on a throwaway one
// when no session shell was wired. ProjectDir is the working directory hook
// commands run in (the project root). ExtraEnv is appended to the process
// environment (PIGO_* variables).
type Runner struct {
	Shell      string
	ProjectDir string
	WarnLog    io.Writer
	// Session is the session's shell. Hook commands run on it as foreground
	// commands, so a hook sees what the session exported and defined, and what it
	// exports or defines is there for the next command. Nil means no session:
	// each hook command gets a throwaway shell.
	Session *sessionshell.Shell

	// warnedFunction guards the one-time diagnostic for a function hook run
	// without a session shell (see warnFunctionHookWithoutSession).
	warnedFunction sync.Map
}

// Run executes one hook, writing input as a single-line JSON document to the
// command's stdin. It returns the parsed HookOutput and a non-nil error only
// for an execution *failure* (could not start, timed out, or exited non-zero
// and non-2). A clean exit 0 or a block (exit 2) both return err == nil; the
// caller distinguishes a block via HookOutput.blocks(). The PIGO_* environment
// variables are injected on top of the command's environment.
func (r *Runner) Run(ctx context.Context, h HookConfig, input HookInput) (HookOutput, error) {
	r.warnFunctionHookWithoutSession(h)
	payload, err := json.Marshal(input)
	if err != nil {
		return HookOutput{}, fmt.Errorf("marshal hook input: %w", err)
	}

	timeout := time.Duration(h.TimeoutSeconds()) * time.Second
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var stdout, stderr cappedBuffer
	stdout.limit = MaxOutputBytes
	stderr.limit = MaxOutputBytes

	var exitCode int
	switch {
	case r.Shell != "":
		// An explicit shell is an operator override: run it as a subprocess.
		cmd := exec.CommandContext(runCtx, r.Shell, "-c", h.Command)
		cmd.Dir = r.ProjectDir
		cmd.Env = append(os.Environ(), r.hookEnv(input)...)
		cmd.Stdin = bytes.NewReader(payload)
		// On timeout a grandchild can inherit the output pipes and keep them open;
		// WaitDelay force-closes them so Run returns promptly.
		cmd.WaitDelay = time.Second
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		runErr := cmd.Run()
		if runErr != nil {
			var ee *exec.ExitError
			if errors.As(runErr, &ee) {
				exitCode = ee.ExitCode()
			} else {
				return HookOutput{}, fmt.Errorf("hook failed to run: %w", runErr)
			}
		}
	case r.Session != nil:
		exitCode = r.Session.Run(runCtx, h.Command, sessionshell.RunOptions{
			Dir:    r.ProjectDir,
			Env:    r.hookEnv(input),
			Stdin:  bytes.NewReader(payload),
			Stdout: &stdout,
			Stderr: &stderr,
		})
	default:
		exitCode = sessionshell.RunOnce(runCtx, h.Command,
			sessionshell.Options{Dir: r.ProjectDir},
			sessionshell.RunOptions{
				Env:    r.hookEnv(input),
				Stdin:  bytes.NewReader(payload),
				Stdout: &stdout,
				Stderr: &stderr,
			})
	}

	if stdout.truncated() || stderr.truncated() {
		warnf(r.WarnLog, "pigo: hooks: output from command %q exceeded %d bytes and was truncated\n", h.Command, MaxOutputBytes)
	}

	// Timeout: the context deadline fired and the script was stopped.
	if runCtx.Err() == context.DeadlineExceeded {
		return HookOutput{}, fmt.Errorf("hook timed out after %s", timeout)
	}

	switch exitCode {
	case 0:
		out, _ := parseHookOutput(stdout.Bytes())
		return out, nil
	case blockExitCode:
		// Block: prefer a JSON decision if present, else synthesize one from
		// stderr as the reason.
		if out, ok := parseHookOutput(stdout.Bytes()); ok {
			if out.Reason == "" {
				out.Reason = strings.TrimSpace(string(stderr.Bytes()))
			}
			out.Decision = "block"
			return out, nil
		}
		return HookOutput{Decision: "block", Reason: strings.TrimSpace(string(stderr.Bytes()))}, nil
	default:
		return HookOutput{}, fmt.Errorf("hook exited with code %d: %s", exitCode, strings.TrimSpace(string(stderr.Bytes())))
	}
}

// warnFunctionHookWithoutSession explains a failure that would otherwise surface
// as a bare "command not found". A function hook calls a shell function that a
// pigorc defined; that function only exists in the session's shell, so running the
// hook anywhere else cannot work — and the driver that forgot to pass the shell is
// the thing that has to be fixed, which is not something the exit status says.
//
// One line per function name: a missing hook fires on every tool call, so the
// diagnosis must not repeat itself on each dispatch.
func (r *Runner) warnFunctionHookWithoutSession(h HookConfig) {
	if h.Function == "" || r.Session != nil || r.Shell != "" {
		return
	}
	if _, seen := r.warnedFunction.LoadOrStore(h.Function, struct{}{}); seen {
		return
	}
	warnf(r.WarnLog, "pigo: hooks: %q is a shell function from the pigorc, but this hook is not running on the session shell; it will fail with %q. Wire the session's shell into the dispatcher (hooks.WithShell).\n",
		h.Function, h.Function+": command not found")
}

// hookEnv builds the variables a hook command sees on top of its environment:
// the PIGO_* variables derived from the input. On the session shell they are a
// per-command overlay, so they do not leak into the next command.
func (r *Runner) hookEnv(input HookInput) []string {
	return []string{
		"PIGO_SESSION_ID=" + input.SessionID,
		"PIGO_PROJECT_DIR=" + r.ProjectDir,
		"PIGO_EVENT_TYPE=" + input.EventType,
	}
}

// cappedBuffer is an io.Writer that stores at most limit bytes and counts how
// many it dropped, so hook output cannot exhaust memory (FR-13).
type cappedBuffer struct {
	buf     bytes.Buffer
	limit   int
	dropped int
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if c.limit <= 0 {
		return c.buf.Write(p)
	}
	room := c.limit - c.buf.Len()
	if room <= 0 {
		c.dropped += len(p)
		return len(p), nil
	}
	if len(p) > room {
		c.buf.Write(p[:room])
		c.dropped += len(p) - room
		return len(p), nil
	}
	return c.buf.Write(p)
}

// Bytes returns the captured (possibly truncated) output.
func (c *cappedBuffer) Bytes() []byte { return c.buf.Bytes() }

// truncated reports whether any output was dropped by the cap.
func (c *cappedBuffer) truncated() bool { return c.dropped > 0 }
