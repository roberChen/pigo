// This file (US-003) ties the compaction pieces together: given a message list
// and settings, it finds the cut point, extracts file operations from the
// summarized range, generates the structured summary, and returns a
// CompactionResult ready to be persisted as a session compaction entry and used
// to rebuild the agent context. Mirrors pi's prepareCompaction + compact.
package compaction

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/provider"
)

// CompactionDetails records the files touched in the compacted history, stored
// alongside a compaction entry so a later iterative compaction can seed its
// file lists. Mirrors pi's CompactionDetails.
type CompactionDetails struct {
	// ReadFiles are files read but not modified in the compacted range.
	ReadFiles []string `json:"readFiles"`
	// ModifiedFiles are files written or edited in the compacted range.
	ModifiedFiles []string `json:"modifiedFiles"`
	// Degradation records an explicit lossy fallback for this checkpoint.
	Degradation *CompactionDegradation `json:"degradation,omitempty"`
}

// CompactionDegradation is the machine-readable record of summary over-limit
// fallback, rewrite trimming and hard truncation (tasks/spec-compaction-overlimit.md).
type CompactionDegradation struct {
	Kinds                                      []string `json:"kinds,omitempty"`
	RewriteUsed                                bool     `json:"rewriteUsed,omitempty"`
	HardTruncated                              bool     `json:"hardTruncated,omitempty"`
	MinimalCheckpoint                          bool     `json:"minimalCheckpoint,omitempty"`
	OmittedBytes                               int      `json:"omittedBytes,omitempty"`
	TranscriptTrimmedMessages                  []int    `json:"transcriptTrimmedMessages,omitempty"`
	TranscriptOmittedBytes                     int      `json:"transcriptOmittedBytes,omitempty"`
	FirstRoundTrimmed                          bool     `json:"firstRoundTrimmed,omitempty"`
	FirstRoundOmittedParts                     int      `json:"firstRoundOmittedParts,omitempty"`
	FirstRoundOmittedBytes                     int      `json:"firstRoundOmittedBytes,omitempty"`
	FirstRoundPreviousSummaryTrimmedBytes      int      `json:"firstRoundPreviousSummaryTrimmedBytes,omitempty"`
	FirstRoundPreviousInstructionsTrimmedBytes int      `json:"firstRoundPreviousInstructionsTrimmedBytes,omitempty"`
	PreviousSummaryTrimmedBytes                int      `json:"previousSummaryTrimmedBytes,omitempty"`
	PreviousInstructionsTrimmedBytes           int      `json:"previousInstructionsTrimmedBytes,omitempty"`
	VerbatimItemsDropped                       bool     `json:"verbatimItemsDropped,omitempty"`
	FirstSummaryStopReason                     string   `json:"firstSummaryStopReason,omitempty"`
	Notice                                     string   `json:"notice,omitempty"`
}

// CompactionResult is the outcome of a compaction: the summary text (with file
// metadata appended), the index where retained history begins, the estimated
// tokens before compaction, and the extracted file details. Mirrors pi's
// CompactionResult, adapted to pigo's flat message list (index vs entry id).
type CompactionResult struct {
	// Summary is the structured summary that replaces the compacted history.
	Summary string
	// UserInstructions is the user-instruction section of the checkpoint: the
	// rolling digest (consolidated by the summarization call, or carried over
	// from the previous checkpoint when the model omitted the block) plus the
	// verbatim requests extracted from the compacted window. Nil when the window
	// contained no user instructions and there was no prior digest.
	UserInstructions *agentcore.UserInstructionBlock
	// FirstKeptIndex is the index of the first retained message.
	FirstKeptIndex int
	// TokensBefore is the estimated context tokens before compaction.
	TokensBefore int
	// Details holds the file operations extracted from the compacted range.
	Details CompactionDetails
	// CarryForward is the durable task anchor inserted after the checkpoint when
	// the retained tail contains no anchorable user message. It is a deep copy of
	// the newest real request in the summarized window (or a legacy fallback
	// derived from the prior verbatim ledger), marked with the carry-forward
	// origin so it is not treated as a fresh human prompt.
	CarryForward *agentcore.UserMessage
}

