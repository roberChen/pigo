package agenthost

import (
	"context"

	"github.com/roberChen/pigo/internal/agentcore"
)

// This file defines the reverse request face (spec-tui-host-split §4.5): the one
// way the host asks the operator something while a run is in flight. Today the
// only caller is the question tool, so the face has a single method rather than
// a general "notify/confirm" surface.
//
// The front-end implements Prompter; the host holds it for the lifetime of the
// instance and never exposes it back (there is no Host.Prompter method). In the
// TUI the implementation hands each request to the Bubble Tea loop as an AskMsg
// over a shared channel; the UI has a single ask slot, so a second request waits
// its turn in the channel. The channel is never closed — the front-end owns it
// and the garbage collector reclaims it.

// AskMsg is one ask request as it crosses to the front-end's message loop. Reply
// is buffered with capacity 1, so the responder never blocks on the send even if
// the asker has already given up on the context.
type AskMsg struct {
	Req   agentcore.AskRequest
	Reply chan agentcore.AskResponse
}

// Prompter asks the operator one batch of questions and returns their answers.
// A non-nil error means the batch could not be answered: the context was
// canceled, the run ended, or no interactive surface was available. The host
// turns that into the tool's error result rather than blocking.
type Prompter interface {
	Ask(ctx context.Context, req agentcore.AskRequest) (agentcore.AskResponse, error)
}
