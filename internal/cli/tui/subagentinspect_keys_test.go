package tui

// This file is the Stage D2b3 coverage matrix for the sub-agent transcript
// inspector (spec tasks/spec-tui-subagent-display.md §8.7–§8.9, §11.4, §11.5,
// §12.1 "TUI 检查器"). It fills the gaps left by the D2b2 matrix in
// subagentinspect_test.go and reuses its deterministic helpers (inspectorModel,
// inspectorHost, transcriptMsgFromCmd, collectCmdMsgs, execCmdTree, the
// snapshot/block builders). Nothing here sleeps on a timer except the single
// releaseTimeout test, which must observe a real context cancellation.
//
// Sections:
//   A. Key and priority matrix (§8.9): the viewer's keys, Esc, preview keys,
//      blocking-overlay suspension, the composer fullscreen reconciliation,
//      mouse routing and the interaction invariants.
//   B. Release command delivery (K10-3 / N10-2): every path that owes the host
//      a Release RPC actually delivers exactly one, and the negative control.
//   C. The asynchronous jobId migration matrix (M-7 / N-8).
//   D. Asynchronous row indexing (K7-1 / K7-3 / R5-5).
//   E. Render seams: streaming Markdown probes, row counts of both renderers,
//      large-block scrolling and the 9-target pin budget.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/cli/ui"
)

// ---------------------------------------------------------------------------
// Shared fixtures and command helpers
// ---------------------------------------------------------------------------

// inspectorLinesScript answers every request with the same live snapshot of n
// one-row text blocks: enough content to scroll a 20-row viewer.
func inspectorLinesScript(n int) inspectorScript {
	blocks := make([]agentcore.SubAgentTranscriptBlock, 0, n)
	for i := 1; i <= n; i++ {
		blocks = append(blocks, textBlock(i, 1, fmt.Sprintf("line %03d", i)))
	}
	return blockScript(blocks...)
}

// blockScript answers every request with exactly the supplied blocks.
func blockScript(blocks ...agentcore.SubAgentTranscriptBlock) inspectorScript {
	return func(ctx context.Context, _ int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		return fullSnap(c.targetID, 1, 1, blocks...), nil
	}
}

// previewReady opens the preview on id and delivers its first snapshot, leaving
// the inspector idle with a committed view and no request in flight.
func previewReady(t *testing.T, m Model, id string) Model {
	t.Helper()
	m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, m.openSubagentPreview(id)))
	v := m.targetView()
	if v == nil || !v.ready {
		t.Fatalf("preview of %q did not commit a view: mode=%v target=%q", id, m.inspector.mode, m.inspector.targetID)
	}
	if m.inspector.current != nil {
		t.Fatal("preview fixture still has an in-flight request")
	}
	return m
}

// enterInspectorViewer drives m into the fullscreen viewer on id and answers the
// entry nudge poll, so the viewer owns the screen and the keyboard with nothing
// in flight. Only use it with small-block fixtures: an async index batch
// produced by the entry tick is discarded here (see enterViewerWithIndex for
// the indexing tests).
func enterInspectorViewer(t *testing.T, m Model, id string) Model {
	t.Helper()
	return enterViewerFromPreview(t, previewReady(t, m, id), id)
}

// enterViewerFromPreview promotes an already open preview on id to the viewer
// and answers the entry nudge poll (see enterInspectorViewer).
func enterViewerFromPreview(t *testing.T, m Model, id string) Model {
	t.Helper()
	if cmd := m.enterInspectorFullscreen(); cmd != nil {
		for _, msg := range collectCmdMsgs(t, cmd) {
			if tm, ok := msg.(subagentTranscriptMsg); ok {
				m, _ = transcriptStep(t, m, tm)
			}
		}
	}
	if m.inspector.mode != inspectorFullscreen || m.inspector.targetID != id {
		t.Fatalf("viewer not open on %q: mode=%v target=%q", id, m.inspector.mode, m.inspector.targetID)
	}
	if m.blockingOverlayActive() || !m.inspectorFullscreenVisible() {
		t.Fatal("viewer fixture is suspended by a blocking overlay")
	}
	return m
}

// batchCmds expands one level of a command's Batch result. A batch command is
// only invoked (never run) so the caller decides which branches to execute; a
// single command is run once and returned as a value message.
func batchCmds(t testing.TB, cmd tea.Cmd) []tea.Cmd {
	t.Helper()
	if cmd == nil {
		return nil
	}
	msg := cmd()
	if msg == nil {
		return nil
	}
	if batch, ok := msg.(tea.BatchMsg); ok {
		out := make([]tea.Cmd, 0, len(batch))
		for _, sub := range batch {
			if sub != nil {
				out = append(out, sub)
			}
		}
		return out
	}
	return []tea.Cmd{func() tea.Msg { return msg }}
}

// assertReleaseRPC expands cmd, runs every branch and asserts the command
// delivered exactly one new Release RPC carrying the expected session, target,
// watch identity and pinSeq. It reports the number of branches so a caller can
// prove the composer focus command travelled in the same batch.
func assertReleaseRPC(t *testing.T, host *inspectorHost, cmd tea.Cmd, wantSession, wantTarget, wantWatch string, wantPinSeq uint64) int {
	t.Helper()
	if cmd == nil {
		t.Fatal("expected a Release command, got nil")
	}
	before := len(host.releaseCalls())
	branches := batchCmds(t, cmd)
	_ = execCmdTree(tea.Batch(branches...), 400*time.Millisecond)
	rels := host.releaseCalls()
	if len(rels) != before+1 {
		t.Fatalf("Release RPCs = %d, want %d (exactly one new release, branches=%d)", len(rels), before+1, len(branches))
	}
	rel := rels[len(rels)-1]
	if rel.sessionID != wantSession || rel.targetID != wantTarget || !rel.q.Release || rel.q.Pin ||
		rel.q.WatchID != wantWatch || rel.q.PinSeq != wantPinSeq {
		t.Fatalf("Release = session %q target %q query %+v; want session %q target %q watch %q pinSeq %d",
			rel.sessionID, rel.targetID, rel.q, wantSession, wantTarget, wantWatch, wantPinSeq)
	}
	return len(branches)
}

// viewerFrame renders the fullscreen viewer at the model's terminal size and
// returns the painted rows.
func viewerFrame(m Model) []string {
	width := m.width
	if width <= 0 {
		width = 80
	}
	height := m.height
	if height <= 0 {
		height = 20
	}
	return strings.Split(m.renderFullscreenInspector(width, height), "\n")
}

// ---------------------------------------------------------------------------
// A. Keys and the priority matrix (spec §8.9)
// ---------------------------------------------------------------------------

// TestInspectorFullscreenKeyMatrix pins the viewer's key ownership: the scroll
// keys move its own window, every other key is swallowed (a printable key never
// reaches the composer, Ctrl+O / Ctrl+E / Alt+arrows do nothing), while Ctrl+C
// and Ctrl+D keep their global meaning.
func TestInspectorFullscreenKeyMatrix(t *testing.T) {
	script := inspectorLinesScript(40)
	// A selected card and a stale selection must survive nothing: the viewer is
	// the only consumer (the card assertion below is the negative control for
	// Ctrl+O).
	card := newToolCard("card-1", "shell", map[string]any{"command": "ls"})
	m, _, _ := inspectorModel(t, script, "job-1")
	m = enterInspectorViewer(t, m, "job-1")
	m.toolCards = map[string]*toolCard{"card-1": card}
	m.lastToolCard = card
	m.selectedCardID = "card-1"
	m.transcript.addToolCard(card)
	m.relayout()

	viewport := m.inspectorViewportHeight()
	rows := viewerFrame(m)
	w := m.inspector.window
	if w == nil {
		t.Fatal("viewer has no window after painting")
	}
	total := m.targetView().rows.total()
	if total <= viewport {
		t.Fatalf("fixture total rows = %d, want more than the %d-row viewport", total, viewport)
	}
	// The viewer opens following the tail (spec §8.8).
	if !w.follow || w.offset != w.maxLineOffset(viewport) {
		t.Fatalf("initial viewer window follow=%v offset=%d total=%d viewport=%d, want tail follow", w.follow, w.offset, total, viewport)
	}
	if frame := strings.Join(rows, "\n"); !strings.Contains(stripANSI(frame), "跟随中") {
		t.Fatalf("viewer footer does not report following:\n%s", stripANSI(frame))
	}

	// Individual scroll keys move the window by their documented amount.
	type step struct {
		key   tea.KeyPressMsg
		check func(t *testing.T, got Model)
	}
	tail := w.maxLineOffset(viewport)
	steps := []step{
		{keyPress("up"), func(t *testing.T, got Model) {
			if got.inspector.window.offset != tail-1 || got.inspector.window.follow {
				t.Fatalf("up: offset=%d follow=%v, want %d/false", got.inspector.window.offset, got.inspector.window.follow, tail-1)
			}
		}},
		{keyPress("down"), func(t *testing.T, got Model) {
			if got.inspector.window.offset != tail || !got.inspector.window.follow {
				t.Fatalf("down back to the tail: offset=%d follow=%v, want %d/true", got.inspector.window.offset, got.inspector.window.follow, tail)
			}
		}},
		{keyPress("pgup"), func(t *testing.T, got Model) {
			if got.inspector.window.offset != tail-viewport {
				t.Fatalf("pgup: offset=%d, want %d", got.inspector.window.offset, tail-viewport)
			}
		}},
		{keyPress("pgdown"), func(t *testing.T, got Model) {
			if got.inspector.window.offset != tail {
				t.Fatalf("pgdown: offset=%d, want %d", got.inspector.window.offset, tail)
			}
		}},
		{keyPress("home"), func(t *testing.T, got Model) {
			if got.inspector.window.offset != 0 || got.inspector.window.follow {
				t.Fatalf("home: offset=%d follow=%v, want 0/false", got.inspector.window.offset, got.inspector.window.follow)
			}
		}},
		{keyPress("end"), func(t *testing.T, got Model) {
			if got.inspector.window.offset != tail || !got.inspector.window.follow {
				t.Fatalf("end: offset=%d follow=%v, want %d/true", got.inspector.window.offset, got.inspector.window.follow, tail)
			}
		}},
	}
	for _, st := range steps {
		model, cmd, handled := m.handleInspectorFullscreenKey(st.key)
		if !handled {
			t.Fatalf("%s was not handled by the fullscreen viewer", st.key.String())
		}
		if cmd != nil {
			t.Fatalf("%s in fullscreen returned a command, want none", st.key.String())
		}
		got := model.(Model)
		if got.input.Value() != "" {
			t.Fatalf("%s leaked into the composer: %q", st.key.String(), got.input.Value())
		}
		if got.inspector.mode != inspectorFullscreen {
			t.Fatalf("%s left fullscreen: mode=%v", st.key.String(), got.inspector.mode)
		}
		// Repaint so the next key operates on a synced window.
		_ = viewerFrame(got)
		st.check(t, got)
		m = got
	}

	// Everything the viewer does not scroll is swallowed: no printable key reaches
	// the composer, and Ctrl+O / Ctrl+E / Alt+arrows are ignored here.
	swallowed := []tea.KeyPressMsg{
		runeKey('x'), runeKey('7'), {Code: tea.KeySpace, Text: " "},
		keyPress("ctrl+o"), keyPress("ctrl+e"),
		{Code: tea.KeyUp, Mod: tea.ModAlt}, {Code: tea.KeyDown, Mod: tea.ModAlt},
	}
	expanded := card.expanded
	for _, key := range swallowed {
		if _, _, handled := m.handleInspectorFullscreenKey(key); !handled {
			t.Fatalf("%s was not swallowed by the viewer", key.String())
		}
		beforeOffset := m.inspector.window.offset
		beforeFollow := m.inspector.window.follow
		m = apply(t, m, key)
		if m.input.Value() != "" {
			t.Fatalf("%s leaked into the composer: %q", key.String(), m.input.Value())
		}
		if m.inspector.mode != inspectorFullscreen {
			t.Fatalf("%s dropped the viewer: mode=%v", key.String(), m.inspector.mode)
		}
		if m.inspector.window.offset != beforeOffset || m.inspector.window.follow != beforeFollow {
			t.Fatalf("%s changed the window: offset/follow %d/%v -> %d/%v", key.String(),
				beforeOffset, beforeFollow, m.inspector.window.offset, m.inspector.window.follow)
		}
		if m.input.Fullscreen() {
			t.Fatalf("%s toggled the fullscreen composer behind the viewer", key.String())
		}
		if m.selectedCardID != "card-1" {
			t.Fatalf("%s moved the card selection to %q", key.String(), m.selectedCardID)
		}
	}
	if card.expanded != expanded {
		t.Fatalf("Ctrl+O toggled the transcript card behind the viewer (expanded=%v)", card.expanded)
	}

	// Ctrl+C / Ctrl+D are deliberately not consumed: they keep their global
	// interrupt/quit meaning.
	for _, key := range []tea.KeyPressMsg{keyPress("ctrl+c"), keyPress("ctrl+d")} {
		if _, _, handled := m.handleInspectorFullscreenKey(key); handled {
			t.Fatalf("%s was consumed by the viewer; it must keep its global meaning", key.String())
		}
	}
	idle := m
	idle.running = false
	idle.sel = selection{}
	if next := apply(t, idle, keyPress("ctrl+d")); !next.quitting {
		t.Fatal("Ctrl+D in the fullscreen viewer no longer reaches the global quit")
	}
	idle2 := m
	idle2.running = false
	idle2.sel = selection{}
	if next := apply(t, idle2, keyPress("ctrl+c")); !next.quitting {
		t.Fatal("Ctrl+C in the fullscreen viewer with no selection no longer reaches the global quit")
	}
}

// TestInspectorFooterNarrowKeepsErrorNote pins the footer's highest-priority
// content: an error wider than a narrow terminal is truncated, never omitted in
// favor of the range or follow state (spec §8.8, O2).
func TestInspectorFooterNarrowKeepsErrorNote(t *testing.T) {
	m, _, _ := inspectorModel(t, inspectorLinesScript(4), "job-1")
	m = enterInspectorViewer(t, m, "job-1")
	m.inspector.errMsg = "transcript request failed: connection reset by peer"

	const width = 24
	footer := stripANSI(m.inspectorFooterLine(width, m.inspectorViewportHeight()))
	if !strings.HasPrefix(footer, "transcript request") {
		t.Fatalf("narrow footer = %q, want the error note's prefix", footer)
	}
	if got := ui.Width(footer); got != width {
		t.Fatalf("narrow footer width = %d, want %d (%q)", got, width, footer)
	}
}

