// This file implements the summary over-limit recovery path: draft capture,
// one rewriteOnce pass, deterministic hard truncation and minimal checkpoints
// (tasks/spec-compaction-overlimit.md).
package compaction

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/provider"
)

// ErrProviderException marks a provider/transport failure during compaction.
// It is never retried, truncated, or installed: callers abort the session and
// keep the compaction gate suspended.
var ErrProviderException = errors.New("compaction: provider exception")

// ErrRewriteFormat marks rewrite output that cannot be accepted as a checkpoint.
var ErrRewriteFormat = errors.New("compaction: rewrite output format invalid")

const (
	summaryHardTruncatedMarkerFormat = "> [compaction: summary hard-truncated; omitted %d bytes; covered messages %d..%d; full history retained in session JSONL; use session history tools to recover details]"
	firstRoundTrimmedMarkerFormat    = "> [compaction: summary generated from a trimmed first-round transcript; omitted %d bytes; covered messages %d..%d; full history retained in session JSONL]"
	transcriptTrimmedMarkerFormat    = "> [compaction: rewrite transcript trimmed; omitted message groups at indices %s (%d bytes); full history retained in session JSONL]"
	rewriteUsedMarker                = "> [compaction: summary condensed from the first-round result and full transcript]"
	minimalMarker                    = "> [compaction: summary generation unavailable or empty; installed minimal checkpoint; full history retained in session JSONL]"
)

// formatHeadings are the template headings accepted by the rewrite format gate.
var formatHeadings = []string{
	"## Goal",
	"## Constraints & Preferences",
	"## Progress",
	"## Key Decisions",
	"## Files & Code Map",
	"## Errors & Failed Attempts",
	"## Next Steps",
	"## Critical Context",
}

// promptTrimReport records what the first-round prompt builder omitted.
type promptTrimReport struct {
	Trimmed                     bool
	OmittedParts                int
	OmittedBytes                int
	PreviousSummaryTrimmed      int
	PreviousInstructionsTrimmed int
}

// firstRoundDraft is the outcome of the first summarization call. Raw is always
// retained even when the response was truncated or over budget.
type firstRoundDraft struct {
	Raw              string
	Out              *SummaryOutput
	StopReason       string
	ContentOverLimit bool
	Empty            bool
	Trim             promptTrimReport
}

// rewriteDraft is the outcome of the single rewriteOnce call.
type rewriteDraft struct {
	Raw                       string
	Out                       *SummaryOutput
	StopReason                string
	ContentOverLimit          bool
	FormatFailed              bool
	Empty                     bool
	Trim                      promptTrimReport
	TranscriptTrimmedMessages []int
	TranscriptOmittedBytes    int
	Notice                    string
}

func providerException(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%w: %w", ErrProviderException, err)
}

func isProviderException(err error) bool { return errors.Is(err, ErrProviderException) }

