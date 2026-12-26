// This file tests the TUI's live compaction streaming area: a
// CompactionProgress frame fills dedicated thinking/text blocks that never
// disturb a normal turn's streaming blocks, render through the same thinking and
// assistant renderers, and are discarded whenever the compaction settles (start,
// retry, final result, manual done, rebuild done, run end) so the final display
// stays the compaction card.
package tui

import (
	"strings"
	"testing"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
)

// plainRows returns block i's rendered rows with styling stripped.
func plainRows(tr *transcript, i int) string {
	rows := tr.blockRows(i)
	return stripANSI(strings.Join(rows, "\n"))
}

// compactionBlockIndices lists the block indices currently rendering the live
// compaction stream (thinking and/or text), in order.
func compactionBlockIndices(tr transcript) []int {
	var out []int
	if tr.compactThinking >= 0 {
		out = append(out, tr.compactThinking)
	}
	if tr.compactText >= 0 {
		out = append(out, tr.compactText)
	}
	return out
}

// TestTranscriptCompactionProgressBlocks pins the dedicated block layout:
// thinking first, then text, each with its own stream cursor, and both removed
// (indices reset, rows rebuilt) by clearCompactionStreaming.
func TestTranscriptCompactionProgressBlocks(t *testing.T) {
	tr := newTranscript(DefaultTheme())
	tr.setSize(80, 40)

	tr.setCompactionProgress("plan", "")
	if tr.compactThinking < 0 {
		t.Fatal("a thinking-only snapshot must create the compaction thinking block")
	}
	if tr.compactText >= 0 {
		t.Fatal("an empty text must not create the compaction text block")
	}
	if rows := plainRows(&tr, tr.compactThinking); !strings.Contains(rows, "thinking") || !strings.Contains(rows, "plan") {
		t.Fatalf("compaction thinking rows = %q, want the thinking header and text", rows)
	}

	tr.setCompactionProgress("plan and more", "draft answer")
	if tr.compactText < 0 {
		t.Fatal("a non-empty text must create the compaction text block")
	}
	if tr.compactThinking >= tr.compactText {
		t.Fatalf("compaction blocks out of order: thinking=%d text=%d", tr.compactThinking, tr.compactText)
	}
	if rows := plainRows(&tr, tr.compactThinking); !strings.Contains(rows, "plan and more") {
		t.Fatalf("compaction thinking rows = %q, want the updated cumulative text", rows)
	}
	if rows := plainRows(&tr, tr.compactText); !strings.Contains(rows, "draft answer") {
		t.Fatalf("compaction text rows = %q, want the streamed answer", rows)
	}
	if got := len(tr.blocks); got != 2 {
		t.Fatalf("blocks = %d, want 2 live compaction blocks", got)
	}

	tr.clearCompactionStreaming()
	if len(tr.blocks) != 0 {
		t.Fatalf("blocks after clear = %d, want 0", len(tr.blocks))
	}
	if tr.compactThinking != -1 || tr.compactText != -1 {
		t.Fatalf("compaction indices after clear = (%d, %d), want (-1, -1)", tr.compactThinking, tr.compactText)
	}
	if len(tr.rows) != 0 {
		t.Fatalf("rows after clear = %d, want the cache reset", len(tr.rows))
	}
}

// TestTranscriptCompactionProgressKeepsThinkingBeforeTextEvenIfTextArrivesFirst
// pins the ordering invariant for the odd provider that streams text before
// reasoning: the thinking block is inserted ahead of the text block.
func TestTranscriptCompactionProgressKeepsThinkingBeforeTextEvenIfTextArrivesFirst(t *testing.T) {
	tr := newTranscript(DefaultTheme())
	tr.setSize(80, 40)

	tr.setCompactionProgress("", "answer first")
	if tr.compactText < 0 || tr.compactThinking >= 0 {
		t.Fatalf("indices after text-only snapshot = (thinking %d, text %d)", tr.compactThinking, tr.compactText)
	}
	tr.setCompactionProgress("reasoning later", "answer first")
	if tr.compactThinking < 0 {
		t.Fatal("the late thinking snapshot must create the thinking block")
	}
	if tr.compactThinking >= tr.compactText {
		t.Fatalf("ordering = (thinking %d, text %d), want thinking before text", tr.compactThinking, tr.compactText)
	}
	if rows := plainRows(&tr, tr.compactText); !strings.Contains(rows, "answer first") {
		t.Fatalf("compaction text rows = %q after insertion", rows)
	}
	if rows := plainRows(&tr, tr.compactThinking); !strings.Contains(rows, "reasoning later") {
		t.Fatalf("compaction thinking rows = %q after insertion", rows)
	}
}

