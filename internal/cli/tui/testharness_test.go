package tui

// This file implements the unified TUI test harness: one place for building a
// Model over a real or fake host, driving keys, slash commands and tea.Cmd
// outcomes, reading the painted frame, and asserting the layout and transcript
// invariants the TUI tests share. The older per-file helpers remain as thin
// wrappers (or were moved here) so existing tests stay readable while new tests
// build on testHarness.
//
// The harness is deliberately test-only: it never imports production seams that
// the TUI itself is forbidden to import (layers_test.go gates production code),
// and every constructor keeps PIGO_HOME hermetic through newModel.

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

// ansiRE strips SGR escape sequences so tests can inspect the raw text the
// transcript stored, independent of the theme's coloring.
var ansiRE = regexp.MustCompile("\x1b\\[[0-9;]*m")

// stripANSI removes the theme's SGR sequences from s.
func stripANSI(s string) string { return ansiRE.ReplaceAllString(s, "") }

// testHarness binds a Model to a testing.TB and offers the shared operations a
// TUI test needs: sizing, key/typing input, slash commands, command pumping,
// frame/transcript reads and common assertions.
type testHarness struct {
	t    testing.TB
	m    Model
	fake *fakeHost
}

// newTestHarness builds a Model over a real host assembled from o, in a private
// PIGO_HOME (through newModel), wrapped in the harness.
func newTestHarness(tb testing.TB, o testOptions) *testHarness {
	tb.Helper()
	return &testHarness{t: tb, m: newModel(tb, o)}
}

// newBareTestHarness builds the pure-rendering model with no host at all.
func newBareTestHarness(tb testing.TB, o Options) *testHarness {
	tb.Helper()
	return &testHarness{t: tb, m: newBareModel(o)}
}

// newTestHarnessForModel wraps an already-built model, e.g. one resumed from a
// store or constructed around a scripted fakeHost.
func newTestHarnessForModel(tb testing.TB, m Model) *testHarness {
	tb.Helper()
	return &testHarness{t: tb, m: m}
}

// newTestHarnessWithFakeHost builds a bare model bound to host, strips the
// startup splash and optionally sizes it when width/height are positive.
func newTestHarnessWithFakeHost(tb testing.TB, host *fakeHost, width, height int) *testHarness {
	tb.Helper()
	tb.Setenv("PIGO_HOME", tb.TempDir())
	m := NewModel(Options{}, host, nil, nil)
	stripBanner(&m)
	h := &testHarness{t: tb, m: m, fake: host}
	if width > 0 && height > 0 {
		h.resize(width, height)
	}
	return h
}

// stripBanner removes the startup splash block from m, which is a fixed 13-row
// block that would otherwise shift every row a click test counts on.
func stripBanner(m *Model) {
	kept := m.transcript.blocks[:0]
	for _, b := range m.transcript.blocks {
		if b.role != roleBanner {
			kept = append(kept, b)
		}
	}
	m.transcript.blocks = kept
}

// model returns the current Model.
func (h *testHarness) model() Model { return h.m }

// host returns the fakeHost bound to the harness, if any.
func (h *testHarness) host() *fakeHost { return h.fake }

// withFakeHost swaps the model's host to host and records it on the harness.
func (h *testHarness) withFakeHost(host *fakeHost) *testHarness {
	h.m.h = host
	h.fake = host
	return h
}

// resize sends a WindowSizeMsg and returns the harness for chaining.
func (h *testHarness) resize(width, height int) *testHarness {
	h.t.Helper()
	h.update(tea.WindowSizeMsg{Width: width, Height: height})
	return h
}

// update runs one Update tick and returns the concrete Model plus its command.
func (h *testHarness) update(msg tea.Msg) (Model, tea.Cmd) {
	h.t.Helper()
	var cmd tea.Cmd
	h.m, cmd = updateModel(h.t, h.m, msg)
	return h.m, cmd
}

// apply runs one Update tick for its model side effect and returns the harness.
func (h *testHarness) apply(msg tea.Msg) *testHarness {
	h.t.Helper()
	h.m = apply(h.t, h.m, msg)
	return h
}

// key sends one KeyPressMsg.
func (h *testHarness) key(msg tea.KeyPressMsg) *testHarness {
	h.t.Helper()
	h.apply(msg)
	return h
}

// keyName sends a named key press understood by keyPress (e.g. "ctrl+c",
// "enter", "esc", "up").
func (h *testHarness) keyName(name string) *testHarness {
	h.t.Helper()
	h.apply(keyPress(name))
	return h
}