// firstRoundSummary runs the normal streamed summarization request and keeps the
// raw draft for rewrite/hard-truncation fallbacks.
func firstRoundSummary(
	ctx context.Context,
	stream provider.StreamFn,
	model provider.Model,
	msgs []agentcore.Message,
	reserveTokens int,
	inputBudgetTokens int,
	previousSummary string,
	prevInstructions *agentcore.UserInstructionBlock,
	cfg provider.StreamConfig,
	onProgress ProgressFunc,
) (firstRoundDraft, error) {
	base := summarizationPrompt
	if previousSummary != "" {
		base = updateSummarizationPrompt
	}
	base += PromptInstructionsAddendum

	prevSummary := previousSummary
	prevInstr := renderPreviousInstructions(prevInstructions)
	convWrapper := len("<conversation>\n") + len("\n</conversation>\n\n")
	fixedWithoutAddendum := len(SUMMARIZATION_SYSTEM_PROMPT) + len(base) + convWrapper
	if previousSummary != "" {
		fixedWithoutAddendum += len("<previous-summary>\n") + len("\n</previous-summary>\n\n")
	}
	if prevInstr != "" {
		fixedWithoutAddendum += len("<previous-user-instructions>\n") + len("\n</previous-user-instructions>\n\n")
	}
	fixed := fixedWithoutAddendum
	const minConversationChars = 256
	maxTokens := computeSummaryMaxTokens(reserveTokens, inputBudgetTokens, fixed, model.MaxOutputTokens)

	report := promptTrimReport{}
	fullParts := conversationParts(msgs)
	fullTranscript := strings.Join(fullParts, "\n\n")
	conversation := ""
	budgetChars := summaryRequestBudgetChars(inputBudgetTokens, maxTokens)
	if budgetChars >= 0 {
		remaining := budgetChars - fixed
		if remaining < 0 {
			remaining = 0
		}
		if maxPrev := remaining / 4; len(prevSummary) > maxPrev {
			old := len(prevSummary)
			prevSummary = truncateToFit(prevSummary, maxPrev)
			report.PreviousSummaryTrimmed += old - len(prevSummary)
		}
		if maxInstr := remaining / 8; len(prevInstr) > maxInstr {
			old := len(prevInstr)
			prevInstr = truncateToFit(prevInstr, maxInstr)
			report.PreviousInstructionsTrimmed += old - len(prevInstr)
		}
		convBudget := remaining - len(prevSummary) - len(prevInstr)
		if convBudget < minConversationChars {
			convBudget = 0
		}
		conversation = boundConversation(msgs, convBudget)
	} else {
		conversation = fullTranscript
	}
	if conversation == "" && len(fullParts) > 0 {
		return firstRoundDraft{}, fmt.Errorf("%w within the %d-token input budget", ErrNoRoomForConversation, inputBudgetTokens)
	}
	if len(conversation) < len(fullTranscript) {
		report.Trimmed = true
		omitted := len(fullTranscript) - len(conversation)
		if strings.Contains(conversation, truncatedWindowMarker) {
			omitted -= len(truncatedWindowMarker) + 2
		}
		if omitted < 0 {
			omitted = 0
		}
		report.OmittedBytes = omitted
		// Approximate part count deterministically from the retained tail: the
		// exact number is diagnostic only; bytes and marker are authoritative.
		report.OmittedParts = countOmittedParts(fullParts, conversation)
	}

	var b strings.Builder
	b.WriteString("<conversation>\n")
	b.WriteString(conversation)
	b.WriteString("\n</conversation>\n\n")
	if prevSummary != "" {
		b.WriteString("<previous-summary>\n")
		b.WriteString(prevSummary)
		b.WriteString("\n</previous-summary>\n\n")
	}
	if prevInstr != "" {
		b.WriteString("<previous-user-instructions>\n")
		b.WriteString(prevInstr)
		b.WriteString("\n</previous-user-instructions>\n\n")
	}
	b.WriteString(base)
	promptMsg := agentcore.UserMessage{
		RoleField: agentcore.RoleUser,
		Content:   agentcore.ContentList{agentcore.NewTextContent(b.String())},
	}
	extra := map[string]any{}
	for k, v := range cfg.Extra {
		extra[k] = v
	}
	if maxTokens > 0 {
		extra["max_tokens"] = maxTokens
	}
	cfg.Extra = extra
	llm := provider.LlmContext{
		SystemPrompt: SUMMARIZATION_SYSTEM_PROMPT,
		Messages:     agentcore.MessageList{promptMsg},
	}
	raw, stopReason, result, err := runSummaryStream(ctx, stream, model, llm, cfg, onProgress)
	if err != nil {
		return firstRoundDraft{Trim: report}, err
	}
	draft := firstRoundDraft{Raw: raw, StopReason: stopReason, Trim: report}
	if ctx.Err() != nil {
		return draft, fmt.Errorf("compaction: summarization cancelled: %w", ctx.Err())
	}
	switch stopReason {
	case agentcore.StopReasonAborted:
		return draft, providerException(fmt.Errorf("summarization aborted: %s", result.ErrorMessage))
	case agentcore.StopReasonError:
		return draft, providerException(fmt.Errorf("summarization failed: %s", result.ErrorMessage))
	case agentcore.StopReasonLength:
		draft.ContentOverLimit = true
		draft.Trim = report
		return draft, nil
	}
	if strings.TrimSpace(raw) == "" {
		draft.Empty = true
		return draft, nil
	}
	raw = stripAnalysis(raw)
	summary, instructions, found := splitUserInstructions(raw)
	if strings.TrimSpace(summary) == "" && found {
		summary = strings.TrimSpace(raw)
	}
	if strings.TrimSpace(summary) == "" {
		draft.Empty = true
		return draft, nil
	}
	out := &SummaryOutput{Summary: summary, Instructions: instructions, InstructionsFound: found}
	draft.Out = out
	if err := checkSummaryBudget(summary + "\n" + instructions); err != nil {
		draft.ContentOverLimit = true
	}
	return draft, nil
}

// countOmittedParts approximates how many transcript parts were dropped from
// the front: bounded transcript keeps the suffix, so count prefix parts not
// present as a suffix.
func countOmittedParts(parts []string, bounded string) int {
	if len(parts) == 0 || bounded == "" {
		return len(parts)
	}
	// Count how many leading parts are not included at the beginning of the
	// retained suffix. This is only diagnostics; never fail.
	n := 0
	for i := 0; i < len(parts); i++ {
		if strings.Contains(bounded, parts[i]) {
			break
		}
		n++
	}
	if n > len(parts) {
		n = len(parts)
	}
	return n
}

