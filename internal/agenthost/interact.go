package agenthost

import (
	"context"
	"sync"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
)

// This file defines the front-end side of the tool-interaction surface
// (spec-tui-host-split §4.9): the types Host.AttachTool returns and the broker
// behind them.
//
// Host moves the shape and nothing else. It never reads ToolView.Kind and never
// validates ToolView.Data — only the front-end dispatches on Kind, and when it
// does not recognise one it must render ToolView.Text. That is the whole meaning
// of "the framework does not care what the tool does".

// ToolViewFrame is one view frame a front-end reads from a tool attachment. Seq
// is assigned by the host and is strictly increasing, so a conflating slot that
// overwrote an earlier frame is still detectable.
type ToolViewFrame struct {
	Seq  uint64
	View agentcore.ToolView
}

// ToolAttachment is a front-end's handle on one live tool call.
//
// Views is a conflating stream: capacity one, newest frame wins, and it is
// closed when the call ends or the front-end detaches — the close is the
// end-of-life signal. Send delivers one input to the tool (it fails with
// ErrDetached once the attachment is gone). Detach detaches this front-end; it
// is idempotent.
//
// The attachment lives in agenthost, not agentcore: it is the front-end's end of
// the channel, while agentcore owns the tool's end (ToolSession).
type ToolAttachment struct {
	Views  <-chan ToolViewFrame
	Send   func(agentcore.ToolInput) error
	Detach func()
}

// Compile-time proof of the two halves the broker implements: the tool's end is
// agentcore's ToolSession, the executor's end is its ToolCallAttachment. Neither
// interface knows these types exist.
var (
	_ agentcore.ToolSession        = (*attachment)(nil)
	_ agentcore.ToolCallAttachment = (*toolCallAttachment)(nil)
)

// attachment is the host's record of one live tool call and the tool's end of
// the channel. It implements agentcore.ToolSession, so the tool never learns
// which type it is talking to; the front-end reaches the same value through
// ToolAttachment (Views / Send / Detach).
//
// Every mutable field below is guarded by h.attachmentMu — the same one mutex
// that guards the registration table, because looking a slot up and retiring it
// must not race. Lock order is stateMu → attachmentMu, and nothing holding
// attachmentMu ever takes stateMu. The only channel operations performed while
// holding it are non-blocking (drawing the stale frame, offering the new one,
// and the two closes); anything that can block happens outside the lock.
type attachment struct {
	h          *agentHost
	callID     string
	views      chan ToolViewFrame // capacity 1: the conflating slot
	detachedCh chan struct{}      // Detached(): closed by shutdown
	attachCh   chan struct{}      // closed once, by the first AttachTool
	inputs     []agentcore.ToolInput
	inputWake  chan struct{} // closed and replaced on every enqueue
	seq        uint64
	attached   bool
	ended      bool
	detached   bool
	once       sync.Once
}

// Attached reports whether a front-end is attached to this call right now. A
// detached or ended attachment is never attached, even though `attached` stays
// set: the front-end did attach once, and re-attaching the same call is refused.
func (a *attachment) Attached() bool {
	a.h.attachmentMu.Lock()
	defer a.h.attachmentMu.Unlock()
	return a.attached && !a.detached && !a.ended
}

// Send publishes one view into the conflating slot. It has no error path and
// never blocks: a front-end that is slow, absent, or gone simply means the slot
// holds nothing newer. It writes whether or not anything is attached — a frame
// produced before the front-end attaches is exactly what the front-end reads the
// moment it does, so there is one write path and no "drop or buffer" choice.
func (a *attachment) Send(v agentcore.ToolView) {
	a.h.attachmentMu.Lock()
	defer a.h.attachmentMu.Unlock()
	if a.detached {
		// The slot is closed; a no-op send is the contract (Send cannot report
		// anything), and writing would panic.
		return
	}
	// Draw the unread frame first, then offer the new one: with a capacity of
	// one, offering onto a full channel would fail and leave the *oldest* frame,
	// which is the opposite of "newest wins". Both steps are non-blocking, so
	// doing them under the lock is safe.
	select {
	case <-a.views:
	default:
	}
	a.seq++
	select {
	case a.views <- ToolViewFrame{Seq: a.seq, View: v}:
	default:
	}
}

