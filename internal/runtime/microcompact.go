// This file implements request-view tool-result folding (microcompact): when the
// context approaches the auto-compaction trigger, stale large tool results are
// replaced in the LLM request with a short placeholder. The durable message
// history, session file and compaction inputs are untouched — only the
// per-request copy shaped by TransformContext changes — so the model still sees
// the full transcript on disk (session_log) and a compaction checkpoint never
// folds a placeholder.
//
// The mechanism buys cheap headroom before a full summarization compaction:
// tool output is the largest, least reusable part of a long coding session,
// while the model rarely needs an old file dump again. It mirrors the
// tool-output pruning/masking approaches of opencode and Gemini CLI.
package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/compaction"
)

const (
	// pruneMinResultBytes is the smallest tool result worth folding: below this
	// the placeholder plus framing would save little.
	pruneMinResultBytes = 8 * 1024
	// pruneKeepRecentResults protects the newest results so the current working
	// set (the files/commands the turn just touched) stays verbatim.
	pruneKeepRecentResults = 6
	// pruneMinAgeTurns is how many assistant turns must separate a result from
	// the present before it is eligible.
	pruneMinAgeTurns = 2
	// prunePreviewBytes is the head preview kept inside a folded placeholder.
	prunePreviewBytes = 200
	// pruneAtRatio starts folding once the estimated request is at this share of
	// the compaction trigger (the default ladder's 60% line against its 80%).
	pruneAtRatio = 0.75
	// pruneTargetRatio stops folding at this share of the trigger.
	pruneTargetRatio = 0.5
)

// pruneProtectedTools holds tool names whose results are never folded: their
// output is a human answer or a durable report a later decision depends on.
var pruneProtectedTools = map[string]bool{
	"question":    true,
	"task":        true, // synchronous sub-agent final report
	"task_output": true,
	"todo":        true,
}

// prunePlaceholderPrefix marks a folded result, so a second pass can recognize
// it and the model can tell why the output is gone.
const prunePlaceholderPrefix = "[old tool result folded to save context:"

// pruneOutcome is the result of one request-view folding pass.
type pruneOutcome struct {
	// Messages is the shaped request list (the original when nothing changed).
	Messages agentcore.MessageList
	// PrunedCount is how many tool results were replaced.
	PrunedCount int
	// SavedTokens is the approximate token reduction.
	SavedTokens int
	// FoldedTokens is the pure token estimate of the shaped view.
	FoldedTokens int
}

// pruneToolResults returns a request-only copy of msgs with stale large tool
// results folded when the context is close to triggerTokens. It is a pure
// function of the message list and the trigger, so a resumed session reaches
// the same view without persisted state.
//
// The size comparison uses the deterministic sum of message estimates, NOT the
// provider usage block: usage reports the size of the PREVIOUS request, which
// after a fold reflects the folded view. Using it here would make the decision
// flip-flop between folded and full history every turn.
func pruneToolResults(msgs agentcore.MessageList, triggerTokens int) pruneOutcome {
	out := pruneOutcome{Messages: msgs}
	if triggerTokens <= 0 || len(msgs) == 0 {
		return out
	}
	before := compaction.EstimatePostCompactionTokens(msgs)
	if float64(before) <= float64(triggerTokens)*pruneAtRatio {
		return out
	}
	target := int(float64(triggerTokens) * pruneTargetRatio)
	if target >= before {
		return out
	}

	// Precompute, in one reverse pass, how many assistant messages follow each
	// index, and cache each tool result's text once.
	assistantsAfter := make([]int, len(msgs))
	after := 0
	for i := len(msgs) - 1; i >= 0; i-- {
		assistantsAfter[i] = after
		if msgs[i].Role() == agentcore.RoleAssistant {
			after++
		}
	}
	var order []int
	for i, m := range msgs {
		if _, ok := m.(agentcore.ToolResultMessage); ok {
			order = append(order, i)
		}
	}
	if len(order) == 0 {
		return out
	}
	protectedCalls := skillReadToolCallIDs(msgs)

	type candidate struct {
		idx  int
		body string
	}
	protectFrom := len(order) - pruneKeepRecentResults
	if protectFrom < 0 {
		protectFrom = 0
	}
	var cands []candidate
	for pos, idx := range order {
		if pos >= protectFrom {
			break // newest results stay verbatim
		}
		tr := msgs[idx].(agentcore.ToolResultMessage)
		if tr.IsError || pruneProtectedTools[strings.ToLower(tr.ToolName)] ||
			len(tr.OutcomeIDs) > 0 || protectedCalls[tr.ToolCallID] {
			continue
		}
		if hasNonTextContent(tr.Content) {
			continue
		}
		body := toolResultText(tr)
		if body == "" || strings.HasPrefix(strings.TrimSpace(body), prunePlaceholderPrefix) {
			continue
		}
		if assistantsAfter[idx] < pruneMinAgeTurns {
			continue
		}
		if len(body) < pruneMinResultBytes {
			continue
		}
		cands = append(cands, candidate{idx: idx, body: body})
	}
	if len(cands) == 0 {
		return out
	}

	needSaved := before - target
	savedTokens := 0
	view := append(agentcore.MessageList(nil), msgs...)
	pruned := 0
	for _, c := range cands {
		if savedTokens >= needSaved {
			break
		}
		tr := view[c.idx].(agentcore.ToolResultMessage)
		placeholder := foldedPlaceholder(tr.ToolCallID, tr.ToolName, len(c.body), c.body)
		savedBytes := len(c.body) - len(placeholder)
		if savedBytes <= 0 {
			continue
		}
		tr.Content = agentcore.ContentList{agentcore.NewTextContent(placeholder)}
		view[c.idx] = tr
		pruned++
		savedTokens += (savedBytes + 3) / 4
	}
	if pruned == 0 {
		return out
	}
	out.Messages = view
	out.PrunedCount = pruned
	out.SavedTokens = savedTokens
	out.FoldedTokens = compaction.EstimatePostCompactionTokens(view)
	return out
}

