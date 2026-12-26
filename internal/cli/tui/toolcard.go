package tui

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"unicode"

	"charm.land/lipgloss/v2"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/agenttool"
	"github.com/roberChen/pigo/internal/cli/ui"
)

// This file implements the rich tool-call card component (US-006, SPEC 3.2,
// FR-6/7/8). A toolCard is a bordered inline block in the transcript that shows a
// single tool invocation: a header naming the tool and what it acted on, the call
// arguments worth showing, the tool's response, and - for tools that report a diff
// (edit, #560) - a colored Diff section.
//
// Rendering is per tool: bash shows its command and an output preview, read shows
// the file it opened, grep/find their pattern, todo a checklist, and an MCP tool a
// compact "server/tool" plus a one-line argument summary instead of the full JSON
// object it used to dump. Every section is capped so one enormous result cannot
// flood the transcript; a capped card says how much is hidden, and Ctrl+O (or a
// click on the card) reveals the rest — the response in full, and the call itself
// argument by argument, values untruncated and multi-line ones broken out, because
// the header only ever carries a clipped fragment of the salient argument. All width math goes through ui.Width /
// WrapToWidth / TruncateToWidth so CJK and emoji (two columns) never split.

// cardState is the lifecycle of a tool card: running while the tool executes,
// then success or warn once it finishes (warn covers a reported tool error).
type cardState int

const (
	cardRunning cardState = iota
	cardSuccess
	cardWarn
	// cardInterrupted is a child transcript tool call that never received a
	// result before its agent stopped. The fullscreen inspector constructs these
	// cards directly; the main transcript's settled calls still use success/warn.
	cardInterrupted
)

// mcpToolNamePrefix is the namespace MCP tools are registered under
// ("mcp__<server>__<tool>"). The card layer keeps its own copy on purpose: the
// prefix is part of the tool name the host hands over, not a detail of the MCP
// client, and the TUI's production imports stay out of internal/mcp
// (layers_test.go holds that line). TestToolNamePrefix keeps this copy equal to
// mcp.ToolNamePrefix, so a change there cannot silently stop card collapsing
// from recognising MCP tools.
const mcpToolNamePrefix = "mcp__"

// respNode is one line of a tool's response, with depth giving the tree indent
// level (each level is rendered as two leading spaces).
type respNode struct {
	text  string
	depth int
}

// cardLineKind selects the style of one rendered body line. Cards mix styles (a
// todo list marks completed items differently from pending ones; a failed tool's
// output is red), so lines carry their own kind instead of every line sharing the
// body style.
type cardLineKind int

const (
	lineBody cardLineKind = iota
	lineDim
	lineGood
	lineWarn
	lineBad
	lineAccent
	// Diff line kinds keep the unified-diff palette (red removals, green additions,
	// cyan hunk markers, dim headers/context) inside the Diff section.
	lineDiffAdd
	lineDiffDel
	lineDiffHunk
	lineDiffCtx
)

// cardLine is one line of a card body.
type cardLine struct {
	text string
	kind cardLineKind
}

// Preview budgets. Each is the number of content lines a section shows while the
// card is collapsed; expanding lifts it to cardExpandedLines. cardArgValueLimit is
// the column budget of one collapsed argument value — expanding drops it, so the
// whole value (multi-line included) is shown.
const (
	cardPreviewLines  = 6   // generic / MCP / file / fetch output
	cardBashLines     = 8   // command output (head + tail)
	cardTaskLines     = 10  // sub-agent report
	cardInputLines    = 3   // argument lines before "+N more"
	cardExpandedLines = 400 // hard ceiling once expanded
	// cardCompactionLines is the collapsed preview of a compaction checkpoint.
	// The checkpoint is the only record of what replaced the summarized turns, and
	// its leading sections (goal/constraints/progress) are what a reader checks, so
	// it gets more room than a generic result while still staying a preview.
	cardCompactionLines = 8
	// cardTaskExpanded caps an expanded sub-agent report far below the generic
	// ceiling: the report is the child's whole transcript, and the full text lives
	// in the child's session file, so dumping it into the parent transcript buries
	// the parent's own turns. Expanding is for re-reading the gist, not the child's
	// entire run.
	cardTaskExpanded   = 40
	collapsedDiffLines = 12
	cardRawArgsLimit   = 400
	cardArgValueLimit  = 120
)

// toolCard is a single tool invocation rendered as a bordered card. input holds
// the decoded call arguments (nil when the args were not a JSON object);
// response is the parsed result tree, populated on completion; diff holds a
// unified diff the tool reported in its result metadata (edit today), rendered
// as its own colored section instead of plain response text. expanded flips the
// card between its capped preview and the full content; selected marks the card the
// user picked (a click or card navigation) so its border stands out.
type toolCard struct {
	id       string
	name     string
	input    map[string]any
	response []respNode
	diff     string
	state    cardState
	expanded bool
	selected bool

	// rawArgs holds the argument payload verbatim when it did not decode to a
	// JSON object — a model can emit malformed tool-call JSON (a truncated or
	// duplicated key). The call then fails schema validation with an error result
	// the model can retry from, and the card shows what was actually sent instead
	// of an empty arguments section.
	rawArgs string

	// rev counts the mutations that change the card's rendering (result
	// arrival, expand/select toggle). The transcript caches each block's rendered
	// text and re-renders only when the card's rev differs from the one the cache
	// was built from, so a streamed delta or keystroke elsewhere does not re-draw
	// every finished card.
	rev int

	// context marks a block whose body is conversation content rather than a
	// record of an event that happened: it is drawn without a border, on the same
	// footing as a user turn or a thinking block (see renderContext). A compaction
	// checkpoint is the only one — the model carries it in place of the turns it
	// replaced, so a frame would say "a tool ran and here is its output", which is
	// the wrong claim about text that is now part of the conversation.
	context bool

	// body is a context block's source text kept verbatim, before parseToolResult
	// flattens it into response nodes. The checkpoint is authored Markdown ("## Goal",
	// list markers, fenced commands), and the parse that gives a tool result its tree
	// shape also eats the leading indentation that carries Markdown's meaning — so
	// the Markdown renderer reads this field instead. Only a context block fills it.
	body string

	// unbounded lifts every line and value budget so the fullscreen inspector
	// can show the complete call and result (spec §8.8, M-6): previewBudget and
	// expandedBudget return 0, no section emits an "N more" hint, and no argument
	// value is clipped. It is only ever set on cards the inspector constructs;
	// the transcript's own cards keep their budgets byte-for-byte.
	unbounded bool

	// interactive is true while this front-end is attached to the call, and
	// focused is true while that attachment owns the keyboard (spec §4.9, P7
	// step 5) — an input panel or a view that opts into keyboard capture. viewText
	// and viewKind are the newest ToolView the call published: the live half of an
	// interactive panel. The card renders the text for every Kind it does not know
	// — and this front-end knows none — because the contract forbids dropping a
	// frame.
	interactive bool
	focused     bool
	// viewFocus reports that the tool's newest view opted into keyboard capture
	// (Kind input or View.Focus). A plain view (text/table/custom without Focus)
	// must not steal keys from the composer, so ordinary tools never turn into
	// keyboard traps. keyboard mirrors whether this card's border currently owns
	// the accent; only cards whose view wants keys may claim it.
	viewFocus bool
	keyboard  bool
	viewKind  string
	viewText  string

	// bodyChanged is set whenever a mutation changes the card body's rendered
	// height (result, view, focus/banner, expansion). inlineFlow consumes it to
	// decide whether the composer below the transcript must re-anchor; header-only
	// mutations keep it clear.
	bodyChanged bool
}

// newToolCard builds a card for a tool call from its untyped arguments. When the
// arguments are not a JSON object (malformed JSON as a model can stream), the raw
// text is kept so the card can show it.
func newToolCard(id, name string, args any) *toolCard {
	input, raw := agenthost.DecodeToolArgs(args)
	return &toolCard{id: id, name: name, input: input, rawArgs: raw, state: cardRunning, bodyChanged: true}
}

// compactionCardName is the card name a context compaction is filed under. It is
// not a tool: no call produced it, the loop emitted a CompactionEvent. It is
// rendered as a card anyway because that is where a bounded, expandable block of
// text already renders well, and because the checkpoint it reports is exactly the
// kind of thing an operator wants to skim and then open (Ctrl+O).
const compactionCardName = "compaction"

// newCompactionCard builds the card reporting a context compaction, either live
// (from a CompactionEvent) or replayed (from a persisted CompactionMessage). note
// is the accounting shown in the header; body is the checkpoint text the model now
// carries in place of the summarized turns. warn marks a failed compaction, whose
// body is then the error and whose context was left unchanged.
//
// Without this the only trace of a compaction in the transcript was a one-line
// "(context compacted)": the summary that replaced the conversation was visible
// only in checkpoint.md on disk, so a reader could not tell what the model kept.
func newCompactionCard(id, note, body string, warn bool) *toolCard {
	card := &toolCard{id: id, name: compactionCardName, state: cardSuccess, context: true, bodyChanged: true}
	if note != "" {
		card.input = map[string]any{"note": note}
	}
	if warn {
		card.state = cardWarn
	}
	card.body = body
	card.response = parseToolResult(body)
	return card
}

