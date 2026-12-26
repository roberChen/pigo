package tui

// Tests for G02 (spec-tui-host-split §9): the rendering surface that moves with
// the host split, asserted on the painted frame rather than on the internals.
//
// §4.3 makes the whole "something is running" display a function of
// Snapshot.Operation: the spinner turns while an operation is in flight, the
// loop's own compaction is the same spinner under a different label, and between
// two attempts the spinner parks and the status row explains the gate while the
// composer stays live. The model adopts that operation when it attaches to a host
// (NewModel, and a session swap), which is what the three frames exercise: a
// front-end that opens over a host which is already mid-flight has to paint the
// rows one that watched the frames arrive would paint.
//
// The frames are read at a fixed size, with the default theme, and with the
// theme's SGR sequences stripped, so every assertion is about layout and text and
// none of them is about the palette.

import (
	"regexp"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
)

// The frames are compared row by row, so the terminal has to be wide enough for
// the compacting status row to show the failure beside the hint: on a narrow
// screen the row protects the hint and truncates the reason, which would hide
// the very text this test reads.
const (
	g02Width  = 120
	g02Height = 30
)

// spinnerRowRE is one ordinary spinner row: the first frame's glyph, a
// present-progressive verb, and the stats parenthesis for a run of zero seconds.
// The verb is drawn at random, which is exactly why the label — not the row — is
// what the frames are allowed to differ in.
var spinnerRowRE = regexp.MustCompile(`^· [A-Za-z][A-Za-z'-]*… \(0s\)$`)

// g02Frame builds the model the front-end has when it attaches to a host in the
// scripted operation, sized so View paints a real frame.
//
// The host is the package's fakeHost, which embeds agenthost.Host: every method
// this scenario does not script panics on use, which is the point — it shows the
// model reaching for something the test did not hand it.
func g02Frame(t *testing.T, snap agenthost.Snapshot) (Model, *fakeHost) {
	t.Helper()
	host := &fakeHost{snapshot: snap}
	h := newTestHarnessWithFakeHost(t, host, g02Width, g02Height)
	return h.model(), host
}

// operationSlot returns the row the operation indicator occupies. It is the row
// directly above the composer's top rule — where §4.3 puts both the spinner and
// the between-attempts status line — so finding it structurally proves the two
// cannot shift the layout when they swap.
func operationSlot(t *testing.T, lines []string) int {
	t.Helper()
	for i, l := range lines {
		if strings.HasPrefix(l, "───") {
			if i == 0 {
				t.Fatal("the composer rule is the first row: there is no operation slot above it")
			}
			return i - 1
		}
	}
	t.Fatal("no composer rule in the frame")
	return -1
}

