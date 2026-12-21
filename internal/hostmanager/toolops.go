// This file implements the tool-interaction rpc operations
// (spec-host-standard-interface §4.3, §4.8, §4.10): the session lookup and
// closing/ownership guards for tool.attach, tool.input and tool.detach, which
// then delegate to the per-session broker in toolattach.go.
package hostmanager

import (
	"encoding/json"

	"github.com/roberChen/pigo/internal/hostapi"
)

// opToolAttach implements tool.attach (§4.8). The call must belong to a live
// session this lease owns and must not be closing; an observer or a foreign
// lease is refused before the call is looked up.
func (m *Manager) opToolAttach(lease *Lease, params json.RawMessage) (any, error) {
	if err := requireToolsAttach(lease); err != nil {
		return nil, err
	}
	var p hostapi.WireToolAttachParams
	if err := decodeParams(params, &p); err != nil {
		return nil, err
	}
	if p.SessionID == "" {
		return nil, hostapi.NewError(hostapi.CodeInvalidParams, "sessionId is required")
	}
	if err := checkSessionID(p.SessionID); err != nil {
		return nil, err
	}
	if p.CallID == "" {
		return nil, hostapi.NewError(hostapi.CodeInvalidParams, "callId is required")
	}
	s, err := m.sessionForControl(lease, p.SessionID)
	if err != nil {
		return nil, err
	}
	return s.attachTool(lease, p.CallID)
}

// opToolInput implements tool.input (§4.8): one idempotent, bounded FIFO input
// event for a live attachment.
func (m *Manager) opToolInput(lease *Lease, params json.RawMessage) (any, error) {
	if err := requireToolsAttach(lease); err != nil {
		return nil, err
	}
	var p hostapi.WireToolInputParams
	if err := decodeParams(params, &p); err != nil {
		return nil, err
	}
	if p.SessionID == "" {
		return nil, hostapi.NewError(hostapi.CodeInvalidParams, "sessionId is required")
	}
	if err := checkSessionID(p.SessionID); err != nil {
		return nil, err
	}
	s, err := m.sessionForControl(lease, p.SessionID)
	if err != nil {
		return nil, err
	}
	return s.inputTool(lease, p)
}

// opToolDetach implements tool.detach (§4.8). It is idempotent for an unknown
// or already-closed attachment.
func (m *Manager) opToolDetach(lease *Lease, params json.RawMessage) (any, error) {
	if err := requireToolsAttach(lease); err != nil {
		return nil, err
	}
	var p hostapi.WireToolDetachParams
	if err := decodeParams(params, &p); err != nil {
		return nil, err
	}
	if p.SessionID == "" {
		return nil, hostapi.NewError(hostapi.CodeInvalidParams, "sessionId is required")
	}
	if err := checkSessionID(p.SessionID); err != nil {
		return nil, err
	}
	s, err := m.sessionForControl(lease, p.SessionID)
	if err != nil {
		return nil, err
	}
	return s.detachTool(lease, p.AttachmentID)
}

// requireToolsAttach enforces the tools.attach capability (§4.2, §4.8): the
// role gate has already refused an observer, and a narrowed principal that
// lacks the capability answers ERR_UNAVAILABLE rather than silently running
// without an attachment.
func requireToolsAttach(lease *Lease) error {
	if lease.p != nil && hostapi.HasCapability(lease.p.Capabilities, hostapi.CapToolsAttach) {
		return nil
	}
	return hostapi.NewError(hostapi.ErrCodeUnavailable, "capability not granted: "+hostapi.CapToolsAttach)
}