// TestTranscriptCompactionProgressDoesNotDisturbActiveTurn proves the live
// compaction blocks are independent of a normal turn's streaming blocks:
// appending deltas to the turn keeps landing in the turn's blocks, and clearing
// the compaction stream leaves the turn's indices and text intact.
func TestTranscriptCompactionProgressDoesNotDisturbActiveTurn(t *testing.T) {
	tr := newTranscript(DefaultTheme())
	tr.setSize(80, 40)

	tr.setThinking("turn reasoning")
	tr.appendDelta("turn answer")
	turnThinking, turnAssistant := tr.activeThinking, tr.activeAssistant
	if turnThinking < 0 || turnAssistant < 0 {
		t.Fatalf("turn streaming indices = (%d, %d), want both live", turnThinking, turnAssistant)
	}

	tr.setCompactionProgress("compact reasoning", "compact answer")
	if tr.activeThinking != turnThinking || tr.activeAssistant != turnAssistant {
		t.Fatalf("compaction progress moved the turn indices: thinking %d→%d, assistant %d→%d",
			turnThinking, tr.activeThinking, turnAssistant, tr.activeAssistant)
	}
	if !strings.Contains(plainRows(&tr, turnThinking), "turn reasoning") {
		t.Fatalf("turn thinking rows were clobbered: %q", plainRows(&tr, turnThinking))
	}
	if !strings.Contains(plainRows(&tr, turnAssistant), "turn answer") {
		t.Fatalf("turn assistant rows were clobbered: %q", plainRows(&tr, turnAssistant))
	}

	// The turn keeps streaming while the compaction streams too.
	tr.appendDelta(" + more")
	if rows := plainRows(&tr, tr.activeAssistant); !strings.Contains(rows, "turn answer + more") {
		t.Fatalf("turn assistant rows after delta = %q", rows)
	}
	if rows := plainRows(&tr, tr.compactText); strings.Contains(rows, "+ more") {
		t.Fatalf("a turn delta leaked into the compaction block: %q", rows)
	}

	tr.clearCompactionStreaming()
	if tr.activeThinking != turnThinking || tr.activeAssistant != turnAssistant {
		t.Fatalf("turn indices after clear = (%d, %d), want (%d, %d)",
			tr.activeThinking, tr.activeAssistant, turnThinking, turnAssistant)
	}
	if len(tr.blocks) != 2 {
		t.Fatalf("blocks after clear = %d, want the turn's 2 blocks", len(tr.blocks))
	}
}

// TestTranscriptClearCompactionRemapsStreamingIndices covers the case where the
// compaction blocks sit before a normal turn's live blocks: clearing shifts the
// turn's indices down so they keep pointing at their own blocks.
func TestTranscriptClearCompactionRemapsStreamingIndices(t *testing.T) {
	tr := newTranscript(DefaultTheme())
	tr.setSize(80, 40)

	tr.setCompactionProgress("compact reasoning", "compact answer")
	tr.setThinking("turn reasoning")
	tr.appendDelta("turn answer")
	if tr.compactThinking != 0 || tr.compactText != 1 || tr.activeThinking != 2 || tr.activeAssistant != 3 {
		t.Fatalf("indices = compact (%d, %d), active (%d, %d), want 0,1,2,3",
			tr.compactThinking, tr.compactText, tr.activeThinking, tr.activeAssistant)
	}

	tr.clearCompactionStreaming()
	if len(tr.blocks) != 2 {
		t.Fatalf("blocks after clear = %d, want 2", len(tr.blocks))
	}
	if tr.activeThinking != 0 || tr.activeAssistant != 1 {
		t.Fatalf("active indices after clear = (%d, %d), want (0, 1)", tr.activeThinking, tr.activeAssistant)
	}
	if rows := plainRows(&tr, tr.activeThinking); !strings.Contains(rows, "turn reasoning") {
		t.Fatalf("remapped thinking block rows = %q", rows)
	}
	if rows := plainRows(&tr, tr.activeAssistant); !strings.Contains(rows, "turn answer") {
		t.Fatalf("remapped assistant block rows = %q", rows)
	}
	// The remapped blocks must still be streaming: a further delta lands in the
	// assistant block rather than appending a new one.
	tr.appendDelta(" + more")
	if len(tr.blocks) != 2 {
		t.Fatalf("blocks after post-clear delta = %d, want 2", len(tr.blocks))
	}
	if rows := plainRows(&tr, tr.activeAssistant); !strings.Contains(rows, "turn answer + more") {
		t.Fatalf("assistant rows after post-clear delta = %q", rows)
	}
}

