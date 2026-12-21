package tui

// Tests for the remote-resync path (resync.go, spec-host-standard-interface
// §7.2, TC-TUI-006, TC-TUI-014): a host that rebuilt its sequence hands over one
// authoritative snapshot — the committed history plus the unfinished turn's tail
// — and an in-band RebuildReady frame places that snapshot in the event stream.
// The model must converge on history + tail exactly once, whichever frames the
// old two-reader design would have delivered first, and the next live delta must
// continue the same stream cursor.

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
)

// rebuildHost is a fakeHost that also publishes an authoritative rebuild
// snapshot, the way internal/hostremote does for a remote session. The local
// host and the plain fakeHost do not, which is what keeps the rebuild path
// remote-only.
type rebuildHost struct {
	*fakeHost
	rebuilds chan agenthost.RebuildSnapshot
}

func (r *rebuildHost) Rebuilds() <-chan agenthost.RebuildSnapshot { return r.rebuilds }

// newRebuildHarness builds a model over a rebuild-capable host with the startup
// splash stripped, sized so the transcript can be inspected row by row.
func newRebuildHarness(t *testing.T) (*testHarness, *rebuildHost) {
	t.Helper()
	t.Setenv("PIGO_HOME", t.TempDir())
	host := &rebuildHost{fakeHost: &fakeHost{}, rebuilds: make(chan agenthost.RebuildSnapshot, 1)}
	m := NewModel(Options{}, host, nil, nil)
	stripBanner(&m)
	h := newTestHarnessForModel(t, m)
	h.resize(100, 30)
	return h, host
}

// deliverRebuild pushes one snapshot into the host's rebuild channel and then
// feeds the in-band RebuildReady frame that places it in the event stream, which
// is exactly what internal/hostremote does on a full rebuild.
func deliverRebuild(h *testHarness, host *rebuildHost, snap agenthost.RebuildSnapshot) {
	if snap.Generation == 0 {
		snap.Generation = 1
	}
	host.rebuilds <- snap
	h.apply(hostEventMsg{ev: agenthost.RebuildReady{Generation: snap.Generation}})
}

// applyHistorySnapshot replaces the transcript the way a rebuild with this
// history and no unfinished tail does.
func applyHistorySnapshot(h *testHarness, history agentcore.MessageList) {
	next, _ := h.m.applyRebuildSnapshot(agenthost.RebuildSnapshot{History: history})
	h.m = next
}

// userText and assistantText build the committed messages a rebuild delivers.
func userText(text string) agentcore.Message {
	return agentcore.UserMessage{RoleField: agentcore.RoleUser, Content: agentcore.ContentList{agentcore.NewTextContent(text)}}
}

func assistantText(text string) agentcore.Message {
	return agentcore.AssistantMessage{RoleField: agentcore.RoleAssistant, Content: agentcore.ContentList{agentcore.NewTextContent(text)}}
}

// liveAssistantText and liveThinkingText read the text held by the open stream
// cursors (the live tail, which is painted rather than stored in block.text).
func liveAssistantText(m Model) string {
	if m.transcript.activeAssistant < 0 {
		return ""
	}
	return m.transcript.blocks[m.transcript.activeAssistant].stream.text()
}

func liveThinkingText(m Model) string {
	if m.transcript.activeThinking < 0 {
		return ""
	}
	return m.transcript.blocks[m.transcript.activeThinking].stream.text()
}

func countOccurrences(s, sub string) int { return strings.Count(s, sub) }

// blockIndex returns the index of the first transcript block of the given role,
// or -1 when the rebuilt transcript holds none. Panel order is block order, so
// comparing the indices of two roles is the assertion that the rebuild laid the
// tail down in the order a live stream produces it.
func blockIndex(blocks []transcriptBlock, role blockRole) int {
	for i, b := range blocks {
		if b.role == role {
			return i
		}
	}
	return -1
}

