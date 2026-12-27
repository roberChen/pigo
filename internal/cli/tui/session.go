// This file keeps the TUI's replay helpers: the transcript seeding a resumed
// session needs, and the summary note a replayed sub-agent report becomes.
//
// Everything else that used to live here — the runSession aggregate, the
// per-turn buildConfig, the persistence cursor, the manual /compact and /rebuild
// implementations, the queue drain and the interrupt seam — moved to
// internal/agenthost with the migration (spec-tui-host-split §8 P3). The
// front-end drives the host through the Host interface now; the run loop, the
// store and the compaction planner are the host's.

package tui

import (
	"fmt"
	"strings"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/cli/ui"
)

// syntheticTurnSummary condenses a replayed harness-injected user turn (a
// finished background sub-agent's report) into a short transcript note. The
// report is the child's transcript rather than this conversation's content, so
// the resumed view keeps the status header plus a bounded gist instead of
// dumping the child's whole answer into the parent transcript. The full text
// stays in history for the model and in the child's own session file.
func syntheticTurnSummary(text string) string {
	const maxLines = 5
	const maxLineWidth = 160
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if len(lines) <= maxLines {
		return text
	}
	out := make([]string, 0, maxLines+1)
	for _, ln := range lines[:maxLines] {
		if len(ln) > maxLineWidth {
			ln = ln[:maxLineWidth] + "…"
		}
		out = append(out, ln)
	}
	out = append(out, fmt.Sprintf("… %d more lines (the full report is in the sub-agent's session)", len(lines)-maxLines))
	return strings.Join(out, "\n")
}

// seedTranscript replays a resumed session's prior messages into the transcript
// so the user sees the conversation so far before re-prompting (the TUI analogue
// of repl.replayTranscript). User and assistant text become their respective
// blocks, and every persisted tool call becomes the same rich card a live run
// shows: its decoded arguments, status, response tree and (when the result
// carried one) colored diff, rebuilt from the matching ToolResultMessage by
// tool-call id. A call whose result never reached the disk keeps its running
// look; a result whose call was compacted away still gets a card, so the work
// stays visible.
//
// The blocks are appended directly and the transcript re-flows once at the end:
// replaying through addUser/addToolCard would re-render the whole (growing) log
// per message, which is quadratic on a long session. It returns the last card so
// the caller can point Ctrl+O at it.
func seedTranscript(t *transcript, history []agentcore.Message) *toolCard {
	cards := make(map[string]*toolCard)
	var last *toolCard
	appendCard := func(card *toolCard) *toolCard {
		cards[card.id] = card
		t.blocks = append(t.blocks, transcriptBlock{role: roleTool, card: card})
		last = card
		return card
	}

	for _, m := range history {
		switch msg := m.(type) {
		case agentcore.UserMessage:
			// The durable compaction anchor copies an earlier request. On a resumed
			// session the original is in the replayed prefix; after an in-session
			// compaction the summarized prefix is deliberately not replayed. Either
			// way, rendering the copy would duplicate the prompt as a dim synthetic
			// note — replay is view-only, and the model still receives the anchor.
			if msg.IsCompactionCarryForward() {
				continue
			}
			if text := agentcore.ContentToText(msg.Content); text != "" {
				// A harness-injected turn (a finished background sub-agent's report)
				// is not something the human said: replay it as a dim note so a
				// resumed session does not present the child's content as a user
				// prompt. It stays in history for the model, but the view keeps only
				// a bounded summary — the report is the child's transcript, not this
				// conversation's content, and it is reachable in full via its session.
				if msg.IsSynthetic() {
					t.blocks = append(t.blocks, transcriptBlock{role: roleSystem, text: syntheticTurnSummary(text)})
				} else {
					t.blocks = append(t.blocks, transcriptBlock{role: roleUser, text: text})
				}
				t.activeAssistant = -1
			}
		case agentcore.AssistantMessage:
			// Reasoning replays as its own block, above the answer it produced, so a
			// resumed conversation shows what the model was thinking rather than
			// dropping that content. It is truncated to its newest rows like a live
			// block, and clickable to reveal the whole chain of thought.
			if thinking := agentcore.ThinkingText(msg.Content); thinking != "" {
				blk := t.newThinking()
				blk.text = thinking
				t.blocks = append(t.blocks, blk)
			}
			if text := agentcore.ContentToText(msg.Content); text != "" {
				t.blocks = append(t.blocks, transcriptBlock{role: roleAssistant, text: text})
			}
			t.activeAssistant = -1
			for _, c := range msg.ToolCalls() {
				appendCard(newToolCard(c.ID, c.Name, c.Arguments))
			}
		case agentcore.CompactionMessage:
			// The checkpoint stands in for the summarized prefix: show where the
			// conversation was compacted, so a replayed session explains why the
			// turns before it are only history. It renders as the same card a live
			// compaction produces, carrying the checkpoint text the model continues
			// from — so a resumed conversation shows what replaced its history
			// instead of only that something did.
			appendCard(replayedCompactionCard(replayedCompactionID(len(t.blocks)), msg))
			t.activeAssistant = -1
		case agentcore.ToolResultMessage:
			card, ok := cards[msg.ToolCallID]
			if !ok {
				card = appendCard(&toolCard{id: msg.ToolCallID, name: msg.ToolName, state: cardRunning, bodyChanged: true})
			}
			state := cardSuccess
			if msg.IsError {
				state = cardWarn
			}
			// Mirror the live toolEndMsg path: a reported diff becomes its own
			// section and is stripped from the response text so it is not shown
			// twice (#560).
			result := agentcore.ContentToText(msg.Content)
			diff := ""
			if d, ok := ui.DiffFromDetails(msg.Details); ok {
				diff = d
				result = stripDiffTail(result)
			}
			if card.markdownBody() {
				card.completeText(state, result, diff)
			} else {
				card.complete(state, parseToolResult(result), diff)
			}
		}
	}
	t.activeAssistant = -1
	// A replayed turn always lands at the bottom, exactly as a live submit does.
	t.follow = true
	t.reflow()
	return last
}