// compactionNote renders a compaction's before/after accounting for the card
// header: the token drop plus the summarized/retained message counts. Zero counts
// are omitted (a failed or no-op compaction reports neither).
func compactionNote(before, after, summarized, kept int) string {
	note := fmt.Sprintf("%s → %s tokens", humanizeInt(before), humanizeInt(after))
	if summarized > 0 {
		note += fmt.Sprintf(" · summarized %d", summarized)
	}
	if kept > 0 {
		note += fmt.Sprintf(" · kept %d", kept)
	}
	return note
}

// complete attaches the finished call's outcome (status, parsed response tree
// and any diff) and bumps the render revision so the transcript re-renders the
// card on its next reflow.
func (c *toolCard) complete(state cardState, response []respNode, diff string) {
	c.state = state
	c.response = response
	c.diff = diff
	c.rev++
	c.bodyChanged = true
}

// completeText is complete for a tool whose result is authored Markdown (a
// sub-agent report): the verbatim text is kept as the card's body, because the
// parse that gives a tool result its tree shape eats the indentation that carries
// Markdown's meaning.
func (c *toolCard) completeText(state cardState, result, diff string) {
	c.complete(state, parseToolResult(result), diff)
	c.body = result
}

// toggleExpanded flips the card between its capped preview and the full content,
// bumping the render revision so the transcript re-renders the card.
func (c *toolCard) toggleExpanded() {
	c.expanded = !c.expanded
	c.rev++
	c.bodyChanged = true
}

// setInteractive marks the card as attached (or clears it when the attachment
// goes away). It bumps the render revision only on a change, so an unrelated
// reflow keeps the cached render.
func (c *toolCard) setInteractive(on bool) {
	if c.interactive == on {
		return
	}
	c.interactive = on
	c.rev++
	c.bodyChanged = true
}

// setFocused marks the card as the panel the keyboard currently belongs to. It
// is separate from attached: a second call can be attached (so it still gets a
// view) without taking keys away from the one the operator is typing into.
func (c *toolCard) setFocused(on bool) {
	if c.focused == on {
		return
	}
	c.focused = on
	c.rev++
	c.bodyChanged = true
}

// setKeyboard marks whether this card's border currently owns the accent.
// Callers only turn it on for cards whose view opted into keyboard capture, so
// a plain running tool never steals focus; an explicit focus flag still wins
// through focused.
func (c *toolCard) setKeyboard(on bool) {
	if c.keyboard == on {
		return
	}
	c.keyboard = on
	c.rev++
}

// wantsKeyboard reports whether this card's current view claims the keyboard.
// Only those cards may become focusCall; a plain view without Focus stays
// attached for rendering while the composer keeps typing. focused is not part
// of the test: it is the result of this decision, not an input to it.
func (c *toolCard) wantsKeyboard() bool { return c.viewFocus }

// applyView adopts one ToolView frame from the call's stream. The Kind is kept
// only so a future front-end can dispatch on it; this one renders the text.
func (c *toolCard) applyView(v agentcore.ToolView) {
	c.viewKind = v.Kind
	c.viewText = v.Text
	c.viewFocus = v.Focus || v.Kind == "input"
	c.rev++
	c.bodyChanged = true
}

// setSelected marks the card as the user's current pick (or clears it). It bumps
// the render revision only on a change, so the cached render stays valid when the
// selection moves between cards.
func (c *toolCard) setSelected(selected bool) {
	if c.selected == selected {
		return
	}
	c.selected = selected
	c.rev++
}

// statusIcon returns the header status glyph for the card's state. Running is a
// spinner-like ellipsis, success a check, warn a bang.
func (c toolCard) statusIcon() string {
	switch c.state {
	case cardSuccess:
		return "✓"
	case cardWarn:
		return "!"
	case cardInterrupted:
		return "⊘"
	default:
		return "…"
	}
}

// styledIcon renders the status glyph with the state's theme color: gray while
// running, green on success, yellow/red on warn.
func (c toolCard) styledIcon(theme Theme) string {
	icon := c.statusIcon()
	switch c.state {
	case cardSuccess:
		return theme.Success.Render(icon)
	case cardWarn, cardInterrupted:
		return theme.Warn.Render(icon)
	default:
		return theme.System.Render(icon)
	}
}

// toolFamily is the rendering family of the tool: the MCP namespace collapses to
// "mcp" (every server's tools render alike), everything else keeps its own name.
func (c toolCard) toolFamily() string {
	name := strings.ToLower(c.name)
	if strings.HasPrefix(name, mcpToolNamePrefix) {
		return "mcp"
	}
	return name
}

// isTaskDispatch distinguishes the built-in task dispatcher from named sub-agent
// tools. Named agents are registered under their own names and retain their
// existing cards even when their argument schemas also contain prompt fields.
func (c toolCard) isTaskDispatch() bool { return c.toolFamily() == "task" }

// displayName is the name shown in the header: an MCP tool becomes
// "mcp server/tool", everything else keeps the tool's own name.
func (c toolCard) displayName() string {
	if c.toolFamily() != "mcp" {
		return c.name
	}
	rest := strings.TrimPrefix(strings.ToLower(c.name), mcpToolNamePrefix)
	if i := strings.Index(rest, "__"); i > 0 {
		return "mcp " + rest[:i] + "/" + rest[i+2:]
	}
	return "mcp " + rest
}

// render draws the card at the given content width: a rounded border wrapping the
// header, the extra arguments, the todo checklist, the response preview and - when
// the tool reported a diff (edit) - a colored Diff section. A selected card gets an
// accent-colored border; a capped section says how many lines are hidden.
//
// A compaction checkpoint is drawn without a border instead; see contextText.
func (c toolCard) render(theme Theme, width int) string {
	if width < 4 {
		width = 4
	}
	if c.contextText() {
		return c.renderContext(theme, width)
	}
	// The rounded border consumes one column on each side; wrap everything to the
	// inner width so nothing overflows the frame.
	inner := width - 2

	// The header mixes three styles (expand marker, status glyph, tool name), so it
	// is composed per row after wrapping: wrapping styled text would count the escape
	// sequences as columns and break the line early.
	rendered := c.headerLines(theme, inner)
	if c.isTaskDispatch() {
		// Dispatch arguments are already wrapped by taskDispatchLines. They bypass
		// the ordinary argument budgets so both collapsed and expanded cards show
		// exactly what was sent to the child, including the complete prompt.
		for _, ln := range c.taskDispatchLines(inner) {
			rendered = append(rendered, cardLineStyle(theme, ln.kind).Render(ln.text))
		}
		// Keep the dispatch separate from the report (or plain partial result).
		rendered = append(rendered, "")
	}
	if c.markdownBody() {
		// The report is laid out as Markdown at the card's inner width, then
		// budgeted: a Markdown rewrite changes how many rows the source occupies, so
		// the cap has to run afterwards.
		rendered = append(rendered, c.markdownBodyRows(theme, inner)...)
	} else {
		body := c.bodyLines(inner)
		if c.isTaskDispatch() {
			// A plain error or interrupted partial result follows the dispatch;
			// ordinary argument rendering would duplicate or truncate it.
			body = c.taskResultLines()
		}
		for _, ln := range body {
			rendered = append(rendered, cardLineStyle(theme, ln.kind).Render(WrapToWidth(ln.text, inner)))
		}
	}

	borderColor := colorGray
	if c.selected || c.keyboard {
		borderColor = colorAccent
	}
	border := lipgloss.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(lipgloss.Color(borderColor)).
		Width(inner)
	return border.Render(strings.Join(rendered, "\n"))
}

// contextText reports whether the card is drawn as conversation content rather
// than as a bordered record of an event.
func (c toolCard) contextText() bool { return c.context }

// renderContext draws a context block: no border, no status glyph, no rounded
// frame — a one-line header in the accent style followed by the body indented
// beneath it, the same shape a thinking block uses for its aside under a header.
//
// A border is the transcript's mark for "this is a record of something that
// happened" (a tool ran, here is what it returned), and every bordered block is
// also a click target that expands a budgeted preview. Neither fits a compaction
// checkpoint: the checkpoint is not output, it is the conversation's own content
// — the text the model now carries in place of the summarized turns — so framing
// it as a tool result makes it read like a log entry sitting beside the dialogue
// when it is actually part of it. Drawing it flush with the surrounding text is
// both the honest shape and the quieter one, which matters because a long
// session compacts repeatedly and each one would otherwise add another heavy
// frame to the log.
//
// The header keeps the accounting (the token drop and the message counts) and
// gains the expand marker, because the body is still budgeted: compacting does
// not change how much of a few-hundred-line checkpoint belongs in the transcript.
func (c toolCard) renderContext(theme Theme, width int) string {
	if width < 1 {
		width = 1
	}
	out := c.contextHeaderRows(theme, width)

	// The body is the checkpoint itself, indented under the header. Argument lines
	// are deliberately not rendered: a context block's only "argument" is the note
	// that is already spelled out in full in the header, and repeating it as
	// "note: …" on expansion was pure duplication.
	//
	// A failed compaction has no checkpoint to show: the body is the reason the
	// summarization did not happen, and the requirement is that the operator still
	// learns it — in the warn color, since it is the one thing worth reading there.
	bodyWidth := width - 2
	if bodyWidth < 1 {
		bodyWidth = 1
	}
	if c.markdownBody() {
		out = append(out, c.contextMarkdownRows(theme, bodyWidth)...)
		return strings.Join(out, "\n")
	}
	out = append(out, c.contextPlainBodyRows(theme, bodyWidth)...)
	return strings.Join(out, "\n")
}