// enter sends the enter key.
func (h *testHarness) enter() *testHarness {
	return h.key(tea.KeyPressMsg{Code: tea.KeyEnter})
}

// typeText feeds one key press per rune into the model, the way a user types.
func (h *testHarness) typeText(text string) *testHarness {
	h.t.Helper()
	h.m = typeText(h.t, h.m, text)
	return h
}

// runSlash invokes a slash line and drains its asynchronous outcome.
func (h *testHarness) runSlash(line string) *testHarness {
	h.t.Helper()
	h.m = runSlashNow(h.t, h.m, line)
	return h
}

// command types a slash command into the composer and presses Enter, pumping
// any asynchronous outcome.
func (h *testHarness) command(line string) *testHarness {
	h.t.Helper()
	h.m = typeCommand(h.t, h.m, line)
	return h
}

// pump evaluates cmd and folds its first non-timer result into the model.
func (h *testHarness) pump(cmd tea.Cmd) *testHarness {
	h.t.Helper()
	h.m = pumpSlash(h.t, h.m, cmd)
	return h
}

// screen returns the painted frame rows with SGR sequences stripped.
func (h *testHarness) screen() []string { return screenRows(h.m) }

// screenText returns the painted frame as one SGR-stripped string.
func (h *testHarness) screenText() string { return screenTextOf(h.m) }

// transcript returns the transcript blocks joined as one string.
func (h *testHarness) transcript() string { return transcriptText(h.m.transcript) }

// rowOf returns the shell row holding needle, or -1.
func (h *testHarness) rowOf(needle string) int { return screenRowOf(h.m, needle) }

// menuNames returns the "/name" of every candidate currently in the slash popup.
func (h *testHarness) menuNames() []string { return menuNames(h.m) }

// screenContains reports whether the painted frame contains want.
func (h *testHarness) screenContains(want string) bool {
	return strings.Contains(h.screenText(), want)
}

// requireScreenContains fails unless every want appears in the painted frame.
func (h *testHarness) requireScreenContains(wants ...string) *testHarness {
	h.t.Helper()
	content := h.screenText()
	for _, want := range wants {
		if !strings.Contains(content, want) {
			h.t.Fatalf("painted frame is missing %q:\n%s", want, content)
		}
	}
	return h
}

// requireScreenNotContains fails if any unwanted text appears in the frame.
func (h *testHarness) requireScreenNotContains(unwanted ...string) *testHarness {
	h.t.Helper()
	content := h.screenText()
	for _, u := range unwanted {
		if strings.Contains(content, u) {
			h.t.Fatalf("painted frame unexpectedly contains %q:\n%s", u, content)
		}
	}
	return h
}

// requireTranscriptContains fails unless every want appears in the transcript.
func (h *testHarness) requireTranscriptContains(wants ...string) *testHarness {
	h.t.Helper()
	text := h.transcript()
	for _, want := range wants {
		if !strings.Contains(text, want) {
			h.t.Fatalf("transcript is missing %q:\n%s", want, text)
		}
	}
	return h
}

// requireTranscriptNotContains fails if any unwanted text appears in the
// transcript.
func (h *testHarness) requireTranscriptNotContains(unwanted ...string) *testHarness {
	h.t.Helper()
	text := h.transcript()
	for _, u := range unwanted {
		if strings.Contains(text, u) {
			h.t.Fatalf("transcript unexpectedly contains %q:\n%s", u, text)
		}
	}
	return h
}

// requireScreenHeight fails unless the frame has exactly want rows.
func (h *testHarness) requireScreenHeight(want int) *testHarness {
	h.t.Helper()
	rows := h.screen()
	if len(rows) != want {
		h.t.Fatalf("frame has %d rows, want %d:\n%s", len(rows), want, strings.Join(rows, "\n"))
	}
	return h
}

// requireNoOverflow fails if the pre-clip assembly is taller than the terminal.
func (h *testHarness) requireNoOverflow() *testHarness {
	h.t.Helper()
	if overflow := frameOverflow(&h.m); overflow != 0 {
		_, parts := frameAssemblyRows(&h.m)
		h.t.Fatalf("assembly overflows the terminal by %d rows (w=%d h=%d): %s",
			overflow, h.m.width, h.m.height, strings.Join(parts, " "))
	}
	return h
}

