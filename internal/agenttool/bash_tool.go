// This file implements the bash tool (US-018): run a Bash-syntax command,
// streaming stdout/stderr back as tool_execution_update partials, honoring a
// timeout and context cancellation. The command runs on the session's shell
// (internal/sessionshell — mvdan/sh plus charm.land/turtle's pure-Go
// coreutils), so no system bash, sh or coreutils is required on any platform.
// A foreground command executes *on* that shell, not on a copy of it: what it
// exports, defines or changes directory into is the session's state, exactly as
// at an interactive prompt. A command that outlives its timeout keeps the shell
// busy until it exits or is killed — like a terminal — while staying drainable
// and killable through the job store; non-blocking work uses run_in_background,
// which runs on a copy of the state and never writes back. A non-zero exit is
// surfaced as an error (isError) whose message carries the captured output.
package agenttool

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/sessionshell"
)

// bashDefaultTimeout bounds a command that does not specify one.
const bashDefaultTimeout = 2 * time.Minute

// bashMaxTimeout caps any requested timeout.
const bashMaxTimeout = 10 * time.Minute

// bashMaxOutputBytes caps how many bytes of combined stdout/stderr the bash tool
// returns to the model. A single command can emit megabytes (build logs, a big
// cat), which — unlike the timeout cap — would otherwise flow into context whole
// and blow the window. Output past this size is truncated to a head + tail
// preview (see truncateBashOutput), mirroring search's searchMaxResults/"[truncated
// …]" convention. This is the tool's own inner cap; a later executor-layer budget
// may impose a stricter outer limit.
const bashMaxOutputBytes = 30_000

// truncateBashOutput caps s at bashMaxOutputBytes using the shared
// truncateToBudget idiom (head + "[truncated N bytes]" marker + tail, cut on
// UTF-8 rune boundaries). It is the bash tool's own inner cap; the executor
// layer applies a separate, uniform outer budget afterward.
func truncateBashOutput(s string) string {
	return truncateToBudget(s, bashMaxOutputBytes)
}

// trimUTF8Prefix drops trailing bytes of s that form an incomplete rune, so the
// returned prefix ends on a rune boundary.
func trimUTF8Prefix(s string) string {
	for len(s) > 0 {
		if r, size := utf8.DecodeLastRuneInString(s); r == utf8.RuneError && size <= 1 {
			s = s[:len(s)-1]
			continue
		}
		break
	}
	return s
}

// trimUTF8Suffix drops leading bytes of s that form an incomplete rune, so the
// returned suffix starts on a rune boundary.
func trimUTF8Suffix(s string) string {
	for len(s) > 0 {
		if r, size := utf8.DecodeRuneInString(s); r == utf8.RuneError && size <= 1 {
			s = s[1:]
			continue
		}
		break
	}
	return s
}

// BashTool runs shell commands on the session's shell.
type BashTool struct {
	// Shell is the session shell every command runs on: what a command exports,
	// defines or changes directory into is what the next command sees. When nil
	// the tool owns a private shell, created on first use in Dir — what an
	// embedded caller with no session to belong to gets.
	Shell *sessionshell.Shell
	// Dir is the working directory of the tool-owned shell. It is ignored when
	// Shell is set: the session shell has its own directory.
	Dir string
	// Jobs holds background jobs launched with run_in_background. When nil,
	// run_in_background is rejected (the front-end did not wire a store).
	Jobs *BashJobStore

	once  sync.Once
	owned *sessionshell.Shell
}

// shell returns the shell commands run on, creating the tool-owned one on first
// use when the caller wired no session shell.
func (t *BashTool) shell() (*sessionshell.Shell, error) {
	if t.Shell != nil {
		return t.Shell, nil
	}
	var err error
	t.once.Do(func() {
		t.owned, err = sessionshell.New(sessionshell.Options{Dir: t.Dir})
	})
	if err != nil {
		return nil, fmt.Errorf("bash: could not start a shell in %q: %w", t.Dir, err)
	}
	if t.owned == nil {
		return nil, fmt.Errorf("bash: could not start a shell in %q", t.Dir)
	}
	return t.owned, nil
}

