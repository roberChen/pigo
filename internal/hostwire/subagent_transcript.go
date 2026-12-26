package hostwire

import (
	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/hostapi"
)

// ToWireSubAgentTranscript converts a snapshot without changing any semantic
// field. Blocks is always allocated, including for a nil source, so the wire
// JSON invariant is [] rather than null.
func ToWireSubAgentTranscript(s agentcore.SubAgentTranscriptSnapshot) hostapi.WireSubAgentTranscriptResult {
	out := hostapi.WireSubAgentTranscriptResult{
		ID:          s.ID,
		Instance:    s.Instance,
		Description: s.Description,
		Activity:    s.Activity,
		Tokens:      s.Tokens,
		StartedAt:   s.StartedAt,
		Rev:         s.Rev,
		Done:        s.Done,
		Unchanged:   s.Unchanged,
		Resync:      s.Resync,
		Blocks:      make([]hostapi.WireSubAgentTranscriptBlock, 0, len(s.Blocks)),
		HasMore:     s.HasMore,
		NextCursor:  s.NextCursor,
		Pinned:      s.Pinned,
	}
	for _, block := range s.Blocks {
		out.Blocks = append(out.Blocks, ToWireSubAgentTranscriptBlock(block))
	}
	return out
}

// FromWireSubAgentTranscript restores a core snapshot and likewise guarantees
// a non-nil Blocks array, including when an older peer omitted or sent null.
func FromWireSubAgentTranscript(r hostapi.WireSubAgentTranscriptResult) agentcore.SubAgentTranscriptSnapshot {
	out := agentcore.SubAgentTranscriptSnapshot{
		ID:          r.ID,
		Instance:    r.Instance,
		Description: r.Description,
		Activity:    r.Activity,
		Tokens:      r.Tokens,
		StartedAt:   r.StartedAt,
		Rev:         r.Rev,
		Done:        r.Done,
		Unchanged:   r.Unchanged,
		Resync:      r.Resync,
		Blocks:      make([]agentcore.SubAgentTranscriptBlock, 0, len(r.Blocks)),
		HasMore:     r.HasMore,
		NextCursor:  r.NextCursor,
		Pinned:      r.Pinned,
	}
	for _, block := range r.Blocks {
		out.Blocks = append(out.Blocks, FromWireSubAgentTranscriptBlock(block))
	}
	return out
}

// ToWireSubAgentTranscriptBlock copies every block field, including honest
// omission and live-cap markers. Business validation belongs to runtime.
func ToWireSubAgentTranscriptBlock(b agentcore.SubAgentTranscriptBlock) hostapi.WireSubAgentTranscriptBlock {
	return hostapi.WireSubAgentTranscriptBlock{
		Seq: b.Seq, Rev: b.Rev, Kind: b.Kind, ToolCallID: b.ToolCallID, ToolName: b.ToolName,
		Text: b.Text, TextStart: b.TextStart, TextPresent: b.TextPresent, TextMore: b.TextMore,
		Args: b.Args, ArgsStart: b.ArgsStart, ArgsPresent: b.ArgsPresent, ArgsMore: b.ArgsMore,
		Result: b.Result, ResultStart: b.ResultStart, ResultPresent: b.ResultPresent, ResultMore: b.ResultMore,
		Diff: b.Diff, DiffStart: b.DiffStart, DiffPresent: b.DiffPresent, DiffMore: b.DiffMore,
		ImageMime: b.ImageMime, ImageBytes: b.ImageBytes,
		Failed: b.Failed, Done: b.Done, ResultDone: b.ResultDone, Interrupted: b.Interrupted,
		Tokens: b.Tokens, More: b.More, Omitted: b.Omitted, OmittedReason: b.OmittedReason,
		LiveCapped: b.LiveCapped,
	}
}

