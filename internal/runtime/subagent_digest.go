// This file implements the sub-agent progress digest: the bounded, human-readable
// view of a child run's message chain that rides on SubAgentProgressEvent.Blocks.
//
// A sub-agent runs in another goroutine (or another process) whose events only
// the dispatching path sees. The parent still wants to show what the child is
// doing: one row per user prompt, thinking block, text block, tool call and
// compaction, each carrying just enough text to be recognizable. The digest is
// exactly that: it observes the child's AgentEvents and keeps, per content
// block, {Seq, Kind, ToolCallID, ToolName, Detail, Result, Failed, Tokens, Done}
// plus the context-token accounting, so a status panel can render a live outline
// and a context meter from the same snapshot.
//
// Detail and Result are bounded single-line previews (SubAgentDetailMaxRunes):
// the opening text of a message or reasoning block, the file/command/pattern a
// tool call acts on, and a tool result's first line. Full bodies stay in the
// child, so a snapshot can never grow with the answer's length.
//
// A tool call and its result share one block: the call opens it, the result
// fills Result/Failed and marks it Done, so the inspector never shows a call and
// its output as two unrelated rows.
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
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/compaction"
)

// metaTokens estimates one content block for this digest. Thinking blocks are
// always counted, matching the parent's context estimate on every wire.
func (d *subAgentDigest) metaTokens(c agentcore.Content) int {
	return compaction.EstimateContentTokensForWire(c, d.replaysThinking)
}

// metaBlockForWire describes one assistant content block as a metadata block.
// Thinking blocks are always priced even when the legacy wire-capability flag is
// false. A text block is tagged "text", a reasoning block "thinking", a tool
// call "tool_call" (carrying the call id and tool name so the later result can
// land on the same block), an image "image". Detail carries a bounded, single-
// line opening preview so a renderer can say what the block is about instead of
// only its type; the full body remains in the transcript's full-block store.
// Seq and Done are filled in by the digest.
func metaBlockForWire(c agentcore.Content, replaysThinking bool) agentcore.SubAgentBlock {
	b := agentcore.SubAgentBlock{Tokens: compaction.EstimateContentTokensForWire(c, replaysThinking)}
	switch c := c.(type) {
	case agentcore.TextContent:
		b.Kind = agentcore.SubAgentBlockText
		b.Detail = clipDetail(c.Text)
	case agentcore.ThinkingContent:
		b.Kind = agentcore.SubAgentBlockThinking
		b.Detail = clipDetail(c.Thinking)
	case agentcore.ToolCallContent:
		b.Kind = agentcore.SubAgentBlockToolCall
		b.ToolCallID = c.ID
		b.ToolName = c.Name
		b.Detail = toolSubject(c.Name, c.Arguments)
	case agentcore.ImageContent:
		b.Kind = agentcore.SubAgentBlockImage
		b.Detail = c.MimeType
	}
	return b
}

// subAgentDetailMaxScanBytes bounds how many input bytes clipDetail examines.
// The result is still capped at SubAgentDetailMaxRunes, so streaming metadata
// updates never scan or allocate in proportion to the full body.
const subAgentDetailMaxScanBytes = 8 << 10

// clipDetail reduces a body to a single-line preview of at most
// SubAgentDetailMaxRunes runes. The first non-empty line is used because that is
// the recognizable part of a streamed answer, a reasoning block or a pasted
// command; everything after it is detail the inspector does not need.
//
// Scanning stops after subAgentDetailMaxScanBytes input bytes. An invalid UTF-8
// byte is treated as one U+FFFD rune (matching agentcore.NormalizeUTF8) without
// normalizing the whole string first. A line that cannot be confirmed to end
// within the scan budget is treated as truncated and gets an ellipsis.
func clipDetail(s string) string {
	maxRunes := agentcore.SubAgentDetailMaxRunes
	if maxRunes <= 0 {
		return ""
	}
	limit := len(s)
	if limit > subAgentDetailMaxScanBytes {
		limit = subAgentDetailMaxScanBytes
	}
	var line []rune
	started := false
	overflow := false
	budgetExhausted := false
	for i := 0; i < limit; {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			r, size = utf8.RuneError, 1
		}
		if i+size > limit {
			// Do not split a valid multi-byte rune at the scan boundary.
			if started {
				budgetExhausted = true
			}
			break
		}
		i += size
		if r == '\n' {
			if started {
				return finishClipDetail(line, overflow, budgetExhausted, maxRunes)
			}
			line = line[:0]
			overflow = false
			continue
		}
		if r == '\t' {
			r = ' '
		} else if r < 0x20 || r == 0x7f {
			continue
		}
		if !started {
			if unicode.IsSpace(r) {
				continue
			}
			started = true
		}
		if len(line) < maxRunes {
			line = append(line, r)
		} else if !unicode.IsSpace(r) {
			overflow = true
		}
	}
	if !started {
		return ""
	}
	if limit < len(s) && !budgetExhausted {
		budgetExhausted = true
	}
	return finishClipDetail(line, overflow, budgetExhausted, maxRunes)
}

