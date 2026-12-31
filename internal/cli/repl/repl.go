// This file implements the line-based interactive REPL (US-003/#106) that
// replaces the former full-screen bubbletea TUI. When pigo is invoked without a
// prompt on a terminal it runs a simple read → run → stream-print loop over a
// persisted session: no full-screen rendering, no popup menus, no viewport — a
// prompt, the agent's streamed reply, and a new prompt.
//
// The REPL is a synchronous loop on the main goroutine: it reads one line,
// resolves slash-commands, launches an agent run, drains the run's event stream
// to stdout as it streams, persists the session, and returns to the prompt. A
// SIGINT during a run cancels that run's context and returns to the prompt; when
// idle, the reader sees EOF/interrupt and exits cleanly.
package repl

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/cli"
	"github.com/roberChen/pigo/internal/cli/btw"
	"github.com/roberChen/pigo/internal/cli/goal"
	"github.com/roberChen/pigo/internal/cli/memstatus"
	"github.com/roberChen/pigo/internal/cli/perfcmd"
	"github.com/roberChen/pigo/internal/cli/run"
	"github.com/roberChen/pigo/internal/cli/status"
	"github.com/roberChen/pigo/internal/cli/ui"
	"github.com/roberChen/pigo/internal/clipboard"
	"github.com/roberChen/pigo/internal/compaction"
	"github.com/roberChen/pigo/internal/hooks"
	"github.com/roberChen/pigo/internal/mcp"
	"github.com/roberChen/pigo/internal/memory"
	"github.com/roberChen/pigo/internal/perf"
	"github.com/roberChen/pigo/internal/plugin"
	"github.com/roberChen/pigo/internal/provider"
	"github.com/roberChen/pigo/internal/runtime"
	"github.com/roberChen/pigo/internal/session"
	"github.com/roberChen/pigo/internal/trust"
)

// replDeps bundles the collaborators a REPL run needs. They are assembled once
// by Run and reused across every prompt in the session.
type replDeps struct {
	store    *session.Store
	header   session.SessionHeader
	agentCtx *agentcore.AgentContext
	live     *cli.LiveConfig
	reg      *agenttool.ToolRegistry
	// reminders holds the per-turn system-reminder providers (US-002). It is nil
	// when no todo tool is present; when set, streamRun wires it so ephemeral
	// <system-reminder> context is injected into each turn's request.
	reminders *runtime.ReminderRegistry

	// schedule is the session-local reminder scheduler (issue #565). It is nil
	// when the schedule_* tools are not wired in (e.g. --no-tools); when set,
	// streamRun wires it so due reminders are delivered as follow-up user turns.
	schedule *agenttool.Schedule
	// subagentJobs is the background sub-agent registry shared by the sub-agent
	// tools (runtime.SubAgentJobsFromTools). It is wired onto the follow-up seam so
	// a finished background child's report reaches the model as a user turn. nil
	// when no sub-agent tools are present (e.g. --no-tools).
	subagentJobs *runtime.SubAgentJobs
	// subAgentAutoSuppressed is set when a synthetic idle report run was
	// cancelled (Ctrl-C) before it completed; further automatic idle runs are
	// suppressed until the next human input so a cancelled report is not
	// retried in a loop.
	subAgentAutoSuppressed bool
	// outcome callbacks copied from the latest RunConfig (AttachSubAgentOutcomes)
	// so end-of-turn persistence commits/fails reserved outcomes with the exact
	// persisted message slice.
	onMessagesPersisted         func(context.Context, []agentcore.AgentMessage)
	onMessagesPersistenceFailed func(context.Context, []agentcore.AgentMessage, error)
	// mcp is the connected MCP server manager, or nil when no MCP servers are
	// configured. Each turn re-advertises its tools when a server announces a list
	// change.
	mcp   *mcp.Manager
	slash *runtime.SlashRegistry
	// initialInput pre-fills the first prompt line (--image references) instead
	// of submitting it, so the user still writes the question. Consumed once.
	initialInput string
	// priorInputs seeds the line editor's ↑/↓ recall list with the conversation's
	// human-typed prompts, oldest first. Run passes the full resumed branch
	// (compaction checkpoints included) so the list matches the replayed
	// transcript; nil means "derive from agentCtx.Messages", which is what direct
	// callers and freshly started sessions get.
	priorInputs []string
	// skills is the pre-loaded skill set the slash registry was built from; a
	// reload refreshes it together with the registry. /status and /skill read it.
	skills []*runtime.Skill
	creds  *provider.CredentialStore
	// apiKey is the explicit --api-key override from launch, re-bound to the
	// effective provider when /resume switches models (empty when not supplied).
	apiKey string

	// notifier delivers agent lifecycle events to subscribed plugins (US-017,
	// #133). It is nil when no plugin subscribes; DrainStream's OnEvent stays
	// unset in that case.
	notifier *plugin.EventNotifier

	// trust persists project-trust decisions (US-018, #134). It is nil when
	// trust is disabled (e.g. the store could not be loaded); when nil the
	// BeforeToolCall hook is not installed and the first-run prompt is skipped.
	trust *trust.Manager
	// cwd is the directory pigo was launched in, used as the trust key and as
	// the directory side-effect tools are gated against. It does not change
	// during a session (pigo does not cd).
	cwd string
	// in is the shared buffered input reader. The main loop and the tool-call
	// confirmation prompt both read from it so input typed ahead is never split
	// between them. It is created by Run (wrapping os.Stdin) or, for
	// direct test callers, lazily from the in argument at the top of runREPL.
	in *bufio.Reader
	// confirmMu serializes tool-call confirmation prompts so concurrent
	// parallel side-effect tool calls do not interleave on the shared
	// stdin/stdout. It is a pointer so every value copy of replDeps (passed to
	// streamRun per prompt) shares one mutex.
	confirmMu *sync.Mutex

	// curLeaf is the id of the entry the conversation currently descends from —
	// the active leaf of the on-disk session tree (US-007, #123). A fresh session
	// starts empty (""); each persisted turn advances it to the newly written
	// leaf. /tree can move it to a historical entry so the next turn branches from
	// there rather than the tip.
	curLeaf string
	// persisted is the number of agentCtx.Messages already written to disk. The
	// per-turn persist appends only Messages[persisted:] as a branch descending
	// from curLeaf, so switching leaves and continuing grows a real tree instead
	// of rewriting the file as a single linear chain.
	persisted int
	// compacted marks that the live context was rewritten by a compaction and
	// must be persisted through the checkpoint path even when a carry-forward
	// anchor keeps its length unchanged. Cleared by a successful persist.
	compacted bool
	// warnedPlanWarnings deduplicates C15 plan clamp notices across turns.
	warnedPlanWarnings map[string]bool

	// goal holds the session's autonomous-goal state (mirrors pi-goal), driven by
	// the /goal command. It is always non-nil (Run seeds an idle
	// state); the GoalReminderProvider and the goal tools share this handle so
	// the objective is injected each turn and goal_complete/goal_blocked can end
	// the run.
	goal *agenttool.GoalState

	// lastBtw holds the most recent /btw side thread from this process (US-004,
	// #281), so a bare "/btw" reopens it and shows its history. It is nil until
	// the first /btw and is reset to nil on any session switch (/fork, /clone,
	// /import) because a side thread branched from the old conversation no longer
	// makes sense against a different one. It is never persisted: restarting pigo
	// starts with lastBtw nil again.
	lastBtw *agentcore.AgentContext
	// lastBtwBase is the number of leading messages in lastBtw.Messages that were
	// copied from the main conversation as background — the side thread's own Q&A
	// is everything from this index on. Reopening replays only Messages[base:] so
	// the whole main transcript is not reprinted.
	lastBtwBase int

	// telemetry holds the retained per-run telemetry events (US-001, #291) and
	// the cumulative accumulator that sums metrics across all runs in the session.
	// It is reset to "no telemetry yet" on any session switch (/fork, /clone,
	// /import).
	telemetry *cli.TelemetryHolder

	// dispatcher is the run's hook dispatcher (#425), nil when no hooks are
	// configured (FR-18) so every hook path is skipped. It is resolved once per
	// session (trust-gated, FR-14) at the top of runREPL, which also fires
	// SessionStart. Each turn's streamRun installs the per-turn seams
	// (PreToolUse/PostToolUse/Stop) and runs UserPromptSubmit through it.
	dispatcher *hooks.Dispatcher
	// hookDeps carries the session id / project dir stamped onto every HookInput.
	hookDeps run.HookDeps

	// memoryRoot is the persistent-memory Store root (empty when memory is
	// disabled). streamRun routes auto-compaction checkpoints here and /rebuild
	// recovers from <memoryRoot>/sessions/<id>/, the canonical checkpoint location.
	memoryRoot string
	// memstore is the live persistent-memory Store (nil when memory is disabled).
	// It lets /memory inspect entry counts without re-opening the database.
	memstore *memory.Store

	// snap is the shared file-snapshot recorder backing /rewind (nil under
	// --no-tools). Each turn's write/edit mutations are captured into it; after the
	// turn persists, commitRewindPoint groups them into a restore point tagged with
	// the pre-turn leaf so /rewind can roll files and the conversation back together.
	snap *agenttool.FileSnapshotRecorder

	// jobs holds background bash jobs launched with run_in_background. On REPL
	// exit its still-running jobs are killed so background processes are not
	// orphaned. nil when the shell tool is disabled.
	jobs *agenttool.BashJobStore

	// reloader applies a live configuration reload (/reload, and automatically
	// when a config file changes between turns). nil when the driver did not wire
	// one (tests, library use), which makes /reload report that it is unavailable.
	reloader *run.Reloader
	// rebuildSlash rebuilds the slash registry after a reload so skills and prompt
	// templates added or removed on disk appear without a restart. nil disables the
	// rebuild (the old registry stays usable).
	rebuildSlash func(skills []*runtime.Skill, plugins *plugin.Manager, mcpMgr *mcp.Manager) *runtime.SlashRegistry
}

