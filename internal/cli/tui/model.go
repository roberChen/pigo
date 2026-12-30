package tui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/cli"
	"github.com/roberChen/pigo/internal/cli/ui"
	"github.com/roberChen/pigo/internal/diag"
	"github.com/roberChen/pigo/internal/perf"
)

// Model is the root Bubble Tea model for the full-screen TUI. It composes a
// scrolling transcript (US-005) with the persistent status bar (#386) and a
// minimal input line, and owns the run lifecycle: on prompt submit it starts an
// agent run through the event bridge (bridge.go) and pumps the resulting tea.Msg
// stream into the transcript one message at a time. Downstream nodes grow the
// input into a full textarea (#390), render tool cards (#389), and wire the real
// session/run assembly (#392); the Init/Update/View contract and the alt-screen
// + quit-key handling stay stable.
type Model struct {
	opts  Options
	theme Theme

	// width and height track the terminal size reported by tea.WindowSizeMsg.
	// They are zero until the first size message arrives; View degrades to a
	// minimal render in that window.
	width  int
	height int

	// transcript is the scrolling message log (user / assistant / system turns).
	transcript transcript

	// input is the multi-line prompt editor (#390). It wraps a bubbles textarea
	// so CJK / emoji are edited by rune (no dropped-byte bug), Enter submits and
	// Shift+Enter inserts a newline. It stays editable while a run is in flight;
	// submitted prompts enter the steering queue instead of a concurrent run.
	input input

	// history holds previously submitted inputs (prompts and slash commands, in
	// order), and histIdx is the browse cursor into it: len(history) means "not
	// browsing — on the live draft", any smaller index points at a recalled entry.
	// histDraft stashes the in-progress buffer when browsing begins so ↓ past the
	// newest entry restores it. ↑/↓ walk history when the caret is on the first /
	// last line of the composer, so multi-line editing is unaffected.
	history   []string
	histIdx   int
	histDraft string

	// h is the host that owns the session: the model drives it and reads its
	// projections, and never reaches into the runtime, the store or the MCP
	// manager itself. It is nil only in a pure-rendering test model, where every
	// host read degrades to a zero value.
	h agenthost.Host
	// askCh is the long-lived ask channel Run created. Each batch arrives as an
	// agenthost.AskMsg; the model answers it and re-arms waitAsk, so the next
	// question (later run, another child) is delivered too. nil with no host.
	askCh <-chan agenthost.AskMsg
	// permCh is the long-lived permission channel Run created (spec §8 P2). A
	// request arrives as an agenthost.PermissionMsg over the same reader as askCh
	// (waitAsk), because the UI has one modal operator slot. nil when no local
	// Approver is installed.
	permCh <-chan agenthost.PermissionMsg
	// rebuildCh is the authoritative-snapshot channel of a remote host adapter
	// (historyRebuildHost.Rebuilds, spec-host-standard-interface §7.2). nil for a
	// local host and for every test host, which is what keeps the rebuild path
	// remote-only; see resync.go. pendingRebuild holds a snapshot that arrived
	// ahead of its RebuildReady frame (a newer rebuild superseded the frame's
	// own), waiting for that frame to place it in the event stream.
	rebuildCh      <-chan agenthost.RebuildSnapshot
	pendingRebuild *agenthost.RebuildSnapshot
	// commands is the host's slash-command catalog, read once at construction and
	// refreshed after a session switch or a reload. Completion and /help read it;
	// execution goes through Host.Invoke.
	commands []agenthost.CommandInfo
	// queueItems is the last QueueUpdate the host published: the pending-input
	// preview. The queue itself lives in the host.
	queueItems []agenthost.QueuedPrompt

	// running is true while an agent run is in flight (the host's RunStarted
	// arrived and its Done has not). Additional prompts are queued for
	// steering/follow-up rather than starting another run.
	running bool

	// quitting is set when a quit key (Ctrl+C / Ctrl+D) is seen, so View can be a
	// no-op on the final frame while the program tears down and restores the
	// terminal.
	quitting bool

	// statusBar renders the persistent bottom line (#386, US-003). It is fed the
	// terminal width, the context meter's usage readout, and the async git probe
	// result; View renders it just above the input line.
	statusBar statusBar

	// statusPanel is the drawer the status bar opens on click (statuspanel.go):
	// the model/thinking/skills/mcp/files list, hinged to the bar and growing
	// upward. It holds only which section is open — rows are rebuilt from live
	// state whenever the drawer is drawn — so nothing here can go stale.
	statusPanel statusPanel

	// ctxMeter tracks context-token usage continuously from the bridged run
	// events (contextmeter.go), so the status bar's context segment updates while
	// a run is still streaming instead of only at run end. It never reads the
	// session's AgentContext while a run is in flight — that belongs to the pump
	// goroutine — so updates stay race-free.
	ctxMeter contextMeter

	// cwd is the launch directory, captured once at construction and reused for
	// the git probe and the status bar's path display.
	cwd string

	// menu is the autocomplete popup shown while a "/name" is being typed (#391).
	// It filters slash by the typed prefix; the model intercepts arrow/Tab/Enter
	// keys to drive it before delegating to the textarea.
	menu slashMenu
	// picker is the /resume overlay listing stored sessions (FR-16). While it is
	// open it owns the arrow / Enter / Esc keys, like the slash menu.
	picker sessionPicker

	// modelPicker is the /model overlay listing the switchable models (the same
	// presets "/models" prints). It is opened by a bare "/model" or "/models" and
	// owns the keyboard while up; choosing a row runs the exact switch the
	// "/model <id>" command runs (prompts.ApplyModelSwitch).
	modelPicker modelPicker

	// skillPicker is the /skill overlay: a filterable multi-select list of the
	// loaded skills. Enter hands its draft to skillArgForm, Esc discards it.
	skillPicker skillPicker
	// skillArgForm is the second stage of /skill: one field per template slot the
	// selected skills declare, prefilled from the args the chips already carry.
	// Enter commits the values onto selectedSkills, Esc returns to the picker.
	skillArgForm skillArgForm
	// selectedSkills is the ordered set of skills shown as chips above the input
	// and injected into the next submitted message (one-shot), together with the
	// argument tokens the form collected. Entering the picker seeds its draft
	// from here, so reopening never loses the selection or its values.
	selectedSkills []selectedSkill
	// mcpPicker is the /mcp overlay: one row per configured MCP server. Space
	// toggles a server immediately (connect/disconnect + tool-set rewiring), so it
	// has no draft; Enter/Esc closes it.
	mcpPicker mcpPicker

	// ask is the pending question from the question tool (agentcore asker seam):
	// the run is blocked on the operator's answer, the prompt is shown above the
	// composer, and the composer becomes the answer field.
	ask *askPrompt
	// permission is the pending permission request from the host's permission
	// gate (spec-host-standard-interface §8 P2): the side-effect tool call is
	// blocked until the operator allows once, allows for the session, or denies.
	permission *permissionPrompt

	// toolCards indexes the rich tool-call cards (#389, US-006) by tool-call id so
	// a toolEndMsg can locate the card started earlier and flip its state / attach
	// the parsed response. Each card is also appended to the transcript as an
	// ordered block (by pointer), so mutating one here re-renders it inline on the
	// next reflow.
	toolCards map[string]*toolCard
	// lastToolCard points at the most recently started card; Ctrl+O toggles its
	// expanded state and re-flows the transcript when no card is selected.
	lastToolCard *toolCard

	// attachments are this front-end's live tool-call handles: the model attaches
	// as soon as a call's start frame arrives (spec §4.9, P7 step 5) and consumes
	// Views through the tea loop. lastSeq carries the newest frame sequence the
	// model has seen per call, so an out-of-order frame is dropped without
	// dropping the reader. attachOrder is the focus stack, newest first — a map
	// cannot express "the most recently attached call still alive".
	attachments map[string]agenthost.ToolAttachment
	lastSeq     map[string]uint64
	attachOrder []string
	// focusCall is the call the keyboard belongs to while a tool panel is open;
	// "" means the composer has it. It is front-end local state: the host and the
	// tool only ever see "this call has input" or "it does not".
	focusCall string

	// diags is the diagnostic collector installed for this run (diag.go). Every
	// non-fatal pigo diagnostic goes through it instead of stderr, so nothing ever
	// writes behind Bubble Tea's back and corrupts the alt screen. nil (the
	// session-less constructor) arms no drain command.
	diags *diag.Collector
	// selectedCardID is the tool card the user picked (a click or card navigation).
	// It is the target of Ctrl+O and wears an accent border; "" means none.
	selectedCardID string
	// pressedTarget remembers the collapsible block (tool card or thinking block)
	// under a left press so a click without a drag toggles it on release (a drag
	// stays a text selection).
	pressedTarget rowTarget

	// draggingScrollbar is set while the left mouse button is held after pressing
	// on the transcript scrollbar column, so subsequent motion events drag the
	// thumb (and scroll the viewport) until the button is released.
	draggingScrollbar bool

	// sel is the current mouse text selection over the rendered shell (screen
	// cells). A left-press off the scrollbar starts it, drag extends it, and it
	// persists after release so Ctrl+C can copy the highlighted text.
	sel selection

	// spinner is the animated "working" indicator (verb + elapsed/token/effort
	// stats) shown on the row above the input while a run is in flight.
	spinner spinner
	// spinnerArmed records that a spinner tick command is already in flight, so
	// repeated frames call ensureSpinner without spawning duplicate tick chains.
	spinnerArmed bool

	// subagents is the ordered set of live sub-agents dispatched by the `task`
	// tool. They appear as a clickable item on the persistent bottom status bar;
	// its status drawer renders above the bar while open and reserves no rows
	// while closed.
	subagents subagentPanel
	// liveSeen is the id set of the last live-registry snapshot. everLive records
	// every id-bearing observation until retirement, so a fast register+end within
	// one tick is not mistaken for a never-live startup row.
	liveSeen map[string]struct{}
	everLive map[string]bool

	// inspector is the Stage D2 seam for transcript preview/fullscreen state. D1
	// owns only its target/mode identity, retirement and pin Release commands.
	inspector subagentInspector

	// pastes stores the full text of collapsed multi-line pastes, keyed by the id
	// shown in the "[Pasted text #N +M lines]" placeholder left in the composer.
	// submit expands the placeholders back to their content before sending, so a
	// large paste never floods the editor (mirroring Claude Code).
	pastes map[int]string
	// pasteSeq is the monotonic counter behind the paste placeholder ids. It keeps
	// climbing across submits so ids stay unique for the session.
	pasteSeq int

	// images maps the id shown in an "[Image #N]" placeholder to the temp PNG a
	// Ctrl+V / Cmd+V image paste was saved to. submit expands the placeholder to an
	// "@image:<path>" reference so BuildUserContent attaches the image as
	// multimodal content (mirroring Claude Code's image paste).
	images map[int]string
	// imageSeq is the monotonic counter behind the image placeholder ids.
	imageSeq int

	// compactionSeq is the monotonic counter behind compaction card ids. A
	// compaction is not a tool call, so it has no tool-call id to key on; the
	// counter keeps each card's transcript-entry and map key unique.
	compactionSeq int

	// manualMaintInFlight is true while a manual maintenance attempt issued by
	// this model (/compact, /rebuild, or the sticky Enter-to-retry) is in flight.
	// /compact and /rebuild run off the tea loop as tea.Cmds, so compactDoneMsg /
	// rebuildDoneMsg can be folded in before the last CompactionProgress frame of
	// the same operation — the host's frames travel through a separate buffered
	// channel read one frame per Update round-trip. Those trailing frames carry an
	// empty RunID, so without this flag they would resurrect the live compaction
	// blocks in an idle TUI and leave them there for good. A RunID=="" progress
	// frame is therefore only accepted while this is true; a non-empty RunID
	// (automatic compaction) is ordered on one channel and always accepted. Set
	// where the attempt is dispatched, cleared where it reports back
	// (compactDoneMsg, rebuildDoneMsg) or where the host snapshot says nothing is
	// in flight (recoverBusyDisplay, session switch).
	manualMaintInFlight bool

	// compacting is the sticky compacting state (compactstate.go): once a
	// compaction starts, the session stays in it until one attempt succeeds. It
	// gates the composer down to allowlisted commands plus Enter-to-retry, and it
	// is what keeps an aborted or failed attempt from looking like the end of the
	// compaction. Kept separate from running, which means only "something is in
	// flight": between two attempts nothing is running yet the state is still on.
	compacting compactState
}

// NewModel builds the root model over a host. history is a resumed session's
// conversation (nil for a fresh one): when it is non-nil the transcript is
// replayed, the recall list is seeded from it and the context readout starts
// from the conversation rather than from zero — the first screen of a resumed
// session already shows where the operator left off.
//
// The host owns the session; the model reads its projections (Snapshot,
// Commands, Skills) and drives it (Submit, Invoke, NewSession, Resume, ...). A
// nil host is the pure-rendering test model: every host read degrades to a zero
// value and a submit records the prompt without starting a run.
func NewModel(opts Options, h agenthost.Host, history agentcore.MessageList, askCh <-chan agenthost.AskMsg) Model {
	cwd, err := os.Getwd()
	if err != nil {
		cwd = ""
	}
	theme := DefaultTheme()
	m := Model{
		opts:         opts,
		theme:        theme,
		h:            h,
		askCh:        askCh,
		transcript:   newTranscript(theme),
		input:        newInput(),
		cwd:          cwd,
		statusBar:    newStatusBar(theme, cwd),
		toolCards:    make(map[string]*toolCard),
		menu:         newSlashMenu(theme),
		picker:       newSessionPicker(theme),
		modelPicker:  newModelPicker(theme),
		skillPicker:  newSkillPicker(theme),
		skillArgForm: newSkillArgForm(theme),
		mcpPicker:    newMCPPicker(theme),
		spinner:      newSpinner(theme),
		pastes:       make(map[int]string),
		images:       make(map[int]string),
	}
	if h != nil {
		m.commands = h.Commands()
		// A remote adapter publishes an authoritative snapshot when it rebuilt
		// its event sequence; a local host (and every test host) does not, so
		// the rebuild path of resync.go never runs for them.
		if rb, ok := h.(historyRebuildHost); ok {
			m.rebuildCh = rb.Rebuilds()
		}
	}
	// --image seeds the composer with the references (not a submitted prompt) so
	// the user writes the question around them, matching the REPL's prefill.
	if opts.InitialInput != "" {
		m.input.SetValue(opts.InitialInput)
	}
	m.transcript.addBanner(renderBanner(m.theme, m.opts.Version, m.snapshot(), m.cwd))
	if m.readOnly() {
		// An observer session is watch-only: the host refuses every write, so the
		// screen says so from the first frame instead of surfacing a refusal per
		// key press (spec-host-standard-interface §5.4, TC-TUI-015).
		m.transcript.addSystem(readOnlyNotice)
	}
	m.syncFromSnapshot()
	// The host may already be doing something: attaching to it mid-flight is rare
	// but real (a session swapped in while its predecessor's compaction was
	// settling), and the screen must show it from the first frame.
	m.adoptHostOperation()
	if history != nil {
		m = m.withHistory(history)
	}
	return m
}

// withHistory replays a resumed conversation into the transcript and seeds the
// recall list and the context readout from it. Tool cards are rebuilt from the
// persisted calls and results, and Ctrl+O lands on the last replayed call the
// way a live run leaves it on the most recently started one.
func (m Model) withHistory(history agentcore.MessageList) Model {
	// Point Ctrl+O at the last replayed tool card, the way a live run leaves it on
	// the most recently started call.
	m.lastToolCard = seedTranscript(&m.transcript, history)
	// Make the replayed cards selectable: before this they existed only as transcript
	// blocks, so clicking one (or Ctrl+O after selecting it) had nothing to toggle.
	m.indexTranscriptCards()
	// Seed the context readout from the resumed (or empty) conversation so the
	// status bar shows its usage before the first turn.
	m.seedContextMeter()
	// Show what this session actually loaded: the skill count and MCP servers the
	// bar summarizes come from the session's assembly, not the launch options.
	m.refreshStatusCounts()
	// Put the resumed conversation's prompts back under ↑/↓: resuming at startup
	// replays the transcript, and recall must cover the same turns.
	m = m.seedInputHistory(history)
	return m
}

// snapshot reads the host's published state. A nil host (the pure-rendering
// test model) yields the zero snapshot, which every reader treats as "unknown"
// — an idle session with no model and no tools.
func (m Model) snapshot() agenthost.Snapshot {
	if m.h == nil {
		return agenthost.Snapshot{Operation: agenthost.OpIdle, InputQueueable: true}
	}
	return m.h.Snapshot()
}

// displayModel is the configuration the next turn will use: the pending target
// when the operator has changed something, otherwise the applied generation. A
// UI that showed the applied one would look like a /model switch had been
// ignored until the next run finished.
func (m Model) displayModel() agenthost.ModelInfo {
	snap := m.snapshot()
	if snap.Pending != nil {
		return *snap.Pending
	}
	return snap.Model
}

// syncFromSnapshot pushes the intended model, thinking level and skill count
// into the status bar. Every /model switch, /think switch and reload ends here,
// so the bar cannot show a generation the host has already replaced.
func (m *Model) syncFromSnapshot() {
	snap := m.snapshot()
	shown := m.displayModel()
	m.statusBar.SetModel(shown.ID)
	m.statusBar.SetThinking(string(shown.Thinking))
	m.statusBar.SetSkills(len(snap.Skills))
}