// finishClipDetail applies the old TrimSpace/160-rune preview rules to the
// bounded first line. Trailing whitespace is ignored when the line ended within
// budget; an unconfirmed line tail (scan-budget exhaustion) or non-space content
// after maxRunes is reported with the ellipsis inside the rune cap.
func finishClipDetail(line []rune, overflow, budgetExhausted bool, maxRunes int) string {
	// When the scan budget was exhausted without confirming the line end, a
	// trailing blank is not known to be trimmable; trim only what was actually
	// collected, but keep the truncation ellipsis. When non-space content exists
	// past maxRunes, spaces inside the capped prefix are internal, not trailing,
	// and must not be removed.
	if !overflow {
		for len(line) > 0 && unicode.IsSpace(line[len(line)-1]) {
			line = line[:len(line)-1]
		}
	}
	if len(line) == 0 {
		return ""
	}
	if overflow || budgetExhausted {
		if len(line) >= maxRunes {
			return string(line[:maxRunes-1]) + "…"
		}
		return string(line) + "…"
	}
	if len(line) > maxRunes {
		return string(line[:maxRunes-1]) + "…"
	}
	return string(line)
}

// trimRunes cuts s to at most max runes, appending an ellipsis when it had to.
func trimRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max-1]) + "…"
}

// toolSubject summarizes a tool call's arguments into the one thing a human
// needs to recognize the call: the path it touches, the command it runs, the
// pattern it searches for. Unknown tools fall back to their first string
// argument, so a new or plugin tool still shows something useful instead of
// nothing.
func toolSubject(name string, args json.RawMessage) string {
	if len(bytes.TrimSpace(args)) == 0 {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal(args, &m); err != nil {
		// A model can stream or emit malformed argument JSON. Show the raw text
		// (bounded) rather than pretending the call has no subject.
		return clipDetail(string(args))
	}
	str := func(key string) string {
		if v, ok := m[key].(string); ok {
			return strings.TrimSpace(v)
		}
		return ""
	}
	// Most calls carry a description (agentcore.WithCallDescription) and it is the
	// subject the inspector shows: a reader scanning a child's chain asks what each
	// call was for, and "read — check the retry tests" answers that where a bare
	// path or command line does not. The tools whose arguments already are the
	// intent (a question, a todo list, a job handle) are exempt, so the per-tool
	// fallback below is a normal path rather than a legacy one.
	if desc := str(agentcore.CallDescriptionKey); desc != "" {
		return clipDetail(desc)
	}
	switch name {
	case "bash":
		return clipDetail(str("command"))
	case "read", "write", "edit", "view_image", "ls":
		return clipDetail(str("path"))
	case "grep":
		if p := str("pattern"); p != "" {
			if dir := str("path"); dir != "" {
				return clipDetail(p + "  in " + dir)
			}
			return clipDetail(p)
		}
	case "find":
		if g := str("glob"); g != "" {
			return clipDetail(g)
		}
	case "webfetch", "websearch":
		for _, key := range []string{"url", "query", "prompt"} {
			if v := str(key); v != "" {
				return clipDetail(v)
			}
		}
	case "todo":
		if list, ok := m["todos"].([]any); ok && len(list) > 0 {
			if item, ok := list[0].(map[string]any); ok {
				if s, ok := item["content"].(string); ok {
					return clipDetail(fmt.Sprintf("%s (1 of %d)", s, len(list)))
				}
			}
		}
	case "task":
		for _, key := range []string{"description", "prompt"} {
			if v := str(key); v != "" {
				return clipDetail(v)
			}
		}
	}
	// Fallback: the first non-empty string value in declaration-independent
	// order. Map iteration is unordered, so sort the keys to keep a snapshot
	// stable across frames (an unstable Detail would repaint the panel).
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
			return clipDetail(v)
		}
	}
	return ""
}

