// This file implements the host manager's construction input
// (spec-host-standard-interface §3.4, §4.2, §5.4): the Config defaults, the
// injectable clock that keeps TTL behaviour testable, and the limits object the
// hello handshake reports.
//
// Every duration the protocol reports is derived from Limits, so hello.limits
// and the manager's own behaviour cannot drift apart: the lease TTL the manager
// enforces is the leaseTtlMs it advertised. Knobs that are not on the wire
// (debounce, close grace, sweeps, cache sizes) are separate Config fields with
// documented defaults.
package hostmanager

import (
	"os"
	"time"

	"github.com/roberChen/pigo/internal/diag"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/trust"
)

// Config is the manager's construction input. The zero value is usable: New
// fills every unset field from the defaults below.
type Config struct {
	// SessionsDir is the session store directory the manager lists persisted
	// sessions from. Empty uses session.DefaultDir().
	SessionsDir string
	// Trust is the shared persistent trust store handed to every session's Spec
	// (§3.3 item 2, §3.4). A host owns exactly one manager: nil makes New load
	// trust.DefaultPath() once and install that manager, so every session shares
	// it instead of resolving its own writer; a corrupt store is reported on
	// Diagf and disabled with a single in-memory manager.
	Trust *trust.Manager
	// Factory builds one agenthost.Host per session. Nil uses the production
	// factory (NewProdFactory with the default options).
	Factory SpecFactory

	// Limits is the hello.limits object (§4.2). The zero value means
	// hostapi.DefaultLimits(). The lease TTL, idle TTL, subscription first-open
	// window and the replay/subscriber/history budgets are all enforced from
	// here. PermissionTimeoutMs/AskTimeoutMs reflect the effective per-session
	// timeouts when PermissionTimeout/AskTimeout is configured (see normalize).
	Limits hostapi.Limits

	// ReconnectGrace is the SSE reconnect grace (§5.2). Default 30s.
	ReconnectGrace time.Duration
	// SessionCloseGrace bounds one session.close wait (§6.4). Default 15s.
	SessionCloseGrace time.Duration
	// HistorySnapshotTTL bounds a pinned history snapshot. Default 5m.
	HistorySnapshotTTL time.Duration
	// EventTicketTTL is the configured MAXIMUM lifetime of an SSE event ticket
	// (§5.2, host.issueEventTicket). A request's ttlMs is clamped to it, and an
	// omitted/zero ttlMs resolves to the protocol default (10m) clamped to this
	// maximum. Default 10m.
	EventTicketTTL time.Duration
	// IssuedTokenTTL is the configured MAXIMUM lifetime of a dynamically issued
	// token (§4.3 host.issueToken). A request's ttlMs is clamped to it, and an
	// omitted/zero ttlMs resolves to the protocol default (10m) clamped to this
	// maximum. Default 24h: an issued token is a long-lived identity, not a
	// one-shot credential like a ticket.
	IssuedTokenTTL time.Duration
	// StateDebounce is the state.changed debounce window (§4.4). Default 50ms.
	StateDebounce time.Duration
	// ControlQueueItems / ControlQueueBytes bound a subscription's control
	// queue (§4.7). Defaults 64 / 256 KiB.
	ControlQueueItems int
	ControlQueueBytes int
	// SweepInterval is how often expired leases, idle sessions and history
	// snapshots are swept. Default 1s.
	SweepInterval time.Duration
	// CloseResultTTL / CloseResultCap bound the session.close result cache
	// (§6.4). Defaults 1h / 1024.
	CloseResultTTL time.Duration
	CloseResultCap int
	// PromptIdempotencyTTL / Cap bound the session.prompt idempotency table per
	// session (§4.6). Defaults 1h / 1024.
	PromptIdempotencyTTL time.Duration
	PromptIdempotencyCap int
	// CreateIdempotencyTTL / Cap bound the session.create idempotency table per
	// principal (§4.6). Defaults 1h / 1024.
	CreateIdempotencyTTL time.Duration
	CreateIdempotencyCap int
	// MaxViewBytes bounds a ReloadResult view before it is omitted (§4.9.9).
	// Zero uses hostapi.DefaultMaxFrameBytes.
	MaxViewBytes int

	// Host metadata reported by hello and host.status.
	PID       int
	Build     string
	StartedAt time.Time
	Daemon    bool
	Socket    string
	HTTP      *hostapi.WireHTTPInfo

	// StartupCwd is the host's startup directory: the empty-cwd fallback and
	// the default cwd allowlist (§5.4). Default os.Getwd().
	StartupCwd string
	// AllowedCwds is --http-allowed-cwds. Empty means "only StartupCwd" for
	// HTTP principals; local socket principals are unrestricted unless
	// RestrictLocalCwd is set.
	AllowedCwds []string
	// RestrictLocalCwd applies the allowlist to local socket principals too.
	RestrictLocalCwd bool
	// InvokeAllow is --http-invoke-allow: the exact first-token command
	// allowlist for session.invoke (§4.2).
	InvokeAllow []string
	// AllowShell is --http-allow-shell. /sh still needs a whitelist hit and the
	// shell capability (AND).
	AllowShell bool
	// DenySideEffects is --http-deny-side-effects (§5.4). It is the value the
	// manager flips the runtime policy to for an HTTP owner and for an ownerless
	// session, and it is the construction-time initial value for HTTP sessions.
	DenySideEffects bool
	// Approve is --approve. It applies to local socket sessions only: an HTTP
	// session's Spec.Approve is always false (§3.4).
	Approve bool
	// ModelFetch advertises the models.fetch capability.
	ModelFetch bool

	// PermissionTimeout / AskTimeout are written to every session's
	// Spec.PermissionTimeout / Spec.AskTimeout. Zero uses the agenthost default,
	// a negative value means "no timeout" (§3.3 item 3). hello.limits advertises
	// the same effective values (negative → 0 on the wire, §4.7), so the handshake
	// and the sessions cannot drift; an explicit Limits.PermissionTimeoutMs /
	// AskTimeoutMs with no Config timeout becomes the Spec value instead.
	PermissionTimeout time.Duration
	AskTimeout        time.Duration

	// Clock is the time source. Nil uses the wall clock. Tests inject a fake so
	// TTLs and debounce windows never wait for real time.
	Clock Clock
	// Diagf receives the manager's diagnostics. Nil uses diag.Diagf, which is
	// silent unless PIGO_DEBUG is set (AGENTS.md: never write to stderr).
	Diagf func(format string, args ...any)
	// OnServerShutdown is called by host.shutdown right after the server.shutdown
	// control frame is published and before any session is cancelled or
	// finalized, so a transport can broadcast the shutdown control notification
	// and stop accepting new work / close its listener (§6.4 step 1). It is
	// deliberately not deferred until every session is closed: the transport has
	// to stop taking requests while the sessions are still draining, and a
	// finalization blocked past the close grace must not withhold it.
	OnServerShutdown func(reason string)
	// OnStateChanged, when non-nil, is called after a state.changed frame is
	// published (diagnostics/tests). Production leaves it nil.
	OnStateChanged func(sessionID string, rev uint64, inlined bool)
}