// adoptHostOperation folds the host's published operation into the display state
// the UI keeps: the working spinner and the sticky compacting state. Spec §4.3
// makes everything the screen says about an operation in flight a function of
// Snapshot.Operation — a turning spinner, the "Compacting conversation" label
// when the loop is summarizing, and the between-attempts status row — so a UI
// that opens over a host which is already mid-flight paints the rows one that
// watched the frames arrive would paint.
//
// It is the *attach* path only, and that is deliberate. Live transitions are
// driven by what the host publishes frame by frame (CompactionStart/Compaction →
// the model's own sticky state, RunStarted → the spinner) and by the front-end's
// own maintenance commands (/compact → compactDoneMsg). Re-deriving the spinner
// from Snapshot on every paint would be wrong for a window that really happens:
// the host clears its run slot *after* Done is on the wire (turn.go emits Done,
// then the finish closure publishes the idle snapshot), so a UI that believed a
// snapshot read right after Done would keep the spinner turning on a session
// that has already finished. The local flags are the leading edge; the snapshot
// is what catches a UI up when it did not see the frames at all.
func (m *Model) adoptHostOperation() {
	if m.h == nil {
		return
	}
	snap := m.h.Snapshot()
	switch snap.Operation {
	case agenthost.OpPrompt, agenthost.OpAutoCompact:
		// Something is in flight, so the spinner turns for as long as it is. A
		// prompt carries the ordinary cycling verb; the loop's own compaction is
		// the same interaction with a different label, which is the only
		// difference the operator has to see.
		if !m.running {
			m.running = true
			m.spinner.begin(time.Now(), m.thinkingLabel())
		}
		if snap.Operation == agenthost.OpAutoCompact {
			m.beginAutomaticCompact(snap.Gate.Attempt)
			m.compacting.lastErr = snap.Gate.LastErr
			m.spinner.pin(compactingSpinnerLabel(snap.Gate.Attempt))
		} else {
			m.spinner.unpin()
		}
	case agenthost.OpCompactAttempt:
		// A manual attempt is in flight: the same row and label, but the
		// front-end owns this one (it started it and it retries it).
		if !m.running {
			m.running = true
			m.spinner.begin(time.Now(), m.thinkingLabel())
		}
		if !m.compacting.active {
			m.beginCompact()
		}
		m.compacting.automatic = false
		if snap.Gate.Attempt > 0 {
			m.compacting.attempt = snap.Gate.Attempt
		}
		m.compacting.lastErr = snap.Gate.LastErr
		m.spinner.pin(compactingSpinnerLabel(m.compacting.attempt))
	case agenthost.OpAttemptsBetween:
		// The sticky gate with no attempt running: nothing is in flight, so the
		// spinner stops and the composer wakes up for commands, but the session is
		// still gated — the status row takes the spinner's slot and explains what
		// failed and how to get out.
		m.running = false
		m.spinner.unpin()
		m.spinner.stop()
		m.compacting.active = true
		m.compacting.automatic = false
		m.compacting.attempt = snap.Gate.Attempt
		if m.compacting.attempt < 1 {
			m.compacting.attempt = 1
		}
		m.compacting.lastErr = snap.Gate.LastErr
	case agenthost.OpIdle:
		// Nothing in flight and nothing gated. The model's own state is left alone:
		// a manual /compact waiting for Enter is held by the front-end, and while it
		// is real the host publishes OpAttemptsBetween for it, not OpIdle.
	}
}

// recoverBusyDisplay rebuilds the transient "something is working" indicators
// from the host snapshot after a maintenance command was refused with ErrBusy.
// The refused command already cleared the spinner on its way in (the completion
// message stops it and drops running to false), but the operation that really
// holds the session — a run, a compaction attempt, another maintenance command —
// is still in flight. Leaving the screen idle over a live run desynchronises
// the front-end from the host: later local guards read the stale flags, and a
// second Esc or /compact can then take the wrong branch. Re-deriving the state
// here keeps the display honest until the owning operation's own completion
// message arrives.
func (m *Model) recoverBusyDisplay() {
	if m.h == nil {
		return
	}
	snap := m.h.Snapshot()
	beginSpinner := func() {
		if !m.spinner.running {
			m.spinner.begin(time.Now(), m.thinkingLabel())
		}
	}
	switch snap.Operation {
	case agenthost.OpPrompt, agenthost.OpAutoCompact:
		// A run (not a manual maintenance command) owns the session, so no manual
		// /compact or /rebuild is in flight: a stale flag must not survive.
		m.manualMaintInFlight = false
		if !m.running {
			m.running = true
			beginSpinner()
		}
		if snap.Operation == agenthost.OpAutoCompact {
			m.beginAutomaticCompact(snap.Gate.Attempt)
			m.compacting.lastErr = snap.Gate.LastErr
			m.spinner.pin(compactingSpinnerLabel(snap.Gate.Attempt))
		} else {
			m.spinner.unpin()
		}
	case agenthost.OpCompactAttempt:
		m.running = true
		// The host reports a compaction attempt in flight: its RunID=="" progress
		// frames belong to it, so accept them.
		m.manualMaintInFlight = true
		if !m.compacting.active {
			m.beginCompact()
		}
		m.compacting.automatic = false
		if snap.Gate.Attempt > 0 {
			m.compacting.attempt = snap.Gate.Attempt
		}
		m.compacting.lastErr = snap.Gate.LastErr
		beginSpinner()
		m.spinner.pin(compactingSpinnerLabel(m.compacting.attempt))
	case agenthost.OpAttemptsBetween:
		// The sticky gate between attempts: nothing is in flight, so the spinner
		// stops, but the session is still gated and the composer must stay in the
		// waiting-for-retry state.
		m.running = false
		// Nothing is in flight between attempts, so no progress frame belongs to a
		// live manual attempt.
		m.manualMaintInFlight = false
		m.spinner.unpin()
		m.spinner.stop()
		m.compacting.active = true
		m.compacting.automatic = false
		m.compacting.attempt = snap.Gate.Attempt
		if m.compacting.attempt < 1 {
			m.compacting.attempt = 1
		}
		m.compacting.lastErr = snap.Gate.LastErr
	case agenthost.OpReload, agenthost.OpAutoReload:
		m.manualMaintInFlight = false
		m.running = true
		beginSpinner()
		m.spinner.pin("Reloading configuration")
	case agenthost.OpRebuild:
		// The host reports a rebuild in flight: its fallback summarization streams
		// RunID=="" progress frames, so accept them.
		m.manualMaintInFlight = true
		m.running = true
		beginSpinner()
		m.spinner.pin("Preparing conversation context")
	case agenthost.OpMCP:
		m.manualMaintInFlight = false
		m.running = true
		beginSpinner()
		m.spinner.pin("Switching MCP server")
	case agenthost.OpFetch, agenthost.OpNewResume:
		m.manualMaintInFlight = false
		m.running = true
		beginSpinner()
	default:
		// The host is idle: the refusal came from a report window or a /sh holding
		// the shell, neither of which turns the spinner. Drop the busy indicators
		// the refused command raised, unless a gate is still active.
		if snap.Gate.Active {
			m.running = false
			m.spinner.unpin()
			m.spinner.stop()
			m.compacting.active = true
			m.compacting.automatic = false
			m.compacting.attempt = snap.Gate.Attempt
			if m.compacting.attempt < 1 {
				m.compacting.attempt = 1
			}
			m.compacting.lastErr = snap.Gate.LastErr
			break
		}
		m.running = false
		m.manualMaintInFlight = false
		m.spinner.unpin()
		m.spinner.stop()
		m.compacting = compactState{}
	}
}

// refreshStatusCounts re-reads the inventory the status bar summarizes — how many
// skills the session loaded and how many MCP servers are active of how many
// configured — and pushes it into the bar. Both can change after assembly (a
// reload rebinds the session's skills and MCP manager; an MCP switch reconnects
// servers), so this is called wherever that could have happened. It reads the same
// sources the /skill and /mcp drawers list, so the bar's counts and their drawers
// cannot disagree.
func (m *Model) refreshStatusCounts() {
	m.statusBar.SetSubagents(m.subagents.active())
	m.statusBar.SetSkills(len(m.availableSkills()))
	statuses := m.mcpStatuses()
	active := 0
	for _, st := range statuses {
		if st.Active {
			active++
		}
	}
	m.statusBar.SetMCP(active, len(statuses))
}

// Init implements tea.Model. It kicks off the async git probe so the status bar
// can show the branch/dirty state as soon as it resolves; the alt-screen is
// requested declaratively via the AltScreen field on the View returned by View.
// It also arms the diagnostic drain, so a message queued during assembly (before
// the first frame) is rendered instead of lost.
//
// It also arms the host-side readers: waitHostEvent pulls the next frame from
// the host's event channel and waitAsk the next question batch. Both re-arm
// themselves from Update, so this is the only place either chain starts. A
// remote adapter's rebuild snapshot needs no reader of its own: its in-band
// RebuildReady frame arrives through waitHostEvent (see resync.go).
func (m Model) Init() tea.Cmd {
	return tea.Batch(fetchGitCmd(m.cwd), m.input.Focus(), waitDiag(m.diags), m.waitHostEvent(), m.waitAsk(), func() tea.Msg {
		return tea.RequestBackgroundColor()
	})
}

