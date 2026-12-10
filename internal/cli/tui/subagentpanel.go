// This file implements the live sub-agent inspector. Rows show elapsed time,
// current child-context tokens and the latest block's one-line summary; expansion
// exposes the message chain, one line per user/thinking/text/tool-call/compaction
// block. Each line carries a bounded Detail preview (file name, command, opening
// words) and a tool call carries its own result on the same line, so a call and
// its output are never two rows. Full message bodies, reasoning and tool output
// stay in the child.
package tui

import (
	"fmt"
	"strings"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
)

const (
	maxExpandedLines = 12
)

// subagentRow is keyed by the parent call id (sync) or job id (async).
type subagentRow struct {
	id       string
	desc     string
	activity string
	tokens   int
	start    time.Time
	blocks   []agentcore.SubAgentBlock
}

type subagentPanel struct {
	order []string
	byID  map[string]*subagentRow
	// retired prevents late events from resurrecting a settled child.
	retired   map[string]struct{}
	selecting bool
	selected  int
	expanded  bool
}

// sanitizeRowText makes a description or activity safe to paint on exactly one
// line. Background descriptions fall back to the raw prompt, which routinely
// contains newlines and control bytes; letting either through would paint extra
// rows the layout never reserved and desynchronise the click map from the frame.
func sanitizeRowText(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\r' || r == '\t':
			return ' '
		case r < 0x20 || r == 0x7f:
			return -1
		}
		return r
	}, s)
	return strings.Join(strings.Fields(s), " ")
}

func (p *subagentPanel) add(id, desc string, now time.Time) {
	if p.byID == nil {
		p.byID = make(map[string]*subagentRow)
	}
	delete(p.retired, id)
	desc = sanitizeRowText(desc)
	if row, ok := p.byID[id]; ok {
		row.desc = desc
		row.start = now
		return
	}
	p.byID[id] = &subagentRow{id: id, desc: desc, start: now}
	p.order = append(p.order, id)
}

// observe folds one metadata snapshot into the panel and reports whether
// anything visible changed, so the caller relayouts only on a real change.
// StartedAt is authoritative when present, so a row first discovered late (after
// Resume, reload or a tick) still reports the child's true elapsed time.
func (p *subagentPanel) observe(ev agentcore.SubAgentProgressEvent, now time.Time) bool {
	id := ev.ToolCallID
	if id == "" {
		return false
	}
	if _, gone := p.retired[id]; gone {
		return false
	}
	if p.byID == nil {
		p.byID = make(map[string]*subagentRow)
	}
	row, exists := p.byID[id]
	changed := false
	if !exists {
		row = &subagentRow{id: id}
		p.byID[id] = row
		p.order = append(p.order, id)
		changed = true
	}
	start := ev.StartedAt
	if start.IsZero() {
		start = now
	}
	if !exists || !row.start.Equal(start) {
		row.start = start
		changed = true
	}
	if desc := sanitizeRowText(ev.Description); desc != "" && desc != row.desc {
		row.desc = desc
		changed = true
	}
	if activity := sanitizeRowText(ev.Activity); activity != "" && activity != row.activity {
		row.activity = activity
		changed = true
	}
	if ev.Tokens != row.tokens {
		row.tokens = ev.Tokens
		changed = true
	}
	if ev.Blocks != nil && !blocksEqual(row.blocks, ev.Blocks) {
		row.blocks = append(row.blocks[:0], ev.Blocks...)
		changed = true
	}
	return changed
}

// update is the non-reporting form of observe, kept for callers that do not
// track layout impact.
func (p *subagentPanel) update(id, desc, activity string, tokens int, blocks []agentcore.SubAgentBlock, now time.Time) {
	p.observe(agentcore.SubAgentProgressEvent{
		ToolCallID: id, Description: desc, Activity: activity, Tokens: tokens, Blocks: blocks,
	}, now)
}

// blocksEqual reports whether two metadata chains render identically.
func blocksEqual(a, b []agentcore.SubAgentBlock) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (p *subagentPanel) remove(id string) bool {
	p.markRetired(id)
	if _, ok := p.byID[id]; !ok {
		return false
	}
	delete(p.byID, id)
	for i, v := range p.order {
		if v == id {
			p.order = append(p.order[:i], p.order[i+1:]...)
			break
		}
	}
	if len(p.order) == 0 {
		p.clearSelection()
	} else if p.selected >= len(p.order) {
		p.selected = len(p.order) - 1
	}
	return true
}

