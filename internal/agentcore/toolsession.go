package agentcore

import (
	"context"
	"errors"
	"sync/atomic"
	"time"
)

// This file defines the tool-side half of the tool-interaction surface
// (spec-tui-host-split §4.9): a per-tool-call duplex channel that lets an
// interactive tool stream a view to whatever front-end is attached and receive
// opaque input back, without either side knowing which concrete tool it is
// talking to.
//
// The seam travels on the run context exactly like the progress emitter
// (progress_ctx.go) and the asker (ask.go), so AgentTool.Execute keeps its
// signature and the tool layer stays independent of any host or front-end.
// Host knows only the {Kind, Text, Data} / {Kind, Data} shape: it never reads
// Kind and never validates Data; only the front-end dispatches on Kind, and it
// must fall back to ToolView.Text when it does not recognise a kind.
//
// Both ToolSession and ToolCallAttachment are interfaces here on purpose. Only
// the host implements them (internal/agenthost), and neither the host nor the
// front-end may be imported from this package — agenttool cannot import
// agenthost without creating a cycle, which is why the wiring port lives beside
// the tool types.

// ToolView is the tool-provided half of one frame: what the tool wants shown.
type ToolView struct {
	// Kind is the view type name the tool invented (for example "terminal").
	// The host never interprets it; the front-end dispatches on it.
	Kind string
	// Text is the plain-text fallback and must always be usable: with no
	// front-end attached, or for a Kind the front-end does not know, the
	// front-end renders only this.
	Text string
	// Data is the Kind-specific payload. It must be JSON-serializable (a
	// []byte is encoded as base64) so a view can be logged or sent across a
	// process boundary later; it is deliberately untyped here.
	Data any
	// Focus asks the front-end to give this view the keyboard (a terminal or a
	// prompt rendered inside the tool). The "input" Kind implies Focus; a plain
	// progress view leaves it false so the front-end never steals typing from the
	// composer just because a tool happened to publish a frame.
	Focus bool
}

// ToolInput is the front-end half of one frame: one opaque input event. Kind is
// agreed between the tool and the front-end ("key", "resize", "answer", …); for
// "key" Data carries the raw bytes. Host never reads either field.
type ToolInput struct {
	Kind string
	Data any
}

// ToolSession is the tool-facing end of one tool call's interaction channel. It
// is obtained from the run context with ToolSessionFromContext, and the caller
// must treat a false result from that lookup as the normal path, not an error:
// a headless run, a legacy driver, or a closing host registers no session at
// all.
type ToolSession interface {
	// Attached reports whether a front-end is attached right now.
	Attached() bool

	// Send publishes one view to the conflating slot. It has no return value
	// on purpose: it never fails and never blocks. It always writes the slot,
	// whether or not anything is attached, so a frame the tool produces before
	// the front-end attaches is still readable the moment it does.
	Send(v ToolView)

	// Recv returns the next input. Input is an unbounded FIFO — nothing is
	// dropped, because a lost keystroke is data corruption. Recv blocks until
	// input is available, the session detaches, or ctx ends. Error priority is
	// fixed: detach/end yields ErrDetached before ctx.Err(), so a shutdown that
	// trips both only has to be handled once by the tool.
	Recv(ctx context.Context) (ToolInput, error)

	// Detached is closed when the front-end detaches. It is idempotent: closed
	// at most once.
	Detached() <-chan struct{}

	// WaitAttached waits up to d for a front-end to attach and reports whether
	// one is attached. It exists because Execute starts before any front-end
	// can attach, so a bare Attached() check would almost always wrongly
	// conclude "nobody is interested". Its rules are fixed so the "read
	// Attached() one last time?" question has one answer: read Attached() on
	// entry and return true immediately when set (d <= 0 included); otherwise
	// select on the attach signal, Detached(), ctx.Done() and a timer; only the
	// attach-signal and timer branches re-read Attached() and return it (a
	// timer and an attach that fire together count as success); the Detached()
	// and ctx.Done() branches always return false.
	WaitAttached(ctx context.Context, d time.Duration) bool
}