// Update implements tea.Model. It tracks the terminal size, drives the minimal
// input line, starts runs on submit, and pumps bridged run events into the
// transcript and status bar. It quits on the standard exit keys (Ctrl+C /
// Ctrl+D).
//
// The frame clock is armed here, after every message, from the resulting state.
// That makes it impossible for a spinner that started on any path — a host
// RunStarted frame, an ask, a slash command, a compaction retry — to paint once
// and then freeze because that particular handler forgot to return a tick. One
// in-flight tick at a time (spinnerArmed) also stops self-sustaining handlers
// and begin paths from spawning duplicate chains.
func (m Model) Update(msg tea.Msg) (next tea.Model, cmd tea.Cmd) {
	defer func() {
		mm, ok := next.(Model)
		if !ok {
			return
		}
		mm.reconcileComposerFullscreen()
		if tick := mm.ensureFrameClock(); tick != nil {
			if cmd == nil {
				cmd = tick
			} else {
				cmd = tea.Batch(cmd, tick)
			}
		}
		next = mm
	}()
	// One measurement per tea message: with a delta arriving every few
	// milliseconds, the time Update spends (dominated by the transcript reflow it
	// triggers) is what determines whether the interface keeps up with the stream.
	defer perf.Span("tui.update")()
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		if m.input.Fullscreen() {
			// Width first: the hint bar's row count (and therefore the text area
			// height) depends on how wide the terminal is.
			m.input.SetWidth(msg.Width)
			m.input.SetFullHeight(m.fullscreenRows(m.bottomChrome(0)))
		}
		m.relayout()
		return m, nil

	case gitInfoMsg:
		m.statusBar.SetGit(msg)
		// The files drawer lists the probe's paths, so its height can change with
		// the probe; re-reserve rows while it is the open drawer.
		if m.statusPanel.section == sectionFiles {
			m.relayout()
		}
		return m, nil

	case tea.BackgroundColorMsg:
		// Feed the terminal's real background to the Markdown renderer so glamour
		// picks a matching light/dark palette WITHOUT issuing its own terminal
		// query (which would leak its reply into the input — see SetMarkdownDark).
		// Drop the transcript's cached renders and re-flow so every already
		// finalized assistant block re-renders in the right palette.
		SetMarkdownDark(msg.IsDark())
		m.transcript.invalidateRenders()
		m.transcript.reflow()
		return m, nil

	case tea.MouseWheelMsg:
		// The fullscreen viewer owns the whole mask, so the wheel scrolls its own
		// bounded body and nothing behind it (spec §8.8/§8.9).
		if m.inspectorFullscreenVisible() {
			switch msg.Button {
			case tea.MouseWheelUp:
				m.inspectorScroll("wheelUp")
			case tea.MouseWheelDown:
				m.inspectorScroll("wheelDown")
			}
			return m, nil
		}
		// While the /model chooser is up it owns the selection, so the wheel walks
		// its rows exactly like ↑/↓ instead of scrolling the transcript behind it.
		if !m.running && m.modelPicker.active {
			switch msg.Button {
			case tea.MouseWheelUp:
				m.modelPicker.moveUp()
			case tea.MouseWheelDown:
				m.modelPicker.moveDown()
			}
			return m, nil
		}
		// With a drawer open, the wheel over the drawer or the bar scrolls the
		// drawer's own window: the pointer says which list the user means. The
		// sub-agent drawer has no independent scroll offset (its window follows
		// the selected row), so the wheel moves that selection the way ↑/↓ do.
		if m.statusPanel.open() && m.pointerOverStatusPanel(msg.X, msg.Y) {
			switch msg.Button {
			case tea.MouseWheelUp:
				m.scrollStatusPanel(-1)
			case tea.MouseWheelDown:
				m.scrollStatusPanel(1)
			}
			return m, nil
		}
		if m.subagents.panelOpen && m.pointerOverSubagentDrawer(msg.X, msg.Y) {
			cmd := m.wheelSubagentDrawer(msg.Button)
			m.relayout()
			return m, cmd
		}
		// Mouse-wheel scrolling reaches the transcript viewport whether idle or
		// running, so history stays scrollable with the wheel — not just PgUp/PgDn.
		// The viewport (MouseWheelEnabled by default) turns the wheel event into a
		// scroll; enabling MouseModeCellMotion in View is what makes the terminal
		// deliver these events under the alt-screen at all.
		cmd := m.transcript.update(msg)
		m.sel = selection{}
		return m, cmd

	case tea.MouseClickMsg:
		// A left press on the scrollbar column grabs the thumb (jump + drag). A left
		// press anywhere else begins a text selection at that cell, replacing any
		// prior one; a bare click (no drag) leaves it empty so it clears the old
		// highlight without starting a copyable range.
		if msg.Button == tea.MouseLeft {
			// A fullscreen viewer owns the whole mask: a click selects nothing,
			// starts no scrollbar drag and never toggles a card behind it (spec §8.5).
			if m.inspectorFullscreenVisible() {
				m.sel = selection{}
				m.pressedTarget = rowTarget{}
				m.draggingScrollbar = false
				return m, nil
			}
			if id, ok := m.subagentStatusRowAt(msg.Y); ok && msg.X >= 0 && msg.X < m.contentWidth() {
				m.sel = selection{}
				var cmd tea.Cmd
				if m.inspector.mode == inspectorPreview && m.inspector.targetID == id {
					cmd = m.closeInspector(retireObserved)
				} else {
					cmd = m.openSubagentPreview(id)
				}
				m.relayout()
				return m, cmd
			}
			// A click anywhere on the preview drawer opens the fullscreen viewer
			// (spec §8.7, M-9).
			if m.subagentPreviewAt(msg.Y) {
				m.sel = selection{}
				return m, m.enterInspectorFullscreen()
			}
			if m.onBottomStatusArea(msg.X, msg.Y) {
				// The overflow summary owns its cell but is not a click target.
				m.sel = selection{}
				return m, nil
			}
			if m.onStatusBar(msg.X, msg.Y) {
				// A click on a clickable block toggles its drawer; a click on a
				// display-only block leaves the bar alone. Either way the bar owns the
				// press, so no text selection starts (a stale highlight is dropped).
				m.sel = selection{}
				if section, ok := m.renderedStatusBar().sectionAt(msg.X, m.contentWidth(), m.activeStatusSection()); ok {
					if section == sectionSubagent {
						cmd := m.toggleSubagentPanel()
						m.relayout()
						return m, cmd
					}
					wasOpen := m.statusPanel.open()
					m.statusPanel.toggle(section)
					var cmd tea.Cmd
					if !wasOpen && m.statusPanel.open() && m.subagents.panelOpen {
						cmd = m.closeSubagentPanel()
					}
					m.relayout()
					return m, cmd
				}
				return m, nil
			}
			if row, ok := m.statusPanelRowAt(msg.Y); ok {
				m.sel = selection{}
				return m.activateStatusRow(row)
			}
			if m.onScrollbar(msg.X, msg.Y) {
				m.draggingScrollbar = true
				m.transcript.scrollToRow(msg.Y + m.frameClipDrop())
				return m, nil
			}
			// Remember the block under the press: a click (press+release within a cell)
			// toggles it, while a real drag stays a text selection.
			m.pressedTarget = m.targetAtScreenY(msg.Y)
			m.sel = selection{active: true, dragging: true, anchor: point{msg.X, msg.Y}, cursor: point{msg.X, msg.Y}}
			return m, nil
		}
		return m, nil

	case tea.MouseMotionMsg:
		// While the thumb is grabbed, vertical motion drags it regardless of the
		// cursor's column. Otherwise motion extends the text selection, but only
		// while the button is still down: cell-motion mode reports hovering too, and
		// letting a finished selection follow the pointer painted stray highlights
		// (and turned a bare click into a selection on the next mouse move).
		if m.draggingScrollbar {
			m.transcript.scrollToRow(msg.Y + m.frameClipDrop())
			return m, nil
		}
		if m.sel.dragging {
			m.sel.cursor = point{msg.X, msg.Y}
		}
		return m, nil

	case tea.MouseReleaseMsg:
		m.draggingScrollbar = false
		if m.sel.dragging {
			m.sel.cursor = point{msg.X, msg.Y}
			m.sel.dragging = false
		}
		// A click flips the block under the press, so anything in the history can be
		// opened and closed — not just the newest card. A thinking block is a click
		// target of its own; a tool card is selected (highlighted) besides being
		// toggled, so Ctrl+O keeps acting on it. The tolerance in clicked() keeps a
		// jittery click from being mistaken for a drag.
		if m.sel.clicked() {
			pressed := m.pressedTarget
			m.pressedTarget = rowTarget{}
			m.sel = selection{}
			switch pressed.role {
			case roleThinking:
				if pressed.id != "" {
					if m.selectedCardID != "" {
						m.clearCardSelection()
					}
					m.toggleThinking(pressed.id)
					return m, nil
				}
			case roleTool:
				if pressed.id != "" && m.selectCard(pressed.id) {
					m.toggleSelectedCard()
					return m, nil
				}
			}
			// A click that hits nothing collapsible drops the card selection, which is
			// how the keyboard target is reset.
			if m.selectedCardID != "" {
				m.clearCardSelection()
				m.transcript.reflow()
			}
			return m, nil
		}
		m.pressedTarget = rowTarget{}
		return m, nil

	case tea.PasteMsg:
		// Bracketed paste (e.g. Cmd+V / right-click paste): the terminal delivers
		// the whole clipboard payload as one message. A multi-line paste is
		// collapsed to a compact placeholder (expanded at submit); a single-line
		// paste is inserted verbatim. The composer remains editable during a run.
		return m.handlePaste(msg.Content)

	case tea.ClipboardMsg:
		// OSC52 clipboard read reply (from tea.ReadClipboard on Ctrl+V / Cmd+V).
		// Route through the same collapse-or-insert path as bracketed paste.
		return m.handlePaste(msg.Content)

	case clipboardImageMsg:
		// Reply to a Ctrl+V / Cmd+V image-read attempt. With an image, drop an
		// "[Image #N]" placeholder (expanded to an @image reference at submit); with
		// none, fall back to a normal OSC52 text read so plain-text paste still works.
		if msg.ok {
			return m.handleImagePaste(msg.path)
		}
		return m, tea.ReadClipboard

	case tea.KeyPressMsg:
		return m.handleKey(msg)

	case sessionListMsg:
		// The stored-session list for /resume finished loading off the tea loop:
		// open the picker overlay (or report why nothing can be resumed).
		return m.applySessionList(msg)

	case hostEventMsg:
		// One frame from the host's event channel (spec-tui-host-split §4.1). The
		// model translates it into its own message and lets the existing case
		// handle it, so the rendering state machines stay in one place and the wire
		// type is the host's.
		return m.handleHostEvent(msg.ev)

	case toolViewMsg:
		// One view frame from a call's attachment (spec §4.9). Both the "call
		// still alive?" and the sequence checks re-arm the reader: a frame that
		// arrived after the call ended must not start a read on the dead handle
		// (that would block forever on a nil channel), while an out-of-order frame
		// is only this frame to drop.
		att, alive := m.attachments[msg.callID]
		if !alive {
			return m, nil
		}
		if msg.frame.Seq <= m.lastSeq[msg.callID] {
			return m, waitToolView(msg.callID, att.Views)
		}
		m.lastSeq[msg.callID] = msg.frame.Seq
		m.renderToolView(msg.callID, msg.frame)
		return m, waitToolView(msg.callID, att.Views)

	case toolViewsClosedMsg:
		// The stream closed: the call ended, this front-end detached, or the host
		// closed. Everything about the attachment goes through the one cleanup
		// point, so the focus stack cannot keep a dead call.
		m.dropAttachment(msg.callID)
		return m, nil

	case questionAskedMsg:
		// The question tool is blocked on the run goroutine until the operator
		// answers: show the batch, make the composer the free-text field, and keep
		// draining the run so the spinner and cancel path stay live.
		if m.ask != nil || m.permission != nil {
			// There is one panel slot. The reader is not re-armed while a panel
			// is open, so a second batch stays buffered on askCh; if one arrives
			// anyway, keep the open panel rather than overwriting its reply
			// channel and orphaning the blocked tool.
			return m, nil
		}
		m.ask = newAskPrompt(msg.questions, msg.reply)
		m.input.Clear()
		m.menu.close()
		m.spinner.pin("Waiting for your answer")
		m.relayout()
		// The ask reader is re-armed when this panel closes (submitAnswers,
		// cancelAsk, or a run end): a second batch waits in askCh until the
		// operator has finished the one on screen, which is the single-panel
		// contract the host's Prompter relies on.
		return m, m.input.Focus()

	case permissionAskedMsg:
		// A side-effect tool is blocked in the permission gate until the operator
		// answers. The panel shares the one modal operator slot with the ask
		// panel: if a question is already up, leave the permission request on the
		// channel (the reader is not re-armed while a panel is open) so nothing
		// overwrites a blocked request's reply channel.
		if m.ask != nil || m.permission != nil {
			return m, nil
		}
		m.permission = newPermissionPrompt(msg.req, msg.reply, msg.settled)
		m.menu.close()
		m.spinner.pin("Waiting for permission")
		m.relayout()
		return m, waitPermissionSettled(msg.settled)

	case permissionSettledMsg:
		// The host side returned without an answer (timeout, cancel, run end), so
		// the prompt on screen can no longer do anything: close it and re-arm the
		// reader for whatever comes next.
		return m.settlePermission(msg)

	case spinnerTickMsg:
		// Children outlive one foreground stream (background ones outlive every run).
		// Poll the registry's immutable digests on this existing frame clock; a
		// settled row is retired and relaid out here, including while idle. Any
		// startup row whose grace expired without ever reporting is swept on the
		// same tick (spec §8.4).
		m.spinnerArmed = false
		_, refreshCmd := m.refreshLiveChildren()
		beforeSweep := m.subagents.active()
		sweepCmd := m.retireUnregisteredRows()
		if m.subagents.active() != beforeSweep {
			m.relayout()
		}
		inspectCmd := m.inspectorCheckTick()
		if !m.running && m.subagents.active() == 0 && !m.inspectorNeedsClock() {
			return m, tea.Batch(refreshCmd, sweepCmd, inspectCmd)
		}
		if m.running || m.subagents.active() > 0 {
			m.spinner.advance()
		}
		// Queue drains happen on the run goroutine; refresh the visible pending
		// preview on the UI clock without sharing mutable queue storage.
		m.relayout()
		return m, tea.Batch(refreshCmd, sweepCmd, inspectCmd)

	case thinkingDeltaMsg:
		// Reasoning streams as a dim, capped block above the answer. It is not
		// echoed to a remote viewer: the client shows the answer, not the model's
		// internal deliberation.
		m.applyThinkingDelta(msg.text)
		return m, m.waitHostEvent()

	case textDeltaMsg:
		m.applyTextDelta(msg.delta)
		return m, m.waitHostEvent()

	case turnEndMsg:
		m.transcript.finalizeTurn(msg.msg)
		// Fold the settled turn into the context readout: a provider usage block
		// replaces the running estimate, otherwise the assistant text (plus the
		// tool results) is estimated and added. This is the fine-grained update the
		// bar was missing — it lands once per turn, not once per run.
		m.ctxMeter.observeTurn(msg.msg, msg.results)
		m.statusBar.SetContext(m.contextView())
		// Surface a failed or empty turn so a provider/API error is never silent.
		// The loop delivers request failures (e.g. a 4xx from the endpoint) as a
		// terminal assistant message with stopReason error/aborted via TurnEndEvent
		// — not as the run's result error (runEndMsg.err) — so without this check
		// the TUI would finalize an empty turn and return to the prompt with no
		// output at all. Mirrors the headless driver and the line-based REPL.
		switch msg.msg.StopReason {
		case agentcore.StopReasonError:
			reason := strings.TrimSpace(msg.msg.ErrorMessage)
			if reason == "" {
				reason = "the provider returned an error with no message"
			}
			m.transcript.addSystem("error: " + reason)
		case agentcore.StopReasonAborted:
			m.transcript.addSystem("error: aborted")
		default:
			// A turn that ends cleanly (end_turn) but produced no text, no thinking,
			// and no tool calls means the endpoint accepted the request but sent back
			// nothing usable (e.g. a 200 whose body was not in the wire format this
			// protocol expects). Note it instead of showing nothing.
			if len(msg.msg.Content) == 0 && len(msg.results) == 0 {
				m.transcript.addSystem("note: empty response from the model (no content). " +
					"Check that --model, --base-url and --protocol match the same provider.")
			}
		}
		return m, m.waitHostEvent()

	case toolStartMsg:
		return m, tea.Batch(m.waitHostEvent(), m.applyToolStart(msg.id, msg.name, msg.input, msg.rawArgs))

	case subagentProgressMsg:
		// Activity-boundary snapshots keep the wire cheap; per-token detail comes
		// from the live registry on the frame clock. observe also creates a row for
		// a late/out-of-order first event and ignores settled ids (SPEC 5.4).
		if msg.id != "" {
			if m.everLive == nil {
				m.everLive = make(map[string]bool)
			}
			m.everLive[msg.id] = true
			if m.inspector.targetID == msg.id && m.inspector.terminalErr == subagentNotRegisteredMsg {
				m.inspector.terminalErr = ""
				m.inspector.starting = time.Time{}
			}
		}
		if m.subagents.observe(agentcore.SubAgentProgressEvent{
			ToolCallID: msg.id, Description: msg.desc, Activity: msg.activity,
			Tokens: msg.tokens, Blocks: msg.blocks, StartedAt: msg.startedAt,
		}, time.Now()) {
			m.relayout()
		}
		return m, m.waitHostEvent()

	case subagentDoneMsg:
		// The terminal event is live evidence even when registration and settlement
		// fit between two snapshots. Route every removal through the inspector seam.
		if msg.id != "" {
			if m.everLive == nil {
				m.everLive = make(map[string]bool)
			}
			m.everLive[msg.id] = true
		}
		before := m.subagents.active()
		retireCmd := m.onSubagentRetired(msg.id, retireObserved)
		if m.subagents.active() != before {
			m.relayout()
		}
		return m, tea.Batch(m.waitHostEvent(), retireCmd)

	case toolEndMsg:
		retireCmd := m.applyToolEnd(msg.id, msg.ok, msg.result, msg.details)
		return m, tea.Batch(m.waitHostEvent(), retireCmd)

	case subagentTranscriptMsg:
		// The inspector's response envelope: identity is validated against the
		// single in-flight request, so a late or switched-away answer is dropped
		// without touching any state (spec §8.2).
		return m, m.handleSubagentTranscriptMsg(msg)

	case subagentIndexMsg:
		// One asynchronously counted row-count batch for the fullscreen viewer.
		return m, m.handleSubagentIndexMsg(msg)

	case telemetryMsg:
		// Adopt the run-end summary (authoritative: the loop computed it from the
		// settled context after any compaction) into the context readout. The host
		// has already folded the same event into the session's telemetry holder
		// (inside stateMu, where the holder is safe), so /status sees it without
		// the UI doing anything.
		m.ctxMeter.observeTelemetry(msg.ev)
		m.statusBar.SetContext(m.contextView())
		return m, m.waitHostEvent()

	case compactionStartMsg:
		// A new attempt starts: discard any partial output an earlier attempt (or a
		// superseded manual compaction) left in the live compaction area.
		m.transcript.clearCompactionStreaming()
		m.beginAutomaticCompact(msg.attempt)
		// The loop is summarizing again. It re-emits this per attempt, so the label
		// carries the counter rather than restarting at "compacting" each time: a
		// summarizer that is failing shows a climbing attempt number, which is the
		// difference between "still working" and "wedged".
		m.spinner.pin(compactingSpinnerLabel(msg.attempt))
		return m, m.waitHostEvent()

	case compactionMsg:
		// Either way — an intermediate retry report or the final result — the live
		// partial output is discarded: the retry starts from a clean area, and the
		// final result is shown as the compaction card.
		m.transcript.clearCompactionStreaming()
		if msg.ev.Retrying {
			// Provider-held compaction suspension: there is no automatic retry.
			// Keep the session in compaction mode as a waiting-for-retry state
			// (automatic=false) so runEndMsg does not clear it and Enter /compact
			// performs the explicit operator retry. Local and remote share this
			// path through the wire retrying field.
			m.spinner.unpin()
			m.spinner.stop()
			m.compacting = compactState{
				active:    true,
				attempt:   msg.ev.Attempt,
				lastErr:   msg.ev.ErrorMessage,
				automatic: false,
			}
			if m.compacting.attempt < 1 {
				m.compacting.attempt = 1
			}
			m.transcript.addSystem("compaction paused: " + msg.ev.ErrorMessage + " (context left unchanged · Enter or /compact retries)")
			m.addCompactionCard(msg.ev)
			return m, m.waitHostEvent()
		}
		m.spinner.unpin()
		if msg.ev.ErrorMessage != "" {
			// A final failure: the loop is done trying, so the failure is reported
			// once, in the same warn-card shape a manual attempt uses — and the gate
			// is released. Auto-compaction's retries belong to the loop; with the
			// loop out of retries nothing would ever resolve the gate, and every
			// later prompt would queue behind a run that no longer exists. The next
			// turn re-checks the budget and compacts again if it is still over.
			m.transcript.addSystem("compaction failed: " + msg.ev.ErrorMessage + " (context left unchanged)")
			m.addCompactionCard(msg.ev)
			m.endCompact()
			return m, m.waitHostEvent()
		}
		m.endCompact()
		// The context just shrank: reflect the loop's post-compaction count right
		// away instead of waiting for the run-end telemetry.
		m.ctxMeter.observeCompaction(msg.ev)
		m.statusBar.SetContext(m.contextView())
		m.addCompactionCard(msg.ev)
		return m, m.waitHostEvent()

	case compactionProgressMsg:
		// A compaction's summarization stream: write the cumulative snapshot into the
		// transcript's dedicated live compaction area, which is separate from a
		// normal turn's streaming assistant/thinking blocks, then keep reading frames.
		// handleHostEvent has already gated the RunID=="" (manual) case, so anything
		// reaching here belongs to a live attempt — a message injected directly by a
		// test is the one path that bypasses that gate.
		m.transcript.setCompactionProgress(msg.thinking, msg.text)
		return m, m.waitHostEvent()

	case slashDoneMsg:
		return m.applySlashDone(msg)

	case diagMsg:
		return m.handleDiag(msg)

	case reloadDoneMsg:
		// A config reload finished (explicit /reload or the automatic pickup before a
		// turn): clear the spinner, apply the new assembly on the UI goroutine, report
		// what changed, and start the turn that was waiting for it.
		if msg.err != nil && errors.Is(msg.err, agenthost.ErrBusy) {
			// Another operation still owns the session, so the host refused the
			// reload without touching the configuration. The command cleared the
			// busy indicators on its way in; restore them from the host snapshot
			// instead of reporting a run that is still in flight as ended.
			m.recoverBusyDisplay()
			m.transcript.addSystem(m.slashErrorMessage(msg.err))
			m.relayout()
			if msg.startPrompt != "" {
				return m.startPrompt(msg.startPrompt)
			}
			return m, nil
		}
		m.spinner.unpin()
		m.spinner.stop()
		m.running = false
		if msg.err != nil {
			m.transcript.addSystem("config reload failed: " + msg.err.Error() + " (still using the previous configuration)")
		} else if msg.res != nil {
			// The host has already applied the reload (tools, prompt, hooks, skills,
			// MCP, the configuration generation and the slash catalog); the UI only
			// has to catch up on what it caches.
			if len(m.selectedSkills) > 0 {
				// Skills may have been added or removed by the reload: drop chips that
				// no longer resolve (arguments included) so the next message never
				// claims a skill that is gone.
				kept := m.selectedSkills[:0]
				for _, sel := range m.selectedSkills {
					if m.h == nil {
						continue
					}
					if _, ok := m.h.SkillDetail(sel.Name); ok {
						kept = append(kept, sel)
					}
				}
				m.selectedSkills = kept
			}
			for _, line := range msg.res.Summary {
				m.transcript.addSystem(line)
			}
			m.commands = m.commandsOfHost()
			m.syncFromSnapshot()
			m.syncContextWindow()
			// The reload swapped skills and the MCP manager: refresh what the bar
			// summarizes and the drawers list.
			m.refreshStatusCounts()
		}
		m.relayout()
		if msg.startPrompt != "" {
			return m.startPrompt(msg.startPrompt)
		}
		return m, nil

	case mcpToggleDoneMsg:
		// An MCP switch finished. Apply it to the live session first (re-advertise
		// exactly the active servers' tools), then refresh the picker's rows and
		// report the status. Both the picker's Space toggle and the textual
		// "/mcp <server> on|off" form mark the model running for the duration, so
		// ending the busy state here is always correct — unless the host refused
		// the switch as busy, in which case the run (or other operation) that owns
		// the session is still in flight and its indicators must stay up.
		if msg.err != nil && errors.Is(msg.err, agenthost.ErrBusy) {
			m.recoverBusyDisplay()
			if msg.name != "" {
				delete(m.mcpPicker.pending, msg.name)
			}
			m.transcript.addSystem(m.slashErrorMessage(msg.err))
			m.refreshStatusCounts()
			if m.mcpPicker.active {
				m.mcpPicker.setStatuses(m.mcpStatuses())
			}
			focus := m.input.Focus()
			m.relayout()
			return m, focus
		}
		m.spinner.unpin()
		m.spinner.stop()
		m.running = false
		if msg.name != "" {
			delete(m.mcpPicker.pending, msg.name)
		}
		// The host's SetMCP already realigned the tool set and published the new
		// status, so the bar and the drawer follow the snapshot.
		m.refreshStatusCounts()
		if m.mcpPicker.active {
			m.mcpPicker.setStatuses(m.mcpStatuses())
		}
		if msg.message != "" {
			m.transcript.addSystem(msg.message)
		}
		focus := m.input.Focus()
		m.relayout()
		return m, focus

	case compactDoneMsg:
		// One manual /compact attempt reported. The attempt is no longer in flight,
		// so any RunID=="" progress frame that arrives after this reply is dropped
		// rather than allowed to resurrect the live compaction blocks.
		m.manualMaintInFlight = false
		// Compaction is sticky: a failed or aborted attempt is NOT an exit from the
		// compacting state — the context is still over budget, so the next thing the
		// operator could type would go into a conversation the model cannot fit. The
		// attempt ends (spinner off, no run in flight) but the state stays on,
		// waiting for Enter to retry or for one of the exits.
		//
		// The live compaction output is dropped here — unless the host refused this
		// attempt as ErrBusy. A refused attempt never produced, and never owned, any
		// progress: the live blocks that are up belong to whatever really owns the
		// session (typically an automatic compaction inside a running turn), so
		// clearing them would blank a stream that is still going. Success, a no-op
		// and a genuine failure all own the stream and clear it.
		if !errors.Is(msg.err, agenthost.ErrBusy) {
			m.transcript.clearCompactionStreaming()
		}
		m.spinner.unpin()
		m.spinner.stop()
		m.running = false
		if msg.err != nil {
			if errors.Is(msg.err, agenthost.ErrBusy) {
				// The host refused the attempt because another operation owns the
				// session (a run, a report window, a shell command). Nothing is
				// compacting, so the sticky gate must not stay up: a gate with no
				// attempt behind it would lock the composer and offer retries that
				// can only be refused again. End it and restore whatever the host
				// snapshot says is really in flight.
				m.endCompact()
				m.recoverBusyDisplay()
				m.transcript.addSystem(m.slashErrorMessage(msg.err))
				m.relayout()
				return m, nil
			}
			m.compacting.active = true
			// An attempt always has a number: a report that arrives without a
			// preceding beginCompact (a replayed or directly injected message) is
			// still the first attempt, not "attempt 0".
			if m.compacting.attempt < 1 {
				m.compacting.attempt = 1
			}
			m.compacting.lastErr = msg.err.Error()
			m.transcript.addSystem(fmt.Sprintf("compaction failed (attempt %d): %s (context left unchanged; Enter retries, Esc quits)",
				m.compacting.attempt, msg.err.Error()))
			m.relayout()
			return m, nil
		}
		// Success ends the state (as does "nothing to fold": either way the reason
		// it existed is settled).
		m.endCompact()
		m.transcript.addSystem(strings.TrimRight(msg.summary, "\n"))
		if msg.applied {
			// Same folding as a live CompactionEvent: the readout collapses to the
			// loop's post-compaction count, and the checkpoint becomes a card so the
			// operator can read what replaced the folded turns.
			m.ctxMeter.observeCompaction(msg.ev)
			m.statusBar.SetContext(m.contextView())
			m.addCompactionCard(msg.ev)
			// The host persisted the compacted context before returning (that is what
			// SaveWarning reports); a failure is surfaced without masking the result.
			if msg.saveWarning != nil {
				m.transcript.addSystem("Session save failed: " + msg.saveWarning.Error())
			}
		}
		// Compact settles the slot and then may resume a queued prompt before it
		// returns, so RunStarted can already have arrived by the time this reply
		// lands. Re-derive the busy display from the host snapshot instead of
		// assuming idle: clearing a live run's spinner here would make Esc quit
		// instead of interrupt.
		if m.h != nil {
			m.recoverBusyDisplay()
		} else {
			m.spinner.stop()
			m.running = false
		}
		m.relayout()
		// No frame reader is armed here. A queued prompt resumed by the host does
		// arrive as a RunStarted frame, but the chain that will deliver it is
		// already armed (Init armed it, and every frame re-arms it): this message
		// is a tea reply to an off-loop /compact call, not part of that chain.
		// Arming here would leave a second reader racing the first for every
		// later frame — frames would be delivered out of order, and each /compact
		// would add one more permanent reader.
		return m, nil

	case rebuildDoneMsg:
		// A manual /rebuild finished: the no-checkpoint fallback streams a
		// summarization call, so any live compaction output is discarded here too,
		// and the operation is no longer in flight — a trailing RunID=="" progress
		// frame is dropped instead of re-creating the live blocks. A rebuild the
		// host refused as ErrBusy owned no stream (an automatic compaction or a run
		// holds the session), so its live blocks are left alone, exactly as in
		// compactDoneMsg.
		m.manualMaintInFlight = false
		if !errors.Is(msg.err, agenthost.ErrBusy) {
			m.transcript.clearCompactionStreaming()
		}
		// Clear the pinned "Preparing conversation
		// context…" spinner (no run is pumping, so stop it and drop out of the
		// running state) and report the outcome. The host already applied the
		// rebuilt messages on success and flagged them for the next persist (its
		// binding's compacted cursor), so the rewritten context is what the next
		// save writes.
		m.spinner.unpin()
		m.spinner.stop()
		m.running = false
		if msg.err != nil {
			if errors.Is(msg.err, agenthost.ErrBusy) {
				m.recoverBusyDisplay()
				m.transcript.addSystem(m.slashErrorMessage(msg.err))
				m.relayout()
				return m, nil
			}
			m.transcript.addSystem("rebuild failed: " + msg.err.Error() + " (context left unchanged)")
		} else {
			// The rebuild replaced the message list in place while no run was
			// pumping, so re-seed the context readout from it (it shrank).
			m.seedContextMeter()
			m.transcript.addSystem(msg.summary)
			// A rebuild is a compaction by another route: it collapses the prefix
			// into a checkpoint. Show that checkpoint as the same card a compaction
			// produces, so /rebuild reports what it collapsed the history into.
			if msg.body != "" {
				m.addRebuildCard(msg.summary, msg.body)
			}
		}
		m.relayout()
		return m, nil

	case runEndMsg:
		// The run is over, so an automatic compaction's live partial output (if the
		// run was interrupted mid-summary) must not outlive it.
		m.transcript.clearCompactionStreaming()
		// End the run state the shared way: release a blocked asker with the
		// answers its panel holds, deny and close a permission panel, drop the
		// running flag and park the spinner. The transcript lines below are the
		// only part a rebuild must not copy — a snapshot carries no error.
		hadPanel := m.endRunState()
		// Rows are keyed by the id the child's registry entry uses. Anything the
		// live registry no longer reports is settled and must be dropped; a
		// background child that outlives this run stays.
		_, refreshCmd := m.refreshLiveChildren()
		sweepCmd := m.retireUnregisteredRows()
		// An automatic compaction belongs to the run loop that owns it: the loop
		// retries on its own, so a run that has ended ends the gate too — whether it
		// settled cleanly (the no-op path emits a start and no completion event) or
		// was interrupted mid-attempt. A gate left on past the run has nothing left
		// to resolve it: startNextQueuedPrompt refuses, so every later prompt would
		// sit in the queue forever and the composer would look dead. A manual
		// /compact keeps its sticky retry loop, because the TUI owns that one.
		if m.compacting.active && m.compacting.automatic {
			if msg.err != nil && m.compacting.lastErr == "" {
				m.transcript.addSystem("compaction was interrupted before it finished (context left unchanged)")
			}
			m.endCompact()
		}
		if msg.err != nil {
			m.transcript.addSystem("Run ended: " + msg.err.Error())
		}
		// The host persisted the run's tail before emitting Done, and a failed save
		// arrived as its own warning: a save that failed is not a reason the run
		// failed, so it is reported beside the answer.
		if msg.saveWarning != nil {
			m.transcript.addSystem("Session save failed: " + msg.saveWarning.Error())
		}
		// Re-seed the readout from the host's settled usage: the run goroutine is
		// done, so the snapshot's figure is the final one (it also covers runs whose
		// provider never reported usage).
		m.seedContextMeter()
		m.relayout()
		// Re-probe git since a run may have changed the working tree. The next
		// queued prompt, if any, starts from the host (its RunStarted is a frame), so
		// there is nothing to schedule here. If this run ended with an ask panel
		// open, its reader was paused, so re-arm it for the next question and give
		// the composer the keyboard back.
		cmds := []tea.Cmd{fetchGitCmd(m.cwd), m.waitHostEvent(), refreshCmd, sweepCmd}
		cmds = append(cmds, m.resumeOperatorInput(hadPanel)...)
		return m, tea.Batch(cmds...)

	}
	return m, nil
}

