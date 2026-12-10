package tui

import (
	"bytes"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/cli"
	"github.com/roberChen/pigo/internal/cli/memstatus"
	"github.com/roberChen/pigo/internal/cli/perfcmd"
	"github.com/roberChen/pigo/internal/cli/prompts"
	"github.com/roberChen/pigo/internal/cli/status"
	"github.com/roberChen/pigo/internal/cli/ui"
	"github.com/roberChen/pigo/internal/diag"
	"github.com/roberChen/pigo/internal/memory"
	"github.com/roberChen/pigo/internal/perf"
	"github.com/roberChen/pigo/internal/runtime"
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

	// queue is the session's thread-safe prompt FIFO. A session-less model gets a
	// local queue so its keyboard/test path has the same behavior.
	queue *promptQueue

	// history holds previously submitted inputs (prompts and slash commands, in
	// order), and histIdx is the browse cursor into it: len(history) means "not
	// browsing — on the live draft", any smaller index points at a recalled entry.
	// histDraft stashes the in-progress buffer when browsing begins so ↓ past the
	// newest entry restores it. ↑/↓ walk history when the caret is on the first /
	// last line of the composer, so multi-line editing is unaffected.
	history   []string
	histIdx   int
	histDraft string

	// running is true while an agent run is draining through runCh. Additional
	// prompts are queued for steering/follow-up rather than starting another run.
	running bool
	// runCh is the bridge channel for the in-flight run, or nil when idle. Update
	// re-issues waitForEvent(runCh) after every bridged msg except runEndMsg.
	runCh chan tea.Msg

	// startRunFn launches an agent run for the submitted prompt, returning the
	// bridge channel and the first waitForEvent Cmd (see bridge.startRun). It is
	// bound to runSession.startRun by withSession (#392): the real binding
	// constructs an AgentContext + RunConfig from opts and the live session. It is
	// nil for a session-less model (the pure constructor / tests), in which case a
	// submit records the prompt but starts no run.
	startRunFn func(prompt string) (chan tea.Msg, tea.Cmd)

	// session is the assembled run/persistence state (store, header, growing
	// context, live config). It is nil for a session-less model; when set, the
	// model persists the conversation to ~/.pigo/sessions after each turn ends.
	session *runSession

	// interruptFn cancels the in-flight run (the first stage of the two-stage
	// interrupt, FR-14): pressing Esc / Ctrl+C while running signals the run to
	// stop rather than quitting the program. It is a seam wired alongside
	// startRunFn by session assembly (#392) — typically the run ctx's cancel
	// func. Until then it may be nil, in which case an interrupt while running is
	// a safe no-op (the pump keeps draining until it ends on its own).
	interruptFn func()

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

	// slash is the shared slash-command registry (#383) the TUI consults exactly
	// as the REPL does: /model, /help, user templates, plugin commands and skills.
	// It is bound to live so a /model switch mutates the same config the run loop
	// reads. Built in NewModel (built-ins + disk templates) and rebuilt in
	// withSession against the session's live config.
	slash *runtime.SlashRegistry
	// live is the mutable run configuration the /model command switches. In a
	// session-bound model it is the SAME pointer the run loop reads (set by
	// withSession), so a switch takes effect on the next turn.
	live *cli.LiveConfig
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

	// toolCards indexes the rich tool-call cards (#389, US-006) by tool-call id so
	// a toolEndMsg can locate the card started earlier and flip its state / attach
	// the parsed response. Each card is also appended to the transcript as an
	// ordered block (by pointer), so mutating one here re-renders it inline on the
	// next reflow.
	toolCards map[string]*toolCard
	// lastToolCard points at the most recently started card; Ctrl+O toggles its
	// expanded state and re-flows the transcript when no card is selected.
	lastToolCard *toolCard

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

	// subagents is the ordered set of live sub-agents dispatched by the `task`
	// tool (SPEC 4.4, US-006). Rows are refreshed from the session's live-child
	// registry on the frame clock (never from a per-token event) and retired when
	// the registry stops reporting them. View renders it as a multi-line panel
	// just above the spinner; it contributes zero rows when empty.
	subagents subagentPanel
	// liveSeen is the id set of the last live-registry snapshot, used to retire
	// rows whose child settled (including a synchronous child in an interrupted
	// run, whose tool end never arrived).
	liveSeen map[string]struct{}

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

	// compacting is the sticky compacting state (compactstate.go): once a
	// compaction starts, the session stays in it until one attempt succeeds. It
	// gates the composer down to allowlisted commands plus Enter-to-retry, and it
	// is what keeps an aborted or failed attempt from looking like the end of the
	// compaction. Kept separate from running, which means only "something is in
	// flight": between two attempts nothing is running yet the state is still on.
	compacting compactState
}

