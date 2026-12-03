// This file implements the sub-agent progress digest: the metadata-only view of
// a child run's message chain that rides on SubAgentProgressEvent.Blocks.
//
// A sub-agent runs in another goroutine (or another process) whose events only
// the dispatching path sees. The parent still wants to show what the child is
// doing - one row per user prompt, thinking block, text block, tool call, tool
// result and compaction - without holding the child's message bodies, arguments
// or tool output in memory. The digest is exactly that: it observes the child's
// AgentEvents and keeps, per content block, only {Seq, Kind, ToolCallID,
// ToolName, Tokens, Done} plus the context-token accounting, so a status panel
// can render a live outline and a context meter from the same snapshot.
//
// Token accounting follows the parent context meter (compaction's heuristic):
// provider Usage when a turn reports it, plus estimates for whatever follows.
// The value is a context size, not a billing figure or cumulative output count.
//
// Both dispatch paths (a synchronous task call and a background job) feed the
// same API: the wiring creates one digest per child run, calls observe for every
// child event and snapshot whenever it emits a SubAgentProgressEvent.
package runtime

import (
	"sync"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/compaction"
)

// metaTokens estimates one content block's footprint with compaction's shared
// heuristic, so a block's cost cannot drift from the context meter.
func metaTokens(c agentcore.Content) int {
	return compaction.EstimateContentTokens(c)
}

// metaBlock describes one assistant content block as a metadata block. A text
// block is tagged "text", a reasoning block "thinking", a tool call "tool_call"
// (carrying the call id and tool name so a renderer can match the later result),
// an image "image". Seq and Done are filled in by the digest.
func metaBlock(c agentcore.Content) agentcore.SubAgentBlock {
	b := agentcore.SubAgentBlock{Tokens: metaTokens(c)}
	switch c := c.(type) {
	case agentcore.TextContent:
		b.Kind = agentcore.SubAgentBlockText
	case agentcore.ThinkingContent:
		b.Kind = agentcore.SubAgentBlockThinking
	case agentcore.ToolCallContent:
		b.Kind = agentcore.SubAgentBlockToolCall
		b.ToolCallID = c.ID
		b.ToolName = c.Name
	case agentcore.ImageContent:
		b.Kind = agentcore.SubAgentBlockImage
	}
	return b
}

// subAgentDigest accumulates the metadata-only outline of one child run. It
// keeps no message text, thinking, tool arguments or tool output: only the block
// descriptors and three token counters.
//
// Mutation happens on whoever drains the child's events (the child loop's event
// hook for progress), and a status reader may meanwhile take a snapshot from
// another goroutine, so every entry point locks mu. The mutex is the same
// pattern the run telemetry accumulator uses for the parallel tool-batch
// goroutines.
type subAgentDigest struct {
	mu     sync.Mutex
	blocks []agentcore.SubAgentBlock
	// seq is the last Seq handed out; Seq is global across the whole chain so a
	// consumer can key a block by it instead of by position.
	seq int

	// usage is the provider-reported context size of the last landed turn (0
	// until a turn reports one). trailing estimates the landed messages after
	// that turn; pending estimates the assistant message currently streaming.
	// The reported context size is usage + trailing + pending.
	usage    int
	trailing int
	pending  int

	// Streaming state of the assistant message being received: active marks an
	// open message, activeBase is the index in blocks of its first content
	// block, activeLen how many of its blocks are already placed. A streaming
	// partial upserts them in place so its blocks keep their Seq.
	active     bool
	activeBase int
	activeLen  int

	// toolResults indexes the tool-result block by call id. A producer may emit
	// ToolExecutionEndEvent more than once for one call (the fallback path
	// re-announces a repaired result), and a second block would double-count.
	toolResults map[string]int

	// landed marks that the last assistant message has ended. A repeated start or
	// update before the next turn opens would otherwise append a duplicate region.
	landed bool
}

// newSubAgentDigest builds the digest for a child run about to start with prior
// (a continued session's transcript, nil for a fresh run) followed by prompt as
// its opening user turn. The block chain mirrors that message list in message and
// content order, and the token accounting is the same context estimate the parent
// uses for its own meter (compaction.EstimateContextTokens: provider usage of the
// last assistant turn plus estimates for what follows).
func newSubAgentDigest(prior agentcore.MessageList, prompt string) *subAgentDigest {
	d := &subAgentDigest{}
	msgs := make(agentcore.MessageList, 0, len(prior)+1)
	msgs = append(msgs, prior...)
	msgs = append(msgs, agentcore.UserMessage{
		RoleField: agentcore.RoleUser,
		Content:   agentcore.ContentList{agentcore.NewTextContent(prompt)},
	})
	for _, m := range msgs {
		d.appendMessage(m)
	}
	est := compaction.EstimateContextTokens(msgs)
	d.usage = est.UsageTokens
	d.trailing = est.TrailingTokens
	return d
}