func (p *subagentPanel) retire(id string) bool { return p.remove(id) }

func (p *subagentPanel) markRetired(id string) {
	if p.retired == nil {
		p.retired = make(map[string]struct{})
	}
	p.retired[id] = struct{}{}
}

func (p *subagentPanel) active() int { return len(p.order) }

func (p *subagentPanel) hasSelection() bool {
	return p.selecting && p.selected >= 0 && p.selected < len(p.order)
}

func (p *subagentPanel) clearSelection() {
	p.selecting = false
	p.selected = 0
	p.expanded = false
}

func (p *subagentPanel) selectUp() {
	if len(p.order) == 0 {
		return
	}
	if !p.selecting {
		p.selecting = true
		p.selected = len(p.order) - 1
	} else if p.selected > 0 {
		p.selected--
	}
	p.expanded = false
}

func (p *subagentPanel) selectDown() {
	if len(p.order) == 0 {
		return
	}
	if !p.selecting {
		p.selecting = true
		p.selected = 0
	} else if p.selected < len(p.order)-1 {
		p.selected++
	}
	p.expanded = false
}

func (p *subagentPanel) toggleExpand() {
	if p.hasSelection() {
		p.expanded = !p.expanded
	}
}

// toggleID implements mouse expansion and preserves the keyboard selection.
func (p *subagentPanel) toggleID(id string) bool {
	for i, candidate := range p.order {
		if candidate != id {
			continue
		}
		if p.selecting && p.selected == i && p.expanded {
			p.expanded = false
			return true
		}
		p.selecting = true
		p.selected = i
		p.expanded = true
		return true
	}
	return false
}

func (p *subagentPanel) expandedID() string {
	if p.expanded && p.hasSelection() {
		return p.order[p.selected]
	}
	return ""
}

func (p subagentPanel) lineCount(width int) int {
	if len(p.order) == 0 || width <= 0 {
		return 0
	}
	n := len(p.order)
	if p.expanded && p.hasSelection() {
		if row := p.byID[p.order[p.selected]]; row != nil {
			n += len(p.expandedLines(row, width))
		}
	}
	return n
}

func (p subagentPanel) view(theme Theme, width int, now time.Time) string {
	if len(p.order) == 0 || width <= 0 {
		return ""
	}
	lines := make([]string, 0, len(p.order)+1)
	for i, id := range p.order {
		row := p.byID[id]
		if row == nil {
			continue
		}
		cursored := p.selecting && i == p.selected
		lines = append(lines, TruncateToWidth(row.render(theme, now, cursored, cursored && p.expanded), width))
		if cursored && p.expanded {
			for _, line := range p.expandedLines(row, width) {
				lines = append(lines, theme.System.Render(line))
			}
		}
	}
	return strings.Join(lines, "\n")
}

// expandedLines returns exactly one line per visible block, plus an omission
// marker. Metadata is deliberately short enough to avoid wrapping content.
func (p subagentPanel) expandedLines(row *subagentRow, width int) []string {
	const indent = "  "
	if len(row.blocks) == 0 {
		return []string{indent + "(no message blocks yet)"}
	}
	lines := make([]string, 0, min(len(row.blocks), maxExpandedLines)+1)
	omitted := 0
	start := 0
	if len(row.blocks) > maxExpandedLines {
		// Reserve one of the capped rows for the omission marker itself.
		start = len(row.blocks) - maxExpandedLines + 1
		omitted = start
	}
	if omitted > 0 {
		lines = append(lines, fmt.Sprintf("%s… %d earlier blocks", indent, omitted))
	}
	for _, block := range row.blocks[start:] {
		lines = append(lines, indent+formatSubAgentBlock(block))
	}
	for i := range lines {
		lines[i] = TruncateToWidth(lines[i], width)
	}
	return lines
}

// subAgentBlockLabel names a block's kind the way a reader thinks of it: a tool
// call carries the tool that is running, so "tool read" reads as one action
// rather than an opaque "tool_call".
func subAgentBlockLabel(block agentcore.SubAgentBlock) string {
	switch block.Kind {
	case agentcore.SubAgentBlockToolCall:
		return "tool " + block.ToolName
	case agentcore.SubAgentBlockToolResult:
		// Only an orphan result reaches here: a result with a call is merged onto
		// the call's own line by the digest.
		return "result " + block.ToolName
	case agentcore.SubAgentBlockThinking:
		// The inspector is a cost view, not a second transcript: reasoning is
		// summarized as "thinking" plus its token cost, never as its text.
		return "thinking"
	default:
		return strings.ReplaceAll(block.Kind, "_", " ")
	}
}