// ToolCallAttachment is the port between the tool executor and the host: the
// executor asks the host for one of these per tool call, and only ever holds
// the interface. The single implementation lives in the host's tool-interaction
// broker.
type ToolCallAttachment interface {
	// Wrap returns a context carrying the ToolSession for the tool to claim.
	Wrap(ctx context.Context) context.Context
	// OnUpdate bridges a partial tool result, judging internally whether the
	// tool already claimed the session (a claimed session means the tool has
	// sent its own frames, so the bridge is a no-op and output is never written
	// twice). partial follows ToolUpdateFunc's contract: it is the tool's
	// complete, renderable state so far, not a delta.
	OnUpdate(partial AgentToolResult)
	// End unregisters the call and shuts the attachment down. It is idempotent.
	End()
}

// ErrDetached is the authoritative sentinel for "the interaction session is
// gone". It is defined here — not in the host — because ToolSession.Recv returns
// it and a tool must be able to match it with errors.Is without importing the
// host (which would invert the dependency). The host re-exports the very same
// value as agenthost.ErrDetached.
var ErrDetached = errors.New("tool session detached")

// ToolSessionHolder carries a ToolSession through a context and records whether
// a tool claimed it. "Claimed" belongs on the holder rather than on ToolSession
// because it is an observation the host makes about the tool, cross-package,
// without the tool having to report anything.
//
// A tool claims the session by *sending through it*, not by asking for it. The
// interaction contract tells a tool to look the session up first and then
// decide whether anyone attached (WaitAttached); a lookup that claimed would
// silence the host's generic partial bridge for a tool that probed and then
// degraded, leaving a late-attaching front-end with an empty card.
type ToolSessionHolder struct {
	inner   ToolSession
	claimed atomic.Bool
}

// NewToolSessionHolder wraps s so it can be injected into a tool call's
// context. The host keeps the returned pointer and reads Claimed() later.
func NewToolSessionHolder(s ToolSession) *ToolSessionHolder {
	return &ToolSessionHolder{inner: s}
}

// Claimed reports whether a tool has already claimed the session by sending
// through it. A nil holder claims nothing.
func (h *ToolSessionHolder) Claimed() bool {
	return h != nil && h.claimed.Load()
}

// toolSessionKey is the unexported context key under which the holder travels.
type toolSessionKey struct{}

// WithToolSession returns a child context carrying h. A nil h leaves ctx
// unchanged, so a driver can install the holder unconditionally.
func WithToolSession(ctx context.Context, h *ToolSessionHolder) context.Context {
	if h == nil {
		return ctx
	}
	return context.WithValue(ctx, toolSessionKey{}, h)
}

// toolSessionClaim is the tool-facing view of a session: it delegates every
// method to the host session and marks the holder claimed on the first Send.
// The host's own bridge writes to the attachment directly, so only the tool's
// own views count as a claim.
type toolSessionClaim struct {
	ToolSession
	holder *ToolSessionHolder
}

func (s *toolSessionClaim) Send(v ToolView) {
	s.holder.claimed.Store(true)
	s.ToolSession.Send(v)
}

// ToolSessionFromContext returns the ToolSession carried by ctx without
// claiming it. A false result means no session was registered (emit == nil,
// OnToolCall == nil, or a closing host): the tool must take its non-interactive
// path rather than calling methods on a nil session. The session becomes
// claimed when the tool first calls Send on it.
func ToolSessionFromContext(ctx context.Context) (ToolSession, bool) {
	h, ok := ctx.Value(toolSessionKey{}).(*ToolSessionHolder)
	if !ok || h == nil || h.inner == nil {
		return nil, false
	}
	return &toolSessionClaim{ToolSession: h.inner, holder: h}, true
}
