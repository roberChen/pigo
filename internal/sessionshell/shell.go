// Package sessionshell implements the session shell (spec-session-shell): the
// one Bash execution environment a pigo session owns.
//
// Before it, a session had as many shells as it had callers: the pigorc
// evaluation, every bash tool call, every hook and every compaction trigger
// built its own throwaway interpreter, so nothing one of them did could be seen
// by the next. The session shell replaces that with one long-lived state that
// every bash-executing feature of the session runs on. A command the model runs
// in the bash tool and a command a hook runs are the same shell, which is what
// makes "a config command typed in the bash tool takes effect" possible at all.
//
// # State
//
// The shell's state is variables, the exported environment, functions, aliases
// and the working directory. It survives from command to command. What does not
// survive, by design: shell options (`set -e`, `set -u`, `shopt ...`), positional
// parameters and traps. Each command is a complete script — a hook that turns on
// errexit must not make the next bash tool call abort on its first non-zero
// status, and an EXIT trap installed by a config script must not fire at the end
// of every later command.
//
// # Execution model
//
// The root shell holds the session's authoritative state, and a foreground run
// (the bash tool, a hook, the pigorc evaluation, /sh) executes **on it directly**
// — it is the shell operating, not a child of it. That is what makes the state
// continuous: `export`, `cd`, a function definition are the shell's own, exactly
// as they would be for a command typed at an interactive prompt. Bash semantics
// hold throughout, including the awkward one: a command interrupted half-way
// keeps what it already did (`export A=1; sleep 100` + Ctrl-C leaves A set).
//
// Foreground runs are serialized, so there is no concurrent writer to the state
// and no merge to reconcile. A foreground command that outlives its timeout
// keeps the shell busy until it exits or is killed — like a terminal, where a
// long command blocks the prompt — while its output stays drainable and it
// remains killable. Non-blocking work uses StartBackground.
//
// The other shells in the session are its **children**:
//
//   - StartBackground (run_in_background) runs on a copy of the committed state,
//     concurrently, and never writes back — a dev server must not change the
//     session's environment.
//   - Fork is the shell of a spawned child session (a sub-agent): a child shell
//     seeded from the parent's committed state, so the parent's `export` reached
//     it, and an independent state of its own, so the child cannot rewrite the
//     parent.
//
// A child is owned by the shell that forked it: closing a shell closes its
// children too, recursively.
//
// # Implementation
//
// Parsing, expansion, pipes, redirections, loops, functions and conditionals
// come from mvdan.cc/sh; the common Unix utilities (cat, grep, sed, find, ls,
// sort, head, mkdir, rm, ...) come from charm.land/turtle's pure-Go coreutils;
// programs neither of them implements (git, go, npm, ...) are resolved on PATH
// and run as real processes, so no system bash or coreutils is required.
package sessionshell

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"charm.land/turtle/shcoreutils"
	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/interp"
	"mvdan.cc/sh/v3/syntax"
)

// Middleware is one exec-handler middleware in the shell's command resolution
// chain. The chain runs in order: the shell's own extensions first, then any
// middlewares the caller supplied, then the pure-Go coreutils, then real
// programs from PATH.
type Middleware = func(next interp.ExecHandlerFunc) interp.ExecHandlerFunc

// Options configures a new Shell. The zero value runs in the process's working
// directory with its environment.
type Options struct {
	// Dir is the shell's initial working directory. Empty means the process's
	// current directory.
	Dir string
	// Env is the shell's base environment (os.Environ form). Nil inherits the
	// process environment.
	Env []string
	// Extensions are harness-provided commands (agent definition, virtual files,
	// ...) resolved before coreutils and external programs. See Extension.
	Extensions []Extension
	// Middlewares are extra exec-handler middlewares, appended after the
	// extensions and before the coreutils.
	Middlewares []Middleware
}

