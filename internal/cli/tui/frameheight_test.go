package tui

// This file implements the regression tests for shell frame height on tiny
// terminals (soak follow-up). The soak's random action stream found two ways
// the painted shell could exceed the terminal height: a zero-height transcript
// still emitted a separator newline, and the status-bar drawer's capacity did
// not account for the composer rows, so a drawer opened on a short screen
// pushed the status bar off the last row. Both are pinned here.
//
// Counting the rows of View() is not enough to pin either one: clipFrameToHeight
// top-trims an over-tall assembly, so "the frame is exactly N rows" also holds
// for a broken layout. The assertions therefore also go through
// frameAssemblyRows/frameOverflow (frameassembly_test.go), which re-add the
// rows each component renders and say whether the pre-clip assembly fits.

import (
	"fmt"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
)

// TestFrameHeightTinyTerminalDrawer asserts that opening any drawer on a short
// terminal keeps the shell at exactly the terminal height with the status bar on
// the last row, and that the drawer itself fits above the composer.
func TestFrameHeightTinyTerminalDrawer(t *testing.T) {
	for _, height := range []int{8, 10, 12, 15} {
		m := statusPanelTestModel(t, "openai/gpt-4o")
		m = apply(t, m, tea.WindowSizeMsg{Width: 87, Height: height})

		for _, sec := range []statusSection{
			sectionModel, sectionThinking, sectionSkills, sectionMCP, sectionFiles, sectionContext,
		} {
			m.statusPanel.section = sec
			m.relayout()

			// Whatever the drawer renders has to fit the rows relayout freed for
			// it: when the transcript kept a row, the assembly must not need the
			// last-resort clip (which would hide the overrun behind a top trim).
			if frameReservesTranscript(&m) {
				if overflow := frameOverflow(&m); overflow != 0 {
					_, parts := frameAssemblyRows(&m)
					t.Errorf("height %d section %v: assembly overflows by %d rows: %s", height, sec, overflow, strings.Join(parts, " "))
				}
			}
			rows := screenRows(m)
			if len(rows) != height {
				t.Errorf("height %d section %v: frame has %d rows, want %d", height, sec, len(rows), height)
				continue
			}
			if !strings.Contains(rows[height-1], "pigo") {
				t.Errorf("height %d section %v: status bar is not the last row: %q", height, sec, rows[height-1])
			}
			if got, want := m.statusPanelCapacity(), height-1-m.input.Height()-1; got > want && want >= 1 {
				t.Errorf("height %d section %v: drawer capacity %d exceeds room %d above the composer", height, sec, got, want)
			}
		}
	}
}

// TestFrameHeightZeroTranscriptNoExtraRow pins the separator rule: when relayout
// gives the transcript zero rows, the viewport contributes zero rows, not one
// blank row that pushes the shell past the terminal.
func TestFrameHeightZeroTranscriptNoExtraRow(t *testing.T) {
	m := statusPanelTestModel(t, "openai/gpt-4o")
	m = apply(t, m, tea.WindowSizeMsg{Width: 80, Height: 8})
	// A queue preview plus the composer's three rows leaves no room for the
	// transcript on an eight-row screen: 1 (bar) + 3 (composer) + 4 (queue) = 8.
	m.queueItems = []agenthost.QueuedPrompt{
		{ID: 1, Text: "first"}, {ID: 2, Text: "second"}, {ID: 3, Text: "third"},
	}
	m.relayout()
	if m.transcript.viewportHeight() != 0 {
		t.Fatalf("fixture is stale: transcript still has %d rows, the separator rule needs 0", m.transcript.viewportHeight())
	}
	// The chrome alone fills the screen, so the assembly must fit exactly: one
	// extra row here is the separator bug, and clipFrameToHeight would hide it.
	if overflow := frameOverflow(&m); overflow != 0 {
		_, parts := frameAssemblyRows(&m)
		t.Fatalf("assembly overflows the terminal by %d rows with a zero-height transcript: %s", overflow, strings.Join(parts, " "))
	}
	rows := screenRows(m)
	if len(rows) != m.height {
		t.Fatalf("frame has %d rows, want %d: %q", len(rows), m.height, rows)
	}
	if !strings.Contains(rows[m.height-1], "pigo") {
		t.Errorf("status bar is not the last row: %q", rows[m.height-1])
	}
	// Nothing was trimmed from the top: the queue preview, the first chrome
	// element, owns row 0. A leading blank row would be the separator.
	if !strings.Contains(rows[0], "Queued messages") {
		t.Errorf("row 0 = %q, want the queue preview (a blank row means a separator was emitted)", rows[0])
	}
}