// handleKey processes a key press. It resolves the keys the shell owns —
// two-stage interrupt/quit, prompt submit, transcript scrolling — and delegates
// everything else (character entry, in-buffer cursor movement, Shift+Enter
// newline) to the input editor while idle. Keys are matched via KeyPressMsg
// .String() so the mapping is terminal-independent.
func (m Model) handleKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	m.reconcileComposerFullscreen()
	// D2 places fullscreen-inspector navigation here, after all blocking layers
	// and before drawer/preview/status selection. No inspector keys are consumed
	// by D1's preview-only stub.
	// A pending question batch is a blocking request from a tool inside the run:
	// nothing else can proceed until it is answered or cancelled, so its panel
	// owns the keyboard ahead of every other mode, including the compacting gate.
	// Checking it first keeps Esc cancelling the question instead of falling
	// through to a gate whose "Esc quits" branch would exit the program.
	if m.ask != nil {
		return m.handleAskKey(msg)
	}
	// A pending permission request is the same kind of blocking reverse request:
	// the side-effect tool is parked in the permission gate until the operator
	// answers, so the panel owns the keyboard ahead of every other mode. It is
	// checked before the compacting gate for the same reason as ask: Esc must
	// deny the request, not fall through to a "Esc quits" branch.
	if m.permission != nil {
		return m.handlePermissionKey(msg)
	}
	// The sticky compacting state owns the keyboard (compactstate.go): the context
	// is over budget until an attempt succeeds, so the only meaningful inputs are
	// a retry, an allowlisted read-only command, and the exits. It is checked
	// before every overlay because a failed attempt leaves the operator sitting in
	// this state rather than idle, and forwarding its keys to the editor is how a
	// prompt would sneak into a conversation that cannot hold one.
	if m.compactingOwnsKeyboard() {
		return m.handleCompactingKey(msg)
	}
	// The /resume picker is modal: while it is open the arrows move the
	// selection, Enter loads the highlighted session, and Esc / Ctrl+C dismiss it
	// (without quitting the program, unlike Ctrl+C with no overlay). Every other
	// key is swallowed so the composer cannot be edited behind the overlay.
	// The /model picker is modal in the same way: ↑/↓ (or Ctrl+P/Ctrl+N, the
	// readline spellings) walk the highlight and wrap at the ends, PgUp/PgDn jump
	// a screenful, Home/End jump to the first/last row, printable characters
	// extend the filter, Backspace removes a filter rune, Enter switches to the
	// highlighted model and Esc / Ctrl+C dismiss it. Every other key is swallowed
	// so the composer cannot be edited behind it.
	if !m.running && m.modelPicker.active {
		switch msg.String() {
		case "up", "ctrl+p":
			m.modelPicker.moveUp()
			return m, nil
		case "down", "ctrl+n":
			m.modelPicker.moveDown()
			return m, nil
		case "pgup":
			m.modelPicker.pageUp()
			return m, nil
		case "pgdown":
			m.modelPicker.pageDown()
			return m, nil
		case "home":
			m.modelPicker.moveHome()
			return m, nil
		case "end":
			m.modelPicker.moveEnd()
			return m, nil
		case "enter":
			return m.submitModelPick()
		case "esc", "ctrl+c":
			m.modelPicker.close()
			m.relayout()
			return m, nil
		case "backspace":
			m.modelPicker.backspaceFilter()
			m.relayout()
			return m, nil
		}
		if msg.Text != "" {
			m.modelPicker.typeFilter(msg.Text)
			m.relayout()
		}
		return m, nil
	}

	// The /skill argument form is the second stage of the picker and owns the
	// keyboard while up: printable text edits the focused field, Tab/arrows move
	// between fields, Enter commits the values onto the chips, Esc returns to the
	// picker with the draft (and what was typed) intact.
	if !m.running && m.skillArgForm.active {
		switch msg.String() {
		case "tab", "down", "ctrl+n":
			m.skillArgForm.move(1)
		case "shift+tab", "up", "ctrl+p":
			m.skillArgForm.move(-1)
		case "left", "ctrl+b":
			m.skillArgForm.left()
		case "right", "ctrl+f":
			m.skillArgForm.right()
		case "home", "ctrl+a":
			m.skillArgForm.home()
		case "end", "ctrl+e":
			m.skillArgForm.end()
		case "backspace":
			m.skillArgForm.backspace()
		case "delete", "ctrl+d":
			m.skillArgForm.deleteForward()
		case "enter":
			return m.submitSkillArgs()
		case "esc", "ctrl+c":
			return m.cancelSkillArgs()
		default:
			if msg.Text != "" {
				m.skillArgForm.insert(msg.Text)
			}
		}
		m.relayout()
		return m, nil
	}

	// The /skill picker is modal: arrows move, Space toggles the highlighted
	// skill, Enter continues to the argument form, Esc discards the draft,
	// printable characters filter. The /mcp picker is modal the same way but
	// toggles immediately: Space switches the highlighted server on/off, Enter and
	// Esc just close it.
	if !m.running && m.skillPicker.active {
		switch msg.String() {
		case "up", "ctrl+p":
			m.skillPicker.move(-1)
			return m, nil
		case "down", "ctrl+n":
			m.skillPicker.move(1)
			return m, nil
		case "pgup":
			m.skillPicker.page(-1)
			return m, nil
		case "pgdown":
			m.skillPicker.page(1)
			return m, nil
		case "home":
			m.skillPicker.selected = 0
			return m, nil
		case "end":
			if n := len(m.skillPicker.filtered); n > 0 {
				m.skillPicker.selected = n - 1
			}
			return m, nil
		case "space":
			m.skillPicker.toggle()
			return m, nil
		case "enter":
			return m.submitSkillPick()
		case "esc", "ctrl+c":
			m.skillPicker.close()
			m.relayout()
			return m, nil
		case "backspace":
			m.skillPicker.backspaceFilter()
			m.relayout()
			return m, nil
		}
		if msg.Text != "" {
			m.skillPicker.typeFilter(msg.Text)
			m.relayout()
		}
		return m, nil
	}

	if !m.running && m.mcpPicker.active {
		switch msg.String() {
		case "up", "ctrl+p":
			m.mcpPicker.move(-1)
			return m, nil
		case "down", "ctrl+n":
			m.mcpPicker.move(1)
			return m, nil
		case "pgup":
			m.mcpPicker.page(-1)
			return m, nil
		case "pgdown":
			m.mcpPicker.page(1)
			return m, nil
		case "home":
			m.mcpPicker.selected = 0
			return m, nil
		case "end":
			if n := len(m.mcpPicker.filtered); n > 0 {
				m.mcpPicker.selected = n - 1
			}
			return m, nil
		case "space":
			return m.toggleMCPAtCursor()
		case "enter", "esc", "ctrl+c":
			m.mcpPicker.close()
			m.relayout()
			return m, nil
		case "backspace":
			m.mcpPicker.backspaceFilter()
			m.relayout()
			return m, nil
		}
		if msg.Text != "" {
			m.mcpPicker.typeFilter(msg.Text)
			m.relayout()
		}
		return m, nil
	}

	if !m.running && m.picker.active {
		switch msg.String() {
		case "up":
			m.picker.moveUp()
			return m, nil
		case "down":
			m.picker.moveDown()
			return m, nil
		case "enter":
			return m.submitSessionPick()
		case "esc", "ctrl+c":
			m.picker.close()
			m.relayout()
			return m, nil
		}
		return m, nil
	}

	// A live tool panel owns the keyboard while one is focused: its keys become
	// opaque input for the tool, and Esc hands the keyboard back to the composer
	// (spec §4.9「键盘归属是前端本地状态」). The global exits, the card navigation
	// and the transcript paging are excluded inside and keep working, so the panel
	// is never a keyboard trap.
	if model, cmd, handled := m.handleToolViewKey(msg); handled {
		return model, cmd
	}

	// With the autocomplete popup open, the arrow / Tab / Esc keys drive the
	// menu instead of the transcript or textarea (FR-15). Enter is left to the
	// main switch below, which routes through submit → runSlash so the selected/
	// typed command runs. The composer remains available during a run.
	if m.menu.active {
		switch msg.String() {
		case "up":
			m.menu.moveUp()
			return m, nil
		case "down":
			m.menu.moveDown()
			return m, nil
		case "tab":
			m = m.completeSlash()
			m.relayout()
			return m, nil
		case "esc":
			m.menu.close()
			m.relayout()
			return m, nil
		case "enter":
			return m.submitSlashSelected()
		}
	}

	// Priority 7 (spec §8.9): with no blocking layer above it, the fullscreen
	// inspector owns every key except the global Ctrl+C / Ctrl+D pair. It is
	// checked after the blocking layers and the slash menu, and before the
	// status-bar drawer, so a printable key can never reach the composer.
	if model, cmd, handled := m.handleInspectorFullscreenKey(msg); handled {
		return model, cmd
	}

	// An open status-bar drawer owns the navigation keys: ↑/↓ walk its window one
	// row, PgUp/PgDn a screen, Home/End jump to its first/last row. They are taken
	// ahead of composer history and transcript paging because the drawer sits on
	// top of both; typing still edits the composer, and Esc (below) closes the
	// drawer, so it is never a keyboard trap. Rows are rebuilt from live state, so
	// a drawer whose list shrinks while it is open clamps rather than mis-scrolls.
	if m.statusPanel.open() {
		step := m.statusPanelCapacity()
		switch msg.String() {
		case "up":
			m.scrollStatusPanel(-1)
			return m, nil
		case "down":
			m.scrollStatusPanel(1)
			return m, nil
		case "pgup":
			m.scrollStatusPanel(-step)
			return m, nil
		case "pgdown":
			m.scrollStatusPanel(step)
			return m, nil
		case "home":
			m.scrollStatusPanelTo(false)
			return m, nil
		case "end":
			m.scrollStatusPanelTo(true)
			return m, nil
		}
	}

	// Priority 9 (spec §8.9): the preview drawer consumes ↑/↓/Enter while the
	// composer is empty and Esc in every case, but it never takes keys while
	// the composer is fullscreen (N-9). Anything it does not consume falls
	// through to the editor, so the drawer is never a keyboard trap.
	if model, cmd, handled := m.handleInspectorPreviewKey(msg); handled {
		return model, cmd
	}
	panelOwnsArrows := m.subagents.panelOpen && m.subagents.active() > 0 && !m.input.Fullscreen()
	if m.inspector.mode == inspectorNone && panelOwnsArrows && m.input.Value() == "" {
		switch msg.String() {
		case "up":
			m.subagents.selectUp()
			m.relayout()
			return m, nil
		case "down":
			m.subagents.selectDown()
			m.relayout()
			return m, nil
		case "enter":
			var cmd tea.Cmd
			if m.subagents.hasSelection() {
				cmd = m.openSubagentPreview(m.subagents.order[m.subagents.selected])
			}
			m.relayout()
			return m, cmd
		case "esc":
			if m.subagents.hasSelection() {
				m.subagents.clearSelection()
				focus := m.input.Focus()
				m.relayout()
				return m, focus
			}
		}
	}

	switch msg.String() {
	case "ctrl+c":
		// Ctrl+C copies the current mouse selection when there is one (over OSC52),
		// clearing it afterward; with no selection it keeps its interrupt-or-quit
		// role. Copying works even mid-run, so grabbing streamed output never
		// interrupts the run.
		if !m.sel.empty() {
			text := m.selectedText()
			m.sel = selection{}
			if text != "" {
				return m, tea.SetClipboard(text)
			}
			return m, nil
		}
		return m.interruptOrQuit()
	case "super+c":
		// Cmd+C on macOS is the platform-standard copy: copy the mouse selection
		// when there is one (clearing it), else the whole input buffer. Unlike
		// Ctrl+C it never interrupts/quits — Cmd+C means "copy" on macOS. Most
		// terminals intercept Cmd+C for their own native copy and never deliver it
		// here; this branch serves terminals that forward the Super modifier.
		if !m.sel.empty() {
			text := m.selectedText()
			m.sel = selection{}
			if text != "" {
				return m, tea.SetClipboard(text)
			}
			return m, nil
		}
		if v := m.input.Value(); v != "" {
			return m, tea.SetClipboard(v)
		}
		return m, nil
	case "esc":
		// An open status-bar drawer is the innermost Esc target: close it before
		// any editor/quit handling, so Esc always dismisses what is on top.
		if m.statusPanel.open() {
			m.statusPanel.close()
			m.relayout()
			return m, nil
		}
		if m.subagents.panelOpen && !m.input.Fullscreen() {
			cmd := m.closeSubagentPanel()
			focus := m.input.Focus()
			m.relayout()
			return m, tea.Batch(cmd, focus)
		}
		// In the full-screen composer Esc belongs to the editor: insert → normal,
		// and in normal mode it cancels a pending count/operator. It must not
		// quit, or a vim user's habitual Esc would kill the program. While a run
		// is in flight inline Esc keeps its interrupt role.
		if !m.running && m.input.Fullscreen() {
			var cmd tea.Cmd
			m.input, cmd = m.input.Update(msg)
			m.menu.close()
			m.relayout()
			return m, cmd
		}
		return m.interruptOrQuit()
	case "ctrl+o":
		// Toggle a tool card between its capped preview and the full content: the card
		// the user selected if there is one, otherwise the most recent card (#389).
		if m.selectedCardID != "" {
			m.toggleSelectedCard()
			return m, nil
		}
		if m.lastToolCard != nil {
			m.lastToolCard.toggleExpanded()
			m.transcript.reflow()
			m.revealCard(m.lastToolCard.id)
		}
		return m, nil
	case "alt+up", "alt+down":
		// Move the tool-card selection through the transcript (Alt, because plain
		// ↑/↓ belong to prompt history and the caret). Ctrl+O or a click then toggles
		// the selected card.
		m.handleCardKey(msg.String())
		return m, nil
	case "ctrl+d":
		// Ctrl+D quits only when idle; mid-run it is ignored so a run is never
		// dropped by a stray EOF key.
		if !m.running {
			m.quitting = true
			return m, tea.Quit
		}
		return m, nil
	case "ctrl+e":
		// Toggle the full-screen composer: the long-form editing layout where the
		// editor takes over the terminal, modal (vim) editing is always on, and a
		// hint bar lists the commands. The layout toggle stays disabled mid-run so
		// an in-flight answer cannot unexpectedly replace the visible transcript.
		if m.running {
			return m, nil
		}
		if m.input.Fullscreen() {
			m.input.SetFullscreen(false, 0)
			m.menu.close()
		} else {
			if ask := m.ask; ask != nil {
				// The question tool owns the composer as its answer field; a
				// full-screen vim layout there would swallow the typed answer.
				return m, nil
			}
			m.menu.close()
			m.input.SetFullscreen(true, m.fullscreenRows(m.bottomChrome(0)))
		}
		m.relayout()
		return m, nil
	case "enter":
		// Enter submits the composed buffer (FR-13) from the inline composer.
		// Shift+Enter inserts a newline (rebound in newInput) so the editor is a
		// true multi-line composer; when the slash menu is open, Enter runs the
		// highlighted command (handled above), so this branch is only reached with
		// the menu closed.
		//
		// The full-screen composer never sends on Enter: it is a modal editor, so
		// Enter breaks the line in insert mode (vim's meaning) and is a command key
		// in normal mode. Sending from there is a deliberate two-step — Ctrl+E (or
		// :q) back to the inline composer, then Enter — which keeps a vim user's
		// habitual Enter from firing a half-written prompt.
		if m.input.Fullscreen() {
			var cmd tea.Cmd
			m.input, cmd = m.input.Update(msg)
			if !m.input.Fullscreen() {
				// :q left the layout; fall back to the ordinary relayout path.
				m.menu.close()
			}
			m.relayout()
			return m, cmd
		}
		return m.submit()
	case "pgup", "pgdown":
		// Page scrolling reaches the transcript viewport whether idle or running,
		// so history stays readable while a run streams. Scrolling shifts the
		// content under a screen-anchored selection, so drop the selection to avoid
		// a stale highlight. Line-oriented keys (up / down / home / end) belong to
		// the multi-line editor and are delegated below.
		m.sel = selection{}
		cmd := m.transcript.update(msg)
		return m, cmd
	case "ctrl+v":
		// Explicit paste key: first try to pull an image off the clipboard (Claude
		// Code-style image paste); the reply arrives as clipboardImageMsg and, when
		// no image is present, falls back to an OSC52 text read (tea.ClipboardMsg).
		// This is intercepted before textarea so its own Ctrl+V binding — which reads
		// via an external process and returns an unexported message the model can't
		// route — is bypassed. The common Cmd+V path does not reach here; it arrives
		// as a bracketed tea.PasteMsg handled in Update.
		return m, readClipboardImage
	case "super+v":
		// Cmd+V on macOS is the platform-standard paste. Most terminals turn it
		// into a bracketed paste (tea.PasteMsg, handled in Update); this branch
		// covers terminals that instead forward the Super modifier as a key. Try an
		// image read first, falling back to an OSC52 text read when none is present.
		return m, readClipboardImage
	case "ctrl+y":
		// Copy: the editor has no text selection, so this copies the whole buffer
		// to the system clipboard over OSC52. A no-op on an empty buffer.
		if v := m.input.Value(); v != "" {
			return m, tea.SetClipboard(v)
		}
		return m, nil
	}

	// Everything else edits the composer, including during a run. textarea handles
	// CJK / emoji by rune and Shift+Enter as a newline. After the buffer changes,
	// refresh the autocomplete popup so it opens/filters/closes as the user types.
	// ↑/↓ walk the submitted-prompt history when the caret is at the top / bottom
	// edge of the composer; otherwise they move the caret within a multi-line draft.
	if !(m.input.Fullscreen() && m.input.Mode() == vimNormal) {
		switch msg.String() {
		case "up":
			return m.historyPrev(msg)
		case "down":
			return m.historyNext(msg)
		}
	}
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	m.refreshMenu()
	m.relayout()
	return m, cmd
}