// Compact prepares and generates a compaction over msgs. It cuts at
// FindCutPoint(msgs, settings.KeepRecentTokens), summarizes messages in
// [prevCompactionIndex+1, firstKeptIndex) (seeding file ops from a prior
// compaction's details when provided), and appends <read-files>/<modified-files>
// metadata to the summary. previousSummary, when non-empty, switches to the
// iterative update template.
//
// prevCompactionIndex is the index of the last already-applied compaction point
// (-1 when none); summarization starts just after it so each compaction only
// covers the newly accumulated history. prevDetails carries that compaction's
// file lists so long-lived reads/edits survive across successive compactions.
// prevInstructions is that compaction's user-instruction section: its digest is
// fed back into the summarization prompt so the ledger accumulates, and the
// verbatim half is replaced (not appended to) with this window's requests.
//
// It returns (nil, nil) when there is nothing to compact (no valid cut point or
// an empty summarization range).
func Compact(
	ctx context.Context,
	stream provider.StreamFn,
	model provider.Model,
	msgs []agentcore.Message,
	settings CompactionSettings,
	prevCompactionIndex int,
	prevDetails *CompactionDetails,
	previousSummary string,
	prevInstructions *agentcore.UserInstructionBlock,
	cfg provider.StreamConfig,
) (*CompactionResult, error) {
	return CompactWithProgress(ctx, stream, model, msgs, settings, prevCompactionIndex, prevDetails, previousSummary, prevInstructions, cfg, nil)
}

