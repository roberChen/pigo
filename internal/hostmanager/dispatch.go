// This file implements the rpc dispatch table (spec-host-standard-interface
// §4.2, §4.3, §4.10): method → typed params → operation.
//
// Every method in hostapi's frozen table is either dispatched here or refused
// with a documented code. The gate (role, capability, closing, ownership) runs
// before the operation body so an operation never has to re-check what the
// dispatcher already decided.
package hostmanager

import (
	"context"
	"encoding/json"

	"github.com/roberChen/pigo/internal/diag"
	"github.com/roberChen/pigo/internal/hostapi"
)

// dispatch routes one authenticated, capability-checked call.
func (m *Manager) dispatch(ctx context.Context, lease *Lease, method string, params json.RawMessage) (any, error) {
	switch method {
	case hostapi.MethodHostStatus:
		return m.opHostStatus(), nil
	case hostapi.MethodHostShutdown:
		res := m.Shutdown(ctx, hostapi.ShutdownReasonShutdown)
		return res, nil
	case hostapi.MethodHostIssueEventTicket:
		return m.opHostIssueEventTicket(lease, params)
	case hostapi.MethodHostIssueToken:
		return m.opHostIssueToken(lease, params)

	case hostapi.MethodClientDetach:
		return m.opClientDetach(lease, params)
	case hostapi.MethodSessionDetach:
		return m.opSessionDetach(lease, params)

	case hostapi.MethodSessionCreate:
		return m.opSessionCreate(ctx, lease, params)
	case hostapi.MethodSessionList:
		return m.opSessionList(lease, params)
	case hostapi.MethodSessionResume:
		return m.opSessionResume(ctx, lease, params)
	case hostapi.MethodSessionClose:
		return m.opSessionClose(ctx, lease, params)
	case hostapi.MethodSessionState:
		return m.opSessionState(lease, params)
	case hostapi.MethodSessionHistory:
		return m.opSessionHistory(lease, params)
	case hostapi.MethodSessionSubagentTranscript:
		return m.opSessionSubagentTranscript(ctx, lease, params)
	case hostapi.MethodSessionView:
		return m.opSessionView(lease, params)
	case hostapi.MethodSessionReport:
		return m.opSessionReport(lease, params)
	case hostapi.MethodSessionCommands:
		return m.opSessionCommands(lease, params)

	case hostapi.MethodSessionPrompt:
		return m.opSessionPrompt(ctx, lease, params)
	case hostapi.MethodSessionCancel:
		return m.opSessionCancel(lease, params)
	case hostapi.MethodSessionCompact:
		return m.opSessionCompact(ctx, lease, params)
	case hostapi.MethodSessionRebuild:
		return m.opSessionRebuild(ctx, lease, params)
	case hostapi.MethodSessionReload:
		return m.opSessionReload(ctx, lease, params)

	case hostapi.MethodSessionSetModel:
		return m.opSessionSetModel(ctx, lease, params)
	case hostapi.MethodSessionSetThinking:
		return m.opSessionSetThinking(ctx, lease, params)
	case hostapi.MethodSessionSetMCP:
		return m.opSessionSetMCP(ctx, lease, params)
	case hostapi.MethodSessionFetchModels:
		return m.opSessionFetchModels(ctx, lease, params)
	case hostapi.MethodSessionListModels:
		return m.opSessionListModels(ctx, lease, params)
	case hostapi.MethodSessionListSkills:
		return m.opSessionListSkills(lease, params)
	case hostapi.MethodSessionSkillDetail:
		return m.opSessionSkillDetail(lease, params)
	case hostapi.MethodSessionComposePrompt:
		return m.opSessionComposePrompt(lease, params)
	case hostapi.MethodSessionInvoke:
		return m.opSessionInvoke(ctx, lease, params)

	case hostapi.MethodToolAttach:
		return m.opToolAttach(lease, params)
	case hostapi.MethodToolInput:
		return m.opToolInput(lease, params)
	case hostapi.MethodToolDetach:
		return m.opToolDetach(lease, params)
	default:
		return nil, m.unknownMethodError(method)
	}
}

