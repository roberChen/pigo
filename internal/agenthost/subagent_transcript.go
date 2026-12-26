package agenthost

import (
	"context"

	"github.com/roberChen/pigo/internal/agentcore"
)

// SubAgentTranscriptHost is the optional full-transcript capability. It does
// not embed Host and Host deliberately does not include it: existing host fakes
// and the frozen 36-method command face therefore need no new method.
//
// sessionID explicitly addresses the session on a remote host. The local host
// ignores it because its jobs registry survives /new and /resume and continues
// to own the old session's pins, snapshots and spools. A remote implementation
// must use the supplied id rather than consulting its current active session.
type SubAgentTranscriptHost interface {
	SubAgentTranscript(ctx context.Context, sessionID, id string, q agentcore.SubAgentTranscriptQuery) (agentcore.SubAgentTranscriptSnapshot, error)
}

var _ SubAgentTranscriptHost = (*agentHost)(nil)

// SubAgentTranscript serves one live, retired or paged sub-agent transcript.
// Only the registry pointer is copied under stateMu. In particular, no full
// transcript text is copied and no spool read runs while that host-wide lock is
// held; runtime.Transcript owns its own locking and cancellation.
func (h *agentHost) SubAgentTranscript(ctx context.Context, _ string, id string, q agentcore.SubAgentTranscriptQuery) (agentcore.SubAgentTranscriptSnapshot, error) {
	h.stateMu.Lock()
	if h.closing {
		h.stateMu.Unlock()
		return agentcore.SubAgentTranscriptSnapshot{}, ErrClosed
	}
	jobs := h.jobs
	h.stateMu.Unlock()
	if jobs == nil {
		return agentcore.SubAgentTranscriptSnapshot{}, ErrNoSuchSubAgent
	}
	return jobs.Transcript(ctx, id, q)
}