// replScanBufInit is the initial size of the shared input reader. A REPL user
// may paste a long single line (a big prompt or a pasted file); bufio.Reader
// grows its returned string beyond this buffer on demand, so a long line is
// still read whole (just accumulated rather than capped). This drops the hard
// 4MiB cap the previous bufio.Scanner had: ReadString is unbounded, so a
// pathological paste can grow the line buffer. That is an acceptable tradeoff
// for a terminal REPL (where OS line buffering bounds normal input) in exchange
// for correct buffer sharing with the tool-call confirmation prompt.
const replScanBufInit = 64 * 1024

// notifierHandle returns the plugin event-delivery callback for this session's
// runs, or nil when no plugin subscribed. Returning nil (rather than a func that
// dispatches to a nil notifier) keeps DrainStream's OnEvent unset in the common
// no-plugin case, so the drain loop skips the per-event call entirely.
// The receiver is a pointer on purpose: a value receiver copies the whole
// replDeps aggregate (including the mutable session cursors), which the loop
// goroutine updates concurrently. Copying it on the drain goroutine is a data
// race even though the method only reads deps.notifier.
func (deps *replDeps) notifierHandle() func(agentcore.AgentEvent) {
	if deps.notifier == nil {
		return nil
	}
	return deps.notifier.Handle
}