// CompactWithProgress is Compact plus live progress: onProgress (when non-nil)
// receives the summarization stream's cumulative snapshots while the summary is
// generated (see GenerateSummaryOutputWithProgress). It is the entry point the
// loop and the manual /compact path use to stream a summary's thinking and
// content blocks to a front-end; Compact delegates with a nil callback so its
// signature stays unchanged.
func CompactWithProgress(
	ctx context.Context,
	stream provider.StreamFn,
	model provider.Model,
	msgs []agentcore.Message,
	settings CompactionSettings,
	prevCompactionIndex int,
	prevDetails *CompactionDetails,
	previousSummary string,
	prevInstructions *agentcore.UserInstructionBlock,
	cfg provider.StreamConfig,
	onProgress ProgressFunc,
	budgetOpt ...ResolvedBudget,
) (*CompactionResult, error) {
	replaysThinking := settings.ReplaysThinking()
	cut := FindCutPointForWire(msgs, settings.KeepRecentTokens, replaysThinking)

	start := prevCompactionIndex + 1
	if start < 0 {
		start = 0
	}
	if start >= cut.FirstKeptIndex {
		return nil, nil
	}
	if moved, ok := adjustCutForAnchor(msgs, start, cut, settings.KeepRecentTokens, replaysThinking); ok {
		cut = moved
	}
	if start >= cut.FirstKeptIndex {
		return nil, nil
	}
	toSummarize := msgs[start:cut.FirstKeptIndex]

	ops := NewFileOps()
	if prevDetails != nil {
		for _, f := range prevDetails.ReadFiles {
			ops.Read[f] = struct{}{}
		}
		for _, f := range prevDetails.ModifiedFiles {
			ops.Edited[f] = struct{}{}
		}
	}
	for _, m := range toSummarize {
		extractFileOpsFromMessage(m, ops)
	}
	readFiles, modifiedFiles := computeFileLists(ops)
	fileOps := formatFileOperations(readFiles, modifiedFiles)
	tokensBefore := EstimateContextTokensForWire(msgs, replaysThinking).Tokens
	carry := selectCarryForward(msgs, start, cut.FirstKeptIndex, prevInstructions)
	var fitBudget ResolvedBudget
	if len(budgetOpt) > 0 {
		fitBudget = budgetOpt[0]
	}

	assemble := func(summary string, out *SummaryOutput, degradation *CompactionDegradation) (*CompactionResult, error) {
		var instr *agentcore.UserInstructionBlock
		dropped := false
		if out != nil {
			instr, dropped = buildUserInstructionsReport(out, prevInstructions, toSummarize)
		} else if degradation != nil && degradation.MinimalCheckpoint {
			instr, dropped = buildUserInstructionsReport(&SummaryOutput{}, prevInstructions, toSummarize)
		}
		body := summary + fileOps
		if degradation != nil {
			if dropped {
				degradation.VerbatimItemsDropped = true
			}
			if degradation.Notice == "" && degradationHasContent(degradation) {
				degradation.Notice = degradationNotice(degradation, start, cut.FirstKeptIndex)
			}
			body = applyDegradationMarker(body, degradation, start, cut.FirstKeptIndex)
		}
		if err := checkSummaryBudget(agentcore.CompactionMessage{Summary: body, UserInstructions: instr}.Text()); err != nil {
			return nil, err
		}
		return &CompactionResult{
			Summary:          body,
			UserInstructions: instr,
			FirstKeptIndex:   cut.FirstKeptIndex,
			TokensBefore:     tokensBefore,
			Details:          CompactionDetails{ReadFiles: readFiles, ModifiedFiles: modifiedFiles, Degradation: degradation},
			CarryForward:     carry,
		}, nil
	}
	fitShrink := func(res *CompactionResult) (*CompactionResult, error) {
		if !budgetEnabled(fitBudget) {
			return res, nil
		}
		if err := CheckPostCompactionFit(fitBudget, res.RebuildContext(msgs, 0), replaysThinking); err == nil {
			return res, nil
		}
		baseSummary := strings.TrimSuffix(stripDegradationMarkers(res.Summary), fileOps)
		limits := []int{hardSummaryOutputTokens * charsPerToken, 32 * 1024, 16 * 1024, 8 * 1024, 4096, 2048, 1024, 0}
		for _, lim := range limits {
			base := baseSummary
			if lim == 0 {
				base = minimalCheckpoint(msgs, start, cut.FirstKeptIndex, prevInstructions)
			}
			body, instr, omitted, kept := hardTruncateCheckpoint(base, fileOps, res.UserInstructions, lim, start, cut.FirstKeptIndex, "")
			if !kept && lim > 0 {
				continue
			}
			if res.Details.Degradation == nil {
				res.Details.Degradation = &CompactionDegradation{Kinds: []string{"hard_truncated"}, HardTruncated: true}
			}
			if omitted > 0 || lim == 0 {
				if !containsString(res.Details.Degradation.Kinds, "hard_truncated") {
					res.Details.Degradation.Kinds = append(res.Details.Degradation.Kinds, "hard_truncated")
				}
				res.Details.Degradation.HardTruncated = true
				if lim == 0 && !containsString(res.Details.Degradation.Kinds, "minimal_checkpoint") {
					res.Details.Degradation.Kinds = append(res.Details.Degradation.Kinds, "minimal_checkpoint")
					res.Details.Degradation.MinimalCheckpoint = true
				}
				res.Details.Degradation.OmittedBytes += omitted
			}
			res.Summary = body
			res.UserInstructions = instr
			if res.Details.Degradation != nil && degradationHasContent(res.Details.Degradation) {
				res.Details.Degradation.Notice = degradationNotice(res.Details.Degradation, start, cut.FirstKeptIndex)
			}
			if err := CheckPostCompactionFit(fitBudget, res.RebuildContext(msgs, 0), replaysThinking); err == nil {
				return res, nil
			}
		}
		return nil, fmt.Errorf("%w: minimal checkpoint + retained tail still exceeds fit budget", ErrCompactedContextStillTooLarge)
	}

	first, firstErr := firstRoundSummary(ctx, stream, model, toSummarize, settings.ReserveTokens,
		InputBudget(model.ContextWindow, settings), previousSummary, prevInstructions, cfg, onProgress)
	if firstErr != nil {
		if isProviderException(firstErr) || ctx.Err() != nil {
			return nil, firstErr
		}
		if !errors.Is(firstErr, ErrNoRoomForConversation) {
			return nil, firstErr
		}
		// Source B prompt no-room: no draft, install minimal checkpoint.
		instr0, dropped0 := buildUserInstructionsReport(&SummaryOutput{}, prevInstructions, toSummarize)
		deg := &CompactionDegradation{
			Kinds: []string{"minimal_checkpoint"}, MinimalCheckpoint: true,
			FirstSummaryStopReason: "no_room", VerbatimItemsDropped: dropped0,
		}
		body, instr, omitted, _ := hardTruncateCheckpoint(minimalCheckpoint(msgs, start, cut.FirstKeptIndex, prevInstructions), fileOps, instr0, hardSummaryOutputTokens*charsPerToken, start, cut.FirstKeptIndex, "")
		deg.OmittedBytes = omitted
		deg.Notice = fmt.Sprintf("compaction: summary prompt had no room; installed minimal checkpoint (omitted %d bytes)", omitted)
		res := &CompactionResult{Summary: body, UserInstructions: instr, FirstKeptIndex: cut.FirstKeptIndex, TokensBefore: tokensBefore, Details: CompactionDetails{ReadFiles: readFiles, ModifiedFiles: modifiedFiles, Degradation: deg}, CarryForward: carry}
		if res.Details.Degradation != nil {
			res.Summary = applyDegradationMarker(res.Summary, res.Details.Degradation, start, cut.FirstKeptIndex)
		}
		return fitShrink(res)
	}

	firstDeg := degradationFromTrim(first.Trim, start, cut.FirstKeptIndex, first.StopReason)
	// Usable first result (no content over-limit/empty) installs directly.
	if first.Out != nil && !first.ContentOverLimit && !first.Empty {
		res, err := assemble(first.Out.Summary, first.Out, firstDeg)
		if err == nil {
			return fitShrink(res)
		}
		// Budget failure on assembled checkpoint falls through to rewrite.
	}
	if firstDeg == nil {
		firstDeg = &CompactionDegradation{}
	}
	// Empty/over-limit first result: one rewriteOnce.
	if ctx.Err() != nil {
		return nil, fmt.Errorf("compaction: summarization cancelled: %w", ctx.Err())
	}
	rw, rwErr := rewriteOnce(ctx, stream, model, toSummarize, settings.ReserveTokens,
		InputBudget(model.ContextWindow, settings), previousSummary, prevInstructions, first.Raw, cfg)
	if rwErr != nil {
		if isProviderException(rwErr) || ctx.Err() != nil {
			return nil, rwErr
		}
		// Rewrite prompt no-room / other content failure: hard truncate candidate.
		rw = rewriteDraft{Trim: promptTrimReport{}, Notice: rwErr.Error()}
	}
	if rw.Trim.Trimmed {
		firstDeg.Kinds = appendUnique(firstDeg.Kinds, "transcript_trimmed")
		firstDeg.TranscriptTrimmedMessages = rw.TranscriptTrimmedMessages
		firstDeg.TranscriptOmittedBytes = rw.TranscriptOmittedBytes
	}
	if rw.Trim.PreviousSummaryTrimmed > 0 || rw.Trim.PreviousInstructionsTrimmed > 0 {
		firstDeg.PreviousSummaryTrimmedBytes += rw.Trim.PreviousSummaryTrimmed
		firstDeg.PreviousInstructionsTrimmedBytes += rw.Trim.PreviousInstructionsTrimmed
	}
	// Successful rewrite within budget/fit.
	if rw.Out != nil && !rw.ContentOverLimit && !rw.FormatFailed && !rw.Empty {
		firstDeg.RewriteUsed = true
		firstDeg.Kinds = appendUnique(firstDeg.Kinds, "rewrite_used")
		if firstDeg.Notice == "" && degradationHasContent(firstDeg) {
			firstDeg.Notice = degradationNotice(firstDeg, start, cut.FirstKeptIndex)
		}
		if res, err := assemble(rw.Out.Summary, rw.Out, firstDeg); err == nil {
			if shrunk, ferr := fitShrink(res); ferr == nil {
				return shrunk, nil
			}
		}
	}
	// Hard truncate best available candidate. Prefer a format-valid/nonempty
	// rewrite, else the first-round draft.
	candSummary, candInstr, candFound := "", "", false
	if rw.Out != nil && !rw.FormatFailed {
		candSummary, candInstr, candFound = rw.Out.Summary, rw.Out.Instructions, rw.Out.InstructionsFound
	} else if strings.TrimSpace(rw.Raw) != "" && !rw.FormatFailed {
		candSummary, candInstr, candFound = strictNormalizeForDegradedCandidate(rw.Raw)
	}
	if strings.TrimSpace(candSummary) == "" {
		candSummary, candInstr, candFound = strictNormalizeForDegradedCandidate(first.Raw)
	}
	minimal := false
	if strings.TrimSpace(candSummary) == "" {
		candSummary = minimalCheckpoint(msgs, start, cut.FirstKeptIndex, prevInstructions)
		minimal = true
	}
	if rw.Out != nil && !rw.FormatFailed {
		firstDeg.RewriteUsed = true
		firstDeg.Kinds = appendUnique(firstDeg.Kinds, "rewrite_used")
	}
	firstDeg.HardTruncated = true
	firstDeg.Kinds = appendUnique(firstDeg.Kinds, "hard_truncated")
	if minimal {
		firstDeg.MinimalCheckpoint = true
		firstDeg.Kinds = appendUnique(firstDeg.Kinds, "minimal_checkpoint")
	}
	out := &SummaryOutput{Summary: candSummary, Instructions: candInstr, InstructionsFound: candFound}
	instr, dropped := buildUserInstructionsReport(out, prevInstructions, toSummarize)
	if dropped {
		firstDeg.VerbatimItemsDropped = true
	}
	body, instr, omitted, kept := hardTruncateCheckpoint(candSummary, fileOps, instr, hardSummaryOutputTokens*charsPerToken, start, cut.FirstKeptIndex, "")
	if !kept {
		candSummary = minimalCheckpoint(msgs, start, cut.FirstKeptIndex, prevInstructions)
		minimal = true
		firstDeg.MinimalCheckpoint = true
		firstDeg.Kinds = appendUnique(firstDeg.Kinds, "minimal_checkpoint")
		body, instr, omitted, _ = hardTruncateCheckpoint(candSummary, fileOps, instr, hardSummaryOutputTokens*charsPerToken, start, cut.FirstKeptIndex, "")
	}
	firstDeg.OmittedBytes += omitted
	firstDeg.FirstSummaryStopReason = first.StopReason
	firstDeg.Notice = degradationNotice(firstDeg, start, cut.FirstKeptIndex)
	res := &CompactionResult{
		Summary: body, UserInstructions: instr, FirstKeptIndex: cut.FirstKeptIndex,
		TokensBefore: tokensBefore,
		Details:      CompactionDetails{ReadFiles: readFiles, ModifiedFiles: modifiedFiles, Degradation: firstDeg},
		CarryForward: carry,
	}
	res.Summary = applyDegradationMarker(res.Summary, res.Details.Degradation, start, cut.FirstKeptIndex)
	return fitShrink(res)
}