// TestFrameHeightClipsOverloadedChrome pins the last-resort clip: when the
// fixed chrome alone is taller than the terminal (composer + queue + a 12-row
// overlay on a 12-row screen), the frame is trimmed from the top so the bar
// stays pinned to the bottom.
func TestFrameHeightClipsOverloadedChrome(t *testing.T) {
	m := statusPanelTestModel(t, "openai/gpt-4o")
	m = apply(t, m, tea.WindowSizeMsg{Width: 87, Height: 12})
	m.queueItems = []agenthost.QueuedPrompt{
		{ID: 1, Text: "first"}, {ID: 2, Text: "second"}, {ID: 3, Text: "third"},
	}
	m.modelPicker.open([]agenthost.ModelChoice{{ID: "a"}, {ID: "b"}, {ID: "c"}, {ID: "d"}}, "a")
	m.relayout()

	// The fixture really is over-tall: the clip is what keeps the frame at 12
	// rows, which is why the soak's row count alone cannot see an overflow.
	if overflow := frameOverflow(&m); overflow == 0 {
		_, parts := frameAssemblyRows(&m)
		t.Fatalf("fixture no longer overflows the terminal: %s", strings.Join(parts, " "))
	}
	rows := screenRows(m)
	if len(rows) != 12 {
		t.Fatalf("frame has %d rows, want 12", len(rows))
	}
	if !strings.Contains(rows[11], "pigo") {
		t.Errorf("status bar is not the last row: %q", rows[11])
	}
	if !strings.Contains(rows[10], "────") {
		t.Errorf("composer's bottom rule should sit directly above the bar: %q", rows[10])
	}
}

// TestClipFrameToHeight pins the helper's exact behaviour: no-op when the frame
// fits, and top-trim to the requested row count when it does not.
func TestFrameHeightSubagentStatusMatrix(t *testing.T) {
	for _, fullscreen := range []bool{false, true} {
		for _, count := range []int{1, 7} {
			for height := 0; height <= 15; height++ {
				name := fmt.Sprintf("fullscreen=%v/agents=%d/height=%d", fullscreen, count, height)
				t.Run(name, func(t *testing.T) {
					m := statusTestModel(t, 80, height, count)
					if fullscreen {
						m.input.SetFullscreen(true, m.fullscreenRows(m.bottomChrome(0)))
						m.relayout()
					}
					layout := m.bottomChromeLayout()
					assembly, parts := frameAssemblyRows(&m)
					if got := strings.Join(parts, " "); strings.Contains(got, "reserved=painted-violation") {
						t.Fatalf("reserved != painted: %s", got)
					}
					// Explicit classification (spec 8.1 / 12.1): the composer alone
					// can exceed the terminal (inline: composer taller than height;
					// fullscreen: fullscreenMinRows floor). Those overflow the frame and
					// are handled by clipFrameToHeight; only the fitting classes assert
					// overflow == 0.
					otherFixed := m.input.Height() + m.bottomChromeFixedRows()
					overloadedInline := !fullscreen && otherFixed+layout.barRows() > height
					tinyFullscreen := fullscreen && height < layout.totalRows()+fullscreenMinRows
					if !overloadedInline && !tinyFullscreen && assembly > height {
						t.Fatalf("assembly=%d height=%d chrome=%+v parts=%s", assembly, height, layout, strings.Join(parts, " "))
					}
					if tinyFullscreen && assembly < height {
						t.Fatalf("tiny fullscreen classification disappeared: assembly=%d height=%d chrome=%+v", assembly, height, layout)
					}
					rows := screenRows(m)
					if height > 0 && len(rows) != height {
						t.Fatalf("painted rows=%d want=%d", len(rows), height)
					}
					if layout.statusRows > 0 && height > 0 {
						if id, ok := m.subagentStatusRowAt(height - 2 - layout.overflowRow); !ok || id == "" {
							t.Fatalf("last visible status row not clickable at clipped bottom: id=%q ok=%v layout=%+v", id, ok, layout)
						}
					}
				})
			}
		}
	}
}

func TestFrameHeightSubagentPreviewQueueAndPendingOverlay(t *testing.T) {
	for _, fullscreen := range []bool{false, true} {
		m := statusTestModel(t, 80, 15, 7)
		m.queueItems = []agenthost.QueuedPrompt{{ID: 1, Text: "first"}, {ID: 2, Text: "second"}}
		m.openSubagentPreview("job-7")
		m.ask = newAskPrompt([]agentcore.AskQuestion{{Question: "Continue?", Options: []string{"yes", "no"}}}, nil)
		m.reconcileComposerFullscreen()
		m.relayout()
		if fullscreen {
			// reconciliation must force the draft back inline under a blocking layer
			m.input.SetFullscreen(false, 0)
		}
		layout := m.bottomChromeLayout()
		if !layout.previewShown && !layout.previewHidden {
			t.Fatal("preview state vanished rather than being shown or explicitly hidden")
		}
		if _, parts := frameAssemblyRows(&m); strings.Contains(strings.Join(parts, " "), "reserved=painted-violation") {
			t.Fatalf("pending overlay left bottom reservation unpainted: %s", strings.Join(parts, " "))
		}
		if got := len(screenRows(m)); got != 15 {
			t.Fatalf("pending overlay frame rows=%d want 15", got)
		}
	}
}

