// This file is the independent end-to-end TUI test for live compaction
// streaming: host CompactionProgress frames fill dedicated live thinking/text
// blocks (never the normal turn's streaming blocks), cumulative snapshots
// extend instead of duplicating, the view paints both thinking and content
// while streaming, the partial output is discarded on every settle signal while
// the final compaction card and the normal transcript stay intact, and normal
// assistant streaming still works afterwards.
package tui

import (
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
)

// newFrameHarness builds a sized model bound to a host whose event channel is
// returned, so tests can feed agenthost frames exactly as the bridge does.
func newFrameHarness(t *testing.T, width, height int) (Model, chan agenthost.Event) {
	t.Helper()
	t.Setenv("PIGO_HOME", t.TempDir())
	ch := make(chan agenthost.Event, 64)
	host := &eventHost{fakeHost: &fakeHost{}, ch: ch}
	m := NewModel(Options{}, host, nil, nil)
	stripBanner(&m)
	m = apply(t, m, tea.WindowSizeMsg{Width: width, Height: height})
	return m, ch
}

// foldFrame routes one host frame through the bridge message, the same path
// the tea loop uses, and returns the updated model.
func foldFrame(t *testing.T, m Model, ev agenthost.Event) Model {
	t.Helper()
	return apply(t, m, hostEventMsg{ev: ev})
}

// beginManualMaint marks a manual maintenance attempt as in flight on the model
// — the flag /compact, /rebuild and the sticky retry set before dispatching
// their off-loop command, and the condition under which a RunID=="" progress
// frame is accepted. Tests that fold a manual frame directly use it so they
// exercise the same gate production does.
func beginManualMaint(m Model) Model {
	m.manualMaintInFlight = true
	return m
}

// startManualCompact drives the real /compact entry point so the model enters
// the state the command sets (sticky compacting state, running, manual
// maintenance attempt in flight) without waiting for the off-loop reply. The
// returned command is deliberately not run: these tests fold the host frames
// and the completion message themselves.
func startManualCompact(t *testing.T, m Model) Model {
	t.Helper()
	next, cmd := m.runSlash("/compact")
	got, ok := next.(Model)
	if !ok {
		t.Fatalf("runSlash(/compact) returned %T, want Model", next)
	}
	if cmd == nil {
		t.Fatal("/compact returned no command")
	}
	return got
}

// startManualRebuild is startManualCompact's counterpart for /rebuild.
func startManualRebuild(t *testing.T, m Model) Model {
	t.Helper()
	next, cmd := m.runSlash("/rebuild")
	got, ok := next.(Model)
	if !ok {
		t.Fatalf("runSlash(/rebuild) returned %T, want Model", next)
	}
	if cmd == nil {
		t.Fatal("/rebuild returned no command")
	}
	return got
}

// liveCompactionBlocks returns the transcript indices of the live compaction
// streaming blocks (thinking and/or text), in order.
func liveCompactionBlocks(tr transcript) []int {
	var out []int
	if tr.compactThinking >= 0 {
		out = append(out, tr.compactThinking)
	}
	if tr.compactText >= 0 {
		out = append(out, tr.compactText)
	}
	return out
}

// plainBlockRows renders block i with styling stripped.
func plainBlockRows(tr *transcript, i int) string {
	return stripANSI(strings.Join(tr.blockRows(i), "\n"))
}

// compactionCardCount counts the tool-card blocks in the transcript (a
// compaction card is appended as one).
func compactionCardCount(tr transcript) int {
	n := 0
	for _, blk := range tr.blocks {
		if blk.card != nil {
			n++
		}
	}
	return n
}

// finalCompactionEvent is a successful automatic compaction.
func finalCompactionEvent() agentcore.CompactionEvent {
	return agentcore.CompactionEvent{
		Reason: "threshold", TokensBefore: 1000, TokensAfter: 400,
		SummarizedCount: 5, KeptCount: 2, Summary: "## Goal\ncompacted body", Attempt: 1,
	}
}

