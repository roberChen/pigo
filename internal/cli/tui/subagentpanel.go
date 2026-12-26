// This file owns sub-agent metadata rows, stable dispatch order and keyboard
// selection. Bottom status rendering lives in subagentstatus.go; the preview and
// fullscreen transcript inspector live in subagentinspect.go.
package tui

import (
	"fmt"
	"strings"
	"time"

	"github.com/roberChen/pigo/internal/agentcore"
)

// subagentRow is keyed by the parent call id (sync) or job id (async).
type subagentRow struct {
	id       string
	desc     string
	activity string
	tokens   int
	start    time.Time
	blocks   []agentcore.SubAgentBlock

	// program/agent provide a useful fallback when Description is empty.
	program string
	agent   string
	// provisionalUntil protects a starting or newly migrated asynchronous row
	// from the run-end sweep. Observed live progress clears the grace deadline.
	provisionalUntil time.Time
}

type subagentPanel struct {
	order []string
	byID  map[string]*subagentRow
	// retired prevents late events from resurrecting a settled child.
	retired   map[string]struct{}
	selecting bool
	selected  int
	// panelOpen reports whether the bar item opened the sub-agent status drawer
	// above the persistent bar. The rows keep updating while it is closed; a
	// click on the bar's sub-agent block toggles it.
	panelOpen bool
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
	if id == "" {
		return
	}
	if p.byID == nil {
		p.byID = make(map[string]*subagentRow)
	}
	delete(p.retired, id)
	desc = sanitizeRowText(desc)
	if row, ok := p.byID[id]; ok {
		row.desc = desc
		row.start = now
		row.provisionalUntil = now.Add(startupGrace)
		return
	}
	p.byID[id] = &subagentRow{id: id, desc: desc, start: now, provisionalUntil: now.Add(startupGrace)}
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
	if !row.provisionalUntil.IsZero() {
		row.provisionalUntil = time.Time{}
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

// detachRow removes a row while optionally tombstoning its id. Keeping the
// tombstone decision here explicit is what lets an expired startup sweep remove
// a row without declaring a late-registering child dead.
func (p *subagentPanel) detachRow(id string, tombstone bool) bool {
	if tombstone {
		p.markRetired(id)
	}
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
		p.panelOpen = false
	} else if p.selected >= len(p.order) {
		p.selected = len(p.order) - 1
	}
	return true
}

func (p *subagentPanel) remove(id string) bool { return p.detachRow(id, true) }
func (p *subagentPanel) retire(id string) bool { return p.remove(id) }

func (p *subagentPanel) markRetired(id string) {
	if p.retired == nil {
		p.retired = make(map[string]struct{})
	}
	p.retired[id] = struct{}{}
}

func (p subagentPanel) active() int { return len(p.order) }

func (p subagentPanel) hasSelection() bool {
	return p.selecting && p.selected >= 0 && p.selected < len(p.order)
}

func (p *subagentPanel) clearSelection() {
	p.selecting = false
	p.selected = 0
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
}

// migrateID atomically changes a launching call id into its background job id.
// Selection is index-based and therefore follows the row without moving.
func (p *subagentPanel) migrateID(oldID, newID string, now time.Time) (migrated, alreadyRetired bool) {
	if oldID == "" || newID == "" || oldID == newID {
		return false, false
	}
	oldRow, exists := p.byID[oldID]
	if !exists {
		return false, false
	}
	_, alreadyRetired = p.retired[newID]
	p.markRetired(oldID)
	if newRow, ok := p.byID[newID]; ok {
		// Prefer metadata observed under the registered job id; fill gaps from the
		// launching row. The existing job row retains its dispatch position.
		if newRow.desc == "" {
			newRow.desc = oldRow.desc
		}
		if newRow.activity == "" {
			newRow.activity = oldRow.activity
		}
		if newRow.start.IsZero() {
			newRow.start = oldRow.start
		}
		if newRow.tokens == 0 {
			newRow.tokens = oldRow.tokens
		}
		if len(newRow.blocks) == 0 {
			newRow.blocks = append([]agentcore.SubAgentBlock(nil), oldRow.blocks...)
		}
		newRow.provisionalUntil = now.Add(startupGrace)
		p.detachRow(oldID, true)
		return true, alreadyRetired
	}

	oldRow.id = newID
	oldRow.provisionalUntil = now.Add(startupGrace)
	p.byID[newID] = oldRow
	delete(p.byID, oldID)
	for i, id := range p.order {
		if id == oldID {
			p.order[i] = newID
			break
		}
	}
	return true, alreadyRetired
}

// latestDetail returns the subject of the most recent block that has one: the
// file being edited, the command being run, the opening words of the answer. It
// is what turns the status row from "Editing" into "Editing internal/x.go".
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

// subAgentBlockLabel names a block's kind the way a reader thinks of it. These
// metadata helpers stay available to D2; they do not imply inline expansion.
func subAgentBlockLabel(block agentcore.SubAgentBlock) string {
	switch block.Kind {
	case agentcore.SubAgentBlockToolCall:
		return "tool " + block.ToolName
	case agentcore.SubAgentBlockToolResult:
		return "result " + block.ToolName
	case agentcore.SubAgentBlockThinking:
		return "thinking"
	default:
		return strings.ReplaceAll(block.Kind, "_", " ")
	}
}

// formatSubAgentBlock renders a bounded metadata summary. D2's full transcript
// inspector uses full blocks instead; this helper never becomes a bottom row.
func formatSubAgentBlock(block agentcore.SubAgentBlock) string {
	line := fmt.Sprintf("%03d %s", block.Seq, subAgentBlockLabel(block))
	costOnly := block.Kind == agentcore.SubAgentBlockText || block.Kind == agentcore.SubAgentBlockThinking
	if detail := sanitizeRowText(block.Detail); detail != "" && !costOnly {
		line += "  " + detail
	}
	switch block.Kind {
	case agentcore.SubAgentBlockToolCall, agentcore.SubAgentBlockToolResult:
		if block.Done && block.Failed {
			line += "  ✗"
			if result := sanitizeRowText(block.Result); result != "" {
				line += " " + result
			}
		}
	}
	if !block.Done && block.Kind != agentcore.SubAgentBlockUser && !costOnly {
		line += " …"
	}
	if block.Tokens > 0 {
		line += " · " + humanizeInt(block.Tokens) + " tok"
	}
	return line
}