// TestG02_OperationFramesFromSnapshot covers G02's three frames: a prompt in
// flight, the loop's automatic compaction, and the sticky gate between two
// attempts. It asserts the predicates the host publishes for each, what the frame
// shows, that the three share one layout, and that the composer takes input in
// all of them.
func TestG02_OperationFramesFromSnapshot(t *testing.T) {
	frames := []struct {
		name string
		snap agenthost.Snapshot
	}{
		{"prompt", agenthost.Snapshot{
			Operation:      agenthost.OpPrompt,
			Busy:           true,
			Running:        true,
			InputQueueable: true,
			Gate:           agenthost.GateSnapshot{Active: false},
		}},
		{"auto-compact", agenthost.Snapshot{
			Operation:      agenthost.OpAutoCompact,
			Busy:           true,
			Running:        true,
			InputQueueable: true,
			Gate:           agenthost.GateSnapshot{Active: true, Automatic: true, Attempt: 1},
		}},
		{"attempts-between", agenthost.Snapshot{
			Operation:           agenthost.OpAttemptsBetween,
			InputQueueable:      true,
			CompactOwnsKeyboard: true,
			Gate:                agenthost.GateSnapshot{Active: true, Attempt: 1, LastErr: "boom"},
		}},
	}

	models := make([]Model, len(frames))
	rows := make([][]string, len(frames))
	slots := make([]int, len(frames))
	for i, f := range frames {
		m, _ := g02Frame(t, f.snap)
		models[i] = m
		rows[i] = screenRows(m)
		if len(rows[i]) != g02Height {
			t.Fatalf("%s: frame has %d rows, want %d", f.name, len(rows[i]), g02Height)
		}
		slots[i] = operationSlot(t, rows[i])
		if slots[i] != slots[0] {
			t.Fatalf("%s: operation row is %d, want %d (the spinner and the status line share one slot)",
				f.name, slots[i], slots[0])
		}
	}
	slot := slots[0]

	// 1. The prompt frame: the spinner turns, with the ordinary cycling verb.
	promptRow := rows[0][slot]
	if !spinnerRowRE.MatchString(promptRow) {
		t.Errorf("prompt frame: operation row = %q, want a spinner with a cycling verb", promptRow)
	}
	// 2. The auto-compaction frame: the same interaction, labelled. Same glyph,
	// same stats, only the label differs — the operator sees one thing running,
	// and what it is. (That the two admit the same commands is G10's subject; the
	// frame only has to look the same.)
	autoRow := rows[1][slot]
	if want := "· Compacting conversation… (0s)"; autoRow != want {
		t.Errorf("auto-compact frame: operation row = %q, want %q", autoRow, want)
	}
	if !models[1].compacting.active || !models[1].compacting.automatic {
		t.Errorf("auto-compact frame: compacting = %+v, want the loop's own compaction in flight", models[1].compacting)
	}
	// 3. Between attempts: the spinner is parked and the status row fills the same
	// slot, in full, with the failure and the way out.
	betweenRow := rows[2][slot]
	if want := "compaction failed (attempt 1): boom (context left unchanged · Enter retries · Esc quits)"; betweenRow != want {
		t.Errorf("attempts-between frame: operation row = %q, want %q", betweenRow, want)
	}
	if models[2].running || models[2].spinner.running {
		t.Error("attempts-between frame: the spinner is still turning while nothing is in flight")
	}
	if !models[2].compacting.active || models[2].compacting.automatic {
		t.Errorf("attempts-between frame: compacting = %+v, want the gate on and not loop-owned", models[2].compacting)
	}

	// One layout: the three frames are the same frame. Every row but the operation
	// slot is byte-identical, so swapping the spinner for the status line (or
	// relabelling it) can never move the transcript, the composer or the status
	// bar.
	for i := 1; i < len(frames); i++ {
		for r := range rows[0] {
			if r == slot {
				continue
			}
			if rows[i][r] != rows[0][r] {
				t.Errorf("row %d differs between %q and %q:\n  %q\n  %q", r, frames[0].name, frames[i].name, rows[0][r], rows[i][r])
			}
		}
	}

	// The composer takes typing in all three: the operation row belongs to the
	// host, the input line does not.
	for i, f := range frames {
		typed := typeText(t, models[i], "hi")
		if got := typed.input.Value(); got != "hi" {
			t.Errorf("%s frame: composer after typing = %q, want %q", f.name, got, "hi")
		}
		if content := screenTextOf(typed); !strings.Contains(content, "hi") {
			t.Errorf("%s frame: typed text is not in the frame", f.name)
		}
	}

	// In the between-attempts frame a typed prompt is still accepted: it queues
	// behind the gate instead of being refused, which is the difference between a
	// waiting session and a dead one.
	between, host := g02Frame(t, frames[2].snap)
	between = typeText(t, between, "try again")
	between, _ = updateModel(t, between, tea.KeyPressMsg{Code: tea.KeyEnter})
	if len(host.submitted) != 1 || host.submitted[0].Raw != "try again" {
		t.Fatalf("between-attempts frame: submitted = %+v, want the typed prompt handed to the host", host.submitted)
	}
	if got := between.input.Value(); got != "" {
		t.Errorf("between-attempts frame: composer after submit = %q, want cleared", got)
	}
	if !between.compacting.active {
		t.Error("between-attempts frame: submitting a prompt released the gate")
	}
}