// runSummaryStream drives a single streamed summarization call and returns the
// raw text, stop reason and final assistant message. Provider/transport errors
// are classified; cancellation is returned as ctx.Err-wrapped and handled by
// callers before provider classification.
func runSummaryStream(
	ctx context.Context,
	stream provider.StreamFn,
	model provider.Model,
	llm provider.LlmContext,
	cfg provider.StreamConfig,
	onProgress ProgressFunc,
) (string, string, agentcore.AssistantMessage, error) {
	s, err := stream(ctx, model.ID, llm, cfg)
	if err != nil {
		if ctx.Err() != nil {
			return "", "", agentcore.AssistantMessage{}, fmt.Errorf("compaction: summary stream cancelled: %w", ctx.Err())
		}
		return "", "", agentcore.AssistantMessage{}, providerException(fmt.Errorf("build summary stream: %w", err))
	}
	var (
		last         SummaryProgress
		haveLast     bool
		lastEmitSize int
		emitted      int
		pendingFinal bool
	)
	for ev := range s.Events() {
		if onProgress == nil {
			continue
		}
		var partial agentcore.AssistantMessage
		switch e := ev.(type) {
		case provider.StreamThinkingEvent:
			partial = e.Partial
		case provider.StreamTextEvent:
			partial = e.Partial
		case provider.StreamStartEvent:
			partial = e.Partial
		case provider.StreamToolCallEvent:
			partial = e.Partial
		default:
			continue
		}
		snap := summarizeProgress(partial.Content)
		if snap.Thinking == "" && snap.Text == "" && len(snap.Content) == 0 {
			continue
		}
		if haveLast && snap.Thinking == last.Thinking && snap.Text == last.Text && contentListEqual(snap.Content, last.Content) {
			continue
		}
		last = snap
		haveLast = true
		size := progressSize(snap)
		if progressThrottled(emitted, lastEmitSize, size) {
			pendingFinal = true
			continue
		}
		lastEmitSize = size
		emitted++
		pendingFinal = false
		onProgress(SummaryProgress{Thinking: snap.Thinking, Text: snap.Text, Content: cloneProgressContent(snap.Content)})
	}
	if onProgress != nil && pendingFinal && haveLast {
		onProgress(SummaryProgress{Thinking: last.Thinking, Text: last.Text, Content: cloneProgressContent(last.Content)})
	}
	final, resErr := s.Result(ctx)
	if resErr != nil {
		if ctx.Err() != nil {
			return "", "", final, fmt.Errorf("compaction: summary stream cancelled: %w", ctx.Err())
		}
		return "", "", final, providerException(fmt.Errorf("summary stream: %w", resErr))
	}
	return textOf(final.Content), final.StopReason, final, nil
}

// rewriteSystemPrompt builds the fixed rewrite system prompt: standard summary
// template + addendum (first-round rules) plus rewrite-specific instructions.
func rewriteSystemPrompt() string {
	return SUMMARIZATION_SYSTEM_PROMPT + "\n\nREWRITE PASS: You are given a conversation transcript (and optional previous checkpoint sections) followed by the first-round summary in <first_summary> tags. Rewrite that result into a shorter, accurate structured checkpoint using the exact format below and every rule below. Do not invent facts. Preserve user constraints, goals, decisions, failures, next steps and critical context. The first-round summary is the LAST input and may be truncated or empty; use the transcript to verify and correct it. Output ONLY the rewritten checkpoint.\n\n" + summarizationPrompt + PromptInstructionsAddendum
}