// TestTUICompactionFramesStreamLiveThenSettleToCard drives the automatic frame
// sequence end to end (turn delta, turn end, compaction start, three cumulative
// progress frames, compaction result, run end) and asserts the live area, the
// view, the discard and the surviving transcript.
func TestTUICompactionFramesStreamLiveThenSettleToCard(t *testing.T) {
	m, _ := newFrameHarness(t, 80, 32)

	// A normal turn streams and settles first (the loop compacts after it).
	m = foldFrame(t, m, agenthost.ThinkingDelta{RunID: "r1", Text: "turn reasoning"})
	m = foldFrame(t, m, agenthost.TextDelta{RunID: "r1", Delta: "turn answer"})
	final := agentcore.AssistantMessage{
		RoleField:  agentcore.RoleAssistant,
		StopReason: agentcore.StopReasonEndTurn,
		Content:    agentcore.ContentList{agentcore.NewTextContent("turn answer")},
	}
	m = foldFrame(t, m, agenthost.TurnEnd{RunID: "r1", Message: final})
	blocksBefore := len(m.transcript.blocks)

	m = foldFrame(t, m, agenthost.CompactionStart{RunID: "r1", Attempt: 1, Reason: "threshold", TokensBefore: 1000})
	m = foldFrame(t, m, agenthost.CompactionProgress{RunID: "r1", Attempt: 1, Thinking: "pl"})
	m = foldFrame(t, m, agenthost.CompactionProgress{RunID: "r1", Attempt: 1, Thinking: "plan"})
	m = foldFrame(t, m, agenthost.CompactionProgress{RunID: "r1", Attempt: 1, Thinking: "plan", Text: "dr"})
	m = foldFrame(t, m, agenthost.CompactionProgress{RunID: "r1", Attempt: 1, Thinking: "plan", Text: "draft"})

	// Live compaction blocks exist, in thinking-then-text order, with the
	// cumulative snapshot applied exactly once (no duplicated prefix).
	live := liveCompactionBlocks(m.transcript)
	if len(live) != 2 {
		t.Fatalf("live compaction blocks = %v, want 2 (thinking and text)", live)
	}
	thinkIdx, textIdx := m.transcript.compactThinking, m.transcript.compactText
	if thinkIdx >= textIdx {
		t.Fatalf("compaction blocks out of order: thinking=%d text=%d", thinkIdx, textIdx)
	}
	if got := m.transcript.blocks[thinkIdx].stream.text(); got != "plan" {
		t.Errorf("live compaction thinking text = %q, want %q", got, "plan")
	}
	if got := m.transcript.blocks[textIdx].stream.text(); got != "draft" {
		t.Errorf("live compaction text = %q, want %q", got, "draft")
	}
	if strings.Count(m.transcript.blocks[thinkIdx].stream.text(), "plan") != 1 {
		t.Error("thinking prefix was duplicated in the live compaction block")
	}
	if got := plainBlockRows(&m.transcript, textIdx); strings.Count(got, "draft") != 1 {
		t.Errorf("rendered compaction text rows duplicate the snapshot: %q", got)
	}

	// The view paints both the live thinking and the live content while the
	// compaction is still in flight.
	screen := m.View().Content
	plainScreen := stripANSI(screen)
	if !strings.Contains(plainScreen, "plan") {
		t.Errorf("view while streaming does not show the compaction thinking:\n%s", plainScreen)
	}
	if !strings.Contains(plainScreen, "draft") {
		t.Errorf("view while streaming does not show the compaction text:\n%s", plainScreen)
	}
	if len(m.transcript.blocks) != blocksBefore+2 {
		t.Errorf("blocks while streaming = %d, want the %d settled + 2 live compaction blocks",
			len(m.transcript.blocks), blocksBefore)
	}
	if compactionCardCount(m.transcript) != 0 {
		t.Error("no compaction card may be filed while the summary is still streaming")
	}

	// The result lands: live blocks are discarded and the compaction card is added.
	m = foldFrame(t, m, agenthost.Compaction{RunID: "r1", Ev: finalCompactionEvent()})
	if got := liveCompactionBlocks(m.transcript); len(got) != 0 {
		t.Fatalf("live compaction blocks after the result = %v, want none", got)
	}
	if m.transcript.compactThinking != -1 || m.transcript.compactText != -1 {
		t.Errorf("compaction indices after the result = (%d, %d), want (-1, -1)",
			m.transcript.compactThinking, m.transcript.compactText)
	}
	if compactionCardCount(m.transcript) != 1 {
		t.Fatalf("compaction cards = %d, want 1", compactionCardCount(m.transcript))
	}
	if len(m.transcript.blocks) != blocksBefore+1 {
		t.Errorf("blocks after the result = %d, want %d (settled transcript + card, no live scratch blocks)",
			len(m.transcript.blocks), blocksBefore+1)
	}
	// The settled normal transcript content is intact.
	trText := stripANSI(transcriptText(m.transcript))
	if !strings.Contains(trText, "turn answer") {
		t.Errorf("normal assistant answer lost after compaction:\n%s", trText)
	}
	if !strings.Contains(trText, "turn reasoning") {
		t.Errorf("normal thinking lost after compaction:\n%s", trText)
	}

	// The run ends, then a second run's normal assistant streaming still works:
	// deltas land in a fresh assistant block, not in a leftover compaction one.
	m = foldFrame(t, m, agenthost.Done{RunID: "r1"})
	m = foldFrame(t, m, agenthost.TextDelta{RunID: "r2", Delta: "second turn "})
	m = foldFrame(t, m, agenthost.TextDelta{RunID: "r2", Delta: "answer"})
	if m.transcript.activeAssistant < 0 {
		t.Fatal("assistant streaming after compaction did not open a block")
	}
	if got := plainBlockRows(&m.transcript, m.transcript.activeAssistant); !strings.Contains(got, "second turn answer") {
		t.Errorf("post-compaction assistant rows = %q, want the streamed text", got)
	}
	if len(liveCompactionBlocks(m.transcript)) != 0 {
		t.Errorf("stale compaction blocks reappeared: %v", liveCompactionBlocks(m.transcript))
	}
	if got := stripANSI(m.View().Content); !strings.Contains(got, "second turn answer") {
		t.Errorf("view after post-compaction streaming does not show the answer:\n%s", got)
	}
}