// submit accepts the current buffer. The host decides what happens to it: a
// prompt sent while nothing owns the session starts a run, and one sent while a
// run, the gate or a report owns it joins the host's queue (the preview above
// the composer shows it). The editor is cleared but never locked.
func (m Model) submit() (tea.Model, tea.Cmd) {
	raw := strings.TrimSpace(m.input.Value())
	prompt := strings.TrimSpace(m.expandImages(m.expandPastes(m.input.Value())))
	if prompt == "" {
		return m, nil
	}
	// A "/name ..." line is a slash-command invocation, not a prompt: hand it to
	// the host rather than sending it to the agent verbatim. Slash commands are
	// routed before the input-admission guard below: the host (or the UI's own
	// compacting gate) owns their per-state admission and answers a refusal with
	// its own message, while /exit and /quit still quit locally in any state.
	if strings.HasPrefix(prompt, "/") {
		// A slash command consumes the submission like a prompt: dismiss the
		// drawer it would otherwise leave painted, record the typed line, and drop
		// paste/image placeholders now that expansion has consumed them.
		m.statusPanel.close()
		m.recordHistory(raw)
		m.pastes = make(map[int]string)
		m.images = make(map[int]string)
		return m.runSlash(prompt)
	}
	// The host publishes whether a bare prompt belongs to it right now. During
	// its maintenance operations (an MCP switch, a reload, a rebuild, a model
	// fetch, /new /resume) or with a /sh command in flight, Submit would refuse
	// it with ErrBusy, so the prompt is dropped locally instead: the draft stays
	// in the composer and the operator is told which operation is in the way.
	// The echo of a turn that never ran would be worse than keeping the draft.
	if snap := m.snapshot(); !snap.InputQueueable || snap.ShellBusy {
		m.transcript.addSystem("(" + m.commandUnavailable() + ")")
		m.relayout()
		return m, nil
	}
	// An observer session takes no prompts at all: the host refuses Submit with
	// ERR_FORBIDDEN, so say so once and drop the draft locally instead of
	// round-tripping — and instead of echoing a user turn the agent will never
	// answer. Slash commands were routed above, so /quit and the read-only
	// queries still work. See readonly.go.
	if m.readOnly() {
		m.noteReadOnlyRefusal()
		return m, nil
	}
	// Submitting anything dismisses an open status-bar drawer: what the user wants
	// next is the response, and every path below re-runs relayout.
	m.statusPanel.close()
	// Record the input (as typed) into the browse history, then exit browse mode.
	m.recordHistory(raw)
	// The placeholders have been expanded into the prompt, so the stored paste
	// bodies and image paths are consumed; drop them (the id counters keep climbing).
	m.pastes = make(map[int]string)
	m.images = make(map[int]string)
	// Selected skills are injected into the message the model receives (the
	// transcript keeps what the user actually typed). The selection is one-shot:
	// it is cleared as the message is sent, so a later turn does not inherit it.
	display := prompt
	skills := m.selectedSkillSelections()
	m.transcript.addUser(display)
	m.clearSelectedSkills()
	m.input.Clear()
	m.menu.close()
	m.relayout()
	return m.startPromptWith(prompt, skills, display)
}

// selectedSkillSelections projects the chip set into the host's selection type.
// The host expands each skill's body with these arguments, so the model never
// composes a prompt itself.
func (m Model) selectedSkillSelections() []agenthost.SkillSelection {
	if len(m.selectedSkills) == 0 {
		return nil
	}
	out := make([]agenthost.SkillSelection, 0, len(m.selectedSkills))
	for _, sel := range m.selectedSkills {
		out = append(out, agenthost.SkillSelection{Name: sel.Name, Args: sel.Args})
	}
	return out
}

// queuedPrompts is the pending-input preview: the last queue the host published.
// The queue itself belongs to the host; the UI only mirrors it for display.
func (m Model) queuedPrompts() []agenthost.QueuedPrompt { return m.queueItems }

// completeSlash fills the buffer with the highlighted candidate's "/name " so the
// user can go on to type arguments; the trailing space ends name-completion, so
// the refresh closes the popup. It is the Tab action while the menu is open.
func (m Model) completeSlash() Model {
	if c, ok := m.menu.current(); ok {
		m.input.SetValue("/" + c.Name + " ")
		m.refreshMenu()
	}
	return m
}

// submitSlashSelected runs the command the popup highlights (Enter while the
// menu is open). Navigating with the arrows then pressing Enter runs the
// selected command even if the typed prefix is shorter; with no selection it
// falls back to the raw buffer so a fully-typed "/name" still runs.
func (m Model) submitSlashSelected() (tea.Model, tea.Cmd) {
	line := strings.TrimSpace(m.input.Value())
	if c, ok := m.menu.current(); ok {
		line = "/" + c.Name
	}
	m.recordHistory(line)
	return m.runSlash(line)
}

// isSkillCommand reports whether line invokes /skill: bare (the picker) or with
// arguments ("/skill <name> [args]", "/skill clear"). The trailing-space guard
// keeps a longer name like "/skills" from matching.
func isSkillCommand(line string) bool {
	return line == "/skill" || strings.HasPrefix(line, "/skill ")
}

// opensOverlayCommand reports whether line would open one of the TUI's modal
// overlays (the model chooser, the skill picker or its argument form, the MCP
// switch, the session picker). Those overlays only handle keys while !running,
// so opening one mid-run leaves a dead layer on screen whose Esc then reaches
// interruptOrQuit and cancels the run. The host's own idle-only matrix already
// refuses /mcp and /resume mid-run; the UI applies the same refusal to every
// overlay so the two never disagree about whether a layer can even appear.
func opensOverlayCommand(line string) bool {
	switch line {
	case "/model", "/models", "/mcp", "/resume", "/skill":
		return true
	case "/skill clear", "/skill none", "/skill off":
		// Clears the chips; it opens no overlay.
		return false
	}
	return strings.HasPrefix(line, "/skill ")
}

// closeModalOverlays drops every overlay that is only live while idle. The
// pickers' key handlers are gated on !running, so leaving one painted under a
// run that started elsewhere (a queued prompt popped after Done, a compaction
// continuation, a delayed session-list result) would show an unresponsive layer
// and let the next Esc fall through to interruptOrQuit.
func (m *Model) closeModalOverlays() {
	m.modelPicker.close()
	m.skillPicker.close()
	m.skillArgForm.close()
	m.mcpPicker.close()
	m.picker.close()
}