// runREPL runs the read → run → stream-print loop until EOF, /exit or /quit. It
// reads from in (os.Stdin in production) and writes prompts, streamed replies
// and status lines to out (os.Stdout). It is the interactive replacement for the
// bubbletea program.
func runREPL(in io.Reader, out io.Writer, deps replDeps) error {
	// Use the shared buffered reader so the main loop and the tool-call
	// confirmation prompt read from the same buffer: input is never split
	// between them the way it would be if the loop used a bufio.Scanner with
	// its own private buffer (a Scanner can read past the current line into its
	// internal buffer, trapping bytes the confirmation prompt would then never
	// see). deps.in is set by Run (wrapping os.Stdin); the in
	// parameter is only a fallback for direct callers (tests) that do not set
	// deps.in, and is ignored once deps.in is populated.
	if deps.in == nil {
		deps.in = bufio.NewReaderSize(in, replScanBufInit)
	}

	// Tell the operator how to get back to this conversation. Registered first so
	// it runs last: the session is the one the loop ended on (/resume, /fork and
	// /new all swap it), and nothing the shutdown path prints may come after it.
	defer func() { cli.PrintResumeHint(out, deps.store, deps.header) }()

	// Stop background work only when the session exits. Interrupting one answer
	// leaves async sub-agents alive; reload preserves this same registry.
	defer func() {
		if deps.jobs != nil {
			deps.jobs.KillAll()
		}
		if deps.subagentJobs != nil {
			deps.subagentJobs.Shutdown()
		}
	}()

	// Resolve the run's hooks once per session and fire SessionStart so any
	// injected context lands in the first turn (#423/#425). The project layer is
	// honored only when the working directory is trusted (FR-14). A malformed hook
	// layer disables hooks with a warning rather than aborting an interactive
	// session. deps.dispatcher stays nil when no hooks are configured (FR-18), so
	// streamRun skips all hook work.
	deps.hookDeps = run.HookDeps{SessionID: deps.header.ID, ProjectDir: deps.cwd, WarnLog: out, Shell: run.ShellFromTools(deps.agentCtx.Tools)}
	trusted := deps.trust != nil && deps.trust.IsTrusted(deps.cwd)
	if set, err := run.ResolveHookSet(deps.cwd, trusted); err != nil {
		fmt.Fprintf(out, "pigo: hooks disabled: %v\n", err)
	} else if d := run.BuildDispatcher(set, deps.hookDeps); d != nil {
		deps.dispatcher = d
		if deps.reminders == nil {
			deps.reminders = runtime.NewReminderRegistry()
		}
		ssCfg := runtime.RunConfig{Reminders: deps.reminders}
		run.DispatchSessionStart(context.Background(), d, &ssCfg, deps.hookDeps, "startup")
		deps.reminders = ssCfg.Reminders
	}
	priorInputs := deps.priorInputs
	if priorInputs == nil {
		// Direct callers (tests, embedding) do not seed the field: fall back to
		// the context they built. It is the same list for a session that has not
		// been compacted.
		priorInputs = cli.UserInputs(deps.agentCtx.Messages)
	}
	editor := newREPLLineEditor(in, deps.in, out, deps.slash, priorInputs)
	// --image pre-fills the first prompt instead of submitting it: the user still
	// writes the question. Consumed once so later prompts start empty.
	editor.prefill = deps.initialInput
	editor.models = append([]string{deps.live.Model}, editor.models...)

	// A SIGINT during a run cancels only that run; the handler is installed for
	// the whole REPL and targets whichever run is active via runCancel. runCancel
	// is read on the signal goroutine and written on the main loop, so a mutex
	// guards it against a data race.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt)
	defer signal.Stop(sigCh)
	var (
		mu        sync.Mutex
		runCancel context.CancelFunc
	)
	setCancel := func(c context.CancelFunc) {
		mu.Lock()
		runCancel = c
		mu.Unlock()
	}
	go func() {
		for range sigCh {
			mu.Lock()
			c := runCancel
			mu.Unlock()
			if c != nil {
				c()
			}
		}
	}()

	// Input is acquired by a dedicated reader goroutine so the main loop can
	// select between a locally-typed line and a line submitted from the paired
	// browser (#443). The goroutine reads one line per request sent on promptReq
	// and returns it on localCh; the loop only issues a new request when the
	// reader is idle (readerBusy == false), so a browser-submitted line that
	// arrives while a local ReadLine is still blocked does not deadlock or
	// double-prompt. When remote control is off, remoteCh is nil (blocks
	// forever), so the select degenerates to a plain local read — behavior is
	// identical to before.
	type lineResult = replLineResult
	promptReq := make(chan string)
	localCh := make(chan lineResult, 1)
	go func() {
		for p := range promptReq {
			raw, err := editor.ReadLine(p)
			localCh <- lineResult{raw: raw, err: err}
		}
	}()
	defer close(promptReq)
	readerBusy := false

	for {
		replPrompt := fmt.Sprintf("pigo(%s)> ", deps.live.Model)
		if !readerBusy {
			fmt.Fprintln(out)
			promptReq <- replPrompt
			readerBusy = true
		}
		res, autoRan := waitForInputOrIdleReport(out, &deps, localCh, setCancel)
		if autoRan {
			// The reader goroutine stays blocked in ReadLine (readerBusy stays
			// true), so the next iteration re-enters the same select without
			// printing a second prompt.
			continue
		}
		readerBusy = false
		raw, err := res.raw, res.err
		if errors.Is(err, errLineInterrupted) {
			continue
		}
		if err != nil && raw == "" {
			// EOF (Ctrl+D) or read error with no partial line: exit cleanly.
			fmt.Fprintln(out)
			if err == io.EOF {
				return nil
			}
			return err
		}
		// A human line re-enables automatic idle delivery after a previously
		// cancelled synthetic run.
		deps.subAgentAutoSuppressed = false
		line := strings.TrimSpace(raw)
		editor.remember(line)
		if line == "" {
			if err != nil {
				// A trailing partial line at EOF that trims to empty: exit.
				fmt.Fprintln(out)
				return nil
			}
			continue
		}
		if line == "/exit" || line == "/quit" {
			return nil
		}
		if line == "/compact" {
			// /compact is intercepted here (like /exit) because compaction must run
			// an agent stream and mutate the shared context — neither of which a
			// slash Action closure (string in, string out) can do. Compaction
			// replaces the context with a checkpoint + retained tail; PersistTurn
			// appends that to the session tree (keeping the summarized history on
			// disk) and advances the branch cursor.
			runManualCompact(out, &deps)
			// The context now starts with a checkpoint; persisting it keeps the
			// summarized history on disk instead of collapsing the session file.
			cli.PersistTurn(out, &deps)
			continue
		}
		if line == "/rebuild" {
			// /rebuild is intercepted here for the same reason as /compact: it
			// reconstructs the whole message list (checkpoint summary + retained
			// tail) and mutates the shared context, which a slash Action closure
			// cannot do. It reloads a persisted checkpoint when present, else falls
			// back to lossy compaction. Like /compact, the result is persisted through
			// PersistTurn so the summarized history stays on disk.
			runManualRebuild(out, &deps)
			cli.PersistTurn(out, &deps)
			continue
		}
		if line == "/clone" || line == "/fork" || strings.HasPrefix(line, "/fork ") {
			// /fork and /clone are intercepted here (like /compact) because they
			// switch the active session — replacing the header and the shared
			// context in place — which a slash Action closure (pure string→string)
			// cannot do. runForkClone saves the current session, forks it, and
			// swaps deps.header / deps.agentCtx to the new branch on success.
			runForkClone(out, &deps, line)
			continue
		}
		if line == "/tree" || strings.HasPrefix(line, "/tree ") {
			// /tree is intercepted here (like /fork) because "/tree <n>" moves the
			// active leaf and rebuilds the shared context in place — mutating
			// per-run state a slash Action closure cannot reach. With no argument
			// it just prints the tree.
			runTree(out, &deps, line)
			continue
		}
		if line == "/rewind" || strings.HasPrefix(line, "/rewind ") {
			// /rewind is intercepted here (like /tree) because "/rewind <n>" restores
			// files on disk AND moves the active leaf, rebuilding the shared context in
			// place — per-run state a slash Action closure cannot reach. With no
			// argument it lists the restore points.
			runRewind(out, &deps, line)
			continue
		}
		if line == "/export" || strings.HasPrefix(line, "/export ") {
			// /export writes the current session to a file. It is intercepted here
			// (not a slash Action) because it must first persist the live turn so the
			// export reflects unsaved messages. The exact-or-space-prefix guard keeps
			// "/exporter" from being mistaken for "/export".
			runExport(out, &deps, line)
			continue
		}
		if line == "/import" || strings.HasPrefix(line, "/import ") {
			// /import loads a JSONL export as a fresh session and switches to it,
			// swapping deps.header / deps.agentCtx in place — which a slash Action
			// closure cannot do. The guard keeps "/important" from matching.
			runImport(out, &deps, editor, line)
			continue
		}
		if line == "/resume" || strings.HasPrefix(line, "/resume ") {
			// /resume lists the stored sessions and loads a chosen one, swapping
			// deps.header / deps.agentCtx in place — state a slash Action closure
			// cannot reach. The guard keeps "/resumed" style names from matching.
			runResume(out, &deps, editor, line)
			continue
		}
		if line == "/copy" {
			// /copy writes the most recent assistant text to the clipboard. It is
			// intercepted here (not a slash Action) because it must read the live
			// message list, which an Action closure cannot reach.
			runCopy(out, &deps)
			continue
		}
		if line == "/session" {
			// /session prints live session stats (message count, tokens, compactions)
			// derived from deps.header + the in-memory context — state a pure
			// string→string Action closure cannot see.
			runSession(out, &deps)
			continue
		}
		if line == "/status" || strings.HasPrefix(line, "/status ") {
			// /status prints a colored multi-section status report with runtime
			// config, context usage, and more — state a pure string→string Action
			// closure cannot see. The exact-or-space-prefix guard keeps "/statusfoo"
			// from being mistaken for "/status".
			status.RunStatus(out, &deps)
			continue
		}
		if line == "/perf" || strings.HasPrefix(line, "/perf ") {
			// /perf prints the stage timings recorded by internal/perf plus the
			// live session size they should be read against — state a pure
			// string→string Action closure cannot see. "/perf reset" clears the
			// counters afterwards so the next reproduction starts from zero. The
			// exact-or-space-prefix guard keeps "/performance" from matching.
			perfcmd.RunPerf(out, perfcmd.Input{
				SessionID:     deps.header.ID,
				Model:         deps.live.Model,
				Provider:      deps.live.ProviderName,
				Messages:      len(deps.agentCtx.Messages),
				ContextWindow: deps.live.ContextWindow,
				Reset:         perfcmd.ResetArg(line),
			})
			continue
		}
		if line == "/memory" || strings.HasPrefix(line, "/memory ") {
			// /memory prints the persistent-memory + infinite-context report.
			// Like /status it needs live state (the memory store, memory root,
			// session id, and messages) that a string→string Action closure
			// cannot reach, so it is intercepted here.
			memstatus.RunMemory(out, deps.memstore, deps.memoryRoot, deps.header.ID,
				deps.agentCtx.Messages, deps.live.CompactionDetail())
			continue
		}
		if line == "/dream" || strings.HasPrefix(line, "/dream ") {
			// /dream is intercepted here (like /memory/status) because it spawns the
			// process-isolated consolidation subprocess (pigo --dream) and renders the
			// returned Report against live state (deps.cwd / deps.memoryRoot) — work a
			// string→string Action closure cannot do. It never mutates the shared
			// context, so no session re-save/leaf reset is needed. The
			// exact-or-space-prefix guard keeps "/dreamer" from matching, and
			// "/dream --dry-run" runs the same analysis without writing.
			runDream(out, deps, line)
			continue
		}
		if line == "/goal" || strings.HasPrefix(line, "/goal ") {
			// /goal is intercepted here (like /compact) because it must run one or
			// more agent streams and mutate the shared context/goal state — none of
			// which a slash Action closure (string→string) can do. It drives the
			// autonomous goal loop, reusing the same SIGINT cancel plumbing as a
			// normal turn via setCancel.
			goal.RunGoal(setCancel, out, &deps, line)
			continue
		}
		if line == "/btw" || strings.HasPrefix(line, "/btw ") {
			// /btw is intercepted here (like /goal) because it must run an agent
			// stream against a COPY of the main context and must NOT mutate or
			// persist the main conversation — none of which a slash Action closure
			// can express. The exact-or-space-prefix guard keeps "/btweak" from
			// being mistaken for "/btw". It reuses the same SIGINT cancel plumbing
			// as a normal turn via setCancel.
			btw.RunBtw(setCancel, out, &deps, editor, line)
			continue
		}
		if line == "/new" || strings.HasPrefix(line, "/new ") {
			// /new starts a fresh, empty session in place: a new session id and an
			// empty context, with the outgoing session persisted first. Tools, hooks,
			// MCP connections and the rest of the session machinery are untouched.
			// The exact-or-space-prefix guard keeps "/newer" from matching.
			runNew(out, &deps, line)
			continue
		}
		if line == "/reload" {
			// /reload re-reads the config layers (pigorc, config.toml, the JSON hook
			// layers) and swaps the session onto the newly assembled tools, prompt,
			// hooks, skills and MCP connections — state a slash Action closure cannot
			// reach. Session state (background jobs, todo list, schedule, sub-agents,
			// memory) is carried over, not discarded.
			reloadNow(out, &deps)
			continue
		}
		// Resolve slash-commands: an action command runs and prints its message
		// (no agent run); a prompt command or skill expands to the text we run; a
		// hybrid (plugin) command runs its side effect, prints its message
		// (notifications), then runs the returned prompt if non-empty; an unknown
		// command prints an error and returns to the prompt.
		prompt := line
		if strings.HasPrefix(line, "/") {
			outcome, err := deps.slash.ResolveOutcome(line)
			if err != nil {
				fmt.Fprintf(out, "%v\n", err)
				continue
			}
			if outcome.Kind == runtime.SlashAction {
				if outcome.Message != "" {
					fmt.Fprintln(out, outcome.Message)
				}
				continue
			}
			// SlashPrompt. A hybrid command may carry a Message to surface first
			// (e.g. plugin notifications) alongside the prompt to run.
			if outcome.Message != "" {
				fmt.Fprintln(out, outcome.Message)
			}
			// A hybrid command with no prompt (only notifications) has nothing to
			// run; return to the prompt without starting a turn.
			if outcome.Prompt == "" {
				continue
			}
			prompt = outcome.Prompt
		}

		// Pick up configuration edited since the last turn before this one starts:
		// a reload only has to land before a request can observe it, and doing it
		// here means a half-written file is never used mid-request.
		autoReload(out, &deps)

		// Launch the run and stream it to out. runCancel is published so the SIGINT
		// handler can interrupt this run; it is cleared when the run settles.
		runCtx, cancel := context.WithCancel(context.Background())
		setCancel(cancel)
		// Capture the leaf the turn descends from before it advances, so a rewind
		// to this turn can move the conversation back to exactly here.
		preTurnLeaf := deps.curLeaf
		streamRun(runCtx, out, &deps, prompt)
		cancel()
		setCancel(nil)

		// Persist the turn as a branch descending from the active leaf, so a
		// prior /tree leaf-switch produces a real sibling branch on disk rather
		// than a truncated linear rewrite.
		deps.header.Model = deps.live.Model
		deps.header.Provider = deps.live.ProviderName
		if perr := persistREPLWithOutcomes(context.Background(), out, &deps); perr != nil {
			fmt.Fprintf(out, "pigo: session save failed: %v\n", perr)
		}
		// Group this turn's file mutations (if any) into a rewind restore point.
		deps.snap.Commit(preTurnLeaf, rewindLabel(prompt))
	}
}