// Non-wire knobs with their documented protocol defaults. The wire-visible
// graces come from hostapi so hello and the manager agree by construction.
const (
	defaultReconnectGrace     = hostapi.DefaultReconnectGraceMs * time.Millisecond
	defaultSessionCloseGrace  = hostapi.DefaultSessionCloseGraceMs * time.Millisecond
	defaultHistorySnapshotTTL = hostapi.DefaultHistorySnapshotTTLMs * time.Millisecond
	defaultEventTicketTTL     = hostapi.DefaultEventTicketTTLMs * time.Millisecond
	// defaultIssuedTokenTTL is the default MAXIMUM lifetime of a dynamic token
	// (§4.3 host.issueToken). An issued token is an identity a client keeps
	// across connections, so the ceiling is a day rather than a ticket's ten
	// minutes; the protocol default request (no ttlMs) is still ten minutes.
	defaultIssuedTokenTTL = 24 * time.Hour
	// defaultIssuedTokenLifetime is what an omitted/zero ttlMs resolves to.
	defaultIssuedTokenLifetime = 10 * time.Minute
	defaultStateDebounce       = 50 * time.Millisecond
	defaultSweepInterval       = time.Second
	defaultCloseResultTTL      = time.Hour
	defaultCloseResultCap      = 1024
	defaultPromptIdempotentTTL = time.Hour
	defaultPromptIdempotentCap = 1024
	defaultCreateIdempotentTTL = time.Hour
	defaultCreateIdempotentCap = 1024
)