// rewriteOnce performs the single rewrite call. It returns a draft even when
// format/budget validation fails so the caller can hard-truncate its partial.
// Provider errors and cancellation are returned as errors.
func rewriteOnce(
	ctx context.Context,
	stream provider.StreamFn,
	model provider.Model,
	msgs []agentcore.Message,
	reserveTokens int,
	inputBudgetTokens int,
	previousSummary string,
	prevInstructions *agentcore.UserInstructionBlock,
	firstRaw string,
	cfg provider.StreamConfig,
) (rewriteDraft, error) {
	systemPrompt := rewriteSystemPrompt()
	prevSummary := previousSummary
	prevInstr := renderPreviousInstructions(prevInstructions)
	prevWrapper := len("<previous-summary>\n") + len("\n</previous-summary>\n\n")
	prevInstrWrapper := len("<previous-user-instructions>\n") + len("\n</previous-user-instructions>\n\n")
	firstWrapper := len("<first_summary>\n") + len("\n</first_summary>\n\n")
	transcriptWrapper := len("<transcript>\n") + len("\n</transcript>\n\n")

	fixedBase := len(systemPrompt) + transcriptWrapper + firstWrapper
	if previousSummary != "" {
		fixedBase += prevWrapper
	}
	if prevInstr != "" {
		fixedBase += prevInstrWrapper
	}
	// Compute rewrite output allowance with the same function, narrowed to the
	// soft target. Zero model cap is treated as unknown.
	capTokens := computeSummaryMaxTokens(reserveTokens, inputBudgetTokens, fixedBase, model.MaxOutputTokens)
	if capTokens > maxSummaryOutputTokens {
		capTokens = maxSummaryOutputTokens
	}
	if model.MaxOutputTokens > 0 && capTokens > model.MaxOutputTokens {
		capTokens = model.MaxOutputTokens
	}
	budgetChars := summaryRequestBudgetChars(inputBudgetTokens, capTokens)
	report := promptTrimReport{}
	if budgetChars >= 0 {
		remaining := budgetChars - fixedBase
		if remaining < 0 {
			remaining = 0
		}
		// Previous sections share the same 1/4 and 1/8 caps as the first round.
		if previousSummary != "" {
			if maxPrev := remaining / 4; len(prevSummary) > maxPrev {
				old := len(prevSummary)
				prevSummary = clipUTF8(prevSummary, maxPrev)
				report.PreviousSummaryTrimmed += old - len(prevSummary)
			}
		}
		if prevInstr != "" {
			if maxInstr := remaining / 8; len(prevInstr) > maxInstr {
				old := len(prevInstr)
				prevInstr = clipUTF8(prevInstr, maxInstr)
				report.PreviousInstructionsTrimmed += old - len(prevInstr)
			}
		}
	}

	// Build transcript after optional previous sections and first summary are
	// accounted for. The first summary is mandatory and never truncated; real
	// user inputs are never removed.
	// fixedBase already includes the section wrappers; only content lengths are
	// added here so wrappers are not counted twice.
	otherLen := len(prevSummary) + len(prevInstr) + len(firstRaw)
	transcriptBudget := -1
	if budgetChars >= 0 {
		transcriptBudget = budgetChars - fixedBase - otherLen
		// Reserve room for the trim marker when any trimming is required.
		if transcriptBudget < 256 {
			return rewriteDraft{}, fmt.Errorf("%w: rewrite prompt has no room for transcript", ErrNoRoomForConversation)
		}
	}
	transcript, trimmedIndices, omittedBytes := buildRewriteTranscript(msgs, transcriptBudget)
	if transcript == "" {
		return rewriteDraft{}, fmt.Errorf("%w: rewrite transcript empty", ErrNoRoomForConversation)
	}
	if len(trimmedIndices) > 0 {
		report.Trimmed = true
		report.OmittedParts = len(trimmedIndices)
		report.OmittedBytes = omittedBytes
	}
	// Recheck the budget with the marker added by trimming.
	marker := ""
	if len(trimmedIndices) > 0 {
		marker = fmt.Sprintf(transcriptTrimmedMarkerFormat, indicesString(trimmedIndices), omittedBytes)
	}
	if budgetChars >= 0 {
		total := fixedBase + otherLen + len(transcript) + len(marker)
		if total > budgetChars {
			return rewriteDraft{}, fmt.Errorf("%w: rewrite prompt exceeds input budget", ErrNoRoomForConversation)
		}
	}

	var b strings.Builder
	if previousSummary != "" {
		b.WriteString("<previous-summary>\n")
		b.WriteString(prevSummary)
		b.WriteString("\n</previous-summary>\n\n")
	}
	if prevInstr != "" {
		b.WriteString("<previous-user-instructions>\n")
		b.WriteString(prevInstr)
		b.WriteString("\n</previous-user-instructions>\n\n")
	}
	b.WriteString("<transcript>\n")
	if marker != "" {
		b.WriteString(marker)
		b.WriteString("\n\n")
	}
	b.WriteString(transcript)
	b.WriteString("\n</transcript>\n\n")
	b.WriteString("<first_summary>\n")
	b.WriteString(firstRaw)
	b.WriteString("\n</first_summary>")
	promptMsg := agentcore.UserMessage{
		RoleField: agentcore.RoleUser,
		Content:   agentcore.ContentList{agentcore.NewTextContent(b.String())},
	}
	extra := map[string]any{}
	for k, v := range cfg.Extra {
		extra[k] = v
	}
	if capTokens > 0 {
		extra["max_tokens"] = capTokens
	}
	cfg.Extra = extra
	llm := provider.LlmContext{SystemPrompt: systemPrompt, Messages: agentcore.MessageList{promptMsg}}
	raw, stopReason, result, err := runSummaryStream(ctx, stream, model, llm, cfg, nil)
	if err != nil {
		return rewriteDraft{Trim: report, TranscriptTrimmedMessages: trimmedIndices, TranscriptOmittedBytes: omittedBytes}, err
	}
	draft := rewriteDraft{
		Raw: raw, StopReason: stopReason, Trim: report,
		TranscriptTrimmedMessages: trimmedIndices, TranscriptOmittedBytes: omittedBytes,
	}
	if ctx.Err() != nil {
		return draft, fmt.Errorf("compaction: rewrite cancelled: %w", ctx.Err())
	}
	switch stopReason {
	case agentcore.StopReasonAborted:
		return draft, providerException(fmt.Errorf("rewrite aborted: %s", result.ErrorMessage))
	case agentcore.StopReasonError:
		return draft, providerException(fmt.Errorf("rewrite failed: %s", result.ErrorMessage))
	case agentcore.StopReasonLength:
		draft.ContentOverLimit = true
		return draft, nil
	}
	if strings.TrimSpace(raw) == "" {
		draft.Empty = true
		return draft, nil
	}
	out, ok := validateRewriteOutput(raw)
	if !ok {
		draft.FormatFailed = true
		return draft, nil
	}
	draft.Out = out
	if err := checkSummaryBudget(out.Summary + "\n" + out.Instructions); err != nil {
		draft.ContentOverLimit = true
	}
	return draft, nil
}