// toolResultDetail summarizes a tool result's content as one line: the first
// non-empty line, which for a read is the file's opening, for bash the start of
// the output, and for an error the message itself.
func toolResultDetail(content agentcore.ContentList, isError bool) string {
	text := agentcore.ContentToText(content)
	if text == "" {
		for _, c := range content {
			if img, ok := c.(agentcore.ImageContent); ok {
				return clipDetail("image " + img.MimeType)
			}
		}
		return ""
	}
	line := clipDetail(text)
	if isError && line != "" {
		return "error: " + trimRunes(line, agentcore.SubAgentDetailMaxRunes-len("error: "))
	}
	return line
}

// subAgentDigest accumulates the bounded outline of one child run. It keeps the
// block descriptors (including their single-line Detail/Result previews) and
// three token counters; it never keeps a full message body, reasoning block,
// raw argument payload or tool output.
//
// Mutation happens on whoever drains the child's events (the child loop's event
// hook for progress), and a status reader may meanwhile take a snapshot from
// another goroutine, so every entry point locks mu. The mutex is the same
// pattern the run telemetry accumulator uses for the parallel tool-batch
// goroutines.
type subAgentDigest struct {
	mu sync.Mutex
	// fitMu serializes fit passes over this digest: the child's event path and
	// registry-wide refits (watchChild/unwatchChild) can call fit concurrently,
	// and two passes interleaving spill decisions would both pick the same
	// oldest block. Order: fitMu -> mu; mu is never held while waiting on fitMu.
	fitMu  sync.Mutex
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

	// toolResults tracks the block each tool call opened, by call id, together with
	// the call's own token cost and the cost of the result merged onto it. A
	// producer may emit ToolExecutionEndEvent more than once for one call (the
	// fallback path re-announces a repaired result); knowing the two costs lets a
	// replay replace the outcome and adjust the estimate by the difference instead
	// of appending or double-counting.
	toolResults map[string]*toolCallEntry

	// landed marks that the last assistant message has ended. A repeated start or
	// update before the next turn opens would otherwise append a duplicate region.
	landed bool

	// fblocks mirrors blocks one-for-one while retaining authoritative full
	// bodies. The old blocks slice remains the bounded wire/progress view.
	fblocks  []digestBlock
	rev      uint64
	instance uint64
	bytes    int

	desc      string
	startedAt time.Time
	activity  string
	done      bool

	// replaysThinking is retained for compatibility. Thinking blocks are billed
	// on every wire, so the flag no longer zeroes them out.
	replaysThinking bool

	// owner is assigned by the registry in watchChild before any fit and is read
	// only while holding mu: fitLiveDigest (child event path) and fitAllLive
	// (registration changes) run on different goroutines. observe deliberately
	// does not call fit: registry-fit scheduling keeps spool I/O outside child
	// events.
	owner *SubAgentJobs
	spool *transcriptSpool
	// releasedRefs queues spool refs whose instance ownership was dropped under
	// d.mu; observe drains them after unlocking so the registry lock is never
	// taken in the inverted d.mu -> r.mu order.
	releasedRefs []*spoolRef
}

// digestBlock is the full-content counterpart of one bounded metadata block.
// Base revisions/lengths describe the oldest revision from which each field has
// grown only by prefix extension; non-prefix writes reset that base.
type digestBlock struct {
	meta agentcore.SubAgentBlock
	full agentcore.SubAgentTranscriptBlock

	textBaseRev, argsBaseRev, resultBaseRev, diffBaseRev uint64
	textBaseLen, argsBaseLen, resultBaseLen, diffBaseLen int
	spilled                                              *spoolRef
	esc                                                  escLen
}

type escLen struct {
	rev                                          uint64
	valid                                        bool
	textLen, argsLen, resultLen, diffLen         int
	textSpans, argsSpans, resultSpans, diffSpans []escSpan
}

// toolCallEntry is one tracked tool call: where its block sits in the chain, what
// the call itself costs, and what its result currently costs. The block's Tokens
// is the sum, so a row shows the call and its output as one unit.
type toolCallEntry struct {
	idx        int
	callTokens int
	resultTok  int
}