// normalize fills every unset Config field from the defaults.
func (c Config) normalize() Config {
	d := hostapi.DefaultLimits()
	explicitLimits := c.Limits
	if c.Limits == (hostapi.Limits{}) {
		c.Limits = d
	}
	c.Limits = fillLimits(c.Limits, d)
	c = c.alignTimeoutLimits(explicitLimits)
	if c.ReconnectGrace <= 0 {
		c.ReconnectGrace = defaultReconnectGrace
	}
	if c.SessionCloseGrace <= 0 {
		c.SessionCloseGrace = defaultSessionCloseGrace
	}
	if c.HistorySnapshotTTL <= 0 {
		c.HistorySnapshotTTL = defaultHistorySnapshotTTL
	}
	if c.EventTicketTTL <= 0 {
		c.EventTicketTTL = defaultEventTicketTTL
	}
	if c.IssuedTokenTTL <= 0 {
		c.IssuedTokenTTL = defaultIssuedTokenTTL
	}
	if c.StateDebounce <= 0 {
		c.StateDebounce = defaultStateDebounce
	}
	if c.ControlQueueItems <= 0 {
		c.ControlQueueItems = hostapi.DefaultControlQueueItems
	}
	if c.ControlQueueBytes <= 0 {
		c.ControlQueueBytes = hostapi.DefaultControlQueueBytes
	}
	if c.SweepInterval <= 0 {
		c.SweepInterval = defaultSweepInterval
	}
	if c.CloseResultTTL <= 0 {
		c.CloseResultTTL = defaultCloseResultTTL
	}
	if c.CloseResultCap <= 0 {
		c.CloseResultCap = defaultCloseResultCap
	}
	if c.PromptIdempotencyTTL <= 0 {
		c.PromptIdempotencyTTL = defaultPromptIdempotentTTL
	}
	if c.PromptIdempotencyCap <= 0 {
		c.PromptIdempotencyCap = defaultPromptIdempotentCap
	}
	if c.CreateIdempotencyTTL <= 0 {
		c.CreateIdempotencyTTL = defaultCreateIdempotentTTL
	}
	if c.CreateIdempotencyCap <= 0 {
		c.CreateIdempotencyCap = defaultCreateIdempotentCap
	}
	if c.PID == 0 {
		c.PID = os.Getpid()
	}
	if c.Build == "" {
		c.Build = "dev"
	}
	if c.Clock == nil {
		c.Clock = systemClock{}
	}
	if c.StartedAt.IsZero() {
		c.StartedAt = c.Clock.Now()
	}
	if c.StartupCwd == "" {
		cwd, _ := os.Getwd()
		c.StartupCwd = cwd
	}
	if c.StartupCwd != "" {
		// The allowlist compares real paths (§5.4), so the configured roots are
		// resolved once here as well as in allowCwd.
		c.StartupCwd = resolveRoot(c.StartupCwd)
	}
	if len(c.AllowedCwds) > 0 {
		// Copy first: normalize must not rewrite the caller's backing array.
		allowed := make([]string, len(c.AllowedCwds))
		for i, root := range c.AllowedCwds {
			allowed[i] = resolveRoot(root)
		}
		c.AllowedCwds = allowed
	}
	if c.Diagf == nil {
		c.Diagf = diag.Diagf
	}
	return c
}

// Transport labels reported in hello and carried by a Principal.
const (
	transportSocket = "socket"
	transportHTTP   = "http"
)

// fillLimits replaces any zero field of in with the matching default, so a
// caller can override a single limit without restating the rest.
func fillLimits(in, d hostapi.Limits) hostapi.Limits {
	if in.MaxFrameBytes <= 0 {
		in.MaxFrameBytes = d.MaxFrameBytes
	}
	if in.MaxReplayEvents <= 0 {
		in.MaxReplayEvents = d.MaxReplayEvents
	}
	if in.MaxReplayBytes <= 0 {
		in.MaxReplayBytes = d.MaxReplayBytes
	}
	if in.MaxSubscriberEvents <= 0 {
		in.MaxSubscriberEvents = d.MaxSubscriberEvents
	}
	if in.MaxSubscriberBytes <= 0 {
		in.MaxSubscriberBytes = d.MaxSubscriberBytes
	}
	if in.MaxHistoryPageBytes <= 0 {
		in.MaxHistoryPageBytes = d.MaxHistoryPageBytes
	}
	if in.MaxInlineImageBytes <= 0 {
		in.MaxInlineImageBytes = d.MaxInlineImageBytes
	}
	if in.MaxInlineImages <= 0 {
		in.MaxInlineImages = d.MaxInlineImages
	}
	if in.MaxHistorySnapshots <= 0 {
		in.MaxHistorySnapshots = d.MaxHistorySnapshots
	}
	if in.MaxDetailsBytes <= 0 {
		in.MaxDetailsBytes = d.MaxDetailsBytes
	}
	if in.PermissionTimeoutMs <= 0 {
		in.PermissionTimeoutMs = d.PermissionTimeoutMs
	}
	if in.AskTimeoutMs <= 0 {
		in.AskTimeoutMs = d.AskTimeoutMs
	}
	if in.Batch <= 0 {
		in.Batch = d.Batch
	}
	if in.LeaseTTLMs <= 0 {
		in.LeaseTTLMs = d.LeaseTTLMs
	}
	if in.SessionIdleTTLMs <= 0 {
		in.SessionIdleTTLMs = d.SessionIdleTTLMs
	}
	if in.SubTTLMs <= 0 {
		in.SubTTLMs = d.SubTTLMs
	}
	return in
}