// TestTUICompactionProgressDoesNotDisturbActiveTurn proves a compaction
// snapshot arriving while a normal turn's thinking/assistant blocks are still
// streaming never redirects those blocks: the turn's indices stay put, its
// deltas keep landing in its own block, and discarding the compaction output
// leaves the live turn untouched.
func TestTUICompactionProgressDoesNotDisturbActiveTurn(t *testing.T) {
	m, _ := newFrameHarness(t, 80, 32)
	m = foldFrame(t, m, agenthost.ThinkingDelta{RunID: "r1", Text: "turn thoughts"})
	m = foldFrame(t, m, agenthost.TextDelta{RunID: "r1", Delta: "turn "})
	turnThink, turnText := m.transcript.activeThinking, m.transcript.activeAssistant
	if turnThink < 0 || turnText < 0 {
		t.Fatalf("turn streaming indices = (%d, %d), want both live", turnThink, turnText)
	}

	m = foldFrame(t, m, agenthost.CompactionProgress{RunID: "r1", Attempt: 1, Thinking: "c1", Text: "s1"})
	if m.transcript.activeThinking != turnThink || m.transcript.activeAssistant != turnText {
		t.Fatalf("compaction progress moved the turn indices: thinking %d→%d assistant %d→%d",
			turnThink, m.transcript.activeThinking, turnText, m.transcript.activeAssistant)
	}
	// A turn delta while the compaction streams lands in the turn block.
	m = foldFrame(t, m, agenthost.TextDelta{RunID: "r1", Delta: "answer"})
	if got := plainBlockRows(&m.transcript, m.transcript.activeAssistant); !strings.Contains(got, "turn answer") {
		t.Errorf("turn assistant rows = %q, want %q", got, "turn answer")
	}
	if got := m.transcript.blocks[m.transcript.compactText].stream.text(); got != "s1" {
		t.Errorf("compaction text = %q, want s1 (turn delta must not leak)", got)
	}

	// A fuller cumulative snapshot extends the compaction blocks instead of
	// duplicating, and still leaves the turn blocks alone.
	m = foldFrame(t, m, agenthost.CompactionProgress{RunID: "r1", Attempt: 1, Thinking: "c1 and more", Text: "s1 plus more"})
	if got := m.transcript.blocks[m.transcript.compactThinking].stream.text(); got != "c1 and more" {
		t.Errorf("compaction thinking = %q, want the cumulative replacement", got)
	}
	if got := m.transcript.blocks[m.transcript.compactText].stream.text(); got != "s1 plus more" {
		t.Errorf("compaction text = %q, want the cumulative replacement", got)
	}
	if got := plainBlockRows(&m.transcript, m.transcript.compactText); strings.Count(got, "s1") != 1 {
		t.Errorf("compaction text rows duplicate the cumulative snapshot: %q", got)
	}
	if got := m.transcript.blocks[m.transcript.activeAssistant].stream.text(); got != "turn answer" {
		t.Errorf("turn assistant stream text = %q, want %q", got, "turn answer")
	}

	// Discarding the compaction output (a settle signal) leaves the live turn
	// streaming: the next delta still appends to the same block.
	m = foldFrame(t, m, agenthost.Compaction{RunID: "r1", Ev: finalCompactionEvent()})
	if len(liveCompactionBlocks(m.transcript)) != 0 {
		t.Fatalf("compaction blocks survived the result: %v", liveCompactionBlocks(m.transcript))
	}
	if m.transcript.activeAssistant < 0 || m.transcript.activeThinking < 0 {
		t.Fatalf("turn streaming indices after discard = (%d, %d), want both live",
			m.transcript.activeThinking, m.transcript.activeAssistant)
	}
	m = foldFrame(t, m, agenthost.TextDelta{RunID: "r1", Delta: "!"})
	if got := m.transcript.blocks[m.transcript.activeAssistant].stream.text(); got != "turn answer!" {
		t.Errorf("turn assistant stream after discard = %q, want %q", got, "turn answer!")
	}
	if got := plainBlockRows(&m.transcript, m.transcript.activeThinking); !strings.Contains(got, "turn thoughts") {
		t.Errorf("turn thinking rows after discard = %q", got)
	}
}