// streamRun appends the prompt to the shared context, starts an agent run, and
// prints the streamed assistant text and tool activity to out. It blocks until
// the run ends. The context grows in place so the next prompt continues the
// conversation.
func streamRun(ctx context.Context, out io.Writer, deps *replDeps, prompt string) {
	streamRunInput(ctx, out, deps, replRunInput{Prompt: prompt})
}

// streamRunInput is the shared run path for both a human prompt and a
// synthetic idle sub-agent report. A synthetic input bypasses UserPromptSubmit
// and the interactive question/ask seams, and records its Origin/OutcomeIDs on
// the persisted user message.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func streamRunInput(ctx context.Context, out io.Writer, deps *replDeps, input replRunInput) {
	// Notice callbacks fire on the loop goroutine while stream events are drained
	// on this one; serialize writes so a degradation warning cannot race with the
	// compaction stream/report on the same writer.
	out = &lockedWriter{w: out}
	prompt := input.Prompt
	synthetic := input.Origin == agentcore.UserMessageOriginSubAgentReport
	if input.Batch != nil {
		defer input.Batch.Release()
	}
	content := input.Content
	var err error
	if content == nil {
		content, err = ui.BuildUserContent(prompt)
		if err != nil {
			fmt.Fprintf(out, "pigo: %v\n", err)
			return
		}
	}
	// Warn once here rather than letting the turn assemble and silently drop the
	// picture: the request layer strips images the model cannot accept, so
	// without this the user would see a normal answer that ignored their image.
	if agentcore.ContentHasImage(content) &&
		!provider.ModelSupportsImages(deps.live.ProviderName, deps.live.Model) {
		fmt.Fprintln(out, "pigo: note: "+deps.live.Model+" does not accept image input; the attached image was not sent")
	}
	// UserPromptSubmit runs before the prompt is committed to the shared context,
	// so a block aborts the turn without leaving a dangling user message; any
	// additionalContext is injected into this turn only (one-shot reminder). A
	// synthetic sub-agent report bypasses the interactive hook, as it was not
	// typed by the human.
	if deps.dispatcher != nil && !synthetic {
		pc := runtime.RunConfig{Reminders: deps.reminders}
		if block, reason := run.DispatchUserPromptSubmit(ctx, deps.dispatcher, &pc, deps.hookDeps, prompt); block {
			fmt.Fprintf(out, "pigo: prompt blocked by hook: %s\n", reason)
			return
		}
		deps.reminders = pc.Reminders
	}
	deps.agentCtx.Messages = append(deps.agentCtx.Messages, agentcore.UserMessage{
		RoleField:  agentcore.RoleUser,
		Content:    content,
		Origin:     input.Origin,
		OutcomeIDs: append([]string(nil), input.OutcomeIDs...),
	})
	if input.Batch != nil {
		input.Batch.Appended()
	}
	// Configuration a command in the session changed (a `option`/`hook`/`model`
	// run in the bash tool, in a hook or in /sh) is applied before the turn is
	// built, so the turn runs with what the session is configured for now.
	deps.live.SyncConfig()
	cfg := runtime.RunConfig{
		LoopConfig: runtime.LoopConfig{
			Model:         deps.live.Model,
			Provider:      deps.live.ProviderName,
			ThinkingLevel: deps.live.ThinkingLevel,
			Stream:        provider.StreamFnFromProvider(deps.live.Provider),
			GetAPIKey:     deps.creds.GetAPIKey,
		},
		Batch: agenttool.BatchConfig{
			ToolExecutorConfig: agenttool.ToolExecutorConfig{
				Registry: deps.reg,
				// Side-effect tools on an untrusted directory ask on the terminal. A
				// synthetic idle report run is unattended, so it fails closed instead
				// of reading the human's input channel.
				BeforeToolCall: beforeToolCallForRun(deps, out, synthetic),
			},
		},
		Reminders:  deps.reminders,
		SessionID:  deps.header.ID,
		MemoryRoot: deps.memoryRoot,
	}
	// The turn runs with the session's resolved compaction plan: the model's own
	// window and input ceiling, the configured trigger ladder/reserve, and the
	// user's policy command. Resolving it live (rather than copying a window at
	// assembly) is what makes a /model switch land on the next turn.
	run.AttachCompaction(&cfg, deps.live.Compaction)
	cfg.Notice = func(text string) {
		key := run.PlanWarningKey(deps.header.ID, deps.live.Compaction, text)
		if deps.warnedPlanWarnings == nil {
			deps.warnedPlanWarnings = make(map[string]bool)
		}
		if deps.warnedPlanWarnings[key] {
			return
		}
		deps.warnedPlanWarnings[key] = true
		fmt.Fprintf(out, "warning: %s\n", text)
	}
	// Persist the live context before an automatic compaction summarizes it, so
	// the current user request is durable before it can be folded into a
	// checkpoint. The persistence error is returned (no stdout) and aborts the
	// compaction without touching the context.
	cfg.BeforeCompaction = func(ctx context.Context, _ agentcore.MessageList) (int, error) {
		if err := persistREPLWithOutcomes(ctx, out, deps); err != nil {
			return 0, err
		}
		return deps.Persisted(), nil
	}
	// Mark the compacted flag on the LOOP goroutine (OnHistoryCommit fires there
	// right before the CompactionEvent is emitted), so the next BeforeCompaction
	// call — also on the loop goroutine — sees it without a race against the
	// event drain. The end-of-turn persist then takes the checkpoint path even
	// when a carry-forward anchor kept the message count unchanged.
	cfg.OnHistoryCommit = markREPLCompacted(deps)
	// Per-turn wiring of the tool-execution + Stop seams (PreToolUse/PostToolUse/
	// Stop) onto this turn's freshly-built cfg; a nil dispatcher is a no-op so the
	// hot path pays nothing when no hooks are configured (FR-18).
	if deps.dispatcher != nil {
		run.InstallSeams(&cfg, deps.dispatcher, deps.hookDeps)
	}
	// Background sub-agent reports and due session-local reminders ride the
	// follow-up seam: finished job reports arrive as user turns (a run does not
	// settle while a background child it started is still running), followed by any
	// due schedule reminder. With neither configured the seam stays unwired.
	if deps.subagentJobs != nil {
		cfg.ReserveFollowUpMessages = run.ReserveFollowUps(deps.subagentJobs, deps.schedule)
		run.AttachSubAgentOutcomes(&cfg, deps.subagentJobs)
	} else {
		cfg.GetFollowUpMessages = run.FollowUps(deps.subagentJobs, deps.schedule)
	}
	deps.onMessagesPersisted = cfg.OnMessagesPersisted
	deps.onMessagesPersistenceFailed = cfg.OnMessagesPersistenceFailed
	run.AttachMCP(&cfg, deps.mcp)
	// Install the human-in-the-loop seam for this turn: the question tool reads
	// the operator's answer from the shared input (serialized with the tool-call
	// confirmation prompt), so a run can pause for a decision and continue. A
	// synthetic idle sub-agent report is unattended: it installs no asker so the
	// question tool fails fast instead of waiting on a human prompt.
	runCtx := ctx
	if synthetic {
		runCtx = withNonInteractiveRun(ctx)
	} else {
		runCtx = withAsker(ctx, out, deps)
	}
	stream := runtime.StartRun(runCtx, deps.agentCtx, cfg)

	// The assistant reply is Markdown, which can only be laid out once the whole
	// block is known, so streamed text is buffered here and rendered at turn end
	// (ui.RenderMarkdown). On non-terminal output it returns the raw
	// source, so pipes/tests are unchanged. flushReply guarantees the rendered
	// block ends on a fresh line so tool activity below it starts cleanly.
	var reply strings.Builder
	flushReply := func() {
		if reply.Len() == 0 {
			return
		}
		rendered := ui.RenderMarkdown(reply.String())
		fmt.Fprint(out, rendered)
		if !strings.HasSuffix(rendered, "\n") {
			fmt.Fprintln(out)
		}
		reply.Reset()
	}
	// The SessionEnd/PreCompact observer chains onto the existing OnEvent closure
	// (plugin notifier + telemetry). Nil when no hooks are configured.
	var hookEvent func(agentcore.AgentEvent)
	if deps.dispatcher != nil {
		hookEvent = hooks.NewHookNotifier(deps.dispatcher, deps.hookDeps.SessionID, deps.hookDeps.ProjectDir).Handle
	}
	// Live rendering of an automatic compaction's summary stream: cumulative
	// snapshots print only their new suffix, and the cursors reset whenever an
	// attempt starts or reports its result.
	var compactStream compactionStream
	compactStream.out = out
	_, err = runtime.DrainStream(ctx, stream, runtime.StreamHandler{
		OnEvent: func(ev agentcore.AgentEvent) {
			// First call the notifier if present.
			if notifier := deps.notifierHandle(); notifier != nil {
				notifier(ev)
			}
			// Capture TelemetryEvent and fold it into the holder.
			if telemetry, ok := ev.(agentcore.TelemetryEvent); ok && deps.telemetry != nil {
				deps.telemetry.Fold(telemetry)
			}
			// Deliver SessionEnd/PreCompact to any configured hook.
			if hookEvent != nil {
				hookEvent(ev)
			}
			// Surface auto-compaction progress: a "Compacting conversation…" line
			// when it starts, the summary's thinking/content blocks as they stream
			// (CompactionProgressEvent), then the compaction report when it finishes —
			// the accounting plus the checkpoint body that replaced the summarized
			// turns, so it is visible without opening checkpoint.md. Manual /compact
			// prints its own report via runManualCompact (it bypasses the loop), so
			// only threshold/overflow events reach here.
			compactStream.event(ev)
		},
		OnText: func(delta string) {
			reply.WriteString(delta)
		},
		OnTurnEnd: func(msg agentcore.AssistantMessage, results []agentcore.ToolResultMessage) {
			flushReply()
			for _, c := range msg.ToolCalls() {
				fmt.Fprintf(out, "  %s %s\n", ui.Colorize(ui.Enabled(), ui.Green, "→ tool:"), ui.ToolCallLabel(c))
			}
			for _, tr := range results {
				ui.RenderToolResult(out, tr)
			}
			// Surface a failed turn so a provider/API error is never silent. The
			// loop delivers request failures as a terminal assistant message with
			// stopReason error/aborted (they do not ride the run's result error),
			// so without this the REPL would print nothing at all for, e.g., a 4xx
			// from the endpoint or an empty/unparseable response.
			switch msg.StopReason {
			case agentcore.StopReasonError:
				reason := strings.TrimSpace(msg.ErrorMessage)
				if reason == "" {
					reason = "the provider returned an error with no message"
				}
				fmt.Fprintf(out, "%s %s\n", ui.Colorize(ui.Enabled(), ui.Red, "error:"), reason)
			case agentcore.StopReasonAborted:
				fmt.Fprintf(out, "%s aborted\n", ui.Colorize(ui.Enabled(), ui.Red, "error:"))
			default:
				// A turn that ends cleanly (end_turn) but produced no text, no
				// thinking, and no tool calls means the endpoint accepted the
				// request but sent back nothing usable (e.g. a 200 whose body was
				// not in the wire format this protocol expects). Say so instead of
				// returning to the prompt with no output.
				if len(msg.Content) == 0 && len(results) == 0 {
					fmt.Fprintf(out, "%s empty response from the model (no content). "+
						"Check that --model, --base-url and --protocol match the same provider.\n",
						ui.Colorize(ui.Enabled(), ui.Yellow, "note:"))
				}
			}
		},
	})
	// One perf report per user-visible run (PIGO_PERF / PIGO_PERF_LOG), emitted
	// after the drain so the report covers the whole turn including persistence.
	perf.RunEnd(deps.header.ID)

	// A run can end (error or interrupt) with buffered text from a final turn
	// that never fired OnTurnEnd; flush it so no reply is silently dropped.
	flushReply()
	if err != nil {
		if ctx.Err() != nil {
			fmt.Fprintln(out, "^C interrupted")
		} else {
			fmt.Fprintf(out, "error: %v\n", err)
		}
	}
}

