package tui

// This file implements the self-tests for the unified TUI test harness
// (testharness_test.go): the constructors, drivers, frame readers and assertion
// helpers every TUI test builds on are exercised here once, so a broken helper
// fails with a clear harness message before it can muddy a feature test.

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agenthost"
)

// TestTestHarnessRealHost drives the harness against the real host fixture
// assembled from testOptions: sizing, screen assertions, typing, slash commands
// and the transcript readers all work through the harness alone.
func TestTestHarnessRealHost(t *testing.T) {
	h := newTestHarness(t, testOptions{Model: "test-model"})
	if h.host() != nil {
		t.Fatal("a real-host harness must not report a fake host")
	}
	h.resize(80, 24)
	m := h.model()
	if m.width != 80 || m.height != 24 {
		t.Fatalf("resize did not reach the model: %dx%d", m.width, m.height)
	}
	h.requireFrameFits().
		requireScreenHeight(24).
		requireScreenContains("pigo").
		requireScreenNotContains("definitely-not-on-screen")

	row := h.rowOf("pigo")
	if row != 23 {
		t.Fatalf("status bar row = %d, want the last row (23)", row)
	}
	h.requireScreenRow(row, "pigo")
	if !h.screenContains("pigo") {
		t.Fatal("screenContains missed the status bar")
	}

	h.typeText("hi")
	if got := h.model().input.Value(); got != "hi" {
		t.Fatalf("composer after typeText = %q, want %q", got, "hi")
	}
	h.enter() // empty menu, so this submits the draft to the host
	if got := h.model().input.Value(); got != "" {
		t.Fatalf("composer after enter = %q, want cleared", got)
	}

	// Slash commands reach the transcript through the same driver.
	h2 := newTestHarness(t, testOptions{})
	h2.command("/help")
	h2.requireTranscriptContains("/help", "/model").
		requireTranscriptNotContains("definitely-not-in-the-transcript")
}

// TestTestHarnessBareAndWrapped covers the two host-less constructors and the
// wrapper for an already-built model.
func TestTestHarnessBareAndWrapped(t *testing.T) {
	h := newBareTestHarness(t, Options{InitialInput: "draft"})
	if h.model().h != nil {
		t.Fatal("bare harness should have no host")
	}
	if got := h.model().input.Value(); got != "draft" {
		t.Fatalf("bare composer = %q, want the seeded draft", got)
	}
	h.resize(60, 12)
	h.requireFrameFits()

	m := apply(t, newBareModel(Options{}), tea.WindowSizeMsg{Width: 60, Height: 12})
	wrapped := newTestHarnessForModel(t, m)
	if wrapped.model().width != 60 || wrapped.model().height != 12 {
		t.Fatalf("wrapped model lost its size: %dx%d", wrapped.model().width, wrapped.model().height)
	}
	wrapped.requireScreenContains("pigo")
}

// TestTestHarnessFakeHostAndDrivers covers the fake-host constructor, host
// swapping, key helpers, menu projection and command pumping.
func TestTestHarnessFakeHostAndDrivers(t *testing.T) {
	host := &fakeHost{snapshot: agenthost.Snapshot{
		Operation:      agenthost.OpPrompt,
		Busy:           true,
		Running:        true,
		InputQueueable: true,
	}}
	h := newTestHarnessWithFakeHost(t, host, 100, 30)
	if h.host() != host || h.model().h != host {
		t.Fatal("fake-host harness did not bind the scripted host")
	}
	h.requireFrameFits()
	if got := h.rowOf("pigo"); got != 29 {
		t.Fatalf("status bar row = %d, want 29", got)
	}

	// withFakeHost swaps the host on an existing harness.
	other := &fakeHost{}
	h.withFakeHost(other)
	if h.host() != other || h.model().h != other {
		t.Fatal("withFakeHost did not swap the host")
	}

	// Typing through key() and typeText(), then Enter to submit.
	other.submitRes = agenthost.SubmitResult{State: agenthost.SubmitStarted}
	h.key(tea.KeyPressMsg{Code: 'a', Text: "a"})
	h.typeText("bc")
	if got := h.model().input.Value(); got != "abc" {
		t.Fatalf("composer = %q, want %q", got, "abc")
	}
	h.enter()
	if len(other.submitted) != 1 || other.submitted[0].Raw != "abc" {
		t.Fatalf("submitted = %+v, want the typed prompt", other.submitted)
	}

	// The slash menu projection is readable from the harness.
	menuHost := &fakeHost{commands: []agenthost.CommandInfo{
		{Name: "model", SourceLabel: builtinSourceLabel},
		{Name: "help", SourceLabel: builtinSourceLabel},
	}}
	menu := newTestHarnessWithFakeHost(t, menuHost, 100, 30)
	menu.typeText("/")
	if names := menu.menuNames(); !containsAll(names, "/model", "/help") {
		t.Fatalf("menu candidates = %v, want /model and /help", names)
	}

	// pump folds a command's message into the model.
	pre := newTestHarnessWithFakeHost(t, &fakeHost{}, 80, 24)
	pre.pump(func() tea.Msg { return tea.WindowSizeMsg{Width: 70, Height: 20} })
	if pre.model().width != 70 || pre.model().height != 20 {
		t.Fatalf("pump did not apply the message: %dx%d", pre.model().width, pre.model().height)
	}

	// keyName drives the named keys used across the suite.
	quit := newTestHarnessWithFakeHost(t, &fakeHost{}, 80, 24)
	quit.keyName("ctrl+c")
	if !quit.model().quitting {
		t.Fatal("ctrl+c through keyName did not mark the model quitting")
	}
}

// TestTestHarnessHelpers pins the small shared helpers the suite reads frames
// through, including the banner fixture and the frame diagnostics.
func TestTestHarnessHelpers(t *testing.T) {
	if got := stripANSI("\x1b[31mred\x1b[0m"); got != "red" {
		t.Fatalf("stripANSI = %q, want %q", got, "red")
	}
	if !hasText("a   b\nc", "a b") {
		t.Fatal("hasText should ignore alignment runs")
	}
	if !hasRow([]string{"x", "y"}, "y") {
		t.Fatal("hasRow missed an exact row")
	}
	if !containsAll([]string{"/a", "/b"}, "/b") {
		t.Fatal("containsAll missed a candidate")
	}
	if got := transcriptText(transcript{blocks: []transcriptBlock{{text: "one"}, {text: "two"}}}); got != "one\ntwo" {
		t.Fatalf("transcriptText = %q", got)
	}

	// The real and bare constructors strip the startup splash; a model built
	// directly keeps it until stripBanner removes it.
	m := newBareModel(Options{})
	if countBlocks(m.transcript, roleBanner) != 1 {
		t.Fatal("newBareModel should start with one banner block")
	}
	stripBanner(&m)
	if countBlocks(m.transcript, roleBanner) != 0 {
		t.Fatal("stripBanner left the banner behind")
	}
	if got := newModel(t, testOptions{}); countBlocks(got.transcript, roleBanner) != 0 {
		t.Fatal("newModel should strip the banner")
	}

	// describeFrame prefixes every painted row with its index.
	h := newTestHarnessWithFakeHost(t, &fakeHost{}, 40, 10)
	out := describeFrame(h.model())
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) != 10 {
		t.Fatalf("describeFrame painted %d rows, want 10:\n%s", len(lines), out)
	}
	if !strings.HasPrefix(lines[0], " 0| ") || !strings.HasPrefix(lines[9], " 9| ") {
		t.Fatalf("describeFrame row prefixes are wrong:\n%s", out)
	}
}