// TestTUICompactionProgressDiscardedOnSettleSignals walks every message that
// ends a compaction stream and asserts, with a settled transcript block present
// throughout, that the live compaction blocks are removed while the existing
// transcript content and its indices stay intact.
func TestTUICompactionProgressDiscardedOnSettleSignals(t *testing.T) {
	type settleCase struct {
		name       string
		setup      func(t *testing.T, m Model) Model
		settle     func(t *testing.T, m Model) Model
		wantBlocks int // extra transcript blocks the settle is expected to add
		wantCard   bool
	}
	retryEv := agentcore.CompactionEvent{
		Reason: "threshold", TokensBefore: 1000, TokensAfter: 1000, KeptCount: 5,
		Attempt: 1, ErrorMessage: "transient failure", Retrying: true,
	}
	cases := []settleCase{
		{
			name: "compactionMsg provider-held",
			settle: func(t *testing.T, m Model) Model {
				return apply(t, m, compactionMsg{ev: retryEv})
			},
			wantBlocks: 2, // paused status line + compaction card
			wantCard:   true,
		},
		{
			name: "compactionMsg final",
			settle: func(t *testing.T, m Model) Model {
				return apply(t, m, compactionMsg{ev: finalCompactionEvent()})
			},
			wantBlocks: 1, // the compaction card
			wantCard:   true,
		},
		{
			name: "compactionStartMsg new attempt",
			setup: func(t *testing.T, m Model) Model {
				m = foldFrame(t, m, agenthost.CompactionStart{RunID: "r1", Attempt: 1})
				return foldFrame(t, m, agenthost.CompactionProgress{RunID: "r1", Attempt: 1, Thinking: "first try", Text: "draft"})
			},
			settle: func(t *testing.T, m Model) Model {
				return foldFrame(t, m, agenthost.CompactionStart{RunID: "r1", Attempt: 2})
			},
		},
		{
			name: "compactDoneMsg manual",
			setup: func(t *testing.T, m Model) Model {
				// A manual attempt is in flight, which is the state in which a
				// RunID=="" frame is accepted.
				m = beginManualMaint(m)
				return foldFrame(t, m, agenthost.CompactionProgress{RunID: "", Attempt: 1, Thinking: "manual plan", Text: "manual draft"})
			},
			settle: func(t *testing.T, m Model) Model {
				return apply(t, m, compactDoneMsg{summary: "context compacted", applied: true, ev: finalCompactionEvent()})
			},
			wantBlocks: 2, // the status line + the compaction card
			wantCard:   true,
		},
		{
			name: "compactDoneMsg failure",
			setup: func(t *testing.T, m Model) Model {
				m = beginManualMaint(m)
				return foldFrame(t, m, agenthost.CompactionProgress{RunID: "", Attempt: 1, Thinking: "manual plan", Text: "manual draft"})
			},
			settle: func(t *testing.T, m Model) Model {
				return apply(t, m, compactDoneMsg{err: errTestCompaction, summary: "compaction failed"})
			},
			wantBlocks: 1, // the failure status line
		},
		{
			name: "rebuildDoneMsg",
			setup: func(t *testing.T, m Model) Model {
				m = beginManualMaint(m)
				return foldFrame(t, m, agenthost.CompactionProgress{RunID: "", Attempt: 1, Thinking: "rebuild plan", Text: "rebuild draft"})
			},
			settle: func(t *testing.T, m Model) Model {
				return apply(t, m, rebuildDoneMsg{summary: "context rebuilt from compaction (no checkpoint)", body: "## Goal\nx"})
			},
			wantBlocks: 2, // the status line + the rebuild checkpoint card
			wantCard:   true,
		},
		{
			name: "runEndMsg",
			settle: func(t *testing.T, m Model) Model {
				return apply(t, m, runEndMsg{})
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, _ := newFrameHarness(t, 80, 32)
			// One settled transcript entry that must survive every settle signal.
			m.transcript.addSystem("settled line")
			m.transcript.reflow()
			baseline := len(m.transcript.blocks)

			if tc.setup != nil {
				m = tc.setup(t, m)
			} else {
				m = foldFrame(t, m, agenthost.CompactionProgress{RunID: "r1", Attempt: 1, Thinking: "plan", Text: "draft"})
			}
			if got := liveCompactionBlocks(m.transcript); len(got) != 2 {
				t.Fatalf("live compaction blocks before settle = %v, want 2", got)
			}
			cardsBefore := compactionCardCount(m.transcript)

			m = tc.settle(t, m)

			if got := liveCompactionBlocks(m.transcript); len(got) != 0 {
				t.Fatalf("live compaction blocks after settle = %v, want none", got)
			}
			for i, blk := range m.transcript.blocks {
				if blk.id == "compact-think" {
					t.Fatalf("block %d still holds the compaction thinking block after settle", i)
				}
			}
			if !strings.Contains(stripANSI(transcriptText(m.transcript)), "settled line") {
				t.Errorf("the settled transcript line was lost on settle")
			}
			if got := len(m.transcript.blocks); got != baseline+tc.wantBlocks {
				t.Errorf("blocks after settle = %d, want %d (settled line + %d settle blocks)",
					got, baseline+tc.wantBlocks, tc.wantBlocks)
			}
			if tc.wantCard && compactionCardCount(m.transcript) != cardsBefore+1 {
				t.Errorf("compaction cards = %d, want %d", compactionCardCount(m.transcript), cardsBefore+1)
			}
			if !tc.wantCard && compactionCardCount(m.transcript) != cardsBefore {
				t.Errorf("no compaction card expected for %s, got %d cards",
					tc.name, compactionCardCount(m.transcript))
			}
			// The transcript indices are consistent: every live streaming index
			// (if any) points at a real block.
			for _, idx := range []int{m.transcript.activeThinking, m.transcript.activeAssistant} {
				if idx >= len(m.transcript.blocks) {
					t.Errorf("streaming index %d out of range for %d blocks", idx, len(m.transcript.blocks))
				}
			}
		})
	}
}

