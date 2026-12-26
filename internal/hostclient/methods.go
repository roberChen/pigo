// This file implements the typed method wrappers over the generic Call
// (spec-host-standard-interface §4.3, §4.4, §7.1). Each wrapper is a thin
// encode/decode around one hostapi method: the semantics live on the host, and
// a wire error keeps its code, message and data all the way back to the caller.
package hostclient

import (
	"context"
	"fmt"

	"github.com/roberChen/pigo/internal/hostapi"
)

// CreateOptions configures CreateSession. Cwd empty means the host's own
// working directory; Subscribe nil means the host default (true: create also
// subscribes this connection to the session's events, which is what a socket
// client wants).
type CreateOptions struct {
	Cwd             string
	Model           string
	Title           string
	ClientRequestID string
	Subscribe       *bool
}

// ServerStatus asks the host for its identity and live session count
// (host.status).
func (c *Client) ServerStatus(ctx context.Context) (hostapi.WireHostStatus, error) {
	var out hostapi.WireHostStatus
	err := c.CallInto(ctx, hostapi.MethodHostStatus, nil, &out)
	return out, err
}

// Shutdown asks the host to shut down gracefully. The result reports a partial
// failure (Error) or a grace-period timeout (TimedOut) that the RPC succeeded
// in delivering; the connection closes right after the answer.
func (c *Client) Shutdown(ctx context.Context) (hostapi.WireShutdownResult, error) {
	var out hostapi.WireShutdownResult
	err := c.CallInto(ctx, hostapi.MethodHostShutdown, nil, &out)
	return out, err
}

// Detach releases every session this lease owns or observes (client.detach).
// The connection and lease stay valid in v2, so the caller may create or resume
// again afterwards; Close runs the same handshake on the way out.
func (c *Client) Detach(ctx context.Context) (hostapi.WireDetachResult, error) {
	var out hostapi.WireDetachResult
	err := c.CallInto(ctx, hostapi.MethodClientDetach, hostapi.WireClientDetachParams{Reason: "detached"}, &out)
	return out, err
}

// CreateSession starts a conversation rooted at opts.Cwd. The host returns the
// session header plus the initial state and (with Subscribe) the first
// subscription, so the caller does not need a second round trip.
func (c *Client) CreateSession(ctx context.Context, opts CreateOptions) (hostapi.WireCreateResult, error) {
	var out hostapi.WireCreateResult
	err := c.CallInto(ctx, hostapi.MethodSessionCreate, hostapi.WireSessionCreateParams{
		Cwd:             opts.Cwd,
		Model:           opts.Model,
		Title:           opts.Title,
		ClientRequestID: opts.ClientRequestID,
		Subscribe:       opts.Subscribe,
	}, &out)
	return out, err
}

// Resume attaches to a session with explicitly supplied parameters (mode,
// afterSeq, includeHistory, maxBytes, subscribe). A params.SessionID that is
// empty is filled from sessionID.
func (c *Client) Resume(ctx context.Context, sessionID string, params hostapi.WireSessionResumeParams) (hostapi.WireResumeResult, error) {
	if params.SessionID == "" {
		params.SessionID = sessionID
	}
	var out hostapi.WireResumeResult
	err := c.CallInto(ctx, hostapi.MethodSessionResume, params, &out)
	return out, err
}

// ResumeSession is the common resume: mode "auto", subscribed, and the host's
// defaults for afterSeq (0) and includeHistory (true for an owner resuming from
// scratch). The host answers with the role it granted (owner or observer), the
// first history page, the current state and the replay tail.
func (c *Client) ResumeSession(ctx context.Context, sessionID string) (hostapi.WireResumeResult, error) {
	subscribe := true
	return c.Resume(ctx, sessionID, hostapi.WireSessionResumeParams{
		Mode:      hostapi.ResumeModeAuto,
		Subscribe: &subscribe,
	})
}

// HistoryPage fetches one page of an immutable history snapshot
// (session.history). A SnapshotID from session.resume keeps paging that exact
// view; an empty one starts a new snapshot and the result carries its id.
func (c *Client) HistoryPage(ctx context.Context, params hostapi.WireSessionHistoryParams) (hostapi.WireHistoryPage, error) {
	var out hostapi.WireHistoryPage
	err := c.CallInto(ctx, hostapi.MethodSessionHistory, params, &out)
	return out, err
}

// SubAgentTranscript fetches one delta or immutable page of a sub-agent's full
// transcript (session.subagentTranscript). The caller supplies the explicit
// session address, all known versions and pin sequencing fields.
func (c *Client) SubAgentTranscript(ctx context.Context, params hostapi.WireSubAgentTranscriptParams) (hostapi.WireSubAgentTranscriptResult, error) {
	var out hostapi.WireSubAgentTranscriptResult
	err := c.CallInto(ctx, hostapi.MethodSessionSubagentTranscript, params, &out)
	return out, err
}