// FromWireSubAgentTranscriptBlock is the field-for-field inverse.
func FromWireSubAgentTranscriptBlock(b hostapi.WireSubAgentTranscriptBlock) agentcore.SubAgentTranscriptBlock {
	return agentcore.SubAgentTranscriptBlock{
		Seq: b.Seq, Rev: b.Rev, Kind: b.Kind, ToolCallID: b.ToolCallID, ToolName: b.ToolName,
		Text: b.Text, TextStart: b.TextStart, TextPresent: b.TextPresent, TextMore: b.TextMore,
		Args: b.Args, ArgsStart: b.ArgsStart, ArgsPresent: b.ArgsPresent, ArgsMore: b.ArgsMore,
		Result: b.Result, ResultStart: b.ResultStart, ResultPresent: b.ResultPresent, ResultMore: b.ResultMore,
		Diff: b.Diff, DiffStart: b.DiffStart, DiffPresent: b.DiffPresent, DiffMore: b.DiffMore,
		ImageMime: b.ImageMime, ImageBytes: b.ImageBytes,
		Failed: b.Failed, Done: b.Done, ResultDone: b.ResultDone, Interrupted: b.Interrupted,
		Tokens: b.Tokens, More: b.More, Omitted: b.Omitted, OmittedReason: b.OmittedReason,
		LiveCapped: b.LiveCapped,
	}
}

// ToWireSubAgentTranscriptParams assembles the session/target address once so
// a remote lease retry reuses exactly the same captured parameters.
func ToWireSubAgentTranscriptParams(sessionID, targetID string, q agentcore.SubAgentTranscriptQuery) hostapi.WireSubAgentTranscriptParams {
	return hostapi.WireSubAgentTranscriptParams{
		SessionID: sessionID,
		ID:        targetID,
		Rev:       q.Rev,
		Instance:  q.Instance,
		Known:     ToWireSubAgentBlockVersions(q.Known),
		Cursor:    q.Cursor,
		PageBytes: q.PageBytes,
		WatchID:   q.WatchID,
		Pin:       q.Pin,
		Release:   q.Release,
		PinSeq:    q.PinSeq,
	}
}

// FromWireSubAgentTranscriptParams converts the query body. SessionID and ID
// are addressing fields and deliberately do not enter the runtime query.
func FromWireSubAgentTranscriptParams(p hostapi.WireSubAgentTranscriptParams) agentcore.SubAgentTranscriptQuery {
	return agentcore.SubAgentTranscriptQuery{
		Rev: p.Rev, Instance: p.Instance, Known: FromWireSubAgentBlockVersions(p.Known),
		Cursor: p.Cursor, PageBytes: p.PageBytes, WatchID: p.WatchID,
		Pin: p.Pin, Release: p.Release, PinSeq: p.PinSeq,
	}
}

// ToWireSubAgentBlockVersions copies Known while retaining nil versus an
// explicitly supplied empty slice.
func ToWireSubAgentBlockVersions(known []agentcore.SubAgentBlockVersion) []hostapi.WireSubAgentBlockVersion {
	if known == nil {
		return nil
	}
	out := make([]hostapi.WireSubAgentBlockVersion, 0, len(known))
	for _, k := range known {
		out = append(out, hostapi.WireSubAgentBlockVersion{
			Seq: k.Seq, Rev: k.Rev, TextLen: k.TextLen, ArgsLen: k.ArgsLen,
			ResultLen: k.ResultLen, DiffLen: k.DiffLen,
		})
	}
	return out
}

// FromWireSubAgentBlockVersions is the lossless Known inverse. Malformed
// lengths are intentionally copied; runtime owns their safe interpretation.
func FromWireSubAgentBlockVersions(known []hostapi.WireSubAgentBlockVersion) []agentcore.SubAgentBlockVersion {
	if known == nil {
		return nil
	}
	out := make([]agentcore.SubAgentBlockVersion, 0, len(known))
	for _, k := range known {
		out = append(out, agentcore.SubAgentBlockVersion{
			Seq: k.Seq, Rev: k.Rev, TextLen: k.TextLen, ArgsLen: k.ArgsLen,
			ResultLen: k.ResultLen, DiffLen: k.DiffLen,
		})
	}
	return out
}