// TestTUICompactionProgressCumulativeReplacement checks the cumulative
// semantics across one compaction: a later fuller snapshot replaces/extends the
// previous one in place (same block, single copy of the prefix), and a shorter
// snapshot after it does not leave stale text behind in the rendered rows.
func TestTUICompactionProgressCumulativeReplacement(t *testing.T) {
	m, _ := newFrameHarness(t, 60, 30)
	steps := []struct {
		thinking, text string
	}{
		{"one", ""},
		{"one two", ""},
		{"one two", "alpha"},
		{"one two", "alpha beta"},
	}
	for _, s := range steps {
		m = foldFrame(t, m, agenthost.CompactionProgress{RunID: "r9", Attempt: 1, Thinking: s.thinking, Text: s.text})
	}
	if len(m.transcript.blocks) != 2 {
		t.Fatalf("blocks = %d, want 2 (no blocks appended per snapshot)", len(m.transcript.blocks))
	}
	thinkIdx, textIdx := m.transcript.compactThinking, m.transcript.compactText
	if got := m.transcript.blocks[thinkIdx].stream.text(); got != "one two" {
		t.Errorf("thinking = %q, want %q", got, "one two")
	}
	if got := m.transcript.blocks[textIdx].stream.text(); got != "alpha beta" {
		t.Errorf("text = %q, want %q", got, "alpha beta")
	}
	rows := plainBlockRows(&m.transcript, textIdx)
	if strings.Count(rows, "alpha") != 1 || strings.Count(rows, "beta") != 1 {
		t.Errorf("compaction text rows duplicate or lose content: %q", rows)
	}
	if got := plainBlockRows(&m.transcript, thinkIdx); strings.Count(got, "one") != 1 || strings.Count(got, "two") != 1 {
		t.Errorf("compaction thinking rows duplicate or lose content: %q", got)
	}
}

// errTestCompaction is a stand-in failure for the manual-compaction settle case.
var errTestCompaction = errString("summarizer down")

type errString string

func (e errString) Error() string { return string(e) }

// TestTUICompactionProgressDoesNotDisturbActiveTurnIndicesOnClear covers the
// remap when the compaction blocks sit before a live normal turn (the unlikely
// but legal ordering): after the clear the turn's indices still point at its
// own blocks. It also uses the model path (not the transcript directly) so the
// wiring is exercised.
func TestTUICompactionProgressDoesNotDisturbActiveTurnIndicesOnClear(t *testing.T) {
	m, _ := newFrameHarness(t, 80, 30)

	// Compaction streams first (a manual attempt is in flight, so its RunID==""
	// frames are accepted), then a turn starts streaming.
	m = beginManualMaint(m)
	m = foldFrame(t, m, agenthost.CompactionProgress{RunID: "", Attempt: 1, Thinking: "compact thought", Text: "compact text"})
	m = foldFrame(t, m, agenthost.ThinkingDelta{RunID: "r2", Text: "turn thought"})
	m = foldFrame(t, m, agenthost.TextDelta{RunID: "r2", Delta: "turn text"})
	turnThink, turnText := m.transcript.activeThinking, m.transcript.activeAssistant
	if turnThink < 0 || turnText < 0 {
		t.Fatalf("turn indices = (%d, %d), want both live", turnThink, turnText)
	}

	m = foldFrame(t, m, agenthost.Compaction{RunID: "r2", Ev: finalCompactionEvent()})
	if len(liveCompactionBlocks(m.transcript)) != 0 {
		t.Fatalf("compaction blocks survived: %v", liveCompactionBlocks(m.transcript))
	}
	if m.transcript.activeThinking < 0 || m.transcript.activeAssistant < 0 {
		t.Fatalf("turn indices after clear = (%d, %d), want both live",
			m.transcript.activeThinking, m.transcript.activeAssistant)
	}
	m = foldFrame(t, m, agenthost.TextDelta{RunID: "r2", Delta: " more"})
	if got := m.transcript.blocks[m.transcript.activeAssistant].stream.text(); got != "turn text more" {
		t.Errorf("turn assistant after remap = %q, want %q", got, "turn text more")
	}
	if got := plainBlockRows(&m.transcript, m.transcript.activeThinking); !strings.Contains(got, "turn thought") {
		t.Errorf("turn thinking after remap = %q", got)
	}
}