// TestInspectorFullscreenEscLiveReturnsToPreviewAndEndedReleases pins the two
// Esc outcomes: a live target returns to the preview drawer with no Release,
// an ended or frozen target exits the inspector and delivers exactly one.
func TestInspectorFullscreenEscLiveReturnsToPreviewAndEndedReleases(t *testing.T) {
	t.Run("live", func(t *testing.T) {
		m, host, spool := inspectorModel(t, inspectorLinesScript(6), "job-1")
		m = enterInspectorViewer(t, m, "job-1")
		target, watch := m.inspector.targetID, m.inspector.watchID
		model, cmd, handled := m.handleInspectorFullscreenKey(keyPress("esc"))
		if !handled {
			t.Fatal("Esc on a live fullscreen target was not handled")
		}
		got := model.(Model)
		if cmd != nil {
			t.Fatal("Esc on a live target returned a command; the preview keeps its pin")
		}
		if got.inspector.mode != inspectorPreview || got.inspector.targetID != target {
			t.Fatalf("live Esc left mode=%v target=%q, want preview/%q", got.inspector.mode, got.inspector.targetID, target)
		}
		if got.inspector.watchID != watch {
			t.Fatalf("live Esc changed the watch identity: %q -> %q", watch, got.inspector.watchID)
		}
		if v := got.targetView(); v == nil || !v.ready {
			t.Fatal("live Esc dropped the committed view")
		}
		if got.inspector.frozen || got.inspector.ended {
			t.Fatalf("live Esc marked the target ended: %+v", got.inspector)
		}
		if rels := host.releaseCalls(); len(rels) != 0 {
			t.Fatalf("live Esc released %d pins, want 0", len(rels))
		}
		assertSpoolEmpty(t, spool)
	})

	t.Run("ended", func(t *testing.T) {
		for _, state := range []string{"ended", "frozen"} {
			t.Run(state, func(t *testing.T) {
				m, host, spool := inspectorModel(t, inspectorLinesScript(6), "job-1")
				m = enterInspectorViewer(t, m, "job-1")
				target, watch := m.inspector.targetID, m.inspector.watchID
				m.inspector.ended = true
				if state == "frozen" {
					m.inspector.frozen = true
				}
				wantFocus := m.input.Focus() != nil
				model, cmd, handled := m.handleInspectorFullscreenKey(keyPress("esc"))
				if !handled {
					t.Fatalf("Esc on an %s target was not handled", state)
				}
				got := model.(Model)
				if got.inspector.mode != inspectorNone || got.inspector.targetID != "" {
					t.Fatalf("Esc on an %s target left mode=%v target=%q", state, got.inspector.mode, got.inspector.targetID)
				}
				wantPin := got.inspector.pinSeq
				branches := assertReleaseRPC(t, host, cmd, "sess-A", target, watch, wantPin)
				wantBranches := 1
				if wantFocus {
					wantBranches = 2 // the composer focus command travels with the Release
				}
				if branches != wantBranches {
					t.Fatalf("ended Esc batch branches = %d, want %d (Release + focus)", branches, wantBranches)
				}
				assertSpoolEmpty(t, spool)
			})
		}
	})
}

// TestInspectorPreviewKeysSwitchEnterAndRespectDraft pins the preview drawer's
// key contract (§8.7): ↑/↓ switch targets and Enter enters fullscreen while the
// composer is empty, a draft keeps Enter/↑/↓ but not Esc, and a fullscreen
// composer takes every key away from the drawer (N-9).
func TestInspectorPreviewKeysSwitchEnterAndRespectDraft(t *testing.T) {
	newPreview := func(t *testing.T) (Model, *inspectorHost) {
		t.Helper()
		m, host, _ := inspectorModel(t, inspectorLinesScript(4), "a", "b")
		m = previewReady(t, m, "a")
		return m, host
	}

	t.Run("empty composer", func(t *testing.T) {
		m, host := newPreview(t)
		watch := m.inspector.watchID
		gen := m.inspector.targetGen
		pin := m.inspector.pinSeq

		next, cmd := updateModel(t, m, keyPress("down"))
		m = next
		if m.inspector.targetID != "b" {
			t.Fatalf("preview down: target=%q, want b", m.inspector.targetID)
		}
		if m.inspector.watchID != watch {
			t.Fatalf("preview switch changed the watch identity: %q -> %q", watch, m.inspector.watchID)
		}
		if m.inspector.targetGen != gen+1 {
			t.Fatalf("preview switch targetGen = %d, want %d", m.inspector.targetGen, gen+1)
		}
		msg := transcriptMsgFromCmd(t, cmd)
		call := host.lastCall()
		if call.targetID != "b" || call.q.WatchID != watch || call.q.PinSeq != pin+1 || !call.q.Pin {
			t.Fatalf("preview switch request = target %q query %+v, want b/watch %q/pinSeq %d", call.targetID, call.q, watch, pin+1)
		}
		m, _ = transcriptStep(t, m, msg)

		// ↑ walks back to a and does not re-issue a fresh Rev=0 for the cached view.
		next, cmd = updateModel(t, m, keyPress("up"))
		m = next
		if m.inspector.targetID != "a" {
			t.Fatalf("preview up: target=%q, want a", m.inspector.targetID)
		}
		msg = transcriptMsgFromCmd(t, cmd)
		call = host.lastCall()
		if call.targetID != "a" || call.q.WatchID != watch || call.q.PinSeq != pin+2 {
			t.Fatalf("preview up request = target %q query %+v, want watch %q/pinSeq %d", call.targetID, call.q, watch, pin+2)
		}
		m, _ = transcriptStep(t, m, msg)

		// Enter promotes the open preview to the fullscreen viewer.
		next, _ = updateModel(t, m, keyPress("enter"))
		m = next
		if m.inspector.mode != inspectorFullscreen || m.inspector.targetID != "a" {
			t.Fatalf("preview Enter left mode=%v target=%q, want fullscreen/a", m.inspector.mode, m.inspector.targetID)
		}
	})

	t.Run("draft protects Enter and arrows only", func(t *testing.T) {
		m, host := newPreview(t)
		m.input.SetValue("draft text")
		m.relayout()
		target, gen := m.inspector.targetID, m.inspector.targetGen
		pin := m.inspector.pinSeq
		for _, key := range []tea.KeyPressMsg{keyPress("enter"), keyPress("up"), keyPress("down")} {
			if _, _, handled := m.handleInspectorPreviewKey(key); handled {
				t.Fatalf("preview consumed %s while the composer holds a draft", key.String())
			}
		}
		// ↑/↓ belong to the editor: the draft survives them and nothing moves.
		for _, key := range []tea.KeyPressMsg{keyPress("up"), keyPress("down")} {
			m = apply(t, m, key)
			if m.inspector.targetID != target || m.inspector.targetGen != gen || m.inspector.pinSeq != pin {
				t.Fatalf("%s with a draft changed the inspector: target=%q gen=%d pin=%d",
					key.String(), m.inspector.targetID, m.inspector.targetGen, m.inspector.pinSeq)
			}
			if m.inspector.mode != inspectorPreview {
				t.Fatalf("%s with a draft left preview mode: %v", key.String(), m.inspector.mode)
			}
			if m.input.Value() != "draft text" {
				t.Fatalf("%s with a draft changed the editor buffer to %q", key.String(), m.input.Value())
			}
		}
		// Enter is the editor's too: it submits the draft instead of promoting the
		// preview to the fullscreen viewer.
		m = apply(t, m, keyPress("enter"))
		if m.inspector.mode != inspectorPreview {
			t.Fatalf("Enter with a draft left preview mode: %v", m.inspector.mode)
		}
		if m.input.Value() != "" {
			t.Fatalf("Enter with a draft did not submit the composer: %q", m.input.Value())
		}
		if !strings.Contains(transcriptText(m.transcript), "draft text") {
			t.Fatalf("Enter with a draft never reached the submit path:\n%s", transcriptText(m.transcript))
		}

		// Esc closes the preview even with a draft and delivers the Release.
		watch := m.inspector.watchID
		next, cmd := updateModel(t, m, keyPress("esc"))
		m = next
		if m.inspector.mode != inspectorNone || m.inspector.targetID != "" {
			t.Fatalf("Esc with a draft left mode=%v target=%q", m.inspector.mode, m.inspector.targetID)
		}
		assertReleaseRPC(t, host, cmd, "sess-A", target, watch, m.inspector.pinSeq)
	})

	t.Run("fullscreen composer takes every key", func(t *testing.T) {
		m, _ := newPreview(t)
		m.input.SetFullscreen(true, m.fullscreenRows(m.bottomChrome(0)))
		m.relayout()
		if !m.input.Fullscreen() {
			t.Fatal("fixture is not in the fullscreen composer")
		}
		target, gen := m.inspector.targetID, m.inspector.targetGen
		for _, key := range []tea.KeyPressMsg{keyPress("enter"), keyPress("up"), keyPress("down"), keyPress("esc")} {
			if _, _, handled := m.handleInspectorPreviewKey(key); handled {
				t.Fatalf("preview consumed %s under a fullscreen composer (N-9)", key.String())
			}
			m = apply(t, m, key)
			if m.inspector.mode != inspectorPreview || m.inspector.targetID != target || m.inspector.targetGen != gen {
				t.Fatalf("%s under a fullscreen composer changed the inspector: mode=%v target=%q gen=%d",
					key.String(), m.inspector.mode, m.inspector.targetID, m.inspector.targetGen)
			}
		}
		if !m.input.Fullscreen() {
			t.Fatal("a key left the fullscreen composer")
		}
	})
}

// TestInspectorBlockingOverlaysSuspendFullscreenViewer walks the §8.9 priority
// table: with any blocking layer active the viewer is suspended — it paints no
// mask, takes no keys, and the normal layout paints every reserved bottom row.
// Clearing the layer restores both.
func TestInspectorBlockingOverlaysSuspendFullscreenViewer(t *testing.T) {
	const width, height = 80, 24
	overlays := []struct {
		name  string
		setup func(m *Model)
		clear func(m *Model)
	}{
		{"ask", func(m *Model) { m.ask = pendingAsk() }, func(m *Model) { m.ask = nil }},
		{"permission", func(m *Model) { m.permission = pendingPermission() }, func(m *Model) { m.permission = nil }},
		{"compacting", func(m *Model) {
			m.compacting = compactState{active: true, automatic: true, attempt: 2, lastErr: "boom"}
		}, func(m *Model) { m.endCompact() }},
		{"modelPicker", func(m *Model) {
			m.modelPicker.open([]agenthost.ModelChoice{{ID: "gpt-4o"}}, "gpt-4o")
		}, func(m *Model) { m.modelPicker.close() }},
		{"skillPicker", func(m *Model) {
			m.skillPicker.open([]agenthost.SkillRef{{Name: "review"}}, nil)
		}, func(m *Model) { m.skillPicker.close() }},
		{"skillArgForm", func(m *Model) { m.skillArgForm.active = true }, func(m *Model) { m.skillArgForm.active = false }},
		{"mcpPicker", func(m *Model) {
			m.mcpPicker.open([]agenthost.ServerStatus{{Name: "github"}})
		}, func(m *Model) { m.mcpPicker.close() }},
		{"sessionPicker", func(m *Model) {
			m.picker.open([]agenthost.SessionSummary{{ID: "sess-1"}}, "")
		}, func(m *Model) { m.picker.close() }},
		{"menu", func(m *Model) {
			m.menu.refresh("/", []agenthost.CommandInfo{{Name: "status"}, {Name: "new"}})
		}, func(m *Model) { m.menu.close() }},
		{"toolView", func(m *Model) { m.focusCall = "call-1" }, func(m *Model) { m.focusCall = "" }},
	}
	for _, ov := range overlays {
		t.Run(ov.name, func(t *testing.T) {
			m, _, _ := inspectorModel(t, inspectorLinesScript(20), "job-1")
			m = apply(t, m, tea.WindowSizeMsg{Width: width, Height: height})
			m = enterInspectorViewer(t, m, "job-1")
			_ = viewerFrame(m)
			if !m.inspectorFullscreenVisible() {
				t.Fatal("viewer is not visible before the overlay opens")
			}
			if frame := stripANSI(m.renderContent()); !strings.Contains(frame, "Esc 退出") {
				t.Fatalf("viewer mask is not painted before the overlay:\n%s", frame)
			}

			ov.setup(&m)
			m.relayout()
			if !m.blockingOverlayActive() {
				t.Fatalf("blockingOverlayActive() = false with the %s layer up", ov.name)
			}
			if m.inspectorFullscreenVisible() {
				t.Fatalf("inspectorFullscreenVisible() = true under the %s layer", ov.name)
			}
			// The normal layout paints instead of the mask, and every reserved
			// bottom row is actually painted.
			content := stripANSI(m.renderContent())
			if strings.Contains(content, "Esc 退出") {
				t.Fatalf("the viewer mask is still painted under the %s layer:\n%s", ov.name, content)
			}
			if _, parts := frameAssemblyRows(&m); strings.Contains(strings.Join(parts, " "), "reserved=painted-violation") {
				t.Fatalf("%s layer left bottom reservation unpainted: %s", ov.name, strings.Join(parts, " "))
			}
			if rows := screenRows(m); len(rows) != height {
				t.Fatalf("frame rows = %d, want %d under the %s layer", len(rows), height, ov.name)
			}
			if !strings.Contains(content, "desc job-1") {
				t.Fatalf("the bottom status area is not painted under the %s layer:\n%s", ov.name, content)
			}
			if m.inspector.targetID != "job-1" {
				t.Fatalf("the %s layer dropped the viewer target: %q", ov.name, m.inspector.targetID)
			}
			// The viewer takes no keys while suspended, and keeps its state.
			offset := m.inspector.window.offset
			for _, key := range []tea.KeyPressMsg{keyPress("down"), keyPress("home"), keyPress("tab"), keyPress("esc")} {
				if _, _, handled := m.handleInspectorFullscreenKey(key); handled {
					t.Fatalf("the suspended viewer consumed %s under the %s layer", key.String(), ov.name)
				}
			}
			if m.inspector.window.offset != offset {
				t.Fatalf("a key moved the suspended viewer's window: %d -> %d", offset, m.inspector.window.offset)
			}

			ov.clear(&m)
			m.relayout()
			if m.blockingOverlayActive() {
				t.Fatalf("%s layer did not clear", ov.name)
			}
			if !m.inspectorFullscreenVisible() {
				t.Fatalf("the viewer did not resume after the %s layer cleared", ov.name)
			}
			if frame := stripANSI(m.renderContent()); !strings.Contains(frame, "Esc 退出") {
				t.Fatalf("the viewer mask did not resume after the %s layer cleared:\n%s", ov.name, frame)
			}
			if _, cmd, handled := m.handleInspectorFullscreenKey(keyPress("down")); !handled || cmd != nil {
				t.Fatalf("the resumed viewer did not take back the keyboard after %s", ov.name)
			}
		})
	}
}

