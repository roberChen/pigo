package agenthost

import "github.com/roberChen/pigo/internal/agentcore"

// This file defines the front-end side of the tool-interaction surface
// (spec-tui-host-split §4.9): the types Host.AttachTool returns. Only the types
// live here in this phase; the broker that implements them is a later stage.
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