// requireFrameFits asserts the frame is exactly the terminal height, nothing was
// clipped from the pre-clip assembly when the layout reserved transcript rows,
// and the status bar is pinned to the last row.
func (h *testHarness) requireFrameFits() *testHarness {
	h.t.Helper()
	if h.m.width <= 0 || h.m.height <= 0 {
		h.t.Fatalf("frame is unsized: width=%d height=%d", h.m.width, h.m.height)
	}
	h.requireScreenHeight(h.m.height)
	if frameReservesTranscript(&h.m) {
		h.requireNoOverflow()
	}
	rows := h.screen()
	if len(rows) == 0 {
		h.t.Fatal("frame has no rows at all")
	}
	if !strings.Contains(rows[len(rows)-1], "pigo") {
		h.t.Fatalf("status bar is not the last row: %q", rows[len(rows)-1])
	}
	return h
}

// requireScreenRow fails unless needle appears on a painted row exactly at row.
func (h *testHarness) requireScreenRow(row int, needle string) *testHarness {
	h.t.Helper()
	rows := h.screen()
	if row < 0 || row >= len(rows) {
		h.t.Fatalf("row %d is outside the %d-row frame", row, len(rows))
	}
	if !strings.Contains(rows[row], needle) {
		h.t.Fatalf("row %d = %q, want it to contain %q", row, rows[row], needle)
	}
	return h
}

// updateModel runs one Update tick and returns the concrete Model plus its
// command, failing on an unexpected model type.
func updateModel(t testing.TB, m tea.Model, msg tea.Msg) (Model, tea.Cmd) {
	t.Helper()
	next, cmd := m.Update(msg)
	got, ok := next.(Model)
	if !ok {
		t.Fatalf("Update returned %T, want tui.Model", next)
	}
	return got, cmd
}

// apply runs one Update tick and returns the concrete Model, discarding the
// command. It keeps sequential assertions terse.
func apply(t testing.TB, m tea.Model, msg tea.Msg) Model {
	t.Helper()
	got, _ := updateModel(t, m, msg)
	return got
}

// typeText feeds one key press per rune into m, the way a user types.
func typeText(t testing.TB, m Model, text string) Model {
	t.Helper()
	for _, r := range text {
		m = apply(t, m, runeKey(r))
	}
	return m
}

// typeInto feeds each rune of s to m as a key press, returning the tea.Model so
// tests can keep chaining through the interface.
func typeInto(t testing.TB, m tea.Model, s string) tea.Model {
	t.Helper()
	for _, r := range s {
		next, _ := updateModel(t, m, runeKey(r))
		m = next
	}
	return m
}