// validateRewriteOutput enforces the rewrite format gate from §5.3.
func validateRewriteOutput(raw string) (*SummaryOutput, bool) {
	// Reject unclosed <analysis>.
	if open := asciiIndexFold(raw, analysisOpen); open >= 0 {
		rest := raw[open+len(analysisOpen):]
		closeRel := asciiIndexFold(rest, analysisClose)
		if closeRel < 0 {
			return nil, false
		}
		after := strings.TrimSpace(rest[closeRel+len(analysisClose):])
		if after == "" {
			// Nothing usable follows analysis; normal stripAnalysis keeps raw,
			// but rewrite requires a summary body.
			return nil, false
		}
		raw = after
	}
	// Validate user-instructions blocks: at most one, closed, and last.
	firstOpen := strings.Index(raw, instructionsOpen)
	if firstOpen >= 0 {
		rest := raw[firstOpen+len(instructionsOpen):]
		closeIdx := strings.Index(rest, instructionsClose)
		if closeIdx < 0 {
			return nil, false
		}
		after := rest[closeIdx+len(instructionsClose):]
		if strings.TrimSpace(after) != "" {
			return nil, false
		}
		if strings.Contains(after, instructionsOpen) || strings.Contains(rest[:closeIdx], instructionsOpen) {
			return nil, false
		}
	}
	summary, instructions, found := splitUserInstructions(strings.TrimSpace(raw))
	summary = strings.TrimSpace(summary)
	if summary == "" {
		return nil, false
	}
	if !hasFormatHeading(summary) {
		return nil, false
	}
	return &SummaryOutput{Summary: summary, Instructions: instructions, InstructionsFound: found}, true
}

func hasFormatHeading(text string) bool {
	for _, h := range formatHeadings {
		if strings.Contains("\n"+text, "\n"+h+"\n") || strings.HasSuffix(text, h) {
			return true
		}
	}
	return false
}

// transcriptGroup is an atomic message group used by rewrite transcript trimming.
type transcriptGroup struct {
	indices []int
	nonUser bool
	text    string
}

// buildRewriteTranscript serializes the full window and, while it exceeds
// budgetChars, removes the oldest non-user groups. Real user messages are
// never removed. It returns the serialized transcript, removed indices and
// omitted byte count.
func buildRewriteTranscript(msgs []agentcore.Message, budgetChars int) (string, []int, int) {
	groups := buildTranscriptGroups(msgs)
	full := joinGroupTexts(groups)
	if budgetChars < 0 || len(full) <= budgetChars {
		return full, nil, 0
	}
	removed := map[int]bool{}
	omittedBytes := 0
	for _, g := range groups {
		if !g.nonUser {
			continue
		}
		removed[g.indices[0]] = true
		omittedBytes += len(g.text) + 2
		trimmed := filterGroups(groups, removed)
		current := joinGroupTexts(trimmed)
		// Reserve room for a marker; the exact marker is rebuilt by the caller.
		markerReserve := 256
		if len(current)+markerReserve <= budgetChars {
			var idxs []int
			for _, rm := range groups {
				if removed[rm.indices[0]] {
					idxs = append(idxs, rm.indices...)
				}
			}
			sort.Ints(idxs)
			return current, idxs, omittedBytes
		}
	}
	var idxs []int
	for _, rm := range groups {
		if removed[rm.indices[0]] {
			idxs = append(idxs, rm.indices...)
		}
	}
	sort.Ints(idxs)
	return joinGroupTexts(filterGroups(groups, removed)), idxs, omittedBytes
}

