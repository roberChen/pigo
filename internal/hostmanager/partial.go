// This file implements the hub's Partial: the currently unfinished turn
// (spec-host-standard-interface §3.4, §4.4).
//
// Partial is an immutable value. Every event that changes it derives a brand new
// Partial and the hub atomically replaces its reference, so an older attach
// result keeps the value it captured and serialization outside the hub lock can
// never read a map or slice another goroutine is mutating. It never holds a
// completed turn: the host's ViewChanged frame (which precedes the matching
// TurnEnd) has already put those messages into the hub's history shadow.
package hostmanager

import (
	"encoding/json"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostwire"
)

// Partial tool statuses (§4.4).
const (
	partialToolRunning = "running"
	partialToolDone    = "done"
	partialToolError   = "error"
)

// partialResultPreviewRunes bounds the tool result preview a partial carries.
const partialResultPreviewRunes = 512

// PartialTool is one live tool call as Partial reports it. Input stays raw JSON
// so the value is a pure value type that cannot share a map with the host.
type PartialTool struct {
	ID            string
	Name          string
	Status        string
	Input         json.RawMessage
	RawArgs       string
	ResultPreview string
}

// Partial is the immutable snapshot of the unfinished turn.
type Partial struct {
	runID      string
	userPrompt string
	content    agentcore.ContentList
	textParts  []string
	thinking   string
	tools      []PartialTool
}

// IsEmpty reports whether the partial carries no active run and must therefore
// be omitted from a response (§4.4: omit, never null).
func (p *Partial) IsEmpty() bool { return p == nil || p.runID == "" }

// RunID returns the run the partial belongs to ("" when empty).
func (p *Partial) RunID() string {
	if p == nil {
		return ""
	}
	return p.runID
}

// Text joins the accumulated text deltas into one string.
func (p *Partial) Text() string {
	if p == nil || len(p.textParts) == 0 {
		return ""
	}
	if len(p.textParts) == 1 {
		return p.textParts[0]
	}
	n := 0
	for _, part := range p.textParts {
		n += len(part)
	}
	buf := make([]byte, 0, n)
	for _, part := range p.textParts {
		buf = append(buf, part...)
	}
	return string(buf)
}

// ToWire projects the partial onto the wire DTO, or nil when it is empty.
func (p *Partial) ToWire() *hostapi.WirePartial {
	if p.IsEmpty() {
		return nil
	}
	tools := make([]hostapi.WirePartialTool, 0, len(p.tools))
	for _, t := range p.tools {
		tools = append(tools, hostapi.WirePartialTool{
			ID:            t.ID,
			Name:          t.Name,
			Status:        t.Status,
			Input:         t.Input,
			RawArgs:       t.RawArgs,
			ResultPreview: t.ResultPreview,
		})
	}
	return &hostapi.WirePartial{
		RunID:      p.runID,
		UserPrompt: p.userPrompt,
		Content:    hostwire.ToWireContentList(p.content),
		Text:       p.Text(),
		Thinking:   p.thinking,
		Tools:      tools,
	}
}

// ---------- derivation ----------

// partialRunStarted starts a new partial. The previous run's state is discarded
// entirely (§3.4: RunStarted clears and restarts).
func partialRunStarted(e agenthost.RunStarted) *Partial {
	return &Partial{
		runID:      e.RunID,
		userPrompt: e.Prompt,
		content:    cloneContentList(e.Content),
		tools:      []PartialTool{},
	}
}

// partialTextDelta appends one increment. The parts slice is copied so an older
// Partial keeps its own backing array.
func partialTextDelta(p *Partial, delta string) *Partial {
	next := p.orEmpty()
	parts := make([]string, len(next.textParts)+1)
	copy(parts, next.textParts)
	parts[len(next.textParts)] = delta
	cp := *next
	cp.textParts = parts
	return &cp
}

// partialThinkingDelta replaces the cumulative thinking text (§4.4: replace
// semantics).
func partialThinkingDelta(p *Partial, text string) *Partial {
	next := p.orEmpty()
	cp := *next
	cp.thinking = text
	return &cp
}