// TestInspectorMenuOwnsKeysWhileViewerSuspended is the positive half of the
// suspension rule: the blocking layer not only keeps the viewer out, it actually
// receives the key.
func TestInspectorMenuOwnsKeysWhileViewerSuspended(t *testing.T) {
	m, _, _ := inspectorModel(t, inspectorLinesScript(20), "job-1")
	m = enterInspectorViewer(t, m, "job-1")
	_ = viewerFrame(m)
	offset := m.inspector.window.offset
	m.menu.refresh("/", []agenthost.CommandInfo{{Name: "status"}, {Name: "new"}})
	m.relayout()

	m = apply(t, m, keyPress("down"))
	if m.menu.selected != 1 {
		t.Fatalf("menu selection = %d after ↓, want 1 (the menu did not receive the key)", m.menu.selected)
	}
	if m.inspector.window.offset != offset {
		t.Fatalf("the suspended viewer scrolled on a key the menu owned: %d -> %d", offset, m.inspector.window.offset)
	}
}

// TestInspectorComposerFullscreenReconciliation pins the Ctrl+E interaction:
// a blocking layer forces the composer out of its fullscreen layout with the
// draft intact (and never re-enters it), while without a layer the composer
// keeps the keyboard and the preview consumes nothing.
func TestInspectorComposerFullscreenReconciliation(t *testing.T) {
	m, _, _ := inspectorModel(t, inspectorLinesScript(6), "job-1")
	m = previewReady(t, m, "job-1")
	m.input.SetValue("draft survives")
	m.input.SetFullscreen(true, m.fullscreenRows(m.bottomChrome(0)))
	m.relayout()
	if !m.input.Fullscreen() {
		t.Fatal("fixture did not enter the fullscreen composer")
	}

	// No blocking layer: reconciliation is a no-op and the preview consumes
	// nothing, because a fullscreen composer owns all of its keys (N-9).
	m.reconcileComposerFullscreen()
	if !m.input.Fullscreen() || m.input.Value() != "draft survives" {
		t.Fatalf("reconcile without a blocking layer changed the composer: fullscreen=%v value=%q",
			m.input.Fullscreen(), m.input.Value())
	}
	for _, key := range []tea.KeyPressMsg{keyPress("enter"), keyPress("up"), keyPress("down"), keyPress("esc")} {
		if _, _, handled := m.handleInspectorPreviewKey(key); handled {
			t.Fatalf("preview consumed %s under a fullscreen composer", key.String())
		}
	}
	layout := m.bottomChromeLayout()
	if !layout.previewShown {
		t.Fatal("the preview vanished under a fullscreen composer")
	}
	if got, want := len(strings.Split(m.renderSubagentPreview(m.width, layout), "\n")), layout.previewRows(); got != want {
		t.Fatalf("preview rows under a fullscreen composer = %d, want %d", got, want)
	}

	// A background overlay reaches the Update loop: the composer leaves its
	// fullscreen layout, the draft survives and the overlay owns the keyboard.
	m.ask = pendingAsk()
	m = apply(t, m, gitInfoMsg{})
	if m.input.Fullscreen() {
		t.Fatal("a blocking layer left the composer in its fullscreen layout")
	}
	if m.input.Value() != "draft survives" {
		t.Fatalf("leaving the fullscreen composer lost the draft: %q", m.input.Value())
	}
	if !m.blockingOverlayActive() {
		t.Fatal("blockingOverlayActive() = false with the ask panel up")
	}
	if _, _, handled := m.handleInspectorPreviewKey(keyPress("enter")); handled {
		t.Fatal("preview consumed a key while the ask panel owned the keyboard")
	}

	// Clearing the layer does not restore the fullscreen composer (spec §8.9).
	m.ask = nil
	m.reconcileComposerFullscreen()
	if m.input.Fullscreen() {
		t.Fatal("clearing the overlay re-entered the fullscreen composer")
	}
	if m.inspector.mode != inspectorPreview || m.inspector.targetID != "job-1" {
		t.Fatalf("clearing the overlay lost the preview: mode=%v target=%q", m.inspector.mode, m.inspector.targetID)
	}
	// The preview takes the keyboard back: with an empty composer Enter promotes
	// it. (The draft still owns Enter while it is there, so clear it first.)
	m.input.Clear()
	if _, _, handled := m.handleInspectorPreviewKey(keyPress("enter")); !handled {
		t.Fatal("preview did not take the keyboard back after the overlay cleared")
	}
}

// TestInspectorMouseRouting pins the mouse contract: a click on the preview
// drawer enters fullscreen, a click inside the fullscreen mask starts no
// selection and no scrollbar drag, and the wheel scrolls the viewer's own body.
func TestInspectorMouseRouting(t *testing.T) {
	m, host, _ := inspectorModel(t, inspectorLinesScript(40), "job-1")
	m = previewReady(t, m, "job-1")
	m.relayout()
	layout := m.bottomChromeLayout()
	if !layout.previewShown || layout.previewRows() < 2 {
		t.Fatalf("fixture preview not shown: %+v", layout)
	}
	top := m.height - layout.totalRows()
	if !m.subagentPreviewAt(top + 1) {
		t.Fatalf("preview row %d is not reported as the preview area (layout=%+v)", top+1, layout)
	}
	if m.subagentPreviewAt(top + layout.previewRows()) {
		t.Fatal("the status row below the preview is reported as the preview area")
	}
	if _, ok := m.subagentStatusRowAt(top + 1); ok {
		t.Fatal("the preview area is reported as a status row")
	}

	// A click on the preview drawer enters the fullscreen viewer.
	m = apply(t, m, tea.MouseClickMsg{Button: tea.MouseLeft, X: 4, Y: top + 1})
	if m.inspector.mode != inspectorFullscreen {
		t.Fatalf("click on the preview left mode=%v, want fullscreen", m.inspector.mode)
	}
	if m.sel != (selection{}) {
		t.Fatalf("entering fullscreen by click kept a selection: %+v", m.sel)
	}

	// The viewer's mask swallows clicks: no selection, no card toggle, no
	// scrollbar drag — even on the scrollbar column.
	m.sel = selection{active: true, dragging: true, anchor: point{1, 1}, cursor: point{2, 2}}
	m.draggingScrollbar = false
	m.pressedTarget = rowTarget{id: "job-1"}
	offset := m.inspector.window.offset
	for _, x := range []int{min(2, m.width-1), m.width - 1} {
		m = apply(t, m, tea.MouseClickMsg{Button: tea.MouseLeft, X: x, Y: 2})
		if m.sel != (selection{}) {
			t.Fatalf("click at column %d inside the mask left a selection: %+v", x, m.sel)
		}
		if m.draggingScrollbar {
			t.Fatalf("click at column %d inside the mask started a scrollbar drag", x)
		}
		if m.pressedTarget != (rowTarget{}) {
			t.Fatalf("click at column %d inside the mask remembered a card target: %+v", x, m.pressedTarget)
		}
		if m.inspector.window.offset != offset {
			t.Fatalf("click at column %d inside the mask scrolled the viewer", x)
		}
		if m.inspector.mode != inspectorFullscreen {
			t.Fatalf("click inside the mask left the viewer: mode=%v", m.inspector.mode)
		}
	}
	if m.onScrollbar(m.width-1, 0) {
		t.Fatal("the fullscreen mask exposes the transcript scrollbar")
	}

	// The wheel belongs to the viewer's own bounded window.
	_ = viewerFrame(m)
	before := m.inspector.window.offset
	m = apply(t, m, tea.MouseWheelMsg{Button: tea.MouseWheelUp, X: 4, Y: 3})
	if m.inspector.window.offset >= before {
		t.Fatalf("wheel up did not scroll the viewer: %d -> %d", before, m.inspector.window.offset)
	}
	if m.inspector.window.follow {
		t.Fatal("wheel up left the viewer following the tail")
	}
	was := m.inspector.window.offset
	m = apply(t, m, tea.MouseWheelMsg{Button: tea.MouseWheelDown, X: 4, Y: 3})
	if m.inspector.window.offset <= was {
		t.Fatalf("wheel down did not scroll the viewer back: %d -> %d", was, m.inspector.window.offset)
	}
	if rels := host.releaseCalls(); len(rels) != 0 {
		t.Fatalf("mouse interaction released %d pins, want 0", len(rels))
	}
}

