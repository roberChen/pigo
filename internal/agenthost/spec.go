package agenthost

import (
	"errors"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/cli/run"
	"github.com/roberChen/pigo/internal/mcp"
	"github.com/roberChen/pigo/internal/plugin"
	"github.com/roberChen/pigo/internal/provider"
	"github.com/roberChen/pigo/internal/runtime"
	"github.com/roberChen/pigo/internal/trust"
)

// This file defines the harness-side construction input (spec-tui-host-split
// §8 P1). Spec is what used to ride along inside the front-end's own Options
// struct; it is split out here so a host can be built without a UI, and so the
// front-end's remaining options shrink to presentation only.
//
// The eighteen required fields mirror the harness fields of cmd/pigo's options
// one-for-one, so migrating a caller is a field-by-field move. Three more are
// optional and default sensibly. The last six exist only so tests can stop the
// host at an exact point; production leaves them nil and the host ignores them.

// SubAgentDeliveryMode controls whether a completed background sub-agent is
// auto-run while the session is idle. Deferred (the zero value) leaves reports
// pending until the next human prompt or task_output; AutoIdle starts a
// synthetic report turn when the host is idle and the owner is attached.
type SubAgentDeliveryMode int

const (
	SubAgentDeliveryDeferred SubAgentDeliveryMode = iota
	SubAgentDeliveryAutoIdle
)