// Recv returns the next input from the front-end. Input is an unbounded FIFO,
// so nothing is dropped; the wait is for "input available / detached / ctx
// ended". The wakeup is a close-and-replace broadcast rather than a condition
// variable because a condition variable cannot be selected on together with ctx.
//
// Detach wins over ctx: a shutdown that trips both only has to be handled once
// by the tool. Every wakeup re-checks the queue under the lock — without that,
// a second wait would miss the input that woke it.
func (a *attachment) Recv(ctx context.Context) (agentcore.ToolInput, error) {
	for {
		a.h.attachmentMu.Lock()
		if !a.attached || a.detached || a.ended {
			a.h.attachmentMu.Unlock()
			return agentcore.ToolInput{}, agentcore.ErrDetached
		}
		if len(a.inputs) > 0 {
			v := a.inputs[0]
			a.inputs = a.inputs[1:]
			a.h.attachmentMu.Unlock()
			return v, nil
		}
		wake, det := a.inputWake, a.detachedCh
		a.h.attachmentMu.Unlock()

		select {
		case <-wake:
			continue
		case <-det:
			return agentcore.ToolInput{}, agentcore.ErrDetached
		case <-ctx.Done():
			a.h.attachmentMu.Lock()
			gone := a.detached || a.ended || !a.attached
			a.h.attachmentMu.Unlock()
			if gone {
				return agentcore.ToolInput{}, agentcore.ErrDetached
			}
			return agentcore.ToolInput{}, ctx.Err()
		}
	}
}

// Detached is closed when the attachment is torn down (the front-end detaches,
// the call ends, or the host closes).
func (a *attachment) Detached() <-chan struct{} { return a.detachedCh }

// WaitAttached waits up to d for a front-end to attach and reports whether one
// is attached. Execute starts before any front-end can attach, so a bare
// Attached() check would almost always conclude "nobody is interested".
//
// The rules are fixed so there is one answer to "read Attached() one last
// time?": read it on entry and return true at once when set (d <= 0 included);
// otherwise wait on the attach signal, detach, ctx and a timer; only the attach
// and timer branches re-read Attached() and return it (a timer and an attach
// that fire together count as success); detach and ctx always answer false.
func (a *attachment) WaitAttached(ctx context.Context, d time.Duration) bool {
	if a.Attached() {
		return true
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-a.attachCh:
		return a.Attached()
	case <-timer.C:
		return a.Attached()
	case <-a.detachedCh:
		return false
	case <-ctx.Done():
		return false
	}
}

// sendInput is the front-end's Send: it enqueues one input for the tool. It
// fails with ErrDetached unless a front-end is attached to a live call, because
// "send to a call nobody is attached to" has no meaning: unlike a view, input
// has a consumer that must be there to read it.
func (a *attachment) sendInput(v agentcore.ToolInput) error {
	a.h.attachmentMu.Lock()
	defer a.h.attachmentMu.Unlock()
	if !a.attached || a.detached || a.ended {
		return ErrDetached
	}
	a.inputs = append(a.inputs, v)
	// Broadcast: close the current waker and install a fresh one, so every Recv
	// waiting on the old channel wakes and re-checks the queue.
	close(a.inputWake)
	a.inputWake = make(chan struct{})
	return nil
}

// shutdown closes the attachment: the slot and the detach signal are closed
// exactly once, whichever of Detach / End / Close gets there first.
//
// once.Do wraps the whole state transition and both closes, not just a flag: a
// concurrent caller returning from Do must be able to rely on the channels
// already being closed. Do blocks later callers until the first returns.
func (a *attachment) shutdown() {
	a.once.Do(func() {
		a.h.attachmentMu.Lock()
		a.detached = true
		close(a.views)
		close(a.detachedCh)
		a.h.attachmentMu.Unlock()
	})
}

// toolCallAttachment is the executor-side handle on one attachment: the port
// agentcore.ToolCallAttachment describes. It carries the session holder because
// "has the tool claimed its session?" is only observable here — the host keeps
// the same holder pointer, and the bridge reads Claimed() from it rather than
// looking the session up again. The holder is marked by the tool-side session's
// first Send, not by ToolSessionFromContext: a tool that only probes for a
// session and then degrades must still have its partials bridged.
type toolCallAttachment struct {
	att    *attachment
	holder *agentcore.ToolSessionHolder
}