// RunOptions configures one run on the shell. The zero value runs with no
// input and discarded output.
type RunOptions struct {
	// Stdin is the command's standard input. Nil means no input.
	Stdin io.Reader
	// Stdout and Stderr receive the command's output. Nil discards it; both may
	// be the same writer to interleave, as a terminal does.
	Stdout io.Writer
	Stderr io.Writer
	// Dir, when non-empty, is the directory the command starts in instead of the
	// shell's own. The shell's directory is restored afterwards, so a caller
	// that needs a fixed directory (a hook's project dir) does not fight a `cd`
	// the previous command performed.
	Dir string
	// Env holds variables exported for this command only, in os.Environ form.
	// They are visible to the command and to every program it starts, and the
	// shell's own values are restored afterwards, so a hook's PIGO_SESSION_ID
	// does not leak into the next command.
	Env []string
}

// restoreTimeout bounds the scaffolding the shell runs after a command to undo
// its own per-run environment and traps. It never runs user code beyond a few
// assignments, so it is generous enough to be safe and short enough that a
// teardown cannot hang.
const restoreTimeout = 5 * time.Second

// Shell is one session's bash environment. It is safe for concurrent use.
type Shell struct {
	// runSem serializes foreground runs: whoever holds it is the only writer of
	// the shell's state. It is a one-slot semaphore rather than a mutex so a
	// caller waiting for the shell (a hook, a compaction trigger) gives up when
	// its own deadline passes instead of queueing indefinitely.
	runSem chan struct{}
	// stateMu guards the committed snapshot and its mirror, which background
	// runs and forks read while a foreground run may be in flight.
	stateMu sync.Mutex

	// base is the shell's live state, and the runner a foreground command
	// executes on. It is only touched while runSem is held, because
	// interp.Runner is not safe for concurrent use.
	base *interp.Runner
	// committed is a snapshot of base as of the last completed foreground run.
	// It is never run itself; it seeds background runs and forks.
	committed *interp.Runner
	// streams is the indirection installed as base's standard output and error.
	// The interpreter captures its streams once, at its first reset, and reuses
	// them for process substitutions and `exec` redirections, so a run cannot
	// hand it new original streams — it retargets the indirection instead.
	streams *streamSet

	// vars and dir mirror the committed state in a form that can be read
	// without running anything: interp keeps a runner's variables in an
	// unexported overlay, so the shell copies them out after every foreground
	// run.
	vars map[string]expand.Variable
	dir  string

	// env is the base environment the shell was created with (for forks).
	env []string

	// ran records whether base has executed a command. Until it has, the runner
	// has no expand configuration and the option setters must not touch it; the
	// baseline was already applied when the shell was built. Guarded by runSem.
	ran bool

	// parent is the shell this one was forked from, nil for a session's root.
	parent *Shell

	mu     sync.Mutex
	runs   map[*Run]struct{}
	closed bool
	// children are the shells forked from this one. Closing this shell closes
	// them, so a session's shell tree cannot outlive the session.
	children map[*Shell]struct{}
}

// New creates a session shell.
func New(opts Options) (*Shell, error) {
	env := opts.Env
	if env == nil {
		env = os.Environ()
	}
	streams := newStreamSet()
	s := &Shell{
		runSem:   make(chan struct{}, 1),
		streams:  streams,
		env:      env,
		vars:     map[string]expand.Variable{},
		runs:     map[*Run]struct{}{},
		children: map[*Shell]struct{}{},
	}
	middlewares := make([]Middleware, 0, len(opts.Extensions)+len(opts.Middlewares)+2)
	if len(opts.Extensions) > 0 {
		middlewares = append(middlewares, s.extensionMiddleware(opts.Extensions))
	}
	middlewares = append(middlewares, opts.Middlewares...)
	middlewares = append(middlewares, shcoreutils.New(), execMiddleware)

	base, err := interp.New(
		interp.Dir(opts.Dir),
		interp.Env(expand.ListEnviron(env...)),
		interp.StdIO(nil, streams.stdout(), streams.stderr()),
		interp.ExecHandlers(middlewares...),
		// A session shell is the session's login shell, not a script: aliases
		// defined by a config file must expand in later commands.
		interp.Interactive(true),
	)
	if err != nil {
		return nil, err
	}
	// The option baseline is applied before the first reset, which is the only
	// point at which the setters may run on a runner that has never executed
	// anything; execute applies it again before every later command.
	resetOptions(base)
	// Reset now rather than on the first run, so the runner captures the
	// indirection writers above as its original streams.
	base.Reset()
	s.base = base
	s.dir = base.Dir
	s.refreshCommitted()
	return s, nil
}

