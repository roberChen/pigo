package hostmanager

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostwire"
)

// transcriptPayloadTooLarge is the one terminal shape used both for runtime
// budget failures and for the manager's defensive whole-frame rejection.
func transcriptPayloadTooLarge() error {
	return hostError(agenthost.ErrTranscriptTooLarge)
}

// opSessionSubagentTranscript implements session.subagentTranscript. Every
// parameter is validated before capability dispatch or pin/release side effects.
func (m *Manager) opSessionSubagentTranscript(ctx context.Context, lease *Lease, params json.RawMessage) (any, error) {
	var p hostapi.WireSubAgentTranscriptParams
	if err := decodeParams(params, &p); err != nil {
		return nil, err
	}
	if p.SessionID == "" {
		return nil, hostapi.NewError(hostapi.CodeInvalidParams, "sessionId is required")
	}
	if err := checkSessionID(p.SessionID); err != nil {
		return nil, err
	}
	if p.ID == "" {
		return nil, hostapi.NewError(hostapi.CodeInvalidParams, "id is required")
	}
	if !agentcore.ValidSubAgentTranscriptID(p.ID) {
		return nil, hostapi.NewError(hostapi.CodeInvalidParams, "id is too long")
	}
	if len(p.WatchID) > hostapi.SubAgentTranscriptMaxWatchIDBytes {
		return nil, hostapi.NewError(hostapi.CodeInvalidParams, "watchId is too long")
	}
	if len(p.Cursor) > hostapi.SubAgentTranscriptMaxCursorBytes {
		return nil, hostapi.NewError(hostapi.CodeInvalidParams, "cursor is too long")
	}
	if p.PageBytes < 0 {
		return nil, hostapi.NewError(hostapi.CodeInvalidParams, "pageBytes must be non-negative")
	}
	if len(p.Known) > hostapi.SubAgentTranscriptKnownMax {
		// The most recent tail is authoritative. Excess Known is a bounded
		// optimization hint, not an invalid request and not a pin side effect.
		p.Known = append([]hostapi.WireSubAgentBlockVersion(nil), p.Known[len(p.Known)-hostapi.SubAgentTranscriptKnownMax:]...)
	}

	s, err := m.sessionForRead(lease, p.SessionID)
	if err != nil {
		return nil, err
	}
	th, ok := s.host.(agenthost.SubAgentTranscriptHost)
	if !ok {
		return nil, hostError(agenthost.ErrTranscriptUnsupported)
	}

	frameLimit := m.cfg.Limits.MaxFrameBytes
	capBytes := frameLimit - hostapi.SubAgentTranscriptFrameReserve
	if capBytes <= 0 {
		return nil, transcriptPayloadTooLarge()
	}
	if maxPage := m.cfg.Limits.MaxHistoryPageBytes; capBytes > maxPage {
		capBytes = maxPage
	}
	// Config normalization normally makes both limits positive. Retain a hard
	// rejection for a deliberately pathological hand-built manager instead of
	// allowing a negative runtime page budget to disable paging.
	if capBytes <= 0 {
		return nil, transcriptPayloadTooLarge()
	}
	page := hostapi.SubAgentTranscriptPageBytes
	if page > capBytes {
		page = capBytes
	}
	if p.PageBytes != 0 {
		minPage := hostapi.MinSubAgentTranscriptPageBytes
		if minPage > capBytes {
			minPage = capBytes
		}
		page = p.PageBytes
		if page < minPage {
			page = minPage
		}
		if page > capBytes {
			page = capBytes
		}
	}

	q := hostwire.FromWireSubAgentTranscriptParams(p)
	q.PageBytes = page
	snap, err := th.SubAgentTranscript(ctx, p.SessionID, p.ID, q)
	if err != nil {
		return nil, hostError(err)
	}
	res := hostwire.ToWireSubAgentTranscript(snap)
	raw, err := json.Marshal(res)
	if err != nil {
		return nil, hostError(err)
	}
	// A cursor continuation uses the immutable snapshot's original page budget;
	// its newly supplied PageBytes was deliberately ignored by runtime, so only
	// a fresh/delta response is checked against this request's page value.
	if p.Cursor == "" && len(raw) > page {
		return nil, transcriptPayloadTooLarge()
	}

	// R3-B1: measure a real Response with a 64-byte string id, including the
	// NDJSON newline. This is a hard check, never a request to truncate.
	id64, err := json.Marshal(strings.Repeat("a", 64))
	if err != nil {
		return nil, hostError(err)
	}
	line, err := json.Marshal(hostapi.SuccessResponse(id64, raw))
	if err != nil {
		return nil, hostError(err)
	}
	if len(line)+1 > frameLimit {
		return nil, transcriptPayloadTooLarge()
	}
	return res, nil
}