// typeCommand feeds "/name" into m and presses Enter, mirroring how a user runs
// a slash command from the composer (the popup is open at Enter, so it routes
// through submitSlashSelected), then pumps any asynchronous outcome.
func typeCommand(t testing.TB, m Model, cmd string) Model {
	t.Helper()
	m = typeInto(t, m, cmd).(Model)
	got, c := updateModel(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	return pumpSlash(t, got, c)
}

// screenRows returns the painted frame rows with SGR sequences stripped.
func screenRows(m Model) []string {
	return strings.Split(stripANSI(m.View().Content), "\n")
}

// screenTextOf returns the painted frame as one SGR-stripped string.
func screenTextOf(m Model) string { return stripANSI(m.View().Content) }

// screenRowOf returns the shell row holding needle, or -1.
func screenRowOf(m Model, needle string) int {
	for i, line := range screenRows(m) {
		if strings.Contains(line, needle) {
			return i
		}
	}
	return -1
}

// hasText reports whether content contains want, ignoring the runs of spaces the
// review block and tables use to align columns.
func hasText(content, want string) bool {
	return strings.Contains(strings.Join(strings.Fields(content), " "), want)
}

// hasRow reports whether the rows hold want verbatim.
func hasRow(rows []string, want string) bool {
	for _, row := range rows {
		if row == want {
			return true
		}
	}
	return false
}

// containsAll reports whether hay holds every needle.
func containsAll(hay []string, needles ...string) bool {
	set := make(map[string]bool, len(hay))
	for _, h := range hay {
		set[h] = true
	}
	for _, n := range needles {
		if !set[n] {
			return false
		}
	}
	return true
}

// menuNames returns the "/name" of every candidate currently in the slash popup.
func menuNames(m Model) []string {
	out := make([]string, len(m.menu.filtered))
	for i, c := range m.menu.filtered {
		out[i] = "/" + c.Name
	}
	return out
}

// transcriptText joins the transcript's block texts for assertions.
func transcriptText(tr transcript) string {
	parts := make([]string, 0, len(tr.blocks))
	for _, block := range tr.blocks {
		parts = append(parts, block.text)
	}
	return strings.Join(parts, "\n")
}

// blockTexts extracts the raw text of every transcript block for assertions.
func blockTexts(t transcript) []string {
	out := make([]string, len(t.blocks))
	for i, b := range t.blocks {
		out[i] = b.text
	}
	return out
}

// runeKey builds a printable-character key press carrying r, mirroring what a
// terminal sends for a typed rune: Code is the rune and Text is its UTF-8
// encoding (textarea inserts from Text). This is how CJK / emoji reach the
// component.
func runeKey(r rune) tea.KeyPressMsg {
	return tea.KeyPressMsg{Code: r, Text: string(r)}
}

// typeKey is the older name for runeKey, kept so existing tests keep reading
// naturally.
func typeKey(r rune) tea.KeyPressMsg { return runeKey(r) }

// keyMsg is the input-component name for runeKey.
func keyMsg(r rune) tea.KeyPressMsg { return runeKey(r) }

// escMsg builds an Esc key press.
func escMsg() tea.KeyPressMsg { return tea.KeyPressMsg{Code: tea.KeyEscape} }

// ctrlKey builds a Ctrl+<letter> key press matching String()=="ctrl+<letter>".
func ctrlKey(r rune) tea.KeyPressMsg {
	return tea.KeyPressMsg{Code: r, Mod: tea.ModCtrl}
}

// keyPress builds a named key press for the keys the model tests send by name.
func keyPress(s string) tea.KeyPressMsg {
	switch s {
	case "ctrl+c":
		return ctrlKey('c')
	case "ctrl+d":
		return ctrlKey('d')
	case "ctrl+e":
		return ctrlKey('e')
	case "ctrl+j":
		return ctrlKey('j')
	case "ctrl+o":
		return ctrlKey('o')
	case "ctrl+y":
		return ctrlKey('y')
	case "super+c":
		return tea.KeyPressMsg{Code: 'c', Mod: tea.ModSuper}
	case "super+v":
		return tea.KeyPressMsg{Code: 'v', Mod: tea.ModSuper}
	case "enter":
		return tea.KeyPressMsg{Code: tea.KeyEnter}
	case "shift+enter":
		return tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModShift}
	case "alt+enter":
		return tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModAlt}
	case "esc":
		return tea.KeyPressMsg{Code: tea.KeyEscape}
	case "tab":
		return tea.KeyPressMsg{Code: tea.KeyTab}
	case "up":
		return tea.KeyPressMsg{Code: tea.KeyUp}
	case "down":
		return tea.KeyPressMsg{Code: tea.KeyDown}
	case "left":
		return tea.KeyPressMsg{Code: tea.KeyLeft}
	case "right":
		return tea.KeyPressMsg{Code: tea.KeyRight}
	case "backspace":
		return tea.KeyPressMsg{Code: tea.KeyBackspace}
	case "delete":
		return tea.KeyPressMsg{Code: tea.KeyDelete}
	case "pgup":
		return tea.KeyPressMsg{Code: tea.KeyPgUp}
	case "pgdown":
		return tea.KeyPressMsg{Code: tea.KeyPgDown}
	case "home":
		return tea.KeyPressMsg{Code: tea.KeyHome}
	case "end":
		return tea.KeyPressMsg{Code: tea.KeyEnd}
	default:
		return tea.KeyPressMsg{}
	}
}

// nextHostFrame pulls the next host frame out of cmd. A host-frame branch may
// return a tea.Batch (a git probe beside the re-armed reader), so one level of
// batching is followed; the other commands in such a batch are unrelated work
// and their messages are not part of the chain.
func nextHostFrame(cmd tea.Cmd) tea.Msg {
	if cmd == nil {
		return nil
	}
	msg := cmd()
	if _, ok := msg.(hostEventMsg); ok {
		return msg
	}
	batch, ok := msg.(tea.BatchMsg)
	if !ok {
		return nil
	}
	for _, sub := range batch {
		if sub == nil {
			continue
		}
		if m := sub(); m != nil {
			if _, ok := m.(hostEventMsg); ok {
				return m
			}
		}
	}
	return nil
}

// describeFrame is a small diagnostic helper for harness self-tests and future
// assertions: it prefixes each painted row with its index.
func describeFrame(m Model) string {
	rows := screenRows(m)
	var b strings.Builder
	for i, r := range rows {
		fmt.Fprintf(&b, "%2d| %s\n", i, r)
	}
	return b.String()
}