func TestFrameHeightBlockingOverlayExitsFullscreenAndPaintsBottom(t *testing.T) {
	m := statusTestModel(t, 80, 12, 7)
	m.input.SetValue("draft survives")
	m.input.SetFullscreen(true, m.fullscreenRows(m.bottomChrome(0)))
	m.openSubagentPreview("job-7")
	m.relayout()
	m.ask = newAskPrompt([]agentcore.AskQuestion{{Question: "Continue?", Options: []string{"yes", "no"}}}, nil)
	m.reconcileComposerFullscreen()
	if m.input.Fullscreen() || m.input.Value() != "draft survives" {
		t.Fatalf("fullscreen reconciliation lost mode/draft: fullscreen=%v value=%q", m.input.Fullscreen(), m.input.Value())
	}
	if _, parts := frameAssemblyRows(&m); strings.Contains(strings.Join(parts, " "), "reserved=painted-violation") {
		t.Fatalf("blocking overlay bottom reservation mismatch: %s", strings.Join(parts, " "))
	}
	if got := len(screenRows(m)); got != 12 {
		t.Fatalf("frame rows=%d want 12", got)
	}
}

func TestClipFrameToHeight(t *testing.T) {
	if got := clipFrameToHeight("a\nb\nc", 5); got != "a\nb\nc" {
		t.Errorf("fitting frame changed: %q", got)
	}
	if got := clipFrameToHeight("a\nb\nc", 0); got != "a\nb\nc" {
		t.Errorf("height 0 should disable clipping: %q", got)
	}
	if got := clipFrameToHeight("a\nb\nc", 3); got != "a\nb\nc" {
		t.Errorf("exact fit changed: %q", got)
	}
	if got := clipFrameToHeight("a\nb\nc\nd", 2); got != "c\nd" {
		t.Errorf("clip = %q, want tail rows c and d", got)
	}
}

// TestFrameHeightDuringRunAndCompaction asserts the shell stays exactly the
// terminal height while the spinner or the between-attempts status line shares
// the row above the composer, on a short screen with a drawer open.
func TestFrameHeightDuringRunAndCompaction(t *testing.T) {
	states := []struct {
		name string
		prep func(*Model)
	}{
		{"running", func(m *Model) {
			m.running = true
			m.spinner.begin(time.Now(), "")
		}},
		{"compacting", func(m *Model) { m.compacting = compactState{active: true, attempt: 2, lastErr: "boom"} }},
		{"ask", func(m *Model) {
			m.ask = newAskPrompt([]agentcore.AskQuestion{{Question: "Deploy?", Options: []string{"yes", "no"}}}, nil)
		}},
	}
	for _, st := range states {
		for _, height := range []int{12, 15, 20} {
			m := statusPanelTestModel(t, "openai/gpt-4o")
			m = apply(t, m, tea.WindowSizeMsg{Width: 80, Height: height})
			st.prep(&m)
			m.statusPanel.section = sectionContext
			m.relayout()

			rows := screenRows(m)
			if len(rows) != height {
				t.Errorf("%s height %d: frame has %d rows, want %d", st.name, height, len(rows), height)
				continue
			}
			if !strings.Contains(rows[height-1], "pigo") {
				t.Errorf("%s height %d: status bar is not the last row: %q", st.name, height, rows[height-1])
			}
		}
	}
}

// TestFrameHeightZeroTranscriptSeparatorNotTrimmed pins the separator rule in a
// state where the last-resort clip cannot hide it: the transcript holds zero
// rows while the fixed chrome is one row shorter than the screen, so a stray
// separator row would land inside the frame instead of being trimmed off the
// top. relayout only produces a zero-height transcript when the chrome already
// fills the screen (see the test above), which is exactly why clipFrameToHeight
// used to mask this.
func TestFrameHeightZeroTranscriptSeparatorNotTrimmed(t *testing.T) {
	m := statusPanelTestModel(t, "openai/gpt-4o")
	m = apply(t, m, tea.WindowSizeMsg{Width: 80, Height: 9})
	m.queueItems = []agenthost.QueuedPrompt{
		{ID: 1, Text: "first"}, {ID: 2, Text: "second"}, {ID: 3, Text: "third"},
	}
	m.relayout()
	// Zero the transcript the way relayout does on a screen too short for the
	// chrome, keeping one row of slack so nothing gets clipped.
	m.transcript.setSize(m.width, 0)
	if m.transcript.viewportHeight() != 0 {
		t.Fatalf("transcript viewport = %d rows, want 0", m.transcript.viewportHeight())
	}
	if overflow := frameOverflow(&m); overflow != 0 {
		_, parts := frameAssemblyRows(&m)
		t.Fatalf("assembly overflows by %d rows: %s", overflow, strings.Join(parts, " "))
	}
	rows := screenRows(m)
	if len(rows) != 8 {
		t.Fatalf("frame has %d rows, want 8 (bar + composer + queue, no separator): %q", len(rows), rows)
	}
	if strings.TrimSpace(rows[0]) == "" {
		t.Fatalf("row 0 is blank: a zero-height transcript emitted a separator row: %q", rows)
	}
	if !strings.Contains(rows[0], "Queued messages") {
		t.Errorf("row 0 = %q, want the queue preview", rows[0])
	}
}