// persistREPLWithOutcomes persists the REPL session tail and invokes the
// sub-agent outcome callbacks with the exact persisted/attempted message slice.
func persistREPLWithOutcomes(ctx context.Context, out io.Writer, deps *replDeps) error {
	if deps == nil || deps.store == nil || deps.agentCtx == nil {
		return nil
	}
	msgs := deps.agentCtx.Messages
	before := deps.persisted
	compactionPath := deps.compacted || before > len(msgs)
	var attempted []agentcore.AgentMessage
	if compactionPath {
		attempted = append(attempted, msgs...)
	} else if before < len(msgs) {
		attempted = append(attempted, msgs[before:]...)
	}
	if len(attempted) == 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if sid := deps.header.ID; sid != "" {
		ctx = agentcore.WithSessionID(ctx, sid)
	}
	err := cli.PersistTurnErr(out, deps)
	if err != nil {
		if deps.onMessagesPersistenceFailed != nil {
			deps.onMessagesPersistenceFailed(ctx, attempted, err)
		}
		return err
	}
	if deps.onMessagesPersisted != nil {
		deps.onMessagesPersisted(ctx, attempted)
	}
	return nil
}

// replBeforeCompaction returns the loop's BeforeCompaction callback for a REPL
// turn: it persists the live context through deps and returns how many leading
// messages are now on disk. A persistence failure aborts compaction without
// touching the context. Nothing is written to out.
func replBeforeCompaction(out io.Writer, deps *replDeps) func(context.Context, agentcore.MessageList) (int, error) {
	return func(_ context.Context, _ agentcore.MessageList) (int, error) {
		if err := cli.PersistTurnErr(out, deps); err != nil {
			return 0, err
		}
		return deps.Persisted(), nil
	}
}

// markREPLCompacted returns the loop's OnHistoryCommit callback for a REPL
// turn: a successful compaction sets deps.compacted on the loop goroutine so
// the next BeforeCompaction call and the end-of-turn persist take the checkpoint
// path even when a carry-forward anchor keeps the message count unchanged.
func markREPLCompacted(deps *replDeps) func(agentcore.AgentEvent, agentcore.MessageList) {
	return func(ev agentcore.AgentEvent, _ agentcore.MessageList) {
		if ce, ok := ev.(agentcore.CompactionEvent); ok && ce.ErrorMessage == "" && !ce.Retrying && ce.SummarizedCount > 0 {
			deps.compacted = true
		}
	}
}

// runForkClone handles the /fork and /clone commands (US-006, #122), which
// branch the conversation tree into a new, independent session.
//
//   - "/clone" duplicates the entire current conversation at its current leaf
//     into a fresh session and switches to it. Appending to the clone never
//     affects the original (they are separate files).
//   - "/fork" with no argument lists the historical user messages, numbered, so
//     the user can pick one.
//   - "/fork N" branches from BEFORE the N-th listed user message: the new
//     session holds everything up to (but excluding) that message, so the user
//     re-prompts from that point on an independent branch.
//
// Both first persist the current session (so the fork copies a saved tree),
// then call store.Fork to write the new branch, and finally swap deps.header and
// deps.agentCtx to the new session in place so subsequent prompts continue on
// the branch. resume of either session id later walks to its own leaf.
func runForkClone(out io.Writer, deps *replDeps, line string) {
	// Persist the current turn as a branch so Fork copies an up-to-date tree
	// without flattening any existing branches (a plain Save would rewrite the
	// file linearly and drop siblings).
	cli.PersistTurn(out, deps)
	_, entries, err := deps.store.LoadEntries(deps.header.ID)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(out, "pigo: cannot read session tree: %v\n", err)
		return
	}
	if len(entries) == 0 {
		fmt.Fprintln(out, "nothing to fork yet — send a message first")
		return
	}

	fields := strings.Fields(line)
	cmd := fields[0]

	var leafID string
	if cmd == "/clone" {
		// Clone the whole conversation at the current active leaf.
		leafID = deps.curLeaf
		if leafID == "" {
			leafID = entries[len(entries)-1].ID
		}
	} else { // /fork
		// Collect the historical user messages, in order, with their entry index.
		type userMsg struct {
			idx  int // index into entries
			text string
		}
		var users []userMsg
		for i, e := range entries {
			if u, ok := e.Message.(agentcore.UserMessage); ok {
				users = append(users, userMsg{idx: i, text: agentcore.ContentToText(u.Content)})
			}
		}
		if len(users) == 0 {
			fmt.Fprintln(out, "no user messages to fork from")
			return
		}
		if len(fields) < 2 {
			// List the user messages for selection.
			fmt.Fprintln(out, "fork from which message? run /fork <n>:")
			for n, u := range users {
				fmt.Fprintf(out, "  %d. %s\n", n+1, ui.OneLine(u.text))
			}
			return
		}
		n, convErr := strconv.Atoi(fields[1])
		if convErr != nil || n < 1 || n > len(users) {
			fmt.Fprintf(out, "invalid selection %q — run /fork to list messages (1..%d)\n", fields[1], len(users))
			return
		}
		// Fork BEFORE the chosen user message: its parent becomes the new leaf, so
		// the copied branch excludes that message and everything after it.
		leafID = entries[users[n-1].idx].ParentID
	}

	newHeader, path, err := deps.store.Fork(deps.header.ID, leafID, time.Now().UTC())
	if err != nil {
		fmt.Fprintf(out, "pigo: fork failed: %v\n", err)
		return
	}

	// Swap the live session to the new branch: rebuild the flat message list from
	// the copied path and point the REPL at the new header. Subsequent prompts
	// grow the branch, never the original.
	msgs := make(agentcore.MessageList, len(path))
	for i, e := range path {
		msgs[i] = e.Message
	}
	deps.header = newHeader
	deps.agentCtx.Messages = msgs
	// The new file already holds the copied path verbatim, so mark it all
	// persisted and set the active leaf to the copied tip.
	deps.persisted = len(path)
	deps.curLeaf = ""
	deps.compacted = false
	if len(path) > 0 {
		deps.curLeaf = path[len(path)-1].ID
	}
	// A side thread branched from the old conversation is meaningless against the
	// new branch, so drop it (#281).
	deps.lastBtw = nil
	deps.lastBtwBase = 0
	// Reset telemetry for the new session, since cumulative stats should not bleed
	// across conversations.
	if deps.telemetry != nil {
		deps.telemetry.Reset()
	}

	action := "cloned"
	if cmd == "/fork" {
		action = "forked"
	}
	fmt.Fprintf(out, "%s session %s → %s (%d messages)\n", action, newHeader.ParentSession, newHeader.ID, len(msgs))
}