// TestG02_OperationRowsReturnToIdle pins the other half of the rule: an idle
// snapshot attaches to an idle screen. Without it the frames above could pass
// with a model that always painted a spinner.
func TestG02_OperationRowsReturnToIdle(t *testing.T) {
	m, _ := g02Frame(t, agenthost.Snapshot{Operation: agenthost.OpIdle, InputQueueable: true})
	if m.running || m.compacting.active {
		t.Fatalf("idle host attached with running=%v compacting=%+v, want neither", m.running, m.compacting)
	}
	rows := screenRows(m)
	slot := operationSlot(t, rows)
	if got := strings.TrimSpace(rows[slot]); got != "" {
		t.Errorf("idle frame: operation row = %q, want it empty", got)
	}
	// The slot is reserved rather than reclaimed: an idle screen has the same
	// rows as a working one, so the composer does not jump when a run starts.
	if len(rows) != g02Height {
		t.Errorf("idle frame has %d rows, want %d", len(rows), g02Height)
	}
}

// TestG02_TranscriptContentInFrame walks the conversation-side renderings G02
// names — a tool card, a compaction card, a rebuild card's body, a thinking block
// and the sub-agent panel — and asserts each reaches the painted frame, not just
// the transcript's internal blocks: a rendering that stops short of View is a
// rendering the operator never sees.
func TestG02_TranscriptContentInFrame(t *testing.T) {
	// Tall enough that nothing scrolls out of the frame: the assertion is about
	// what is painted, and a scrollback would make it about viewport height.
	const width, height = 120, 50
	m := apply(t, newModel(t, testOptions{}), tea.WindowSizeMsg{Width: width, Height: height})

	// A thinking block and the answer that follows it.
	m = apply(t, m, thinkingDeltaMsg{text: "weighing the two options"})
	m = apply(t, m, textDeltaMsg{delta: "here is the plan"})
	m = apply(t, m, turnEndMsg{msg: agentcore.AssistantMessage{
		RoleField:  agentcore.RoleAssistant,
		Content:    agentcore.ContentList{agentcore.NewTextContent("here is the plan")},
		StopReason: agentcore.StopReasonEndTurn,
	}})

	// A tool call and its result: the card the operator reads.
	m = apply(t, m, toolStartMsg{id: "call-1", name: "read", input: map[string]any{"path": "main.go"}})
	m = apply(t, m, toolEndMsg{id: "call-1", ok: true, result: "package main"})

	// A compaction reported by the run loop, carrying its checkpoint.
	m.running = true
	m.spinner.begin(time.Now(), "")
	m = apply(t, m, compactionMsg{ev: agentcore.CompactionEvent{
		Reason:          "threshold",
		Attempt:         1,
		TokensBefore:    40_000,
		TokensAfter:     6_000,
		SummarizedCount: 9,
		KeptCount:       2,
		Summary:         "## Goal\nship the compaction card",
	}})

	// A rebuild's checkpoint, reported by /rebuild.
	m = apply(t, m, rebuildDoneMsg{
		summary: "context rebuilt from checkpoint: 40,000 → 6,000 tokens, collapsed 9 messages, kept 2",
		body:    "## Goal\nrebuilt from the persisted checkpoint",
	})

	// A sub-agent that is still working: its row sits above the composer while the
	// run is alive.
	m.running = true
	m.spinner.begin(time.Now(), "")
	m = apply(t, m, subagentProgressMsg{id: "task-1", desc: "inspect parser", activity: "Editing", tokens: 120})
	m = apply(t, m, tea.WindowSizeMsg{Width: width, Height: height})
	m = clickSubagentBar(t, m)

	content := screenTextOf(m)
	for _, want := range []string{
		// thinking + answer
		"weighing the two options", "here is the plan",
		// tool card: header with the argument, and the response
		"read(main.go)", "package main",
		// compaction card header (the accounting line)
		"context compacted",
		// rebuild card body
		"rebuilt from the persisted checkpoint",
		// sub-agent panel row
		"inspect parser", "Editing",
	} {
		if !strings.Contains(content, want) {
			t.Errorf("the frame is missing %q:\n%s", want, content)
		}
	}
	// The compaction card and the rebuild card are the same family, so the frame
	// carries both rather than one replacing the other.
	if n := len(m.toolCards); n < 3 {
		t.Errorf("tool cards = %d, want the tool card plus the compaction and rebuild cards", n)
	}
}