// maxHistoryPages bounds FetchHistory so a host that keeps answering
// complete=false cannot spin the caller forever.
const maxHistoryPages = 1000

// FetchHistory pages through the whole session transcript (session.history)
// from offset 0 until the host reports the snapshot complete, and returns the
// messages in order.
func (c *Client) FetchHistory(ctx context.Context, sessionID string) ([]hostapi.WireMessage, error) {
	var (
		out       []hostapi.WireMessage
		snapshot  string
		offset    int
		iteration int
	)
	for {
		iteration++
		if iteration > maxHistoryPages {
			return out, fmt.Errorf("hostclient: session.history did not complete after %d pages", maxHistoryPages)
		}
		page, err := c.HistoryPage(ctx, hostapi.WireSessionHistoryParams{
			SessionID:  sessionID,
			SnapshotID: snapshot,
			Offset:     offset,
		})
		if err != nil {
			return out, err
		}
		out = append(out, page.Messages...)
		if page.Complete {
			return out, nil
		}
		if snapshot == "" {
			snapshot = page.SnapshotID
		}
		if page.NextOffset <= offset {
			// A host that neither advances nor completes would loop forever.
			return out, fmt.Errorf("hostclient: session.history page made no progress at offset %d", offset)
		}
		offset = page.NextOffset
	}
}

// ListSessions lists the sessions visible to this lease (session.list). limit
// 0 uses the host's default (50); the host clamps anything above 200.
func (c *Client) ListSessions(ctx context.Context, limit int) ([]hostapi.WireSessionSummary, error) {
	var out hostapi.WireListSessionsResult
	err := c.CallInto(ctx, hostapi.MethodSessionList, hostapi.WireSessionListParams{Limit: limit}, &out)
	return out.Sessions, err
}

// SessionState reads the authoritative session state (session.state): the
// snapshot (with its rev), sub-agent jobs and the resume hint. It stays
// readable while a session is closing.
func (c *Client) SessionState(ctx context.Context, sessionID string) (hostapi.WireState, error) {
	var out hostapi.WireState
	err := c.CallInto(ctx, hostapi.MethodSessionState, hostapi.WireSessionIDParams{SessionID: sessionID}, &out)
	return out, err
}

// SubmitPrompt submits one prompt with a fresh idempotency key. In v2 the RPC
// returns as soon as the host accepted the prompt (started / queued /
// awaiting_reload); the turn's output arrives through OnEvent and its final
// outcome is the `done` event.
func (c *Client) SubmitPrompt(ctx context.Context, sessionID, text string) (hostapi.WireSubmitResult, error) {
	return c.SubmitPromptParams(ctx, hostapi.WirePromptParams{SessionID: sessionID, Text: text})
}

// SubmitPromptParams submits a fully specified prompt (structured content,
// display text, skills, or a caller-supplied idempotency key). An empty
// ClientPromptID is filled with a fresh id; the host rejects a repeated id with
// a different payload (ERR_CONFLICT) and never auto-retries, so the caller owns
// retrying with the same key.
func (c *Client) SubmitPromptParams(ctx context.Context, params hostapi.WirePromptParams) (hostapi.WireSubmitResult, error) {
	if params.ClientPromptID == "" {
		params.ClientPromptID = NewClientID()
	}
	var out hostapi.WireSubmitResult
	err := c.CallInto(ctx, hostapi.MethodSessionPrompt, params, &out)
	return out, err
}

// Cancel asks the host to abort the session's current operation
// (session.cancel) and reports what was cancelled: the run, a compact/rebuild,
// or a shell. The final result still arrives through the `done` event.
func (c *Client) Cancel(ctx context.Context, sessionID string) (hostapi.WireCancelResult, error) {
	var out hostapi.WireCancelResult
	err := c.CallInto(ctx, hostapi.MethodSessionCancel, hostapi.WireSessionIDParams{SessionID: sessionID}, &out)
	return out, err
}

// SetModel switches a live session to another model (session.setModel) and
// returns the snapshot the host resolved for it — the budget, trigger point and
// trigger source included, which only the host can compute.
func (c *Client) SetModel(ctx context.Context, sessionID, model string) (hostapi.WireSetResult, error) {
	var out hostapi.WireSetResult
	err := c.CallInto(ctx, hostapi.MethodSessionSetModel, hostapi.WireSessionSetModelParams{
		SessionID: sessionID,
		Model:     model,
	}, &out)
	return out, err
}