func budgetEnabled(b ResolvedBudget) bool {
	return b.FitInputTokens > 0 || b.EffectiveInputTokens > 0 || b.TriggerTokens > 0 || b.RawContextWindow > 0
}

func containsString(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}
func appendUnique(xs []string, s string) []string {
	if containsString(xs, s) {
		return xs
	}
	return append(xs, s)
}

func degradationFromTrim(rep promptTrimReport, start, cut int, stop string) *CompactionDegradation {
	if !rep.Trimmed && rep.PreviousSummaryTrimmed == 0 && rep.PreviousInstructionsTrimmed == 0 {
		return nil
	}
	d := &CompactionDegradation{FirstSummaryStopReason: stop}
	if rep.Trimmed {
		d.FirstRoundTrimmed = true
		d.FirstRoundOmittedParts = rep.OmittedParts
		d.FirstRoundOmittedBytes = rep.OmittedBytes
		d.Kinds = appendUnique(d.Kinds, "first_round_trimmed")
	}
	if rep.PreviousSummaryTrimmed > 0 {
		d.FirstRoundPreviousSummaryTrimmedBytes = rep.PreviousSummaryTrimmed
	}
	if rep.PreviousInstructionsTrimmed > 0 {
		d.FirstRoundPreviousInstructionsTrimmedBytes = rep.PreviousInstructionsTrimmed
	}
	d.Notice = degradationNotice(d, start, cut)
	return d
}