// Wrap installs the session into the run context the tool can send through. A
// lookup through ToolSessionFromContext does not claim the holder; only the
// tool-side session's first Send does.
func (t *toolCallAttachment) Wrap(ctx context.Context) context.Context {
	return agentcore.WithToolSession(ctx, t.holder)
}

// OnUpdate bridges a partial tool result into the conflating slot as plain text
// (Kind ""), so a tool that never touches the session still gets a live view.
// A tool that claimed its session sends its own frames, and bridging those too
// would write every frame twice.
func (t *toolCallAttachment) OnUpdate(partial agentcore.AgentToolResult) {
	if t.holder.Claimed() {
		return
	}
	t.att.Send(agentcore.ToolView{Kind: "", Text: agentcore.ContentToText(partial.Content)})
}

// End unregisters the call and shuts the attachment down. It is idempotent and
// runs before the tool-end event, so a front-end that sees the end event can
// rely on Views being closed already and on AttachTool answering ErrNoSuchCall.
func (t *toolCallAttachment) End() {
	h := t.att.h
	h.stateMu.Lock()
	h.attachmentMu.Lock()
	if h.attachments[t.att.callID] == t.att {
		delete(h.attachments, t.att.callID)
	}
	t.att.ended = true
	h.attachmentMu.Unlock()
	h.stateMu.Unlock()
	// shutdown takes attachmentMu itself, so it must run off-lock.
	t.att.shutdown()
}

// newToolCallAttachment registers one attachment for call and returns the
// executor's handle on it. It is tool-agnostic by construction: call is only a
// key (call.ID), and nothing here reads the tool's name.
//
// A closing host answers a literal nil — never a typed nil pointer, because the
// executor tests `att != nil` and a typed nil would pass that test and panic on
// the first Wrap. Registration re-checks closing under stateMu → attachmentMu,
// the same order AttachTool uses, so an attachment can never be registered
// after the finalizer swept the table.
func (h *agentHost) newToolCallAttachment(call agentcore.AgentToolCall) agentcore.ToolCallAttachment {
	a := &attachment{
		h:          h,
		callID:     call.ID,
		views:      make(chan ToolViewFrame, 1),
		detachedCh: make(chan struct{}),
		attachCh:   make(chan struct{}),
		inputWake:  make(chan struct{}),
	}
	holder := agentcore.NewToolSessionHolder(a)

	h.stateMu.Lock()
	h.attachmentMu.Lock()
	if h.closing {
		h.attachmentMu.Unlock()
		h.stateMu.Unlock()
		return nil
	}
	if h.attachments == nil {
		h.attachments = make(map[string]*attachment)
	}
	// Call ids are unique per run. If a caller repeats one while the old call is
	// still live, keep the live attachment and decline the duplicate: retiring it
	// would tear down a panel and a tool session that are still running. An entry
	// that is already ended (should not linger, but be defensive) is replaced.
	if prev := h.attachments[call.ID]; prev != nil && !prev.ended {
		h.attachmentMu.Unlock()
		h.stateMu.Unlock()
		return nil
	}
	h.attachments[call.ID] = a
	h.attachmentMu.Unlock()
	h.stateMu.Unlock()

	return &toolCallAttachment{att: a, holder: holder}
}

// detachAllAttachments is step 2 of the close protocol (spec §4.6): it takes the
// whole table out under attachmentMu and shuts every attachment down outside the
// lock (shutdown takes the lock itself). It runs before the cancellation because
// the channel close is the shortest way to wake a tool parked in Recv — it works
// even when the tool's context is not reachable from run.cancel.
func (h *agentHost) detachAllAttachments() {
	h.attachmentMu.Lock()
	stale := make([]*attachment, 0, len(h.attachments))
	for id, a := range h.attachments {
		delete(h.attachments, id)
		a.ended = true
		stale = append(stale, a)
	}
	h.attachmentMu.Unlock()
	for _, a := range stale {
		a.shutdown()
	}
}