// bashToolArgs is the decoded argument shape for BashTool.
type bashToolArgs struct {
	// Command is the shell command line to run.
	Command string `json:"command"`
	// Description says what the call is for, in the model's own words. It is shown
	// in the TUI's tool card and in the sub-session inspector, where a bare command
	// line does not say why a long command is running.
	Description string `json:"description,omitempty"`
	// TimeoutMs optionally overrides the default timeout (milliseconds).
	TimeoutMs int `json:"timeout_ms,omitempty"`
	// RunInBackground detaches the command from the turn: it keeps running after
	// Execute returns, and its output is drained later via bash_output. A
	// background command has no default timeout (so dev servers/watchers run
	// indefinitely); timeout_ms still caps it if given.
	RunInBackground bool `json:"run_in_background,omitempty"`
	// Backgroundable marks a long-running foreground command as one that may be
	// kept alive after its timeout: it is moved into the job store instead of
	// being interrupted, and its output can be drained with bash_output.
	//
	// Off by default, because the default must be a bounded call: a foreground
	// command holds the session shell while it runs, so a command that outlives
	// its timeout and is kept alive would block every later command. Set it for a
	// build, a test suite or a server you intend to keep watching.
	Backgroundable bool `json:"backgroundable,omitempty"`
}

// Name implements AgentTool.
func (t *BashTool) Name() string { return "bash" }

// Description implements AgentTool.
func (t *BashTool) Description() string {
	return "Run a shell command, streaming stdout/stderr. A non-zero exit code " +
		"is reported as an error. Give a timeout_ms (default 2 minutes, capped at " +
		"10) and the command is interrupted when it reaches it. " +
		"Set backgroundable=true for a command you intend to keep watching (a " +
		"build, a test run, a server): it is then moved to the background at its " +
		"timeout instead of being killed, and you keep draining it with " +
		"bash_output and stop it with kill_bash. " +
		"Set run_in_background=true to start a long-running command in the " +
		"background right away (dev servers, watchers): it returns immediately " +
		"with a bash_id. " +
		"Commands are interpreted in-process (bash syntax with pure-Go " +
		"coreutils), so echo/cat/grep/sed/find/ls and pipelines work without a " +
		"system shell; other programs such as git or go still run from PATH. " +
		"Every command runs on the session's shell, so state carries over: a " +
		"variable you export, a function you define or a directory you cd into " +
		"is still there in the next command. Shell options (set -e), traps and " +
		"positional parameters do not carry over. A foreground command holds the " +
		"session shell while it runs, so a background command (run_in_background) " +
		"runs on its own copy of the state, concurrently, and never changes the " +
		"session's. Use description to say what the command is for; it is shown " +
		"next to the call instead of the raw command line."
}