// TestModelDiscardsCompactionProgressOnSettle walks every message that ends a
// compaction stream and asserts the live blocks are gone afterwards, so the
// partial output can never outlive its attempt.
func TestModelDiscardsCompactionProgressOnSettle(t *testing.T) {
	cases := []struct {
		name   string
		settle func(t *testing.T, m Model) Model
		setup  func(t *testing.T, m Model) Model
	}{
		{
			name: "retry report",
			settle: func(t *testing.T, m Model) Model {
				return apply(t, m, compactionMsg{ev: compactionRetryEvent()})
			},
		},
		{
			name: "final compaction result",
			settle: func(t *testing.T, m Model) Model {
				return apply(t, m, compactionMsg{ev: compactionFinalEvent()})
			},
		},
		{
			name: "a new attempt starts",
			setup: func(t *testing.T, m Model) Model {
				m = apply(t, m, compactionStartMsg{attempt: 1})
				m = apply(t, m, compactionProgressMsg{attempt: 1, thinking: "plan", text: "draft"})
				return m
			},
			settle: func(t *testing.T, m Model) Model {
				return apply(t, m, compactionStartMsg{attempt: 2})
			},
		},
		{
			name: "manual compact done",
			setup: func(t *testing.T, m Model) Model {
				// A manual attempt in flight, the state in which a manual
				// (RunID=="") progress frame is accepted.
				m.manualMaintInFlight = true
				return apply(t, m, compactionProgressMsg{attempt: 1, thinking: "plan", text: "draft"})
			},
			settle: func(t *testing.T, m Model) Model {
				m = apply(t, m, compactDoneMsg{summary: "context compacted", applied: true, ev: compactionFinalEvent()})
				if m.manualMaintInFlight {
					t.Fatal("compactDoneMsg did not clear the manual-in-flight flag")
				}
				return m
			},
		},
		{
			name: "manual rebuild done",
			setup: func(t *testing.T, m Model) Model {
				m.manualMaintInFlight = true
				return apply(t, m, compactionProgressMsg{attempt: 1, thinking: "plan", text: "draft"})
			},
			settle: func(t *testing.T, m Model) Model {
				m = apply(t, m, rebuildDoneMsg{summary: "context rebuilt", body: "## Goal\nx"})
				if m.manualMaintInFlight {
					t.Fatal("rebuildDoneMsg did not clear the manual-in-flight flag")
				}
				return m
			},
		},
		{
			name: "run end",
			settle: func(t *testing.T, m Model) Model {
				return apply(t, m, runEndMsg{})
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestHarnessWithFakeHost(t, &fakeHost{}, 80, 24)
			if tc.setup != nil {
				h.m = tc.setup(t, h.m)
			} else {
				h.m = apply(t, h.m, compactionProgressMsg{attempt: 1, thinking: "plan", text: "draft"})
			}
			if len(compactionBlockIndices(h.m.transcript)) != 2 {
				t.Fatalf("live compaction blocks before settle = %v, want 2", compactionBlockIndices(h.m.transcript))
			}
			h.m = tc.settle(t, h.m)
			if got := compactionBlockIndices(h.m.transcript); len(got) != 0 {
				t.Fatalf("live compaction blocks after settle = %v, want none", got)
			}
			for i, blk := range h.m.transcript.blocks {
				if blk.id == "compact-think" {
					t.Fatalf("block %d still holds a compaction thinking block after settle", i)
				}
			}
		})
	}
}

// compactionRetryEvent and compactionFinalEvent are the two compaction result
// shapes the discard test settles with.
func compactionRetryEvent() agentcore.CompactionEvent {
	return agentcore.CompactionEvent{
		Reason: "threshold", TokensBefore: 100, TokensAfter: 100, KeptCount: 10,
		Attempt: 1, ErrorMessage: "boom", Retrying: true,
	}
}

func compactionFinalEvent() agentcore.CompactionEvent {
	return agentcore.CompactionEvent{
		Reason: "threshold", TokensBefore: 100, TokensAfter: 40,
		SummarizedCount: 5, KeptCount: 2, Summary: "## Goal\nx", Attempt: 1,
	}
}