// TestInspectorFullscreenEntryClearsSelectionAndScrollbar pins the entry
// invariants of §8.8: entering the viewer drops the mouse selection and the
// selected card, leaves a fullscreen composer, and hides the scrollbar.
func TestInspectorFullscreenEntryClearsSelectionAndScrollbar(t *testing.T) {
	m, _, _ := inspectorModel(t, inspectorLinesScript(6), "job-1")
	m = previewReady(t, m, "job-1")
	// Make the transcript overflow so the scrollbar exists before the mask.
	for i := 0; i < 60; i++ {
		m.transcript.addSystem(fmt.Sprintf("filler line %02d", i))
	}
	m.relayout()
	if !m.transcript.overflowing() {
		t.Fatal("fixture transcript does not overflow; the scrollbar assertions need it")
	}
	if !m.onScrollbar(m.width-1, 0) {
		t.Fatal("fixture has no scrollbar before entering the viewer")
	}
	m.sel = selection{active: true, dragging: true, anchor: point{1, 1}, cursor: point{3, 2}}
	m.selectedCardID = "card-9"
	m.input.SetValue("composer draft")
	m.input.SetFullscreen(true, m.fullscreenRows(m.bottomChrome(0)))
	m.relayout()

	cmd := m.enterInspectorFullscreen()
	if m.inspector.mode != inspectorFullscreen {
		t.Fatalf("mode = %v, want fullscreen", m.inspector.mode)
	}
	if m.sel != (selection{}) {
		t.Fatalf("entering fullscreen kept a selection: %+v", m.sel)
	}
	if m.selectedCardID != "" {
		t.Fatalf("entering fullscreen kept selectedCardID=%q", m.selectedCardID)
	}
	if m.input.Fullscreen() {
		t.Fatal("entering fullscreen left the fullscreen composer on")
	}
	if m.input.Value() != "composer draft" {
		t.Fatalf("leaving the fullscreen composer lost the draft: %q", m.input.Value())
	}
	if m.onScrollbar(m.width-1, 0) {
		t.Fatal("the fullscreen mask still reports a transcript scrollbar")
	}
	// The entry nudge poll is the only command owed.
	if cmd != nil {
		for _, msg := range collectCmdMsgs(t, cmd) {
			if _, ok := msg.(subagentTranscriptMsg); !ok {
				t.Fatalf("viewer entry produced an unexpected %T", msg)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// B. Release command delivery (K10-3 / N10-2)
// ---------------------------------------------------------------------------

// TestInspectorReleaseCmdDeliveredOnEveryClosePath executes the command each
// close path hands back to bubbletea and asserts exactly one Release RPC
// carrying the old session, target, watch identity and pinSeq. The fullscreen
// Esc path is covered by
// TestInspectorFullscreenEscLiveReturnsToPreviewAndEndedReleases.
func TestInspectorReleaseCmdDeliveredOnEveryClosePath(t *testing.T) {
	t.Run("preview esc", func(t *testing.T) {
		m, host, spool := inspectorModel(t, inspectorLinesScript(4), "job-1")
		m = previewReady(t, m, "job-1")
		watch := m.inspector.watchID
		next, cmd := updateModel(t, m, keyPress("esc"))
		if next.inspector.mode != inspectorNone || next.inspector.targetID != "" {
			t.Fatalf("Esc left mode=%v target=%q", next.inspector.mode, next.inspector.targetID)
		}
		branches := assertReleaseRPC(t, host, cmd, "sess-A", "job-1", watch, next.inspector.pinSeq)
		if wantFocus := m.input.Focus() != nil; wantFocus && branches != 2 {
			t.Fatalf("preview Esc batch branches = %d, want 2 (Release + focus)", branches)
		}
		if next.subagents.hasSelection() {
			t.Fatal("closing the preview kept the status-panel selection")
		}
		assertSpoolEmpty(t, spool)
	})

	t.Run("retire auto close", func(t *testing.T) {
		m, host, spool := inspectorModel(t, inspectorLinesScript(4), "job-1")
		m = previewReady(t, m, "job-1")
		watch := m.inspector.watchID
		// The child settles: the terminal frame retires the row and the preview
		// closes with the Release batched into the same Update result.
		next, cmd := updateModel(t, m, subagentDoneMsg{id: "job-1"})
		if next.inspector.mode != inspectorNone || next.inspector.targetID != "" {
			t.Fatalf("retire left mode=%v target=%q", next.inspector.mode, next.inspector.targetID)
		}
		if next.subagents.byID["job-1"] != nil {
			t.Fatal("retire kept the status row")
		}
		assertReleaseRPC(t, host, cmd, "sess-A", "job-1", watch, next.inspector.pinSeq)
		assertSpoolEmpty(t, spool)
	})

	t.Run("new session", func(t *testing.T) {
		m, host, spool := inspectorModel(t, inspectorLinesScript(4), "job-1")
		host.fakeHost.newRes = switchedTo("sess-B", nil, nil)
		m = previewReady(t, m, "job-1")
		watch := m.inspector.watchID
		wantPin := m.inspector.pinSeq + 1
		next, cmd := m.newSession("/new")
		got := next.(Model)
		if got.inspector.mode != inspectorNone || got.inspector.targetID != "" || got.inspector.current != nil {
			t.Fatalf("/new left the inspector open: %+v", got.inspector)
		}
		if got.inspector.watchID != "" {
			t.Fatalf("/new kept the watch identity %q", got.inspector.watchID)
		}
		// The Release is addressed to the session the operator just left.
		branches := assertReleaseRPC(t, host, cmd, "sess-A", "job-1", watch, wantPin)
		if wantFocus := m.input.Focus() != nil; wantFocus && branches < 2 {
			t.Fatalf("/new batch branches = %d, want the Release plus the focus command", branches)
		}
		assertSpoolEmpty(t, spool)
	})

	t.Run("resume session", func(t *testing.T) {
		m, host, spool := inspectorModel(t, inspectorLinesScript(4), "job-1")
		host.fakeHost.resumeRes = switchedTo("sess-B", nil, nil)
		m = previewReady(t, m, "job-1")
		watch := m.inspector.watchID
		wantPin := m.inspector.pinSeq + 1
		next, cmd := m.resumeSession("sess-B")
		got := next.(Model)
		if got.inspector.mode != inspectorNone || got.inspector.targetID != "" {
			t.Fatalf("/resume left the inspector open: %+v", got.inspector)
		}
		branches := assertReleaseRPC(t, host, cmd, "sess-A", "job-1", watch, wantPin)
		if wantFocus := m.input.Focus() != nil; wantFocus && branches < 2 {
			t.Fatalf("/resume batch branches = %d, want the Release plus the focus command", branches)
		}
		assertSpoolEmpty(t, spool)
	})
}

// TestInspectorSwapToSessionWithoutExecutingCmdSendsNoRelease is the negative
// control for the delivery assertions: constructing the command is not sending
// it. swapToSession itself issues no RPC.
func TestInspectorSwapToSessionWithoutExecutingCmdSendsNoRelease(t *testing.T) {
	m, host, _ := inspectorModel(t, inspectorLinesScript(4), "job-1")
	m = previewReady(t, m, "job-1")
	before := host.callCount()
	_, cmd := m.swapToSession("sess-A", switchedTo("sess-B", nil, nil))
	if cmd == nil {
		t.Fatal("swapToSession of an open inspector returned no command")
	}
	if host.callCount() != before {
		t.Fatalf("swapToSession issued %d RPCs before its command ran, want 0", host.callCount()-before)
	}
	if rels := host.releaseCalls(); len(rels) != 0 {
		t.Fatalf("swapToSession delivered %d Release RPCs without its command running", len(rels))
	}
	// Running the command is what delivers it.
	_ = execCmdTree(cmd, 400*time.Millisecond)
	if rels := host.releaseCalls(); len(rels) != 1 {
		t.Fatalf("executing the swap command delivered %d Release RPCs, want 1", len(rels))
	}
}

// inspectorMarkerMsg is a value-only message used to compare commands by the
// message they produce.
type inspectorMarkerMsg struct{ tag string }

// TestInspectorBatchNilFocusEqualsFocus pins the compaction rule the close paths
// rely on: tea.Batch(nil, cmd) is cmd, so a nil Release never hides the focus
// command and vice versa.
func TestInspectorBatchNilFocusEqualsFocus(t *testing.T) {
	focus := func() tea.Msg { return inspectorMarkerMsg{tag: "focus"} }
	batched := tea.Batch(nil, focus)
	if batched == nil {
		t.Fatal("tea.Batch(nil, focus) returned nil")
	}
	msg := batched()
	if _, isBatch := msg.(tea.BatchMsg); isBatch {
		t.Fatalf("tea.Batch(nil, focus) produced a %d-branch batch, want the command itself", len(msg.(tea.BatchMsg)))
	}
	marker, ok := msg.(inspectorMarkerMsg)
	if !ok || marker.tag != "focus" {
		t.Fatalf("tea.Batch(nil, focus) produced %#v, want the focus message", msg)
	}
	// Symmetrically, tea.Batch(focus, nil) is the same command, and two real
	// branches stay a batch.
	if _, isBatch := tea.Batch(focus, nil)().(tea.BatchMsg); isBatch {
		t.Fatal("tea.Batch(focus, nil) produced a batch, want the command itself")
	}
	pair, ok := tea.Batch(focus, focus)().(tea.BatchMsg)
	if !ok || len(pair) != 2 {
		t.Fatalf("tea.Batch(focus, focus) = %#v, want a two-branch batch", tea.Batch(focus, focus)())
	}
}

// TestInspectorReleaseCmdDeadlineAndCancel pins the releaseTimeout contract
// without waiting for it: the RPC carries a context bounded by releaseTimeout,
// the command is fire-and-forget (no message) and it cancels its context as it
// returns.
func TestInspectorReleaseCmdDeadlineAndCancel(t *testing.T) {
	captured := make(chan *inspectorCall, 1)
	script := func(ctx context.Context, _ int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			captured <- c
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		return fullSnap(c.targetID, 1, 1, textBlock(1, 1, "body")), nil
	}
	m, host, _ := inspectorModel(t, script, "job-1")
	m = previewReady(t, m, "job-1")
	watch := m.inspector.watchID
	pin := m.inspector.pinSeq + 1
	cmd := m.releaseSubAgentPin("sess-A", "job-1", watch, pin)
	if cmd == nil {
		t.Fatal("releaseSubAgentPin returned no command")
	}
	start := time.Now()
	msg := cmd()
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Release command took %v against an answering host", elapsed)
	}
	if msg != nil {
		t.Fatalf("Release command produced %T, want nil (fire and forget)", msg)
	}
	var call *inspectorCall
	select {
	case call = <-captured:
	default:
		t.Fatal("Release command never reached the host")
	}
	if call.sessionID != "sess-A" || call.targetID != "job-1" {
		t.Fatalf("Release addressed session %q target %q", call.sessionID, call.targetID)
	}
	if !call.q.Release || call.q.Pin || call.q.WatchID != watch || call.q.PinSeq != pin {
		t.Fatalf("Release query = %+v, want release=true pin=false watch=%q pinSeq=%d", call.q, watch, pin)
	}
	if !call.hasDeadline {
		t.Fatal("Release context carries no deadline")
	}
	left := time.Until(call.deadline)
	if left <= 0 || left > releaseTimeout {
		t.Fatalf("Release deadline is %v away, want (0, %v]", left, releaseTimeout)
	}
	if left < releaseTimeout-time.Second {
		t.Fatalf("Release deadline is %v away, want about %v", left, releaseTimeout)
	}
	if call.ctx.Err() == nil {
		t.Fatal("Release context is still live after the command returned")
	}
	if rels := host.releaseCalls(); len(rels) != 1 {
		t.Fatalf("Release RPCs = %d, want 1", len(rels))
	}
}

// TestInspectorReleaseTimeoutObservesCancellation is the one test that really
// waits for releaseTimeout: a host that blocks the Release RPC must be released
// by the production timeout, and the host must observe the cancellation (K10-4).
func TestInspectorReleaseTimeoutObservesCancellation(t *testing.T) {
	if testing.Short() {
		t.Skip("releaseTimeout is a real bounded wait")
	}
	captured := make(chan *inspectorCall, 1)
	script := func(ctx context.Context, _ int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			captured <- c
			<-ctx.Done()
			return agentcore.SubAgentTranscriptSnapshot{}, ctx.Err()
		}
		return fullSnap(c.targetID, 1, 1, textBlock(1, 1, "body")), nil
	}
	m, _, _ := inspectorModel(t, script, "job-1")
	m = previewReady(t, m, "job-1")
	cmd := m.releaseSubAgentPin("sess-A", "job-1", m.inspector.watchID, m.inspector.pinSeq+1)
	if cmd == nil {
		t.Fatal("releaseSubAgentPin returned no command")
	}
	type result struct {
		msg     tea.Msg
		elapsed time.Duration
	}
	done := make(chan result, 1)
	go func() {
		start := time.Now()
		done <- result{msg: cmd(), elapsed: time.Since(start)}
	}()
	var call *inspectorCall
	select {
	case call = <-captured:
	case <-time.After(2 * time.Second):
		t.Fatal("the blocked Release RPC never reached the host")
	}
	select {
	case res := <-done:
		if res.msg != nil {
			t.Fatalf("Release command produced %T, want nil", res.msg)
		}
		if res.elapsed < releaseTimeout-500*time.Millisecond || res.elapsed > releaseTimeout+3*time.Second {
			t.Fatalf("blocked Release returned after %v, want about %v", res.elapsed, releaseTimeout)
		}
	case <-time.After(releaseTimeout + 5*time.Second):
		t.Fatalf("a blocked Release outlived releaseTimeout (%v) by more than 5s", releaseTimeout)
	}
	if err := call.ctx.Err(); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Release context error = %v, want context.DeadlineExceeded (the host must observe the bound)", err)
	}
}

// TestInspectorRepeatedNewLeavesNoRequestInFlight runs /new three times over an
// open preview: every switch delivers its own Release, each session mints a
// fresh watch identity, and no request is left in flight (spec §11.5).
func TestInspectorRepeatedNewLeavesNoRequestInFlight(t *testing.T) {
	m, host, spool := inspectorModel(t, inspectorLinesScript(4), "job-1")
	host.fakeHost.newRes = switchedTo("sess-new", nil, nil)
	seen := map[string]bool{}
	for i := 0; i < 3; i++ {
		m.subagents.add("job-1", "task", time.Now())
		m = previewReady(t, m, "job-1")
		watch := m.inspector.watchID
		if watch == "" {
			t.Fatalf("iteration %d: no watch identity", i)
		}
		if seen[watch] {
			t.Fatalf("iteration %d reused watch identity %q across a session switch", i, watch)
		}
		seen[watch] = true
		wantPin := m.inspector.pinSeq + 1
		next, cmd := m.newSession("/new")
		got := next.(Model)
		if got.inspector.mode != inspectorNone || got.inspector.targetID != "" {
			t.Fatalf("iteration %d: /new left mode=%v target=%q", i, got.inspector.mode, got.inspector.targetID)
		}
		assertReleaseRPC(t, host, cmd, "sess-A", "job-1", watch, wantPin)
		m = got
	}
	if rels := host.releaseCalls(); len(rels) != 3 {
		t.Fatalf("Release RPCs after three /new = %d, want 3", len(rels))
	}
	if !host.allFinished() {
		t.Fatal("a transcript request is still in flight after three /new")
	}
	if m.inspector.current != nil {
		t.Fatal("/new left an in-flight inspector request installed")
	}
	assertSpoolEmpty(t, spool)
}

// TestInspectorTerminalErrorsInstallNoRequestAndNoReleaseCmd covers the two
// terminal answers that owe the host nothing: a local preflight refusal (payload
// too large) and a closed host, which has nowhere to deliver a Release.
func TestInspectorTerminalErrorsInstallNoRequestAndNoReleaseCmd(t *testing.T) {
	cases := []struct {
		name        string
		err         error
		wantTermErr bool
	}{
		{"too large", agentcore.ErrTranscriptTooLarge, true},
		{"closed", agenthost.ErrClosed, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			script := func(ctx context.Context, _ int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
				if c.q.Release {
					return agentcore.SubAgentTranscriptSnapshot{}, nil
				}
				return agentcore.SubAgentTranscriptSnapshot{}, tc.err
			}
			m, host, spool := inspectorModel(t, script, "job-1")
			cmd := m.openSubagentPreview("job-1")
			if m.inspector.current == nil {
				t.Fatal("the first fetch was not installed")
			}
			msg := transcriptMsgFromCmd(t, cmd)
			next, follow := transcriptStep(t, m, msg)
			if follow != nil {
				t.Fatalf("%s answer scheduled a follow-up command", tc.name)
			}
			if next.inspector.current != nil {
				t.Fatalf("%s answer left a request installed", tc.name)
			}
			if got := next.inspector.terminalErr != ""; got != tc.wantTermErr {
				t.Fatalf("%s terminalErr = %q, want terminal=%v", tc.name, next.inspector.terminalErr, tc.wantTermErr)
			}
			if tc.name == "closed" && next.inspector.mode != inspectorNone {
				t.Fatalf("a closed host left the inspector open: %+v", next.inspector)
			}
			if cmd := next.inspectorSchedule(); cmd != nil {
				t.Fatalf("%s answer still schedules requests", tc.name)
			}
			if rels := host.releaseCalls(); len(rels) != 0 {
				t.Fatalf("%s answer delivered %d Release RPCs, want 0", tc.name, len(rels))
			}
			assertSpoolEmpty(t, spool)
		})
	}
}

// ---------------------------------------------------------------------------
// C. The asynchronous jobId migration matrix (M-7 / N-8)
// ---------------------------------------------------------------------------