// TestTUICompactionProgressLateFrameAfterManualSettleIsDropped pins the fix for
// the defect found during independent testing (see the test-phase report, D1):
//
// The manual /compact and /rebuild paths return their result as a tea.Cmd reply
// (compactDoneMsg / rebuildDoneMsg) while the host's CompactionProgress frames
// are read one at a time by the separate reader command. The host emits the
// progress frames into its buffered event channel during the summarization, so
// when the reply lands the model can still have buffered progress frames to
// fold in afterwards. Folding one in used to re-create the live compaction
// blocks that compactDoneMsg/rebuildDoneMsg had just discarded, leaving a ghost
// live area in an idle TUI until the next run end or compaction.
//
// The model now accepts a RunID=="" progress frame only while a manual
// maintenance attempt is actually in flight, so a trailing frame is dropped —
// and the frame reader is still re-armed (a nil command would break the chain).
func TestTUICompactionProgressLateFrameAfterManualSettleIsDropped(t *testing.T) {
	for _, tc := range []struct {
		name   string
		start  func(t *testing.T, m Model) Model
		settle func(t *testing.T, m Model) Model
	}{
		{
			name:  "manual compact",
			start: startManualCompact,
			settle: func(t *testing.T, m Model) Model {
				return apply(t, m, compactDoneMsg{summary: "context compacted", applied: true, ev: finalCompactionEvent()})
			},
		},
		{
			name:  "manual rebuild",
			start: startManualRebuild,
			settle: func(t *testing.T, m Model) Model {
				return apply(t, m, rebuildDoneMsg{summary: "context rebuilt from compaction (no checkpoint)", body: "## Goal\nx"})
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, _ := newFrameHarness(t, 80, 30)
			// The real entry point: the attempt is in flight, so its RunID==""
			// progress frames belong to it and are rendered live.
			m = tc.start(t, m)
			if !m.manualMaintInFlight {
				t.Fatalf("the manual entry point did not mark the attempt in flight")
			}
			m = foldFrame(t, m, agenthost.CompactionProgress{RunID: "", Attempt: 1, Thinking: "plan", Text: "draft"})
			if got := liveCompactionBlocks(m.transcript); len(got) != 2 {
				t.Fatalf("live compaction blocks while the attempt is in flight = %v, want 2", got)
			}

			m = tc.settle(t, m)
			if got := liveCompactionBlocks(m.transcript); len(got) != 0 {
				t.Fatalf("live compaction blocks after settle = %v, want none", got)
			}
			if m.manualMaintInFlight {
				t.Fatal("the settle message did not clear the manual-in-flight flag")
			}
			blocksAfterSettle := len(m.transcript.blocks)

			// The trailing frame that was buffered in the host event channel while
			// the off-loop reply was on its way.
			m, cmd := updateModel(t, m, hostEventMsg{ev: agenthost.CompactionProgress{RunID: "", Attempt: 1, Thinking: "plan", Text: "draft"}})
			if got := liveCompactionBlocks(m.transcript); len(got) != 0 {
				t.Fatalf("a late progress frame resurrected the live compaction blocks: %v", got)
			}
			if got := len(m.transcript.blocks); got != blocksAfterSettle {
				t.Fatalf("a late progress frame changed the transcript: blocks %d -> %d", blocksAfterSettle, got)
			}
			if cmd == nil {
				t.Fatal("a dropped late frame must still re-arm the host frame reader")
			}
		})
	}
}

// TestTUICompactionProgressFrameWithoutManualOpIsDropped states the gate on its
// own: a RunID=="" frame with no manual attempt in flight is ignored (no live
// blocks, no transcript change) while the reader is re-armed, whereas an
// automatic frame (non-empty RunID) is still routed unconditionally.
func TestTUICompactionProgressFrameWithoutManualOpIsDropped(t *testing.T) {
	m, _ := newFrameHarness(t, 80, 30)
	m.transcript.addSystem("settled line")
	m.transcript.reflow()
	baseline := len(m.transcript.blocks)
	if m.manualMaintInFlight {
		t.Fatal("a fresh model must not report a manual operation in flight")
	}

	m, cmd := updateModel(t, m, hostEventMsg{ev: agenthost.CompactionProgress{RunID: "", Attempt: 1, Thinking: "plan", Text: "draft"}})
	if got := liveCompactionBlocks(m.transcript); len(got) != 0 {
		t.Fatalf("a RunID==\"\" frame outside a manual attempt created blocks: %v", got)
	}
	if got := len(m.transcript.blocks); got != baseline {
		t.Fatalf("a dropped frame changed the transcript: blocks %d -> %d", baseline, got)
	}
	if cmd == nil {
		t.Fatal("a dropped frame must still re-arm the host frame reader")
	}

	// An automatic compaction names its run and is ordered on one channel, so it
	// keeps routing even though no manual operation is in flight.
	m = foldFrame(t, m, agenthost.CompactionProgress{RunID: "r1", Attempt: 1, Thinking: "auto plan", Text: "auto draft"})
	if got := liveCompactionBlocks(m.transcript); len(got) != 2 {
		t.Fatalf("an automatic progress frame was dropped: live blocks = %v, want 2", got)
	}
}

