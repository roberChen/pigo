// This file implements the protocol-agnostic assistant turn accumulator
// (#546): the one place every wire decoder records what a model has produced so
// far. Decoders differ only in how they parse bytes into channel updates;
// block ordering, empty-block suppression, usage, stop-reason mapping and the
// terminal AssistantMessage are decided here once, so a capability such as a
// thinking block cannot work on one protocol and silently regress on another.
//
// The contract a decoder follows:
//
//	turn := newAssistantTurn("openai", d.name)
//	turn.thinkingDelta("partial reasoning") // opens/extends the open block
//	turn.textDelta("hello")
//	call := turn.beginTool(id, name)         // opens a tool block
//	turn.toolArgs(`{"city":`)                // extends the open tool block
//	turn.stop("tool_calls")                  // protocol-specific raw reason
//	partial := turn.message()                // a mid-stream snapshot (not terminal)
//	msg := turn.doneMessage()                // the terminal AssistantMessage
//
// Blocks are kept in the order the model produced them (thinking, text and
// tool calls alike) rather than grouped by kind. That matters for Anthropic
// extended thinking, where the prior thinking block and its signature must be
// echoed back adjacent to the tool_use that follows, and where interleaved
// thinking produces thinking/text/tool_use/thinking/tool_use sequences. Grouping
// channels would silently reorder that history and get the follow-up request
// rejected. For the common single-reasoning-block stream the arrival order is
// exactly thinking → text → tool calls, which is what the TUI renders.
package provider

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
)

// Block kinds carried by a turnBlock.
const (
	turnBlockThinking = "thinking"
	turnBlockText     = "text"
	turnBlockTool     = "tool"
)

// turnBlock is one content block under construction. Only the fields for its
// kind are used; the rest stay zero.
type turnBlock struct {
	kind string

	// thinking
	thinking  strings.Builder
	signature string
	redacted  bool
	// complete/closed track explicit block completion. Anthropic sets both on
	// content_block_stop; OpenAI/Responses mark thinking complete at their
	// terminal event.
	complete bool
	closed   bool

	// text
	text strings.Builder

	// tool
	toolID   string
	toolName string
	args     strings.Builder
}

// assistantTurn is the shared accumulator every decoder writes into. It is not
// safe for concurrent use — a decoder is driven from one goroutine.
type assistantTurn struct {
	// api and provider tag the produced message; they are the only
	// protocol-identifying facts a caller sees.
	api      string
	provider string

	blocks []*turnBlock
	// open is the block currently receiving deltas; nil between blocks or when
	// the next delta should open a new one.
	open *turnBlock

	responseID    string
	responseModel string

	inputTokens  int
	outputTokens int

	// stopReason is a pigo StopReason once the decoder has mapped one.
	stopReason string

	// sawToolCall records a tool call regardless of protocol, so stop-reason
	// inference (tool_use) does not depend on each decoder remembering to set it.
	sawToolCall bool

	// finalized guards the one-time id assignment done by finalize.
	finalized bool

	// terminalSeen is true only after the protocol's real terminal event
	// (message_stop, finish_reason, response.completed). A clean EOF without it
	// must not mark signed reasoning as terminal-verified.
	terminalSeen bool
}

// newAssistantTurn starts an empty accumulator tagged with the wire API
// ("openai", "anthropic", "openai/resp_api", …) and the concrete provider name.
func newAssistantTurn(api, provider string) *assistantTurn {
	return &assistantTurn{api: api, provider: provider}
}

// openBlock returns the open block when it has the wanted kind, else opens a new
// one. This is what makes streaming decoders idempotent: repeating a delta on
// the same channel extends the block instead of starting a second one.
func (t *assistantTurn) openBlock(kind string) *turnBlock {
	if t.open != nil && t.open.kind == kind {
		return t.open
	}
	b := &turnBlock{kind: kind}
	t.blocks = append(t.blocks, b)
	t.open = b
	return b
}

// beginThinking opens a fresh reasoning block even if one is already open. A
// protocol that signals explicit block boundaries (Anthropic content_block_start)
// uses it so two reasoning blocks never merge.
func (t *assistantTurn) beginThinking() *turnBlock {
	b := &turnBlock{kind: turnBlockThinking}
	t.blocks = append(t.blocks, b)
	t.open = b
	return b
}

// thinkingDelta appends reasoning text to the open reasoning block.
func (t *assistantTurn) thinkingDelta(s string) {
	if s == "" {
		return
	}
	t.openBlock(turnBlockThinking).thinking.WriteString(s)
}