// SetThinking changes the session's thinking level (session.setThinking).
func (c *Client) SetThinking(ctx context.Context, sessionID string, level hostapi.WireThinkingLevel) (hostapi.WireSetResult, error) {
	var out hostapi.WireSetResult
	err := c.CallInto(ctx, hostapi.MethodSessionSetThinking, hostapi.WireSessionSetThinkingParams{
		SessionID: sessionID,
		Thinking:  level,
	}, &out)
	return out, err
}

// SetMCP enables or disables one MCP server for the session (session.setMCP).
func (c *Client) SetMCP(ctx context.Context, sessionID, name string, on bool) (hostapi.WireSetResult, error) {
	var out hostapi.WireSetResult
	err := c.CallInto(ctx, hostapi.MethodSessionSetMCP, hostapi.WireSessionSetMCPParams{
		SessionID: sessionID,
		Name:      name,
		On:        on,
	}, &out)
	return out, err
}

// CloseSession finalizes a session on the host (session.close): it cancels the
// current operation, persists what it has and releases the resources. The disk
// transcript is kept. A save failure is reported in SaveWarning, not lost.
func (c *Client) CloseSession(ctx context.Context, sessionID string) (hostapi.WireCloseResult, error) {
	var out hostapi.WireCloseResult
	err := c.CallInto(ctx, hostapi.MethodSessionClose, hostapi.WireSessionIDParams{SessionID: sessionID}, &out)
	return out, err
}

// DetachSession releases this connection's claim on one session
// (session.detach): an owned session becomes ownerless, an observed relation is
// removed, and a running turn is never cancelled.
func (c *Client) DetachSession(ctx context.Context, sessionID, reason string) (hostapi.WireSessionDetachResult, error) {
	var out hostapi.WireSessionDetachResult
	err := c.CallInto(ctx, hostapi.MethodSessionDetach, hostapi.WireSessionDetachParams{
		SessionID: sessionID,
		Reason:    reason,
	}, &out)
	return out, err
}

// Invoke runs one slash command line against the session (session.invoke).
func (c *Client) Invoke(ctx context.Context, sessionID, line string) (hostapi.WireOutcome, error) {
	var out hostapi.WireOutcome
	err := c.CallInto(ctx, hostapi.MethodSessionInvoke, hostapi.WireSessionInvokeParams{
		SessionID: sessionID,
		Line:      line,
	}, &out)
	return out, err
}

// Compact runs a manual compaction (session.compact).
func (c *Client) Compact(ctx context.Context, sessionID string) (hostapi.WireCompactResult, error) {
	var out hostapi.WireCompactResult
	err := c.CallInto(ctx, hostapi.MethodSessionCompact, hostapi.WireSessionIDParams{SessionID: sessionID}, &out)
	return out, err
}

// Rebuild rebuilds the session context from the persisted transcript
// (session.rebuild).
func (c *Client) Rebuild(ctx context.Context, sessionID string) (hostapi.WireRebuildResult, error) {
	var out hostapi.WireRebuildResult
	err := c.CallInto(ctx, hostapi.MethodSessionRebuild, hostapi.WireSessionIDParams{SessionID: sessionID}, &out)
	return out, err
}

// Reload refreshes skills, plugins and tools for the session (session.reload).
func (c *Client) Reload(ctx context.Context, sessionID string) (hostapi.WireReloadResult, error) {
	var out hostapi.WireReloadResult
	err := c.CallInto(ctx, hostapi.MethodSessionReload, hostapi.WireSessionIDParams{SessionID: sessionID}, &out)
	return out, err
}

// ListModels lists the models the host can select for a session
// (session.listModels).
func (c *Client) ListModels(ctx context.Context, sessionID string) ([]hostapi.WireModelChoice, error) {
	var out hostapi.WireListModelsResult
	err := c.CallInto(ctx, hostapi.MethodSessionListModels, hostapi.WireSessionIDParams{SessionID: sessionID}, &out)
	return out.Models, err
}

// Report fetches one of the four host reports (session.report). reset is only
// valid for kind "perf" and only for an owner.
func (c *Client) Report(ctx context.Context, sessionID, kind string, reset bool) (hostapi.WireReportResult, error) {
	var out hostapi.WireReportResult
	err := c.CallInto(ctx, hostapi.MethodSessionReport, hostapi.WireSessionReportParams{
		SessionID: sessionID,
		Kind:      kind,
		Reset:     reset,
	}, &out)
	return out, err
}

// Commands lists the slash commands available in a session
// (session.commands).
func (c *Client) Commands(ctx context.Context, sessionID string) ([]hostapi.WireCommandInfo, error) {
	var out hostapi.WireCommandsResult
	err := c.CallInto(ctx, hostapi.MethodSessionCommands, hostapi.WireSessionIDParams{SessionID: sessionID}, &out)
	return out.Commands, err
}