func TestHistoryRebuildReplacesTheTranscript(t *testing.T) {
	h, host := newRebuildHarness(t)
	// Whatever the screen held before the rebuild (a dropped frame's leftovers,
	// a half-rendered turn): the rebuild is authoritative.
	h.m.transcript.addUser("stale prompt")
	h.m.transcript.addSystem("stale notice")
	h.m.relayout()

	history := agentcore.MessageList{userText("committed prompt"), assistantText("committed answer")}
	deliverRebuild(h, host, agenthost.RebuildSnapshot{History: history})

	got := h.transcript()
	for _, want := range []string{"committed prompt", "committed answer"} {
		if !strings.Contains(got, want) {
			t.Errorf("rebuilt transcript missing %q:\n%s", want, got)
		}
	}
	for _, gone := range []string{"stale prompt", "stale notice"} {
		if strings.Contains(got, gone) {
			t.Errorf("rebuilt transcript still shows %q:\n%s", gone, got)
		}
	}
}

// TestHistoryRebuildKeepsTheLiveTail pins that the unfinished turn survives the
// reset: history holds committed turns only, so the snapshot's tail carries the
// reasoning, answer text and live tool card the host still has in flight.
func TestHistoryRebuildKeepsTheLiveTail(t *testing.T) {
	h, host := newRebuildHarness(t)
	h.apply(thinkingDeltaMsg{text: "half a thought"})
	h.apply(textDeltaMsg{delta: "streaming answer"})
	card := newToolCard("call-1", "read", map[string]any{"path": "x.go"})
	h.m.toolCards["call-1"] = card
	h.m.transcript.addToolCard(card)
	h.m.relayout()

	snap := agenthost.RebuildSnapshot{
		History: agentcore.MessageList{userText("committed prompt")},
		Tail: &agenthost.TurnTail{
			RunID:    "run-1",
			Text:     "streaming answer",
			Thinking: "half a thought",
			Tools:    []agenthost.TurnTailTool{{ID: "call-1", Name: "read", Input: map[string]any{"path": "x.go"}, Status: "running"}},
		},
	}
	deliverRebuild(h, host, snap)

	// The committed prompt lives in its block; the live tail lives in the stream
	// cursors, so it shows on the painted rows rather than in block.text.
	for _, want := range []string{"committed prompt", "streaming answer", "half a thought"} {
		if !strings.Contains(h.screenText(), want) {
			t.Errorf("rebuild dropped live tail %q:\n%s", want, h.screenText())
		}
	}
	if _, ok := h.m.toolCards["call-1"]; !ok {
		t.Error("rebuild dropped the live tool card from the model's card map")
	}
	if h.m.transcript.activeAssistant < 0 {
		t.Error("rebuild closed the streaming assistant block; the next delta would open a second one")
	}
	// The tail is restored once, never appended to what the old transcript held.
	if got := liveAssistantText(h.m); got != "streaming answer" {
		t.Errorf("live assistant text = %q, want %q", got, "streaming answer")
	}
	if got := liveThinkingText(h.m); got != "half a thought" {
		t.Errorf("live thinking text = %q, want %q", got, "half a thought")
	}
	if !h.m.running {
		t.Error("a snapshot with a live run tail left the model not running")
	}
}

// TestHistoryRebuildDoesNotDuplicateCommittedToolCards is the mirror case: a
// tool card whose call history already contains is skipped, because the seeded
// card carries the committed result. The snapshot's tail names the same call, as
// a host that had not yet folded the turn out of its partial would, and the
// transcript must still hold exactly one card.
func TestHistoryRebuildDoesNotDuplicateCommittedToolCards(t *testing.T) {
	h, host := newRebuildHarness(t)
	card := newToolCard("call-1", "read", map[string]any{"path": "x.go"})
	h.m.toolCards["call-1"] = card
	h.m.transcript.addToolCard(card)

	history := agentcore.MessageList{
		agentcore.AssistantMessage{
			RoleField:  agentcore.RoleAssistant,
			Content:    agentcore.ContentList{agentcore.NewToolCallContent("call-1", "read", []byte(`{"path":"x.go"}`))},
			StopReason: agentcore.StopReasonToolUse,
		},
		agentcore.ToolResultMessage{
			RoleField:  agentcore.RoleToolResult,
			ToolCallID: "call-1",
			ToolName:   "read",
			Content:    agentcore.ContentList{agentcore.NewTextContent("file body")},
		},
	}
	deliverRebuild(h, host, agenthost.RebuildSnapshot{
		History: history,
		Tail: &agenthost.TurnTail{
			RunID: "run-1",
			Tools: []agenthost.TurnTailTool{{ID: "call-1", Name: "read", Status: "done", Result: "file body"}},
		},
	})

	blocks := 0
	for _, b := range h.m.transcript.blocks {
		if b.role == roleTool {
			blocks++
		}
	}
	if blocks != 1 {
		t.Errorf("tool card blocks = %d, want 1 (the committed card, not a duplicate)", blocks)
	}
	// A tool card renders from the card itself, not from block.text, so the
	// result is asserted on the painted frame.
	if !strings.Contains(h.screenText(), "file body") {
		t.Errorf("committed tool result missing from the rebuilt transcript:\n%s", h.screenText())
	}
}