func degradationHasContent(d *CompactionDegradation) bool {
	if d == nil {
		return false
	}
	return len(d.Kinds) > 0 || d.RewriteUsed || d.HardTruncated || d.MinimalCheckpoint ||
		d.FirstRoundTrimmed || d.TranscriptOmittedBytes > 0 || d.OmittedBytes > 0 || d.VerbatimItemsDropped
}

func stripDegradationMarkers(text string) string {
	lines := strings.Split(text, "\n")
	kept := lines[:0]
	for _, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "> [compaction:") {
			continue
		}
		kept = append(kept, line)
	}
	return strings.TrimRight(strings.Join(kept, "\n"), "\n")
}

func applyDegradationMarker(body string, d *CompactionDegradation, start, cut int) string {
	if d == nil {
		return body
	}
	for _, k := range d.Kinds {
		var marker string
		switch k {
		case "first_round_trimmed":
			marker = fmt.Sprintf(firstRoundTrimmedMarkerFormat, d.FirstRoundOmittedBytes, start, cut)
		case "transcript_trimmed":
			marker = fmt.Sprintf(transcriptTrimmedMarkerFormat, indicesString(d.TranscriptTrimmedMessages), d.TranscriptOmittedBytes)
		case "hard_truncated":
			marker = fmt.Sprintf(summaryHardTruncatedMarkerFormat, d.OmittedBytes, start, cut)
		case "minimal_checkpoint":
			marker = minimalMarker
		case "rewrite_used":
			marker = rewriteUsedMarker
		}
		body = appendMarker(body, marker)
	}
	return body
}