// SessionView reads the idle-only session view (session.view). The host answers
// ERR_BUSY while a turn runs; use SessionState for an always-readable view.
func (c *Client) SessionView(ctx context.Context, sessionID string) (hostapi.WireSessionView, error) {
	var out hostapi.WireSessionView
	err := c.CallInto(ctx, hostapi.MethodSessionView, hostapi.WireSessionIDParams{SessionID: sessionID}, &out)
	return out, err
}

// AttachTool attaches this lease's control stream to one live tool call
// (tool.attach). The result names the attachment the host minted.
func (c *Client) AttachTool(ctx context.Context, sessionID, callID string) (hostapi.WireToolAttachment, error) {
	var out hostapi.WireToolAttachment
	err := c.CallInto(ctx, hostapi.MethodToolAttach, hostapi.WireToolAttachParams{
		SessionID: sessionID,
		CallID:    callID,
	}, &out)
	return out, err
}

// ToolInput delivers one opaque input value to a tool attachment
// (tool.input). A repeat of inputSeq with the same payload answers
// Duplicate=true.
func (c *Client) ToolInput(ctx context.Context, params hostapi.WireToolInputParams) (hostapi.WireToolInputResult, error) {
	var out hostapi.WireToolInputResult
	err := c.CallInto(ctx, hostapi.MethodToolInput, params, &out)
	return out, err
}

// DetachTool detaches this lease from a tool attachment (tool.detach). An
// unknown attachment is answered idempotently with ok=true.
func (c *Client) DetachTool(ctx context.Context, sessionID, attachmentID string) (hostapi.WireToolInputResult, error) {
	var out hostapi.WireToolInputResult
	err := c.CallInto(ctx, hostapi.MethodToolDetach, hostapi.WireToolDetachParams{
		SessionID:    sessionID,
		AttachmentID: attachmentID,
	}, &out)
	return out, err
}

// ListSkills lists the session's skill projections (session.listSkills).
func (c *Client) ListSkills(ctx context.Context, sessionID string) ([]hostapi.WireSkillRef, error) {
	var out hostapi.WireListSkillsResult
	err := c.CallInto(ctx, hostapi.MethodSessionListSkills, hostapi.WireSessionIDParams{SessionID: sessionID}, &out)
	return out.Skills, err
}

// SkillDetail fetches one skill's body and argument slots (session.skillDetail).
func (c *Client) SkillDetail(ctx context.Context, sessionID, name string) (hostapi.WireSkillInfo, error) {
	var out hostapi.WireSkillDetailResult
	err := c.CallInto(ctx, hostapi.MethodSessionSkillDetail, hostapi.WireSkillDetailParams{
		SessionID: sessionID,
		Name:      name,
	}, &out)
	return out.Skill, err
}

// ComposePrompt renders a prompt with skill selections expanded
// (session.composePrompt). It is a pure computation on the host; no image path
// is read.
func (c *Client) ComposePrompt(ctx context.Context, params hostapi.WireComposePromptParams) (hostapi.WireComposedPrompt, error) {
	var out hostapi.WireComposedPrompt
	err := c.CallInto(ctx, hostapi.MethodSessionComposePrompt, params, &out)
	return out, err
}

// FetchModels refreshes the session's selectable model catalog
// (session.fetchModels).
func (c *Client) FetchModels(ctx context.Context, sessionID string) (hostapi.WireFetchResult, error) {
	var out hostapi.WireFetchResult
	err := c.CallInto(ctx, hostapi.MethodSessionFetchModels, hostapi.WireSessionIDParams{SessionID: sessionID}, &out)
	return out, err
}

// IssueEventTicket mints a short-lived event ticket for one subscription
// (host.issueEventTicket). The ticket is a bearer credential and is never
// logged by the client.
func (c *Client) IssueEventTicket(ctx context.Context, params hostapi.WireEventTicketParams) (hostapi.WireEventTicket, error) {
	var out hostapi.WireEventTicket
	err := c.CallInto(ctx, hostapi.MethodHostIssueEventTicket, params, &out)
	return out, err
}

// IssueToken mints a dynamic capability token (host.issueToken, §4.3, §5.4).
// The host grants the intersection of the requested capabilities with the
// caller's own, refuses role escalation, and scopes `sessionIds` to sessions
// the caller can already reach; the result carries the token value and its
// expiry. The value is a bearer credential: the client never logs it, and the
// caller is responsible for handing it to whatever needs it.
func (c *Client) IssueToken(ctx context.Context, params hostapi.WireIssueTokenParams) (hostapi.WireIssueTokenResult, error) {
	var out hostapi.WireIssueTokenResult
	err := c.CallInto(ctx, hostapi.MethodHostIssueToken, params, &out)
	return out, err
}