// thinkingDeltaLeading appends reasoning that logically precedes the answer even
// when the wire delivers it late (after the answer text has started). Chat
// Completions has no notion of reasoning-block signatures, so a stream that
// emits reasoning out of order must still render as one leading thinking block
// rather than a second one after the answer. Anthropic must NOT use this: its
// interleaved thinking deliberately alternates thinking and tool_use, and the
// block order has to be preserved verbatim for the echo requirement.
func (t *assistantTurn) thinkingDeltaLeading(s string) {
	if s == "" {
		return
	}
	// Extend the first reasoning block when one exists, so a late fragment
	// joins the model's reasoning instead of starting a second block.
	for _, b := range t.blocks {
		if b.kind == turnBlockThinking {
			b.thinking.WriteString(s)
			t.open = b
			return
		}
	}
	b := &turnBlock{kind: turnBlockThinking}
	b.thinking.WriteString(s)
	t.blocks = append([]*turnBlock{b}, t.blocks...)
	t.open = b
}

// thinkingSignature attaches a signature to the open reasoning block — the
// Anthropic extended-thinking echo requirement.
func (t *assistantTurn) thinkingSignature(sig string) {
	if sig == "" {
		return
	}
	t.openBlock(turnBlockThinking).signature += sig
}

// redactedThinking records an opaque reasoning block (Anthropic
// redacted_thinking) whose payload rides in the signature field.
func (t *assistantTurn) redactedThinking(data string) *turnBlock {
	b := t.beginThinking()
	b.redacted = true
	b.signature = data
	return b
}

// textDelta appends assistant answer text to the open text block.
func (t *assistantTurn) textDelta(s string) {
	if s == "" {
		return
	}
	t.openBlock(turnBlockText).text.WriteString(s)
}

// standaloneText appends a complete text block without merging it into an
// adjacent open text block. It is used for protocol placeholders that must stay
// isolated in the emitted content order.
func (t *assistantTurn) standaloneText(s string) *turnBlock {
	if s == "" {
		return nil
	}
	b := &turnBlock{kind: turnBlockText, closed: true}
	b.text.WriteString(s)
	t.blocks = append(t.blocks, b)
	t.open = nil
	return b
}

// beginTool opens a new tool-call block and returns it. id/name may be filled in
// later by the wire (Chat Completions sends them in the first fragment only).
func (t *assistantTurn) beginTool(id, name string) *turnBlock {
	b := &turnBlock{kind: turnBlockTool, toolID: id, toolName: name}
	t.blocks = append(t.blocks, b)
	t.open = b
	t.sawToolCall = true
	return b
}

// toolArgs appends argument fragments to the open tool call, opening a bare one
// when the wire sent arguments before the call header.
func (t *assistantTurn) toolArgs(frag string) *turnBlock {
	call := t.openBlock(turnBlockTool)
	call.args.WriteString(frag)
	return call
}

// focus makes b the block that receives subsequent deltas, so a decoder that
// knows which block an update belongs to (Anthropic routes by content-block
// index) does not depend on arrival order or on a stray endBlock having closed
// the block it wants to extend.
func (t *assistantTurn) focus(b *turnBlock) {
	if b != nil {
		t.open = b
	}
}

// endBlock closes the open block; the next delta opens a new one. It is a no-op
// when no block is open.
func (t *assistantTurn) endBlock() { t.open = nil }

// stopBlock marks a block explicitly finished (Anthropic content_block_stop).
// Thinking blocks only become complete here; signed replay requires both
// Complete and TerminalVerified.
func (t *assistantTurn) stopBlock(b *turnBlock) {
	if b == nil {
		return
	}
	b.closed = true
	if b.kind == turnBlockThinking {
		b.complete = true
	}
	if t.open == b {
		t.open = nil
	}
}

// markTerminal records the protocol's real terminal event. Protocols without a
// content_block_stop (OpenAI Chat, Responses) complete their thinking blocks at
// the terminal; Anthropic passes completeThinking=false and relies on
// content_block_stop.
func (t *assistantTurn) markTerminal(completeThinking bool) {
	t.terminalSeen = true
	if completeThinking {
		for _, b := range t.blocks {
			if b.kind == turnBlockThinking {
				b.complete = true
				b.closed = true
			}
		}
	}
}