// newSubAgentDigest builds the digest for a child run about to start with prior
// (a continued session's transcript, nil for a fresh run) followed by prompt as
// its opening user turn. The block chain mirrors that message list in message and
// content order, and the token accounting is the same context estimate the parent
// uses for its own meter (compaction.EstimateContextTokens: provider usage of the
// last assistant turn plus estimates for what follows).
func newSubAgentDigest(prior agentcore.MessageList, prompt string, replaysThinking ...bool) *subAgentDigest {
	d := &subAgentDigest{replaysThinking: true}
	if len(replaysThinking) > 0 {
		d.replaysThinking = replaysThinking[0]
	}
	msgs := make(agentcore.MessageList, 0, len(prior)+1)
	msgs = append(msgs, prior...)
	msgs = append(msgs, agentcore.UserMessage{
		RoleField: agentcore.RoleUser,
		Content:   agentcore.ContentList{agentcore.NewTextContent(prompt)},
	})
	for _, m := range msgs {
		d.appendMessage(m)
	}
	est := compaction.EstimateContextTokensForWire(msgs, d.replaysThinking)
	d.usage = est.UsageTokens
	d.trailing = est.TrailingTokens
	return d
}

func normalizeSubAgentBlock(b agentcore.SubAgentBlock) agentcore.SubAgentBlock {
	b.Kind = agentcore.NormalizeUTF8(b.Kind)
	b.ToolCallID = agentcore.CanonicalSubAgentID(b.ToolCallID)
	b.ToolName = agentcore.NormalizeUTF8(b.ToolName)
	b.Detail = agentcore.NormalizeUTF8(b.Detail)
	b.Result = agentcore.NormalizeUTF8(b.Result)
	return b
}

// appendBlock places one metadata block at the end of the chain, stamping the
// next global Seq. It returns the block's index.
func (d *subAgentDigest) appendBlock(b agentcore.SubAgentBlock) int {
	d.seq++
	b = normalizeSubAgentBlock(b)
	b.Seq = d.seq
	d.blocks = append(d.blocks, b)
	full := agentcore.SubAgentTranscriptBlock{
		Seq: b.Seq, Kind: b.Kind, ToolCallID: b.ToolCallID, ToolName: b.ToolName,
		Failed: b.Failed, Done: b.Done, Tokens: b.Tokens,
	}
	if b.Kind == agentcore.SubAgentBlockImage {
		full.ImageMime = b.Detail
	}
	fb := digestBlock{meta: b, full: full}
	d.fblocks = append(d.fblocks, fb)
	idx := len(d.blocks) - 1
	d.touchBlock(idx)
	return idx
}

// appendFullBlock is the common append entry for bodies that need more than the
// bounded metadata projection. The metadata and full block remain one chain.
func (d *subAgentDigest) appendFullBlock(b agentcore.SubAgentBlock, full agentcore.SubAgentTranscriptBlock) int {
	idx := d.appendBlock(b)
	d.setWholeBlock(idx, full)
	return idx
}

// trackCall records that the block at idx is a tool call, so the result that
// answers it can land on the same line. callTokens is what the call alone costs;
// the block's Tokens grows by the result's cost when it arrives.
func (d *subAgentDigest) trackCall(idx int, b agentcore.SubAgentBlock) {
	id := agentcore.CanonicalSubAgentID(b.ToolCallID)
	if b.Kind != agentcore.SubAgentBlockToolCall || id == "" {
		return
	}
	if d.toolResults == nil {
		d.toolResults = make(map[string]*toolCallEntry)
	}
	d.toolResults[id] = &toolCallEntry{idx: idx, callTokens: b.Tokens}
}