// TestTUICompactionProgressTextFirstInsertionKeepsTurnIndices covers the
// ordering edge where a provider streams text before reasoning: the thinking
// block is inserted ahead of the compaction text block, and the insertion must
// shift every live streaming index (the compaction text and any normal turn
// block after the insert point) so none of them ends up pointing at the wrong
// block.
func TestTUICompactionProgressTextFirstInsertionKeepsTurnIndices(t *testing.T) {
	t.Run("turn block before the compaction blocks stays put", func(t *testing.T) {
		m, _ := newFrameHarness(t, 80, 30)
		m = beginManualMaint(m)
		m = foldFrame(t, m, agenthost.TextDelta{RunID: "r1", Delta: "turn text"})
		m = foldFrame(t, m, agenthost.CompactionProgress{RunID: "", Attempt: 1, Text: "compact answer"})
		if m.transcript.compactText < 0 || m.transcript.compactThinking >= 0 {
			t.Fatalf("after text-only snapshot: compactThinking=%d compactText=%d",
				m.transcript.compactThinking, m.transcript.compactText)
		}
		turnIdx := m.transcript.activeAssistant

		m = foldFrame(t, m, agenthost.CompactionProgress{RunID: "", Attempt: 1, Thinking: "compact reasoning", Text: "compact answer"})
		if m.transcript.compactThinking < 0 {
			t.Fatal("the late thinking snapshot did not create the compaction thinking block")
		}
		if m.transcript.compactThinking >= m.transcript.compactText {
			t.Fatalf("order = thinking %d, text %d; want thinking first",
				m.transcript.compactThinking, m.transcript.compactText)
		}
		if m.transcript.activeAssistant != turnIdx {
			t.Errorf("turn assistant index = %d, want %d (the insertion is after it)",
				m.transcript.activeAssistant, turnIdx)
		}
		if got := m.transcript.blocks[m.transcript.activeAssistant].stream.text(); got != "turn text" {
			t.Errorf("turn assistant text after insertion = %q, want %q", got, "turn text")
		}
		if got := m.transcript.blocks[m.transcript.compactText].stream.text(); got != "compact answer" {
			t.Errorf("compaction text after insertion = %q, want %q", got, "compact answer")
		}
		if got := m.transcript.blocks[m.transcript.compactThinking].stream.text(); got != "compact reasoning" {
			t.Errorf("compaction thinking after insertion = %q, want %q", got, "compact reasoning")
		}
		// The turn keeps streaming into its own block.
		m = foldFrame(t, m, agenthost.TextDelta{RunID: "r1", Delta: " more"})
		if got := m.transcript.blocks[m.transcript.activeAssistant].stream.text(); got != "turn text more" {
			t.Errorf("turn assistant after post-insertion delta = %q, want %q", got, "turn text more")
		}
	})

	t.Run("turn block after the insert point shifts", func(t *testing.T) {
		m, _ := newFrameHarness(t, 80, 30)
		// Compaction text first (index 0), then a turn starts streaming after it.
		m = beginManualMaint(m)
		m = foldFrame(t, m, agenthost.CompactionProgress{RunID: "", Attempt: 1, Text: "compact answer"})
		m = foldFrame(t, m, agenthost.TextDelta{RunID: "r1", Delta: "turn text"})
		turnIdx := m.transcript.activeAssistant
		if turnIdx != 1 {
			t.Fatalf("turn assistant index = %d, want 1 (after the compaction text block)", turnIdx)
		}

		// The late thinking block is inserted at index 0, shifting the compaction
		// text and the turn's assistant block down by one.
		m = foldFrame(t, m, agenthost.CompactionProgress{RunID: "", Attempt: 1, Thinking: "compact reasoning", Text: "compact answer"})
		if m.transcript.compactThinking != 0 || m.transcript.compactText != 1 || m.transcript.activeAssistant != 2 {
			t.Fatalf("indices after insertion = thinking %d, text %d, turn %d; want 0, 1, 2",
				m.transcript.compactThinking, m.transcript.compactText, m.transcript.activeAssistant)
		}
		if got := m.transcript.blocks[m.transcript.activeAssistant].stream.text(); got != "turn text" {
			t.Errorf("turn assistant text after shift = %q, want %q", got, "turn text")
		}
		if got := m.transcript.blocks[m.transcript.compactText].stream.text(); got != "compact answer" {
			t.Errorf("compaction text after shift = %q, want %q", got, "compact answer")
		}
		m = foldFrame(t, m, agenthost.TextDelta{RunID: "r1", Delta: " more"})
		if got := m.transcript.blocks[m.transcript.activeAssistant].stream.text(); got != "turn text more" {
			t.Errorf("turn assistant after shifted delta = %q, want %q", got, "turn text more")
		}
	})
}

// busyFrameHarness is newFrameHarness with a host whose published snapshot says
// a prompt run owns the session, so recoverBusyDisplay has a live run to
// re-derive from when a maintenance command is refused as ErrBusy.
func busyFrameHarness(t *testing.T, width, height int) (Model, chan agenthost.Event) {
	t.Helper()
	t.Setenv("PIGO_HOME", t.TempDir())
	ch := make(chan agenthost.Event, 64)
	host := &eventHost{fakeHost: busyRunHost(), ch: ch}
	m := NewModel(Options{}, host, nil, nil)
	stripBanner(&m)
	m = apply(t, m, tea.WindowSizeMsg{Width: width, Height: height})
	m.running = true
	m.spinner.begin(time.Now(), "")
	return m, ch
}