// eofError classifies a stream that closed without a protocol terminal event.
// Unclosed blocks (when requireClosed is set, i.e. Anthropic), any tool call, or
// an empty turn are errors; a closed/complete text or thinking turn is a clean
// EOF that must be delivered with TerminalVerified=false.
func (t *assistantTurn) eofError(requireClosed bool) error {
	hasContent := false
	for _, b := range t.blocks {
		switch b.kind {
		case turnBlockThinking:
			if b.thinking.Len() > 0 || strings.TrimSpace(b.signature) != "" {
				hasContent = true
			}
			if requireClosed && !b.closed {
				return errors.New("stream ended before terminal event: incomplete thinking block")
			}
		case turnBlockText:
			if b.text.Len() > 0 {
				hasContent = true
			}
			if requireClosed && !b.closed {
				return errors.New("stream ended before terminal event: incomplete text block")
			}
		case turnBlockTool:
			return errors.New("stream ended before terminal event: unpaired tool call")
		}
	}
	if !hasContent {
		return errors.New("stream ended before terminal event: no content")
	}
	return nil
}

// usage records token usage. Zero values are ignored so a wire that omits them
// leaves the message without a Usage block rather than reporting 0/0.
func (t *assistantTurn) usage(in, out int) {
	if in != 0 {
		t.inputTokens = in
	}
	if out != 0 {
		t.outputTokens = out
	}
}

// stop records a raw protocol stop reason via the shared mapper.
func (t *assistantTurn) stop(raw string) {
	if raw == "" {
		return
	}
	t.stopReason = mapStopReason(t.api, raw)
}

// setStopReason records an already-mapped pigo StopReason.
func (t *assistantTurn) setStopReason(reason string) {
	if reason != "" {
		t.stopReason = reason
	}
}

// message materializes the accumulated turn in production order for a streamed
// snapshot. Empty thinking and text blocks are dropped so a protocol that opens
// a block and streams nothing into it does not add stray content.
//
// A snapshot is not a terminal turn: StopReason is always empty here, even when
// the wire has already reported a finish reason for the upcoming done event. It
// must never synthesize end_turn/tool_use or carry a stop reason prematurely.
// The runtime back-fills partials into the transcript while streaming; if a
// partial already looked terminal and the consumer cancelled or its emit failed,
// the cancel path would mistake the interrupted partial for a finished turn and
// persist it as a normal stage. doneMessage applies the wire's stop reason and
// the terminal defaults once the stream really ended.
func (t *assistantTurn) message() agentcore.AssistantMessage {
	return t.messageInternal(false)
}

// messageInternal materializes the accumulated turn. Signature and replay flags
// are emitted only for a terminal-verified complete thinking block; snapshots
// and clean EOF turns keep the text but drop the signature.
func (t *assistantTurn) messageInternal(terminal bool) agentcore.AssistantMessage {
	msg := agentcore.AssistantMessage{
		RoleField:     agentcore.RoleAssistant,
		API:           t.api,
		Provider:      t.provider,
		ResponseID:    t.responseID,
		ResponseModel: t.responseModel,
	}
	if t.inputTokens != 0 || t.outputTokens != 0 {
		msg.Usage = &agentcore.Usage{InputTokens: t.inputTokens, OutputTokens: t.outputTokens}
	}

	for _, b := range t.blocks {
		switch b.kind {
		case turnBlockThinking:
			verified := terminal && t.terminalSeen && b.complete
			tc := agentcore.NewThinkingContent(b.thinking.String())
			tc.Complete = b.complete
			tc.TerminalVerified = verified
			tc.SourceProvider = t.provider
			tc.Redacted = b.redacted
			if verified {
				tc.ThinkingSignature = b.signature
			}
			if b.redacted {
				tc.Thinking = ""
				msg.Content = append(msg.Content, tc)
				continue
			}
			if b.thinking.Len() == 0 {
				continue
			}
			msg.Content = append(msg.Content, tc)
		case turnBlockText:
			if b.text.Len() == 0 {
				continue
			}
			msg.Content = append(msg.Content, agentcore.NewTextContent(b.text.String()))
		case turnBlockTool:
			msg.Content = append(msg.Content, agentcore.NewToolCallContent(
				b.toolID, b.toolName, toolArguments(b.args.String())))
		}
	}

	return msg
}