// runSlash resolves a slash-command line against the shared registry and folds
// its outcome into the transcript, mirroring the REPL's dispatch: the invocation
// is echoed as a user block; an action command's status (e.g. /help, /model)
// renders as a system block; a prompt/skill command's expanded text starts a
// run; a hybrid (plugin) command shows its notifications then runs its prompt.
// An unknown command surfaces the resolver error as a system block.
func (m Model) runSlash(line string) (tea.Model, tea.Cmd) {
	// /exit and /quit terminate the TUI, mirroring the REPL loop which intercepts
	// them before slash resolution. They register only as no-op /help builtins, so
	// without this the registry would resolve them to an empty action.
	if line == "/exit" || line == "/quit" {
		m.quitting = true
		return m, tea.Quit
	}
	// /help lists the catalog the composer offers. It is rendered here, not
	// through the host's action, because the *visible* projection is the UI's
	// (visibleCommands): what the menu completes and what /help prints are then
	// one set. The row format is the host's own, so the two front-ends read the
	// same for the same catalog.
	if line == "/help" || strings.HasPrefix(line, "/help ") {
		m.transcript.addUser(line)
		m.input.Clear()
		m.menu.close()
		m.transcript.addSystem(renderCommandHelp(visibleCommands(m.commands)))
		m.relayout()
		return m, nil
	}
	// No idle-context guard for the host's own commands lives here: which
	// commands a run in flight admits is the host's decision (its invokeGate and
	// its per-method matrix), and the host answers ErrBusy, which showReport and
	// slashErrorMessage render. The front-end keeps no copy of that rule, so the
	// two cannot drift.
	//
	// The interactive overlays below are a different case: they are front-end
	// state whose key handling is gated on !running, so opening one while a run
	// owns the keyboard paints a dead layer — arrows do nothing and the next Esc
	// falls through to interruptOrQuit and cancels the run. Refuse them with the
	// host's own busy sentence instead; /mcp and /resume are idle-only in the
	// host matrix anyway, and /model /skill follow for the same dead-overlay
	// reason.
	if m.running && opensOverlayCommand(line) {
		m.transcript.addUser(line)
		m.input.Clear()
		m.menu.close()
		m.transcript.addSystem("(" + m.commandUnavailable() + ")")
		m.relayout()
		return m, nil
	}
	// A bare /model or /models opens the interactive chooser instead of printing
	// the status / preset listing: this is the TUI counterpart of the REPL's text
	// output, and it is intercepted here because an overlay (keyboard mode, rows
	// reserved above the composer) is state a string→string Action cannot hold.
	// "/model <id>" and "/models fetch|<provider>" keep their command behavior.
	if line == "/model" || line == "/models" {
		return m.openModelPicker(line)
	}
	// /skill is intercepted before registry resolution: a bare invocation opens
	// the multi-select skill picker, "/skill clear" drops the current chips, and
	// "/skill <name> [args]" selects that skill and opens the argument form with
	// the typed args prefilled instead of running it on the spot. The REPL, which
	// has no picker, keeps the immediate registry behavior.
	if line == "/skill" {
		return m.openSkillPicker(line)
	}
	if line == "/skill clear" || line == "/skill none" || line == "/skill off" {
		m.transcript.addUser(line)
		m.input.Clear()
		m.menu.close()
		m.clearSelectedSkills()
		m.transcript.addSystem("skill selection cleared")
		m.relayout()
		return m, nil
	}
	if strings.HasPrefix(line, "/skill ") {
		return m.skillNamedArgs(line)
	}
	// /mcp is intercepted the same way: bare opens the server switch, and
	// "/mcp <server> [on|off]" applies the switch off the tea loop (connecting a
	// server can block) before falling back to the shared parser for the status.
	if line == "/mcp" {
		return m.openMCPPicker(line)
	}
	if strings.HasPrefix(line, "/mcp ") {
		return m.runMCPCommand(line)
	}
	// /resume is intercepted before registry resolution (like /rebuild): it lists
	// the stored sessions and loads one, swapping the whole session and transcript
	// — work a slash Action closure (string→string) cannot do. The guard keeps a
	// name like "/resumed" from matching.
	if line == "/resume" || strings.HasPrefix(line, "/resume ") {
		return m.runResume(line)
	}
	// /new is intercepted before registry resolution (like /resume): it starts a
	// fresh empty session — persisting the outgoing one first — and swaps the whole
	// session and transcript, work a slash Action closure (string→string) cannot do.
	// The guard keeps a name like "/newer" from matching.
	if line == "/new" || strings.HasPrefix(line, "/new ") {
		return m.newSession(line)
	}
	// /memory is intercepted before registry resolution (like /rebuild): it
	// prints the persistent-memory + infinite-context report, reading the live
	// memory store, memory root, session id, and messages that a slash Action
	// closure (string→string) cannot reach.
	if line == "/memory" || strings.HasPrefix(line, "/memory ") {
		m.transcript.addUser(line)
		m.input.Clear()
		m.menu.close()
		// Mirror the host's restEmptyOnly policy: a stray argument is rejected
		// rather than silently ignored, so the UI intercept and the Invoke path
		// word the refusal the same way.
		if arg := trimSlashArg(line, "/memory"); arg != "" {
			m.transcript.addSystem("usage: /memory (takes no arguments)")
			m.relayout()
			return m, nil
		}
		m.showReport(line, func() (string, error) {
			if m.h == nil {
				return "", errNoHost
			}
			return m.h.MemoryReport()
		})
		return m, nil
	}
	// /status prints the shared runtime/context/project/credentials/telemetry
	// report. The host renders it (through the same cli/status package the REPL
	// uses, so the two stay byte-identical) because it reads the session's live
	// collaborators — none of which a slash Action closure can reach.
	if line == "/status" || strings.HasPrefix(line, "/status ") {
		m.transcript.addUser(line)
		m.input.Clear()
		m.menu.close()
		if arg := trimSlashArg(line, "/status"); arg != "" {
			m.transcript.addSystem("usage: /status (takes no arguments)")
			m.relayout()
			return m, nil
		}
		m.showReport(line, func() (string, error) {
			if m.h == nil {
				return "", errNoHost
			}
			return m.h.StatusReport()
		})
		return m, nil
	}
	// /perf reports the process-wide stage measurements plus the session's size.
	// The argument ("reset") is decided by the host's pure-value ResetArg, so the
	// REPL's perfcmd and the TUI cannot disagree about it.
	if line == "/perf" || strings.HasPrefix(line, "/perf ") {
		m.transcript.addUser(line)
		m.input.Clear()
		m.menu.close()
		if arg := trimSlashArg(line, "/perf"); arg != "" && arg != "reset" {
			m.transcript.addSystem("usage: /perf [reset]")
			m.relayout()
			return m, nil
		}
		reset := agenthost.ResetArg(line)
		m.showReport(line, func() (string, error) {
			if m.h == nil {
				return "", errNoHost
			}
			return m.h.PerfReport(reset)
		})
		return m, nil
	}
	// /session prints the conversation summary (id, message count, estimated
	// tokens, model/provider, created time, compaction count). The host renders it
	// from the live context, so the TUI and the REPL share one output.
	if line == "/session" {
		m.transcript.addUser(line)
		m.input.Clear()
		m.menu.close()
		m.showReport(line, func() (string, error) {
			if m.h == nil {
				return "", errNoHost
			}
			return m.h.SessionReport()
		})
		return m, nil
	}
	// /compact asks the host for one manual compaction attempt. It runs off the tea
	// loop because the summarizer is a model call; compactDoneMsg folds the result
	// in. The sticky compacting state is the UI's (compactstate.go): the host's
	// gate decides what is admitted, but the waiting-for-retry screen belongs here.
	//
	// A mid-run request is refused rather than queued. The host is still the
	// authority — its gate answers ErrBusy for /compact while a run is in flight
	// — but a refusal that arrived through compactDoneMsg would put the UI into
	// the sticky compacting state, which is a lie: nothing is compacting. Saying
	// so here, before spinning up the indicator, keeps the transcript honest.
	if line == "/compact" || strings.HasPrefix(line, "/compact ") {
		m.transcript.addUser(line)
		m.input.Clear()
		m.menu.close()
		// A stray argument is rejected rather than ignored: the command takes none,
		// and silently compacting anyway would look like the word was a directive.
		if arg := trimSlashArg(line, "/compact"); arg != "" {
			m.transcript.addSystem("usage: /compact (takes no arguments)")
			m.relayout()
			return m, nil
		}
		if m.running {
			m.transcript.addSystem("(compact unavailable while a run is in progress)")
			m.relayout()
			return m, nil
		}
		if m.h == nil {
			m.transcript.addSystem("(compact unavailable: no active session)")
			m.relayout()
			return m, nil
		}
		m.beginCompact()
		m.spinner.begin(time.Now(), m.thinkingLabel())
		m.spinner.pin("Compacting conversation (attempt 1)")
		m.running = true
		// A manual compaction is in flight: its RunID=="" progress frames belong to
		// this attempt and may be accepted until compactDoneMsg reports back.
		m.manualMaintInFlight = true
		m.relayout()
		return m, m.compactCmd()
	}
	// /rebuild asks the host to reconstruct the shared context from the persisted
	// checkpoint (falling back to lossy compaction). It shares the spinner with
	// /compact: the summarizer is a model call, so it must not block the tea loop.
	if line == "/rebuild" {
		m.transcript.addUser(line)
		m.input.Clear()
		m.menu.close()
		// Same guard as /compact: a rebuild is a maintenance operation and the
		// host refuses it while a run is in flight, so say so up front instead of
		// spinning up the indicator only to be told ErrBusy. Saying it here also
		// keeps a refused rebuild from ever looking like it owns the compaction
		// stream a live automatic compaction may be streaming.
		if m.running {
			m.transcript.addSystem("(rebuild unavailable while a run is in progress)")
			m.relayout()
			return m, nil
		}
		if m.h == nil {
			m.transcript.addSystem("(rebuild unavailable: no active session)")
			m.relayout()
			return m, nil
		}
		m.spinner.begin(time.Now(), m.thinkingLabel())
		m.spinner.pin("Preparing conversation context")
		m.running = true
		// Same as /compact: the no-checkpoint fallback streams summarization output
		// as RunID=="" progress frames, which belong to this attempt.
		m.manualMaintInFlight = true
		m.relayout()
		return m, m.rebuildCmd()
	}
	// /reload asks the host to re-read the config layers and swap the session onto
	// the newly assembled tools, prompt, hooks, skills and MCP connections. It runs
	// off the tea loop because connecting MCP servers can block.
	if line == "/reload" {
		m.transcript.addUser(line)
		m.input.Clear()
		m.menu.close()
		if m.h == nil {
			m.transcript.addSystem("(reload unavailable: no active session)")
			m.relayout()
			return m, nil
		}
		m.spinner.begin(time.Now(), m.thinkingLabel())
		m.spinner.pin("Reloading configuration")
		m.running = true
		m.relayout()
		return m, m.reloadCmd("")
	}
	// Everything else goes through the host: it holds the command catalog and the
	// registry the closures bind to, so resolving a slash line anywhere else would
	// mutate a configuration generation the host never publishes.
	return m.runSlashFallback(line)
}

// errNoHost is what a report returns when the model has no host (the
// pure-rendering test model).
var errNoHost = fmt.Errorf("no active session")

// commandUnavailable is the sentence a refused command gets (spec §4.3): the
// operation that is in the way, as the host publishes it. A busy answer that
// names no operation comes from the /sh slot or the report window, which are
// both real refusals the operator has to be able to tell apart.
//
// It is one function because the refusal has two authors: the host answers
// ErrBusy, and the UI refuses locally the commands it intercepts before the
// registry (/skill only seeds a draft, so the host never sees it). Both must
// read the same, because to the operator they are the same condition.
func (m Model) commandUnavailable() string {
	snap := m.snapshot()
	op := snap.Operation
	if op == "" || op == agenthost.OpIdle {
		op = "report"
		if snap.ShellBusy {
			op = "shell"
		}
	}
	return fmt.Sprintf("command unavailable: %s in progress", op)
}

// slashErrorMessage renders a host error the way the transcript words it: the
// busy, closed, unknown and unsupported sentinels get their own lines, because
// "an operation is in progress", "the session is closing", "no such command"
// and "the line REPL has this one" mean very different things to the operator.
func (m Model) slashErrorMessage(err error) string {
	switch {
	case errors.Is(err, agenthost.ErrBusy):
		return "(" + m.commandUnavailable() + ")"
	case errors.Is(err, agenthost.ErrClosed):
		return "(the session is closing)"
	case errors.Is(err, agenthost.ErrNotACommand):
		return "unknown command"
	case errors.Is(err, agenthost.ErrUnsupported):
		return "(unsupported in the TUI)"
	default:
		return err.Error()
	}
}

// sessionErrorMessage renders a session-switch failure. The host's busy and
// closed sentinels use the shared wording every other command prints, so a
// /new or /resume typed while a run or maintenance op owns the session reads as
// the same condition rather than as a raw "new session failed: ... is busy".
// Any real failure keeps the operation prefix that names what failed.
func (m Model) sessionErrorMessage(what string, err error) string {
	if errors.Is(err, agenthost.ErrBusy) || errors.Is(err, agenthost.ErrClosed) {
		return m.slashErrorMessage(err)
	}
	return what + " failed: " + err.Error()
}

// showReport renders one host report into the transcript. A failure (typically
// ErrBusy while a run owns the session) is reported in the same system line the
// report itself would have used, so the operator always gets an answer.
func (m *Model) showReport(line string, render func() (string, error)) {
	text, err := render()
	if err != nil {
		// Name the command when there is no session at all: "status unavailable:
		// no active session" tells the operator which report did not run, where a
		// bare reason would read as the answer to the question they asked.
		if errors.Is(err, errNoHost) {
			m.transcript.addSystem(reportLabel(line) + " unavailable: " + err.Error())
			m.relayout()
			return
		}
		m.transcript.addSystem(m.slashErrorMessage(err))
		m.relayout()
		return
	}
	m.transcript.addSystem(strings.TrimRight(text, "\n"))
	m.relayout()
}

// reportLabel names the command behind a report line: "/status" is "status".
func reportLabel(line string) string {
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return "report"
	}
	return strings.TrimPrefix(fields[0], "/")
}

// seedInputHistory replaces the ↑/↓ recall list with the conversation's
// human-typed prompts, oldest first, and parks the browse cursor past the newest
// entry (the "live draft" position). Entering a resumed conversation restores the
// list the way a fresh process would: the prompts of the conversation being
// entered, including turns a compaction summarized out of the model's context,
// because the user can still see them in the replayed transcript.
func (m Model) seedInputHistory(history []agentcore.Message) Model {
	m.history = cli.UserInputs(history)
	m.histIdx = len(m.history)
	m.histDraft = ""
	return m
}

// recordHistory appends an submitted input to the browse history (skipping a
// consecutive duplicate, like a shell) and resets the browse cursor to the live
// draft, so the next ↑ starts from the most recent entry and any stashed draft is
// dropped. A blank entry is never stored.
func (m *Model) recordHistory(entry string) {
	entry = strings.TrimSpace(entry)
	if entry != "" && (len(m.history) == 0 || m.history[len(m.history)-1] != entry) {
		m.history = append(m.history, entry)
	}
	m.histIdx = len(m.history)
	m.histDraft = ""
}

// historyPrev recalls the previous submitted input into the composer, but only
// when the caret is on the first line — otherwise ↑ moves the caret within a
// multi-line draft. The first recall stashes the live draft so historyNext can
// restore it, and the cursor lands past the newest entry (len(history)) initially.
func (m Model) historyPrev(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if len(m.history) == 0 || m.input.Line() != 0 {
		var cmd tea.Cmd
		m.input, cmd = m.input.Update(msg)
		m.refreshMenu()
		m.relayout()
		return m, cmd
	}
	if m.histIdx == len(m.history) {
		m.histDraft = m.input.Value()
	}
	if m.histIdx > 0 {
		m.histIdx--
	}
	m.input.SetValue(m.history[m.histIdx])
	m.refreshMenu()
	m.relayout()
	return m, nil
}

// historyNext walks forward toward more recent inputs — restoring the stashed
// draft once it steps past the newest entry — but only while browsing and with
// the caret on the last line; otherwise ↓ moves the caret within a multi-line
// draft.
func (m Model) historyNext(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if m.histIdx >= len(m.history) || m.input.Line() != m.input.LineCount()-1 {
		var cmd tea.Cmd
		m.input, cmd = m.input.Update(msg)
		m.refreshMenu()
		m.relayout()
		return m, cmd
	}
	m.histIdx++
	if m.histIdx == len(m.history) {
		m.input.SetValue(m.histDraft)
	} else {
		m.input.SetValue(m.history[m.histIdx])
	}
	m.refreshMenu()
	m.relayout()
	return m, nil
}

// startPrompt launches an agent run for prompt and flips to running when a run
// starter is wired. The editor remains focused for queued follow-up input. With
// no starter (pre-session model /
// tests) it records the pre-#392 system note and stays idle. It is shared by a
// plain submit and by a slash prompt/skill command.
func (m Model) startPrompt(prompt string) (tea.Model, tea.Cmd) {
	return m.startPromptWith(prompt, nil, prompt)
}

// startPromptWith hands one prompt (with its selected skills) to the host and
// folds the answer into the UI. The host owns the decision: it starts a run when
// nothing owns the session, queues the prompt when a run, the gate or a report
// does, and parks it on a pending auto-reload when a config file changed. The
// model only reflects the outcome; the run's own frames (RunStarted, deltas,
// Done) arrive on the event channel.
func (m Model) startPromptWith(prompt string, skills []agenthost.SkillSelection, display string) (tea.Model, tea.Cmd) {
	// A run takes the screen back: any open status-bar drawer is dismissed so the
	// answer streams into a full-height transcript.
	m.statusPanel.close()
	if m.h == nil {
		m.transcript.addSystem("(run not wired up: no host)")
		m.relayout()
		return m, nil
	}
	// The last gate before the host: an observer cannot start a run, and this is
	// the one funnel every prompt — typed, recalled or slash-command-expanded —
	// goes through (see readonly.go).
	if m.readOnly() {
		m.noteReadOnlyRefusal()
		return m, nil
	}
	// Count the prompt as it enters the conversation so the readout moves on
	// submit, before the first turn has been generated.
	m.ctxMeter.addUserPrompt(prompt)
	m.statusBar.SetContext(m.contextView())
	res, err := m.h.Submit(context.Background(), agenthost.SubmitRequest{
		Raw:     prompt,
		Skills:  skills,
		Display: display,
	})
	if err != nil {
		m.transcript.addSystem(m.slashErrorMessage(err))
		m.relayout()
		return m, nil
	}
	switch res.State {
	case agenthost.SubmitStarted:
		// RunStarted arrives as a frame too; marking the model running here keeps
		// the spinner and the busy guards in step with what Submit already did.
		m.running = true
		m.spinner.begin(time.Now(), m.thinkingLabel())
		m.relayout()
		return m, nil
	case agenthost.SubmitAwaitingReload:
		// A config file changed, so the host is applying it before this turn. The
		// spinner names that work; the run starts (and RunStarted arrives) when the
		// reload finishes, whichever way it went.
		m.running = true
		m.spinner.begin(time.Now(), m.thinkingLabel())
		m.spinner.pin("Reloading configuration")
		m.relayout()
		return m, nil
	case agenthost.SubmitQueued:
		// The host queued it; the QueueUpdate frame redraws the preview.
		m.relayout()
		return m, nil
	default:
		m.relayout()
		return m, nil
	}
}

// thinkingLabel returns the current thinking-effort label for the spinner stats
// (e.g. "medium"), or "" when no thinking level is configured so the stat is
// omitted. It reads the host's snapshot: the applied generation is what the run
// actually requested.
func (m Model) thinkingLabel() string {
	return string(m.displayModel().Thinking)
}

// taskDescription pulls the human-readable "description" out of a `task` tool
// call's decoded arguments for the sub-agent panel's row label. It returns ""
// when absent or non-string (the description field is optional in the schema),
// in which case the panel row leads with the activity instead.
func taskDescription(input map[string]any) string {
	if s, ok := input["description"].(string); ok {
		return s
	}
	return ""
}

// tickSpinner schedules the shared frame clock. It self-sustains while a run or
// background child is live and lapses when neither remains.
func (m Model) tickSpinner() tea.Cmd {
	return tea.Tick(spinnerInterval, func(t time.Time) tea.Msg {
		return spinnerTickMsg(t)
	})
}

// ensureFrameClock arms one frame-clock tick when there is something to animate
// or poll and no tick is already in flight. It returns nil otherwise, so every
// Update path shares a single chain instead of each begin site remembering to
// start (or duplicate) one.
func (m *Model) ensureFrameClock() tea.Cmd {
	if m.spinnerArmed {
		return nil
	}
	if !m.spinner.running && m.subagents.active() == 0 && !m.inspectorNeedsClock() {
		return nil
	}
	m.spinnerArmed = true
	return m.tickSpinner()
}

// interruptOrQuit is the shared Esc / bare-Ctrl+C action: a two-stage interrupt
// (FR-14) that stops an in-flight run on the first press and stays in the
// program, or quits when idle.
//
// The host owns the cancellation decision (spec §4.3 Cancel column): a run, a
// compact-attempt and a rebuild are cancellable, while reload/auto-reload/mcp/
// fetch/new-resume are not. Only a refused Cancel() is reported as a refusal;
// claiming to interrupt a reload would be a lie the operator cannot see through
// until it finishes anyway.
func (m Model) interruptOrQuit() (tea.Model, tea.Cmd) {
	// An observer cannot cancel anything the host runs: the prompt/cancel gate
	// leaves only "leave", so Esc quits here exactly as it does locally when
	// nothing is running. Without this a watch-only front-end would trap the
	// operator behind somebody else's run, because Ctrl+D stays disabled mid-run
	// (see readonly.go).
	if m.readOnly() {
		m.quitting = true
		return m, tea.Quit
	}
	if m.running {
		if m.cancelRun() || m.h == nil {
			m.transcript.addSystem("(interrupting the current run…)")
			return m, nil
		}
		if op := m.snapshot().Operation; op != "" && op != agenthost.OpIdle {
			m.transcript.addSystem(fmt.Sprintf("(cannot interrupt: %s in progress)", op))
		} else {
			m.transcript.addSystem("(nothing to interrupt)")
		}
		return m, nil
	}
	m.quitting = true
	return m, tea.Quit
}

// cancelRun asks the host to stop the cancellable work in flight (the run, a
// manual compaction attempt or a rebuild). The host owns the context, so the UI
// never cancels anything itself — it reports whether the host accepted.
func (m Model) cancelRun() bool {
	if m.h == nil {
		return false
	}
	return m.h.Cancel()
}