// Run executes script as a foreground command and returns its exit status (0 on
// success). A non-zero status is a normal shell outcome, not a Go error:
// callers inspect the status and the captured output. When ctx is canceled the
// run stops and reports 130, the status a shell uses for SIGINT.
//
// Foreground runs are serialized and execute on the shell's own state, so what a
// command changes — a variable, a function, the working directory — is what the
// next command sees, exactly as at an interactive prompt. Waiting for the shell
// is part of the run: a caller whose context expires while another command holds
// it gets 130 rather than queueing indefinitely.
func (s *Shell) Run(ctx context.Context, script string, opts RunOptions) int {
	r := s.Start(ctx, script, opts)
	<-r.Done()
	return r.ExitCode()
}

// Start runs script as a foreground command on its own goroutine and returns a
// handle to it. Cancellation is the caller's grant: Start derives its context
// from ctx, so canceling ctx or calling Cancel stops every program the command
// started.
func (s *Shell) Start(ctx context.Context, script string, opts RunOptions) *Run {
	return s.spawn(ctx, func(ctx context.Context) int {
		return s.runForeground(ctx, script, opts)
	})
}

// StartBackground runs script on a copy of the committed state: it is concurrent
// with everything else and never writes anything back, so a dev server can run
// without holding the shell hostage and a background command's `cd` or `export`
// is invisible to the session.
//
// The copy is taken synchronously, before StartBackground returns, so the
// command sees the state as of its launch even if a foreground run starts
// immediately afterwards.
func (s *Shell) StartBackground(ctx context.Context, script string, opts RunOptions) *Run {
	s.stateMu.Lock()
	work := s.committed.Subshell()
	s.stateMu.Unlock()
	return s.spawn(ctx, func(ctx context.Context) int {
		return s.execute(ctx, work, script, opts, false)
	})
}

// Fork returns a child shell seeded from this shell's committed state: the shell
// of a spawned child session (a sub-agent). The child shares nothing mutable
// with the parent — a variable it exports, a directory it changes into, a
// function it defines stays in the child — so a delegated agent cannot rewrite
// the session, while the parent's `export` reached it.
//
// The fork is owned by this shell: closing the parent closes it.
func (s *Shell) Fork() *Shell {
	s.stateMu.Lock()
	seed := s.committed.Subshell()
	vars := maps.Clone(s.vars)
	s.stateMu.Unlock()

	streams := newStreamSet()
	// The copy inherited the parent's streams; give it its own indirection.
	_ = interp.StdIO(nil, streams.stdout(), streams.stderr())(seed)

	child := &Shell{
		runSem:   make(chan struct{}, 1),
		base:     seed,
		streams:  streams,
		vars:     vars,
		dir:      seed.Dir,
		env:      s.env,
		parent:   s,
		runs:     map[*Run]struct{}{},
		children: map[*Shell]struct{}{},
	}
	child.refreshCommitted()

	// A fork taken from an already-closed shell starts closed rather than
	// leaking.
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		child.Close()
		return child
	}
	s.children[child] = struct{}{}
	s.mu.Unlock()
	return child
}

// Parent returns the shell this one was forked from, or nil for a session's root
// shell.
func (s *Shell) Parent() *Shell {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.parent
}

// ChildCount reports how many live shells were forked from this one.
func (s *Shell) ChildCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.children)
}

// Dir returns the shell's working directory as of the last completed foreground
// run. It never blocks on a run in flight.
func (s *Shell) Dir() string {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	return s.dir
}

// Lookup returns the value of an exported variable as of the last completed
// foreground run.
func (s *Shell) Lookup(name string) (string, bool) {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	v, ok := s.vars[name]
	if !ok || !v.IsSet() || !v.Exported || v.Kind != expand.String {
		return "", false
	}
	return v.Str, true
}

// Environ returns the exported environment as of the last completed foreground
// run, in os.Environ form and sorted by name.
func (s *Shell) Environ() []string {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	out := make([]string, 0, len(s.vars))
	for name, v := range s.vars {
		if v.IsSet() && v.Exported && v.Kind == expand.String {
			out = append(out, name+"="+v.Str)
		}
	}
	slices.Sort(out)
	return out
}