// TestG02_ReloadSummaryLines verifies a reload reports itself line by line: each
// line of the host's summary is its own row in the frame, not one blob. The
// operator reads what changed, one change per line.
func TestG02_ReloadSummaryLines(t *testing.T) {
	m := apply(t, newModel(t, testOptions{}), tea.WindowSizeMsg{Width: 120, Height: 30})
	m.running = true
	m.spinner.begin(time.Now(), "")
	m.spinner.pin("Reloading configuration")

	lines := []string{
		"reloaded configuration",
		"  model: provider-a/model-x",
		"  tools: 12 (was 11)",
		"  mcp: 1/2 servers active",
	}
	m = apply(t, m, reloadDoneMsg{res: &agenthost.ReloadResult{Summary: lines}})

	if m.running || m.spinner.running {
		t.Error("a finished reload should leave the spinner parked")
	}
	rows := screenRows(m)
	found := 0
	for _, want := range lines {
		for _, row := range rows {
			if strings.TrimRight(row, " ") == want || strings.Contains(row, want) {
				found++
				break
			}
		}
	}
	if found != len(lines) {
		t.Fatalf("only %d of %d reload summary lines reached the frame:\n%s",
			found, len(lines), strings.Join(rows, "\n"))
	}
	// One row per line: two changes must not be glued onto one row.
	for _, row := range rows {
		if strings.Contains(row, lines[0]) && strings.Contains(row, lines[1]) {
			t.Errorf("two summary lines share one row: %q", row)
		}
	}
}

// TestG02_HelpListsSourceLabels verifies /help in the TUI prints the catalog with
// the tier each command came from — the `(source: ...)` tail — for the commands
// the host actually publishes. The label comes from the host's projection
// (CommandInfo.TierLabel), so the front-end never reads a runtime enum.
func TestG02_HelpListsSourceLabels(t *testing.T) {
	host := &fakeHost{commands: []agenthost.CommandInfo{
		{Name: "help", Description: "list available slash commands", TierLabel: "builtin"},
		{Name: "review", ArgumentHint: "<PR-URL>", Description: "Review a pull request", TierLabel: "project"},
		{Name: "deploy", TierLabel: "cli"},
	}}
	m := apply(t, NewModel(Options{}, host, nil, nil), tea.WindowSizeMsg{Width: 120, Height: 30})

	next, _ := m.runSlash("/help")
	m = next.(Model)
	content := screenTextOf(m)
	for _, want := range []string{
		"available commands:",
		"/help - list available slash commands (source: builtin)",
		"/review <PR-URL> - Review a pull request (source: project)",
		"/deploy (source: cli)",
	} {
		if !strings.Contains(content, want) {
			t.Errorf("/help frame is missing %q:\n%s", want, content)
		}
	}

	// The same rows off the real host's catalog: its commands carry the tiers the
	// registry assigned, so the frame shows them without the UI reconstructing
	// anything. The listing is longer than the screen, and the transcript follows
	// its tail, so this asserts the labels rather than the first row.
	real := apply(t, newModel(t, testOptions{}), tea.WindowSizeMsg{Width: 120, Height: 30})
	next, _ = real.runSlash("/help")
	real = next.(Model)
	realContent := screenTextOf(real)
	if !strings.Contains(realContent, "(source: builtin)") {
		t.Fatalf("real /help frame has no source labels:\n%s", realContent)
	}
	if !strings.Contains(realContent, "/model") {
		t.Fatalf("real /help frame does not list the host's commands:\n%s", realContent)
	}
}

// TestG02_ResumeListRow verifies the /resume overlay's row carries the four facts
// an operator chooses by: when the session was last used, which project it ran
// in, which model it used, and what the first prompt was.
func TestG02_ResumeListRow(t *testing.T) {
	updated := time.Now().Add(-2 * time.Hour).UTC().Truncate(time.Second)
	host := &fakeHost{sessions: []agenthost.SessionSummary{{
		ID:        "20260710-120000-000001",
		Cwd:       "/home/dev/projects/checkout",
		Model:     "gpt-x",
		Preview:   "fix the flaky retry test",
		UpdatedAt: updated,
	}}}
	m := apply(t, NewModel(Options{}, host, nil, nil), tea.WindowSizeMsg{Width: 120, Height: 30})

	next, cmd := m.runSlash("/resume")
	m = next.(Model)
	if cmd == nil {
		t.Fatal("bare /resume should schedule a session-list load")
	}
	m = apply(t, m, cmd())

	content := screenTextOf(m)
	rows := strings.Split(content, "\n")
	row := ""
	for _, r := range rows {
		if strings.Contains(r, "fix the flaky retry test") {
			row = r
			break
		}
	}
	if row == "" {
		t.Fatalf("the /resume row is not in the frame:\n%s", content)
	}
	for _, want := range []string{
		"2h ago",                   // when
		"checkout",                 // which project
		"gpt-x",                    // which model
		"fix the flaky retry test", // the first prompt
	} {
		if !strings.Contains(row, want) {
			t.Errorf("/resume row %q is missing %q", strings.TrimSpace(row), want)
		}
	}
}