// contextPlainBodyRows renders a context card's plain body (a failed
// compaction's error, or an interrupted checkpoint) indented two columns and
// warn-colored for a failure. renderContext and cardSections share it.
func (c toolCard) contextPlainBodyRows(theme Theme, bodyWidth int) []string {
	if bodyWidth < 1 {
		bodyWidth = 1
	}
	var out []string
	for _, ln := range c.responseLines() {
		style := cardLineStyle(theme, ln.kind)
		if c.state == cardWarn {
			style = theme.Warn
		}
		for _, row := range strings.Split(WrapToWidth(ln.text, bodyWidth), "\n") {
			out = append(out, style.Render("  "+row))
		}
	}
	return out
}

// contextHeaderRows renders a context card's header rows: the marker gutter, the
// context label and, when present, the accounting note. It is the header half of
// renderContext, shared with cardSections so both paths paint identical rows.
func (c toolCard) contextHeaderRows(theme Theme, width int) []string {
	if width < 1 {
		width = 1
	}
	marker := "▸"
	if c.expanded {
		marker = "▾"
	}
	// The header is wrapped to the width left over after the marker gutter, and the
	// gutter is added per row. Wrapping the marker into the text instead would let a
	// continuation row start at column zero, where it reads as a new block rather
	// than the rest of the header.
	const gutter = 2
	headWidth := width - gutter
	if headWidth < 1 {
		headWidth = 1
	}
	head := c.contextHeader()
	if note := argText(c.input, "note"); note != "" {
		head += "(" + note + ")"
	}

	// There is no border to color, so selection is shown by underlining the header.
	// It has to be *some* visible change: the card can still be picked with Alt+↑/↓,
	// and a selection the user cannot see is indistinguishable from no selection.
	headStyle := theme.ToolHeader
	if c.selected {
		headStyle = headStyle.Underline(true)
	}

	rows := strings.Split(WrapToWidth(head, headWidth), "\n")
	out := make([]string, 0, len(rows))
	for i, row := range rows {
		if i == 0 {
			out = append(out, theme.System.Render(marker)+" "+headStyle.Render(row))
			continue
		}
		out = append(out, "  "+headStyle.Render(row))
	}
	return out
}

// markdownBody reports whether the body is authored Markdown rather than tool
// output. Only a successful compaction checkpoint is: the summarizer writes it in
// its fixed Markdown shape (## Goal … ## Critical Context, bullets, fenced
// commands), and drawn as plain text the markers were shown literally — "## Goal"
// and "**done**" instead of a heading and bold text, which made the one block an
// operator reads to judge a compaction harder to skim than the model's own reply,
// rendered as Markdown in the same transcript. A failed compaction is excluded: its
// body is a single error sentence whose whole job is to appear in the warn color.
func (c toolCard) markdownBody() bool {
	if c.state == cardInterrupted {
		return false
	}
	if c.state == cardWarn {
		// A failed run's body is an error message, not prose to be laid out.
		return false
	}
	// An agent report is the other authored-Markdown body: the child finishes with
	// its final assistant message, which it writes in Markdown (headings, lists,
	// fenced code, tables). Drawn as plain text those markers showed literally, so
	// the one thing the operator reads to judge a delegation was harder to skim
	// than the parent's own reply in the same transcript.
	switch c.toolFamily() {
	case compactionCardName:
		return c.context
	case "task":
		return true
	}
	return false
}

// markdownSource returns the Markdown a card body was authored in. completeText
// keeps the verbatim result, which is what the renderer wants. A card built
// without it (a replay path, a test fixture) still has its parsed nodes, and those
// invert parseToolResult exactly: the node text plus two spaces per depth level.
// Reconstructing is the difference between an old card rendering and rendering
// blank, so the fallback is not an edge case — it is what keeps a card that
// predates the field readable.
func (c toolCard) markdownSource() string {
	if c.body != "" || len(c.response) == 0 {
		return c.body
	}
	lines := make([]string, len(c.response))
	for i, n := range c.response {
		lines[i] = strings.Repeat("  ", n.depth) + n.text
	}
	return strings.Join(lines, "\n")
}

// markdownBodyRows renders a bordered card whose body is authored Markdown (a
// sub-agent's report) and applies the card's line budget, with the same "N lines
// omitted" note the plain path shows. The rows are indented rather than styled:
// glamour's output carries its own colors, and WrapToWidth would count those
// escapes as columns.
func (c toolCard) markdownBodyRows(theme Theme, inner int) []string {
	rows := markdownRows(c.markdownSource(), inner)
	limit := c.previewBudget()
	if c.expanded {
		limit = c.expandedBudget()
	}
	clamped, hidden := clampStrings(rows, limit, false)
	out := make([]string, 0, len(clamped)+1)
	for _, row := range clamped {
		out = append(out, "  "+row)
	}
	if hidden > 0 {
		out = append(out, theme.System.Render("  "+c.hiddenHint(hidden)))
	}
	return out
}

// contextMarkdownRows renders the checkpoint as Markdown, indents it under the
// header and applies the block's line budget: the head while collapsed (the
// leading Goal/Constraints/Progress sections are what a reader checks) and the
// card's ceiling once expanded, with the same "N lines omitted" note the plain
// path shows.
//
// The rows are indented rather than wrapped in a style: glamour's output carries
// its own colors and WrapToWidth would count those escapes as columns. Budgeting
// happens after rendering, because a Markdown rewrite changes how many rows the
// source occupies.
func (c toolCard) contextMarkdownRows(theme Theme, width int) []string {
	rows := markdownRows(c.body, width)
	limit := c.previewBudget()
	if c.expanded {
		limit = c.expandedBudget()
	}
	clamped, hidden := clampStrings(rows, limit, false)
	out := make([]string, 0, len(clamped)+1)
	for _, row := range clamped {
		out = append(out, "  "+row)
	}
	if hidden > 0 {
		out = append(out, theme.System.Render("  "+c.hiddenHint(hidden)))
	}
	return out
}

// contextHeader names a context block: the block's own label without the card's
// tool framing. A compaction is reported as "context compacted" — the same words
// the REPL and the pre-card TUI used for the event, which is what makes the line
// readable as a statement about the conversation rather than a tool name.
func (c toolCard) contextHeader() string {
	if c.toolFamily() == compactionCardName {
		return "context compacted"
	}
	return c.displayName()
}

// headerLines renders the card's title rows: the expand marker, the status glyph and
// the tool summary, wrapped to the inner width and styled row by row.
func (c toolCard) headerLines(theme Theme, inner int) []string {
	marker := "▸"
	if c.expanded {
		marker = "▾"
	}
	glyph := c.statusIcon()
	name := c.headerText()
	plain := marker + " " + glyph + " " + name
	rows := strings.Split(WrapToWidth(plain, inner), "\n")

	out := make([]string, 0, len(rows))
	for i, row := range rows {
		if i > 0 {
			out = append(out, theme.ToolHeader.Render(row))
			continue
		}
		// Split the plain prefix back off so each part keeps its own color.
		rest := strings.TrimPrefix(row, marker+" "+glyph)
		line := theme.System.Render(marker) + " " + c.styledIcon(theme)
		if rest != "" {
			line += theme.ToolHeader.Render(rest)
		}
		out = append(out, line)
	}
	return out
}

// cardLineStyle maps a line kind to its theme style.
func cardLineStyle(theme Theme, kind cardLineKind) lipgloss.Style {
	switch kind {
	case lineDim:
		return theme.System
	case lineGood:
		return theme.Success
	case lineWarn:
		return theme.Warn
	case lineBad:
		return theme.Error
	case lineAccent:
		return theme.Accent
	case lineDiffAdd:
		return theme.DiffAdd
	case lineDiffDel:
		return theme.DiffDel
	case lineDiffHunk:
		return theme.DiffHunk
	case lineDiffCtx:
		return theme.DiffCtx
	default:
		return theme.ToolBody
	}
}

// headerText renders the card's title: the tool (with its server, for MCP) plus
// what the call said it was for. Most calls carry a description
// (agentcore.WithCallDescription) and it leads — a reader scanning a transcript
// asks "why did this run", which the intent answers and a bare path or command
// does not. The arguments themselves follow in the body, so the header states the
// purpose and the detail sits underneath it.
//
// Several tools are exempt because their own arguments are the intent (a question,
// a todo list, a job handle), so a card without a description is a normal case, not
// an old transcript: it falls back to the salient argument, which is a better lead
// there than a restatement would be.
func (c toolCard) headerText() string {
	name := c.displayName()
	summary := argText(c.input, agentcore.CallDescriptionKey)
	if summary == "" {
		summary = c.summaryArg()
	}
	if summary = clipLine(summary, 100); summary != "" {
		return name + "(" + summary + ")"
	}
	return name
}

