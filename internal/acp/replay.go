// This file implements the session/load history replay (spec-acp-osc §3.7): the
// translation of a host's HistorySnapshot message list into the session/update
// notifications a client replays before it sees the session/load response.
//
// The replay writes each message's updates synchronously, in conversation
// order, through emitMu — never buffering the whole conversation into one giant
// string — and checks the request context between messages so a cancelled load
// stops early. It runs before the event pump starts for an inactive session and
// under the paused emit gate for an active one (see lifecycle.go).
//
// Deliberate deviation, recorded here and in README.md (spec §3.7): a
// CompactionMessage is skipped rather than replayed. pigo does not declare the
// ACP session.compaction capability, and the pinned schema only replays a
// compaction checkpoint as a compaction update when the client declared it; the
// harness-injected user turns (Origin != "") on the other hand ARE replayed as
// user_message_chunk because the pinned session/load requires the entire
// conversation to be replayed.
package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/diag"
)

// replayUnfinishedResult is the text of the failed tool_call_update a replay
// sends for a card whose result never reached the history.
const replayUnfinishedResult = "interrupted: the session history ends before this tool call's result"

// The two outcomes of the active-session replay protocol that are not a plain
// context cancellation (spec §4.2 step 5).
var (
	// errReplayBusy means a live frame reached the emit gate during the replay:
	// the host was not really idle and the snapshot may already contain the new
	// message. Every buffered frame was flushed, the session is idle and the
	// handler answers -32900 (the real run keeps going).
	errReplayBusy = errors.New("acp: live frames arrived during session/load replay")
	// errReplayClosed means a concurrent close took the session over while the
	// history was being written; the handler answers -32800 and the close path
	// owns the teardown.
	errReplayClosed = errors.New("acp: session was closed during session/load replay")
)

// replayActive runs the whole active-session replay protocol of spec-acp-osc
// §4.2 for a session the caller has just moved to the replaying state (the
// session already has a host and its event pump is alive):
//
//  1. close the emit gate — the pump keeps consuming host events and buffering
//     their frames, so the host channel can never block;
//  2. take the history snapshot through hist (after the gate closed, so a
//     message committed before it is in the snapshot and one committed after it
//     shows up as a buffered frame);
//  3. write the history synchronously, honouring ctx between messages;
//  4. reopen the gate and flush every buffered frame in order.
//
// It returns errReplayBusy when a live frame arrived (step 2 or 3), the
// context's error when the request was cancelled, or errReplayClosed when a
// close took the session over. On the success path the session is idle and the
// gate is open, ready for the handler to answer the load. The caller must have
// set state replaying first and must map the errors to ACP responses
// (busy → -32900, cancelled/closed → -32800).
//
// The session is moved back to idle on every path except the close takeover,
// where the close path owns the state.
func (s *session) replayActive(ctx context.Context, hist func() agentcore.MessageList) error {
	s.pauseGate()

	// Step 2: take the snapshot after the gate closed, then look for a frame
	// that was already buffered: that means the host was not really idle and
	// the snapshot may already contain the new message, so writing it would
	// duplicate what the buffered frame carries. Flush and report busy without
	// writing the history.
	snapshot := hist()
	if s.gatePending() {
		s.flushFrames()
		if !s.endActiveReplay() {
			return errReplayClosed
		}
		return errReplayBusy
	}

	err := s.replayHistory(ctx, snapshot)
	if err != nil {
		// Cancelled mid-history (or a close cancelled the replay context): the
		// frames buffered behind the gate must still reach the client in order,
		// so nothing is lost, then the handler answers cancelled.
		s.flushFrames()
		if !s.endActiveReplay() {
			return errReplayClosed
		}
		return err
	}

	// Step 4/5: reopen the gate if nothing arrived; otherwise flush in order and
	// report busy. Both are decided in one emitMu → gateMu hold, so no live
	// frame can slip between the two writes or be lost.
	if !s.releaseGateNoPending() {
		s.flushFrames()
		if !s.endActiveReplay() {
			return errReplayClosed
		}
		return errReplayBusy
	}
	if !s.endActiveReplay() {
		return errReplayClosed
	}
	return nil
}

// replayMessageID is the stable message id replay chunks carry (spec §3.7):
// msg-<entryOrdinal>, so loading the same history twice produces the same ids.
func replayMessageID(ordinal int) string {
	return fmt.Sprintf("msg-%d", ordinal)
}