// leaseTTL is the sliding lease TTL the manager enforces.
func (c Config) leaseTTL() time.Duration {
	return time.Duration(c.Limits.LeaseTTLMs) * time.Millisecond
}

// idleTTL is the ownerless idle TTL (§6.1).
func (c Config) idleTTL() time.Duration {
	return time.Duration(c.Limits.SessionIdleTTLMs) * time.Millisecond
}

// subTTL is the subscription first-open window (§4.7/§5.2).
func (c Config) subTTL() time.Duration {
	return time.Duration(c.Limits.SubTTLMs) * time.Millisecond
}

// alignTimeoutLimits keeps the advertised hello.limits permission/ask timeouts
// and the values every session's Spec receives in one place (§4.7): the wire
// timeouts are the effective per-session ones, not an independent default. A
// configured Config.PermissionTimeout/AskTimeout wins (a negative "no timeout"
// is advertised as 0, the §4.7 wire form); an explicit Limits value with no
// Config timeout becomes the Spec timeout so the handshake and the session agree
// from both directions. explicitLimits is the caller's Limits before the default
// fill, which is how an explicit value is told apart from the defaults.
func (c Config) alignTimeoutLimits(explicitLimits hostapi.Limits) Config {
	if c.PermissionTimeout != 0 {
		c.Limits.PermissionTimeoutMs = c.permissionTimeoutMs()
	} else if explicitLimits.PermissionTimeoutMs > 0 {
		c.PermissionTimeout = time.Duration(c.Limits.PermissionTimeoutMs) * time.Millisecond
	}
	if c.AskTimeout != 0 {
		c.Limits.AskTimeoutMs = c.askTimeoutMs()
	} else if explicitLimits.AskTimeoutMs > 0 {
		c.AskTimeout = time.Duration(c.Limits.AskTimeoutMs) * time.Millisecond
	}
	return c
}

// permissionTimeoutMs is the effective permission timeout advertised in hello:
// a negative Spec value becomes 0 ("no timeout"), zero becomes the default.
func (c Config) permissionTimeoutMs() int {
	return timeoutMs(c.PermissionTimeout, hostapi.DefaultPermissionTimeoutMs)
}

// askTimeoutMs is the effective ask timeout advertised in hello.
func (c Config) askTimeoutMs() int {
	return timeoutMs(c.AskTimeout, hostapi.DefaultAskTimeoutMs)
}

// timeoutMs resolves a Spec timeout into the wire millisecond form (§4.7): a
// negative value means "no timeout" and is reported as 0, zero uses the
// protocol default.
func timeoutMs(d time.Duration, defMs int) int {
	switch {
	case d < 0:
		return 0
	case d == 0:
		return defMs
	default:
		ms := int(d / time.Millisecond)
		if ms <= 0 {
			return 1
		}
		return ms
	}
}

// Clock is the manager's time source. Tests inject a fake so lease expiry, idle
// reclamation, debounce windows and TTLs are deterministic.
type Clock interface {
	Now() time.Time
	// AfterFunc runs fn after d at the earliest. The returned Timer can be
	// stopped or re-armed.
	AfterFunc(d time.Duration, fn func()) Timer
}

// Timer is the handle AfterFunc returns.
type Timer interface {
	Stop() bool
	Reset(d time.Duration) bool
}

// systemClock is the wall clock.
type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now() }
func (systemClock) AfterFunc(d time.Duration, fn func()) Timer {
	return time.AfterFunc(d, fn)
}