// commandsOfHost reads the host's slash-command catalog. It is refreshed after
// every session switch and reload, so completion and /help cannot describe a
// command set the host no longer has.
func (m Model) commandsOfHost() []agenthost.CommandInfo {
	if m.h == nil {
		return nil
	}
	return m.h.Commands()
}

// feedInput forwards a message (a paste payload) to the editor, then refreshes
// the slash menu and re-lays out because inserted text can add lines (growing
// the editor) or begin a "/name". It is the shared tail of the paste handlers.
func (m Model) feedInput(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	m.refreshMenu()
	m.relayout()
	return m, cmd
}

// pastePlaceholderRe matches the "[Pasted text #N +M lines]" tokens handlePaste
// leaves in the composer, capturing the id so expandPastes can swap the stored
// body back in at submit.
var pastePlaceholderRe = regexp.MustCompile(`\[Pasted text #(\d+) \+\d+ lines\]`)

// handlePaste inserts a pasted payload into the editor. A multi-line paste is
// collapsed to a compact "[Pasted text #N +M lines]" placeholder (the full body
// stashed in m.pastes for expansion at submit), so a large paste does not flood
// the composer — mirroring Claude Code. A single-line paste is inserted verbatim.
func (m Model) handlePaste(content string) (tea.Model, tea.Cmd) {
	if content == "" {
		return m, nil
	}
	if strings.Contains(content, "\n") {
		if m.pastes == nil {
			m.pastes = make(map[int]string)
		}
		m.pasteSeq++
		id := m.pasteSeq
		m.pastes[id] = content
		lines := strings.Count(content, "\n") + 1
		placeholder := fmt.Sprintf("[Pasted text #%d +%d lines]", id, lines)
		return m.feedInput(tea.PasteMsg{Content: placeholder})
	}
	return m.feedInput(tea.PasteMsg{Content: content})
}

// expandPastes replaces every paste placeholder in s with its stored body, so
// the submitted prompt carries the real pasted text rather than the compact
// token the user saw in the composer. An unknown id (e.g. the user edited the
// token) is left as-is. It returns s unchanged when no pastes are stashed.
func (m Model) expandPastes(s string) string {
	if len(m.pastes) == 0 {
		return s
	}
	return pastePlaceholderRe.ReplaceAllStringFunc(s, func(tok string) string {
		sm := pastePlaceholderRe.FindStringSubmatch(tok)
		id, err := strconv.Atoi(sm[1])
		if err != nil {
			return tok
		}
		if body, ok := m.pastes[id]; ok {
			return body
		}
		return tok
	})
}

// handleImagePaste stashes a pasted image (already saved to a temp PNG at path)
// and drops a compact "[Image #N]" placeholder into the composer, mirroring the
// text-paste placeholder. submit expands it into an "@image:<path>" reference so
// BuildUserContent attaches the image as multimodal content. An empty path falls
// back to a plain text read.
func (m Model) handleImagePaste(path string) (tea.Model, tea.Cmd) {
	if path == "" {
		return m, tea.ReadClipboard
	}
	if m.images == nil {
		m.images = make(map[int]string)
	}
	m.imageSeq++
	id := m.imageSeq
	m.images[id] = path
	placeholder := fmt.Sprintf("[Image #%d]", id)
	return m.feedInput(tea.PasteMsg{Content: placeholder})
}

// imagePlaceholderRe matches the "[Image #N]" tokens handleImagePaste leaves in
// the composer, capturing the id so expandImages can swap the stored temp path
// back in as an "@image:<path>" reference at submit.
var imagePlaceholderRe = regexp.MustCompile(`\[Image #(\d+)\]`)

// expandImages replaces every image placeholder in s with an "@image:<path>"
// reference so BuildUserContent reads and attaches the pasted image. An unknown id
// (e.g. the user edited the token) is left as-is. It returns s unchanged when no
// images are stashed.
func (m Model) expandImages(s string) string {
	if len(m.images) == 0 {
		return s
	}
	return imagePlaceholderRe.ReplaceAllStringFunc(s, func(tok string) string {
		sm := imagePlaceholderRe.FindStringSubmatch(tok)
		id, err := strconv.Atoi(sm[1])
		if err != nil {
			return tok
		}
		if p, ok := m.images[id]; ok {
			return "@image:" + p
		}
		return tok
	})
}

// View implements tea.Model. It renders the shell on the alt-screen: the
// scrolling transcript filling the top rows, then the autocomplete popup (when
// open) and the multi-line input editor, and finally the persistent status bar
// (#386) on the very bottom row — below the input, per the layout fix. Setting
// AltScreen on the returned View is how Bubble Tea v2 enters/leaves the alternate
// screen buffer, so the user's scrollback is restored on quit.
func (m Model) View() tea.View {
	// View runs once per frame (and on every repaint-worthy message), so its cost
	// is the floor under the frame time; a large transcript makes renderContent's
	// line joining visible here.
	defer perf.Span("tui.view")()
	if m.quitting {
		// The program status is not cleared when the program exits, so the last
		// frame has to say done: leaving working or blocked behind would describe
		// a program the terminal can see has gone (spec-acp-osc §6.2).
		v := tea.View{AltScreen: true}
		v.ProgramStatus = m.programStatus() // done
		v.ProgramResume = nil               // clear the resume record
		return v
	}

	content := m.applySelection(m.renderContent())

	// MouseModeCellMotion enables click/release/wheel events. Without it the
	// alt-screen swallows the wheel (no native scrollback), so history could only
	// be reached via PgUp/PgDn; enabling it lets the wheel scroll the transcript
	// and drives both scrollbar drag and mouse text selection.
	v := tea.View{Content: content, AltScreen: true, MouseMode: tea.MouseModeCellMotion}
	// The (OSC 7501) status report rides on every frame. Bubble Tea compares it
	// with the previous frame's and only writes the sequence when it changed, so
	// deriving it per frame costs no terminal traffic.
	v.ProgramStatus = m.programStatus()
	// How to reopen this session (OSC 7577) rides on the same frame: nil until
	// the session is persisted, then the whitelisted command built from the
	// launch options and the live session id (spec-acp-osc §6.3).
	v.ProgramResume = m.programResume()
	return v
}

// renderContent builds the full-screen shell string (transcript, autocomplete
// popup, input editor, status bar) without any selection overlay. View wraps it
// with applySelection for display, and selectedText reuses it to extract the
// copied text from the exact rows the user sees.
func (m Model) renderContent() string {
	width := m.width
	if width <= 0 {
		width = 80
	}
	height := m.height
	if height <= 0 {
		height = 24
	}

	layout := m.bottomChromeLayout()
	// Priority 1 of the render assembly (spec §8.9): a fullscreen inspector with
	// no blocking layer owns the whole screen. A blocking layer suspends it and
	// the normal layout below paints instead, bottom area included, so every
	// reserved row is still painted.
	if m.inspectorFullscreenVisible() {
		return m.renderFullscreenInspector(width, height)
	}
	status := m.renderedStatusBar().Render(width, m.activeStatusSection())
	// The area between the composer and the persistent bar: a classic status-bar
	// drawer, or the sub-agent preview drawer plus its status rows. The two are
	// mutually exclusive, and the bar itself always stays the last row.
	aboveBar := m.renderBottomAboveBar(width, layout)

	// In fullscreen the composer owns every row above the shared bottom chrome;
	// the status bar and any open drawer remain visible.
	if m.input.Fullscreen() {
		if aboveBar != "" {
			return m.clipFrame(m.input.View()+"\n"+aboveBar+"\n"+status, m.height)
		}
		return m.clipFrame(m.input.View()+"\n"+status, m.height)
	}

	// The input editor renders its own prompt column and cursor across as many
	// rows as the buffer currently spans (up to maxInputRows).
	input := m.input.View()

	// Fallback transcript rows before the first size message; once sized the
	// viewport is pre-sized by relayout and pads its own content.
	rows := transcriptHeight(height)
	sized := m.width > 0 && m.height > 0

	var b strings.Builder
	if sized {
		// The viewport pads its content to exactly the rows relayout reserved.
		// A zero-height transcript (tiny terminal, or fixed chrome filling the
		// screen) renders nothing and must not emit a separator row either.
		if m.transcript.viewportHeight() > 0 {
			b.WriteString(m.transcript.view())
			b.WriteByte('\n')
		}
	} else {
		for i := 0; i < rows; i++ {
			b.WriteByte('\n')
		}
	}
	if m.running {
		if line := m.spinner.view(width); line != "" {
			b.WriteString(line)
			b.WriteByte('\n')
		}
	} else if m.compacting.active {
		// Between attempts nothing is in flight, so the spinner is parked — but the
		// sticky state is still on, and it has to be visible: the same row keeps
		// showing what failed and how to get out, instead of the composer silently
		// refusing every message.
		b.WriteString(m.compactingStatusLine(width))
		b.WriteByte('\n')
	}
	// The question tool's panel sits directly above the composer, which is the
	// free-text field while it is up (its rows are reserved by relayout).
	if ask := m.ask.view(m.theme, width, height); ask != "" {
		b.WriteString(ask)
		b.WriteByte('\n')
	}
	// The permission panel sits in the same slot while a side-effect tool waits
	// for approval (its rows are reserved by relayout as well).
	if perm := m.permission.view(m.theme, width, height); perm != "" {
		b.WriteString(perm)
		b.WriteByte('\n')
	}
	// The autocomplete popup, when open, renders just above the input line as an
	// overlay (it contributes no rows while idle, so the empty-shell layout is
	// unchanged).
	if picker := m.picker.view(width); picker != "" {
		b.WriteString(picker)
		b.WriteByte('\n')
	}
	// The /model chooser renders in the same slot while it is up.
	if chooser := m.modelPicker.view(width); chooser != "" {
		b.WriteString(chooser)
		b.WriteByte('\n')
	}
	if chooser := m.skillPicker.view(width); chooser != "" {
		b.WriteString(chooser)
		b.WriteByte('\n')
	}
	if form := m.skillArgForm.view(width); form != "" {
		b.WriteString(form)
		b.WriteByte('\n')
	}
	if chooser := m.mcpPicker.view(width); chooser != "" {
		b.WriteString(chooser)
		b.WriteByte('\n')
	}
	if menu := m.menu.view(width); menu != "" {
		b.WriteString(menu)
		b.WriteByte('\n')
	}
	// Pending input stays visible until the runtime actually drains it.
	if queue := promptQueueView(m.queuedPrompts(), width, m.compacting.active); queue != "" {
		b.WriteString(m.theme.System.Render(queue))
		b.WriteByte('\n')
	}
	// The selected-skills strip sits directly above the composer (relayout
	// reserves its row), so the user sees what the next message will carry.
	if chips := m.skillChips(width); chips != "" {
		b.WriteString(chips)
		b.WriteByte('\n')
	}
	b.WriteString(input)
	b.WriteByte('\n')
	if aboveBar != "" {
		b.WriteString(aboveBar)
		b.WriteByte('\n')
	}
	b.WriteString(status)
	if sized {
		return m.clipFrame(b.String(), height)
	}
	return b.String()
}

// renderedStatusBar returns the bar carrying the live sub-agent count, so the
// bar's hit map and its painted row never disagree about whether the sub-agent
// block exists.
func (m Model) renderedStatusBar() statusBar {
	bar := m.statusBar
	bar.SetSubagents(m.subagents.active())
	return bar
}

// activeStatusSection names the bar block painted in the active palette: the
// sub-agent block while its status drawer is open, otherwise the classic drawer
// section (if any).
func (m Model) activeStatusSection() statusSection {
	if m.subagents.active() > 0 && m.subagents.panelOpen && !m.statusPanel.open() {
		return sectionSubagent
	}
	return m.statusPanel.section
}

// renderBottomAboveBar renders the rows between the composer and the persistent
// status bar: the classic drawer when one is open, or the sub-agent preview and
// status rows while the sub-agent drawer is open.
func (m Model) renderBottomAboveBar(width int, layout bottomChromeLayout) string {
	if layout.statusMode {
		var parts []string
		if layout.previewShown {
			if preview := m.renderSubagentPreview(width, layout); preview != "" {
				parts = append(parts, preview)
			}
		}
		if layout.statusRows > 0 {
			if status := m.renderSubagentStatus(width, layout, time.Now()); status != "" {
				parts = append(parts, status)
			}
		}
		return strings.Join(parts, "\n")
	}
	if layout.statusDrawer {
		return m.statusPanelView(width)
	}
	return ""
}

// clipFrame trims content to height and records how many leading rows were
// dropped on the paint map, so a later click can translate screen rows using
// the frame that was actually shown. It does not call transcript.view(): the
// map belongs to the painted frame, not to whatever layout is live when the
// pointer event arrives.
func (m Model) clipFrame(content string, height int) string {
	drop := 0
	if height > 0 {
		if rows := strings.Count(content, "\n") + 1; rows > height {
			drop = rows - height
		}
	}
	if m.transcript.paint != nil {
		m.transcript.paint.drop = drop
	}
	return clipFrameToHeight(content, height)
}

// clipFrameToHeight trims leading rows when the assembled shell is taller than
// the terminal. Normal layouts reserve every row through relayout and already
// fit; this is the safety net for a very short terminal where the fixed chrome
// (composer, queue preview, an overlay, a drawer) adds up to more rows than the
// screen has. Trimming from the top keeps every bottom-anchored element — the
// status bar, the drawer hinged to it, the composer, and the click maps that
// address them — on the screen rows the layout says they occupy.
// frameClipDrop reports how many leading rows clipFrameToHeight removes from
// the assembled shell. Mouse coordinates are screen coordinates; the transcript
// click map is viewport coordinates, so consumers add this offset before
// consulting it. It is computed from the same assembly View paints, which keeps
// the shift honest even when an unusual chrome combination overflows.
func (m Model) frameClipDrop() int {
	if m.transcript.paint == nil {
		return 0
	}
	return m.transcript.paint.drop
}

func clipFrameToHeight(content string, height int) string {
	if height <= 0 {
		return content
	}
	rows := strings.Count(content, "\n") + 1
	if rows <= height {
		return content
	}
	drop := rows - height
	for i := 0; i < drop; i++ {
		idx := strings.IndexByte(content, '\n')
		if idx < 0 {
			return content
		}
		content = content[idx+1:]
	}
	return content
}

// applySelection overlays the mouse selection highlight onto the rendered
// content, inverting the selected cells like a terminal's own selection. Only
// rows the selection intersects are rewritten (as plain text with the span
// inverted); untouched rows keep their original coloring. It is a no-op when the
// selection is empty.
func (m Model) applySelection(content string) string {
	if m.sel.empty() {
		return content
	}
	start, end := m.sel.ordered()
	hi := lipgloss.NewStyle().Reverse(true)
	rows := strings.Split(content, "\n")
	for y := start.y; y <= end.y && y < len(rows); y++ {
		if y < 0 {
			continue
		}
		c0, c1, ok := rowRange(start, end, y)
		if !ok {
			continue
		}
		rows[y], _ = selectRow(rows[y], c0, c1, hi)
	}
	return strings.Join(rows, "\n")
}

// selectedText extracts the plain text under the current selection from the rows
// the user sees, joining rows with newlines and trimming each row's trailing
// padding so copied text has no ragged whitespace tail. It returns "" when the
// selection is empty.
func (m Model) selectedText() string {
	if m.sel.empty() {
		return ""
	}
	start, end := m.sel.ordered()
	rows := strings.Split(m.renderContent(), "\n")
	var b strings.Builder
	wrote := false
	for y := start.y; y <= end.y && y < len(rows); y++ {
		if y < 0 {
			continue
		}
		c0, c1, ok := rowRange(start, end, y)
		if !ok {
			continue
		}
		_, text := selectRow(rows[y], c0, c1, lipgloss.Style{})
		if wrote {
			b.WriteByte('\n')
		}
		b.WriteString(strings.TrimRight(text, " "))
		wrote = true
	}
	return b.String()
}

// refreshMenu re-derives the slash autocomplete popup from the buffer. The
// full-screen composer has no popup — its bottom rows belong to the hint bar —
// so a full-screen buffer never opens one. That also keeps normal-mode Enter
// from being routed to a hidden selection instead of the vim core.
func (m *Model) refreshMenu() {
	if m.input.Fullscreen() {
		return
	}
	m.menu.refresh(m.input.Value(), visibleCommands(m.commands))
}

// fullscreenRows sizes the composer from an already computed bottom layout.
// fullscreenMinRows remains the intentional tiny-terminal floor; clipping owns
// the resulting over-tall shell in that explicitly classified case.
func (m Model) fullscreenRows(layout bottomChromeLayout) int {
	if m.height <= 0 {
		return 0
	}
	return max(m.height-layout.totalRows(), fullscreenMinRows)
}

// relayout re-sizes the transcript to the rows left after reserving the status
// bar (1 row), the current input editor height, and any open autocomplete popup.
// It hands the transcript the full width; the transcript itself spends one column
// on the scrollbar only while its content overflows (see transcript.reflow), so a
// short conversation uses the whole width and shows no bar, while a scrolling one
// reserves the gutter — and that decision re-runs on every streamed line, not just
// on resize. It is called on every resize and after any edit that changes the
// input height or menu row count.
func (m *Model) relayout() {
	m.statusBar.SetSubagents(m.subagents.active())
	if m.width <= 0 || m.height <= 0 {
		return
	}
	// Width goes first for every layout: the composer wraps its draft as soon as
	// the terminal narrows, so its Height() must describe the new width before the
	// transcript is sized from it. The full-screen composer is additionally sized
	// from the rows left above the bar, so it shrinks when a drawer opens and
	// grows back when it closes.
	m.input.SetWidth(m.width)
	layout := m.bottomChromeLayout()
	if m.input.Fullscreen() {
		m.input.SetFullHeight(m.fullscreenRows(layout))
	}
	rows := m.height - m.input.Height() - m.menu.rows() - m.picker.rows() - m.modelPicker.rows() - m.skillPicker.rows() - m.skillArgForm.rows() - m.mcpPicker.rows() - m.skillChipsRows() - layout.totalRows() - m.ask.rows(m.theme, m.width, m.height) - m.permission.rows(m.theme, m.width, m.height) - promptQueueRows(m.queuedPrompts())
	if m.running || m.compacting.active {
		// The working spinner — or, between compaction attempts, the row explaining
		// the stuck compacting state — occupies the row just above the input.
		rows--
	}
	if rows < 0 {
		rows = 0
	}
	m.transcript.setSize(m.width, rows)
}