// TestInspectorJobIDMigrationFollowsTheRow drives the full launch path: the
// launching call opens the preview, its tool call settles with a jobId, and the
// inspector follows the row to the job — cancelling the old request, dropping
// the pending accumulator, resetting the version and fetching at once with the
// same watch identity.
func TestInspectorJobIDMigrationFollowsTheRow(t *testing.T) {
	pageStarted := make(chan struct{}, 1)
	script := func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		if c.targetID != "call-1" {
			return fullSnap(c.targetID, 1, 1, textBlock(1, 1, "job content")), nil
		}
		switch c.q.Cursor {
		case "":
			if i == 0 {
				return fullSnap("call-1", 7, 3, textBlock(1, 7, "first")), nil
			}
			s := fullSnap("call-1", 8, 4, textBlock(1, 8, "paged"))
			s.HasMore = true
			s.NextCursor = "cur-1"
			return s, nil
		case "cur-1":
			select {
			case pageStarted <- struct{}{}:
			default:
			}
			// The page hangs until the migration cancels it.
			<-ctx.Done()
			return agentcore.SubAgentTranscriptSnapshot{}, ctx.Err()
		}
		return fullSnap(c.targetID, 1, 1), nil
	}
	m, host, spool := inspectorModel(t, script, "call-1")
	m = apply(t, m, toolStartMsg{id: "call-1", name: "task", input: map[string]any{"description": "background work"}})
	m = previewReady(t, m, "call-1")
	watch := m.inspector.watchID

	// A paged sync leaves a pending accumulator and its page request in flight.
	pollCmd := m.inspectorSchedule()
	if pollCmd == nil {
		t.Fatal("live preview scheduled no poll")
	}
	m, pageCmd := transcriptStep(t, m, transcriptMsgFromCmd(t, pollCmd))
	v := m.targetView()
	if v == nil || v.pending == nil {
		t.Fatal("a HasMore response did not create the pending accumulator")
	}
	if pageCmd == nil || m.inspector.current == nil {
		t.Fatal("the pending accumulator did not schedule its next page")
	}
	pageOut := make(chan subagentTranscriptMsg, 1)
	go func() {
		msg, _ := pageCmd().(subagentTranscriptMsg)
		pageOut <- msg
	}()
	select {
	case <-pageStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("the page request never reached the host")
	}
	pageCtx := host.lastCall().ctx
	if host.lastCall().q.Cursor != "cur-1" {
		t.Fatalf("in-flight page cursor = %q, want cur-1", host.lastCall().q.Cursor)
	}

	// Mark the state the migration must reset.
	m.inspector.ended = true
	m.inspector.finalPending = true
	m.inspector.frozen = true
	m.inspector.incomplete = "previous"
	m.inspector.terminalErr = "previous"
	gen := m.inspector.targetGen
	pin := m.inspector.pinSeq

	cmd := m.applyToolEnd("call-1", true, "started", map[string]any{"jobId": "job-1"})
	if cmd == nil {
		t.Fatal("the jobId migration scheduled no fetch")
	}

	// 1. The row moved, keeping its position, and the launching id is tombstoned.
	if m.subagents.byID["call-1"] != nil || m.subagents.byID["job-1"] == nil {
		t.Fatalf("rows after migration: order=%v", m.subagents.order)
	}
	if len(m.subagents.order) != 1 || m.subagents.order[0] != "job-1" {
		t.Fatalf("row order after migration = %v, want [job-1]", m.subagents.order)
	}
	if _, tomb := m.subagents.retired["call-1"]; !tomb {
		t.Fatal("the launching id was not tombstoned")
	}
	if !m.everLive["job-1"] {
		t.Fatal("the migrated job id is not recorded as live evidence")
	}

	// 2. The inspector followed the row and reset every terminal bit.
	if m.inspector.targetID != "job-1" {
		t.Fatalf("inspector target = %q, want job-1", m.inspector.targetID)
	}
	if m.inspector.targetGen != gen+1 {
		t.Fatalf("targetGen = %d, want %d", m.inspector.targetGen, gen+1)
	}
	if m.inspector.watchID != watch {
		t.Fatalf("migration changed the watch identity: %q -> %q", watch, m.inspector.watchID)
	}
	if m.inspector.ended || m.inspector.finalPending || m.inspector.frozen ||
		m.inspector.incomplete != "" || m.inspector.terminalErr != "" {
		t.Fatalf("migration carried terminal state: %+v", m.inspector)
	}

	// 3. The old request is cancelled and the pending accumulator is gone.
	select {
	case <-pageCtx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("migration did not cancel the in-flight page request")
	}
	var pageMsg subagentTranscriptMsg
	select {
	case pageMsg = <-pageOut:
	case <-time.After(2 * time.Second):
		t.Fatal("the cancelled page request never returned")
	}
	if !errors.Is(pageMsg.err, context.Canceled) {
		t.Fatalf("cancelled page error = %v, want context.Canceled", pageMsg.err)
	}
	nv := m.targetView()
	if nv == nil {
		t.Fatal("the migrated target has no view")
	}
	if nv.pending != nil {
		t.Fatal("migration kept the pending accumulator")
	}
	if nv.instance != 0 {
		t.Fatalf("migration kept instance=%d, want 0 so the next fetch is a full sync", nv.instance)
	}
	if m.inspector.views["call-1"] != nil {
		t.Fatal("migration left the launching call's view cached")
	}

	// 4. The first fetch went out immediately with the next pinSeq and the same
	// watch identity, as a fresh full sync.
	fetchMsg := transcriptMsgFromCmd(t, cmd)
	call := host.lastCall()
	if call.targetID != "job-1" || call.sessionID != "sess-A" {
		t.Fatalf("migration fetch = session %q target %q", call.sessionID, call.targetID)
	}
	if !call.q.Pin || call.q.Release || call.q.WatchID != watch || call.q.PinSeq != pin+1 {
		t.Fatalf("migration fetch query = %+v, want pin=true watch=%q pinSeq=%d", call.q, watch, pin+1)
	}
	if call.q.Rev != 0 || call.q.Instance != 0 || len(call.q.Known) != 0 || call.q.Cursor != "" {
		t.Fatalf("migration fetch was not a fresh full sync: %+v", call.q)
	}
	m, _ = transcriptStep(t, m, fetchMsg)

	// 5. The late page of the switched-away target installs nothing.
	before := m.targetView().rev
	m, _ = transcriptStep(t, m, pageMsg)
	if got := m.targetView().rev; got != before {
		t.Fatalf("a late page of the launching call changed the job view rev: %d -> %d", before, got)
	}

	// 6. The run-end sweep does not take the provisional migrated row.
	m = apply(t, m, runEndMsg{})
	if m.subagents.byID["job-1"] == nil {
		t.Fatalf("runEndMsg swept the newly migrated row: order=%v", m.subagents.order)
	}
	if _, tomb := m.subagents.retired["job-1"]; tomb {
		t.Fatal("runEndMsg tombstoned the newly migrated row")
	}
	assertSpoolEmpty(t, spool)
}

// TestInspectorJobIDMigrationOrderMatrix covers the other orderings of the same
// migration: progress before the tool end, a job that settled before it, a
// launch failure, a duplicate tool end and a migration for another target.
func TestInspectorJobIDMigrationOrderMatrix(t *testing.T) {
	migratingModel := func(t *testing.T) (Model, *inspectorHost) {
		t.Helper()
		m, host, _ := inspectorModel(t, inspectorLinesScript(4), "call-1", "job-1")
		m = apply(t, m, toolStartMsg{id: "call-1", name: "task", input: map[string]any{"description": "bg"}})
		m = previewReady(t, m, "call-1")
		return m, host
	}

	t.Run("progress before tool end", func(t *testing.T) {
		m, host := migratingModel(t)
		watch := m.inspector.watchID
		// The child registers under its job id before the launching call settles.
		m = apply(t, m, subagentProgressMsg{id: "job-1", desc: "bg task", activity: "Editing", tokens: 7, startedAt: time.Now()})
		if m.subagents.byID["job-1"] == nil {
			t.Fatal("the progress event did not open the job row")
		}
		if !m.everLive["job-1"] {
			t.Fatal("the progress event did not record live evidence")
		}
		gen := m.inspector.targetGen
		pin := m.inspector.pinSeq
		cmd := m.applyToolEnd("call-1", true, "started", map[string]any{"jobId": "job-1"})
		if len(m.subagents.order) != 1 || m.subagents.order[0] != "job-1" {
			t.Fatalf("rows after the migration = %v, want a single job row", m.subagents.order)
		}
		if _, tomb := m.subagents.retired["call-1"]; !tomb {
			t.Fatal("the launching id survived the migration")
		}
		row := m.subagents.byID["job-1"]
		if row.desc != "bg task" || row.activity != "Editing" || row.tokens != 7 {
			t.Fatalf("merged row = %+v, want the job's own metadata", row)
		}
		if m.inspector.targetID != "job-1" || m.inspector.targetGen != gen+1 {
			t.Fatalf("inspector target=%q gen=%d, want job-1/%d", m.inspector.targetID, m.inspector.targetGen, gen+1)
		}
		msg := transcriptMsgFromCmd(t, cmd)
		call := host.lastCall()
		if call.targetID != "job-1" || call.q.WatchID != watch || call.q.PinSeq != pin+1 {
			t.Fatalf("migration fetch = target %q query %+v, want watch %q pinSeq %d", call.targetID, call.q, watch, pin+1)
		}
		m, _ = transcriptStep(t, m, msg)
		if v := m.targetView(); v == nil || !v.ready {
			t.Fatal("the migrated target never committed a view")
		}
	})

	t.Run("job already settled", func(t *testing.T) {
		m, host := migratingModel(t)
		watch := m.inspector.watchID
		// The child settled before the launching call reported its job id.
		m = apply(t, m, subagentDoneMsg{id: "job-1"})
		if _, tomb := m.subagents.retired["job-1"]; !tomb {
			t.Fatal("fixture: the settled job is not tombstoned")
		}
		cmd := m.applyToolEnd("call-1", true, "started", map[string]any{"jobId": "job-1"})
		if cmd == nil {
			t.Fatal("a job that settled before the migration produced no command")
		}
		// The migrated row is retired at once: the preview closes and releases.
		if m.subagents.byID["job-1"] != nil {
			t.Fatalf("the already-settled job row survived: %v", m.subagents.order)
		}
		if m.inspector.mode != inspectorNone || m.inspector.targetID != "" {
			t.Fatalf("the migration of a settled job left mode=%v target=%q", m.inspector.mode, m.inspector.targetID)
		}
		assertReleaseRPC(t, host, cmd, "sess-A", "job-1", watch, m.inspector.pinSeq)
		if m.inspector.mode != inspectorNone {
			t.Fatal("the late migration response re-opened the inspector")
		}
	})

	t.Run("launch failure", func(t *testing.T) {
		m, host := migratingModel(t)
		watch := m.inspector.watchID
		// No jobId: the synchronous failure retires the row and closes the preview.
		cmd := m.applyToolEnd("call-1", false, "launch failed", nil)
		if m.subagents.byID["call-1"] != nil {
			t.Fatalf("a failed launch kept its row: %v", m.subagents.order)
		}
		if _, tomb := m.subagents.retired["call-1"]; !tomb {
			t.Fatal("a failed launch did not tombstone the launching id")
		}
		if m.inspector.mode != inspectorNone || m.inspector.targetID != "" {
			t.Fatalf("a failed launch left mode=%v target=%q", m.inspector.mode, m.inspector.targetID)
		}
		assertReleaseRPC(t, host, cmd, "sess-A", "call-1", watch, m.inspector.pinSeq)
	})

	t.Run("duplicate and late tool end", func(t *testing.T) {
		m, _ := migratingModel(t)
		first := m.applyToolEnd("call-1", true, "started", map[string]any{"jobId": "job-1"})
		if first == nil {
			t.Fatal("the first jobId migration scheduled no fetch")
		}
		gen, pin := m.inspector.targetGen, m.inspector.pinSeq
		for _, jobID := range []string{"job-1", "job-2"} {
			dup := m.applyToolEnd("call-1", true, "started", map[string]any{"jobId": jobID})
			if dup != nil {
				t.Fatalf("a duplicate ToolEnd (%s) returned a command", jobID)
			}
			if m.inspector.targetID != "job-1" || m.inspector.targetGen != gen || m.inspector.pinSeq != pin {
				t.Fatalf("a duplicate ToolEnd (%s) changed the inspector: target=%q gen=%d pin=%d",
					jobID, m.inspector.targetID, m.inspector.targetGen, m.inspector.pinSeq)
			}
			if len(m.subagents.order) != 1 || m.subagents.order[0] != "job-1" {
				t.Fatalf("a duplicate ToolEnd (%s) changed the rows: %v", jobID, m.subagents.order)
			}
		}
	})

	t.Run("another target is left alone", func(t *testing.T) {
		m, _ := migratingModel(t)
		if cmd := m.applyToolEnd("call-1", true, "started", map[string]any{"jobId": "job-1"}); cmd == nil {
			t.Fatal("the migration scheduled no fetch")
		}
		gen, pin := m.inspector.targetGen, m.inspector.pinSeq
		if cmd := m.migrateInspectorTarget("other-call", "job-9"); cmd != nil {
			t.Fatal("migrating an id that is not the inspector target returned a command")
		}
		if cmd := m.migrateInspectorTarget("job-1", ""); cmd != nil {
			t.Fatal("migrating to an empty id returned a command")
		}
		if m.inspector.targetID != "job-1" || m.inspector.targetGen != gen || m.inspector.pinSeq != pin {
			t.Fatalf("an unrelated migration changed the inspector: target=%q gen=%d pin=%d",
				m.inspector.targetID, m.inspector.targetGen, m.inspector.pinSeq)
		}
	})
}

// TestInspectorJobIDMigrationReusesTheCachedJobView covers the migration onto a
// job id that already has a cached view: the cached content stays visible, the
// version is reset and the next fetch is a full sync from Rev=0.
func TestInspectorJobIDMigrationReusesTheCachedJobView(t *testing.T) {
	script := func(ctx context.Context, _ int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		return fullSnap(c.targetID, 3, 2, textBlock(1, 3, "content of "+c.targetID)), nil
	}
	m, host, _ := inspectorModel(t, script, "call-1", "job-1")
	// The job view is already cached from an earlier inspection.
	m = previewReady(t, m, "job-1")
	m = apply(t, m, toolStartMsg{id: "call-1", name: "task", input: map[string]any{"description": "bg"}})
	m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, m.switchInspectorTarget("call-1")))
	if v := m.inspector.views["job-1"]; v == nil || !v.ready {
		t.Fatal("fixture lost the cached job view")
	}
	gen := m.inspector.targetGen
	cmd := m.applyToolEnd("call-1", true, "started", map[string]any{"jobId": "job-1"})
	if m.inspector.targetID != "job-1" || m.inspector.targetGen != gen+1 {
		t.Fatalf("inspector target=%q gen=%d, want job-1/%d", m.inspector.targetID, m.inspector.targetGen, gen+1)
	}
	if m.inspector.views["call-1"] != nil {
		t.Fatal("the launching call's view survived the migration")
	}
	v := m.targetView()
	if v == nil || v.store == nil {
		t.Fatal("the migration dropped the cached job view")
	}
	if blk, ok := v.store.Get(1); !ok || blk.Text != "content of job-1" {
		t.Fatalf("cached job block = %+v ok=%v, want the cached content on screen", blk, ok)
	}
	if v.instance != 0 {
		t.Fatalf("migration kept instance=%d, want 0 so the job re-syncs from Rev=0", v.instance)
	}
	msg := transcriptMsgFromCmd(t, cmd)
	call := host.lastCall()
	if call.targetID != "job-1" {
		t.Fatalf("migration fetch addressed %q", call.targetID)
	}
	if call.q.Rev != 0 || call.q.Instance != 0 || len(call.q.Known) != 0 || call.q.Cursor != "" {
		t.Fatalf("migration fetch for a cached job = %+v, want a full sync from Rev=0", call.q)
	}
	m, _ = transcriptStep(t, m, msg)
	if v := m.targetView(); !v.ready || v.rev != 3 || v.instance != 2 {
		t.Fatalf("job view after the fresh sync = %+v", v)
	}
}