func degradationNotice(d *CompactionDegradation, start, cut int) string {
	if d == nil {
		return ""
	}
	parts := []string{"compaction degraded"}
	if d.RewriteUsed {
		parts = append(parts, "rewrite used")
	}
	if d.HardTruncated {
		parts = append(parts, fmt.Sprintf("hard-truncated %d bytes", d.OmittedBytes))
	}
	if d.MinimalCheckpoint {
		parts = append(parts, "minimal checkpoint")
	}
	if d.FirstRoundTrimmed {
		parts = append(parts, fmt.Sprintf("first-round trimmed %d bytes", d.FirstRoundOmittedBytes))
	}
	if len(d.TranscriptTrimmedMessages) > 0 {
		parts = append(parts, fmt.Sprintf("transcript trimmed %d bytes", d.TranscriptOmittedBytes))
	}
	if d.VerbatimItemsDropped {
		parts = append(parts, "verbatim user-instruction list degraded")
	}
	parts = append(parts, fmt.Sprintf("covered %d..%d", start, cut), "full history retained in session JSONL")
	return strings.Join(parts, "; ")
}

// Prior is the state a re-compaction continues from: the last checkpoint already
// present in the context, unpacked into the arguments Compact takes. The zero
// value (Index -1, everything else empty) means "no checkpoint yet", which is the
// first-compaction case.
type Prior struct {
	// Index is the position of the previous compaction checkpoint in the message
	// list, or -1 when there is none.
	Index int
	// Details holds that checkpoint's file lists (nil when absent or undecodable).
	Details *CompactionDetails
	// Summary is the previous technical summary, used to switch to the iterative
	// update template.
	Summary string
	// UserInstructions is the previous checkpoint's instruction section.
	UserInstructions *agentcore.UserInstructionBlock
}