// formatSubAgentBlock renders one chain line: sequence, what the block is, the
// bounded detail that makes it recognizable (the file, the command, the opening
// words of a message), the tool outcome when it has one, and the token cost.
//
// A tool call and its result are one line: the call's Detail says what ran and
// the trailing "→ …" / "✗ …" says how it ended, so a reader never has to match a
// call row against a separate result row.
func formatSubAgentBlock(block agentcore.SubAgentBlock) string {
	line := fmt.Sprintf("%03d %s", block.Seq, subAgentBlockLabel(block))
	// A text or reasoning block shows its cost and nothing else: the child's words
	// stay in the child's session, so the inspector stays a scan of "what ran, what
	// it cost" rather than a second, truncated transcript.
	costOnly := block.Kind == agentcore.SubAgentBlockText || block.Kind == agentcore.SubAgentBlockThinking
	if detail := sanitizeRowText(block.Detail); detail != "" && !costOnly {
		line += "  " + detail
	}
	switch block.Kind {
	case agentcore.SubAgentBlockToolCall, agentcore.SubAgentBlockToolResult:
		// A tool row leads with the call's description (its Detail) and its cost.
		// Only a failure adds anything: repeating "→ ok" on every successful call
		// was noise, and the output body is the child's, not this view's.
		if block.Done && block.Failed {
			line += "  ✗"
			if result := sanitizeRowText(block.Result); result != "" {
				line += " " + result
			}
		}
	}
	// A running tool is marked; a streaming text/thinking block is not, because its
	// cost is the whole signal and an ellipsis next to a lone "· 17 tok" reads as a
	// truncated body rather than as progress.
	if !block.Done && block.Kind != agentcore.SubAgentBlockUser && !costOnly {
		line += " …"
	}
	if block.Tokens > 0 {
		line += " · " + humanizeInt(block.Tokens) + " tok"
	}
	return line
}

// statusRowAt maps a painted panel screen row back to its child id.
func (p subagentPanel) statusRowAt(row, width int) (string, bool) {
	if row < 0 {
		return "", false
	}
	for i, id := range p.order {
		if row == 0 {
			return id, true
		}
		row--
		if p.selecting && p.selected == i && p.expanded {
			r := p.byID[id]
			if r == nil {
				continue
			}
			n := len(p.expandedLines(r, width))
			if row < n {
				return id, true
			}
			row -= n
		}
	}
	return "", false
}

// latestDetail returns the subject of the most recent block that has one: the
// file being edited, the command being run, the opening words of the answer. It
// is what turns the collapsed row from "Editing" into "Editing internal/x.go".
func (r subagentRow) latestDetail() string {
	for i := len(r.blocks) - 1; i >= 0; i-- {
		b := r.blocks[i]
		if b.Kind == agentcore.SubAgentBlockUser {
			// The delegated prompt is already the row's description.
			continue
		}
		if d := sanitizeRowText(b.Detail); d != "" {
			return d
		}
		if d := sanitizeRowText(b.Result); d != "" {
			return d
		}
	}
	return ""
}

func (r subagentRow) render(theme Theme, now time.Time, selected, expanded bool) string {
	var head strings.Builder
	if expanded {
		head.WriteString("▾")
	} else {
		head.WriteString("▸")
	}
	if desc := sanitizeRowText(r.desc); desc != "" {
		fmt.Fprintf(&head, " %s ·", desc)
	}
	activity := sanitizeRowText(r.activity)
	if detail := r.latestDetail(); detail != "" && !strings.Contains(activity, detail) {
		// "Editing" + "internal/x.go" reads as "Editing internal/x.go", which is
		// the whole point of the collapsed row: what, not just which phase.
		activity = strings.TrimSpace(activity + " " + detail)
	}
	fmt.Fprintf(&head, " %s", activity)
	stats := formatElapsed(now.Sub(r.start))
	if r.tokens > 0 {
		stats += " · " + humanizeInt(r.tokens) + " tok"
	}
	headStyle := theme.Spinner
	cursor := "  "
	if selected {
		headStyle = theme.Accent
		cursor = theme.Accent.Render("❯ ")
	}
	return cursor + headStyle.Render(head.String()) + " " + theme.System.Render("("+stats+")")
}