// summaryArg picks the most salient argument per tool for the header: the command
// for bash, the path for the file tools, the pattern for search, a todo's progress,
// and for an MCP tool its first argument (a server tool usually has one obvious
// input rather than a form).
func (c toolCard) summaryArg() string {
	if len(c.input) == 0 {
		return ""
	}
	switch c.toolFamily() {
	case "bash":
		// A call that says what it is for is recognized by that, not by its
		// command line: the command then moves into the body, where the header
		// does not spend a row on a clipped fragment of it.
		if d := argText(c.input, agentcore.CallDescriptionKey); d != "" {
			return clipLine(d, 80)
		}
		return clipLine(argText(c.input, "command"), 80)
	case "bash_output", "kill_bash":
		return clipLine(argText(c.input, "job_id", "id"), 40)
	case "bash_jobs":
		if on, _ := c.input["running_only"].(bool); on {
			return "running only"
		}
		return ""
	case "read", "view_image", "write", "edit", "multiedit":
		return clipLine(argText(c.input, "path", "file_path"), 90)
	case "grep", "find":
		if p := argText(c.input, "pattern"); p != "" {
			return clipLine(p, 70)
		}
		return clipLine(argText(c.input, "query"), 70)
	case "webfetch":
		return clipLine(argText(c.input, "url"), 90)
	case "websearch":
		return clipLine(argText(c.input, "query"), 80)
	case "todo":
		items := parseTodoItems(c.input)
		if len(items) == 0 {
			return ""
		}
		return fmt.Sprintf("%d/%d done", countTodoDone(items), len(items))
	case "task", "task_output":
		return clipLine(firstLine(argText(c.input, "description", "prompt", "job_id")), 80)
	case "question":
		return questionCardSummary(c.input)
	case "mcp":
		return ""
	case "memory_search":
		return clipLine(argText(c.input, "query"), 80)
	case "compaction":
		// A compaction card's only "argument" is the run's before/after accounting;
		// the checkpoint body is the response, so the header just says what the
		// collapse cost.
		return clipLine(argText(c.input, "note"), 80)
	}
	keys := sortedKeys(c.input)
	if len(keys) == 0 {
		return ""
	}
	return clipLine(fmt.Sprintf("%v", c.input[keys[0]]), 80)
}

// bodyLines builds the card body: extra arguments, a todo checklist, the live
// view of a call with a front-end attached, the response preview, and the diff.
// Each section is capped, and a capped section ends with a line saying how much
// is hidden.
func (c toolCard) bodyLines(inner int) []cardLine {
	var out []cardLine
	out = append(out, c.argumentLines(inner)...)
	out = append(out, c.todoLines()...)
	out = append(out, c.viewLines()...)
	out = append(out, c.responseLines()...)
	out = append(out, c.diffLines()...)
	return out
}

// viewLines renders the newest ToolView of a live call: the panel's content
// while the tool is still running.
//
// This front-end has no widget for any Kind, so every view falls back to
// View.Text. That fallback is the contract, not a shortcut: an unknown Kind
// must still be rendered rather than dropped, and View.Text is the part the
// tool guarantees is always usable. While a front-end is attached the card says
// so and names the key that gives the keyboard back, because the operator has
// to know where their typing is going.
func (c toolCard) viewLines() []cardLine {
	if c.viewText == "" && !c.interactive {
		return nil
	}
	var out []cardLine
	switch {
	case c.focused:
		out = append(out, cardLine{text: "interactive · keys go to this tool · Esc leaves", kind: lineAccent})
	case c.interactive:
		out = append(out, cardLine{text: "attached · view only", kind: lineAccent})
	}
	text := strings.TrimRight(c.viewText, "\n")
	if text == "" {
		return out
	}
	limit := cardPreviewLines
	if c.expanded {
		limit = cardExpandedLines
	}
	if c.unbounded {
		limit = 0
	}
	// The tail is what matters for a live view: a terminal or a long build log is
	// read from the bottom.
	clamped, hidden := clampStrings(strings.Split(text, "\n"), limit, true)
	if hidden > 0 {
		out = append(out, cardLine{text: fmt.Sprintf("… %d earlier lines · Ctrl+O", hidden), kind: lineDim})
	}
	for _, ln := range clamped {
		out = append(out, cardLine{text: ln, kind: lineBody})
	}
	return out
}

// argumentLines renders the call arguments the header does not already show. A
// generic tool lists its first few keys; an MCP tool collapses all of them into one
// compact line instead of one line per key (a server's schema is often many
// fields, and the full dump crowded out the result). An expanded card shows the
// call in full — see expandedArgLines.
func (c toolCard) argumentLines(inner int) []cardLine {
	if c.rawArgs != "" {
		return c.rawArgLines(inner)
	}
	if len(c.input) == 0 {
		return nil
	}
	if c.toolFamily() == "todo" {
		// The checklist below is the arguments; a raw key dump would repeat it.
		return nil
	}
	if c.unbounded {
		// The inspector shows the whole call: every argument, values untruncated,
		// no headerOnlyArgs suppression and no "+N more args" hint.
		return c.expandedArgLines(inner)
	}
	if c.expanded {
		return c.expandedArgLines(inner)
	}
	if c.toolFamily() == "mcp" {
		// One line regardless of how many fields the server's schema has: the card is
		// a log entry, not a form. Expanding it breaks the call out per key.
		return []cardLine{{text: "args " + clipLine(c.mcpArgSummary(), maxInt(inner-6, 20)), kind: lineDim}}
	}
	hiddenKeys := c.headerOnlyArgs()
	lines := make([]string, 0, len(c.input))
	for _, k := range sortedKeys(c.input) {
		if hiddenKeys[k] {
			continue
		}
		lines = append(lines, "  "+k+": "+clipLine(fmt.Sprintf("%v", c.input[k]), cardArgValueLimit))
	}
	if len(lines) == 0 {
		return nil
	}
	clamped, hidden := clampStrings(lines, cardInputLines, false)
	out := make([]cardLine, 0, len(clamped)+1)
	for _, ln := range clamped {
		out = append(out, cardLine{text: ln, kind: lineDim})
	}
	if hidden > 0 {
		out = append(out, cardLine{text: fmt.Sprintf("  … %d more args · Ctrl+O", hidden), kind: lineDim})
	}
	return out
}

// expandedArgLines renders the whole call for an expanded card: every argument, in
// full. Expanding is how the user checks what the tool was actually passed, so the
// column budget of the collapsed card no longer applies — a value is neither cut at
// cardArgValueLimit nor flattened onto one line, and a multi-line script or file body
// keeps its line breaks. The header's own argument is included rather than repeated
// as a clipped fragment: the header shows a bash script's first 80 columns, and the
// point of expanding is to see the rest of it. Only the row count stays bounded, by
// cardExpandedLines, because a giant write body would otherwise stall the frame; the
// note on a bounded section says where the rest is.
func (c toolCard) expandedArgLines(inner int) []cardLine {
	rows := make([]string, 0, len(c.input)*2)
	for _, k := range c.expandedKeys() {
		prefix := "  " + k + ": "
		values := argValueRows(c.input[k], maxInt(inner-ui.Width(prefix), 20))
		if len(values) <= 1 {
			value := ""
			if len(values) == 1 {
				value = values[0]
			}
			rows = append(rows, prefix+value)
			continue
		}
		rows = append(rows, "  "+k+":")
		for _, v := range values {
			rows = append(rows, "    "+v)
		}
	}
	limit := cardExpandedLines
	if c.unbounded {
		limit = 0
	}
	clamped, hidden := clampStrings(rows, limit, false)
	out := make([]cardLine, 0, len(clamped)+1)
	for _, row := range clamped {
		out = append(out, cardLine{text: row, kind: lineDim})
	}
	if hidden > 0 {
		out = append(out, cardLine{text: fmt.Sprintf("  … %d more argument lines (see /export)", hidden), kind: lineDim})
	}
	return out
}

// expandedKeys orders the arguments of an expanded card: the ones the header
// summarised first (the path of a write, the command of a bash), then the rest. The
// identifier is what makes a long payload readable, and with the row cap applied at
// the end it must also never be the part that falls off a huge `content`.
func (c toolCard) expandedKeys() []string {
	hidden := c.headerOnlyArgs()
	lead := make([]string, 0, len(hidden))
	rest := make([]string, 0, len(c.input))
	for _, k := range sortedKeys(c.input) {
		if hidden[k] {
			lead = append(lead, k)
			continue
		}
		rest = append(rest, k)
	}
	return append(lead, rest...)
}

// taskDispatchKeys is the stable order of the built-in task dispatcher's known
// parameters. Only keys actually present in the call are rendered; unknown keys
// follow these in lexical order so future dispatcher options remain auditable.
var taskDispatchKeys = [...]string{
	"mode", "prompt", "description",
	"agent", "model", "provider", "thinking_level", "isolation", "timeout",
	"context_window", "session_id", "tools", "system_prompt",
}