func filterGroups(groups []transcriptGroup, removed map[int]bool) []transcriptGroup {
	out := make([]transcriptGroup, 0, len(groups))
	for _, g := range groups {
		if removed[g.indices[0]] {
			continue
		}
		out = append(out, g)
	}
	return out
}

func joinGroupTexts(groups []transcriptGroup) string {
	parts := make([]string, 0, len(groups))
	for _, g := range groups {
		if strings.TrimSpace(g.text) == "" {
			continue
		}
		parts = append(parts, g.text)
	}
	return strings.Join(parts, "\n\n")
}

func buildTranscriptGroups(msgs []agentcore.Message) []transcriptGroup {
	// Map tool results to a preceding assistant call group when possible.
	resultOwner := map[string]int{}
	for i, m := range msgs {
		if a, ok := m.(agentcore.AssistantMessage); ok {
			for _, call := range a.ToolCalls() {
				if call.ID != "" {
					resultOwner[call.ID] = i
				}
			}
		}
	}
	used := map[int]bool{}
	var groups []transcriptGroup
	for i, m := range msgs {
		if used[i] {
			continue
		}
		if u, ok := m.(agentcore.UserMessage); ok {
			nonUser := u.IsSynthetic()
			used[i] = true
			groups = append(groups, transcriptGroup{
				indices: []int{i}, nonUser: nonUser,
				text: serializeFullMessage(m),
			})
			continue
		}
		if a, ok := m.(agentcore.AssistantMessage); ok && len(a.ToolCalls()) > 0 {
			idx := []int{i}
			texts := []string{serializeFullMessage(m)}
			used[i] = true
			for j := i + 1; j < len(msgs); j++ {
				tr, ok := msgs[j].(agentcore.ToolResultMessage)
				if !ok || used[j] {
					continue
				}
				if owner, ok := resultOwner[tr.ToolCallID]; ok && owner == i {
					idx = append(idx, j)
					texts = append(texts, serializeFullMessage(tr))
					used[j] = true
				}
			}
			groups = append(groups, transcriptGroup{
				indices: idx, nonUser: true,
				text: strings.Join(texts, "\n\n"),
			})
			continue
		}
		used[i] = true
		groups = append(groups, transcriptGroup{
			indices: []int{i}, nonUser: true,
			text: serializeFullMessage(m),
		})
	}
	return groups
}

// serializeFullMessage renders one message in the transcript format without
// per-part thinking/tool caps; only whole-message trimming is allowed in rewrite.
func serializeFullMessage(msg agentcore.Message) string {
	switch m := msg.(type) {
	case agentcore.UserMessage:
		if s := summaryContentText(m.Content); s != "" {
			return "[User]: " + s
		}
	case agentcore.AssistantMessage:
		var parts []string
		var texts, thinkings, calls []string
		for _, block := range m.Content {
			switch c := block.(type) {
			case agentcore.TextContent:
				texts = append(texts, c.Text)
			case agentcore.ThinkingContent:
				thinkings = append(thinkings, c.Thinking)
			case agentcore.ToolCallContent:
				calls = append(calls, formatToolCall(c))
			}
		}
		if len(thinkings) > 0 && strings.TrimSpace(strings.Join(thinkings, "\n")) != "" {
			parts = append(parts, "[Assistant thinking]: "+strings.Join(thinkings, "\n"))
		}
		if len(texts) > 0 {
			parts = append(parts, "[Assistant]: "+strings.Join(texts, "\n"))
		}
		if len(calls) > 0 {
			parts = append(parts, "[Assistant tool calls]: "+strings.Join(calls, "; "))
		}
		return strings.Join(parts, "\n\n")
	case agentcore.ToolResultMessage:
		if s := summaryContentText(m.Content); s != "" {
			return "[Tool result]: " + s
		}
	case agentcore.CompactionMessage:
		return "[Compaction checkpoint]: " + m.Text()
	}
	return ""
}

func indicesString(idxs []int) string {
	if len(idxs) == 0 {
		return "-"
	}
	parts := make([]string, len(idxs))
	for i, n := range idxs {
		parts[i] = fmt.Sprintf("%d", n)
	}
	return strings.Join(parts, ",")
}

// clipUTF8 returns at most maxBytes bytes of text, on a rune boundary, appending
// an explicit truncation marker when clipped.
func clipUTF8(text string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(text) <= maxBytes {
		return text
	}
	const marker = "…[truncated]"
	if maxBytes <= len(marker) {
		return runeSafePrefix(text, maxBytes)
	}
	return runeSafePrefix(text, maxBytes-len(marker)) + marker
}