// partialToolStart records a running tool call, replacing any earlier entry
// with the same id (one ToolStart per call, but a repeated call id must not
// duplicate the card).
func partialToolStart(p *Partial, e agenthost.ToolStart) *Partial {
	next := p.orEmpty()
	tool := PartialTool{
		ID:      e.ID,
		Name:    e.Name,
		Status:  partialToolRunning,
		Input:   marshalToolInput(e.Input),
		RawArgs: e.RawArgs,
	}
	tools := make([]PartialTool, 0, len(next.tools)+1)
	replaced := false
	for _, t := range next.tools {
		if t.ID == e.ID && e.ID != "" {
			tools = append(tools, tool)
			replaced = true
			continue
		}
		tools = append(tools, t)
	}
	if !replaced {
		tools = append(tools, tool)
	}
	cp := *next
	cp.tools = tools
	return &cp
}

// partialToolEnd closes one tool call: status becomes done or error and the
// bounded result preview is attached.
func partialToolEnd(p *Partial, e agenthost.ToolEnd) *Partial {
	next := p.orEmpty()
	status := partialToolDone
	if !e.OK {
		status = partialToolError
	}
	preview := truncateRunes(e.Result, partialResultPreviewRunes)
	tools := make([]PartialTool, 0, len(next.tools)+1)
	found := false
	for _, t := range next.tools {
		if t.ID == e.ID && e.ID != "" {
			t.Status = status
			t.ResultPreview = preview
			found = true
		}
		tools = append(tools, t)
	}
	if !found && e.ID != "" {
		// A tool.end without a matching tool.start still belongs to the live
		// turn: record it so a reconnecting client sees the card.
		tools = append(tools, PartialTool{
			ID:            e.ID,
			Status:        status,
			ResultPreview: preview,
		})
	}
	cp := *next
	cp.tools = tools
	return &cp
}

// partialTurnCommitted clears the turn-local state after the turn was committed
// to history: the assistant message and its tool results are in the hub's
// history shadow by then, so keeping them in the partial would duplicate them
// on reconstruction (§4.4).
func partialTurnCommitted(p *Partial) *Partial {
	if p.IsEmpty() {
		return p
	}
	cp := *p
	cp.textParts = nil
	cp.thinking = ""
	cp.tools = []PartialTool{}
	return &cp
}

// partialCompacted clears the folded turn state after a successful compaction
// (§3.4: after a compaction the history shadow is authoritative).
func partialCompacted(p *Partial) *Partial {
	return partialTurnCommitted(p)
}

// partialDone clears the partial when the run ends (§3.4).
func partialDone(*Partial) *Partial { return nil }

// orEmpty returns p, or a fresh empty partial when p is nil, so a derivation
// can never panic on a missing partial.
func (p *Partial) orEmpty() *Partial {
	if p == nil {
		return &Partial{tools: []PartialTool{}}
	}
	return p
}

// marshalToolInput turns the decoded arguments object into raw JSON, or nil
// when there is none (the wire field is omitted then).
func marshalToolInput(in map[string]any) json.RawMessage {
	if len(in) == 0 {
		return nil
	}
	raw, err := json.Marshal(in)
	if err != nil || !json.Valid(raw) {
		return nil
	}
	return raw
}

// truncateRunes shortens s to at most max runes without splitting one.
func truncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max]) + "…"
}

// cloneContentList deep-copies a content list. The concrete content types are
// plain values except ToolCallContent, whose Arguments is a byte slice that
// must not be shared with the run goroutine.
func cloneContentList(list agentcore.ContentList) agentcore.ContentList {
	if len(list) == 0 {
		return nil
	}
	out := make(agentcore.ContentList, 0, len(list))
	for _, c := range list {
		switch v := c.(type) {
		case agentcore.ToolCallContent:
			cp := v
			cp.Arguments = append(json.RawMessage(nil), v.Arguments...)
			out = append(out, cp)
		case *agentcore.ToolCallContent:
			if v == nil {
				continue
			}
			cp := *v
			cp.Arguments = append(json.RawMessage(nil), v.Arguments...)
			out = append(out, cp)
		case *agentcore.TextContent:
			if v == nil {
				continue
			}
			out = append(out, *v)
		case *agentcore.ThinkingContent:
			if v == nil {
				continue
			}
			cp := *v
			if cp.Parts != nil {
				cp.Parts = append([]agentcore.ReasoningPart(nil), cp.Parts...)
			}
			if cp.SourceReplayScope != nil {
				scope := *cp.SourceReplayScope
				cp.SourceReplayScope = &scope
			}
			out = append(out, cp)
		case *agentcore.ImageContent:
			if v == nil {
				continue
			}
			out = append(out, *v)
		default:
			out = append(out, c)
		}
	}
	return out
}