// replayUpdate writes one replayed session/update notification. The caller is
// the replay loop, which owns the emitMu hold for the duration of each write so
// live frames (buffered behind the emit gate during an active replay) cannot
// interleave with the history stream.
func (s *session) replayUpdate(update SessionUpdate) {
	s.emitMu.Lock()
	s.emitUpdateLocked(update)
	s.emitMu.Unlock()
}

// replayHistory translates hist into session/update notifications and writes
// them in conversation order (spec §3.7). It returns the request context error
// as soon as the load is cancelled between messages; everything already written
// stays written (the client simply sees a partial history).
func (s *session) replayHistory(ctx context.Context, hist agentcore.MessageList) error {
	if err := ctx.Err(); err != nil {
		// An already-cancelled load writes nothing at all — not even for an
		// empty history, which would otherwise slip through the loop below.
		return err
	}
	cards := make(map[string]*toolCard)
	for i, msg := range hist {
		if err := ctx.Err(); err != nil {
			return err
		}
		msgID := replayMessageID(i + 1)
		switch m := msg.(type) {
		case agentcore.UserMessage:
			if m.IsCompactionCarryForward() {
				// The durable anchor copies an earlier request: on a resumed session
				// the original is already in the replayed prefix, and after an
				// in-session compaction the prefix is intentionally not replayed.
				// Either way, re-emitting the copy would duplicate the human's turn
				// as if it were typed again, so replay skips it. The model still
				// receives it — replay is a view-layer projection only.
				break
			}
			s.replayUserMessage(m, msgID)
		case agentcore.AssistantMessage:
			s.replayAssistantMessage(m, msgID, cards)
		case agentcore.ToolResultMessage:
			s.replayToolResult(m, cards)
		case agentcore.CompactionMessage:
			// Deliberate deviation (spec §3.7): a compaction checkpoint is not
			// rewritten into a client update. pigo does not declare
			// sessionCapabilities.compaction, so the pinned schema has no
			// compaction update to replay to this client.
		default:
			// Unknown message kinds are skipped with a diagnostic so a corrupt
			// or future entry cannot abort the rest of the conversation.
			diag.Diagf("acp: session %s: unknown history message %T skipped during replay", s.id, msg)
		}
		if s.replayHook != nil {
			s.replayHook()
		}
	}
	// Any card still open when the history ends is failed explicitly, so the
	// client never shows a tool call spinning forever (spec §3.7).
	ids := make([]string, 0, len(cards))
	for id, card := range cards {
		if !card.finalized {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	for _, id := range ids {
		cards[id].finalized = true
		s.replayUpdate(ToolCallPatchNotification{
			SessionUpdate: UpdateToolCallUpdate,
			ToolCallUpdate: ToolCallUpdate{
				ToolCallID: id,
				Status:     ToolStatusFailed,
				Content:    toolResultContent(replayUnfinishedResult),
			},
		})
	}
	return nil
}

// replayUserMessage replays one user turn (spec §3.7): every text and image
// content block becomes a user_message_chunk. A synthetic turn (Origin != "") —
// a sub-agent report, hook guidance or a goal continuation — is replayed the
// same way: the pinned session/load requires the whole conversation, and
// omitting it would leave the following assistant reply dangling. An empty
// content list or an empty block contributes nothing.
func (s *session) replayUserMessage(m agentcore.UserMessage, msgID string) {
	for _, c := range m.Content {
		switch v := c.(type) {
		case agentcore.TextContent:
			if v.Text == "" {
				continue
			}
			s.replayUpdate(UserMessageChunkUpdate{
				SessionUpdate: UpdateUserMessageChunk,
				Content:       ContentBlock{Type: ContentTypeText, Text: v.Text},
				MessageID:     msgID,
			})
		case agentcore.ImageContent:
			if v.Data == "" {
				continue
			}
			s.replayUpdate(UserMessageChunkUpdate{
				SessionUpdate: UpdateUserMessageChunk,
				Content:       ContentBlock{Type: ContentTypeImage, Data: v.Data, MIMEType: v.MimeType},
				MessageID:     msgID,
			})
		}
	}
}

// replayAssistantMessage replays one assistant turn (spec §3.7): reasoning
// becomes agent_thought_chunk (redacted or empty blocks are skipped rather than
// faked), visible text becomes agent_message_chunk, and each tool call opens a
// tool_call card that the paired ToolResultMessage later closes.
func (s *session) replayAssistantMessage(m agentcore.AssistantMessage, msgID string, cards map[string]*toolCard) {
	for _, c := range m.Content {
		switch v := c.(type) {
		case agentcore.ThinkingContent:
			if v.Redacted || v.Thinking == "" {
				continue
			}
			s.replayUpdate(AgentThoughtChunkUpdate{
				SessionUpdate: UpdateAgentThoughtChunk,
				Content:       ContentBlock{Type: ContentTypeText, Text: v.Thinking},
				MessageID:     msgID,
			})
		case agentcore.TextContent:
			if v.Text == "" {
				continue
			}
			s.replayUpdate(AgentMessageChunkUpdate{
				SessionUpdate: UpdateAgentMessageChunk,
				Content:       ContentBlock{Type: ContentTypeText, Text: v.Text},
				MessageID:     msgID,
			})
		case agentcore.ToolCallContent:
			var input map[string]any
			if len(v.Arguments) > 0 {
				_ = json.Unmarshal(v.Arguments, &input)
			}
			card := cards[v.ID]
			if card != nil && card.emitted {
				// A duplicate tool-call id inside one history: never announce the
				// same card twice (spec §3.6 idempotence).
				continue
			}
			cards[v.ID] = &toolCard{emitted: true}
			s.replayUpdate(ToolCallUpdateNotification{
				SessionUpdate: UpdateToolCall,
				ToolCallUpdate: ToolCallUpdate{
					ToolCallID: v.ID,
					Title:      toolTitle(v.Name, input, string(v.Arguments)),
					Kind:       toolKind(v.Name),
					Status:     ToolStatusInProgress,
					RawInput:   toolRawInput(input, string(v.Arguments)),
					Locations:  toolLocations(s.cwd, input),
				},
			})
		}
	}
}

// replayToolResult pairs one persisted tool result with the card its tool call
// opened (spec §3.7): an open card gets a completed/failed tool_call_update with
// the result content; a result whose call never appeared in the history gets a
// complete tool_call (failed/completed) instead of an orphan update. A repeated
// result for an already closed card is ignored.
func (s *session) replayToolResult(m agentcore.ToolResultMessage, cards map[string]*toolCard) {
	status := ToolStatusCompleted
	if m.IsError {
		status = ToolStatusFailed
	}
	content := replayToolResultContent(m)

	card := cards[m.ToolCallID]
	switch {
	case card == nil:
		title := collapseInline(m.ToolName)
		if title == "" {
			title = "tool"
		}
		cards[m.ToolCallID] = &toolCard{emitted: true, finalized: true}
		s.replayUpdate(ToolCallUpdateNotification{
			SessionUpdate: UpdateToolCall,
			ToolCallUpdate: ToolCallUpdate{
				ToolCallID: m.ToolCallID,
				Title:      title,
				Kind:       toolKind(m.ToolName),
				Status:     status,
				Content:    content,
			},
		})
	case card.finalized:
		// Already closed by an earlier result: keep the first outcome.
	case card.emitted:
		card.finalized = true
		s.replayUpdate(ToolCallPatchNotification{
			SessionUpdate:  UpdateToolCallUpdate,
			ToolCallUpdate: ToolCallUpdate{ToolCallID: m.ToolCallID, Status: status, Content: content},
		})
	}
}

// replayToolResultContent maps a persisted tool result's content blocks onto
// ACP tool-call content (spec §3.7): text stays a text block and an image stays
// an image block, each bounded by the same 64 KiB cap live tool results use
// (truncated UTF-8 safely with the explanatory suffix).
func replayToolResultContent(m agentcore.ToolResultMessage) []ToolCallContent {
	var out []ToolCallContent
	for _, c := range m.Content {
		switch v := c.(type) {
		case agentcore.TextContent:
			if v.Text == "" {
				continue
			}
			text := truncateBytesUTF8(v.Text, maxToolResultBytes)
			if text != v.Text {
				text += toolResultTruncatedSuffix
			}
			out = append(out, ToolCallContent{
				Type:    ToolContentTypeContent,
				Content: &ContentBlock{Type: ContentTypeText, Text: text},
			})
		case agentcore.ImageContent:
			if v.Data == "" {
				continue
			}
			out = append(out, ToolCallContent{
				Type:    ToolContentTypeContent,
				Content: &ContentBlock{Type: ContentTypeImage, Data: v.Data, MIMEType: v.MimeType},
			})
		}
	}
	return out
}