// runTree handles the /tree command (US-007, #123): the branch-navigation view
// for a pure line REPL.
//
//   - "/tree" with no argument persists the current turn, then prints the
//     session's entry tree with ├─/└─ connectors, tagging the active leaf with
//     "← current". Each printed row is numbered so it can be selected.
//   - "/tree N" switches the active leaf to the N-th printed entry: it rebuilds
//     the shared context to the root→leaf path feeding that entry, so the next
//     prompt continues from there. Because persistTurn appends new turns as a
//     branch descending from the (moved) leaf, continuing after a switch grows a
//     real sibling branch on disk rather than truncating history.
func runTree(out io.Writer, deps *replDeps, line string) {
	// Persist any un-saved turn first so the tree reflects the live conversation.
	cli.PersistTurn(out, deps)
	_, entries, err := deps.store.LoadEntries(deps.header.ID)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(out, "pigo: cannot read session tree: %v\n", err)
		return
	}
	if len(entries) == 0 {
		fmt.Fprintln(out, "session tree is empty — send a message first")
		return
	}

	lines := session.RenderTreeLines(entries, deps.curLeaf)
	fields := strings.Fields(line)
	if len(fields) < 2 {
		// Print the numbered tree for selection.
		fmt.Fprintln(out, "session tree (run /tree <n> to switch the active branch):")
		for i, l := range lines {
			fmt.Fprintf(out, "  %d. %s\n", i+1, l.Text)
		}
		return
	}

	n, convErr := strconv.Atoi(fields[1])
	if convErr != nil || n < 1 || n > len(lines) {
		fmt.Fprintf(out, "invalid selection %q — run /tree to list nodes (1..%d)\n", fields[1], len(lines))
		return
	}

	// Switch the active leaf to the chosen node and rebuild the context from its
	// root→leaf path. The chosen entry is already persisted, so persisted stays at
	// the rebuilt length; the next turn branches from curLeaf.
	target := lines[n-1].Entry
	path := session.PathToLeaf(entries, target.ID)
	msgs := make(agentcore.MessageList, len(path))
	for i, e := range path {
		msgs[i] = e.Message
	}
	deps.agentCtx.Messages = msgs
	deps.curLeaf = target.ID
	deps.persisted = len(msgs)
	deps.compacted = false
	fmt.Fprintf(out, "switched to branch at node %d (%d messages) — next prompt continues from here\n", n, len(msgs))
}

// pathCommandArg extracts the path argument for a "/cmd <path>" line, enforcing a
// command-token boundary (so "/exporter x" is NOT "/export" with arg "x") and
// stripping a single layer of surrounding double quotes (so a path with spaces
// can be given as /export "my session.html"). It returns "" when line is not the
// given command or carries no argument.
func pathCommandArg(line, cmd string) string {
	if line != cmd && !strings.HasPrefix(line, cmd+" ") {
		return ""
	}
	arg := strings.TrimSpace(strings.TrimPrefix(line, cmd))
	if len(arg) >= 2 && strings.HasPrefix(arg, `"`) && strings.HasSuffix(arg, `"`) {
		arg = arg[1 : len(arg)-1]
	}
	return arg
}

// runExport handles the /export command (US-008, #124): it persists the live
// turn, then writes the current session to a file. "/export" with no path
// defaults to "<session-id>.jsonl" in the working directory; "/export path.html"
// (or .htm) writes a self-contained HTML transcript; any other extension writes
// JSONL. The JSONL form round-trips losslessly through /import.
func runExport(out io.Writer, deps *replDeps, line string) {
	cli.PersistTurn(out, deps)
	path := pathCommandArg(line, "/export")
	if path == "" {
		path = deps.header.ID + ".jsonl"
	}
	n, err := deps.store.Export(deps.header.ID, path)
	if err != nil {
		fmt.Fprintf(out, "pigo: export failed: %v\n", err)
		return
	}
	fmt.Fprintf(out, "exported %d entries to %s\n", n, path)
}

// runImport handles the /import command (US-008, #124): it reads a JSONL export
// and materializes it as a fresh, independent session, then switches the live
// REPL to it (swapping header + shared context in place) so the next prompt
// continues the imported conversation. The original file is untouched; the new
// session records the source id as its ParentSession.
func runImport(out io.Writer, deps *replDeps, editor *replLineEditor, line string) {
	path := pathCommandArg(line, "/import")
	if path == "" {
		fmt.Fprintln(out, "usage: /import <path.jsonl>")
		return
	}
	newHeader, entries, err := deps.store.Import(path, time.Now().UTC())
	if err != nil {
		fmt.Fprintf(out, "pigo: import failed: %v\n", err)
		return
	}
	// Swap the live session to the imported one: rebuild the conversation from the
	// imported file's active branch (an export can carry several branches) and
	// continue from its last compaction checkpoint. The entries are already
	// persisted verbatim, so the cursor is marked at the tip.
	branch := session.PathToLeaf(entries, session.TipLeaf(entries))
	imported := session.Messages(branch)
	resumed, rerr := session.ResumeContext(deps.store, newHeader, session.TipLeaf(branch), imported)
	if rerr != nil {
		fmt.Fprintf(out, "pigo: import failed: %v\n", rerr)
		return
	}
	deps.header = newHeader
	deps.agentCtx.Messages = resumed.Messages
	deps.persisted = len(deps.agentCtx.Messages)
	deps.curLeaf = resumed.Leaf
	deps.compacted = false
	// A side thread branched from the previous conversation no longer applies to
	// the imported one, so drop it (#281).
	deps.lastBtw = nil
	deps.lastBtwBase = 0
	// Reset telemetry for the imported session, since cumulative stats should not
	// bleed across conversations.
	if deps.telemetry != nil {
		deps.telemetry.Reset()
	}
	// The imported conversation becomes the live one, so its human prompts replace
	// the previous session's in the ↑/↓ recall list.
	editor.seedHistory(cli.UserInputs(imported))
	fmt.Fprintf(out, "imported %d entries from %s → session %s\n", len(branch), path, newHeader.ID)
}

// resumeListLimit caps how many recent sessions /resume offers to load, so a
// long session history stays a short, scannable list.
const resumeListLimit = 20