// PriorCheckpoint finds the last compaction checkpoint in msgs and unpacks it for
// Compact. It scans from the end because a chain of checkpoints keeps only the
// newest one relevant (each absorbs the ones before it).
//
// Undecodable Details are dropped rather than reported: a lost file list costs
// far less than refusing to compact, and older checkpoints may simply not carry
// one.
func PriorCheckpoint(msgs []agentcore.Message) Prior {
	for i := len(msgs) - 1; i >= 0; i-- {
		cp, ok := msgs[i].(agentcore.CompactionMessage)
		if !ok {
			continue
		}
		prior := Prior{Index: i, Summary: cp.Summary, UserInstructions: cp.UserInstructions}
		if len(cp.Details) > 0 {
			var d CompactionDetails
			if err := json.Unmarshal(cp.Details, &d); err == nil {
				prior.Details = &d
			}
		}
		return prior
	}
	return Prior{Index: -1}
}

// buildUserInstructions assembles the checkpoint's instruction section from the
// two halves described in agentcore.UserInstructionBlock:
//
//   - digest: what the model consolidated this turn. When it emitted no block,
//     the previous digest is carried over verbatim rather than lost — a model
//     that drops the format on one turn must not erase the session's requirements.
//   - verbatim: this window's user requests, extracted by code. It replaces the
//     previous list wholesale; the previous list was already folded into the
//     digest, so keeping it would duplicate it on every re-compaction.
//
// It returns nil when both halves are empty, so an old-style summary-only
// checkpoint keeps its exact previous shape.
func buildUserInstructions(out *SummaryOutput, prev *agentcore.UserInstructionBlock, window []agentcore.Message) *agentcore.UserInstructionBlock {
	block, _ := buildUserInstructionsReport(out, prev, window)
	return block
}

// buildUserInstructionsReport is buildUserInstructions plus whether the
// verbatim list was degraded/dropped by applyVerbatimBudget.
func buildUserInstructionsReport(out *SummaryOutput, prev *agentcore.UserInstructionBlock, window []agentcore.Message) (*agentcore.UserInstructionBlock, bool) {
	digest := strings.TrimSpace(out.Instructions)
	if (!out.InstructionsFound || digest == "") && prev != nil {
		digest = strings.TrimSpace(prev.Summary)
	}
	if utf8.RuneCountInString(digest) > maxInstructionDigestChars {
		digest = truncateRunes(digest, maxInstructionDigestChars)
	}
	verbatim, dropped := extractUserInstructionsDetailed(window)
	block := &agentcore.UserInstructionBlock{Summary: digest, Verbatim: verbatim}
	if block.IsEmpty() {
		return nil, dropped
	}
	return block, dropped
}

// Message builds the CompactionMessage to persist for this result: the summary
// text plus the estimated tokens-before and the file details (as raw JSON).
func (r *CompactionResult) Message(now int64) agentcore.CompactionMessage {
	var details json.RawMessage
	if b, err := json.Marshal(r.Details); err == nil {
		details = b
	}
	return agentcore.CompactionMessage{
		RoleField:        agentcore.RoleCompaction,
		Summary:          r.Summary,
		UserInstructions: r.UserInstructions,
		TokensBefore:     r.TokensBefore,
		CoveredMessages:  r.FirstKeptIndex,
		Details:          details,
		Timestamp:        now,
	}
}