// strictNormalizeForDegradedCandidate applies the stricter normalization used
// only for hard-truncation/minimal-checkpoint candidates (not normal installs).
func strictNormalizeForDegradedCandidate(raw string) (summary, instructions string, found bool) {
	raw = strings.TrimSpace(raw)
	if open := asciiIndexFold(raw, analysisOpen); open >= 0 {
		rest := raw[open+len(analysisOpen):]
		if closeRel := asciiIndexFold(rest, analysisClose); closeRel < 0 {
			return "", "", false
		} else {
			after := strings.TrimSpace(rest[closeRel+len(analysisClose):])
			if after == "" {
				return "", "", false
			}
			raw = after
		}
	}
	if open := strings.Index(raw, instructionsOpen); open >= 0 {
		rest := raw[open+len(instructionsOpen):]
		if closeIdx := strings.Index(rest, instructionsClose); closeIdx < 0 {
			raw = strings.TrimSpace(raw[:open])
		} else {
			instructions = strings.TrimSpace(rest[:closeIdx])
			found = true
			raw = strings.TrimSpace(raw[:open] + "\n" + rest[closeIdx+len(instructionsClose):])
		}
	}
	return strings.TrimSpace(raw), instructions, found
}

// hardTruncateCheckpoint deterministically shrinks a checkpoint to fit limit
// bytes (and checkSummaryBudget). It preserves section priority and appends an
// explicit marker. It never returns an over-budget summary if limit is feasible;
// callers shrink further or fall back to minimalCheckpoint when not.
func hardTruncateCheckpoint(summary, fileOps string, instructions *agentcore.UserInstructionBlock, limit int, start, cut int, markerReason string) (string, *agentcore.UserInstructionBlock, int, bool) {
	if limit <= 0 {
		limit = hardSummaryOutputTokens * charsPerToken
	}
	if limit > maxSummaryBytes {
		limit = maxSummaryBytes
	}
	summary = strings.TrimSpace(summary)
	omitted := 0
	build := func(s string) string {
		body := s + fileOps
		if body != "" {
			body += "\n\n"
		}
		if omitted > 0 || markerReason != "" || strings.Contains(s, minimalMarker) {
			marker := fmt.Sprintf(summaryHardTruncatedMarkerFormat, omitted, start, cut)
			if markerReason != "" {
				marker = markerReason
			}
			body += marker
		}
		return body
	}
	check := func(s string) (string, bool) {
		body := build(s)
		if err := checkSummaryBudget(agentcore.CompactionMessage{Summary: body, UserInstructions: instructions}.Text()); err != nil {
			return body, false
		}
		if len(agentcore.CompactionMessage{Summary: body, UserInstructions: instructions}.Text()) > limit {
			return body, false
		}
		return body, true
	}
	if body, ok := check(summary); ok {
		return body, instructions, 0, strings.TrimSpace(summary) != ""
	}
	keepMarker := fmt.Sprintf(summaryHardTruncatedMarkerFormat, 0, start, cut)
	if markerReason != "" {
		keepMarker = markerReason
	}
	overhead := len(fileOps) + len(keepMarker) + 2
	if instructions != nil {
		overhead += len(instructions.Render()) + 2
	}
	budget := limit - overhead
	// Preserve some summary content before sacrificing the instructions digest or
	// file-list metadata: shrink those first when they crowd out the summary.
	if budget < 128 && strings.TrimSpace(summary) != "" {
		if instructions != nil {
			instructions = shrinkInstructions(instructions, limit/8)
			overhead = len(fileOps) + len(keepMarker) + 2
			if instructions != nil {
				overhead += len(instructions.Render()) + 2
			}
			budget = limit - overhead
		}
		if budget < 64 && fileOps != "" {
			fileOps = clipUTF8(fileOps, limit/6)
			overhead = len(fileOps) + len(keepMarker) + 2
			if instructions != nil {
				overhead += len(instructions.Render()) + 2
			}
			budget = limit - overhead
		}
	}
	if budget < 0 {
		budget = 0
	}
	ordered := orderSummarySections(summary, budget)
	if ordered == "" && strings.TrimSpace(summary) != "" && budget > 0 {
		ordered = clipUTF8(summary, budget)
	}
	omitted = len(summary) - len(ordered)
	if omitted < 0 {
		omitted = 0
	}
	body, ok := check(ordered)
	if ok {
		return body, instructions, omitted, strings.TrimSpace(ordered) != ""
	}
	compactInstr := shrinkInstructions(instructions, limit/4)
	instructions = compactInstr
	body, ok = check(ordered)
	if ok {
		return body, instructions, omitted, strings.TrimSpace(ordered) != ""
	}
	// Do not accept a marker-only installed checkpoint for a non-empty candidate.
	// Callers can continue shrinking and eventually install the minimal checkpoint.
	body, ok = check("")
	if ok {
		return body, instructions, omitted, false
	}
	fileOps = clipUTF8(fileOps, limit/6)
	if instructions != nil {
		instructions = &agentcore.UserInstructionBlock{Summary: clipUTF8(instructions.Summary, limit/10), Verbatim: nil}
		if instructions.IsEmpty() {
			instructions = nil
		}
	}
	body, _ = check("")
	return body, instructions, len(summary), false
}