// taskDispatchLines renders the literal task call in full, without the ordinary
// input line or value budgets. The returned rows are already wrapped to inner;
// multi-line values have their own four-column gutter so hard breaks and blank
// lines survive both collapsed and expanded rendering.
func (c toolCard) taskDispatchLines(inner int) []cardLine {
	if c.rawArgs != "" {
		// Unlike rawArgLines, a dispatch payload is never capped at 6/400 rows.
		out := []cardLine{{text: "args (unparsed)", kind: lineDim}}
		for _, row := range strings.Split(strings.TrimRight(c.rawArgs, "\n"), "\n") {
			wrapped := WrapToWidth(row, maxInt(inner-2, 1))
			for _, line := range strings.Split(wrapped, "\n") {
				out = append(out, cardLine{text: "  " + line, kind: lineBad})
			}
		}
		return out
	}
	if len(c.input) == 0 {
		return nil
	}

	known := make(map[string]bool, len(taskDispatchKeys))
	keys := make([]string, 0, len(c.input))
	for _, key := range taskDispatchKeys {
		known[key] = true
		if _, ok := c.input[key]; ok {
			keys = append(keys, key)
		}
	}
	var unknown []string
	for key := range c.input {
		if !known[key] {
			unknown = append(unknown, key)
		}
	}
	sort.Strings(unknown)
	keys = append(keys, unknown...)

	var out []cardLine
	for _, key := range keys {
		value := c.input[key]
		if text, ok := value.(string); ok && strings.Contains(text, "\n") {
			// Remove only redundant terminal newlines. Interior blank lines and
			// every leading space on each source line are part of the prompt.
			text = strings.TrimRight(text, "\n")
			out = append(out, cardLine{text: "  " + key + ":", kind: lineDim})
			for _, sourceLine := range strings.Split(text, "\n") {
				wrapped := WrapToWidth(sourceLine, maxInt(inner-4, 1))
				for _, line := range strings.Split(wrapped, "\n") {
					out = append(out, cardLine{text: "    " + line, kind: lineDim})
				}
			}
			continue
		}

		text, ok := value.(string)
		if !ok {
			raw, err := json.Marshal(value)
			if err != nil {
				// Decoded JSON values marshal successfully. Retain a visible value
				// for hand-built cards rather than silently dropping the key.
				raw = []byte(fmt.Sprintf("%v", value))
			}
			text = string(raw)
		}
		prefix := "  " + key + ": "
		if ui.Width(prefix) >= inner {
			// At very small widths even a long key can consume the whole row.
			// Wrap the key normally, then put its value in the value gutter.
			out = append(out, cardLine{text: "  " + key + ":", kind: lineDim})
			for _, line := range strings.Split(WrapToWidth(text, maxInt(inner-4, 1)), "\n") {
				out = append(out, cardLine{text: "    " + line, kind: lineDim})
			}
			continue
		}
		wrapped := WrapToWidth(text, inner-ui.Width(prefix))
		for i, line := range strings.Split(wrapped, "\n") {
			if i > 0 {
				prefix = strings.Repeat(" ", ui.Width("  "+key+": "))
			}
			out = append(out, cardLine{text: prefix + line, kind: lineDim})
		}
	}
	return out
}

// taskResultLines is the non-Markdown half of a dispatch card. Arguments have
// already been emitted by taskDispatchLines; this retains live views, a plain
// error/partial result, and any reported diff without repeating the arguments.
func (c toolCard) taskResultLines() []cardLine {
	var out []cardLine
	out = append(out, c.viewLines()...)
	out = append(out, c.responseLines()...)
	out = append(out, c.diffLines()...)
	return out
}

// argValueRows formats one argument value as wrapped rows, untruncated. A string is
// shown verbatim so multi-line content keeps its shape; anything else (number, bool,
// list, object) is rendered as JSON, which is exact and still reads as the value the
// model sent — fmt's %v would print a map as `map[a:1]` and lose the braces. width is
// the room left after the key, so a long single-line value wraps instead of running
// under the card border.
func argValueRows(v any, width int) []string {
	var text string
	if s, ok := v.(string); ok {
		text = s
	} else if raw, err := json.Marshal(v); err == nil {
		text = string(raw)
	} else {
		text = fmt.Sprintf("%v", v)
	}
	if text == "" {
		return []string{`""`}
	}
	return strings.Split(WrapToWidth(strings.TrimRight(text, "\n"), width), "\n")
}

// rawArgLines renders a call whose arguments did not decode to a JSON object. The
// payload is all there is, so an expanded card shows all of it; collapsed it keeps
// the first cardPreviewLines rows with a count of the rest.
func (c toolCard) rawArgLines(inner int) []cardLine {
	out := []cardLine{{text: "args (unparsed)", kind: lineDim}}
	rows := strings.Split(strings.TrimRight(c.rawArgs, "\n"), "\n")
	limit := cardPreviewLines
	if c.unbounded {
		// Unbounded raw arguments are shown in full: no row ceiling and therefore
		// no "… N more lines" hint (spec §8.8, n-13).
		limit = 0
	} else if c.expanded {
		limit = cardExpandedLines
		for i, row := range rows {
			rows[i] = WrapToWidth(row, maxInt(inner-2, 20))
		}
		rows = strings.Split(strings.Join(rows, "\n"), "\n")
	}
	clamped, hidden := clampStrings(rows, limit, false)
	for _, row := range clamped {
		out = append(out, cardLine{text: "  " + row, kind: lineBad})
	}
	if hidden > 0 {
		hint := "  … %d more lines · Ctrl+O"
		if c.expanded {
			hint = "  … %d more lines (see /export)"
		}
		out = append(out, cardLine{text: fmt.Sprintf(hint, hidden), kind: lineDim})
	}
	return out
}

// headerOnlyArgs returns the argument keys already represented in the header, so
// the card body does not repeat them.
func (c toolCard) headerOnlyArgs() map[string]bool {
	if c.unbounded {
		// The inspector's card shows every argument explicitly (spec §8.8): no key
		// is suppressed as "already in the header".
		return nil
	}
	// The header leads with the call's description, so that is the one argument it
	// has already shown; every real argument follows in the body. Without a
	// description the header falls back to the salient argument, which is then the
	// one to suppress.
	if argText(c.input, agentcore.CallDescriptionKey) != "" {
		return map[string]bool{agentcore.CallDescriptionKey: true}
	}
	switch c.toolFamily() {
	case "bash":
		return map[string]bool{"command": true, agentcore.CallDescriptionKey: true}
	case "bash_output", "kill_bash":
		return map[string]bool{"job_id": true, "id": true}
	case "bash_jobs":
		return map[string]bool{"running_only": true}
	case "read", "view_image", "write", "edit", "multiedit":
		return map[string]bool{"path": true, "file_path": true}
	case "grep", "find":
		return map[string]bool{"pattern": true, "path": true}
	case "webfetch":
		return map[string]bool{"url": true}
	case "websearch":
		return map[string]bool{"query": true}
	case "task", "task_output":
		return map[string]bool{"description": true, "prompt": true, "job_id": true}
	case "question":
		return map[string]bool{"questions": true}
	case "compaction":
		return map[string]bool{"note": true}
	}
	return nil
}

// mcpArgSummary renders an MCP call's arguments as one compact JSON object. It is
// clipped to the card width by the caller, so the card shows every field of the
// call (a server's schema can be many keys) without spending a line per key, and
// without picking one "most important" argument the way a hand-written summary
// would have to guess.
func (c toolCard) mcpArgSummary() string {
	if len(c.input) == 0 {
		return ""
	}
	// The header already leads with the call description, so repeating it inside the
	// one-line argument dump would spend the card's narrowest budget on the thing the
	// reader just read.
	args := c.input
	if _, ok := args[agentcore.CallDescriptionKey]; ok {
		args = make(map[string]any, len(c.input)-1)
		for k, v := range c.input {
			if k == agentcore.CallDescriptionKey {
				continue
			}
			args[k] = v
		}
		if len(args) == 0 {
			return ""
		}
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return fmt.Sprintf("%v", args)
	}
	return string(raw)
}

// todoLines renders a todo call as a checklist with per-status styling and a
// progress footer. The raw arguments are an array of objects and the result is the
// same list rendered as text, so neither is readable as-is.
func (c toolCard) todoLines() []cardLine {
	if c.toolFamily() != "todo" {
		return nil
	}
	items := parseTodoItems(c.input)
	if len(items) == 0 {
		return nil
	}
	limit := cardPreviewLines
	if c.expanded {
		limit = cardExpandedLines
	}
	if c.unbounded {
		limit = 0
	}
	out := make([]cardLine, 0, len(items)+2)
	for i, item := range items {
		if limit > 0 && i >= limit {
			out = append(out, cardLine{text: fmt.Sprintf("… %d more items · Ctrl+O", len(items)-i), kind: lineDim})
			break
		}
		mark, kind := "[ ]", lineBody
		switch item.Status {
		case agenttool.TodoCompleted:
			mark, kind = "[x]", lineDim
		case agenttool.TodoInProgress:
			mark, kind = "[~]", lineAccent
		}
		out = append(out, cardLine{text: mark + " " + item.Content, kind: kind})
	}
	out = append(out, cardLine{text: fmt.Sprintf("%d/%d completed", countTodoDone(items), len(items)), kind: lineDim})
	return out
}

// responseLines renders the tool's response, capped to the tool's preview budget.
// Command output keeps its head and tail (the interesting parts of a long log);
// file and MCP content keep the head.
func (c toolCard) responseLines() []cardLine {
	if c.toolFamily() == "todo" {
		// The checklist above is the result; the textual echo adds nothing.
		return nil
	}
	if len(c.response) == 0 {
		return nil
	}
	raw := make([]string, 0, len(c.response))
	for _, n := range c.response {
		raw = append(raw, strings.Repeat("  ", n.depth)+n.text)
	}
	limit := c.previewBudget()
	keepTail := c.toolFamily() == "bash"
	if c.expanded {
		limit = c.expandedBudget()
	}
	clamped, hidden := clampStrings(raw, limit, keepTail)
	// A failed tool's message is red, so the reason stands out. Command output is not:
	// a long failing build log would turn the whole card red and be harder to read, and
	// the "!" status glyph already says the command failed.
	kind := lineBody
	if c.state == cardWarn && c.toolFamily() != "bash" && c.toolFamily() != "bash_output" {
		kind = lineBad
	}
	out := make([]cardLine, 0, len(clamped)+1)
	for _, ln := range clamped {
		out = append(out, cardLine{text: ln, kind: kind})
	}
	if hidden > 0 {
		out = append(out, cardLine{text: c.hiddenHint(hidden), kind: lineDim})
	}
	return out
}