// TestInspectorRetireSweepNeverLiveKeepsTheGraceWindow pins the sweep rule: a
// row that never produced live evidence is only detached (no tombstone, no
// freeze), gets a fresh grace window, and a registration inside that window is
// adopted and keeps polling.
func TestInspectorRetireSweepNeverLiveKeepsTheGraceWindow(t *testing.T) {
	m, host, spool := inspectorModel(t, inspectorLinesScript(4), "call-1")
	// A child that has not registered yet: the host answers NOT_FOUND inside the
	// startup grace, which is not live evidence (a successful transcript response
	// would be, spec §8.4).
	host.setScript(func(ctx context.Context, _ int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		return agentcore.SubAgentTranscriptSnapshot{}, agentcore.ErrNoSuchSubAgent
	})
	m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, m.openSubagentPreview("call-1")))
	if m.everLive["call-1"] {
		t.Fatal("fixture: a NOT_FOUND answer must not be live evidence")
	}
	// Clear the NOT_FOUND backoff so the post-registration schedule is observable.
	m.inspector.nextTry = time.Time{}
	// The startup grace expires and the frame-clock sweep removes the row.
	m.subagents.byID["call-1"].provisionalUntil = time.Time{}
	before := time.Now()
	cmd := m.retireUnregisteredRows()
	if cmd != nil {
		t.Fatal("sweeping a never-live row returned a command")
	}
	if m.subagents.byID["call-1"] != nil {
		t.Fatalf("the expired provisional row survived the sweep: %v", m.subagents.order)
	}
	if _, tomb := m.subagents.retired["call-1"]; tomb {
		t.Fatal("a never-live sweep tombstoned the id; its late registration would be lost")
	}
	if m.inspector.mode != inspectorPreview || m.inspector.targetID != "call-1" {
		t.Fatalf("the sweep closed a preview that may still be waiting: mode=%v target=%q",
			m.inspector.mode, m.inspector.targetID)
	}
	if m.inspector.ended || m.inspector.frozen {
		t.Fatalf("the sweep froze the inspector: %+v", m.inspector)
	}
	if m.inspector.starting.Before(before) {
		t.Fatalf("the sweep did not open a fresh grace window: starting=%v (before=%v)", m.inspector.starting, before)
	}
	if m.inspector.terminalErr != "" || m.inspector.errMsg != "" || m.inspector.retry != 0 {
		t.Fatalf("the sweep left a terminal or error note: %+v", m.inspector)
	}
	if rels := host.releaseCalls(); len(rels) != 0 {
		t.Fatalf("the sweep delivered %d Release RPCs, want 0", len(rels))
	}

	// The child registers inside the fresh window: it is adopted again, the
	// preview keeps polling and the header never claims the target ended.
	m = apply(t, m, subagentProgressMsg{id: "call-1", desc: "late child", activity: "Thinking", tokens: 3, startedAt: time.Now()})
	if m.subagents.byID["call-1"] == nil {
		t.Fatal("a registration inside the grace window was not adopted")
	}
	if !m.everLive["call-1"] {
		t.Fatal("the late registration was not recorded as live evidence")
	}
	if got := m.inspectorHeaderStatus(); got == "已结束" {
		t.Fatalf("header status = %q after a late registration, want a live state", got)
	}
	if !m.inspectorNeedsClock() {
		t.Fatal("the preview stopped its clock after the late registration")
	}
	if m.inspectorSchedule() == nil {
		t.Fatal("the late registration resumed no polling")
	}
	assertSpoolEmpty(t, spool)
}

// TestInspectorRetireSweepEverLiveTakesTheOrdinaryPath is the counterpart: a
// child that registered inside one frame (progress, then the sweep) must not be
// treated as never-live.
func TestInspectorRetireSweepEverLiveTakesTheOrdinaryPath(t *testing.T) {
	m, host, spool := inspectorModel(t, inspectorLinesScript(4), "call-2")
	m = previewReady(t, m, "call-2")
	watch := m.inspector.watchID
	// The child registers: everLive is recorded by the progress frame itself.
	m = apply(t, m, subagentProgressMsg{id: "call-2", desc: "fast child", activity: "Thinking", startedAt: time.Now()})
	if !m.everLive["call-2"] {
		t.Fatal("the progress frame did not record live evidence")
	}
	m.subagents.byID["call-2"].provisionalUntil = time.Time{}
	cmd := m.retireUnregisteredRows()
	if m.subagents.byID["call-2"] != nil {
		t.Fatalf("the swept row survived: %v", m.subagents.order)
	}
	if _, tomb := m.subagents.retired["call-2"]; !tomb {
		t.Fatal("the sweep of an ever-live row did not tombstone the id")
	}
	if m.everLive["call-2"] {
		t.Fatal("the ordinary retirement left the live evidence behind")
	}
	if m.inspector.mode != inspectorNone || m.inspector.targetID != "" {
		t.Fatalf("the sweep of an ever-live preview target left mode=%v target=%q", m.inspector.mode, m.inspector.targetID)
	}
	assertReleaseRPC(t, host, cmd, "sess-A", "call-2", watch, m.inspector.pinSeq)
	assertSpoolEmpty(t, spool)
}

// TestInspectorCloseKeepsEverLive pins the evidence lifetime: closing the
// inspector is a UI decision and must not downgrade a child that has already
// reported live progress into a never-registered one.
func TestInspectorCloseKeepsEverLive(t *testing.T) {
	m, host, _ := inspectorModel(t, inspectorLinesScript(4), "call-3")
	m = previewReady(t, m, "call-3")
	m.everLive = map[string]bool{"call-3": true}
	if cmd := m.closeInspector(retireObserved); cmd == nil {
		t.Fatal("closeInspector returned no Release command")
	}
	if !m.everLive["call-3"] {
		t.Fatal("closeInspector cleared everLive")
	}
	if rels := host.releaseCalls(); len(rels) != 0 {
		t.Fatalf("closeInspector delivered %d Release RPCs before its command ran, want 0", len(rels))
	}
	// The consequence is observable: a later sweep still takes the ordinary path.
	m.subagents.byID["call-3"].provisionalUntil = time.Time{}
	m.retireUnregisteredRows()
	if _, tomb := m.subagents.retired["call-3"]; !tomb {
		t.Fatal("a sweep after closeInspector treated the live child as never-live")
	}
}

// ---------------------------------------------------------------------------
// D. Asynchronous row indexing (K7-1 / K7-3 / R5-5)
// ---------------------------------------------------------------------------

// largeLinesBlock is a plain streaming text block big enough for the async
// indexing path: its body bytes exceed an injected renderChunkBytes and its row
// count exceeds maxCachedBlockRows, so its row source is the segmented class.
func largeLinesBlock(seq int, rev uint64, lines int) agentcore.SubAgentTranscriptBlock {
	b := textBlock(seq, rev, strings.Repeat("row \n", lines))
	b.Done = false
	return b
}

// indexMsgsFromCmd runs a command tree and returns every index message it
// produced (the transcript responses it also carries are discarded).
func indexMsgsFromCmd(t testing.TB, cmd tea.Cmd) []subagentIndexMsg {
	t.Helper()
	var out []subagentIndexMsg
	for _, msg := range collectCmdMsgs(t, cmd) {
		if im, ok := msg.(subagentIndexMsg); ok {
			out = append(out, im)
		}
	}
	return out
}

// indexFixture builds a fullscreen viewer over one large block with the async
// index batch already dispatched (and not applied).
func indexFixture(t *testing.T, blocks ...agentcore.SubAgentTranscriptBlock) (Model, *inspectorHost, []subagentIndexMsg) {
	t.Helper()
	m, host, _ := inspectorModel(t, blockScript(blocks...), "job-1")
	// The batch keeps every block body resident: the assertions are about the
	// index, not about the spool.
	m.inspector.memoryBudget = 8 << 20
	m.inspector.spoolQuota = 16 << 20
	m = previewReady(t, m, "job-1")
	msgs := indexMsgsFromCmd(t, m.enterInspectorFullscreen())
	return m, host, msgs
}

// TestInspectorIndexBatchAppliedAndFooterConverges pins the async indexing seam:
// a block larger than renderChunkBytes is counted off the Update goroutine, the
// footer shows the placeholder until the counts land, and applying the response
// installs the row count and clears the in-flight marker.
func TestInspectorIndexBatchAppliedAndFooterConverges(t *testing.T) {
	rsChunkBytes(t, 1024)
	blk := largeLinesBlock(1, 1, 2500)
	m, _, msgs := indexFixture(t, blk)
	if len(msgs) != 1 {
		t.Fatalf("index batches = %d, want 1", len(msgs))
	}
	v := m.targetView()
	if !v.indexing[blk.Seq] {
		t.Fatal("the dispatched block is not marked indexing")
	}
	if v.counted[blk.Seq] {
		t.Fatal("a block whose count is in flight is already marked counted")
	}
	if got := v.rows.total(); got != 0 {
		t.Fatalf("row index total before the counts land = %d, want 0", got)
	}

	// The footer reports the pending index with the placeholder range. It is read
	// at a width that does not clip the key legend.
	viewport := m.inspectorViewportHeight()
	footerBefore := stripANSI(m.inspectorFooterLine(200, viewport))
	if !strings.Contains(footerBefore, "/ …") {
		t.Fatalf("footer before the index response = %q, want the … / … placeholder", footerBefore)
	}
	if strings.Count(stripANSI(m.renderFullscreenInspector(80, 20)), "\n") != 19 {
		t.Fatal("the viewer frame is not exactly the terminal height")
	}

	// Applying the response installs the count and clears the in-flight marker.
	m = apply(t, m, msgs[0])
	if len(v.indexing) != 0 {
		t.Fatalf("indexing markers after the response = %v, want none", v.indexing)
	}
	if !v.counted[blk.Seq] {
		t.Fatal("the response did not mark the block counted")
	}
	src := inspectorBlockSource(m.theme, blk, m.contentWidth(), false)
	want := rowSourceTotalRows(src)
	if want == 0 {
		t.Fatal("fixture: the reference row count is zero")
	}
	if got := v.rows.total(); got != want {
		t.Fatalf("row index total after the response = %d, want %d", got, want)
	}
	footerAfter := stripANSI(m.inspectorFooterLine(200, viewport))
	if strings.Contains(footerAfter, "/ …") {
		t.Fatalf("footer still shows the placeholder after indexing: %q", footerAfter)
	}
	if !strings.Contains(footerAfter, fmt.Sprintf("/ %d", want)) {
		t.Fatalf("footer %q does not report the indexed total %d", footerAfter, want)
	}
}

// TestInspectorIndexBatchBounds pins the two batch bounds: at most
// indexBatchBlocks blocks and at most max(indexBatchBytes, single block body)
// per batch, with a block above the byte budget becoming a batch of its own.
func TestInspectorIndexBatchBounds(t *testing.T) {
	t.Run("block count", func(t *testing.T) {
		rsChunkBytes(t, 1024)
		blocks := make([]agentcore.SubAgentTranscriptBlock, 0, indexBatchBlocks+1)
		for i := 1; i <= indexBatchBlocks+1; i++ {
			blocks = append(blocks, largeLinesBlock(i, 1, 2500))
		}
		m, _, msgs := indexFixture(t, blocks...)
		if len(msgs) != 2 {
			t.Fatalf("batches = %d, want 2 (%d + 1)", len(msgs), indexBatchBlocks)
		}
		if got := len(msgs[0].seqs); got != indexBatchBlocks {
			t.Fatalf("first batch blocks = %d, want %d", got, indexBatchBlocks)
		}
		if got := len(msgs[1].seqs); got != 1 {
			t.Fatalf("second batch blocks = %d, want 1", got)
		}
		seen := make(map[int]int, len(blocks))
		for _, msg := range msgs {
			if msg.width != m.contentWidth() {
				t.Fatalf("batch width = %d, want the content width %d", msg.width, m.contentWidth())
			}
			if len(msg.seqs) > indexBatchBlocks {
				t.Fatalf("a batch carried %d blocks, want <= %d", len(msg.seqs), indexBatchBlocks)
			}
			if len(msg.chunkRows) != len(msg.seqs) || len(msg.blockRevs) != len(msg.seqs) {
				t.Fatalf("batch shape: seqs=%d rows=%d revs=%d", len(msg.seqs), len(msg.chunkRows), len(msg.blockRevs))
			}
			sum := 0
			for _, rows := range msg.chunkRows {
				sum += rows
			}
			if msg.totalRows != sum {
				t.Fatalf("batch totalRows = %d, want the sum of its counts %d", msg.totalRows, sum)
			}
			for _, seq := range msg.seqs {
				seen[seq]++
			}
		}
		if len(seen) != len(blocks) {
			t.Fatalf("dispatched %d sequences, want %d", len(seen), len(blocks))
		}
		for seq, n := range seen {
			if n != 1 {
				t.Fatalf("seq %d was dispatched %d times, want once", seq, n)
			}
		}
	})

	t.Run("byte budget", func(t *testing.T) {
		rsChunkBytes(t, 4096)
		huge := func(seq, n int) agentcore.SubAgentTranscriptBlock {
			b := textBlock(seq, 1, strings.Repeat("a", n))
			b.Done = false
			return b
		}
		// Two blocks of 1.2 MiB exceed indexBatchBytes together, so each becomes a
		// batch of its own; a single block above the budget is still one batch.
		blocks := []agentcore.SubAgentTranscriptBlock{
			huge(1, 1200*1024),
			huge(2, 1200*1024),
			huge(3, 2500*1024),
		}
		_, _, msgs := indexFixture(t, blocks...)
		if len(msgs) != len(blocks) {
			t.Fatalf("batches = %d, want %d (one per oversized block)", len(msgs), len(blocks))
		}
		total := 0
		for i, msg := range msgs {
			if len(msg.seqs) != 1 {
				t.Fatalf("batch %d carried %d blocks, want 1", i, len(msg.seqs))
			}
			body := len(blocks[msg.seqs[0]-1].Text)
			limit := indexBatchBytes
			if body > limit {
				limit = body
			}
			if body > limit {
				t.Fatalf("batch %d body %d exceeds its own limit %d", i, body, limit)
			}
			total += msg.totalRows
		}
		if total == 0 {
			t.Fatal("the oversized batches counted no rows")
		}
	})
}