func shrinkInstructions(instr *agentcore.UserInstructionBlock, maxBytes int) *agentcore.UserInstructionBlock {
	if instr == nil || maxBytes <= 0 {
		return instr
	}
	// Keep verbatim intact when possible; shrink only the digest.
	if instr.Summary != "" {
		cp := *instr
		cp.Summary = clipUTF8(cp.Summary, maxBytes)
		return &cp
	}
	return instr
}

func orderSummarySections(summary string, budget int) string {
	if len(summary) <= budget {
		return summary
	}
	if budget <= 0 {
		return ""
	}
	// Split into preamble + "## " sections.
	lines := strings.Split(summary, "\n")
	var preamble []string
	var sections []struct{ heading, body string }
	var cur *struct{ heading, body string }
	flush := func() {
		if cur != nil {
			sections = append(sections, *cur)
			cur = nil
		}
	}
	for _, line := range lines {
		if strings.HasPrefix(line, "## ") {
			flush()
			cur = &struct{ heading, body string }{heading: line}
			continue
		}
		if cur == nil {
			preamble = append(preamble, line)
		} else {
			if cur.body != "" {
				cur.body += "\n"
			}
			cur.body += line
		}
	}
	flush()
	priority := []string{
		"## Goal", "## Constraints & Preferences", "## Progress", "## Next Steps", "## Critical Context",
		"## Key Decisions", "## Files & Code Map", "## Errors & Failed Attempts",
	}
	rank := func(h string) int {
		for i, p := range priority {
			if h == p {
				return i
			}
		}
		return len(priority)
	}
	sort.SliceStable(sections, func(i, j int) bool { return rank(sections[i].heading) < rank(sections[j].heading) })
	var b strings.Builder
	add := func(s string) bool {
		if s == "" {
			return true
		}
		need := len(s)
		if b.Len() > 0 {
			need += 2
		}
		if b.Len()+need > budget {
			return false
		}
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString(s)
		return true
	}
	// Preamble is lower value; skip if it does not fit.
	for _, s := range sections {
		full := s.heading
		if strings.TrimSpace(s.body) != "" {
			full += "\n" + strings.TrimSpace(s.body)
		}
		if add(full) {
			continue
		}
		// Try to keep heading plus clipped body in remaining space.
		rem := budget - b.Len() - 2
		if rem > len(s.heading)+8 {
			room := rem - len(s.heading) - 1
			part := s.heading + "\n" + clipUTF8(strings.TrimSpace(s.body), room)
			add(part)
		}
		break
	}
	if b.Len() == 0 && len(preamble) > 0 {
		return clipUTF8(strings.Join(preamble, "\n"), budget)
	}
	return b.String()
}

// minimalCheckpoint builds a deterministic fallback summary from the latest
// real user request and the available instructions.
func minimalCheckpoint(msgs []agentcore.Message, start, cut int, prev *agentcore.UserInstructionBlock) string {
	latest := ""
	for i := len(msgs) - 1; i >= 0; i-- {
		if u, ok := msgs[i].(agentcore.UserMessage); ok && !u.IsSynthetic() {
			latest = summaryContentText(u.Content)
			if strings.TrimSpace(latest) != "" {
				break
			}
		}
	}
	var b strings.Builder
	b.WriteString("## Goal\n")
	if strings.TrimSpace(latest) != "" {
		b.WriteString(clipUTF8(strings.TrimSpace(latest), 2000))
	} else {
		b.WriteString("(latest user request unavailable in the summarized window)")
	}
	b.WriteString("\n\n## Constraints & Preferences\n")
	if prev != nil && strings.TrimSpace(prev.Summary) != "" {
		b.WriteString(clipUTF8(strings.TrimSpace(prev.Summary), 2000))
	} else {
		b.WriteString("(none)")
	}
	b.WriteString("\n\n## Progress\n### Blocked\n- Summary generation unavailable or empty; installed minimal checkpoint.\n")
	b.WriteString("\n## Next Steps\n1. Continue from the retained conversation tail; recover details from the full session JSONL if needed.\n")
	b.WriteString("\n" + minimalMarker)
	return b.String()
}

// appendMarker appends a marker to summary and reports the omitted byte count.
func appendMarker(summary, marker string) string {
	if marker == "" {
		return summary
	}
	if strings.Contains(summary, marker) {
		return summary
	}
	if strings.TrimSpace(summary) == "" {
		return marker
	}
	return strings.TrimRight(summary, "\n") + "\n\n" + marker
}

func utf8Len(s string) int { return utf8.RuneCountInString(s) }