// hiddenHint renders the "N lines hidden" note; expanded cards point at the export
// path instead of the (already used) expand key.
func (c toolCard) hiddenHint(hidden int) string {
	if c.expanded {
		if c.toolFamily() == "task" || c.toolFamily() == "task_output" {
			return fmt.Sprintf("… %d lines omitted (the full report is in the sub-agent's session)", hidden)
		}
		return fmt.Sprintf("… %d lines omitted (use /export for the full transcript)", hidden)
	}
	return fmt.Sprintf("… %d more lines · Ctrl+O", hidden)
}

// previewBudget is how many response lines the card shows while collapsed, per
// tool: command output and sub-agent reports get more room than a file or MCP
// result, because that is where the answer usually is.
func (c toolCard) previewBudget() int {
	if c.unbounded {
		// Zero means "no limit" to clampStrings and the section builders.
		return 0
	}
	switch c.toolFamily() {
	case "bash", "bash_output", "bash_jobs":
		return cardBashLines
	case "task", "task_output":
		return cardTaskLines
	case "compaction":
		return cardCompactionLines
	case "edit", "write":
		return 2 // the summary line; the change itself is the Diff section
	}
	return cardPreviewLines
}

// expandedBudget is how many response lines the card shows once expanded. Only
// the sub-agent report is capped below the generic ceiling; see cardTaskExpanded.
func (c toolCard) expandedBudget() int {
	if c.unbounded {
		return 0
	}
	switch c.toolFamily() {
	case "task", "task_output":
		return cardTaskExpanded
	}
	return cardExpandedLines
}

// diffLines renders the reported unified diff, capped while collapsed.
func (c toolCard) diffLines() []cardLine {
	if c.diff == "" {
		return nil
	}
	out := []cardLine{{text: "diff", kind: lineDim}}
	dl := strings.Split(strings.TrimRight(c.diff, "\n"), "\n")
	limit := collapsedDiffLines
	if c.expanded {
		limit = cardExpandedLines
	}
	if c.unbounded {
		limit = 0
	}
	hidden := 0
	if limit > 0 && len(dl) > limit {
		hidden = len(dl) - limit
		dl = dl[:limit]
	}
	for _, ln := range dl {
		out = append(out, cardLine{text: "  " + ln, kind: diffLineKind(ln)})
	}
	if hidden > 0 {
		out = append(out, cardLine{text: c.hiddenHint(hidden), kind: lineDim})
	}
	return out
}

// diffLineKind picks the diff palette kind for one unified-diff line, mirroring
// ui.RenderDiffLine's compact-REPL coloring.
func diffLineKind(line string) cardLineKind {
	switch {
	case strings.HasPrefix(line, "--- ") || strings.HasPrefix(line, "+++ "):
		return lineDiffCtx
	case strings.HasPrefix(line, "@@"):
		return lineDiffHunk
	case strings.HasPrefix(line, "-"):
		return lineDiffDel
	case strings.HasPrefix(line, "+"):
		return lineDiffAdd
	default:
		return lineDiffCtx
	}
}

// clampStrings keeps at most limit lines and reports how many were dropped. With
// keepTail it keeps the head and the tail, eliding the middle with a marker line —
// which is what makes a long command log readable: the start and the failure at the
// end both stay visible.
func clampStrings(lines []string, limit int, keepTail bool) ([]string, int) {
	if limit <= 0 || len(lines) <= limit {
		return lines, 0
	}
	if !keepTail || limit < 3 {
		return lines[:limit], len(lines) - limit
	}
	available := limit - 1 // one line for the elision marker
	head := available / 2
	tail := available - head
	kept := make([]string, 0, limit)
	kept = append(kept, lines[:head]...)
	kept = append(kept, "…")
	kept = append(kept, lines[len(lines)-tail:]...)
	return kept, len(lines) - head - tail
}

// parseTodoItems decodes a todo call's "todos" argument, tolerating the shapes a
// model emits (a decoded array, or the same array re-encoded).
func parseTodoItems(input map[string]any) []agenttool.TodoItem {
	raw, ok := input["todos"]
	if !ok {
		return nil
	}
	if items, ok := raw.([]agenttool.TodoItem); ok {
		return items
	}
	var items []agenttool.TodoItem
	if list, ok := raw.([]any); ok {
		for _, e := range list {
			if m, ok := e.(map[string]any); ok {
				content, _ := m["content"].(string)
				status, _ := m["status"].(string)
				items = append(items, agenttool.TodoItem{Content: content, Status: agenttool.TodoStatus(status)})
			}
		}
		if len(items) > 0 {
			return items
		}
	}
	// Anything else (e.g. a JSON-encoded string) is re-decoded through the wire shape.
	b, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var decoded []struct {
		Content string `json:"content"`
		Status  string `json:"status"`
	}
	if err := json.Unmarshal(b, &decoded); err != nil {
		return nil
	}
	for _, d := range decoded {
		items = append(items, agenttool.TodoItem{Content: d.Content, Status: agenttool.TodoStatus(d.Status)})
	}
	return items
}

// countTodoDone counts completed items.
func countTodoDone(items []agenttool.TodoItem) int {
	done := 0
	for _, item := range items {
		if item.Status == agenttool.TodoCompleted {
			done++
		}
	}
	return done
}

// argText returns the first non-empty string form of the named arguments, so a tool
// that accepts both "path" and "file_path" (or "job_id" and "id") shows one.
func argText(input map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := input[k]; ok {
			if s := strings.TrimSpace(fmt.Sprintf("%v", v)); s != "" && s != "<nil>" {
				return s
			}
		}
	}
	return ""
}

// questionCardSummary renders the question tool's call as its header line: the
// question itself for a single-question call, a count for a batch, and a marker for
// a multi-select question (whose result carries several picks).
func questionCardSummary(input map[string]any) string {
	items, _ := input["questions"].([]any)
	if len(items) == 0 {
		return ""
	}
	if len(items) > 1 {
		return fmt.Sprintf("%d questions", len(items))
	}
	q, _ := items[0].(map[string]any)
	line := clipLine(firstLine(argText(q, "question")), 70)
	if multi, _ := q["multi_select"].(bool); multi && line != "" {
		line += " (multi-select)"
	}
	return line
}

// firstLine returns the first line of s, so a multi-line command or prompt becomes
// a single-line header summary.
func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// maxInt returns the larger of a and b.
func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// clipLine collapses s onto one line and truncates it to limit runes, backing up to a
// word boundary when there is one near the cut so a header or argument summary does
// not end mid-word.
//
// The search for that boundary walks the rune slice. Using a string offset here
// would mix units: a byte index into a CJK (or emoji) string is several times the
// rune count, so slicing the rune slice at it runs past the end and panics.
func clipLine(s string, limit int) string {
	s = strings.Join(strings.Fields(s), " ")
	runes := []rune(s)
	if limit <= 0 || len(runes) <= limit {
		return s
	}
	cut := limit
	for i := cut - 1; i >= cut/2; i-- {
		if unicode.IsSpace(runes[i]) {
			cut = i
			break
		}
	}
	return string(runes[:cut]) + "…"
}

// primaryArg returns the header summary without the display name, kept for callers
// that need the raw value.
func (c toolCard) primaryArg() string {
	return c.summaryArg()
}

// sortedKeys returns the map keys in a stable (sorted) order so the input
// section renders deterministically instead of in Go's random map order.
func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// stripDiffTail removes the trailing unified diff from a tool result text so
// the card's Response section keeps only the summary line; the diff itself
// renders in the colored Diff section. It cuts at the diff's "--- a/" header
// rather than matching the exact suffix, so a result clipped mid-diff still
// splits cleanly. The cut is only applied when the tool reported a diff
// (card.diff != ""), so e.g. bash output of git diff is never mangled.
func stripDiffTail(text string) string {
	if i := strings.Index(text, "\n--- a/"); i >= 0 {
		return text[:i+1]
	}
	return text
}

// parseToolResult splits a tool's textual result into response tree nodes,
// inferring depth from leading whitespace (every two leading spaces is one
// level). Trailing empty lines are trimmed so the card does not render blank
// tail rows.
func parseToolResult(result string) []respNode {
	lines := strings.Split(result, "\n")
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	nodes := make([]respNode, 0, len(lines))
	for _, ln := range lines {
		leading := len(ln) - len(strings.TrimLeft(ln, " "))
		nodes = append(nodes, respNode{text: ln[leading:], depth: leading / 2})
	}
	return nodes
}

// ---------------------------------------------------------------------------
// Sectioned view (spec §8.8, Stage D2a)
// ---------------------------------------------------------------------------

// cardSections returns the card's content as an ordered list of independently
// bounded row sources: header, dispatch/args, body (plain or Markdown), diff,
// todo, view and (when it carries rows) footer. Concatenating every section's
// rows yields the rows the card paints inside its border; for a context card
// (compaction) `inner` is the card width renderContext receives, because a
// context card has no border to subtract.
//
// The fullscreen inspector renders an `unbounded` card through this view
// instead of render(): small sections stay class-1 cached rows while a
// multi-megabyte prompt, response, diff or report becomes a segmented source
// that keeps only an index, so the card never materialises as one row array
// (spec §8.8). Bounded cards reuse the existing budgeted helpers verbatim, so
// their sections match the transcript's rendering byte for byte.
func (c toolCard) cardSections(theme Theme, inner int) []cardSection {
	if inner < 1 {
		inner = 1
	}
	if c.contextText() {
		return c.contextSections(theme, inner)
	}
	return c.borderedSections(theme, inner)
}