// TestInspectorStaleIndexBatchIsDiscardedAndRedispatched walks every staleness
// dimension of K7-3: a batch whose identity moved, whose width moved, whose
// block rev moved or whose marker was dropped installs nothing, clears the
// in-flight marker, and the next tick re-dispatches the block.
func TestInspectorStaleIndexBatchIsDiscardedAndRedispatched(t *testing.T) {
	rsChunkBytes(t, 1024)
	newFixture := func(t *testing.T) (Model, subagentIndexMsg) {
		t.Helper()
		blk := largeLinesBlock(1, 1, 2500)
		m, _, msgs := indexFixture(t, blk)
		if len(msgs) != 1 {
			t.Fatalf("index batches = %d, want 1", len(msgs))
		}
		return m, msgs[0]
	}
	rejected := func(t *testing.T, m Model) {
		t.Helper()
		v := m.targetView()
		if v == nil {
			t.Fatal("fixture lost the view")
		}
		if v.counted[1] {
			t.Fatal("a stale index batch installed its row count")
		}
		if v.indexing[1] {
			t.Fatal("a stale index batch left the block marked indexing")
		}
		if got := v.rows.total(); got != 0 {
			t.Fatalf("a stale index batch changed the row index total to %d", got)
		}
	}
	redispatched := func(t *testing.T, m Model) {
		t.Helper()
		again := indexMsgsFromCmd(t, m.inspectorCheckTick())
		if len(again) != 1 || len(again[0].seqs) != 1 || again[0].seqs[0] != 1 {
			t.Fatalf("re-dispatch after a stale batch = %+v, want one batch carrying seq 1", again)
		}
	}

	staleCases := []struct {
		name   string
		mutate func(t *testing.T, m *Model, msg *subagentIndexMsg)
	}{
		{"target generation", func(t *testing.T, m *Model, msg *subagentIndexMsg) { msg.targetGen++ }},
		{"session generation", func(t *testing.T, m *Model, msg *subagentIndexMsg) { msg.sessionGen++ }},
		{"target id", func(t *testing.T, m *Model, msg *subagentIndexMsg) { msg.targetID = "other-job" }},
		{"width", func(t *testing.T, m *Model, msg *subagentIndexMsg) { msg.width-- }},
	}
	for _, tc := range staleCases {
		t.Run(tc.name, func(t *testing.T) {
			m, msg := newFixture(t)
			tc.mutate(t, &m, &msg)
			m = apply(t, m, msg)
			rejected(t, m)
			redispatched(t, m)
		})
	}

	t.Run("block rev", func(t *testing.T) {
		m, msg := newFixture(t)
		v := m.targetView()
		// The block is replaced (same size class, new rev) while its count is in
		// flight: only this block's own rev matters, so its count is dropped.
		v.store.Set(largeLinesBlock(1, 2, 2500))
		m = apply(t, m, msg)
		rejected(t, m)
		redispatched(t, m)
	})

	t.Run("block no longer indexing", func(t *testing.T) {
		m, msg := newFixture(t)
		delete(m.targetView().indexing, 1)
		m = apply(t, m, msg)
		rejected(t, m)
		redispatched(t, m)
	})

	t.Run("view reset drops indexing", func(t *testing.T) {
		m, msg := newFixture(t)
		v := m.targetView()
		v.clearIndices()
		m = apply(t, m, msg)
		rejected(t, m)
		// A view whose store is gone is re-opened from scratch on the next fetch.
		if v.store == nil {
			t.Fatal("fixture: the store disappeared")
		}
	})
}

// TestInspectorIndexBatchCommandRaceSafeWithStoreMutations runs the index batch
// command off the Update goroutine while the store is mutated (Set, spill,
// compact, close), proving the closure only holds immutable string heads and
// that applying its message afterwards is safe (R5-5 / N5-7).
func TestInspectorIndexBatchCommandRaceSafeWithStoreMutations(t *testing.T) {
	rsChunkBytes(t, 1024)
	for round := 0; round < 3; round++ {
		blk := largeLinesBlock(1, 1, 2500)
		m, _, _ := inspectorModel(t, blockScript(blk), "job-1")
		m.inspector.memoryBudget = 1 << 20
		m.inspector.spoolQuota = 4 << 20
		m = previewReady(t, m, "job-1")
		v := m.targetView()
		cmd := m.buildViewIndex(v, m.contentWidth(), true)
		if cmd == nil {
			t.Fatalf("round %d: buildViewIndex dispatched nothing", round)
		}
		done := make(chan tea.Msg, 1)
		go func() { done <- cmd() }()
		// The Update goroutine keeps working on the store while the batch runs.
		v.store.Set(textBlock(2, 1, "late block"))
		v.store.SpillUntil(0)
		_ = v.store.compact()
		v.store.Close()
		msg := <-done
		// The message is still safe to apply: its blocks are gone, so the batch is
		// dropped block by block without touching the closed store.
		m = apply(t, m, msg)
		if v.indexing != nil && v.indexing[1] {
			t.Fatalf("round %d: the block stayed marked indexing after its store closed", round)
		}
		if v.counted[1] {
			t.Fatalf("round %d: a closed store still produced a row count", round)
		}
	}
}

// TestInspectorIndexAliasBytesCleared pins the alias accounting: a dispatch
// records the body bytes its in-flight command keeps alive, and consuming the
// response clears them (K9-4 / N9-4). Closing or resetting the inspector drops
// the store that carried the probe altogether.
func TestInspectorIndexAliasBytesCleared(t *testing.T) {
	rsChunkBytes(t, 1024)
	blk := largeLinesBlock(1, 1, 2500)
	// The first answer commits the view; the entry nudge poll is answered Unchanged
	// so the store (and the probe attached to it) survives; any later poll is a
	// full resync, which is the commit.
	script := func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		switch i {
		case 0:
			return fullSnap(c.targetID, 1, 1, blk), nil
		case 1:
			s := inspectorMetaSnap(c.targetID)
			s.Rev, s.Instance = 1, 1
			return unchangedSnap(s), nil
		default:
			return fullSnap(c.targetID, 2, 2, blk), nil
		}
	}
	m, _, _ := inspectorModel(t, script, "job-1")
	m.inspector.memoryBudget = 8 << 20
	m.inspector.spoolQuota = 16 << 20
	m = previewReady(t, m, "job-1")
	v := m.targetView()
	v.store.probe = &storeProbe{}

	var batch *subagentIndexMsg
	if cmd := m.enterInspectorFullscreen(); cmd != nil {
		for _, msg := range collectCmdMsgs(t, cmd) {
			switch got := msg.(type) {
			case subagentTranscriptMsg:
				m, _ = transcriptStep(t, m, got)
			case subagentIndexMsg:
				cp := got
				batch = &cp
			}
		}
	}
	if batch == nil {
		t.Fatal("entering the viewer dispatched no index batch")
	}
	if m.targetView().store != v.store {
		t.Fatal("the entry nudge poll replaced the store the probe was attached to")
	}
	aliased := v.store.probe.indexAliasBytes
	if aliased < len(blk.Text) {
		t.Fatalf("indexAliasBytes = %d, want at least the block body (%d bytes)", aliased, len(blk.Text))
	}
	m = apply(t, m, *batch)
	if got := v.store.probe.indexAliasBytes; got != 0 {
		t.Fatalf("indexAliasBytes = %d after the response was applied, want 0", got)
	}

	// A second dispatch/response cycle (forced by a resize, which invalidates every
	// count) ends at 0 again.
	resetViewIndex(v)
	again := indexMsgsFromCmd(t, m.buildViewIndex(v, m.contentWidth(), true))
	if len(again) != 1 {
		t.Fatalf("re-dispatch produced %d batches, want 1", len(again))
	}
	if v.store.probe.indexAliasBytes == 0 {
		t.Fatal("the second dispatch recorded no aliased bytes")
	}
	m = apply(t, m, again[0])
	if got := v.store.probe.indexAliasBytes; got != 0 {
		t.Fatalf("indexAliasBytes = %d after a second cycle, want 0", got)
	}

	// A commit (a full resync) replaces the store and drops the derived index, so
	// the alias accounting of the previous store does not survive it.
	v.store.probe.indexAliasBytes = 4096
	pollCmd := m.inspectorSchedule()
	if pollCmd == nil {
		t.Fatal("the live viewer scheduled no poll")
	}
	m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, pollCmd))
	if v.store == nil || v.store.probe != nil {
		t.Fatalf("a commit kept the previous store's probe: %+v", v.store)
	}
	if len(v.indexing) != 0 {
		t.Fatalf("a commit kept %d in-flight index markers", len(v.indexing))
	}

	// Closing drops the view and its store, so no alias counter outlives it.
	m.closeInspector(retireObserved)
	if m.inspector.views["job-1"] != nil || v.store != nil {
		t.Fatal("closeInspector kept the view or its store")
	}
	// Resetting does the same for every cached view.
	m = apply(t, m, toolStartMsg{id: "job-1", name: "task", input: map[string]any{"description": "again"}})
	m = previewReady(t, m, "job-1")
	m.resetSubagentInspector()
	if len(m.inspector.views) != 0 {
		t.Fatalf("resetSubagentInspector kept %d views", len(m.inspector.views))
	}
	// A fresh inspection starts a fresh store whose alias counter begins at 0.
	m.subagents.add("job-1", "again", time.Now())
	m = previewReady(t, m, "job-1")
	if fresh := m.targetView(); fresh == nil || fresh.store == nil || fresh.store.probe != nil {
		t.Fatalf("a fresh inspection reused the previous store: %+v", fresh)
	}
}

// ---------------------------------------------------------------------------
// E. Render seams
// ---------------------------------------------------------------------------

// TestInspectorStreamingBlockRendersMarkdownOnlyAfterDone pins the streaming
// contract of a large text block: while the block is not Done it is plain
// wrapped text and no Markdown is rendered; once Done the Markdown source is
// built once, and neither an unchanged rev nor a second render re-derives or
// re-renders it (negative control).
func TestInspectorStreamingBlockRendersMarkdownOnlyAfterDone(t *testing.T) {
	rsChunkBytes(t, 512)
	// Enough lines to exceed maxCachedBlockRows, so both the plain and the
	// Markdown source are the segmented classes and nothing is cached as a small
	// block (the row counts are what make the probes meaningful).
	body := strings.Repeat("- 条目 **a**\n", 2500)
	if len(body) <= maxCachedBlockRows {
		t.Fatalf("fixture body = %d bytes, want more than %d", len(body), maxCachedBlockRows)
	}
	streaming := textBlock(1, 1, body)
	streaming.Done = false
	done := textBlock(1, 2, body)
	script := func(ctx context.Context, i int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		if i == 0 {
			return fullSnap(c.targetID, 1, 1, streaming), nil
		}
		return deltaSnap(c.targetID, 2, 1, done), nil
	}
	m, _, _ := inspectorModel(t, script, "job-1")
	m = previewReady(t, m, "job-1")
	v := m.targetView()
	width := effectiveWrapWidth(m.contentWidth())

	// Before Done: the block is a plain segmented source and renders exactly like
	// plain wrapping — Markdown is never reached.
	src := m.viewBlockSource(v, 1, width, false)
	if _, isMD := src.(*markdownRowSource); isMD {
		t.Fatal("a streaming (not Done) block was built as a Markdown source")
	}
	chunked, isChunked := src.(*chunkedTextRows)
	if !isChunked {
		t.Fatalf("streaming source = %T, want the segmented plain class", src)
	}
	if chunked.idx.chunks < 2 {
		t.Fatalf("streaming source has %d segments, want several", chunked.idx.chunks)
	}
	if chunked.idx.totalRows() <= maxCachedBlockRows {
		t.Fatalf("streaming rows = %d, want more than maxCachedBlockRows", chunked.idx.totalRows())
	}
	probe := &rowSourceProbe{}
	setRowSourceProbe(src, probe)
	got := src.Rows(m.theme, width, 0, src.TotalRows())
	want := wrapStyledRows(sanitizeTerminal(body), width, constantStyler(m.theme, rowStyleAssistant))
	if len(got) != len(want) {
		t.Fatalf("streaming rows = %d, want %d", len(got), len(want))
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("streaming row %d = %q, want %q", i, got[i], want[i])
		}
	}
	if probe.markdownRenders != 0 {
		t.Fatalf("the streaming block rendered Markdown %d times, want 0", probe.markdownRenders)
	}
	if again := m.viewBlockSource(v, 1, width, false); again != src {
		t.Fatal("an unchanged streaming block was re-derived instead of reusing its source")
	}

	// The delta marks the block Done: the Markdown source replaces the plain one.
	poll := m.inspectorSchedule()
	if poll == nil {
		t.Fatal("live preview scheduled no poll")
	}
	m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, poll))
	v = m.targetView()
	if meta, ok := v.store.Meta(1); !ok || !meta.flags.Done {
		t.Fatalf("the delta did not mark the block Done: %+v ok=%v", meta, ok)
	}
	src = m.viewBlockSource(v, 1, width, false)
	md, isMD := src.(*markdownRowSource)
	if !isMD {
		t.Fatalf("a Done large block source = %T, want the Markdown class", src)
	}
	probe = &rowSourceProbe{}
	setRowSourceProbe(src, probe)
	rows := src.Rows(m.theme, width, 0, src.TotalRows())
	if len(rows) == 0 || len(rows) != md.total {
		t.Fatalf("Done Markdown rows = %d, want the indexed total %d", len(rows), md.total)
	}
	// Markdown was actually rendered (not a plain-text fallback): its rows differ
	// from the plain wrapping of the same body.
	if len(rows) == len(want) {
		same := true
		for i := range rows {
			if rows[i] != want[i] {
				same = false
				break
			}
		}
		if same {
			t.Fatal("a Done Markdown block rendered as plain text; Markdown was never applied")
		}
	}
	if probe.markdownRenders != 0 {
		t.Fatalf("the Done block re-rendered %d segments; the build renders each segment once", probe.markdownRenders)
	}

	// Negative control: a second render of the same block re-renders nothing and
	// the source is reused.
	rows2 := src.Rows(m.theme, width, 0, src.TotalRows())
	if len(rows2) != len(rows) {
		t.Fatalf("second render rows = %d, want %d", len(rows2), len(rows))
	}
	for i := range rows {
		if rows2[i] != rows[i] {
			t.Fatalf("second render row %d = %q, want %q", i, rows2[i], rows[i])
		}
	}
	if probe.markdownRenders != 0 {
		t.Fatalf("a second render re-rendered Markdown %d times, want 0", probe.markdownRenders)
	}
	if again := m.viewBlockSource(v, 1, width, false); again != src {
		t.Fatal("an unchanged Done block was re-derived on a second render")
	}
	// A changed rev is what forces a new source.
	if bumped := textBlock(1, 3, body+"\n追加一行。\n"); true {
		v.store.Set(bumped)
		if next := m.viewBlockSource(v, 1, width, false); next == src {
			t.Fatal("a new block rev reused the cached row source")
		}
	}
}