// toolResult applies one tool result to the metadata chain. The result lands on
// the block its call opened (matched by call id), filling Result/Failed and
// marking it Done: call and output are one line in the inspector, never two. A
// result whose call is not in the chain (a tool that ran before the digest
// existed, or a replayed transcript) opens its own block so nothing is lost.
//
// The returned cost is what this call's block contributes to the estimated
// context: the result's own size on a first sighting, the difference on a
// re-announcement (the fallback path can report the same call twice).
func (d *subAgentDigest) toolResult(tr agentcore.ToolResultMessage) (delta int) {
	toolID := agentcore.CanonicalSubAgentID(tr.ToolCallID)
	toolName := agentcore.NormalizeUTF8(tr.ToolName)
	detail := agentcore.NormalizeUTF8(toolResultDetail(tr.Content, tr.IsError))
	cost := compaction.EstimateTokensForWire(tr, d.replaysThinking)
	if entry, ok := d.toolResults[toolID]; ok && entry.idx < len(d.blocks) {
		// The same call settled again: replace its outcome, never append a second
		// block, and keep the call's own Detail (that is what identifies it). The
		// token accounting moves by the difference, not by the new total.
		delta = cost - entry.resultTok
		entry.resultTok = cost
		b := d.blocks[entry.idx]
		b.Result = detail
		b.Failed = tr.IsError
		b.Done = true
		b.Tokens = entry.callTokens + cost
		d.blocks[entry.idx] = b
		full := d.fblocks[entry.idx].full
		full.Result = agentcore.ProjectToolResultText(tr.Content)
		full.Diff, _ = agentcore.DetailsDiff(tr.Details)
		full.Failed = tr.IsError
		full.Done = true
		full.ResultDone = true
		full.Interrupted = false
		full.LiveCapped = false
		full.Tokens = b.Tokens
		d.setWholeBlock(entry.idx, full)
		d.fblocks[entry.idx].meta = b
		return delta
	}
	idx := d.appendFullBlock(agentcore.SubAgentBlock{
		Kind:       agentcore.SubAgentBlockToolResult,
		ToolCallID: toolID,
		ToolName:   toolName,
		Result:     detail,
		Failed:     tr.IsError,
		Tokens:     cost,
		Done:       true,
	}, agentcore.SubAgentTranscriptBlock{
		Kind: agentcore.SubAgentBlockToolResult, ToolCallID: toolID, ToolName: toolName,
		Result: agentcore.ProjectToolResultText(tr.Content), Failed: tr.IsError,
		Done: true, ResultDone: true, Tokens: cost,
	})
	if diff, ok := agentcore.DetailsDiff(tr.Details); ok {
		d.setField(idx, transcriptFieldDiff, diff, true)
	}
	if d.toolResults == nil {
		d.toolResults = make(map[string]*toolCallEntry)
	}
	d.toolResults[toolID] = &toolCallEntry{idx: idx, resultTok: cost}
	return cost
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
			b := metaBlockForWire(c, d.replaysThinking)
			if b.Kind == agentcore.SubAgentBlockText {
				// A user block is the delegated prompt, and that prompt is the one
				// thing that identifies it: unlike the child's own text, whose body
				// stays in the child, the request the parent sent is the row's
				// subject and is carried as its Detail.
				b.Kind = agentcore.SubAgentBlockUser
				if text, ok := c.(agentcore.TextContent); ok {
					b.Detail = clipDetail(text.Text)
				}
			}
			b.Done = true
			b = normalizeSubAgentBlock(b)
			d.appendFullBlock(b, fullFromContent(c, b.Kind, true))
		}
	case agentcore.AssistantMessage:
		for _, c := range msg.Content {
			b := metaBlockForWire(c, d.replaysThinking)
			b.Done = true
			b = normalizeSubAgentBlock(b)
			d.trackCall(d.appendFullBlock(b, fullFromContent(c, b.Kind, true)), b)
		}
	case agentcore.ToolResultMessage:
		// A settled transcript's result merges onto its call block when the call
		// is already in the chain (the normal case: a prior session's assistant
		// message precedes its result). Accounting is untouched here by design.
		d.toolResult(msg)
	case agentcore.CompactionMessage:
		tokens := compaction.EstimateTokensForWire(msg, d.replaysThinking)
		d.appendFullBlock(agentcore.SubAgentBlock{
			Kind:   agentcore.SubAgentBlockCompaction,
			Tokens: tokens,
			Done:   true,
		}, agentcore.SubAgentTranscriptBlock{
			Kind: agentcore.SubAgentBlockCompaction, Text: msg.Summary,
			Done: true, Tokens: tokens,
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
		b := normalizeSubAgentBlock(metaBlockForWire(c, d.replaysThinking))
		if idx := d.activeBase + i; i < d.activeLen && idx < len(d.blocks) {
			// Keep the block's identity and anything already merged into it: a
			// replayed partial must not erase the result that landed on its tool
			// call, and the token total would then double-count.
			prev := d.blocks[idx]
			b.Seq = prev.Seq
			if prev.Result != "" || prev.Failed {
				b.Result, b.Failed = prev.Result, prev.Failed
				b.Tokens += prev.Tokens - d.metaTokens(c)
			}
			d.blocks[idx] = b
			full := d.fblocks[idx].full
			full.Tokens = b.Tokens
			d.setWholeBlock(idx, full)
			incoming := fullFromContent(c, b.Kind, b.Done)
			d.setField(idx, transcriptFieldText, incoming.Text, false)
			d.setField(idx, transcriptFieldArgs, incoming.Args, false)
			if b.Kind == agentcore.SubAgentBlockImage {
				d.setImage(idx, incoming.ImageMime, incoming.ImageBytes)
			}
			d.fblocks[idx].meta = b
			continue
		}
		d.trackCall(d.appendFullBlock(b, fullFromContent(c, b.Kind, b.Done)), b)
		d.activeLen = i + 1
	}
	d.pending = compaction.EstimateTokensForWire(a, d.replaysThinking)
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
		full := d.fblocks[i].full
		full.Done = true
		full.LiveCapped = false
		if i-d.activeBase < len(a.Content) {
			authoritative := fullFromContent(a.Content[i-d.activeBase], full.Kind, true)
			full.Text = authoritative.Text
			full.Args = authoritative.Args
		}
		d.setWholeBlock(i, full)
		d.fblocks[i].meta = d.blocks[i]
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
	d.trailing += compaction.EstimateTokensForWire(a, d.replaysThinking)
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
	defer func() {
		refs := d.releasedRefs
		d.releasedRefs = nil
		owner := d.owner
		d.mu.Unlock()
		if owner != nil {
			for _, ref := range refs {
				owner.releaseInstanceRef(ref)
			}
		}
	}()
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
			d.trailing += compaction.EstimateTokensForWire(m, d.replaysThinking)
		}
	case agentcore.ToolExecutionUpdateEvent:
		if entry := d.toolResults[agentcore.CanonicalSubAgentID(e.ToolCallID)]; entry != nil && entry.idx < len(d.fblocks) {
			full := d.fblocks[entry.idx].full
			if full.Kind == agentcore.SubAgentBlockToolCall && !full.ResultDone {
				d.setField(entry.idx, transcriptFieldResult, agentcore.ProjectToolResultText(e.PartialResult.Content), false)
				diff, _ := agentcore.DetailsDiff(e.PartialResult.Details)
				d.setField(entry.idx, transcriptFieldDiff, diff, false)
				full = d.fblocks[entry.idx].full
				full.Failed = false
				d.setWholeBlock(entry.idx, full)
			}
		}
	case agentcore.ToolExecutionEndEvent:
		tr := agentcore.ToolResultMessage{
			RoleField:  agentcore.RoleToolResult,
			ToolCallID: e.ToolCallID,
			ToolName:   e.ToolName,
			Content:    e.Result.Content,
			Details:    e.Result.Details,
			IsError:    e.IsError,
		}
		// The result lands on the call's own block; delta is the context cost it
		// adds (the whole result, or only the difference when the fallback path
		// re-announces the same call).
		d.trailing += d.toolResult(tr)
	case agentcore.CompactionEvent:
		if !compactionAccepted(e) {
			// A failed or no-op compaction left the context as it was: nothing to
			// record, and re-reporting the unchanged size would look like progress.
			return
		}
		// Compaction reports the context it left behind, which is authoritative
		// for every block counted before it - exactly like a turn's usage block.
		d.usage = e.TokensAfter
		d.trailing = 0
		d.pending = 0
		cpTokens := compaction.EstimateTokensForWire(agentcore.CompactionMessage{Summary: e.Summary}, d.replaysThinking)
		d.appendFullBlock(agentcore.SubAgentBlock{
			Kind:   agentcore.SubAgentBlockCompaction,
			Tokens: cpTokens,
			Done:   true,
		}, agentcore.SubAgentTranscriptBlock{
			Kind: agentcore.SubAgentBlockCompaction, Text: e.Summary,
			Done: true, Tokens: cpTokens,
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