// TestHandleHostEventRoutesCompactionProgress proves the host frame reaches the
// live area for an automatic compaction (RunID set, always routed) and for a
// manual one (empty RunID) only while a manual maintenance attempt is in
// flight — the local TUI folds manual results through compactDoneMsg, so a
// trailing manual frame must not resurrect the blocks it cleared.
func TestHandleHostEventRoutesCompactionProgress(t *testing.T) {
	cases := []struct {
		name   string
		runID  string
		manual bool // a manual attempt is in flight
		want   bool // the frame must reach the live area
	}{
		{name: "automatic", runID: "r1", want: true},
		{name: "manual in flight", runID: "", manual: true, want: true},
		{name: "manual after settle", runID: "", manual: false, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// A host with a live event channel, so waitHostEvent really returns the
			// reader command that must stay armed either way.
			base, _ := newFrameHarness(t, 80, 24)
			base.manualMaintInFlight = tc.manual
			next, cmd := base.handleHostEvent(agenthost.CompactionProgress{
				RunID: tc.runID, Attempt: 1, Thinking: "plan", Text: "draft",
			})
			m, ok := next.(Model)
			if !ok {
				t.Fatalf("handleHostEvent returned %T, want Model", next)
			}
			if cmd == nil {
				t.Fatal("handleHostEvent must always re-arm the host frame reader")
			}
			if !tc.want {
				if len(compactionBlockIndices(m.transcript)) != 0 {
					t.Fatalf("runID %q outside a manual attempt created live compaction blocks: %v",
						tc.runID, compactionBlockIndices(m.transcript))
				}
				if got := len(m.transcript.blocks); got != 0 {
					t.Fatalf("a dropped frame changed the transcript: blocks = %d, want 0", got)
				}
				return
			}
			if m.transcript.compactThinking < 0 || m.transcript.compactText < 0 {
				t.Fatalf("runID %q: live compaction blocks = %v, want both", tc.runID, compactionBlockIndices(m.transcript))
			}
			if rows := plainRows(&m.transcript, m.transcript.compactThinking); !strings.Contains(rows, "plan") {
				t.Fatalf("runID %q: compaction thinking rows = %q", tc.runID, rows)
			}
			if rows := plainRows(&m.transcript, m.transcript.compactText); !strings.Contains(rows, "draft") {
				t.Fatalf("runID %q: compaction text rows = %q", tc.runID, rows)
			}
		})
	}
}

// TestTranscriptCompactionProgressReplacesLongerNonPrefixRewrite proves the
// compaction blocks handle a provider that rewrites its answer to a longer
// non-prefix text between two snapshots (more likely now the snapshots are
// throttled, so the consumer jumps over a prefix): the block must show the new
// snapshot whole, not the old prefix glued onto the new text. A shorter rewrite
// and an extending cumulative snapshot keep working as before.
func TestTranscriptCompactionProgressReplacesLongerNonPrefixRewrite(t *testing.T) {
	tr := newTranscript(DefaultTheme())
	tr.setSize(80, 40)

	tr.setCompactionProgress("aaaa", "aaaa")
	tr.setCompactionProgress("bbbbbbbb", "bbbbbbbb")

	think := plainRows(&tr, tr.compactThinking)
	if !strings.Contains(think, "bbbbbbbb") || strings.Contains(think, "aaaa") {
		t.Fatalf("compaction thinking rows = %q, want the replacement text only", think)
	}
	text := plainRows(&tr, tr.compactText)
	if !strings.Contains(text, "bbbbbbbb") || strings.Contains(text, "aaaa") {
		t.Fatalf("compaction text rows = %q, want the replacement text only", text)
	}

	// A cumulative extension after the rewrite still appends, not replaces.
	tr.setCompactionProgress("bbbbbbbb more", "bbbbbbbb more")
	if rows := plainRows(&tr, tr.compactText); !strings.Contains(rows, "bbbbbbbb more") {
		t.Fatalf("compaction text rows after extension = %q", rows)
	}

	// A shorter rewrite still resets to the new text.
	tr.setCompactionProgress("cc", "cc")
	if rows := plainRows(&tr, tr.compactText); !strings.Contains(rows, "cc") || strings.Contains(rows, "bbbb") {
		t.Fatalf("compaction text rows after shorter rewrite = %q, want only the new text", rows)
	}
	if rows := plainRows(&tr, tr.compactThinking); !strings.Contains(rows, "cc") || strings.Contains(rows, "bbbb") {
		t.Fatalf("compaction thinking rows after shorter rewrite = %q, want only the new text", rows)
	}
}