// Text renders the checkpoint exactly as the model will read it on later turns:
// the technical summary followed by the user-instruction section (see
// agentcore.CompactionMessage.Text). Front-ends report this on the CompactionEvent
// so an operator can see what replaced the summarized history, rather than having
// to reload the checkpoint from disk to find out.
func (r *CompactionResult) Text() string {
	return agentcore.CompactionMessage{Summary: r.Summary, UserInstructions: r.UserInstructions}.Text()
}

// RebuildContext returns the post-compaction message list: the compaction
// checkpoint followed by the retained recent messages (msgs[FirstKeptIndex:]).
// The summarized prefix is dropped and replaced by the single checkpoint,
// keeping context continuous while staying within the window. Mirrors pi's
// post-compact context reconstruction (summary entry + retained tail).
func (r *CompactionResult) RebuildContext(msgs []agentcore.Message, now int64) agentcore.MessageList {
	start := r.FirstKeptIndex
	if start < 0 {
		start = 0
	}
	if start > len(msgs) {
		start = len(msgs)
	}
	tail := msgs[start:]
	hasAnchor := HasAnchorableUser(tail)
	capHint := len(tail) + 1
	if r.CarryForward != nil && !hasAnchor {
		capHint++
	}
	out := make(agentcore.MessageList, 0, capHint)
	out = append(out, r.Message(now))
	if r.CarryForward != nil && !hasAnchor {
		if _, ok := AnchorableUser(*r.CarryForward); ok {
			// Copy again on every rebuild so repeated RebuildContext calls never
			// share mutable content slices with the result or with each other.
			out = append(out, CarryForwardUser(*r.CarryForward))
		}
	}
	out = append(out, tail...)
	return out
}

// adjustCutForAnchor implements the limited B2-lite rule: when the retained tail
// has no anchorable user message, move the cut forward to the newest anchorable
// user message in the summarized window if keeping msgs[u:] still fits the
// recent-token budget. Keeping the whole current turn is cheaper and lossless
// compared with inserting a copied prompt. Cases that must not move: no recent
// budget configured, the tail already has an anchor, the anchor is the first
// summarized message (the move would be a no-op), or the retained tail would
// exceed the budget (a huge tool turn must not be kept unconditionally).
func adjustCutForAnchor(msgs []agentcore.Message, start int, cut CutPointResult, keepRecentTokens int, replaysThinking bool) (CutPointResult, bool) {
	if keepRecentTokens <= 0 {
		return cut, false
	}
	if HasAnchorableUser(msgs[cut.FirstKeptIndex:]) {
		return cut, false
	}
	_, relIdx, ok := LatestAnchorableUser(msgs[start:cut.FirstKeptIndex])
	if !ok {
		return cut, false
	}
	anchorIdx := start + relIdx
	if anchorIdx <= start || anchorIdx >= cut.FirstKeptIndex {
		return cut, false
	}
	retained := 0
	for _, m := range msgs[anchorIdx:] {
		retained += EstimateTokensForWire(m, replaysThinking)
		if retained > keepRecentTokens {
			return cut, false
		}
	}
	cut.FirstKeptIndex = anchorIdx
	cut.TurnStartIndex = -1
	cut.IsSplitTurn = false
	return cut, true
}

// selectCarryForward chooses the durable task anchor for a compaction result:
// nil when the retained tail already contains one; otherwise a deep copy of the
// newest anchorable user message in the summarized window msgs[start:kept]; a
// legacy fallback from the previous verbatim ledger when the window has none.
func selectCarryForward(msgs []agentcore.Message, start, kept int, prevInstructions *agentcore.UserInstructionBlock) *agentcore.UserMessage {
	if HasAnchorableUser(msgs[kept:]) {
		return nil
	}
	if u, _, ok := LatestAnchorableUser(msgs[start:kept]); ok {
		cp := CarryForwardUser(u)
		return &cp
	}
	return LegacyAnchorFromVerbatim(prevInstructions)
}