// NewModel builds the root model from the assembled Options. It reads the
// current working directory (for the status bar's path display and git probe)
// and assembles the shared slash-command registry (#391), which reads the user
// prompt-template dirs (~/.pigo/{commands,prompts}) and the pre-loaded skills;
// missing dirs are not an error. The registry is bound here to a live config
// derived from Options; withSession rebinds it to the session's live config so a
// /model switch reaches the run loop.
func NewModel(opts Options) Model {
	cwd, err := os.Getwd()
	if err != nil {
		cwd = ""
	}
	theme := DefaultTheme()
	live := &cli.LiveConfig{
		Model:         opts.Model,
		ProviderName:  opts.ProviderName,
		Provider:      opts.Provider,
		BaseURL:       opts.BaseURL,
		Protocol:      opts.Protocol,
		ThinkingLevel: opts.ThinkingLevel,
	}
	live.RefreshCompaction()
	m := Model{
		opts:         opts,
		theme:        theme,
		transcript:   newTranscript(theme),
		input:        newInput(),
		queue:        &promptQueue{},
		cwd:          cwd,
		statusBar:    newStatusBar(theme, opts, cwd),
		toolCards:    make(map[string]*toolCard),
		slash:        newSlashRegistry(opts, live),
		live:         live,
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
	// --image seeds the composer with the references (not a submitted prompt) so
	// the user writes the question around them, matching the REPL's prefill.
	if opts.InitialInput != "" {
		m.input.SetValue(opts.InitialInput)
	}
	return m
}

// withSession binds the assembled run session to the model: it wires the real
// run seam (startRunFn) and, for a resumed session, replays the prior history
// into the transcript (tool cards included) so the user sees the conversation so
// far before entering interactive mode. Run calls it right after NewModel; the
// session-less constructor path (tests, pure construction) leaves startRunFn nil.
func (m Model) withSession(s *runSession, history []agentcore.Message) Model {
	m.session = s
	m.queue = &s.queue
	m.startRunFn = s.startRun
	m.interruptFn = s.interrupt
	// Rebind the registry to the session's own one (assembled against s.live, the
	// very config the run loop reads via buildConfig) so /model mutates the live
	// config, /trust reaches the session's trust manager (registered in
	// newRunSessionWithStore), and /status can list skill/plugin/user commands.
	m.live = s.live
	m.slash = s.slash
	m.transcript.addBanner(renderBanner(m.theme, m.opts, m.cwd))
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

// refreshStatusCounts re-reads the inventory the status bar summarizes — how many
// skills the session loaded and how many MCP servers are active of how many
// configured — and pushes it into the bar. Both can change after assembly (a
// reload rebinds the session's skills and MCP manager; an MCP switch reconnects
// servers), so this is called wherever that could have happened. It reads the same
// sources the /skill and /mcp drawers list, so the bar's counts and their drawers
// cannot disagree.
func (m *Model) refreshStatusCounts() {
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
func (m Model) Init() tea.Cmd {
	return tea.Batch(fetchGitCmd(m.cwd), m.input.Focus(), waitDiag(m.diags), func() tea.Msg {
		return tea.RequestBackgroundColor()
	})
}

// Update implements tea.Model. It tracks the terminal size, drives the minimal
// input line, starts runs on submit, and pumps bridged run events into the
// transcript and status bar. It quits on the standard exit keys (Ctrl+C /
// Ctrl+D).
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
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
			m.input.SetFullHeight(m.fullscreenRows())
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
		// drawer's own window: the pointer says which list the user means.
		if m.statusPanel.open() && m.pointerOverStatusPanel(msg.X, msg.Y) {
			switch msg.Button {
			case tea.MouseWheelUp:
				m.scrollStatusPanel(-1)
			case tea.MouseWheelDown:
				m.scrollStatusPanel(1)
			}
			return m, nil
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
			if m.onStatusBar(msg.X, msg.Y) {
				// A click on a clickable block toggles its drawer; a click on a
				// display-only block leaves the bar alone. Either way the bar owns the
				// press, so no text selection starts (a stale highlight is dropped).
				m.sel = selection{}
				if section, ok := m.statusBar.sectionAt(msg.X, m.contentWidth(), m.statusPanel.section); ok {
					m.statusPanel.toggle(section)
					m.relayout()
				}
				return m, nil
			}
			if row, ok := m.statusPanelRowAt(msg.Y); ok {
				m.sel = selection{}
				return m.activateStatusRow(row)
			}
			if id, ok := m.subagentAtScreenY(msg.Y); ok {
				m.sel = selection{}
				m.subagents.toggleID(id)
				m.relayout()
				return m, nil
			}
			if m.onScrollbar(msg.X, msg.Y) {
				m.draggingScrollbar = true
				m.transcript.scrollToRow(msg.Y)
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
			m.transcript.scrollToRow(msg.Y)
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

	case questionAskedMsg:
		// The question tool is blocked on the run goroutine until the operator
		// answers: show the batch, make the composer the free-text field, and keep
		// draining the run so the spinner and cancel path stay live.
		m.ask = newAskPrompt(msg.questions, msg.reply)
		// Mirror the questions to a paired browser so a remote observer sees why the
		// run paused (the answers are still given on the terminal).
		m.remoteEcho(remoteAskEcho(msg.questions))
		m.input.Clear()
		m.menu.close()
		m.spinner.pin("Waiting for your answer")
		m.relayout()
		return m, tea.Batch(m.input.Focus(), m.pumpNext())

	case spinnerTickMsg:
		// Children outlive one foreground stream (background ones outlive every run).
		// Poll the registry's immutable digests on this existing frame clock; a
		// settled row is retired and relaid out here, including while idle.
		m.refreshLiveChildren()
		if !m.running && m.subagents.active() == 0 {
			return m, nil
		}
		if m.running {
			m.spinner.advance()
		}
		// Queue drains happen on the run goroutine; refresh the visible pending
		// preview on the UI clock without sharing mutable queue storage.
		m.relayout()
		return m, m.tickSpinner()

	case thinkingDeltaMsg:
		// Reasoning streams as a dim, capped block above the answer. It is not
		// echoed to a remote viewer: the client shows the answer, not the model's
		// internal deliberation.
		m.transcript.setThinking(msg.text)
		return m, m.pumpNext()

	case textDeltaMsg:
		m.spinner.addTokens(msg.delta)
		m.transcript.appendDelta(msg.delta)
		m.remoteEcho(msg.delta)
		// Grow the context readout as the answer streams, so the status bar moves
		// during a long turn rather than only when it ends.
		m.ctxMeter.addStream(msg.delta)
		m.statusBar.SetContext(m.contextView())
		return m, m.pumpNext()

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
		return m, m.pumpNext()

	case toolStartMsg:
		// Create a rich tool-call card, index it by id for the later end event, and
		// append it as an ordered transcript block so it renders inline (#389).
		card := &toolCard{id: msg.id, name: msg.name, input: msg.input, rawArgs: msg.rawArgs, state: cardRunning}
		m.toolCards[msg.id] = card
		m.lastToolCard = card
		m.transcript.addToolCard(card)
		m.remoteEcho("\n· " + msg.name + "\n")
		// A `task` tool call dispatches a sub-agent: open a status-panel row keyed by
		// the tool-call id (matching the later progress/end events) and record its
		// start so elapsed can be shown live (SPEC 4.4).
		if msg.name == "task" {
			m.subagents.add(msg.id, taskDescription(msg.input), time.Now())
			m.relayout() // the new panel row shrinks the transcript to fit
		}
		return m, m.pumpNext()

	case toolUpdateMsg:
		// Child text remains available through the ordinary tool result card. The
		// inspector deliberately consumes only SubAgentProgressEvent metadata.
		return m, m.pumpNext()

	case subagentProgressMsg:
		// Activity-boundary snapshots keep the wire cheap; per-token detail comes
		// from the live registry on the frame clock. observe also creates a row for
		// a late/out-of-order first event and ignores settled ids (SPEC 5.4).
		if m.subagents.observe(agentcore.SubAgentProgressEvent{
			ToolCallID: msg.id, Description: msg.desc, Activity: msg.activity,
			Tokens: msg.tokens, Blocks: msg.blocks, StartedAt: msg.startedAt,
		}, time.Now()) {
			m.relayout()
		}
		return m, m.pumpNext()

	case subagentDoneMsg:
		// The sub-agent settled: retire its panel row. This is the only retire signal
		// a background child gets — it outlives the tool call that launched it, so its
		// progress events are keyed by the job id while that call's toolEndMsg carries
		// the tool-call id. retire tombstones the id, so a late progress event cannot
		// resurrect the row.
		if m.subagents.retire(msg.id) {
			m.relayout()
		}
		return m, m.pumpNext()

	case toolEndMsg:
		// Flip the card's state and attach the parsed response tree. The card is
		// held by pointer in the transcript, so a reflow re-renders it in place.
		if card, ok := m.toolCards[msg.id]; ok {
			state := cardWarn
			if msg.ok {
				state = cardSuccess
			}
			// A tool that reported a diff (edit) gets a colored Diff section; the
			// diff is also embedded in the result text, so strip it there to keep
			// the card from showing the change twice (#560).
			result := msg.result
			diff := ""
			if d, ok := ui.DiffFromDetails(msg.details); ok {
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
		// Retire the sub-agent's status-panel row (a no-op for non-task tools whose id
		// was never added), reclaiming its reserved height. remove tombstones the id,
		// so progress still in flight cannot resurrect the row.
		if m.subagents.remove(msg.id) {
			m.relayout()
		}
		return m, m.pumpNext()

	case telemetryMsg:
		// Adopt the run-end summary (authoritative: the loop computed it from the
		// settled context after any compaction) into the context readout, and retain
		// the event on the session's telemetry holder so /status can render the
		// cumulative + last-run telemetry report (US-002, #292). Then keep the pump
		// running.
		m.ctxMeter.observeTelemetry(msg.ev)
		m.statusBar.SetContext(m.contextView())
		if m.session != nil && m.session.telemetry != nil {
			m.session.telemetry.Fold(msg.ev)
		}
		return m, m.pumpNext()

	case compactionStartMsg:
		m.beginAutomaticCompact(msg.attempt)
		// The loop is summarizing again. It re-emits this per attempt, so the label
		// carries the counter rather than restarting at "compacting" each time: a
		// summarizer that is failing shows a climbing attempt number, which is the
		// difference between "still working" and "wedged".
		if msg.attempt > 1 {
			m.spinner.pin(fmt.Sprintf("Compacting conversation (attempt %d)", msg.attempt))
		} else {
			m.spinner.pin("Compacting conversation")
		}
		return m, m.pumpNext()

	case compactionMsg:
		if msg.ev.Retrying {
			m.failAutomaticCompact(msg.ev.Attempt, msg.ev.ErrorMessage)
			// An intermediate failure: the loop will retry on its own, so the
			// compacting state stays up and nothing is filed in the transcript. A
			// card per attempt would bury the conversation under identical failures
			// for a compaction that has not happened yet.
			m.spinner.pin("Compacting conversation (retrying)")
			return m, m.pumpNext()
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
			return m, m.pumpNext()
		}
		m.endCompact()
		if m.session != nil {
			m.session.compacted = true
		}
		// The context just shrank: reflect the loop's post-compaction count right
		// away instead of waiting for the run-end telemetry.
		m.ctxMeter.observeCompaction(msg.ev)
		m.statusBar.SetContext(m.contextView())
		m.addCompactionCard(msg.ev)
		return m, m.pumpNext()

	case diagMsg:
		return m.handleDiag(msg)

	case reloadDoneMsg:
		// A config reload finished (explicit /reload or the automatic pickup before a
		// turn): clear the spinner, apply the new assembly on the UI goroutine, report
		// what changed, and start the turn that was waiting for it.
		m.spinner.unpin()
		m.spinner.stop()
		m.running = false
		if msg.err != nil {
			m.transcript.addSystem("config reload failed: " + msg.err.Error() + " (still using the previous configuration)")
		} else if m.session != nil && msg.res != nil {
			m.session.applyReload(msg.res)
			m.live = m.session.live
			m.slash = m.session.slash
			// Skills may have been added or removed by the reload: drop chips that
			// no longer resolve (arguments included) so the next message never
			// claims a skill that is gone.
			if len(m.selectedSkills) > 0 {
				kept := m.selectedSkills[:0]
				for _, sel := range m.selectedSkills {
					if prompts.FindSkill(m.session.skills, sel.Name) != nil {
						kept = append(kept, sel)
					}
				}
				m.selectedSkills = kept
			}
			for _, line := range msg.res.Summary {
				m.transcript.addSystem(line)
			}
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
		// ending the busy state here is always correct.
		m.spinner.unpin()
		m.spinner.stop()
		m.running = false
		if msg.name != "" {
			delete(m.mcpPicker.pending, msg.name)
		}
		if m.session != nil {
			m.session.syncMCPTools()
		}
		// The active count on the bar and the mcp drawer both follow the manager.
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
		// One manual /compact attempt reported. Compaction is sticky: a failed or
		// aborted attempt is NOT an exit from the compacting state — the context is
		// still over budget, so the next thing the operator could type would go into
		// a conversation the model cannot fit. The attempt ends (spinner off, no
		// run in flight) but the state stays on, waiting for Enter to retry or for
		// one of the exits.
		m.spinner.unpin()
		m.spinner.stop()
		m.running = false
		if msg.err != nil {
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
		m.transcript.addSystem(msg.summary)
		if msg.applied {
			// Same folding as a live CompactionEvent: the readout collapses to the
			// loop's post-compaction count, and the checkpoint becomes a card so the
			// operator can read what replaced the folded turns.
			m.ctxMeter.observeCompaction(msg.ev)
			m.statusBar.SetContext(m.contextView())
			m.addCompactionCard(msg.ev)
			// Persist now rather than waiting for the next turn end: the session file
			// is what a resume replays, and compacting then quitting is a normal thing
			// to do.
			if m.session != nil {
				if err := m.session.persist(); err != nil {
					m.transcript.addSystem("Session save failed: " + err.Error())
				}
			}
		}
		m.relayout()
		if next, cmd, ok := m.startNextQueuedPrompt(); ok {
			return next, cmd
		}
		return m, nil

	case rebuildDoneMsg:
		// A manual /rebuild finished: clear the pinned "Preparing conversation
		// context…" spinner (no run is pumping, so stop it and drop out of the
		// running state) and report the outcome. rebuild() already applied the
		// rebuilt messages and set session.compacted on success.
		m.spinner.unpin()
		m.spinner.stop()
		m.running = false
		if msg.err != nil {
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

	case noticeMsg:
		// A session-level note queued ahead of a run's first event (e.g. the prompt
		// carried an image the selected model cannot accept). It is informational,
		// so it must not disturb the running spinner.
		m.transcript.addSystem("note: " + msg.text)
		m.relayout()
		return m, nil

	case runEndMsg:
		m.running = false
		m.runCh = nil
		m.ask = nil
		m.spinner.stop()
		// Rows are keyed by the id the child's registry entry uses. Anything the
		// live registry no longer reports is settled and must be dropped; a
		// background child that outlives this run stays.
		m.refreshLiveChildren()
		m.retireUnregisteredRows()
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
		m.relayout()
		if msg.err != nil {
			m.transcript.addSystem("Run ended: " + msg.err.Error())
		}
		// Persist the turn's new messages as a branch so the conversation survives
		// exit and can be resumed (FR-16). This is race-free: the pump goroutine
		// owns agentCtx.Messages during the run and only sends runEndMsg after
		// DrainStream returns (loop done), so no goroutine is still writing the
		// context when persist reads it here on the tea goroutine. A save failure
		// is surfaced but non-fatal.
		if m.session != nil {
			if err := m.session.persist(); err != nil {
				m.transcript.addSystem("Session save failed: " + err.Error())
			}
			// Re-seed from the settled message list: the run goroutine is done, so
			// reading the context here is safe and gives the most accurate figure
			// (it also covers runs whose provider never reported usage).
			m.seedContextMeter()
		}
		// Re-probe git since a run may have changed the working tree. If input
		// arrived after the runtime's final follow-up poll, continue immediately.
		if next, cmd, ok := m.startNextQueuedPrompt(); ok {
			return next, tea.Batch(cmd, fetchGitCmd(m.cwd))
		}
		// The tick armed when the run started is still pending; it now doubles as
		// the background-inspector clock. Arming another here would fork the loop.
		return m, fetchGitCmd(m.cwd)

	case remoteInputMsg:
		// Remote input follows the same FIFO as local input. Slash commands retain
		// their control behavior; ordinary prompts are steered at the next boundary.
		text := strings.TrimSpace(msg.text)
		if text == "" {
			return m, m.waitRemoteInput()
		}
		var cmd tea.Cmd
		var next tea.Model = m
		if strings.HasPrefix(text, "/") {
			next, cmd = m.runSlash(text)
		} else {
			m.transcript.addUser(text)
			m.remoteEcho("\n> " + text + "\n")
			if (m.running && m.runCh != nil) || m.compacting.active {
				m.enqueuePrompt(text, text)
			} else if !m.running {
				next, cmd = m.startPrompt(text)
			}
			m.relayout()
		}
		m = next.(Model)
		return m, tea.Batch(cmd, m.waitRemoteInput())
	}
	return m, nil
}

// handleKey processes a key press. It resolves the keys the shell owns —
// two-stage interrupt/quit, prompt submit, transcript scrolling — and delegates
// everything else (character entry, in-buffer cursor movement, Shift+Enter
// newline) to the input editor while idle. Keys are matched via KeyPressMsg
// .String() so the mapping is terminal-independent.
func (m Model) handleKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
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

	// A pending question batch from the question tool owns the keyboard. In the
	// answering stage a digit picks the option at that position, Space toggles the
	// highlighted one, Enter/Tab commit this answer and move on (the last one moves
	// to the review screen), PgUp/PgDn scroll a long question, and Esc / Ctrl+C
	// cancels the run. Everything else edits the composer, which is the free-text
	// "other" answer. The review stage only navigates and submits.
	if m.ask != nil {
		return m.handleAskKey(msg)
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

	// With an empty composer, ↑/↓ select live sub-agent rows and Enter expands
	// their message chain (one line per block, detail previews included). Typing a
	// draft returns arrows to editing.
	// Esc is the one-key escape back to the composer: with a row selected it drops
	// the selection AND re-focuses the input box in a single press, so arrowing into
	// the panel is never a trap. With no selection Esc falls through to its
	// two-stage interrupt role below. The Value()=="" guard is a safety net for the
	// rare case where text reached the buffer (e.g. a paste): then arrows edit the
	// buffer rather than the panel.
	// While a run streams the composer is disabled, so arrows belong to the panel.
	// While idle they must keep recalling prompt history unless a row is already
	// selected (Enter then expands it, Esc leaves the panel).
	panelOwnsArrows := m.running || m.subagents.hasSelection()
	if panelOwnsArrows && m.subagents.active() > 0 && m.input.Value() == "" {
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
			m.subagents.toggleExpand()
			m.relayout()
			return m, nil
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
			m.shutdownRemote()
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
			m.input.SetFullscreen(true, m.fullscreenRows())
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

// submit accepts the current buffer. Idle input starts a run; during a run it
// enters the session FIFO and is injected after the next tool batch, or before
// the current run settles. The editor is cleared but never locked.
func (m Model) submit() (tea.Model, tea.Cmd) {
	raw := strings.TrimSpace(m.input.Value())
	prompt := strings.TrimSpace(m.expandImages(m.expandPastes(m.input.Value())))
	if prompt == "" {
		return m, nil
	}
	// Control operations (MCP switching, reload, manual compaction) also use the
	// running flag, but have no run channel. Keep their existing busy guard; only
	// an actual agent run accepts queued input.
	if m.running && m.runCh == nil {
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
	// A "/name ..." line is a slash-command invocation, not a prompt: resolve it
	// against the shared registry (same as the REPL) rather than sending it to the
	// agent verbatim.
	if strings.HasPrefix(prompt, "/") {
		return m.runSlash(prompt)
	}
	// Selected skills are injected into the message the model receives (the
	// transcript keeps what the user actually typed). The selection is one-shot:
	// it is cleared as the message is sent, so a later turn does not inherit it.
	display := prompt
	composed := m.composeWithSkills(prompt)
	m.transcript.addUser(display)
	m.remoteEcho("\n> " + display + "\n")
	m.clearSelectedSkills()
	m.input.Clear()
	m.menu.close()
	if m.running || m.compacting.active {
		m.enqueuePrompt(composed, display)
		m.relayout()
		return m, nil
	}
	m.relayout()
	return m.startPrompt(composed)
}

// enqueuePrompt accepts input without touching AgentContext. The run goroutine
// drains it at a steering/follow-up boundary; runEnd is the final race-safe
// fallback when the run settled just before this enqueue.
func (m *Model) enqueuePrompt(prompt, display string) {
	if m.queue == nil {
		m.queue = &promptQueue{}
	}
	m.queue.add(prompt, display)
}

func (m Model) queuedPrompts() []queuedPrompt {
	if m.queue == nil {
		return nil
	}
	return m.queue.snapshot()
}

// startNextQueuedPrompt bridges the small race between the runtime's last
// follow-up poll and a UI enqueue. It runs only after the old run has fully
// drained and persisted, so starting the next run cannot overlap context writes.
func (m Model) startNextQueuedPrompt() (tea.Model, tea.Cmd, bool) {
	if m.compacting.active || m.queue == nil || m.startRunFn == nil {
		return m, nil, false
	}
	item, ok := m.queue.pop()
	if !ok {
		return m, nil, false
	}
	next, cmd := m.startPrompt(item.prompt)
	return next, cmd, true
}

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

// runSlash resolves a slash-command line against the shared registry and folds
// its outcome into the transcript, mirroring the REPL's dispatch: the invocation
// is echoed as a user block; an action command's status (e.g. /help, /model)
// renders as a system block; a prompt/skill command's expanded text starts a
// run; a hybrid (plugin) command shows its notifications then runs its prompt.
// An unknown command surfaces the resolver error as a system block.
func slashNeedsIdleContext(line string) bool {
	fields := strings.Fields(strings.TrimSpace(line))
	if len(fields) == 0 {
		return false
	}
	switch strings.ToLower(strings.TrimPrefix(fields[0], "/")) {
	case "mcp", "memory", "status", "perf", "session", "compact", "rebuild", "reload", "resume", "new":
		return true
	default:
		return false
	}
}

func (m Model) runSlash(line string) (tea.Model, tea.Cmd) {
	// /exit and /quit terminate the TUI, mirroring the REPL loop which intercepts
	// them before slash resolution. They register only as no-op /help builtins, so
	// without this the registry would resolve them to an empty action.
	if line == "/exit" || line == "/quit" {
		m.shutdownRemote()
		m.quitting = true
		return m, tea.Quit
	}
	// The run goroutine owns the live context and tool registry. Commands that
	// read or replace those objects remain unavailable until runEnd; prompt-
	// producing commands are still allowed and startPrompt queues their output.
	if m.running && m.runCh != nil && slashNeedsIdleContext(line) {
		m.transcript.addUser(line)
		m.input.Clear()
		m.menu.close()
		m.transcript.addSystem("(command unavailable while a run is in progress)")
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
		var buf bytes.Buffer
		var store *memory.Store
		var memoryRoot, sessionID string
		var msgs agentcore.MessageList
		if m.session != nil {
			store = m.session.memstore
			memoryRoot = m.session.memoryRoot
			sessionID = m.session.header.ID
			msgs = m.session.agentCtx.Messages
		}
		// The trigger figures come from the same resolved plan buildConfig installs
		// on the loop, so /memory cannot describe a threshold the run would ignore.
		memstatus.RunMemory(&buf, store, memoryRoot, sessionID, msgs, m.live.CompactionDetail())
		m.transcript.addSystem(strings.TrimRight(buf.String(), "\n"))
		m.relayout()
		return m, nil
	}
	// /status is intercepted before registry resolution (like /memory): it prints
	// the shared runtime/context/project/credentials/telemetry report, which reads
	// the session's live collaborators (live config, trust manager, telemetry
	// holder, slash registry) that a slash Action closure (string→string) cannot
	// reach. The rendering lives in the shared status package so the TUI and the
	// REPL produce byte-identical output.
	if line == "/status" || strings.HasPrefix(line, "/status ") {
		m.transcript.addUser(line)
		m.input.Clear()
		m.menu.close()
		if m.session == nil {
			m.transcript.addSystem("(status unavailable: no active session)")
			m.relayout()
			return m, nil
		}
		var buf bytes.Buffer
		status.RunStatus(&buf, m.session)
		m.transcript.addSystem(strings.TrimRight(buf.String(), "\n"))
		m.relayout()
		return m, nil
	}
	// /perf is intercepted before registry resolution (like /memory): it reads the
	// process-wide stage measurements plus the live session's size (messages,
	// context window), state a slash Action closure cannot reach. "/perf reset"
	// clears the counters afterwards so the next reproduction starts from zero.
	if line == "/perf" || strings.HasPrefix(line, "/perf ") {
		m.transcript.addUser(line)
		m.input.Clear()
		m.menu.close()
		in := perfcmd.Input{Reset: perfcmd.ResetArg(line)}
		if m.session != nil {
			in.SessionID = m.session.header.ID
			in.Model = m.live.Model
			in.Provider = m.live.ProviderName
			in.Messages = len(m.session.agentCtx.Messages)
			in.ContextWindow = m.live.ContextWindow
		}
		var buf bytes.Buffer
		perfcmd.RunPerf(&buf, in)
		m.transcript.addSystem(strings.TrimRight(buf.String(), "\n"))
		m.relayout()
		return m, nil
	}
	// /session is intercepted before registry resolution (like /memory): it prints
	// the conversation summary (session id, message count, estimated tokens, model/
	// provider, created time, compaction count) from the live context — state a
	// slash Action closure cannot reach. The rendering is shared with the REPL.
	if line == "/session" {
		m.transcript.addUser(line)
		m.input.Clear()
		m.menu.close()
		if m.session == nil {
			m.transcript.addSystem("(session unavailable: no active session)")
			m.relayout()
			return m, nil
		}
		var buf bytes.Buffer
		m.session.renderSession(&buf)
		m.transcript.addSystem(strings.TrimRight(buf.String(), "\n"))
		m.relayout()
		return m, nil
	}
	// /compact is intercepted before registry resolution (like /rebuild): it runs
	// the summarizer as an agent stream and replaces the message list in place,
	// neither of which a string→string slash Action can do. Its registry entry
	// exists only so /help lists it.
	//
	// A mid-run request is refused rather than queued: during a run the pump
	// goroutine owns agentCtx.Messages, so compacting it from here would race the
	// loop. A typed command, drawer click or remote-control line can reach this
	// check while the run owns the context, so it is not decorative.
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
		if m.session == nil {
			m.transcript.addSystem("(compact unavailable: no active session)")
			m.relayout()
			return m, nil
		}
		m.beginCompact()
		m.spinner.begin(time.Now(), m.thinkingLabel())
		m.spinner.pin("Compacting conversation (attempt 1)")
		m.running = true
		m.relayout()
		return m, tea.Batch(m.session.compactCmd(), m.tickSpinner())
	}
	// /rebuild is intercepted before registry resolution (like /exit): it
	// reconstructs the shared context from a persisted checkpoint (or falls back
	// to compaction) and replaces the message list in place — work a slash Action
	// closure cannot do. It reuses the compacting-indicator: the spinner is armed
	// and pinned to "Preparing conversation context…" while the rebuild runs off
	// the tea loop, and rebuildDoneMsg clears it and reports the result.
	if line == "/rebuild" {
		m.transcript.addUser(line)
		m.input.Clear()
		m.menu.close()
		if m.session == nil {
			m.transcript.addSystem("(rebuild unavailable: no active session)")
			m.relayout()
			return m, nil
		}
		m.spinner.begin(time.Now(), m.thinkingLabel())
		m.spinner.pin("Preparing conversation context")
		m.running = true
		m.relayout()
		return m, tea.Batch(m.session.rebuildCmd(), m.tickSpinner())
	}
	// /reload is intercepted before registry resolution (like /rebuild): it re-reads
	// the config layers and swaps the session onto the newly assembled tools, prompt,
	// hooks, skills and MCP connections — state a slash Action closure cannot reach.
	// It runs off the tea loop because connecting MCP servers can block.
	if line == "/reload" {
		m.transcript.addUser(line)
		m.input.Clear()
		m.menu.close()
		if m.session == nil {
			m.transcript.addSystem("(reload unavailable: no active session)")
			m.relayout()
			return m, nil
		}
		m.spinner.begin(time.Now(), m.thinkingLabel())
		m.spinner.pin("Reloading configuration")
		m.running = true
		m.relayout()
		return m, tea.Batch(m.session.reloadCmd(""), m.tickSpinner())
	}
	// /remote-control is intercepted before registry resolution (like /rebuild):
	// it starts/stops the LAN mirror server, which owns state (server, bridge,
	// listener Cmd) a string→string slash Action cannot hold.
	if line == "/remote-control" || strings.HasPrefix(line, "/remote-control ") {
		return m.runRemoteControl(line)
	}
	m.transcript.addUser(line)
	m.input.Clear()
	m.menu.close()
	m.relayout()
	if m.slash == nil {
		m.transcript.addSystem("Slash commands unavailable")
		return m, nil
	}
	outcome, err := m.slash.ResolveOutcome(line)
	if err != nil {
		m.transcript.addSystem(err.Error())
		return m, nil
	}
	if outcome.Message != "" {
		m.transcript.addSystem(outcome.Message)
	}
	// A live-state command (/model, /think) may have mutated m.live; sync the
	// status bar so the model/thinking segments reflect the switch immediately.
	if m.live != nil {
		m.statusBar.SetModel(m.live.Model)
		m.statusBar.SetThinking(string(m.live.ThinkingLevel))
		m.syncContextWindow()
	}
	// An action command is complete once its status is shown; a hybrid with no
	// prompt (notifications only) likewise starts no run.
	if outcome.Kind == runtime.SlashAction || outcome.Prompt == "" {
		return m, nil
	}
	return m.startPrompt(outcome.Prompt)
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
	// Registry-generated prompts (templates, plugins and skills) use the same
	// queue as directly typed input. The caller has already rendered its command.
	if m.running && m.runCh != nil {
		m.enqueuePrompt(prompt, prompt)
		m.relayout()
		return m, nil
	}
	// A run takes the screen back: any open status-bar drawer is dismissed so the
	// answer streams into a full-height transcript.
	m.statusPanel.close()
	if m.startRunFn == nil {
		m.transcript.addSystem("(run not wired up: see session assembly in #392)")
		m.relayout()
		return m, nil
	}
	// A config file changed since the last reload: apply it before this turn (a
	// turn boundary is the only place a reload can land), then run the prompt.
	if m.session != nil && m.session.configChanged() {
		m.input.Blur()
		m.spinner.begin(time.Now(), m.thinkingLabel())
		m.spinner.pin("Reloading configuration")
		m.running = true
		m.relayout()
		return m, tea.Batch(m.session.reloadCmd(prompt), m.tickSpinner())
	}
	// Count the prompt as it enters the conversation so the readout moves on
	// submit, before the first turn has been generated.
	m.ctxMeter.addUserPrompt(prompt)
	m.statusBar.SetContext(m.contextView())
	ch, cmd := m.startRunFn(prompt)
	m.runCh = ch
	m.running = true
	m.spinner.begin(time.Now(), m.thinkingLabel())
	m.relayout()
	return m, tea.Batch(cmd, m.tickSpinner())
}

// thinkingLabel returns the current thinking-effort label for the spinner stats
// (e.g. "medium"), or "" when no thinking level is configured so the stat is
// omitted. It reads the live config the /model command mutates, falling back to
// the launch Options.
func (m Model) thinkingLabel() string {
	if m.live != nil && m.live.ThinkingLevel != "" {
		return string(m.live.ThinkingLevel)
	}
	return string(m.opts.ThinkingLevel)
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

// interruptOrQuit is the shared Esc / bare-Ctrl+C action: a two-stage interrupt
// (FR-14) that stops an in-flight run on the first press and stays in the
// program, or quits when idle.
func (m Model) interruptOrQuit() (tea.Model, tea.Cmd) {
	if m.running {
		if m.interruptFn != nil {
			m.interruptFn()
		}
		m.transcript.addSystem("(interrupting the current run…)")
		return m, nil
	}
	m.shutdownRemote()
	m.quitting = true
	return m, tea.Quit
}

// shutdownRemote stops the remote-control server on quit so the listener and
// WebSocket are released cleanly. A no-op when remote control is off or no
// session is bound.
func (m Model) shutdownRemote() {
	if m.session != nil {
		m.session.stopRemote()
	}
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

// pumpNext re-issues waitForEvent for the in-flight run so the next bridged msg
// is pulled. It returns nil once the run has ended (runCh cleared), stopping the
// pump.
func (m Model) pumpNext() tea.Cmd {
	if m.running && m.runCh != nil {
		return waitForEvent(m.runCh)
	}
	return nil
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
		return tea.View{AltScreen: true}
	}

	content := m.applySelection(m.renderContent())

	// MouseModeCellMotion enables click/release/wheel events. Without it the
	// alt-screen swallows the wheel (no native scrollback), so history could only
	// be reached via PgUp/PgDn; enabling it lets the wheel scroll the transcript
	// and drives both scrollbar drag and mouse text selection.
	return tea.View{Content: content, AltScreen: true, MouseMode: tea.MouseModeCellMotion}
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

	status := m.statusBar.Render(width, m.statusPanel.section)

	// The open status-bar drawer is hinged to the bar: it sits between the
	// composer (and its overlays) and the bar, so a click on a block opens a list
	// that reads upward from that block. relayout reserves exactly its rows.
	drawer := m.statusPanelView(width)

	// In the full-screen layout the composer owns every row above the status bar;
	// the transcript, spinner, sub-agents and overlays step aside so the draft has
	// the whole terminal and the hint bar is always visible.
	if m.input.Fullscreen() {
		if drawer != "" {
			return m.input.View() + "\n" + drawer + "\n" + status
		}
		return m.input.View() + "\n" + status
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
		b.WriteString(m.transcript.view())
		b.WriteByte('\n')
	} else {
		for i := 0; i < rows; i++ {
			b.WriteByte('\n')
		}
	}
	// The inspector sits above the spinner/compaction status. It remains visible
	// while idle when a session-scoped background child is still running.
	if panel := m.subagents.view(m.theme, width, time.Now()); panel != "" {
		b.WriteString(panel)
		b.WriteByte('\n')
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
	// The status-bar drawer, when open, sits directly above the bar.
	if drawer != "" {
		b.WriteString(drawer)
		b.WriteByte('\n')
	}
	// The status bar is the final line, pinned to the very bottom of the shell
	// below the input editor.
	b.WriteString(status)
	return b.String()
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
	m.menu.refresh(m.input.Value(), m.slash)
}

// fullscreenRows is the number of terminal rows the full-screen composer may
// occupy: everything above the status bar and its drawer, which stay visible so
// the model, context usage and cwd never disappear while editing.
func (m Model) fullscreenRows() int {
	if m.height <= 0 {
		return 0
	}
	return max(m.height-1-m.statusPanelHeight(), fullscreenMinRows)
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
	if m.width <= 0 || m.height <= 0 {
		return
	}
	// The full-screen composer is sized from the rows left above the bar, so it has
	// to shrink when the status-bar drawer opens and grow back when it closes. Width
	// goes first: the hint bar's row count (and therefore the text area's) depends
	// on it.
	if m.input.Fullscreen() {
		m.input.SetWidth(m.width)
		m.input.SetFullHeight(m.fullscreenRows())
	}
	rows := m.height - 1 - m.input.Height() - m.menu.rows() - m.picker.rows() - m.modelPicker.rows() - m.skillPicker.rows() - m.skillArgForm.rows() - m.mcpPicker.rows() - m.skillChipsRows() - m.statusPanelHeight() - m.ask.rows(m.theme, m.width, m.height) - promptQueueRows(m.queuedPrompts())
	if m.running || m.compacting.active {
		// The working spinner — or, between compaction attempts, the row explaining
		// the stuck compacting state — occupies the row just above the input.
		rows--
	}
	// Live children also render while the foreground run is idle. The panel is
	// reserved independently so expansion and compaction cannot share one row.
	rows -= m.subagents.lineCount(m.width)
	if rows < 0 {
		rows = 0
	}
	m.transcript.setSize(m.width, rows)
	m.input.SetWidth(m.width)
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
	if !m.statusPanel.open() || m.height <= 0 {
		return false
	}
	if x < 0 || x >= m.contentWidth() {
		return false
	}
	return y >= m.height-1-m.statusPanelHeight() && y <= m.height-1
}

// onScrollbar reports whether the terminal cell (x, y) is the transcript's
// scrollbar: the rightmost column (relayout reserves m.width-1 for content, so
// the bar sits at column m.width-1) within the transcript's visible rows, which
// start at the top of the screen (row 0). It gates click-to-drag so presses in
// the body or on other chrome are left alone. When the content fits there is no
// bar (relayout reclaims the column), so it always returns false.
func (m Model) onScrollbar(x, y int) bool {
	if m.width <= 0 || !m.transcript.overflowing() {
		return false
	}
	h := m.transcript.viewportHeight()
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