// TestG02_SaveWarningIsNotARunFailure covers G08's UI half: a run whose tail
// failed to persist ends normally and reports the save beside the answer. The
// operator must not read it as the turn having failed.
func TestG02_SaveWarningIsNotARunFailure(t *testing.T) {
	m := apply(t, newModel(t, testOptions{}), tea.WindowSizeMsg{Width: 120, Height: 30})
	m.running = true
	m.spinner.begin(time.Now(), "")

	m = apply(t, m, runEndMsg{saveWarning: errSave("disk full")})
	content := screenTextOf(m)
	if !strings.Contains(content, "Session save failed: disk full") {
		t.Fatalf("the failed save was not reported:\n%s", content)
	}
	if strings.Contains(content, "Run ended:") {
		t.Errorf("a save failure must not be reported as the run failing:\n%s", content)
	}
	if m.running {
		t.Error("the run is over: the spinner should be parked")
	}
}

// TestG02_MaintenanceKeepsComposerDraft pins the first half of §9.10's composer
// rule: while a maintenance operation excludes input (InputQueueable false),
// typing stays in the buffer, the draft survives a refused Enter, and Submit is
// never called.
func TestG02_MaintenanceKeepsComposerDraft(t *testing.T) {
	m, host := g02Frame(t, agenthost.Snapshot{Operation: agenthost.OpRebuild, Busy: true})
	m = typeText(t, m, "hello")
	if got := m.input.Value(); got != "hello" {
		t.Fatalf("composer after typing = %q, want editable draft", got)
	}
	next, cmd := updateModel(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if cmd != nil {
		t.Error("a prompt refused during maintenance must not schedule work")
	}
	if len(host.submitted) != 0 {
		t.Fatalf("Submit was called %d times during maintenance: %+v", len(host.submitted), host.submitted)
	}
	if got := next.input.Value(); got != "hello" {
		t.Errorf("composer after the refusal = %q, want the draft kept", got)
	}
	if text := transcriptText(next.transcript); !strings.Contains(text, "command unavailable: rebuild in progress") {
		t.Errorf("the refusal should name the operation in progress:\n%s", text)
	}
}

// TestG02_CompactAttemptComposerIsLive pins the second half of §9.10: during a
// manual compact attempt the composer is unfrozen, characters reach the buffer,
// Enter hands the prompt to the host's queue, and the compacting gate stays on.
func TestG02_CompactAttemptComposerIsLive(t *testing.T) {
	m, host := g02Frame(t, agenthost.Snapshot{
		Operation:           agenthost.OpCompactAttempt,
		Busy:                true,
		InputQueueable:      true,
		CompactOwnsKeyboard: true,
		Gate:                agenthost.GateSnapshot{Active: true, Attempt: 1},
	})
	if !m.compacting.active || !m.running {
		t.Fatalf("compact-attempt fixture not in flight: compacting=%+v running=%v", m.compacting, m.running)
	}
	m = typeText(t, m, "keep going")
	if got := m.input.Value(); got != "keep going" {
		t.Fatalf("composer during compact attempt = %q, want the typed draft", got)
	}
	host.submitRes = agenthost.SubmitResult{State: agenthost.SubmitQueued, QueueID: 1}
	next, _ := updateModel(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if len(host.submitted) != 1 || host.submitted[0].Raw != "keep going" {
		t.Fatalf("submit during compact attempt = %+v, want the prompt handed to the host", host.submitted)
	}
	if got := next.input.Value(); got != "" {
		t.Errorf("composer after queueing = %q, want cleared", got)
	}
	if !next.compacting.active {
		t.Error("a queued prompt must not release the compacting gate")
	}
}