// finalize gives every tool call an id a conversation can be replayed with, before
// the turn leaves the decoder.
//
// An id is structural, not cosmetic: the tool result the loop produces is keyed by
// it, the session persists both, and every later request pairs them by it. A model
// that streams a call without an id (or two calls sharing one) would therefore
// leave a history whose pairing is ambiguous or absent, and the next request would
// be rejected no matter which wire it went out on. Because the message a decoder
// emits is the thing the loop and the session store, the repair belongs here
// rather than only at the wire — the recorded turn is self-consistent by itself.
//
// Ids are assigned once, so repeated message() calls (one per streamed partial)
// stay stable. The random salt keeps two turns of one conversation — and two
// processes resuming the same session — from minting the same id.
func (t *assistantTurn) finalize() {
	if t.finalized {
		return
	}
	t.finalized = true
	salt := toolIDRandomSuffix()
	used := make(map[string]struct{}, len(t.blocks))
	for _, b := range t.blocks {
		if b.kind != turnBlockTool {
			continue
		}
		id := sanitizeToolCallID(b.toolID)
		if _, taken := used[id]; id == "" || taken {
			id = "pigo_call_" + salt + "_" + strconv.Itoa(len(used)+1)
		}
		b.toolID = id
		used[id] = struct{}{}
	}
}

// toolIDRandomSuffix returns a short random hex string, or a counter-derived
// fallback if the system entropy source is unavailable (it never is in practice;
// crypto/rand.Read does not fail on supported platforms).
func toolIDRandomSuffix() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "x"
	}
	return hex.EncodeToString(b[:])
}

// doneMessage finalizes tool-call ids, applies the terminal stop reason and
// materializes the terminal message. Every decoder emits its StreamDoneEvent
// through this, so a turn cannot leave a decoder without its ids having been
// made replayable, and a wire that forgets to report a finish reason still
// drives the loop correctly (end_turn by default, upgraded to tool_use whenever
// a tool call was seen).
func (t *assistantTurn) doneMessage() agentcore.AssistantMessage {
	t.finalize()
	msg := t.messageInternal(t.terminalSeen)
	msg.Timestamp = time.Now().UnixMilli()
	msg.StopReason = t.stopReason
	if msg.StopReason == "" {
		msg.StopReason = agentcore.StopReasonEndTurn
	}
	if t.sawToolCall && msg.StopReason == agentcore.StopReasonEndTurn {
		// A wire that ended without a finish reason but did call a tool must still
		// drive the next turn, otherwise the loop stops and the call is dropped.
		msg.StopReason = agentcore.StopReasonToolUse
	}
	allComplete := true
	for _, b := range t.blocks {
		if b.kind == turnBlockThinking && !b.complete {
			allComplete = false
			break
		}
	}
	msg.TerminalVerified = t.terminalSeen && allComplete
	return msg
}

// toolArguments normalizes accumulated argument fragments into a RawMessage.
// Empty arguments become {}; malformed JSON is passed through verbatim so the
// executor can report the parse failure to the model (ToolCallContent keeps the
// original bytes and re-serializes them safely).
func toolArguments(raw string) json.RawMessage {
	args := json.RawMessage(strings.TrimSpace(raw))
	if len(args) == 0 {
		return json.RawMessage("{}")
	}
	return args
}

// mapStopReason maps a wire stop reason to pigo's StopReason set for a given
// API. Unknown reasons default to end_turn (a natural, non-error stop), and a
// gateway that mixes vocabularies across protocols is still understood.
func mapStopReason(api, raw string) string {
	if r, ok := anthropicStopReasons[raw]; ok && api == "anthropic" {
		return r
	}
	if r, ok := openAIStopReasons[raw]; ok && (api == "openai" || api == ProtocolOpenAIResponses) {
		return r
	}
	// Cross-protocol fallback: gateways in the wild relabel finish reasons
	// (a Chat Completions endpoint answering "end_turn"), so accept the union
	// before defaulting.
	if r, ok := openAIStopReasons[raw]; ok {
		return r
	}
	if r, ok := anthropicStopReasons[raw]; ok {
		return r
	}
	return agentcore.StopReasonEndTurn
}

var openAIStopReasons = map[string]string{
	"stop":              agentcore.StopReasonEndTurn,
	"end_turn":          agentcore.StopReasonEndTurn,
	"tool_calls":        agentcore.StopReasonToolUse,
	"function_call":     agentcore.StopReasonToolUse,
	"length":            agentcore.StopReasonLength,
	"max_output_tokens": agentcore.StopReasonLength,
}

var anthropicStopReasons = map[string]string{
	"end_turn":      agentcore.StopReasonEndTurn,
	"stop_sequence": agentcore.StopReasonEndTurn,
	"tool_use":      agentcore.StopReasonToolUse,
	"max_tokens":    agentcore.StopReasonLength,
}