// skillReadToolCallIDs returns the tool-call IDs of reads that loaded a SKILL.md
// body (or a pigo:// skill file). Skill bodies are step-by-step instructions a
// multi-step workflow may still be following, so their read result is never
// folded.
func skillReadToolCallIDs(msgs agentcore.MessageList) map[string]bool {
	var ids map[string]bool
	for _, m := range msgs {
		am, ok := m.(agentcore.AssistantMessage)
		if !ok {
			continue
		}
		for _, c := range am.Content {
			tc, ok := c.(agentcore.ToolCallContent)
			if !ok || !strings.EqualFold(tc.Name, "read") {
				continue
			}
			var args struct {
				Path string `json:"path"`
			}
			if err := json.Unmarshal(tc.Arguments, &args); err != nil {
				continue
			}
			if strings.Contains(args.Path, "SKILL.md") || strings.HasPrefix(args.Path, "pigo://skills/") {
				if ids == nil {
					ids = make(map[string]bool)
				}
				ids[tc.ID] = true
			}
		}
	}
	return ids
}

// foldedPlaceholder renders the short text that replaces a folded result: what
// was folded, how big it was, and how to recover it. It deliberately carries no
// dynamic turn age: the placeholder is re-rendered on every request, and a
// changing "N turns ago" would invalidate the prompt-cache prefix of every
// folded result on every turn.
func foldedPlaceholder(callID, tool string, bytes int, body string) string {
	preview := strings.TrimSpace(body)
	if len(preview) > prunePreviewBytes {
		preview = truncateRuneBytes(preview, prunePreviewBytes) + "…"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s, %d bytes", prunePlaceholderPrefix, tool, bytes)
	if callID != "" {
		fmt.Fprintf(&b, ", call %s", callID)
	}
	b.WriteString("]\n")
	if preview != "" {
		b.WriteString(preview)
		b.WriteString("\n")
	}
	if callID != "" {
		fmt.Fprintf(&b, "[the original output may still be in the persisted session transcript; try session_log (look for tool call %s), or re-run the tool for fresh output]", callID)
	} else {
		b.WriteString("[the original output may still be in the persisted session transcript; try session_log, or re-run the tool for fresh output]")
	}
	return b.String()
}

// wrapToolResultPrune composes request-view folding onto a TransformContext
// seam. trigger returns the current compaction trigger point (0 disables it).
func wrapToolResultPrune(inner func(ctx context.Context, msgs agentcore.MessageList) agentcore.MessageList, trigger func() int) func(ctx context.Context, msgs agentcore.MessageList) agentcore.MessageList {
	return func(ctx context.Context, msgs agentcore.MessageList) agentcore.MessageList {
		if inner != nil {
			msgs = inner(ctx, msgs)
		}
		return pruneToolResults(msgs, trigger()).Messages
	}
}

func toolResultText(tr agentcore.ToolResultMessage) string {
	if len(tr.Content) == 1 {
		if t, ok := tr.Content[0].(agentcore.TextContent); ok {
			return t.Text
		}
	}
	var b strings.Builder
	for _, c := range tr.Content {
		if t, ok := c.(agentcore.TextContent); ok {
			b.WriteString(t.Text)
		}
	}
	return b.String()
}

func hasNonTextContent(content agentcore.ContentList) bool {
	for _, c := range content {
		if _, ok := c.(agentcore.TextContent); !ok {
			return true
		}
	}
	return false
}

// truncateRuneBytes cuts s to at most max bytes without splitting a rune.
func truncateRuneBytes(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