// Spec is the harness-side construction input for New. The zero value is not a
// usable host (there is no model, no provider and no tools), but every field is
// a plain value a caller fills from flags and config.
// The last seven fields exist only so tests can stop the host at an exact point;
// production leaves them nil and the host ignores them.
type Spec struct {
	// Model is the model id the first run uses.
	Model string
	// ProviderName is the provider's catalog name.
	ProviderName string
	// Provider is the resolved provider client.
	Provider provider.Provider
	// BaseURL overrides the provider's endpoint; empty means the preset's.
	BaseURL string
	// APIKey is the resolved credential, used as the override for sub-agent
	// credential resolution so a child authenticates the way its parent does.
	APIKey string
	// Protocol pins the wire protocol; empty means "derive from the provider".
	Protocol string
	// ThinkingLevel seeds the reasoning-effort level for the first run.
	ThinkingLevel agentcore.ThinkingLevel
	// Tools is the assembled tool set. It is snapshotted into the binding; the
	// run goroutine's later rewrites of the context's tool slice never feed back.
	Tools []agentcore.AgentTool
	// SysPrompt is the assembled system prompt.
	SysPrompt string
	// ResumeID, when non-empty, resumes that session instead of starting a fresh
	// one.
	ResumeID string
	// SessionID is the pre-allocated id of the first fresh session: a host
	// manager that hands an id to its client before the host exists passes it
	// here so the id the client sees is the id the runtime runs under (the
	// session header, the transcript file, a later resume). Empty keeps the
	// host's own session.NewID. It seeds only that first binding: a /new starts
	// a session with a fresh id, and a resume (ResumeID non-empty) uses the id
	// from the stored header.
	SessionID string
	// Approve grants session trust for the working directory before the first
	// run, skipping the first-launch trust prompt. It is only the construction-
	// time seed for the host's session-scoped sessionTrusted flag: after that the
	// flag (not this field) is read, and ClearSessionGrants clears it for good.
	// HTTP-transport sessions must always pass false.
	Approve bool
	// Cwd is the session's explicit working directory. Empty falls back to
	// os.Getwd(); a non-empty value must be an existing directory.
	Cwd string
	// Trust is the shared persistent trust store. A host manager passes one
	// instance to every session; nil makes assemble load the default path.
	Trust *trust.Manager
	// Approver is the permission gate's human-in-the-loop seam: it is asked to
	// allow a side_effect tool call when neither the session nor the persistent
	// trust decision is trusted. Nil means deny any such call (fail-closed).
	Approver Approver
	// PermissionTimeout bounds one Approver call: 0 uses the default (60s), a
	// negative value waits with no timeout, a positive value is an explicit cap.
	PermissionTimeout time.Duration
	// AskTimeout bounds one Prompter.Ask call: 0 uses the default (300s), a
	// negative value waits with no timeout, a positive value is an explicit cap.
	AskTimeout time.Duration
	// DenySideEffects is the construction-time initial value of the runtime
	// deny-side-effects policy (only read_only tools pass). A manager flips it at
	// runtime with Host.SetDenySideEffects as the owner's transport changes.
	DenySideEffects bool
	// OnSnapshotChanged, when non-nil, is signalled (non-blocking) after a
	// snapshot is published. A manager debounces the signal to emit state.changed.
	OnSnapshotChanged func()
	// Skills is the pre-loaded skill set discovered at assembly time.
	Skills []*runtime.Skill
	// Plugins is the loaded plugin manager, or nil when none were discovered. It
	// is shared across bindings and reused by a reload.
	Plugins *plugin.Manager
	// MCP is the connected MCP server manager, or nil when none are configured.
	MCP *mcp.Manager
	// ConfigPrompts holds the settings-tier prompt-template paths.
	ConfigPrompts []string
	// CliPrompts holds the command-line prompt-template paths.
	CliPrompts []string
	// NoPromptTemplates disables all prompt-template discovery.
	NoPromptTemplates bool
	// Reloader applies a live configuration reload. It is the host's own narrow
	// interface, not *run.Reloader: NewRunReloader wraps the driver's value.
	// nil disables reloading for this run.
	Reloader Reloader

	// SessionStore is the optional session persistence backend. The default is a
	// *session.Store opened during assembly; a test injects a fake here to reach
	// the failure paths.
	SessionStore SessionStore
	// Graces bounds the waits that have a limit at all. Job only caps the
	// sub-agent job shutdown; the finalizer's other waits (run and maintenance
	// exit, the send group) are unbounded. Shell caps the /sh drain.
	Graces Graces
	// ContextWindow declares the model's context budget. Zero means "infer it
	// from the model", which is the common case; a driver that knows better
	// states it here (the same idea as run.WithContextWindow).
	ContextWindow int

	// QueueBarrier is a test-only synchronisation point around the input queue.
	// Production leaves it nil.
	QueueBarrier func(QueueBarrierPhase)
	// EmitBarrier is a test-only stop between a sender being added to the send
	// group and entering its select. Production leaves it nil.
	EmitBarrier func()
	// ShellFinishBarrier is a test-only stop just before /sh closes its done
	// channel. Production leaves it nil.
	ShellFinishBarrier func()
	// ReportBarrier is a test-only stop inside the report window, called twice
	// with phase "start" then "end". Both calls are outside the critical
	// section. Production leaves it nil.
	ReportBarrier func(phase string)
	// ReloadBarrier is a test-only stop around the reloader call, called with
	// phase "before" then "after". Production leaves it nil.
	ReloadBarrier func(phase string)
	// SubAgentDelivery selects the idle delivery policy for completed background
	// sub-agents. The zero value (Deferred) preserves the ACP/remote default:
	// reports wait for the next prompt. Local interactive hosts set AutoIdle.
	SubAgentDelivery SubAgentDeliveryMode
	// OwnerAttached reports whether the session owner is currently attached.
	// Nil means attached (local TUI/REPL). AutoIdle delivery is skipped while it
	// returns false and retried when OwnerWake fires.
	OwnerAttached func() bool
	// OwnerWake returns a channel closed when owner attachment may have changed.
	// Nil disables the wake source.
	OwnerWake func() <-chan struct{}
	// MaxIdleAutoRuns caps consecutive synthetic idle report runs; zero uses 3.
	// A human prompt resets the count.
	MaxIdleAutoRuns int
	// JobShutdownBarrier is a test-only stop around the sub-agent job shutdown,
	// called with phase "before" then "after". Production leaves it nil.
	JobShutdownBarrier func(phase string)
	// CommandCommitBarrier is a test-only stop after a configuration command (or
	// picker setter) read the live configuration and before it commits the delta
	// back to the desired generation. It is called outside stateMu. Production
	// leaves it nil.
	CommandCommitBarrier func()
	// PolicyRebuildBarrier is a test-only stop inside the off-lock hooks/catalog
	// rebuild a policy transition performs, called with phase "start" then "end".
	// Both calls are outside stateMu (policyMu is held). Production leaves it nil.
	PolicyRebuildBarrier func(phase string)
}