// decodeParams unmarshals a params object. An empty object is accepted (the
// method then fails its own required-field check with a clearer message).
//
// A decode failure carries a fixed user-facing message: encoding/json's error
// text names the Go type it was decoding into ("cannot unmarshal array into Go
// value of type hostapi.WireSessionIDParams"), which leaks the host's internals
// and tells the client nothing it can act on (§4.5, §4.9.14). The detail goes to
// diagnostics; the structured data carries a machine-readable reason instead.
func decodeParams(raw json.RawMessage, dst any) error {
	if len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		diag.Diagf("hostmanager: decode params: %v", err)
		return hostapi.NewErrorData(hostapi.CodeInvalidParams, "invalid params",
			map[string]string{"reason": "type_mismatch"})
	}
	return nil
}

// decodeSessionID decodes the shared {"sessionId": "..."} params.
func decodeSessionID(raw json.RawMessage) (string, error) {
	var p hostapi.WireSessionIDParams
	if err := decodeParams(raw, &p); err != nil {
		return "", err
	}
	if p.SessionID == "" {
		return "", hostapi.NewError(hostapi.CodeInvalidParams, "sessionId is required")
	}
	if err := checkSessionID(p.SessionID); err != nil {
		return "", err
	}
	return p.SessionID, nil
}

// opHostStatus is host.status (§4.3): the frozen host summary, never carrying
// capabilities, tokens or lease details.
func (m *Manager) opHostStatus() hostapi.WireHostStatus {
	m.mu.Lock()
	n := len(m.sessions)
	m.mu.Unlock()
	return hostapi.WireHostStatus{
		PID:       m.cfg.PID,
		Build:     m.cfg.Build,
		StartedAt: m.cfg.StartedAt.UTC(),
		Sessions:  n,
		Socket:    m.cfg.Socket,
		HTTP:      m.httpInfoSnapshot(),
		Daemon:    m.cfg.Daemon,
	}
}

// opClientDetach releases every session this lease owns or observes without
// touching the lease itself: the lease stays valid and can create or resume
// again (§4.3, §6.3).
func (m *Manager) opClientDetach(lease *Lease, params json.RawMessage) (any, error) {
	var p hostapi.WireClientDetachParams
	if err := decodeParams(params, &p); err != nil {
		return nil, err
	}
	detached, watching := 0, 0
	for _, s := range m.liveSessions() {
		owned, observed := s.detachLease(lease.ID)
		if owned {
			detached++
		}
		if observed {
			watching++
		}
	}
	m.router.FailLease(lease.ID, "detached")
	return hostapi.WireDetachResult{OK: true, Detached: detached, Watching: watching}, nil
}

// opSessionDetach detaches this lease from one session (§4.3): an owned session
// becomes ownerless, an observed relation is removed, the lease's subscription
// for the session goes, and the pending reverse requests *of this lease for that
// session* fail (another lease's pending request for the same session, the
// owner's included, is untouched; a request pending on another session of the
// same lease is untouched as well — only client.detach fails all of the lease's
// requests). Detach is a needObserve call, so an observer's detach must never
// fail the owner's pending request. A running turn is never cancelled.
func (m *Manager) opSessionDetach(lease *Lease, params json.RawMessage) (any, error) {
	var p hostapi.WireSessionDetachParams
	if err := decodeParams(params, &p); err != nil {
		return nil, err
	}
	if p.SessionID == "" {
		return nil, hostapi.NewError(hostapi.CodeInvalidParams, "sessionId is required")
	}
	if err := checkSessionID(p.SessionID); err != nil {
		return nil, err
	}
	s, err := m.sessionForRead(lease, p.SessionID)
	if err != nil {
		return nil, err
	}
	s.detachLease(lease.ID)
	m.router.FailSessionLease(p.SessionID, lease.ID, "detached")
	return hostapi.WireSessionDetachResult{OK: true}, nil
}