// appendBlock places one metadata block at the end of the chain, stamping the
// next global Seq. It returns the block's index.
func (d *subAgentDigest) appendBlock(b agentcore.SubAgentBlock) int {
	d.seq++
	b.Seq = d.seq
	d.blocks = append(d.blocks, b)
	return len(d.blocks) - 1
}

// toolResultBlock describes one tool result as a single metadata block: the call
// it answers plus the token cost of its content. The content itself is dropped.
func toolResultBlock(tr agentcore.ToolResultMessage) agentcore.SubAgentBlock {
	return agentcore.SubAgentBlock{
		Kind:       agentcore.SubAgentBlockToolResult,
		ToolCallID: tr.ToolCallID,
		ToolName:   tr.ToolName,
		Tokens:     compaction.EstimateTokens(tr),
		Done:       true,
	}
}

// appendMessage appends the metadata blocks of one already-settled message, in
// message and content order: a user text block per text (tagged "user" so a
// renderer can tell the prompt turn from model output) and one per image, one
// block per assistant content block, a single block per tool result, and a single
// block per compaction checkpoint. It deliberately does not touch the token
// counters: the initial context derives them from EstimateContextTokens and the
// streaming path from the observed events, so accounting stays in one place.
func (d *subAgentDigest) appendMessage(m agentcore.Message) {
	switch msg := m.(type) {
	case agentcore.UserMessage:
		for _, c := range msg.Content {
			b := metaBlock(c)
			if b.Kind == agentcore.SubAgentBlockText {
				b.Kind = agentcore.SubAgentBlockUser
			}
			b.Done = true
			d.appendBlock(b)
		}
	case agentcore.AssistantMessage:
		for _, c := range msg.Content {
			b := metaBlock(c)
			b.Done = true
			d.appendBlock(b)
		}
	case agentcore.ToolResultMessage:
		d.appendBlock(toolResultBlock(msg))
	case agentcore.CompactionMessage:
		d.appendBlock(agentcore.SubAgentBlock{
			Kind:   agentcore.SubAgentBlockCompaction,
			Tokens: compaction.EstimateTokens(msg),
			Done:   true,
		})
	}
}

// beginAssistant opens a streaming assistant message region at the end of the
// chain. It is a no-op while a message is already open, so a start event followed
// by many update events describes one region.
func (d *subAgentDigest) beginAssistant() {
	if d.active {
		return
	}
	d.active = true
	d.activeBase = len(d.blocks)
	d.activeLen = 0
}

// streamAssistant upserts the blocks of the in-flight assistant message: content
// index i maps to the i-th block of the active region, so a growing partial
// updates the blocks it already has (keeping their Seq, and with it the reader's
// scroll position and identity) instead of appending duplicates. pending then
// carries the partial's whole estimated cost, which replaces the previous value
// rather than accumulating: the partial is the message, not a delta.
func (d *subAgentDigest) streamAssistant(a agentcore.AssistantMessage) {
	// A repeated event for the message that already landed (transport replay or a
	// retried partial) is not a new streaming region: opening one would duplicate
	// every block. A turn_start clears landed and re-enables streaming.
	if !d.active && d.landed {
		return
	}
	d.beginAssistant()
	for i, c := range a.Content {
		b := metaBlock(c)
		if idx := d.activeBase + i; i < d.activeLen && idx < len(d.blocks) {
			b.Seq = d.blocks[idx].Seq
			d.blocks[idx] = b
			continue
		}
		d.appendBlock(b)
		d.activeLen = i + 1
	}
	d.pending = compaction.EstimateTokens(a)
}

// endAssistant lands the finished assistant message: every block of the active
// region becomes Done and streaming stops. The token accounting then prefers the
// authoritative provider usage of this turn - a completed response reports the
// real context size, so everything estimated before it is dropped - and falls
// back to appending the final message's estimate when the turn has no usable
// usage (an error/aborted response, or a provider that reports none).
func (d *subAgentDigest) endAssistant(a agentcore.AssistantMessage) {
	if !d.active && d.landed {
		return
	}
	d.streamAssistant(a)
	for i := d.activeBase; i < len(d.blocks); i++ {
		d.blocks[i].Done = true
	}
	d.active = false
	d.activeLen = 0
	d.pending = 0
	d.landed = true
	if u, ok := digestUsage(a); ok {
		d.usage = u.InputTokens + u.OutputTokens
		d.trailing = 0
		return
	}
	d.trailing += compaction.EstimateTokens(a)
}

