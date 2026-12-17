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
	// Approve grants session trust for the working directory before the first
	// run, skipping the first-launch trust prompt.
	Approve bool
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
	// JobShutdownBarrier is a test-only stop around the sub-agent job shutdown,
	// called with phase "before" then "after". Production leaves it nil.
	JobShutdownBarrier func(phase string)
	// CommandCommitBarrier is a test-only stop after a configuration command (or
	// picker setter) read the live configuration and before it commits the delta
	// back to the desired generation. It is called outside stateMu. Production
	// leaves it nil.
	CommandCommitBarrier func()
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