// contentWidth is the width the shell is painted at: the terminal width, or the
// 80-column fallback renderContent uses before the first size message.
func (m Model) contentWidth() int {
	if m.width > 0 {
		return m.width
	}
	return 80
}

// onStatusBar reports whether (x, y) is the status bar's own row — the last row of
// the shell. A press there belongs to the bar's drawers, not to text selection.
func (m Model) onStatusBar(x, y int) bool {
	if m.height <= 0 || y != m.height-1 {
		return false
	}
	return x >= 0 && x < m.contentWidth()
}

// pointerOverStatusPanel reports whether the terminal cell (x, y) belongs to the
// open status-bar drawer or to the bar under it. The wheel uses it to decide
// between scrolling the drawer's window and scrolling the transcript behind it.
func (m Model) pointerOverStatusPanel(x, y int) bool {
	layout := m.bottomChromeLayout()
	if layout.statusMode || !layout.statusDrawer || m.height <= 0 {
		return false
	}
	if x < 0 || x >= m.contentWidth() {
		return false
	}
	return y >= m.height-layout.totalRows() && y <= m.height-1
}

// pointerOverSubagentDrawer reports whether the terminal cell (x, y) belongs to
// the open sub-agent drawer's own rows or to the bar below it. The preview rows
// above are excluded: clicking them enters fullscreen, and the wheel there is
// not defined as selection navigation.
func (m Model) pointerOverSubagentDrawer(x, y int) bool {
	layout := m.bottomChromeLayout()
	if !layout.statusMode || m.height <= 0 {
		return false
	}
	if x < 0 || x >= m.contentWidth() {
		return false
	}
	top := m.height - layout.totalRows() + layout.previewRows()
	return y >= top && y <= m.height-1
}

// wheelSubagentDrawer scrolls the sub-agent drawer through its selection: the
// drawer window follows the selected row, so wheel up/down walk the list the
// same way ↑/↓ do, and an open preview follows the newly selected target.
func (m *Model) wheelSubagentDrawer(button tea.MouseButton) tea.Cmd {
	switch button {
	case tea.MouseWheelUp:
		m.subagents.selectUp()
	case tea.MouseWheelDown:
		m.subagents.selectDown()
	default:
		return nil
	}
	if m.inspector.mode != inspectorPreview || !m.subagents.hasSelection() {
		return nil
	}
	return m.openSubagentPreview(m.subagents.order[m.subagents.selected])
}

// onScrollbar reports whether the terminal cell (x, y) is the transcript's
// scrollbar: the rightmost column (relayout reserves m.width-1 for content, so
// the bar sits at column m.width-1) within the transcript's visible rows, which
// start at the top of the screen (row 0). It gates click-to-drag so presses in
// the body or on other chrome are left alone. When the content fits there is no
// bar (relayout reclaims the column), so it always returns false.
func (m Model) onScrollbar(x, y int) bool {
	if m.inspectorFullscreenVisible() {
		// The fullscreen inspector mask has no transcript scrollbar (spec §8.5).
		return false
	}
	if m.width <= 0 || !m.transcript.overflowing() {
		return false
	}
	h := m.transcript.viewportHeight()
	y += m.frameClipDrop()
	return x == m.width-1 && y >= 0 && y < h
}

// transcriptHeight returns the fallback number of rows for the transcript before
// the first size message arrives: the total minus the status bar and a single
// input row, floored at zero so tiny terminals never produce a negative extent.
func transcriptHeight(total int) int {
	h := total - 2
	if h < 0 {
		h = 0
	}
	return h
}

// handleHostEvent folds one host frame into the model. Each frame becomes the
// model's own tea message so the rendering state machines stay in one place;
// what moved to the host is the *wire* type, not the UI's behaviour.
//
// RunStarted and the two session-scoped frames are handled here because they
// have no pre-existing message of their own.
func (m Model) handleHostEvent(ev agenthost.Event) (tea.Model, tea.Cmd) {
	switch e := ev.(type) {
	case agenthost.RunStarted:
		m.applyRunStarted()
		return m, m.waitHostEvent()
	case agenthost.RebuildReady:
		// A remote host rebuilt its sequence from history (epoch change, ring
		// truncation, overflow). The frame sits at the rebuild's position in the
		// ordered stream, so everything delivered before it is behind the reset
		// and everything delivered after it is applied to the rebuilt transcript
		// (resync.go).
		return m.applyRebuildReady(e.Generation)
	case agenthost.TextDelta:
		return m.Update(textDeltaMsg{delta: e.Delta})
	case agenthost.ThinkingDelta:
		return m.Update(thinkingDeltaMsg{text: e.Text})
	case agenthost.TurnEnd:
		return m.Update(turnEndMsg{msg: e.Message, results: e.Results})
	case agenthost.ToolStart:
		return m.Update(toolStartMsg{id: e.ID, name: e.Name, input: e.Input, rawArgs: e.RawArgs})
	case agenthost.ToolEnd:
		return m.Update(toolEndMsg{id: e.ID, ok: e.OK, result: e.Result, details: e.Details})
	case agenthost.SubAgentProgress:
		return m.Update(subagentProgressMsg{
			id: e.ID, desc: e.Desc, activity: e.Activity, tokens: e.Tokens,
			blocks: e.Blocks, startedAt: e.StartedAt,
		})
	case agenthost.SubAgentEnd:
		return m.Update(subagentDoneMsg{id: e.ID})
	case agenthost.CompactionStart:
		return m.Update(compactionStartMsg{attempt: e.Attempt})
	case agenthost.CompactionProgress:
		// An automatic compaction names its run and its frames are ordered on one
		// channel with its start/result, so a non-empty RunID is routed
		// unconditionally. A manual /compact or /rebuild fallback carries an empty
		// RunID, and its reply (compactDoneMsg / rebuildDoneMsg) is a tea.Cmd reply
		// racing this frame reader: once the operation has settled, a late frame
		// would resurrect the live compaction blocks in an idle TUI and leave them
		// there, so it is dropped — but the reader is still re-armed, because
		// returning a nil command would break the frame chain.
		if e.RunID == "" && !m.manualMaintInFlight {
			return m, m.waitHostEvent()
		}
		return m.Update(compactionProgressMsg{attempt: e.Attempt, thinking: e.Thinking, text: e.Text, content: e.Content})
	case agenthost.Compaction:
		if e.RunID == "" {
			// A manual /compact emits its own Compaction frame so a wire observer
			// sees the outcome; the local TUI already folds the same result through
			// compactDoneMsg (readout, checkpoint card, save warning). Ignoring the
			// empty-RunID frame keeps it from being applied twice.
			return m, m.waitHostEvent()
		}
		return m.Update(compactionMsg{ev: e.Ev})
	case agenthost.ViewChanged:
		// Internal history projection consumed by the hub. The local TUI re-reads
		// history through SessionView / HistorySnapshot, so there is nothing to fold
		// here — only the reader re-arm.
		return m, m.waitHostEvent()
	case agenthost.Telemetry:
		return m.Update(telemetryMsg{ev: e.Ev})
	case agenthost.Done:
		return m.Update(runEndMsg{err: e.Err, saveWarning: e.SaveWarning})
	case agenthost.Notice:
		// A session-scoped note: the up-front image warning, or a prompt a hook
		// blocked. It has no RunID because it belongs to no run, and it is
		// informational, so it must not disturb a run that is already streaming.
		//
		// The reader is re-armed here rather than through an intermediate tea
		// message of its own. A Notice sits in the middle of a run's life — a
		// blocked prompt is followed by its Done — so a branch that returned no
		// command would sever the chain and leave the UI stuck in the running
		// state. Note also that a Note is published while the pump holds a run, so
		// the chain is already armed: this is a re-arm, never the first arm.
		m.transcript.addSystem("note: " + e.Text)
		m.relayout()
		return m, m.waitHostEvent()
	case agenthost.QueueUpdate:
		// The host's whole queue, republished: the preview above the composer is
		// the only consumer, and it never mutates the host's copy.
		m.queueItems = e.Items
		m.relayout()
		return m, m.waitHostEvent()
	case agenthost.ReloadNotice:
		// A session-scoped line about a reload (an explicit /reload or the
		// automatic one before a turn). It is informational, so it must not
		// disturb a run that is already streaming.
		m.transcript.addSystem(e.Text)
		// The automatic reload has no reloadDoneMsg of its own: the host swapped the
		// assembly before starting the turn and says so with this frame, so the
		// caches the UI holds have to follow here. A prompt template or a plugin
		// command that appeared on disk is in the host's catalog from this point on,
		// and a menu and /help that still listed the previous generation would make
		// the operator's own new command look missing.
		m.commands = m.commandsOfHost()
		m.syncFromSnapshot()
		m.refreshStatusCounts()
		m.relayout()
		return m, m.waitHostEvent()
	default:
		return m, m.waitHostEvent()
	}
}

// applyRunStarted marks the run live and arms the spinner. It is the shared
// body of a host RunStarted frame and of a rebuilt snapshot whose tail is one
// live run.
func (m *Model) applyRunStarted() {
	// A run is live. The spinner may already be turning (a prompt submitted
	// while a config reload was pending set it up), so only the label is
	// cleared here. When the run begins from the host instead of a
	// front-end Submit — a queued prompt popped after Done, a compaction
	// continuation — the tick chain may already have lapsed, so arm it when
	// this frame is what moved running from false to true.
	wasRunning := m.running
	m.running = true
	// A run owns the Cancel key and the write guards (spec §4.3), while the
	// pickers only handle keys under !running. An overlay left painted under
	// a host-started run (a queued prompt popped after Done, a compaction
	// continuation) would be a dead layer whose Esc falls through to
	// interruptOrQuit and cancels the run, so dismiss them with the guard.
	m.closeModalOverlays()
	m.spinner.unpin()
	if !wasRunning {
		m.spinner.begin(time.Now(), m.thinkingLabel())
	}
	m.relayout()
}

// endRunState ends the model's live run state the way a clean Done does: it
// releases any operator panel the run was blocked on, drops the running flag
// and parks the spinner. An open ask panel is answered with the answers it holds
// (releasing the blocked asker instead of dropping its panel silently: the run
// is over, so that answer is the honest close, and the buffered send never
// blocks the UI goroutine); an open permission panel is denied with the zero
// decision and closed, so it cannot linger over the composer or release an
// allow for a run that is over.
//
// It reports whether an operator panel was released, so the caller can re-arm
// the ask reader and give the composer the keyboard back (resumeOperatorInput).
// It never writes to the transcript: runEndMsg reports the error and save
// warning it was handed, and a rebuild snapshot carries no error to report.
//
// Both callers must end the run the same way, because a Done frame that was
// dropped from the stream and a rebuild snapshot that says no run is in flight
// describe the same fact (model.go runEndMsg, resync.go applyRebuildSnapshot).
func (m *Model) endRunState() (hadPanel bool) {
	if ask := m.ask; ask != nil {
		hadPanel = true
		if ask.reply != nil {
			select {
			case ask.reply <- agentcore.AskResponse{Answers: ask.answers}:
			default:
			}
		}
		m.ask = nil
	}
	if m.permission != nil {
		hadPanel = true
		if m.permission.reply != nil {
			select {
			case m.permission.reply <- agenthost.PermissionDecision{}:
			default:
			}
		}
		m.permission = nil
	}
	m.running = false
	m.spinner.unpin()
	m.spinner.stop()
	return hadPanel
}

// resumeOperatorInput returns the commands an ended run owes the operator after
// endRunState released a blocking panel: the ask/permission reader was paused
// while the panel was open, so re-arm it for the next request, and give the
// composer the keyboard back. It returns nothing when no panel was released, so
// an ordinary run end (or an idle rebuild) schedules no extra command.
func (m Model) resumeOperatorInput(hadPanel bool) []tea.Cmd {
	if !hadPanel {
		return nil
	}
	var cmds []tea.Cmd
	if c := m.waitAsk(); c != nil {
		cmds = append(cmds, c)
	}
	if f := m.input.Focus(); f != nil {
		cmds = append(cmds, f)
	}
	return cmds
}

// applyThinkingDelta folds one cumulative reasoning update into the streaming
// thinking block.
func (m *Model) applyThinkingDelta(text string) {
	m.transcript.setThinking(text)
}

// applyTextDelta folds one text increment into the streaming assistant block and
// moves the live readouts with it.
func (m *Model) applyTextDelta(delta string) {
	m.spinner.addTokens(delta)
	m.transcript.appendDelta(delta)
	// Grow the context readout as the answer streams, so the status bar moves
	// during a long turn rather than only when it ends.
	m.ctxMeter.addStream(delta)
	m.statusBar.SetContext(m.contextView())
}

// applyToolStart creates a rich tool-call card, indexes it by id for the later
// end event, appends it as an ordered transcript block (#389) and attaches to
// the call so its live views have somewhere to go. It returns the attachment's
// reader command (nil when there is no panel to read).
func (m *Model) applyToolStart(id, name string, input map[string]any, rawArgs string) tea.Cmd {
	card := &toolCard{id: id, name: name, input: input, rawArgs: rawArgs, state: cardRunning, bodyChanged: true}
	m.toolCards[id] = card
	m.lastToolCard = card
	m.transcript.addToolCard(card)
	// Attach at once and start consuming Views: the front-end's default is to
	// be there, so a tool that waits for one (WaitAttached) finds it instead of
	// degrading because nobody clicked. A failure is silent — the call may have
	// ended already — and the card simply stays a plain record.
	attach := m.attachTool(id)
	// A `task` tool call dispatches a sub-agent: open a status-panel row keyed by
	// the tool-call id (matching the later progress/end events) and record its
	// start so elapsed can be shown live (SPEC 4.4).
	if name == "task" && !processIsolatedTask(input) {
		m.subagents.add(id, taskDescription(input), time.Now())
	}
	m.relayout() // the new panel/card changes the transcript's available rows
	return attach
}

func processIsolatedTask(input map[string]any) bool {
	isolation, _ := input["isolation"].(string)
	return strings.EqualFold(strings.TrimSpace(isolation), "process")
}

// applyToolEnd closes one tool call's card and retires its attachment. For an
// asynchronous task launch it atomically migrates callID -> jobID instead of
// retiring the still-running child. Any resulting inspector Release is returned.
func (m *Model) applyToolEnd(id string, ok bool, result string, details any) tea.Cmd {
	// The call is over: drop the attachment through the one cleanup point, so
	// the attachment map, the sequence map, the focus stack and the focus itself
	// move together. This runs whether or not a view stream close arrived: the
	// host does not order the two faces, so a front-end that only saw the end
	// frame must still clean up.
	m.dropAttachment(id)
	// Flip the card's state and attach the parsed response tree. The card is
	// held by pointer in the transcript, so a reflow re-renders it in place.
	if card, exists := m.toolCards[id]; exists {
		state := cardWarn
		if ok {
			state = cardSuccess
		}
		// A tool that reported a diff (edit) gets a colored Diff section; the
		// diff is also embedded in the result text, so strip it there to keep
		// the card from showing the change twice (#560).
		diff := ""
		if d, hasDiff := ui.DiffFromDetails(details); hasDiff {
			diff = d
			result = stripDiffTail(result)
		}
		// A sub-agent's report is authored Markdown, so the card keeps the
		// verbatim text and renders it (see completeText); every other tool's
		// result is plain output and keeps the flattened nodes.
		if card.markdownBody() {
			card.completeText(state, result, diff)
		} else {
			card.complete(state, parseToolResult(result), diff)
		}
		m.transcript.reflow()
	}
	// A background launch returns its registry id in Details. Migrate before any
	// ordinary retire path, including when the card lookup was already completed.
	jobID := agentcore.JobIDFromDetails(details)
	if card, exists := m.toolCards[id]; exists && card.name == "task" && jobID != "" && jobID != id {
		if migrated, alreadyRetired := m.subagents.migrateID(id, jobID, time.Now()); migrated {
			if m.everLive == nil {
				m.everLive = make(map[string]bool)
			}
			m.everLive[jobID] = true
			// The inspector follows the row: its cached content moves to the job id,
			// the version is reset and the first fetch goes out at once with the
			// same watch identity (spec §8.4 M-7, §11.4).
			migrateCmd := m.migrateInspectorTarget(id, jobID)
			m.relayout()
			if alreadyRetired {
				return tea.Batch(migrateCmd, m.onSubagentRetired(jobID, retireObserved))
			}
			return migrateCmd
		}
		return nil
	}
	// Synchronous completion and launch failure share the one removal entry.
	before := m.subagents.active()
	cmd := m.onSubagentRetired(id, retireLaunchFail)
	if m.subagents.active() != before {
		m.relayout()
	}
	return cmd
}

// compactCmd runs one manual compaction attempt through the host, off the tea
// loop (it is a summarization model call). The host owns the maintenance slot,
// the gate and the persistence, so the result message carries only what the UI
// renders.
func (m Model) compactCmd() tea.Cmd {
	h := m.h
	return func() tea.Msg {
		res, err := h.Compact(context.Background())
		if err != nil {
			return compactDoneMsg{err: err}
		}
		msg := compactDoneMsg{
			summary:     res.Summary,
			applied:     res.Applied,
			noop:        res.NoOp,
			saveWarning: res.SaveWarning,
		}
		if res.Event != nil {
			msg.ev = *res.Event
		}
		return msg
	}
}

// rebuildCmd runs one /rebuild through the host, off the tea loop (the
// no-checkpoint fallback makes a summarization call).
func (m Model) rebuildCmd() tea.Cmd {
	h := m.h
	return func() tea.Msg {
		res, err := h.Rebuild(context.Background())
		return rebuildDoneMsg{summary: res.Summary, body: res.Body, err: err}
	}
}