// Close cancels every run still in flight on this shell and closes the shells it
// forked, recursively: a child session's shell does not outlive the session that
// spawned it. It does not wait for anything — a caller that needs the processes
// gone waits on the Run handles it kept.
func (s *Shell) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	runs := make([]*Run, 0, len(s.runs))
	for r := range s.runs {
		runs = append(runs, r)
	}
	children := make([]*Shell, 0, len(s.children))
	for c := range s.children {
		children = append(children, c)
	}
	s.children = map[*Shell]struct{}{}
	parent := s.parent
	s.mu.Unlock()

	// Detach from the parent's registry so a long-lived parent does not keep a
	// closed child forever.
	if parent != nil {
		parent.mu.Lock()
		delete(parent.children, s)
		parent.mu.Unlock()
	}

	for _, r := range runs {
		r.Cancel()
	}
	for _, c := range children {
		c.Close()
	}
}

// runForeground executes one command on the root shell itself. Holding the
// foreground slot is the whole synchronization: the shell is not shared while it
// runs, so the command *is* the shell operating and whatever it changes is the
// session's state, exactly as at an interactive prompt.
//
// A command that is interrupted keeps what it already did, which is bash's
// behavior. A command that outlives its timeout keeps the slot until it exits or
// is killed, so the next command waits (or gives up on its own context) instead
// of racing it.
func (s *Shell) runForeground(ctx context.Context, script string, opts RunOptions) int {
	select {
	case s.runSem <- struct{}{}:
	case <-ctx.Done():
		return 130
	}
	defer func() { <-s.runSem }()

	code := s.execute(ctx, s.base, script, opts, true)
	s.refreshCommitted()
	return code
}

// execute runs one command on work. foreground marks a run on the shell's own
// state: only then does the shell undo its per-run scaffolding (environment
// overlay, traps, directory override) afterwards, because only then would the
// leftovers be visible to a later command.
func (s *Shell) execute(ctx context.Context, work *interp.Runner, script string, opts RunOptions, foreground bool) int {
	out, errw := runSinks(opts)

	// The shell's own values are captured before the overlay is applied: after
	// the command they are gone, overwritten by the overlay.
	previous := captureOverlay(work, opts.Env)

	program, err := parseProgram(script, exportSource(opts.Env))
	if err != nil {
		fmt.Fprintln(errw, err)
		return 2 // like bash on a syntax error
	}

	if foreground {
		// A foreground run's runner has the shell's indirection as its original
		// streams, which is what process substitutions (`>(cmd)`) and `exec`
		// redirections write to; point them at this run's sinks for as long as
		// the run holds the shell. Ordinary output does not go through them:
		// every run gets its own writers below, so a background run keeps
		// writing to its own sinks regardless.
		s.streams.set(out, errw)
		defer s.streams.clear()
	}
	if err := interp.StdIO(opts.Stdin, out, errw)(work); err != nil {
		fmt.Fprintln(errw, "shell: could not set standard streams:", err)
		return 1
	}

	// A runner only has an expand configuration once it has run something; until
	// then the baseline applied at construction is what it already has.
	if !foreground || s.ran {
		resetOptions(work)
	}

	// A directory override is scaffolding, not state: the command starts there
	// and the shell's directory is put back afterwards.
	prevDir := ""
	if dir := strings.TrimSpace(opts.Dir); dir != "" && dir != work.Dir {
		prevDir = work.Dir
		if err := interp.Dir(dir)(work); err != nil {
			fmt.Fprintln(errw, "shell:", err)
			return 1
		}
	}

	code := statusFromError(ctx, work.Run(ctx, program), errw)
	if !foreground {
		return code
	}
	s.ran = true

	if prevDir != "" {
		_ = interp.Dir(prevDir)(work)
	}
	resetOptions(work)
	// The undo runs on a fresh context: the command's own context may already be
	// canceled, and leaving an overlay variable or an EXIT trap behind would
	// leak into every later command.
	if undo := undoSource(previous); undo != "" {
		if file, perr := parseProgram(undo, ""); perr == nil {
			undoCtx, cancel := context.WithTimeout(context.Background(), restoreTimeout)
			_ = work.Run(undoCtx, file)
			cancel()
		}
	}
	return code
}