// TestHistoryRebuildTailIsNotDuplicatedAcrossOrders is the defect regression:
// the transcript already holds the streamed prefix "hel" from before the rebuild
// and the host's authoritative tail is "hello". Whatever happened before the
// reset — nothing, a stale pre-rebuild delta, or a full restatement — the live
// transcript after the RebuildReady frame is exactly "hello" once, and the next
// live delta continues the same cursor ("hello world") without opening a second
// assistant block.
func TestHistoryRebuildTailIsNotDuplicatedAcrossOrders(t *testing.T) {
	cases := []struct {
		name string
		// before are the frames the TUI folds in before the rebuild's
		// RebuildReady frame (frames delivered ahead of the reset in the stream).
		before []tea.Msg
	}{
		{"only the old live tail", nil},
		{"old tail plus a stale pre-rebuild delta", []tea.Msg{textDeltaMsg{delta: "lo"}}},
		{"old tail restated in full", []tea.Msg{textDeltaMsg{delta: "hello"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, host := newRebuildHarness(t)
			h.apply(textDeltaMsg{delta: "hel"})
			for _, msg := range tc.before {
				h.apply(msg)
			}

			deliverRebuild(h, host, agenthost.RebuildSnapshot{
				History: agentcore.MessageList{userText("committed prompt")},
				Tail:    &agenthost.TurnTail{RunID: "run-1", Text: "hello"},
			})

			if got := liveAssistantText(h.m); got != "hello" {
				t.Fatalf("live assistant text after rebuild = %q, want %q exactly once", got, "hello")
			}
			if got := liveThinkingText(h.m); got != "" {
				t.Errorf("unexpected thinking text %q", got)
			}
			assistantBlocks := 0
			for _, b := range h.m.transcript.blocks {
				if b.role == roleAssistant {
					assistantBlocks++
				}
			}
			if assistantBlocks != 1 {
				t.Errorf("assistant blocks = %d, want the single streaming block", assistantBlocks)
			}
			// A committed prompt appears once too: the history replaced the
			// transcript instead of being layered over it.
			if got := countOccurrences(h.transcript(), "committed prompt"); got != 1 {
				t.Errorf("committed prompt appears %d times, want 1:\n%s", got, h.transcript())
			}

			// The next live frame continues the same stream cursor.
			h.apply(textDeltaMsg{delta: " world"})
			if got := liveAssistantText(h.m); got != "hello world" {
				t.Errorf("live assistant text after the next delta = %q, want %q", got, "hello world")
			}
			if got := countOccurrences(h.screenText(), "hello"); got != 1 {
				t.Errorf("painted frame repeats the answer %d times:\n%s", got, h.screenText())
			}
		})
	}
}

// TestHistoryRebuildTailCoversMissingFrames: a front-end that missed the
// streamed frames before the rebuild still gets the whole tail from the
// snapshot, and the stream cursors it missed are restored (not just the part
// after whatever it happened to hold).
func TestHistoryRebuildTailCoversMissingFrames(t *testing.T) {
	h, host := newRebuildHarness(t)
	// Nothing of the unfinished turn was applied: the rebuild is the only source.

	deliverRebuild(h, host, agenthost.RebuildSnapshot{
		History: agentcore.MessageList{assistantText("earlier answer")},
		Tail: &agenthost.TurnTail{
			RunID:    "run-2",
			Text:     "the whole answer",
			Thinking: "the whole thought",
		},
	})

	if got := liveThinkingText(h.m); got != "the whole thought" {
		t.Errorf("live thinking = %q, want the whole thought", got)
	}
	frames := h.screenText()
	for _, want := range []string{"earlier answer", "the whole thought", "the whole answer"} {
		if !strings.Contains(frames, want) {
			t.Errorf("painted frame missing %q:\n%s", want, frames)
		}
	}
	// A later cumulative thinking update and a text delta extend the same cursors.
	h.apply(thinkingDeltaMsg{text: "the whole thought, and more"})
	h.apply(textDeltaMsg{delta: "!"})
	if got := liveThinkingText(h.m); got != "the whole thought, and more" {
		t.Errorf("live thinking after update = %q", got)
	}
	if got := liveAssistantText(h.m); got != "the whole answer!" {
		t.Errorf("live assistant after update = %q, want %q", got, "the whole answer!")
	}
}

// TestHistoryRebuildFinishedTailTool pins that a tail tool the host already
// finished renders as a completed card, and a live tool.end for the same call is
// harmless (the card is updated in place, never added twice).
func TestHistoryRebuildFinishedTailTool(t *testing.T) {
	h, host := newRebuildHarness(t)
	deliverRebuild(h, host, agenthost.RebuildSnapshot{
		History: agentcore.MessageList{userText("go")},
		Tail: &agenthost.TurnTail{
			RunID: "run-1",
			Tools: []agenthost.TurnTailTool{{ID: "call-9", Name: "read", Input: map[string]any{"path": "a"}, Status: "done", Result: "preview ok"}},
		},
	})

	card, ok := h.m.toolCards["call-9"]
	if !ok {
		t.Fatal("tail tool card missing from the model")
	}
	if card.state != cardSuccess {
		t.Errorf("finished tail tool card state = %v, want success", card.state)
	}
	blocks := 0
	for _, b := range h.m.transcript.blocks {
		if b.role == roleTool {
			blocks++
		}
	}
	if blocks != 1 {
		t.Fatalf("tool card blocks = %d, want 1", blocks)
	}
	h.apply(toolEndMsg{id: "call-9", ok: true, result: "preview ok"})
	blocks = 0
	for _, b := range h.m.transcript.blocks {
		if b.role == roleTool {
			blocks++
		}
	}
	if blocks != 1 {
		t.Errorf("a late tool.end duplicated the card: blocks = %d, want 1", blocks)
	}
}

// TestHistoryRebuildSnapshotWaitsForItsOwnFrame: the adapter buffers one
// snapshot (newest wins), so a newer rebuild can overwrite an undelivered one.
// The older frame must not apply the newer snapshot (that would put later state
// under earlier frames); it waits for the frame carrying its own generation.
func TestHistoryRebuildSnapshotWaitsForItsOwnFrame(t *testing.T) {
	h, host := newRebuildHarness(t)

	// Both rebuilds happen before the TUI reaches the first frame; the channel
	// keeps the newest snapshot only.
	host.rebuilds <- agenthost.RebuildSnapshot{
		Generation: 2,
		History:    agentcore.MessageList{userText("second history")},
		Tail:       &agenthost.TurnTail{RunID: "run-2", Text: "second tail"},
	}
	// Frame 1 finds only the newer snapshot: it is held back, not applied.
	h.apply(hostEventMsg{ev: agenthost.RebuildReady{Generation: 1}})
	if strings.Contains(h.transcript(), "second history") {
		t.Fatalf("a superseded frame applied the newer snapshot early:\n%s", h.transcript())
	}
	if h.m.pendingRebuild == nil || h.m.pendingRebuild.Generation != 2 {
		t.Fatalf("newer snapshot was not held for its own frame: %+v", h.m.pendingRebuild)
	}
	// Frame 2 applies the snapshot it was holding.
	h.apply(hostEventMsg{ev: agenthost.RebuildReady{Generation: 2}})
	if !strings.Contains(h.transcript(), "second history") {
		t.Errorf("the held snapshot was not applied at its own frame:\n%s", h.transcript())
	}
	if got := liveAssistantText(h.m); got != "second tail" {
		t.Errorf("live assistant text = %q, want second tail", got)
	}
	if h.m.pendingRebuild != nil {
		t.Errorf("pending snapshot not cleared after applying it: %+v", h.m.pendingRebuild)
	}
}

// TestHistoryRebuildHandlesManyRebuilds: a session that rebuilds twice is
// repaired twice (the in-band frame chain never needs re-arming), and a frame
// with no snapshot waiting is a silent no-op rather than a panic or a wipe.
func TestHistoryRebuildHandlesManyRebuilds(t *testing.T) {
	h, host := newRebuildHarness(t)
	deliverRebuild(h, host, agenthost.RebuildSnapshot{
		Generation: 1,
		History:    agentcore.MessageList{userText("first rebuild")},
	})
	if !strings.Contains(h.transcript(), "first rebuild") {
		t.Fatalf("first rebuild not applied:\n%s", h.transcript())
	}
	deliverRebuild(h, host, agenthost.RebuildSnapshot{
		Generation: 2,
		History:    agentcore.MessageList{userText("second rebuild")},
	})
	if !strings.Contains(h.transcript(), "second rebuild") {
		t.Errorf("second rebuild not applied:\n%s", h.transcript())
	}
	if strings.Contains(h.transcript(), "first rebuild") {
		t.Errorf("second rebuild kept the first transcript:\n%s", h.transcript())
	}

	// A frame whose snapshot was already consumed (or lost) changes nothing.
	before := h.transcript()
	h.apply(hostEventMsg{ev: agenthost.RebuildReady{Generation: 3}})
	if got := h.transcript(); got != before {
		t.Errorf("a frame without a snapshot changed the transcript:\n%s", got)
	}
}

// TestLocalHostNeverReadsRebuilds is the "local TUI is unaffected" half of the
// rebuild capability contract (TC-TUI-001: the local path has zero regression —
// a host without the optional Rebuilds capability has no rebuild channel, and
// the local host never emits RebuildReady, so nothing in the model can reset the
// transcript it built from events).
func TestLocalHostNeverReadsRebuilds(t *testing.T) {
	h := newTestHarnessWithFakeHost(t, &fakeHost{}, 80, 24)
	if h.m.rebuildCh != nil {
		t.Fatalf("model over a plain host got a rebuild channel: %T", h.m.h)
	}
	// Even a stray RebuildReady frame cannot reset a transcript with no snapshot
	// channel behind it.
	h.m.transcript.addUser("local prompt")
	h.apply(hostEventMsg{ev: agenthost.RebuildReady{Generation: 1}})
	if !strings.Contains(h.transcript(), "local prompt") {
		t.Errorf("a RebuildReady frame reset a local transcript:\n%s", h.transcript())
	}
}

// TestHistoryRebuildRestoresLiveTailOrderAndResetsTokenEstimate pins the two
// details a rebuild must match to what the live stream would have produced: the
// thinking block sits above the answer block and the tail's tool cards below it
// (the live stream's block order is reasoning → answer → tools), and the
// running spinner's token estimate counts the authoritative tail once instead of
// adding it on top of the prefix the reset replaced. An already-running turn
// keeps the spinner's clock.
func TestHistoryRebuildRestoresLiveTailOrderAndResetsTokenEstimate(t *testing.T) {
	h, host := newRebuildHarness(t)
	// The live turn already streamed a prefix: the spinner is running and has
	// counted those characters.
	h.m.applyRunStarted()
	h.apply(textDeltaMsg{delta: "hel"})
	if h.m.spinner.chars != 3 {
		t.Fatalf("precondition: spinner chars = %d, want 3", h.m.spinner.chars)
	}
	started := h.m.spinner.start

	deliverRebuild(h, host, agenthost.RebuildSnapshot{
		History: agentcore.MessageList{userText("committed prompt")},
		Tail: &agenthost.TurnTail{
			RunID:    "run-1",
			Thinking: "half a thought",
			Text:     "hello",
			Tools: []agenthost.TurnTailTool{{
				ID: "call-1", Name: "read", Input: map[string]any{"path": "x.go"}, Status: "running",
			}},
		},
	})

	thinking, assistant := -1, -1
	for i, b := range h.m.transcript.blocks {
		switch b.role {
		case roleThinking:
			if thinking < 0 {
				thinking = i
			}
		case roleAssistant:
			if assistant < 0 {
				assistant = i
			}
		}
	}
	if thinking < 0 || assistant < 0 {
		t.Fatalf("rebuilt transcript is missing a tail block: thinking=%d assistant=%d", thinking, assistant)
	}
	if thinking > assistant {
		t.Errorf("thinking block at %d sits below the assistant block at %d; the live stream renders reasoning first", thinking, assistant)
	}
	// The tail's tool card is laid down last, after the answer it belongs to: a
	// rebuild that restored the tools before the text would show a card above
	// the reasoning and answer of the same turn.
	tool := blockIndex(h.m.transcript.blocks, roleTool)
	if tool < 0 {
		t.Fatalf("rebuilt transcript is missing the tail's tool card")
	}
	if assistant > tool {
		t.Errorf("tail block order = thinking %d, assistant %d, tool %d; the live stream renders reasoning, then the answer, then tool cards", thinking, assistant, tool)
	}
	if _, ok := h.m.toolCards["call-1"]; !ok {
		t.Error("the tail's tool card is missing from the model's card map")
	}
	wantChars := len([]rune("hello"))
	if h.m.spinner.chars != wantChars {
		t.Errorf("spinner token chars after the rebuild = %d, want %d (the authoritative tail counted once, not on top of the old prefix)", h.m.spinner.chars, wantChars)
	}
	if !h.m.spinner.running {
		t.Error("a rebuild with a live turn stopped the running spinner")
	}
	if !h.m.spinner.start.Equal(started) {
		t.Error("a rebuild re-started the clock of an already running spinner")
	}
	if h.m.ctxMeter.streamBytes != wantChars {
		t.Errorf("context meter streamed bytes after the rebuild = %d, want %d", h.m.ctxMeter.streamBytes, wantChars)
	}
}

// TestHistoryRebuildWithoutLiveRunLeavesTheSpinnerIdle pins the other half of
// the rebuild's run state: the snapshot's tail is the only thing that can say a
// turn is in flight, so a rebuild with no unfinished turn — or a tail that names
// no live run — must not arm the spinner or invent live blocks on top of the
// committed history. What the tail does carry (text, a finished tool call) is
// still restored, once.
func TestHistoryRebuildWithoutLiveRunLeavesTheSpinnerIdle(t *testing.T) {
	cases := []struct {
		name           string
		tail           *agenthost.TurnTail
		wantStreamByte int
	}{
		// A rebuild between turns: the host has no partial.
		{"no unfinished turn", nil, 0},
		// A partial that names no run: the text and the finished tool call are
		// still the host's authoritative state, but no turn is live.
		{"tail without a live run", &agenthost.TurnTail{
			Text:  "settled text",
			Tools: []agenthost.TurnTailTool{{ID: "call-7", Name: "read", Input: map[string]any{"path": "a"}, Status: "done", Result: "preview ok"}},
		}, len([]rune("settled text"))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, host := newRebuildHarness(t)
			deliverRebuild(h, host, agenthost.RebuildSnapshot{
				History: agentcore.MessageList{userText("committed prompt"), assistantText("committed answer")},
				Tail:    tc.tail,
			})

			if h.m.running {
				t.Error("a rebuild with no live run left the model running")
			}
			if h.m.spinner.running {
				t.Error("a rebuild with no live run left the spinner running")
			}
			if got := h.m.ctxMeter.streamBytes; got != tc.wantStreamByte {
				t.Errorf("context meter streamed bytes = %d, want %d", got, tc.wantStreamByte)
			}
			if i := blockIndex(h.m.transcript.blocks, roleThinking); i >= 0 {
				t.Errorf("a rebuild with no live run added a thinking block at %d", i)
			}
			if h.m.transcript.activeThinking >= 0 {
				t.Error("a rebuild with no live run opened a live thinking cursor")
			}
			frame := h.screenText()
			for _, want := range []string{"committed prompt", "committed answer"} {
				if !strings.Contains(frame, want) {
					t.Errorf("rebuilt frame is missing the committed history %q:\n%s", want, frame)
				}
			}
			if tc.tail == nil {
				if i := blockIndex(h.m.transcript.blocks, roleTool); i >= 0 {
					t.Errorf("a rebuild with no unfinished turn added a tool block at %d", i)
				}
				if h.m.transcript.activeAssistant >= 0 {
					t.Error("a rebuild with no unfinished turn opened a live assistant cursor")
				}
				return
			}
			if i := blockIndex(h.m.transcript.blocks, roleTool); i < 0 {
				t.Error("a tail without a live run dropped its finished tool card")
			}
			for _, want := range []string{"settled text", "preview ok"} {
				if !strings.Contains(frame, want) {
					t.Errorf("rebuilt frame is missing the tail's %q:\n%s", want, frame)
				}
			}
		})
	}
}