// runResume handles the /resume command (FR-16): "/resume" lists the stored
// sessions, newest first and numbered, with enough context to recognize each
// one; "/resume <n>" loads the n-th of those and "/resume <id>" accepts a
// session id (or unique prefix, e.g. one printed by `pigo --list-sessions`).
// Loading swaps the live session in place — header, shared context, branch
// cursor and telemetry — replays its transcript, and re-seeds the line editor's
// recall list, exactly as resuming the same session at startup would.
func runResume(out io.Writer, deps *replDeps, editor *replLineEditor, line string) {
	arg := strings.TrimSpace(strings.TrimPrefix(line, "/resume"))
	sums, err := deps.store.Summaries(resumeListLimit)
	if err != nil {
		fmt.Fprintf(out, "pigo: cannot list sessions: %v\n", err)
		return
	}
	if arg == "" {
		if len(sums) == 0 {
			fmt.Fprintln(out, "no stored sessions to resume")
			return
		}
		fmt.Fprintln(out, "stored sessions (run /resume <n> to load one):")
		now := time.Now()
		for i, sum := range sums {
			fmt.Fprintf(out, "  %d. %s\n", i+1, cli.DescribeSession(sum, now))
		}
		return
	}

	id, ok := cli.ResolveSessionArg(arg, sums)
	if !ok {
		fmt.Fprintf(out, "no session %q — run /resume to list sessions (1..%d)\n", arg, len(sums))
		return
	}
	// Flush any unsaved tail of the outgoing session first, so switching never
	// drops a turn (same guard /fork and /clone use).
	cli.PersistTurn(out, deps)
	header, path, err := deps.store.LoadPath(id)
	if err != nil {
		fmt.Fprintf(out, "pigo: cannot load session %s: %v\n", id, err)
		return
	}
	if header.IsSubAgent() {
		fmt.Fprintf(out, "pigo: session %s: %v\n", id, session.ErrNotResumableSubAgent)
		return
	}
	// Swap the live session to the loaded one: rebuild the conversation from the
	// session's active branch, continue from its last compaction checkpoint, and
	// mark those messages as persisted so the next turn appends from the tip. The
	// replay below still shows the full branch, including history a compaction
	// summary replaced.
	history := session.Messages(path)
	resumed, rerr := session.ResumeContext(deps.store, header, session.TipLeaf(path), history)
	if rerr != nil {
		fmt.Fprintf(out, "pigo: cannot resume session %s: %v\n", id, rerr)
		return
	}
	deps.header = header
	// Continue the resumed session on the model it recorded when that pair still
	// resolves; otherwise keep the current live model (the default) rather than
	// failing the switch. Header, reload override and compaction plan follow the
	// effective pair only when a switch actually happened.
	if changed, restored := adoptResumedLiveModel(deps.live, header); restored {
		if changed {
			deps.header.Model, deps.header.Provider = deps.live.Model, deps.live.ProviderName
			if deps.apiKey != "" && deps.creds != nil {
				deps.creds.SetOverride(deps.live.ProviderName, deps.apiKey)
			}
		}
		if deps.reloader != nil {
			deps.reloader.SetResumedModel(deps.live.Model, deps.live.ProviderName)
		}
	} else if deps.reloader != nil {
		// Fallback: the resumed session did not change the model, so a later
		// reload follows the reloaded configuration again.
		deps.reloader.SetResumedModel("", "")
	}
	deps.agentCtx.Messages = resumed.Messages
	deps.persisted = len(deps.agentCtx.Messages)
	deps.curLeaf = resumed.Leaf
	deps.compacted = false
	// A side thread branched from the previous conversation no longer applies,
	// and cumulative telemetry must not bleed across conversations.
	deps.lastBtw = nil
	deps.lastBtwBase = 0
	if deps.telemetry != nil {
		deps.telemetry.Reset()
	}
	trimmed := ""
	if len(history) > len(deps.agentCtx.Messages) {
		trimmed = fmt.Sprintf("; %d earlier messages shown but summarized in context", len(history)-len(deps.agentCtx.Messages))
	}
	// The ↑/↓ list belongs to the conversation being entered: replace the previous
	// session's prompts with this branch's, full history included (the replay
	// below shows turns a compaction summarized away, and recall follows it).
	editor.seedHistory(cli.UserInputs(history))
	fmt.Fprintf(out, "resumed session %s (%d messages%s)\n", header.ID, len(deps.agentCtx.Messages), trimmed)
	if header.Cwd != "" && deps.cwd != "" && header.Cwd != deps.cwd {
		// The session was recorded in another project: say so, since tools keep
		// operating on the launch directory (pigo does not cd).
		fmt.Fprintf(out, "note: this session was recorded in %s; tools still run in %s\n", header.Cwd, deps.cwd)
	}
	replayTranscript(out, history)
}

// runCopy handles the /copy command (US-009, #125): it copies the most recent
// assistant text message to the system clipboard. When no clipboard utility is
// available it degrades to printing the text with a notice, so the content is
// never lost. An empty conversation (no assistant reply yet) is reported.
func runCopy(out io.Writer, deps *replDeps) {
	text := ""
	for i := len(deps.agentCtx.Messages) - 1; i >= 0; i-- {
		if a, ok := deps.agentCtx.Messages[i].(agentcore.AssistantMessage); ok {
			if t := strings.TrimSpace(agentcore.ContentToText(a.Content)); t != "" {
				text = t
				break
			}
		}
	}
	if text == "" {
		fmt.Fprintln(out, "nothing to copy — no assistant reply yet")
		return
	}
	if err := clipboard.Copy(text); err != nil {
		if errors.Is(err, clipboard.ErrUnavailable) {
			// Degrade gracefully: print the text and tell the user why it was not
			// copied, so the content is still recoverable.
			fmt.Fprintln(out, "no clipboard utility found (install pbcopy/wl-copy/xclip/xsel); printing instead:")
			fmt.Fprintln(out, text)
			return
		}
		fmt.Fprintf(out, "pigo: copy failed: %v\n", err)
		return
	}
	fmt.Fprintf(out, "copied last reply to clipboard (%d chars)\n", len(text))
}

// runSession handles the /session command (US-009, #125): it prints a summary of
// the live session — id, message count, estimated token usage, model/provider,
// creation time, and how many compaction checkpoints it contains. Counts are
// derived from the in-memory context (the source of truth for the live turn) so
// the numbers reflect unsaved messages too.
func runSession(out io.Writer, deps *replDeps) {
	msgs := deps.agentCtx.Messages
	tokens := compaction.EstimateContextTokensForWire(msgs, deps.live.CompactionSettings().ReplaysThinking()).Tokens
	compactions := 0
	for _, m := range msgs {
		if _, ok := m.(agentcore.CompactionMessage); ok {
			compactions++
		}
	}
	fmt.Fprintf(out, "session:      %s\n", deps.header.ID)
	fmt.Fprintf(out, "messages:     %d\n", len(msgs))
	fmt.Fprintf(out, "tokens (est): %d\n", tokens)
	model := deps.live.Model
	providerName := deps.live.ProviderName
	if model == "" {
		model = deps.header.Model
	}
	if providerName == "" {
		providerName = deps.header.Provider
	}
	fmt.Fprintf(out, "model:        %s (provider: %s)\n", model, providerName)
	if !deps.header.CreatedAt.IsZero() {
		fmt.Fprintf(out, "created:      %s\n", deps.header.CreatedAt.Format(time.RFC3339))
	}
	fmt.Fprintf(out, "compactions:  %d\n", compactions)
}

// runManualCompact compacts the shared context on an explicit /compact request:
// it runs the summarization stream, replaces the context with the checkpoint +
// retained tail, and prints the before/after token counts and retained message
// count. A failure is reported but non-fatal — the original context is kept
// unchanged (US-004). It uses the same provider/model as the live run.
//
// The flow itself lives in runtime.CompactContext, shared with the TUI: it also
// persists the summary as the session checkpoint (so a later /rebuild or resume
// reloads it instead of re-summarizing) and reports a CompactionEvent, which the
// PreCompact hook observes exactly as it does for an automatic compaction.
func runManualCompact(out io.Writer, deps *replDeps) {
	// Build a RunConfig matching a normal turn, as runManualRebuild does, so the
	// shared path resolves the stream, the model and the API key the same way.
	cfg := runtime.RunConfig{
		LoopConfig: runtime.LoopConfig{
			Model:         deps.live.Model,
			Provider:      deps.live.ProviderName,
			ThinkingLevel: deps.live.ThinkingLevel,
			Stream:        provider.StreamFnFromProvider(deps.live.Provider),
		},
		SessionID:  deps.header.ID,
		MemoryRoot: deps.memoryRoot,
	}
	if deps.creds != nil {
		cfg.GetAPIKey = deps.creds.GetAPIKey
	}
	// Manual compaction summarizes to the model's window too: the summary prompt
	// and the reserve math are the same ones the automatic path uses.
	run.AttachCompaction(&cfg, deps.live.Compaction)
	// Persist the live context before summarizing; defer the checkpoint.md write
	// until the rebuilt context is installed and persisted.
	cfg.BeforeCompaction = func(_ context.Context, _ agentcore.MessageList) (int, error) {
		if err := cli.PersistTurnErr(out, deps); err != nil {
			return 0, err
		}
		return deps.Persisted(), nil
	}
	cfg.DeferCheckpointWrite = true
	fmt.Fprintln(out, ui.Colorize(ui.Enabled(), ui.Dim, "Compacting conversation…"))
	// The summarization call streams its cumulative snapshots, so the summary's
	// reasoning and content blocks appear live above the final report.
	stream := compactionStream{out: out}
	oldMsgs := deps.agentCtx.Messages
	res, err := runtime.CompactContextWithProgress(context.Background(), oldMsgs, &cfg, "manual",
		func(ev agentcore.CompactionProgressEvent) { stream.progress(ev.Thinking, ev.Text) })
	stream.finish()
	if err != nil {
		fmt.Fprintf(out, "compaction failed: %v (context left unchanged)\n", err)
		return
	}
	if res.NoOp {
		fmt.Fprintf(out, "nothing to compact (%d tokens, %d messages)\n", res.Event.TokensBefore, len(res.Messages))
		return
	}
	deps.agentCtx.Messages = res.Messages
	deps.compacted = true
	if perr := cli.PersistTurnErr(out, deps); perr != nil {
		// Roll back so the live context still matches the session file; nothing
		// is announced and no checkpoint is written.
		deps.agentCtx.Messages = oldMsgs
		deps.compacted = false
		fmt.Fprintf(out, "compaction failed: session save failed: %v (context left unchanged)\n", perr)
		return
	}
	runtime.WriteCompactionCheckpoint(context.Background(), oldMsgs, res.Result, &cfg)
	// A manual compaction is reported like an automatic one: subscribed plugins
	// see the compaction event, and the PreCompact hook fires with the "manual"
	// trigger — both of which the loop does through its run's observer chain, and
	// /compact has no run.
	if notifier := deps.notifierHandle(); notifier != nil {
		notifier(res.Event)
	}
	if deps.dispatcher != nil {
		hooks.NewHookNotifier(deps.dispatcher, deps.hookDeps.SessionID, deps.hookDeps.ProjectDir).Handle(res.Event)
	}
	ui.RenderCompactionSummary(out,
		ui.CompactionNote(res.Event.TokensBefore, res.Event.TokensAfter, res.Event.SummarizedCount, res.Event.KeptCount),
		res.Event.Summary)
}