// refreshCommitted republishes the snapshot background runs and forks are seeded
// from. The caller must hold runSem (base must not be executing).
func (s *Shell) refreshCommitted() {
	snapshot := s.base.Subshell()
	vars := maps.Clone(s.base.Vars)
	dir := s.base.Dir
	s.stateMu.Lock()
	s.committed = snapshot
	s.vars = vars
	s.dir = dir
	s.stateMu.Unlock()
}

// spawn starts fn on its own goroutine and returns the handle tracking it. On a
// closed shell nothing starts: the run is already finished with 130, the status a
// shell reports for an interrupt, so a caller cannot resurrect a shell its owner
// closed.
func (s *Shell) spawn(ctx context.Context, fn func(context.Context) int) *Run {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		r := &Run{cancel: func() {}, done: make(chan struct{}), code: 130}
		close(r.done)
		return r
	}

	runCtx, cancel := context.WithCancel(ctx)
	r := &Run{cancel: cancel, done: make(chan struct{})}
	s.mu.Lock()
	s.runs[r] = struct{}{}
	s.mu.Unlock()
	go func() {
		defer close(r.done)
		defer func() {
			s.mu.Lock()
			delete(s.runs, r)
			s.mu.Unlock()
		}()
		r.code = fn(runCtx)
		cancel()
	}()
	return r
}

// Run is one command running on a shell. Its output has already been written to
// the RunOptions writers; callers observe ExitCode after Done closes.
type Run struct {
	cancel context.CancelFunc
	done   chan struct{}
	code   int
	once   sync.Once
}

// Done closes when the command has finished.
func (r *Run) Done() <-chan struct{} { return r.done }

// ExitCode reports the finished command's status. It is only meaningful after
// Done.
func (r *Run) ExitCode() int { return r.code }

// Cancel stops the command and everything it started, like Ctrl-C at a prompt:
// whatever the command already did to the shell's state stands.
func (r *Run) Cancel() { r.once.Do(r.cancel) }

// statusFromError maps the interpreter's result onto a shell exit status.
func statusFromError(ctx context.Context, err error, errw io.Writer) int {
	if err == nil {
		return 0
	}
	var exitErr *interp.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.Status()
	}
	var status interp.ExitStatus
	if errors.As(err, &status) {
		return int(status)
	}
	if ctx.Err() != nil {
		return 130
	}
	fmt.Fprintln(errw, err)
	return 1
}

// parseProgram parses script, optionally preceded by a generated prelude, into
// one program. The prelude is parsed separately so a syntax error in the
// command is reported against the command's own positions.
func parseProgram(script, prelude string) (*syntax.File, error) {
	parser := syntax.NewParser()
	file, err := parser.Parse(strings.NewReader(script), "bash")
	if err != nil {
		return nil, err
	}
	if prelude == "" {
		return file, nil
	}
	pre, err := parser.Parse(strings.NewReader(prelude), "bash")
	if err != nil {
		return nil, err
	}
	return &syntax.File{Stmts: append(pre.Stmts, file.Stmts...)}, nil
}

// resetOptions puts the shell back into its baseline before every command, so
// options one command turns on cannot change how the next one behaves.
func resetOptions(r *interp.Runner) {
	// POSIX options, then the Bash ones the interpreter supports.
	_ = interp.Params("+a", "+e", "+f", "+n", "+u", "+x")(r)
	_ = interp.Params("+o", "pipefail")(r)
	_ = interp.BashOpts("-u", "dotglob", "extglob", "globstar", "lastpipe", "nocaseglob", "nullglob")(r)
	_ = interp.BashOpts("-s", "expand_aliases")(r)
	// Positional parameters belong to the command that was given them.
	r.Params = nil
}