// TestInspectorRendererRowCounts pins the two renderers' row arithmetic: the
// fullscreen viewer paints exactly height rows at every height class with a
// header (and a footer from height 3), the preview drawer paints exactly
// layout.previewRows(), and the viewer's window never exceeds 3*viewport+2 rows.
func TestInspectorRendererRowCounts(t *testing.T) {
	m, _, _ := inspectorModel(t, inspectorLinesScript(20), "job-1")
	m = previewReady(t, m, "job-1")

	layout := m.bottomChromeLayout()
	if !layout.previewShown {
		t.Fatalf("fixture preview not shown: %+v", layout)
	}
	preview := m.renderSubagentPreview(m.width, layout)
	if got := len(strings.Split(preview, "\n")); got != layout.previewRows() {
		t.Fatalf("preview rows = %d, want layout.previewRows() = %d", got, layout.previewRows())
	}
	flat := stripANSI(preview)
	if !strings.Contains(flat, "子 agent 1/1") {
		t.Fatalf("preview header missing: %q", flat)
	}
	if !strings.Contains(flat, "Esc 关闭") {
		t.Fatalf("preview hint missing: %q", flat)
	}

	m = enterViewerFromPreview(t, m, "job-1")
	for _, h := range []int{-1, 0, 1, 2, 3, 4, 5, 12, 24} {
		out := m.renderFullscreenInspector(80, h)
		if h <= 0 {
			if out != "" {
				t.Fatalf("height %d painted %q, want an empty frame", h, out)
			}
			continue
		}
		rows := strings.Split(out, "\n")
		if len(rows) != h {
			t.Fatalf("height %d painted %d rows, want %d", h, len(rows), h)
		}
		if head := stripANSI(rows[0]); !strings.Contains(head, "子 agent 1/1") {
			t.Fatalf("height %d header = %q, want the inspector header", h, head)
		}
		if h >= 3 {
			if foot := stripANSI(rows[h-1]); !strings.Contains(foot, "Esc 退出") {
				t.Fatalf("height %d footer = %q, want the key legend", h, foot)
			}
		}
	}

	// The window stays bounded by 3*viewport+2 rows after every scroll action.
	_ = viewerFrame(m)
	viewport := m.inspectorViewportHeight()
	maxRows := 3*viewport + 2
	for _, action := range []string{"up", "pgup", "home", "down", "pgdown", "end", "wheelUp", "wheelDown"} {
		m.inspectorScroll(action)
		rows := viewerFrame(m)
		if len(rows) != m.height {
			t.Fatalf("%s: frame rows = %d, want %d", action, len(rows), m.height)
		}
		if got := len(m.inspector.window.rows); got > maxRows {
			t.Fatalf("%s: window rows = %d, want <= 3*viewport+2 = %d", action, got, maxRows)
		}
	}
}

// fullInspectorRows is the flat reference rendering of the whole transcript: the
// same walk renderRowRange performs for a complete window.
func fullInspectorRows(t *testing.T, m Model, width int) []string {
	t.Helper()
	v := m.targetView()
	if v == nil || v.store == nil {
		t.Fatal("no committed view")
	}
	m.buildViewIndex(v, width, false)
	for _, seq := range v.order {
		if !v.counted[seq] {
			t.Fatalf("block %d is not indexed; the reference needs every block counted", seq)
		}
	}
	return renderRowRange(m.blockRowSources(v, width), &v.rows, m.theme, width, 0, v.rows.total())
}

// TestInspectorLargeBlockScrollingMatchesFullRender scrolls a multi-KiB block to
// the end, the start and a spread of offsets: every painted body row must equal
// the corresponding slice of the full render, and a jump must touch only the
// segments the window intersects.
func TestInspectorLargeBlockScrollingMatchesFullRender(t *testing.T) {
	rsChunkBytes(t, 1024)
	// 12 KB of short lines: more rows than maxCachedBlockRows, so the source is
	// the segmented class with a dozen segments.
	blk := textBlock(1, 1, strings.Repeat("ab\n", 4000))
	blk.Done = false
	m, _, msgs := indexFixture(t, blk)
	if len(msgs) != 1 {
		t.Fatalf("index batches = %d, want 1", len(msgs))
	}
	m = apply(t, m, msgs[0])
	v := m.targetView()
	width := m.contentWidth()
	full := fullInspectorRows(t, m, width)
	total := v.rows.total()
	if len(full) != total {
		t.Fatalf("reference render = %d rows, want the index total %d", len(full), total)
	}
	viewport := m.inspectorViewportHeight()
	if total <= 2*viewport {
		t.Fatalf("fixture total rows = %d, want more than twice the %d-row viewport", total, viewport)
	}

	body := func(m Model) []string {
		rows := viewerFrame(m)
		if len(rows) < viewport+2 {
			t.Fatalf("frame has %d rows, want header+body+footer", len(rows))
		}
		return rows[1 : 1+viewport]
	}
	compare := func(m Model, offset int, what string) {
		t.Helper()
		got := body(m)
		for i, row := range got {
			idx := offset + i
			if idx >= len(full) {
				if row != "" {
					t.Fatalf("%s: row %d past the end = %q, want a blank pad", what, idx, row)
				}
				continue
			}
			if row != full[idx] {
				t.Fatalf("%s: row %d = %q, want %q", what, idx, row, full[idx])
			}
		}
	}

	// Attach the probe after the reference render so only the scrolls count.
	src := v.sources[1]
	if src == nil {
		t.Fatal("fixture lost the block row source")
	}
	chunked, ok := src.(*chunkedTextRows)
	if !ok {
		t.Fatalf("large block source = %T, want the segmented class", src)
	}
	if chunked.idx.chunks < 4 {
		t.Fatalf("large block has %d segments, want several to prove partial rendering", chunked.idx.chunks)
	}
	probe := &rowSourceProbe{}
	setRowSourceProbe(src, probe)

	jump := func(offset int, what string) {
		t.Helper()
		w := m.inspectorWindow()
		// Follow mode is owned by the inspector, so a jump pauses it there.
		m.inspector.follow = false
		w.follow = false
		w.offset = offset
		probe.segmentRenders = 0
		probe.segmentAccesses = nil
		compare(m, w.offset, what)
		if len(m.inspector.window.rows) > 3*viewport+2 {
			t.Fatalf("%s: window rows = %d, want <= %d", what, len(m.inspector.window.rows), 3*viewport+2)
		}
		if probe.segmentRenders == 0 {
			t.Fatalf("%s: the window rendered no segment", what)
		}
		if probe.segmentRenders >= chunked.idx.chunks {
			t.Fatalf("%s: rendered %d of %d segments; a window must only touch what it intersects",
				what, probe.segmentRenders, chunked.idx.chunks)
		}
	}

	jump(0, "home")
	jump(total-viewport, "end")
	for _, offset := range []int{1, 51, 500, 1234, 2000, 3000, total - viewport - 7, total - 1} {
		jump(offset, fmt.Sprintf("offset %d", offset))
	}

	// The scroll keys land on the same rows as the reference.
	m.inspectorScroll("home")
	compare(m, 0, "home key")
	m.inspectorScroll("end")
	compare(m, total-viewport, "end key")
}

// TestInspectorTabCycleNineTargetsKeepsPinBudget walks the full pin budget: nine
// live targets cycled with Tab under one watch identity, each switch moving the
// pin atomically (Pin=true, PinSeq+1), and a server that answers Pinned=false
// showing the unpinned note in the header.
func TestInspectorTabCycleNineTargetsKeepsPinBudget(t *testing.T) {
	ids := make([]string, 0, 9)
	for i := 1; i <= 9; i++ {
		ids = append(ids, fmt.Sprintf("job-%d", i))
	}
	script := func(ctx context.Context, _ int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		return fullSnap(c.targetID, 1, 1, textBlock(1, 1, "text "+c.targetID)), nil
	}
	m, host, _ := inspectorModel(t, script, ids...)
	m = enterInspectorViewer(t, m, "job-1")
	watch := m.inspector.watchID
	if watch == "" {
		t.Fatal("no watch identity")
	}
	pin := m.inspector.pinSeq
	if len(host.pinCalls()) == 0 {
		t.Fatal("the opening fetch did not request a pin")
	}
	if len(host.callsCopy()) > 0 {
		for _, c := range host.callsCopy() {
			if c.q.WatchID != watch {
				t.Fatalf("request %s:%s carried watch %q, want %q", c.sessionID, c.targetID, c.q.WatchID, watch)
			}
		}
	}

	for step := 0; step < len(ids); step++ {
		wantID := ids[(step+1)%len(ids)]
		model, cmd, handled := m.handleInspectorFullscreenKey(keyPress("tab"))
		if !handled {
			t.Fatalf("step %d: Tab was not handled in fullscreen", step)
		}
		m = model.(Model)
		if m.inspector.targetID != wantID {
			t.Fatalf("step %d: Tab target = %q, want %q", step, m.inspector.targetID, wantID)
		}
		if m.inspector.mode != inspectorFullscreen {
			t.Fatalf("step %d: Tab left fullscreen: mode=%v", step, m.inspector.mode)
		}
		if m.inspector.watchID != watch {
			t.Fatalf("step %d: Tab changed the watch identity: %q -> %q", step, watch, m.inspector.watchID)
		}
		pin++
		if m.inspector.pinSeq != pin {
			t.Fatalf("step %d: pinSeq = %d, want %d", step, m.inspector.pinSeq, pin)
		}
		msg := transcriptMsgFromCmd(t, cmd)
		call := host.lastCall()
		if call.targetID != wantID {
			t.Fatalf("step %d: request target = %q, want %q", step, call.targetID, wantID)
		}
		if !call.q.Pin || call.q.Release {
			t.Fatalf("step %d: switch %s requested pin=%v release=%v, want pin=true", step, wantID, call.q.Pin, call.q.Release)
		}
		if call.q.WatchID != watch || call.q.PinSeq != pin {
			t.Fatalf("step %d: switch request watch=%q pinSeq=%d, want %q/%d", step, call.q.WatchID, call.q.PinSeq, watch, pin)
		}
		m, _ = transcriptStep(t, m, msg)
		if v := m.targetView(); v == nil || !v.ready {
			t.Fatalf("step %d: target %q never committed a view", step, wantID)
		}
	}
	// Nine switches over nine targets: every request still asked for its own pin
	// under the one watch identity.
	pins := host.pinCalls()
	if len(pins) < 10 {
		t.Fatalf("pin requests = %d, want the opening fetch plus nine switches", len(pins))
	}
	for i, c := range host.callsCopy() {
		if c.q.Release {
			continue
		}
		if !c.q.Pin {
			t.Fatalf("request %d (%s) did not ask for a pin", i, c.targetID)
		}
		if c.q.WatchID != watch {
			t.Fatalf("request %d (%s) used watch %q, want the one identity %q", i, c.targetID, c.q.WatchID, watch)
		}
	}

	// A server that answers Pinned=false is reported in the header.
	host.setScript(func(ctx context.Context, _ int, c *inspectorCall) (agentcore.SubAgentTranscriptSnapshot, error) {
		if c.q.Release {
			return agentcore.SubAgentTranscriptSnapshot{}, nil
		}
		s := fullSnap(c.targetID, 2, 2, textBlock(1, 2, "unpinned"))
		s.Pinned = false
		return s, nil
	})
	model, cmd, handled := m.handleInspectorFullscreenKey(keyPress("tab"))
	if !handled {
		t.Fatal("Tab was not handled while switching to the unpinned target")
	}
	m = model.(Model)
	m, _ = transcriptStep(t, m, transcriptMsgFromCmd(t, cmd))
	if m.inspector.pinned {
		t.Fatal("a Pinned=false answer still reads as pinned")
	}
	header := stripANSI(m.inspectorHeaderLine(200))
	if !strings.Contains(header, "未固定") {
		t.Fatalf("header %q lacks the unpinned note", header)
	}
	if frame := stripANSI(m.renderFullscreenInspector(80, 20)); !strings.Contains(frame, "未固定") {
		t.Fatalf("fullscreen frame lacks the unpinned note:\n%s", frame)
	}
}