// newCardRowSource composes a card's sections behind one row source.
func newCardRowSource(theme Theme, card *toolCard, inner int) *cardRowSource {
	return newSectionsRowSource(card.cardSections(theme, inner))
}

// cardLinesRowSource wraps already rendered rows (nil for an empty section).
func cardLinesRowSource(rows []string) blockRowSource {
	if len(rows) == 0 {
		return nil
	}
	return newRowsCacheSource(rows)
}

// cardLinesJoinedText joins card lines back into source text so a segmented row
// source can wrap them (each source line is wrapped independently, which is
// what the card's per-line wrapping does).
func cardLinesJoinedText(lines []cardLine) string {
	if len(lines) == 0 {
		return ""
	}
	texts := make([]string, len(lines))
	for i, ln := range lines {
		texts[i] = ln.text
	}
	return strings.Join(texts, "\n")
}

// renderCardLines renders card lines the way the bordered body does: each line
// wrapped to inner and styled as a whole, then split into display rows so the
// joined result is byte-identical.
func renderCardLines(theme Theme, lines []cardLine, inner int) []string {
	out := make([]string, 0, len(lines))
	for _, ln := range lines {
		rendered := cardLineStyle(theme, ln.kind).Render(WrapToWidth(ln.text, inner))
		out = append(out, strings.Split(rendered, "\n")...)
	}
	return out
}

// contextSections builds the sectioned view of a context card (a compaction
// checkpoint or its error), matching renderContext row for row.
func (c toolCard) contextSections(theme Theme, width int) []cardSection {
	sections := []cardSection{{
		name: "header",
		kind: cardSectionHeader,
		rows: newRowsCacheSource(c.contextHeaderRows(theme, width)),
	}}
	bodyWidth := width - 2
	if bodyWidth < 1 {
		bodyWidth = 1
	}
	switch {
	case c.markdownBody() && c.unbounded:
		// Full checkpoint Markdown, canonical segmented source, indented two
		// columns like contextMarkdownRows.
		sections = append(sections, cardSection{
			name: "body",
			kind: cardSectionBody,
			rows: newPrefixRowSource(newMarkdownRowSource(theme, c.body, bodyWidth), "  "),
		})
	case c.markdownBody():
		sections = append(sections, cardSection{
			name: "body",
			kind: cardSectionBody,
			rows: newRowsCacheSource(c.contextMarkdownRows(theme, bodyWidth)),
		})
	case c.unbounded:
		style := rowStyleBody
		if c.state == cardWarn {
			style = rowStyleWarn
		}
		sections = append(sections, cardSection{
			name: "body",
			kind: cardSectionBody,
			rows: newPrefixedTextRowSource(theme, cardLinesJoinedText(c.responseLines()), bodyWidth, style, "  "),
		})
	default:
		sections = append(sections, cardSection{
			name: "body",
			kind: cardSectionBody,
			rows: newRowsCacheSource(c.contextPlainBodyRows(theme, bodyWidth)),
		})
	}
	return sections
}

// borderedSections builds the sectioned view of a bordered card, matching the
// rows render() paints inside the border.
func (c toolCard) borderedSections(theme Theme, inner int) []cardSection {
	sections := []cardSection{{
		name: "header",
		kind: cardSectionHeader,
		rows: newRowsCacheSource(c.headerLines(theme, inner)),
	}}
	if c.isTaskDispatch() {
		var args blockRowSource
		if c.unbounded {
			args = c.taskDispatchRowsSource(theme, inner)
		} else {
			args = cardLinesRowSource(renderCardLines(theme, c.taskDispatchLines(inner), inner))
		}
		if args != nil {
			sections = append(sections, cardSection{name: "args", kind: cardSectionArgs, rows: args})
		}
		// The blank row render() keeps between the dispatch and the report.
		sections = append(sections, cardSection{name: "spacer", kind: cardSectionFooter, rows: newRowsCacheSource([]string{""})})
		if c.markdownBody() {
			sections = append(sections, cardSection{name: "body", kind: cardSectionBody, rows: c.markdownBodyRowsSource(theme, inner)})
			return sections
		}
		if src := c.viewSectionRows(theme, inner); src != nil {
			sections = append(sections, cardSection{name: "view", kind: cardSectionView, rows: src})
		}
		if src := c.bodySectionRows(theme, inner); src != nil {
			sections = append(sections, cardSection{name: "body", kind: cardSectionBody, rows: src})
		}
		if src := c.diffSectionRows(theme, inner); src != nil {
			sections = append(sections, cardSection{name: "diff", kind: cardSectionDiff, rows: src})
		}
		return sections
	}
	if c.markdownBody() {
		sections = append(sections, cardSection{name: "body", kind: cardSectionBody, rows: c.markdownBodyRowsSource(theme, inner)})
		return sections
	}
	// A plain card's bodyLines order: arguments, todo, view, response, diff.
	if src := c.argsSectionRows(theme, inner); src != nil {
		sections = append(sections, cardSection{name: "args", kind: cardSectionArgs, rows: src})
	}
	if src := c.todoSectionRows(theme, inner); src != nil {
		sections = append(sections, cardSection{name: "todo", kind: cardSectionTodo, rows: src})
	}
	if src := c.viewSectionRows(theme, inner); src != nil {
		sections = append(sections, cardSection{name: "view", kind: cardSectionView, rows: src})
	}
	if src := c.bodySectionRows(theme, inner); src != nil {
		sections = append(sections, cardSection{name: "body", kind: cardSectionBody, rows: src})
	}
	if src := c.diffSectionRows(theme, inner); src != nil {
		sections = append(sections, cardSection{name: "diff", kind: cardSectionDiff, rows: src})
	}
	return sections
}

// argsSectionRows builds the argument section. Bounded cards keep the existing
// budgets; an unbounded card builds the section from the source so a huge value
// never becomes one row array.
func (c toolCard) argsSectionRows(theme Theme, inner int) blockRowSource {
	if c.unbounded {
		return c.argumentRowsSource(theme, inner)
	}
	return cardLinesRowSource(renderCardLines(theme, c.argumentLines(inner), inner))
}

// todoSectionRows builds the todo checklist section.
func (c toolCard) todoSectionRows(theme Theme, inner int) blockRowSource {
	if c.unbounded {
		return c.todoRowsSource(theme, inner)
	}
	return cardLinesRowSource(renderCardLines(theme, c.todoLines(), inner))
}

// viewSectionRows builds the live ToolView section.
func (c toolCard) viewSectionRows(theme Theme, inner int) blockRowSource {
	if c.unbounded {
		return c.viewRowsSource(theme, inner)
	}
	return cardLinesRowSource(renderCardLines(theme, c.viewLines(), inner))
}

// bodySectionRows builds the response section.
func (c toolCard) bodySectionRows(theme Theme, inner int) blockRowSource {
	if c.unbounded {
		return c.responseRowsSource(theme, inner)
	}
	return cardLinesRowSource(renderCardLines(theme, c.responseLines(), inner))
}

// diffSectionRows builds the diff section.
func (c toolCard) diffSectionRows(theme Theme, inner int) blockRowSource {
	if c.unbounded {
		return c.diffRowsSource(theme, inner)
	}
	return cardLinesRowSource(renderCardLines(theme, c.diffLines(), inner))
}

// markdownBodyRowsSource builds the Markdown body section. Unbounded cards use
// the canonical fence-safe segmented source, indented two columns like
// markdownBodyRows; bounded cards keep the 10/40-line report budgets.
func (c toolCard) markdownBodyRowsSource(theme Theme, inner int) blockRowSource {
	if c.unbounded {
		return newPrefixRowSource(newMarkdownRowSource(theme, c.markdownSource(), inner), "  ")
	}
	return cardLinesRowSource(c.markdownBodyRows(theme, inner))
}

// argValueText renders one argument value as text: a string verbatim, anything
// else as JSON. An empty value renders as `""` so the card still shows the key
// carried a value, matching argValueRows.
func argValueText(v any) string {
	var text string
	switch t := v.(type) {
	case string:
		text = t
	default:
		if raw, err := json.Marshal(v); err == nil {
			text = string(raw)
		} else {
			text = fmt.Sprintf("%v", v)
		}
	}
	if text == "" {
		return `""`
	}
	return strings.TrimRight(text, "\n")
}