// exportSource renders the per-run environment overlay as export statements.
// Entries that are not NAME=value with a valid identifier are dropped: the
// overlay is generated from harness data, and a malformed entry must not become
// shell code.
func exportSource(entries []string) string {
	var b strings.Builder
	for _, entry := range entries {
		name, value, ok := strings.Cut(entry, "=")
		if !ok || !validName(name) {
			continue
		}
		fmt.Fprintf(&b, "export %s=%s\n", name, quote(value))
	}
	return b.String()
}

// overlayEntry is one variable the per-run overlay shadows, with the value the
// shell held before the command ran.
type overlayEntry struct {
	name string
	prev expand.Variable
}

// captureOverlay records the shell's current value for every name the overlay
// will shadow. It must run before the overlay is applied: afterwards the
// shell's own values are gone.
func captureOverlay(r *interp.Runner, entries []string) []overlayEntry {
	var out []overlayEntry
	for _, entry := range entries {
		name, _, ok := strings.Cut(entry, "=")
		if !ok || !validName(name) {
			continue
		}
		out = append(out, overlayEntry{name: name, prev: currentVar(r, name)})
	}
	return out
}

// undoSource renders the statements that put the shell back the way it was
// before the overlay was applied, plus the trap reset: an EXIT or ERR trap a
// command installs is that command's, not the session's.
func undoSource(previous []overlayEntry) string {
	var b strings.Builder
	for _, entry := range previous {
		prev := entry.prev
		switch {
		case !prev.IsSet():
			fmt.Fprintf(&b, "unset %s\n", entry.name)
		case prev.Kind != expand.String:
			// An array or map cannot be rebuilt from a copy of its value; leave
			// whatever the command did in place rather than corrupt it.
		case prev.Exported:
			fmt.Fprintf(&b, "export %s=%s\n", entry.name, quote(prev.Str))
		default:
			fmt.Fprintf(&b, "%s=%s\n", entry.name, quote(prev.Str))
		}
	}
	b.WriteString("trap - EXIT ERR\n")
	return b.String()
}

// currentVar reads a variable's current value from a runner that is not
// running. After a run the interpreter mirrors every variable into the exported
// Vars map; before the first run only the base environment is populated.
func currentVar(r *interp.Runner, name string) expand.Variable {
	if v, ok := r.Vars[name]; ok && v.IsSet() {
		return v
	}
	return r.Env.Get(name)
}

// validName reports whether name is a shell identifier.
func validName(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		switch {
		case r == '_':
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z':
		case r >= '0' && r <= '9' && i > 0:
		default:
			return false
		}
	}
	return true
}

// quote renders s as a single-quoted shell word.
func quote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// runSinks resolves a run's output sinks and serialises writes to them. A
// command may emit on both streams (and from background goroutines) at once,
// and the sinks are often the same non-thread-safe buffer.
func runSinks(opts RunOptions) (io.Writer, io.Writer) {
	mu := &sync.Mutex{}
	return &lockedWriter{mu: mu, w: orDiscard(opts.Stdout)}, &lockedWriter{mu: mu, w: orDiscard(opts.Stderr)}
}

func orDiscard(w io.Writer) io.Writer {
	if w == nil {
		return io.Discard
	}
	return w
}

// lockedWriter serialises writes to w.
type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// streamSet is the stable indirection a shell installs as its state's original
// standard output and error. The interpreter captures its streams once and
// reuses them for process substitutions and `exec` redirections, so a run cannot
// replace them — it retargets them instead.
type streamSet struct {
	mu  sync.Mutex
	out io.Writer
	err io.Writer
}

func newStreamSet() *streamSet {
	return &streamSet{out: io.Discard, err: io.Discard}
}

func (s *streamSet) set(out, err io.Writer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.out, s.err = orDiscard(out), orDiscard(err)
}

func (s *streamSet) clear() { s.set(io.Discard, io.Discard) }

func (s *streamSet) stdout() io.Writer { return streamWriter{set: s} }
func (s *streamSet) stderr() io.Writer { return streamWriter{set: s, stderr: true} }

type streamWriter struct {
	set    *streamSet
	stderr bool
}

func (w streamWriter) Write(p []byte) (int, error) {
	w.set.mu.Lock()
	target := w.set.out
	if w.stderr {
		target = w.set.err
	}
	w.set.mu.Unlock()
	return target.Write(p)
}