// runManualRebuild reconstructs the shared context on an explicit /rebuild
// request. It reloads the session's persisted checkpoint (from #480) and inserts
// the compression boundary at its watermark — collapsing the pre-watermark
// prefix into the checkpoint summary and preserving the recent tail verbatim. If
// no checkpoint exists it falls back to the same lossy compaction /compact runs.
// It prints the before/after token counts; a failure is reported but non-fatal
// (the original context is kept unchanged).
func runManualRebuild(out io.Writer, deps *replDeps) {
	msgs := deps.agentCtx.Messages
	replaysThinking := deps.live.CompactionSettings().ReplaysThinking()
	before := compaction.EstimateContextTokensForWire(msgs, replaysThinking).Tokens

	// Build a RunConfig matching a normal turn so the no-checkpoint fallback can
	// summarize against the live provider/model (RebuildFromCheckpoint reuses the
	// loop's compaction path). The checkpoint path itself is pure/local.
	cfg := runtime.RunConfig{
		LoopConfig: runtime.LoopConfig{
			Model:         deps.live.Model,
			Provider:      deps.live.ProviderName,
			ThinkingLevel: deps.live.ThinkingLevel,
			Stream:        provider.StreamFnFromProvider(deps.live.Provider),
		},
	}
	if deps.creds != nil {
		cfg.GetAPIKey = deps.creds.GetAPIKey
	}
	run.AttachCompaction(&cfg, deps.live.Compaction)
	// Persist the live context before a fallback compaction summarizes it; the
	// checkpoint.md path never calls the model and skips this hook.
	cfg.BeforeCompaction = func(_ context.Context, _ agentcore.MessageList) (int, error) {
		if err := cli.PersistTurnErr(out, deps); err != nil {
			return 0, err
		}
		return deps.Persisted(), nil
	}

	// Checkpoints live at <memoryRoot>/sessions/<id>/checkpoint.md; recover from
	// the same root streamRun writes to. Empty when memory is disabled — then
	// RebuildFromCheckpoint falls back to lossy compaction.
	memoryRoot := deps.memoryRoot
	cfg.SessionID = deps.header.ID
	cfg.MemoryRoot = memoryRoot
	// Persist the live context before rebuilding so the rebuilt context can be
	// attached at a durable cut point whether it loads a checkpoint or falls back
	// to compaction.
	if perr := cli.PersistTurnErr(out, deps); perr != nil {
		fmt.Fprintf(out, "rebuild failed: session save failed: %v (context left unchanged)\n", perr)
		return
	}

	fmt.Fprintln(out, ui.Colorize(ui.Enabled(), ui.Dim, "Preparing conversation context…"))
	// Only the no-checkpoint fallback calls the model, so only that path streams;
	// the callback prints the same suffix output the automatic path uses.
	stream := compactionStream{out: out}
	res, err := runtime.RebuildFromCheckpointWithProgress(context.Background(), msgs, deps.header.ID, memoryRoot, &cfg, nil,
		func(ev agentcore.CompactionProgressEvent) { stream.progress(ev.Thinking, ev.Text) })
	stream.finish()
	if err != nil {
		fmt.Fprintf(out, "rebuild failed: %v (context left unchanged)\n", err)
		return
	}
	if res.NoOp {
		fmt.Fprintf(out, "nothing to rebuild (%d tokens, %d messages)\n", before, len(msgs))
		return
	}
	oldMsgs := deps.agentCtx.Messages
	deps.agentCtx.Messages = res.Messages
	deps.compacted = true
	if perr := cli.PersistTurnErr(out, deps); perr != nil {
		deps.agentCtx.Messages = oldMsgs
		deps.compacted = false
		fmt.Fprintf(out, "rebuild failed: session save failed: %v (context left unchanged)\n", perr)
		return
	}
	if !res.FromCheckpoint && res.Result != nil {
		runtime.WriteCompactionCheckpoint(context.Background(), oldMsgs, res.Result, &cfg)
	}
	source := "checkpoint"
	if !res.FromCheckpoint {
		source = "compaction (no checkpoint)"
	}
	fmt.Fprintf(out, "rebuilt from %s: %d → %d tokens, collapsed %d messages, kept %d\n",
		source, res.TokensBefore, res.TokensAfter, res.SummarizedCount, res.KeptCount)
}

// replayMarkdown renders a replayed assistant reply. It is a seam so tests can
// assert that replay goes through the same Markdown path as a live turn even when
// color is off (ui.RenderMarkdown is a no-op without a terminal).
var replayMarkdown = ui.RenderMarkdown

// replayTranscript prints a resumed session's prior messages to out so the user
// sees the conversation so far before the first new prompt. Assistant replies go
// through the same Markdown renderer a live turn uses, so a resumed conversation
// looks like it did when it was produced instead of showing raw Markdown source. A
// compaction checkpoint prints as a dim marker where the history was summarized.
func replayTranscript(out io.Writer, messages []agentcore.AgentMessage) {
	color := ui.Enabled()
	for _, m := range messages {
		switch msg := m.(type) {
		case agentcore.UserMessage:
			if msg.IsCompactionCarryForward() {
				// The anchor copies an earlier request: on a resumed session the
				// original is in the replayed prefix, and after an in-session
				// compaction the prefix is not replayed. Showing the copy would
				// present it as a second human prompt, so view replay skips it.
				continue
			}
			if t := agentcore.ContentToText(msg.Content); t != "" {
				// A harness-injected turn (a finished background sub-agent's report)
				// was never typed by the human: replay it as a dim note rather than a
				// "> " prompt, so resuming does not read as if the user said it.
				if msg.IsSynthetic() {
					fmt.Fprintln(out, ui.Colorize(color, ui.Dim, "· "+ui.OneLine(t)))
				} else {
					fmt.Fprintf(out, "> %s\n", t)
				}
			}
		case agentcore.AssistantMessage:
			if t := agentcore.ContentToText(msg.Content); t != "" {
				rendered := replayMarkdown(t)
				fmt.Fprint(out, rendered)
				if !strings.HasSuffix(rendered, "\n") {
					fmt.Fprintln(out)
				}
			}
			for _, c := range msg.ToolCalls() {
				fmt.Fprintf(out, "  %s %s\n", ui.Colorize(color, ui.Green, "→ tool:"), ui.ToolCallLabel(c))
			}
		case agentcore.ToolResultMessage:
			if msg.IsError {
				fmt.Fprintf(out, "  %s %s\n", ui.Colorize(color, ui.Red, "← error:"), ui.OneLine(agentcore.ContentToText(msg.Content)))
			} else {
				fmt.Fprintf(out, "  %s %s\n", ui.Colorize(color, ui.Green, "← result:"), ui.OneLine(agentcore.ContentToText(msg.Content)))
			}
		case agentcore.CompactionMessage:
			marker := "… conversation compacted here — earlier turns are shown above but summarized for the model …"
			if note := msg.UserInstructions.Note(); note != "" {
				marker += "\n" + note
			}
			fmt.Fprintln(out, ui.Colorize(color, ui.Dim, marker))
		}
	}
}

// (Compact tool-activity renderers moved to internal/cli/ui: ui.RenderToolResult,
// ui.ToolCallLabel, ui.OneLine — shared by the REPL, /btw and /goal.)