// TestTUICompactionBusyRefusalKeepsTheLiveStream proves a manual attempt the
// host refused as ErrBusy leaves the live compaction blocks alone. A refused
// attempt never produced, and never owned, any progress: the blocks on screen
// belong to the real owner of the session (here an automatic compaction inside
// a running turn), so clearing them would blank a stream that is still going.
func TestTUICompactionBusyRefusalKeepsTheLiveStream(t *testing.T) {
	for _, tc := range []struct {
		name   string
		refuse func(t *testing.T, m Model) Model
	}{
		{"compact", func(t *testing.T, m Model) Model {
			return apply(t, m, compactDoneMsg{err: agenthost.ErrBusy})
		}},
		{"rebuild", func(t *testing.T, m Model) Model {
			return apply(t, m, rebuildDoneMsg{err: agenthost.ErrBusy})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, _ := busyFrameHarness(t, 80, 30)
			// An automatic compaction is streaming: non-empty RunID, so it routes
			// unconditionally and its blocks are the live stream on screen.
			m = foldFrame(t, m, agenthost.CompactionStart{RunID: "r1", Attempt: 1, Reason: "threshold", TokensBefore: 1000})
			m = foldFrame(t, m, agenthost.CompactionProgress{RunID: "r1", Attempt: 1, Thinking: "auto plan", Text: "auto draft"})
			if got := liveCompactionBlocks(m.transcript); len(got) != 2 {
				t.Fatalf("live compaction blocks before the refusal = %v, want 2", got)
			}

			m = tc.refuse(t, m)

			if got := liveCompactionBlocks(m.transcript); len(got) != 2 {
				t.Fatalf("a busy refusal cleared another operation's live compaction blocks: %v", got)
			}
			if got := m.transcript.blocks[m.transcript.compactThinking].stream.text(); got != "auto plan" {
				t.Errorf("live compaction thinking after the refusal = %q, want %q", got, "auto plan")
			}
			if got := m.transcript.blocks[m.transcript.compactText].stream.text(); got != "auto draft" {
				t.Errorf("live compaction text after the refusal = %q, want %q", got, "auto draft")
			}
			if m.manualMaintInFlight {
				t.Error("a refused attempt must still clear the manual-in-flight flag")
			}
			// The refusal must not take the live run's indicators down either.
			if !m.running || !m.spinner.running {
				t.Error("a busy refusal must not clear the running state of the live run")
			}
		})
	}
}

// TestTUICompactionFailureStillClearsTheLiveStream is the counterpart: a genuine
// failure (not ErrBusy) owns the stream it started, so it does clear it.
func TestTUICompactionFailureStillClearsTheLiveStream(t *testing.T) {
	m, _ := newFrameHarness(t, 80, 30)
	m = beginManualMaint(m)
	m = foldFrame(t, m, agenthost.CompactionProgress{RunID: "", Attempt: 1, Thinking: "manual plan", Text: "manual draft"})
	if got := liveCompactionBlocks(m.transcript); len(got) != 2 {
		t.Fatalf("live compaction blocks before the failure = %v, want 2", got)
	}
	m = apply(t, m, compactDoneMsg{err: errTestCompaction})
	if got := liveCompactionBlocks(m.transcript); len(got) != 0 {
		t.Fatalf("a genuine failure left live compaction blocks behind: %v", got)
	}
}

// TestTUICompactionBusyRefusalOnFreshStreamClearsNothing builds the same refusal
// when no compaction is streaming at all: nothing to clear, nothing created.
func TestTUICompactionBusyRefusalOnFreshStreamClearsNothing(t *testing.T) {
	m, _ := busyFrameHarness(t, 80, 30)
	m.transcript.addSystem("settled line")
	m.transcript.reflow()
	baseline := len(m.transcript.blocks)
	m = apply(t, m, compactDoneMsg{err: agenthost.ErrBusy})
	// The only block the refusal may add is its own transcript line.
	if got := len(m.transcript.blocks); got > baseline+1 {
		t.Fatalf("blocks after a busy refusal = %d, want at most %d (the settled line plus the refusal)", got, baseline+1)
	}
	if len(liveCompactionBlocks(m.transcript)) != 0 {
		t.Fatalf("a busy refusal created live compaction blocks: %v", liveCompactionBlocks(m.transcript))
	}
	if m.manualMaintInFlight {
		t.Error("a refused attempt must not leave the manual-in-flight flag set")
	}
}

// TestTUIRebuildIsRefusedWhileARunIsInFlight proves /rebuild has the same local
// guard /compact has: a rebuild during a run is refused in the transcript
// without a command, without the spinner, and without claiming the compaction
// stream.
func TestTUIRebuildIsRefusedWhileARunIsInFlight(t *testing.T) {
	m, _ := newFrameHarness(t, 80, 30)
	m.h = &fakeHost{}
	m.running = true
	m.transcript.reflow()
	blocksBefore := len(m.transcript.blocks)

	next, cmd := m.runSlash("/rebuild")
	got, ok := next.(Model)
	if !ok {
		t.Fatalf("runSlash(/rebuild) returned %T, want Model", next)
	}
	if cmd != nil {
		t.Error("a refused /rebuild must not schedule the off-loop rebuild command")
	}
	if !strings.Contains(stripANSI(transcriptText(got.transcript)), "(rebuild unavailable while a run is in progress)") {
		t.Errorf("the refusal was not reported:\n%s", stripANSI(transcriptText(got.transcript)))
	}
	if got.manualMaintInFlight {
		t.Error("a refused /rebuild must not claim the manual maintenance stream")
	}
	if !got.running {
		t.Error("a refused /rebuild must not clear the live run's running flag")
	}
	if got.spinner.running {
		t.Error("a refused /rebuild must not start the maintenance spinner")
	}
	// The refusal line is the only thing added to the transcript.
	if len(got.transcript.blocks) < blocksBefore {
		t.Fatalf("blocks shrank: %d -> %d", blocksBefore, len(got.transcript.blocks))
	}
	for _, blk := range got.transcript.blocks {
		if blk.id == "compact-think" {
			t.Fatal("a refused /rebuild created a live compaction block")
		}
	}
}
