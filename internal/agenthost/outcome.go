package agenthost

import (
	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/cli/run"
	"github.com/roberChen/pigo/internal/hooks"
)

// This file defines the result types a Host method returns (spec-tui-host-split
// §4.4 / §6) and the queue-request types that feed them.
//
// The rule throughout: a structured result carries its payload as a field, so a
// front-end updates a card or a meter from data instead of re-parsing Text. Text
// is always present for a surface that only prints.

// Outcome is what Invoke returns for a slash command. Only the command's own
// structured result is non-nil; Text is the rendered message a line-oriented
// front-end prints.
type Outcome struct {
	Text   string
	Prompt string
	// Action reports that the command ran as an action (the runtime's
	// SlashAction kind): it performed its side effect and produced the message in
	// Text, so no agent run starts from it. A false Action with a non-empty Prompt
	// is the prompt-command form; a hybrid command sets both.
	Action bool
	// Structured results: at most one is non-nil, matching the command.
	Compact *CompactResult // /compact
	Rebuild *RebuildResult // /rebuild
	Reload  *ReloadResult  // /reload
}

// SetResult is the result of a configuration setter (SetModel, SetThinking,
// SetMCP): the snapshot after the change plus the text to show.
type SetResult struct {
	Snapshot Snapshot
	Text     string
}

// FetchResult is the result of refreshing the model catalog.
type FetchResult struct {
	Models []ModelChoice
	Text   string
}

// CompactResult is the result of one compaction attempt. NoOp separates "nothing
// to compact" from "compacted", both of which succeed.
type CompactResult struct {
	Applied     bool
	NoOp        bool
	Summary     string
	Event       *agentcore.CompactionEvent
	SaveWarning error
}

// RebuildResult is the result of rebuilding the context from a checkpoint.
type RebuildResult struct {
	Summary string
	Body    string
}

// ReloadResult is the result of an explicit reload: the new session view, what
// changed, the re-read skill set, and anything that disappeared.
type ReloadResult struct {
	View    SessionView
	Summary []string
	Skills  []SkillInfo
	Removed []string
}

// ShellResult is the output of one /sh command and whether it timed out.
type ShellResult struct {
	Text     string
	TimedOut bool
}

// SessionResult is the result of switching sessions (/new, /resume). A switch
// still happens when saving the previous session failed: PreviousSaveErr is the
// warning, not a failure, and it is nil on a clean switch.
type SessionResult struct {
	View            SessionView
	PreviousSaveErr error
}

// ReloadOutcome is everything one reload produced, uncropped: applying a reload
// needs the rebuilt environment (tools, prompt, skills, plugins, memory,
// schedule, provider), the settings it read, the freshly resolved hook set, and
// the human-readable summary.
type ReloadOutcome struct {
	Env      run.Env
	Settings run.ReloadSettings
	Hooks    hooks.HookSet
	Summary  []string
}

// SubmitRequest is one prompt handed to Submit. When Content is non-empty the
// caller has already built the structured user message (the remote wire path):
// the host uses it verbatim and never parses Raw for local image references.
// When Content is empty the local path composes Raw with Skills and parses the
// composed text with BuildUserContent.
type SubmitRequest struct {
	Raw     string
	Content agentcore.ContentList
	Skills  []SkillSelection
	Display string
	// NoQueue forbids the host from parking this prompt: if it cannot start a
	// run right now (a run in flight, a report window, the compaction gate, a
	// pending auto-reload, a foreground shell, or a configuration file that
	// changed under a reloader) Submit refuses with ErrBusy instead of appending
	// to the queue or merging into the reload payload (spec-acp-osc §4.1, D17).
	//
	// It exists for a front-end that serializes prompts itself and cancels by
	// its own bookkeeping (the ACP adapter): a prompt parked invisibly in the
	// host queue could neither be correlated with its request nor withdrawn in
	// time. The zero value is false, so every existing caller is unaffected.
	NoQueue bool
}

// SubmitState says what Submit did with the prompt.
type SubmitState int

const (
	// SubmitQueued means the prompt joined the queue; the run will pop it.
	SubmitQueued SubmitState = iota
	// SubmitStarted means a run started with this prompt.
	SubmitStarted
	// SubmitAwaitingReload means the prompt is held in the pending reload's
	// payload and will start once the reload finishes.
	SubmitAwaitingReload
	// SubmitRefused means neither: nothing started and nothing queued, with err
	// (ErrClosed, ErrBusy, or nil) saying why. It is also the internal "this call
	// did not start a run" signal. Whether a payload goes back on the queue is
	// decided by the calling path's own contract, never by the error alone.
	SubmitRefused
)

// CloseResult reports the outcome of the close finalizer
// (spec-host-standard-interface §3.3 item 6). SaveWarning is the last run's
// end-of-run save failure; PersistErr is the final persist the finalizer
// attempted; ResumeHint is the frozen resume command; Closed is true when the
// finalizer finished without a close error. A wire mapper turns PersistErr
// (preferred) or SaveWarning into session.close.saveWarning.
type CloseResult struct {
	SaveWarning error
	PersistErr  error
	ResumeHint  string
	Closed      bool
}

// Cancel operation names (spec §3.3 item 6). They mirror the hostapi
// CancelOp* constants; this package stays free of hostapi.
const (
	CancelOpRun            = "run"
	CancelOpCompactAttempt = "compact-attempt"
	CancelOpRebuild        = "rebuild"
	CancelOpShell          = "shell"
	CancelOpReload         = "reload"
	CancelOpMCP            = "mcp"
	CancelOpFetch          = "fetch"
	CancelOpNewResume      = "new-resume"
)

// CancelResult reports the active operation at the moment CancelDetailed ran.
// Operation is empty when nothing was active (idle, or attempts-between);
// Stopped says a cancellable operation was actually signalled; Running says an
// operation was still in its slot (including non-cancellable kinds); RunID is
// set only for a run.
type CancelResult struct {
	Stopped   bool
	Running   bool
	Operation string
	RunID     string
}

// SubmitResult is what Submit returns. RunID is set only for SubmitStarted.
// QueueID is non-zero only for SubmitQueued: an awaiting-reload pending goes
// straight into the reload payload and never appears in a QueueUpdate, so a
// queue id would name an item the front-end would wait for forever.
type SubmitResult struct {
	State   SubmitState
	RunID   string
	QueueID uint64
}