// argumentRowsSource builds an unbounded argument section from the source
// values: every key is shown (no headerOnlyArgs suppression), no value is
// clipped and no "+N more" hint is emitted. Multi-line and over-width values
// keep a hanging gutter and are segmented when large.
func (c toolCard) argumentRowsSource(theme Theme, inner int) blockRowSource {
	if c.rawArgs != "" {
		return newSectionsRowSource([]cardSection{
			{name: "args-heading", kind: cardSectionArgs, rows: newRowsCacheSource([]string{styleRow(theme, rowStyleSystem, "args (unparsed)")})},
			{name: "args-raw", kind: cardSectionArgs, rows: newPrefixedTextRowSource(theme, strings.TrimRight(c.rawArgs, "\n"), maxInt(inner-2, 1), rowStyleError, "  ")},
		})
	}
	if len(c.input) == 0 || c.toolFamily() == "todo" {
		return nil
	}
	var sections []cardSection
	for _, k := range c.expandedKeys() {
		prefix := "  " + k + ": "
		text := argValueText(c.input[k])
		if ui.Width(prefix) >= inner {
			// Even a key alone can consume a narrow row: wrap the key, then put
			// the value in its own gutter.
			sections = append(sections,
				cardSection{name: "arg-key-" + k, kind: cardSectionArgs, rows: newRowsCacheSource([]string{styleRow(theme, rowStyleSystem, "  "+k+":")})},
				cardSection{name: "arg-val-" + k, kind: cardSectionArgs, rows: newPrefixedTextRowSource(theme, text, maxInt(inner-4, 1), rowStyleSystem, "    ")},
			)
			continue
		}
		wrapWidth := inner - ui.Width(prefix)
		if wrappedRowCount(sanitizeTerminal(text), effectiveWrapWidth(wrapWidth)) <= 1 {
			innerSrc := newStyledTextRowSource(theme, text, wrapWidth, rawStyler())
			sections = append(sections, cardSection{
				name: "arg-" + k,
				kind: cardSectionArgs,
				rows: newHangingPrefixRowSource(innerSrc, prefix, strings.Repeat(" ", ui.Width(prefix)), constantStyler(theme, rowStyleSystem)),
			})
			continue
		}
		sections = append(sections,
			cardSection{name: "arg-key-" + k, kind: cardSectionArgs, rows: newRowsCacheSource([]string{styleRow(theme, rowStyleSystem, "  "+k+":")})},
			cardSection{name: "arg-val-" + k, kind: cardSectionArgs, rows: newPrefixedTextRowSource(theme, text, wrapWidth, rowStyleSystem, "    ")},
		)
	}
	if len(sections) == 0 {
		return nil
	}
	return newSectionsRowSource(sections)
}

// todoRowsSource builds an unbounded checklist: every item, no "… N more
// items" hint, the same per-status styling and the progress footer.
func (c toolCard) todoRowsSource(theme Theme, inner int) blockRowSource {
	if c.toolFamily() != "todo" {
		return nil
	}
	items := parseTodoItems(c.input)
	if len(items) == 0 {
		return nil
	}
	lines := make([]string, 0, len(items))
	for _, item := range items {
		mark := "[ ]"
		switch item.Status {
		case agenttool.TodoCompleted:
			mark = "[x]"
		case agenttool.TodoInProgress:
			mark = "[~]"
		}
		lines = append(lines, mark+" "+item.Content)
	}
	styler := func(row string) string {
		switch {
		case strings.HasPrefix(row, "[x]"):
			return styleRow(theme, rowStyleSystem, row)
		case strings.HasPrefix(row, "[~]"):
			return styleRow(theme, rowStyleAccent, row)
		default:
			return styleRow(theme, rowStyleBody, row)
		}
	}
	return newSectionsRowSource([]cardSection{
		{name: "todo-items", kind: cardSectionTodo, rows: newStyledTextRowSource(theme, strings.Join(lines, "\n"), inner, styler)},
		{name: "todo-footer", kind: cardSectionTodo, rows: newRowsCacheSource([]string{styleRow(theme, rowStyleSystem, fmt.Sprintf("%d/%d completed", countTodoDone(items), len(items)))})},
	})
}

// viewRowsSource builds an unbounded live-view section: the attachment notes
// plus the view's full text, with no line budget or "earlier lines" hint.
func (c toolCard) viewRowsSource(theme Theme, inner int) blockRowSource {
	if c.viewText == "" && !c.interactive {
		return nil
	}
	var sections []cardSection
	var notes []string
	switch {
	case c.focused:
		notes = append(notes, styleRow(theme, rowStyleAccent, "interactive · keys go to this tool · Esc leaves"))
	case c.interactive:
		notes = append(notes, styleRow(theme, rowStyleAccent, "attached · view only"))
	}
	if len(notes) > 0 {
		sections = append(sections, cardSection{name: "view-notes", kind: cardSectionView, rows: newRowsCacheSource(notes)})
	}
	if text := strings.TrimRight(c.viewText, "\n"); text != "" {
		sections = append(sections, cardSection{name: "view-text", kind: cardSectionView, rows: newTextRowSource(theme, text, inner, rowStyleBody)})
	}
	if len(sections) == 0 {
		return nil
	}
	return newSectionsRowSource(sections)
}

// responseRowsSource builds an unbounded response section: the whole response,
// segmented when large, with the same body/warn styling as the transcript.
func (c toolCard) responseRowsSource(theme Theme, inner int) blockRowSource {
	if c.toolFamily() == "todo" || len(c.response) == 0 {
		return nil
	}
	lines := c.responseLines()
	if len(lines) == 0 {
		return nil
	}
	kind := lineBody
	if c.state == cardWarn && c.toolFamily() != "bash" && c.toolFamily() != "bash_output" {
		kind = lineBad
	}
	return newTextRowSource(theme, cardLinesJoinedText(lines), inner, rowStyleForCardLine(kind))
}

// diffRowsSource builds an unbounded diff section: the "diff" heading plus
// every diff line, keeping the unified-diff palette per row and never emitting
// the omitted-lines hint.
func (c toolCard) diffRowsSource(theme Theme, inner int) blockRowSource {
	if c.diff == "" {
		return nil
	}
	dl := strings.Split(strings.TrimRight(c.diff, "\n"), "\n")
	lines := make([]string, len(dl))
	for i, ln := range dl {
		lines[i] = "  " + ln
	}
	styler := func(row string) string {
		return cardLineStyle(theme, diffLineKind(strings.TrimLeft(row, " "))).Render(row)
	}
	body := newStyledTextRowSource(theme, strings.Join(lines, "\n"), inner, styler)
	return newSectionsRowSource([]cardSection{
		{name: "diff-header", kind: cardSectionDiff, rows: newRowsCacheSource([]string{styleRow(theme, rowStyleSystem, "diff")})},
		{name: "diff-body", kind: cardSectionDiff, rows: body},
	})
}

// taskDispatchRowsSource builds an unbounded task dispatch section from the
// literal arguments: the complete parameter list in the stable dispatch order,
// with no line or value budget. A multi-line prompt or system prompt becomes a
// segmented source, so an enormous prompt is never materialised as rows.
func (c toolCard) taskDispatchRowsSource(theme Theme, inner int) blockRowSource {
	if c.rawArgs != "" {
		return newSectionsRowSource([]cardSection{
			{name: "dispatch-heading", kind: cardSectionArgs, rows: newRowsCacheSource([]string{styleRow(theme, rowStyleSystem, "args (unparsed)")})},
			{name: "dispatch-raw", kind: cardSectionArgs, rows: newPrefixedTextRowSource(theme, strings.TrimRight(c.rawArgs, "\n"), maxInt(inner-2, 1), rowStyleError, "  ")},
		})
	}
	if len(c.input) == 0 {
		return nil
	}
	known := make(map[string]bool, len(taskDispatchKeys))
	keys := make([]string, 0, len(c.input))
	for _, key := range taskDispatchKeys {
		known[key] = true
		if _, ok := c.input[key]; ok {
			keys = append(keys, key)
		}
	}
	var unknown []string
	for key := range c.input {
		if !known[key] {
			unknown = append(unknown, key)
		}
	}
	sort.Strings(unknown)
	keys = append(keys, unknown...)

	var sections []cardSection
	for _, key := range keys {
		value := c.input[key]
		if text, ok := value.(string); ok && strings.Contains(text, "\n") {
			// Only redundant terminal newlines go; interior blank lines and every
			// leading space on each source line are part of the prompt.
			text = strings.TrimRight(text, "\n")
			sections = append(sections,
				cardSection{name: "dispatch-" + key, kind: cardSectionArgs, rows: newRowsCacheSource([]string{styleRow(theme, rowStyleSystem, "  "+key+":")})},
				cardSection{name: "dispatch-" + key + "-body", kind: cardSectionArgs, rows: newPrefixedTextRowSource(theme, text, maxInt(inner-4, 1), rowStyleSystem, "    ")},
			)
			continue
		}
		text, ok := value.(string)
		if !ok {
			raw, err := json.Marshal(value)
			if err != nil {
				raw = []byte(fmt.Sprintf("%v", value))
			}
			text = string(raw)
		}
		prefix := "  " + key + ": "
		if ui.Width(prefix) >= inner {
			sections = append(sections,
				cardSection{name: "dispatch-" + key, kind: cardSectionArgs, rows: newRowsCacheSource([]string{styleRow(theme, rowStyleSystem, "  "+key+":")})},
				cardSection{name: "dispatch-" + key + "-body", kind: cardSectionArgs, rows: newPrefixedTextRowSource(theme, text, maxInt(inner-4, 1), rowStyleSystem, "    ")},
			)
			continue
		}
		wrapWidth := inner - ui.Width(prefix)
		innerSrc := newStyledTextRowSource(theme, text, wrapWidth, rawStyler())
		sections = append(sections, cardSection{
			name: "dispatch-" + key,
			kind: cardSectionArgs,
			rows: newHangingPrefixRowSource(innerSrc, prefix, strings.Repeat(" ", ui.Width(prefix)), constantStyler(theme, rowStyleSystem)),
		})
	}
	if len(sections) == 0 {
		return nil
	}
	return newSectionsRowSource(sections)
}