// Graces bounds the waits that have a bound at all. The zero value means the
// default (2s), so a driver that does not care never sets it.
type Graces struct {
	// Job caps the sub-agent job shutdown wait.
	Job time.Duration
	// Shell caps the /sh drain wait.
	Shell time.Duration
}

// QueueBarrierPhase names the point a QueueBarrier call is stopping at. Every
// call site is outside stateMu.
type QueueBarrierPhase int

const (
	// BarrierBeforeEnqueue is Submit before it takes stateMu, while the queue has
	// not grown yet.
	BarrierBeforeEnqueue QueueBarrierPhase = iota
	// BarrierBeforeDrainSnapshot is the post-Done pop side before it takes
	// stateMu to publish a QueueUpdate, i.e. before it reads the queue.
	BarrierBeforeDrainSnapshot
	// BarrierBeforeFollowUpWait is the follow-up seam after the queue drained
	// empty and before it consults the previous follow-ups (the background
	// sub-agent job wait). A prompt enqueued while the test parks here races
	// directly with the wait's capture-then-check window.
	BarrierBeforeFollowUpWait
)

// Reloader is the narrow reload seam the host owns. It is not *run.Reloader: the
// host's Reload returns its own outcome type, and the host must be testable with
// a fake that blocks until the test releases it.
type Reloader interface {
	// Changed reports whether the configuration on disk differs from what the
	// run last applied.
	Changed() bool
	// Reload re-assembles from disk and blocks until it is done. It has no
	// context and is not cancellable: the underlying driver closes the old MCP
	// connections and the memory store before it returns. A failure returns an
	// error.
	Reload() (ReloadOutcome, error)
}

// runReloader adapts a driver's *run.Reloader to the host's Reloader.
type runReloader struct {
	r *run.Reloader
}

// NewRunReloader wraps r as the host's Reloader. It is exported because the
// driver lives outside this package and cannot name the unexported adapter.
// Passing nil is allowed: a host built that way reports no changes and refuses
// to reload rather than dereferencing nil.
func NewRunReloader(r *run.Reloader) Reloader {
	return runReloader{r: r}
}

// Changed forwards to the wrapped reloader, tolerating a nil one.
func (a runReloader) Changed() bool {
	return a.r != nil && a.r.Changed()
}

// SetResumedModel forwards the resumed-session model override to the wrapped
// reloader so a config reload keeps the restored model while it still resolves.
func (a runReloader) SetResumedModel(model, providerName string) {
	if a.r != nil {
		a.r.SetResumedModel(model, providerName)
	}
}

// SetHookTrusted installs fn as the wrapped reloader's hook-trust provider, so
// a reload resolves project hooks with the host's live session trust instead
// of falling back to the legacy shared trust-manager lookup. A nil fn clears
// the provider (nil is forwarded, not ignored).
func (a runReloader) SetHookTrusted(fn func() bool) {
	if a.r != nil {
		a.r.SetHookTrusted(fn)
	}
}

// Reload forwards to the wrapped reloader. (*run.Reloader).Reload returns a nil
// result on every one of its failure paths, so both the receiver and the result
// are checked before any field is read: a failure must surface as an error, not
// as a nil dereference.
func (a runReloader) Reload() (ReloadOutcome, error) {
	if a.r == nil {
		return ReloadOutcome{}, errors.New("agenthost: reload is not wired in this run")
	}
	r, err := a.r.Reload()
	if r == nil {
		return ReloadOutcome{}, err
	}
	return ReloadOutcome{
		Env:      r.Env,
		Settings: r.Settings,
		Hooks:    r.Hooks,
		Summary:  r.Summary,
	}, err
}