// observerRebuildHost is a rebuild-capable host that reports the observer role,
// the way internal/hostremote does for a watch-only attachment.
type observerRebuildHost struct {
	*rebuildHost
}

func (o *observerRebuildHost) ReadOnly() bool { return true }

// TestHistoryRebuildObserverRestoresTailOrderAndNotice walks the same repair for
// a watch-only attachment: the read-only notice is a property of the attachment,
// not of the transcript, so it survives the reset exactly once, and the tail is
// still laid down in live-stream order (reasoning, answer, tool cards) with the
// spinner counting the authoritative tail once.
func TestHistoryRebuildObserverRestoresTailOrderAndNotice(t *testing.T) {
	t.Setenv("PIGO_HOME", t.TempDir())
	host := &observerRebuildHost{rebuildHost: &rebuildHost{fakeHost: &fakeHost{}, rebuilds: make(chan agenthost.RebuildSnapshot, 1)}}
	m := NewModel(Options{}, host, nil, nil)
	stripBanner(&m)
	h := newTestHarnessForModel(t, m)
	h.resize(100, 30)
	if !h.m.readOnly() {
		t.Fatal("precondition: the model did not pick up the observer role")
	}

	deliverRebuild(h, host.rebuildHost, agenthost.RebuildSnapshot{
		History: agentcore.MessageList{userText("committed prompt")},
		Tail: &agenthost.TurnTail{
			RunID:    "run-1",
			Thinking: "a thought",
			Text:     "hello",
			Tools: []agenthost.TurnTailTool{{
				ID: "call-1", Name: "read", Input: map[string]any{"path": "x.go"}, Status: "running",
			}},
		},
	})

	if got := countOccurrences(h.transcript(), readOnlyNotice); got != 1 {
		t.Errorf("read-only notice appears %d times after the rebuild, want exactly 1:\n%s", got, h.transcript())
	}
	thinking := blockIndex(h.m.transcript.blocks, roleThinking)
	assistant := blockIndex(h.m.transcript.blocks, roleAssistant)
	tool := blockIndex(h.m.transcript.blocks, roleTool)
	if thinking < 0 || assistant < 0 || tool < 0 {
		t.Fatalf("observer rebuild is missing a tail block: thinking=%d assistant=%d tool=%d", thinking, assistant, tool)
	}
	if thinking > assistant || assistant > tool {
		t.Errorf("observer tail block order = thinking %d, assistant %d, tool %d; want reasoning, then the answer, then tool cards", thinking, assistant, tool)
	}
	if got := liveThinkingText(h.m); got != "a thought" {
		t.Errorf("live thinking text = %q, want %q", got, "a thought")
	}
	if got := liveAssistantText(h.m); got != "hello" {
		t.Errorf("live assistant text = %q, want %q", got, "hello")
	}
	if !h.m.running || !h.m.spinner.running {
		t.Errorf("observer rebuild with a live tail: running=%v spinner=%v, want both true", h.m.running, h.m.spinner.running)
	}
	if got, want := h.m.spinner.chars, len([]rune("hello")); got != want {
		t.Errorf("observer spinner token chars = %d, want %d", got, want)
	}
}