// Schema implements AgentTool.
func (t *BashTool) Schema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "command":     {"type": "string", "description": "Shell command line to run."},
    "description": {"type": "string", "description": "What this call is for, in one short phrase. Shown in the UI and in the sub-agent inspector instead of the raw command."},
    "timeout_ms":  {"type": "integer", "description": "Timeout in milliseconds (default 120000, capped at 600000). The command is interrupted at it, unless backgroundable is set.", "minimum": 0},
    "backgroundable": {"type": "boolean", "description": "Keep the command alive at its timeout by moving it to the background (bash_output drains it, kill_bash stops it) instead of interrupting it. Off by default: a kept-alive foreground command holds the session shell."},
    "run_in_background": {"type": "boolean", "description": "Start in the background immediately and return a bash_id; drain output with bash_output, stop with kill_bash."}
  },
  "required": ["command"],
  "additionalProperties": false
}`)
}

// ExecutionMode implements AgentTool. Commands can have side effects → sequential.
func (t *BashTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionSequential
}

// Execute implements AgentTool. It streams combined stdout/stderr via onUpdate,
// enforces a timeout, and kills the process tree on context cancellation
// (Ctrl-C / a canceled run). A non-zero exit returns a Go error (→ isError)
// carrying the exit code and output.
//
// A command that outlives its timeout is not killed: it is adopted by the job
// store and keeps running in the background, returning a bash_id the model can
// drain with bash_output. That is what makes a slow build or a forgotten server
// usable instead of a hard failure; a tool without a wired store (tests, an
// embedded use) keeps the historical timeout error.
func (t *BashTool) Execute(ctx context.Context, id string, args json.RawMessage, onUpdate agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	a, bad := decodeArgs[bashToolArgs](args, "bash")
	if bad != nil {
		return *bad, nil
	}
	if a.Command == "" {
		return errorResult("bash: command is required"), nil
	}

	sh, err := t.shell()
	if err != nil {
		return errorResult(err.Error()), nil
	}

	if a.RunInBackground {
		return t.startBackground(sh, a)
	}

	timeout := bashDefaultTimeout
	if a.TimeoutMs > 0 {
		timeout = time.Duration(a.TimeoutMs) * time.Millisecond
	}
	if timeout > bashMaxTimeout {
		timeout = bashMaxTimeout
	}
	return t.runForeground(ctx, sh, a, timeout, onUpdate)
}

// runForeground runs command and waits for it, a timeout, or cancellation. The
// run is deliberately NOT bound to ctx: a backgroundable command outliving its
// timeout must survive the turn context that is canceled when the turn ends.
// Cancellation is therefore handled explicitly here.
//
// The timeout is a bound, not a suggestion: unless the call is backgroundable,
// reaching it interrupts the command like Ctrl-C and reports a timeout. That is
// what keeps a mistaken long-running command from holding the session shell —
// which is why backgroundable is opt-in rather than the default.
func (t *BashTool) runForeground(ctx context.Context, sh *sessionshell.Shell, a bashToolArgs, timeout time.Duration, onUpdate agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	job := newBashJob(a.Command)
	job.setOnUpdate(onUpdate)
	w := job.writer()

	run := sh.Start(context.Background(), a.Command, sessionshell.RunOptions{
		Stdout: w, Stderr: w,
	})
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case <-run.Done():
		return finishForegroundJob(job, run.ExitCode())
	case <-ctx.Done():
		// A command that finished at the same moment wins the race: report its
		// real result instead of a cancellation it did not suffer.
		select {
		case <-run.Done():
			return finishForegroundJob(job, run.ExitCode())
		default:
		}
		return cancelForeground(run, job)
	case <-timer.C:
		select {
		case <-run.Done():
			return finishForegroundJob(job, run.ExitCode())
		default:
		}
		if !a.Backgroundable {
			return timeoutForeground(run, job, timeout)
		}
		return t.backgroundAfterTimeout(run, job, timeout)
	}
}

// finishForegroundJob records the terminal state and shapes the ordinary
// success/failure result.
func finishForegroundJob(job *BashJob, code int) (agentcore.AgentToolResult, error) {
	msg := shellExitMessage(code)
	job.finish(code, msg)
	output := truncateBashOutput(job.fullOutput())

	if code != 0 {
		return agentcore.AgentToolResult{
				Content: agentcore.ContentList{agentcore.NewTextContent(output)},
				Details: map[string]any{"exitCode": code},
			},
			fmt.Errorf("bash: command exited with code %d\n%s", code, output)
	}

	return agentcore.AgentToolResult{
		Content: agentcore.ContentList{agentcore.NewTextContent(output)},
		Details: map[string]any{"exitCode": 0},
	}, nil
}

// timeoutForeground interrupts a command that reached its timeout and reports
// what it produced. It is the default, because a foreground command holds the
// session shell: letting it run on would make every later command wait. The
// interruption is Ctrl-C, not a rollback — whatever the command already did to
// the shell's state stands, as it would at a prompt.
func timeoutForeground(run *sessionshell.Run, job *BashJob, timeout time.Duration) (agentcore.AgentToolResult, error) {
	job.setOnUpdate(nil)
	run.Cancel()
	<-run.Done()
	code := run.ExitCode()
	job.finish(code, shellExitMessage(code))
	output := truncateBashOutput(job.fullOutput())
	return agentcore.AgentToolResult{
			Content: agentcore.ContentList{agentcore.NewTextContent(output)},
			Details: map[string]any{"exitCode": code, "timedOut": true},
		},
		fmt.Errorf("bash: command timed out after %s and was interrupted\n%s", timeout, output)
}

// cancelForeground stops a run because its context was canceled (Ctrl-C, or the
// run being torn down) and reports the captured output. Cancelling also tears
// down every program the command started.
func cancelForeground(run *sessionshell.Run, job *BashJob) (agentcore.AgentToolResult, error) {
	job.setOnUpdate(nil)
	run.Cancel()
	<-run.Done()
	code := run.ExitCode()
	job.finish(code, shellExitMessage(code))
	output := truncateBashOutput(job.fullOutput())
	return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent(output)}},
		fmt.Errorf("bash: command canceled\n%s", output)
}

// backgroundAfterTimeout keeps a backgroundable foreground command that outlived
// its timeout alive: it moves the job into the store so bash_output can drain it
// and kill_bash can stop it. The command is still running on the session's shell
// (it was launched there and cannot be moved), so the shell stays busy until it
// exits or is killed — the caller asked for that by marking the call
// backgroundable. Without a store there is nothing to address it by, so it is
// interrupted and reported as a timeout instead.
func (t *BashTool) backgroundAfterTimeout(run *sessionshell.Run, job *BashJob, timeout time.Duration) (agentcore.AgentToolResult, error) {
	job.setOnUpdate(nil)

	if t.Jobs == nil {
		run.Cancel()
		<-run.Done()
		code := run.ExitCode()
		job.finish(code, shellExitMessage(code))
		output := truncateBashOutput(job.fullOutput())
		return agentcore.AgentToolResult{Content: agentcore.ContentList{agentcore.NewTextContent(output)}},
			fmt.Errorf("bash: command timed out after %s\n%s", timeout, output)
	}

	t.Jobs.register(job, run.Cancel)
	go func() {
		<-run.Done()
		code := run.ExitCode()
		job.finish(code, shellExitMessage(code))
	}()

	reason := fmt.Sprintf("bash: TIMEOUT — the command was still running after %s, so it was moved to the background instead of being killed (it keeps running).", timeout)
	return agentcore.AgentToolResult{
		Content: agentcore.ContentList{agentcore.NewTextContent(backgroundNotice(reason, job))},
		Details: map[string]any{"bash_id": job.ID, "background": true, "timedOut": true},
	}, nil
}

// backgroundNotice formats the result of a command that is now running in the
// background: what happened to it (a timeout, or an explicit run_in_background
// request), its bash_id, and the exact calls that follow it. A foreground
// command that outlived its timeout has already consumed the turn's worth of
// time, so this notice is the only place the model learns the job still exists
// and how to reach its output or wait for it — write it as instructions, not as
// decoration.
func backgroundNotice(reason string, job *BashJob) string {
	var b strings.Builder
	b.WriteString(reason)
	fmt.Fprintf(&b, "\nbash_id: %s\n\n", job.ID)
	b.WriteString("Follow-up calls:\n")
	fmt.Fprintf(&b, "  bash_output {\"bash_id\": %q}  — output collected so far, returns immediately\n", job.ID)
	fmt.Fprintf(&b, "  bash_output {\"bash_id\": %q, \"wait_ms\": 30000}  — wait up to 30s for new output, then return\n", job.ID)
	fmt.Fprintf(&b, "  bash_output {\"bash_id\": %q, \"wait_for_exit\": true, \"wait_ms\": 120000}  — wait until it finishes\n", job.ID)
	fmt.Fprintf(&b, "  kill_bash {\"bash_id\": %q}  — stop it\n", job.ID)
	if partial := truncateBashOutput(job.fullOutput()); partial != "" {
		b.WriteString("\npartial output so far:\n")
		b.WriteString(partial)
	}
	return b.String()
}

// shellExitMessage describes a non-zero exit status the way a shell's caller
// expects to see it ("" for success).
func shellExitMessage(code int) string {
	if code == 0 {
		return ""
	}
	return fmt.Sprintf("exit status %d", code)
}

// startBackground launches the command detached from the turn context and
// returns immediately with a bash_id. The job runs under its own cancelable
// context (rooted at context.Background(), not the turn ctx which is canceled
// when the turn ends), so it survives past Execute. A background command has no
// default timeout — a dev server or watcher is expected to run indefinitely —
// but an explicit timeout_ms still caps it. Its combined output accumulates in
// the job's buffer for bash_output to drain; kill_bash cancels its context.
//
// It runs on a copy of the session shell's state as of its launch: it sees what
// earlier commands exported and defined, and nothing it does reaches the
// session.
func (t *BashTool) startBackground(sh *sessionshell.Shell, a bashToolArgs) (agentcore.AgentToolResult, error) {
	if t.Jobs == nil {
		return errorResult("bash: run_in_background is not available in this environment"), nil
	}

	var jobCtx context.Context
	var cancelCtx context.CancelFunc
	if a.TimeoutMs > 0 {
		timeout := time.Duration(a.TimeoutMs) * time.Millisecond
		if timeout > bashMaxTimeout {
			timeout = bashMaxTimeout
		}
		jobCtx, cancelCtx = context.WithTimeout(context.Background(), timeout)
	} else {
		jobCtx, cancelCtx = context.WithCancel(context.Background())
	}

	// kill_bash/KillAll go through this func so stopping a job takes the whole
	// process tree with it.
	job := t.Jobs.create(a.Command, cancelCtx)
	w := job.writer()

	run := sh.StartBackground(jobCtx, a.Command, sessionshell.RunOptions{
		Stdout: w, Stderr: w,
	})

	go func() {
		<-run.Done()
		cancelCtx()
		code := run.ExitCode()
		job.finish(code, shellExitMessage(code))
	}()

	reason := fmt.Sprintf("bash: started in the background (no default timeout; it keeps running until it exits or kill_bash stops it): %s", a.Command)
	return agentcore.AgentToolResult{
		Content: agentcore.ContentList{agentcore.NewTextContent(backgroundNotice(reason, job))},
		Details: map[string]any{"bash_id": job.ID, "background": true},
	}, nil
}