// digestUsage returns the usage block of an assistant message when it is
// authoritative for the context size. An aborted or failed response measured a
// request the model never answered normally, and a zero block measures nothing;
// both are rejected exactly as compaction's context estimate rejects them.
func digestUsage(a agentcore.AssistantMessage) (agentcore.Usage, bool) {
	if a.Usage == nil {
		return agentcore.Usage{}, false
	}
	if a.StopReason == agentcore.StopReasonAborted || a.StopReason == agentcore.StopReasonError {
		return agentcore.Usage{}, false
	}
	if a.Usage.InputTokens+a.Usage.OutputTokens <= 0 {
		return agentcore.Usage{}, false
	}
	return *a.Usage, true
}

// observe folds one child event into the digest. Events that carry no outline or
// accounting signal (turn boundaries, tool starts, activity, telemetry) are
// ignored; activity is the parent's business, not the digest's.
func (d *subAgentDigest) observe(ev agentcore.AgentEvent) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	switch e := ev.(type) {
	case agentcore.TurnStartEvent:
		// A new turn may legitimately send a message that looks like the last one.
		d.landed = false
	case agentcore.MessageStartEvent:
		// A message that starts with content already (some providers send an
		// initial block in the start event) is placed at once; pending keeps
		// counting it as in flight until it ends.
		if a, ok := e.Message.(agentcore.AssistantMessage); ok {
			d.streamAssistant(a)
		}
	case agentcore.MessageUpdateEvent:
		if a, ok := e.Message.(agentcore.AssistantMessage); ok {
			d.streamAssistant(a)
		}
	case agentcore.MessageEndEvent:
		switch m := e.Message.(type) {
		case agentcore.AssistantMessage:
			d.endAssistant(m)
		case agentcore.ToolResultMessage:
			// A tool result reaches the outline through its
			// ToolExecutionEndEvent, which is the event that carries the result
			// payload; ignoring it here keeps a producer that emits both from
			// double-counting it.
		case agentcore.UserMessage, agentcore.CompactionMessage:
			// A producer may report a settled user or checkpoint message directly.
			// These have no other event, so they are recorded here, in order.
			d.appendMessage(m)
			d.trailing += compaction.EstimateTokens(m)
		}
	case agentcore.ToolExecutionEndEvent:
		tr := agentcore.ToolResultMessage{
			RoleField:  agentcore.RoleToolResult,
			ToolCallID: e.ToolCallID,
			ToolName:   e.ToolName,
			Content:    e.Result.Content,
			IsError:    e.IsError,
		}
		cost := compaction.EstimateTokens(tr)
		if d.toolResults == nil {
			d.toolResults = make(map[string]int)
		}
		if idx, seen := d.toolResults[e.ToolCallID]; seen {
			// The same call settled again: replace its block and adjust the
			// estimate by the difference instead of appending a duplicate.
			d.trailing += cost - d.blocks[idx].Tokens
			d.blocks[idx] = toolResultBlock(tr)
			return
		}
		d.toolResults[e.ToolCallID] = d.appendBlock(toolResultBlock(tr))
		// A tool result is a real message the next request carries, so it is
		// part of the estimated context, never of the provider usage (which was
		// measured before the tool ran).
		d.trailing += cost
	case agentcore.CompactionEvent:
		if e.ErrorMessage != "" || e.TokensAfter <= 0 {
			// A failed or no-op compaction left the context as it was: nothing to
			// record, and re-reporting the unchanged size would look like progress.
			return
		}
		// Compaction reports the context it left behind, which is authoritative
		// for every block counted before it - exactly like a turn's usage block.
		d.usage = e.TokensAfter
		d.trailing = 0
		d.pending = 0
		d.appendBlock(agentcore.SubAgentBlock{
			Kind:   agentcore.SubAgentBlockCompaction,
			Tokens: compaction.EstimateTokens(agentcore.CompactionMessage{Summary: e.Summary}),
			Done:   true,
		})
	}
}

// snapshot returns the current context-token size and a copy of the block chain.
// The copy is deep for the digest's purposes: SubAgentBlock holds only values, so
// no caller can mutate the digest through the returned slice.
func (d *subAgentDigest) snapshot() (int, []agentcore.SubAgentBlock) {
	if d == nil {
		return 0, nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	blocks := make([]agentcore.SubAgentBlock, len(d.blocks))
	copy(blocks, d.blocks)
	return d.usage + d.trailing + d.pending, blocks
}
