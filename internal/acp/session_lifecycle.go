// This file implements the session lifecycle methods of spec-acp-osc §3.4,
// §3.12, §4.2 and §4.4: session/load (an inactive session's history is replayed
// before its event pump exists, an active one's behind the emit gate),
// session/resume (no replay, MCP snapshot consistency), session/list (store
// rows overlaid with the live sessions, key-cursor paging), session/set_title
// (normalized, persisted before the response) and session/delete (an active
// session is closed before its file goes).
//
// The handlers only validate, locate and sequence; the session state machine
// lives in session.go and the history translation in replay.go. Every path
// answers with an *jsonrpc.Error built in errors.go, so the codes match the
// unified table of spec §3.1: -32602 for a bad id, cwd, cursor, title or MCP
// definition, -32002 (with data.sessionId) for an unknown session, -32900 for
// a busy lifecycle state or a non-quiescent host, and -32800 when a
// session/load or session/resume is cancelled or closed while it runs.
package acp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/roberChen/pigo/internal/agentcore"
	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/diag"
	"github.com/roberChen/pigo/internal/jsonrpc"
	"github.com/roberChen/pigo/internal/mcp"
	sessionstore "github.com/roberChen/pigo/internal/session"
)

// maxSessionTitleRunes is the session/set_title length cap (spec §3.12).
const maxSessionTitleRunes = 200

// maxListTitleRunes is the preview length session/list shows when a session
// has no stored title (spec §3.12: "约 80 runes").
const maxListTitleRunes = 80

// ---------------------------------------------------------------------------
// shared request validation (spec §3.4, §4.4)
// ---------------------------------------------------------------------------

// validateSeedFields rejects the three capability-gated request fields that
// session/new, session/load and session/resume accept only empty (spec §3.4,
// §3.11): a non-empty additionalDirectories, a non-empty systemPrompt and a
// non-empty initial configOptions.
func validateSeedFields(addDirs []string, sysPrompt *SystemPromptConfig, configOptions []InitialSessionConfigOption) error {
	if len(configOptions) > 0 {
		return errInvalidParams("initial configOptions are not supported (pigo does not implement session/options)")
	}
	if sp := sysPrompt; sp != nil && (strings.TrimSpace(sp.Mode) != "" || strings.TrimSpace(sp.Content) != "") {
		return errInvalidParams("systemPrompt is not supported yet")
	}
	if len(addDirs) > 0 {
		return errInvalidParams("additionalDirectories is not supported yet")
	}
	return nil
}

// loadTarget is the validated target of one session/load or session/resume.
type loadTarget struct {
	id      string
	cwd     string
	servers []mcp.ServerConfig
}

// parseLoadTarget validates the arguments session/load and session/resume share
// (spec §3.4): the session id syntax (§4.5), the cwd (absolute, existing
// directory, cleaned) and the client MCP definitions (§4.4).
func (s *Server) parseLoadTarget(sessionID, rawCwd string, mcpServers []MCPServer) (loadTarget, error) {
	id := strings.TrimSpace(sessionID)
	if id == "" {
		return loadTarget{}, errInvalidParams("sessionId is required")
	}
	if err := sessionstore.ValidateID(id); err != nil {
		return loadTarget{}, errInvalidParams("invalid sessionId: %s", err.Error())
	}
	cwd, err := validateCwd(rawCwd)
	if err != nil {
		return loadTarget{}, err
	}
	servers, err := convertMCPServers(mcpServers)
	if err != nil {
		return loadTarget{}, err
	}
	return loadTarget{id: id, cwd: cwd, servers: servers}, nil
}

// persistedHeader reads one session header from the shared store. found is
// false when there is no such persisted session; err is a real read failure (a
// corrupt or foreign file, or a store that cannot be opened), which callers
// answer as an internal error rather than pretending the session is unknown.
func (s *Server) persistedHeader(id string) (hdr sessionstore.SessionHeader, found bool, err error) {
	store := s.ensureStore()
	if store == nil {
		return sessionstore.SessionHeader{}, false, errors.New("no session store")
	}
	hdr, err = store.LoadHeader(id)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return sessionstore.SessionHeader{}, false, nil
		}
		return sessionstore.SessionHeader{}, false, err
	}
	return hdr, true, nil
}

// locateLoadTarget resolves the session a session/load or session/resume names
// (spec §3.4): the live session when it is in memory, or the persisted header
// when it is not. The shared errors are answered here: an unknown session is
// -32002 with data.sessionId, a sub-agent transcript is -32602, and a stored
// cwd that does not match the request is -32602. An old session whose header has
// no cwd accepts the request cwd (the host adopts it on resume, §3.4).
func (s *Server) locateLoadTarget(target loadTarget) (live *session, err error) {
	if live = s.findSession(target.id); live != nil {
		return live, nil
	}
	hdr, found, herr := s.persistedHeader(target.id)
	if herr != nil {
		diag.Diagf("acp: cannot read the header of session %s: %v", target.id, herr)
		return nil, errInternal(fmt.Sprintf("cannot read session %s: %v", target.id, herr))
	}
	if !found {
		return nil, errResourceNotFound(target.id)
	}
	if hdr.IsSubAgent() {
		return nil, errSubAgentSession(target.id)
	}
	if hdr.Cwd != "" && filepath.Clean(hdr.Cwd) != target.cwd {
		return nil, errInvalidParams("cwd %q does not match the session's recorded cwd %q", target.cwd, hdr.Cwd)
	}
	return nil, nil
}

// claimLoadPlaceholder installs a loading placeholder for target.id so
// concurrent requests see a busy session instead of a missing one (spec §3.4).
// It reports false when a session with that id is already in the table.
func (s *Server) claimLoadPlaceholder(target loadTarget) (*session, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.sessions[target.id]; exists {
		return nil, false
	}
	sess := newSession(s, target.id, target.cwd)
	s.sessions[target.id] = sess
	return sess, true
}

// liveSessions snapshots the session table so the caller can read each session
// without holding the server lock.
func (s *Server) liveSessions() []*session {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*session, 0, len(s.sessions))
	for _, sess := range s.sessions {
		out = append(out, sess)
	}
	return out
}

// closeGracefully closes a host this handler still owns (a load or resume that
// never published it), bounded by the server's close grace. The error is only a
// diagnostic: the request is already being answered as cancelled.
func (s *Server) closeGracefully(host agenthost.Host) {
	if host == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), s.closeGrace)
	defer cancel()
	if err := host.Close(ctx); err != nil {
		diag.Diagf("acp: closing an unpublished session host: %v", err)
	}
}

// ---------------------------------------------------------------------------
// session/load (spec §3.4, §3.7, §4.2)
// ---------------------------------------------------------------------------

// handleSessionLoad replays a session's persisted history before answering
// (spec §3.4, §3.7). A session that is live is replayed in place behind the
// emit gate; one that is only on disk is rebuilt into a loading placeholder,
// its history is written before the event pump exists, and only then is it
// published as an idle session.
func (s *Server) handleSessionLoad(ctx context.Context, req jsonrpc.InboundRequest) (any, error) {
	var params LoadSessionRequest
	if err := decodeParams(req.Params, &params); err != nil {
		return nil, err
	}
	if err := validateSeedFields(params.AdditionalDirectories, params.SystemPrompt, params.ConfigOptions); err != nil {
		return nil, err
	}
	target, err := s.parseLoadTarget(params.SessionID, params.Cwd, params.MCPServers)
	if err != nil {
		return nil, err
	}
	// Two passes at most: if a concurrent request creates the session between
	// the lookup and the placeholder claim, the second pass finds it live.
	for attempt := 0; attempt < 2; attempt++ {
		live, lerr := s.locateLoadTarget(target)
		if lerr != nil {
			return nil, lerr
		}
		if live != nil {
			return s.loadActiveSession(ctx, live, target)
		}
		sess, ok := s.claimLoadPlaceholder(target)
		if !ok {
			continue
		}
		return s.runInactiveLoad(ctx, sess, target)
	}
	return nil, errSessionBusy("session %s is being opened", target.id)
}

// loadActiveSession replays an existing session's history without rebuilding
// its host (spec §4.2, R3-02): the emit gate pauses session/update writes while
// the live event pump keeps consuming host events into the buffer, the history
// is written under the paused gate, and the buffered frames are flushed in
// order afterwards. A live frame arriving during the replay means the host was
// not really idle: the buffered frames are flushed, the session stays idle and
// the load answers -32900 (the running turn is left alone).
func (s *Server) loadActiveSession(ctx context.Context, sess *session, target loadTarget) (any, error) {
	replayCtx, cancel := context.WithCancel(ctx)
	host, rpcErr := sess.enterActiveReplay(replayCtx, cancel, target.servers)
	if rpcErr != nil {
		cancel()
		return nil, rpcErr
	}
	err := sess.replayActive(replayCtx, func() agentcore.MessageList {
		return host.HistorySnapshot().History
	})
	cancel()
	switch {
	case err == nil:
		return LoadSessionResponse{Modes: sess.modeState(), ConfigOptions: sess.configOptions(ctx)}, nil
	case errors.Is(err, errReplayBusy):
		return nil, errSessionBusy("session %s is busy: live updates arrived during the history replay", sess.id)
	case errors.Is(err, errReplayClosed), isContextError(err):
		return nil, errRequestCancelled()
	default:
		return nil, asRPCError(err)
	}
}

// enterActiveReplay checks the active-session quiescence rules of spec §3.4 /
// §4.2 and moves an idle session to the replaying state. The replay's context
// becomes the session's build context, so a concurrent close (or this request's
// $/cancel_request) aborts the replay. On success the caller owns the returned
// host and runs replayActive, which also decides the idle/busy outcome; every
// other path answers an ACP error and changes nothing.
func (s *session) enterActiveReplay(ctx context.Context, cancel context.CancelFunc, servers []mcp.ServerConfig) (agenthost.Host, error) {
	s.lifeMu.Lock()
	if s.state != stateIdle {
		s.lifeMu.Unlock()
		return nil, errSessionBusy("session %s is busy", s.id)
	}
	s.promptMu.Lock()
	queued := len(s.promptQueue) > 0 || s.promptActive != nil
	s.promptMu.Unlock()
	if queued {
		s.lifeMu.Unlock()
		return nil, errSessionBusy("session %s has a prompt queued or in flight", s.id)
	}
	host := s.host
	if host == nil {
		s.lifeMu.Unlock()
		return nil, errSessionBusy("session %s has no host", s.id)
	}
	// A non-empty mcpServers list must be the list the session was started
	// with; an empty one keeps the snapshot as it is (spec §4.4).
	if len(servers) > 0 && !equalMCPSnapshots(canonicalMCPSnapshot(servers), s.mcpSnapshot) {
		s.lifeMu.Unlock()
		return nil, errInvalidParams("mcpServers cannot replace the client MCP servers of an active session")
	}
	if hostBusy(host) {
		s.lifeMu.Unlock()
		return nil, errSessionBusy("session %s is busy", s.id)
	}
	s.state = stateReplaying
	s.buildCtx, s.buildCancel = ctx, cancel
	s.lifeMu.Unlock()
	return host, nil
}

// hostBusy reports whether the host is doing anything that a history replay
// must not interleave with (spec §3.4): a run, a shell command, a maintenance
// gate, a reload or a background sub-agent. It reads only the derived snapshot
// predicates, never the display-only Operation.
func hostBusy(host agenthost.Host) bool {
	snap := host.Snapshot()
	if snap.Busy || snap.Running || snap.ShellBusy || snap.Gate.Active || snap.Reload.InProgress {
		return true
	}
	subAgents, _ := host.SubAgentsSnapshot()
	return len(subAgents) > 0
}

// runInactiveLoad drives a session that was not in memory through the inactive
// load of spec §3.4/§3.7: build the host, replay the history before the event
// pump exists, then publish the session as idle and start the pump. Every
// failure path tears the placeholder down and, when the close path did not take
// the host over, closes it.
func (s *Server) runInactiveLoad(ctx context.Context, sess *session, target loadTarget) (any, error) {
	host, buildCtx, cancel, rpcErr := s.buildInactiveHost(ctx, sess, target)
	if rpcErr != nil {
		return nil, rpcErr
	}
	defer cancel()

	if !sess.beginReplay(host) {
		// A concurrent close took the placeholder while the factory ran: the
		// host was never published, so it is this handler's to close, and the
		// close path is waiting on the placeholder.
		s.closeGracefully(host)
		sess.failLoad()
		return nil, errRequestCancelled()
	}
	// The history is written before the event pump exists, so a new host event
	// can never interleave with it (spec §3.7).
	if rerr := sess.replayHistory(buildCtx, host.HistorySnapshot().History); rerr != nil {
		if own := sess.abortInactiveLoad(); own {
			s.closeGracefully(host)
		}
		return nil, errRequestCancelled()
	}
	if !sess.serveAfterReplay() {
		// A close took over in the last instant: it owns the host from here.
		sess.abandonReplay()
		return nil, errRequestCancelled()
	}
	sess.setBuildContext(nil, nil)
	return LoadSessionResponse{Modes: sess.modeState(), ConfigOptions: sess.configOptions(ctx)}, nil
}

// buildInactiveHost runs the host factory for a loading placeholder of an
// inactive session/load or session/resume (spec §3.4, §4.1). On failure it tears
// the placeholder down and returns the ACP error to answer; on success it
// returns the host and the build context a load's replay must honour (a close
// or $/cancel_request cancels it).
func (s *Server) buildInactiveHost(ctx context.Context, sess *session, target loadTarget) (agenthost.Host, context.Context, context.CancelFunc, error) {
	if conn := s.currentConn(); conn != nil {
		// The session was created after Serve wired the connection in a test
		// that injects one; keep them the same object.
		sess.conn = conn
	}
	sess.setMCPSnapshot(target.servers)

	buildCtx, buildCancel := context.WithCancel(ctx)
	sess.setBuildContext(buildCtx, buildCancel)

	host, err := s.callFactory(buildCtx, HostRequest{
		SessionID:  target.id,
		Resume:     true,
		Cwd:        target.cwd,
		MCPServers: target.servers,
		ReadOnly:   s.opts.ReadOnly,
		Approver:   &acpApprover{sess: sess},
		Prompter:   &acpPrompter{sess: sess},
	})
	if err != nil {
		// Classify the failure before cancelling the build context: a request
		// cancellation is what the client hears as -32800, anything else is an
		// assembly failure (-32603).
		cancelled := buildCtx.Err() != nil
		sess.abortInactiveLoad()
		buildCancel()
		if cancelled || isContextError(err) {
			return nil, nil, nil, errRequestCancelled()
		}
		return nil, nil, nil, errInternal(fmt.Sprintf("session assembly failed: %v", err))
	}
	return host, buildCtx, buildCancel, nil
}

// abortInactiveLoad tears the loading placeholder of an inactive load/resume
// down after a failure or cancellation. It reports whether this handler still
// owns the host it built: when a concurrent close already took the session over
// (state closing/closed) the close path owns it and only the bookkeeping is
// released; otherwise the placeholder is closed and leaves the session table.
func (s *session) abortInactiveLoad() (ownHost bool) {
	s.lifeMu.Lock()
	state, host := s.state, s.host
	mine := state == stateLoading || state == stateReplaying
	// A close that took the *placeholder* (state closing, no host yet) only
	// cancels the build and waits for loadingDone; it never removes the session
	// table entry, so that teardown is still this handler's (spec §3.4). A close
	// that took a replaying session owns the host and the entry itself.
	placeholderClose := state == stateClosing && host == nil
	teardown := mine || placeholderClose
	if teardown {
		s.state = stateClosed
	}
	s.buildCtx, s.buildCancel = nil, nil
	s.lifeMu.Unlock()
	if teardown {
		s.server.removeSession(s.id, s)
	}
	// finishPump + closeLoadingDone: whatever a concurrent close is waiting on
	// (the pump of a replay that never started, the placeholder of a build that
	// ended) is released.
	s.abandonReplay()
	return mine
}

// ---------------------------------------------------------------------------
// session/resume (spec §3.4, §4.4)
// ---------------------------------------------------------------------------

// handleSessionResume resumes a session without replaying its history
// (spec §3.4). A live session answers its current modes and configOptions after
// checking that a non-empty mcpServers list matches the servers it was started
// with (§4.4); a persisted one is rebuilt and published without a replay.
func (s *Server) handleSessionResume(ctx context.Context, req jsonrpc.InboundRequest) (any, error) {
	var params ResumeSessionRequest
	if err := decodeParams(req.Params, &params); err != nil {
		return nil, err
	}
	if err := validateSeedFields(params.AdditionalDirectories, params.SystemPrompt, params.ConfigOptions); err != nil {
		return nil, err
	}
	target, err := s.parseLoadTarget(params.SessionID, params.Cwd, params.MCPServers)
	if err != nil {
		return nil, err
	}
	for attempt := 0; attempt < 2; attempt++ {
		live, lerr := s.locateLoadTarget(target)
		if lerr != nil {
			return nil, lerr
		}
		if live != nil {
			if rpcErr := live.enterActiveResume(target.servers); rpcErr != nil {
				return nil, rpcErr
			}
			return ResumeSessionResponse{Modes: live.modeState(), ConfigOptions: live.configOptions(ctx)}, nil
		}
		sess, ok := s.claimLoadPlaceholder(target)
		if !ok {
			continue
		}
		return s.runInactiveResume(ctx, sess, target)
	}
	return nil, errSessionBusy("session %s is being opened", target.id)
}

// enterActiveResume applies the active-session rules of session/resume
// (spec §3.4, §4.2): loading/replaying/closing are busy (-32900), idle/running
// with no queued prompt is allowed, and a non-empty mcpServers list must match
// the snapshot the session was started with (an empty one keeps it as it is).
func (s *session) enterActiveResume(servers []mcp.ServerConfig) error {
	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()
	switch s.state {
	case stateLoading, stateReplaying, stateClosing:
		return errSessionBusy("session %s is busy", s.id)
	case stateClosed:
		return errResourceNotFound(s.id)
	}
	s.promptMu.Lock()
	queued := len(s.promptQueue) > 0
	s.promptMu.Unlock()
	if queued {
		return errSessionBusy("session %s has queued prompts", s.id)
	}
	if len(servers) > 0 && !equalMCPSnapshots(canonicalMCPSnapshot(servers), s.mcpSnapshot) {
		return errInvalidParams("mcpServers do not match the client MCP servers this active session was started with")
	}
	return nil
}

// runInactiveResume rebuilds a persisted session and publishes it without a
// history replay (spec §3.4): the host is built, the event pump starts and the
// session becomes idle. Client MCP servers are not persisted in the JSONL, so a
// session resumed in a new process only has the servers this request names
// (and the global config.toml/pigorc ones otherwise).
func (s *Server) runInactiveResume(ctx context.Context, sess *session, target loadTarget) (any, error) {
	host, _, cancel, rpcErr := s.buildInactiveHost(ctx, sess, target)
	if rpcErr != nil {
		return nil, rpcErr
	}
	defer cancel()
	if !sess.completeLoad(host) {
		// A concurrent close took the placeholder while the factory ran: close
		// what was built and answer -32800, like session/new.
		s.closeGracefully(host)
		sess.failLoad()
		return nil, errRequestCancelled()
	}
	sess.setBuildContext(nil, nil)
	return ResumeSessionResponse{Modes: sess.modeState(), ConfigOptions: sess.configOptions(ctx)}, nil
}

// ---------------------------------------------------------------------------
// session/list (spec §3.12)
// ---------------------------------------------------------------------------

// listRow is one session/list candidate before ordering and paging.
type listRow struct {
	id        string
	cwd       string
	title     string
	preview   string
	updatedAt time.Time
}

// handleSessionList lists the resumable sessions: the store's rows with the
// live sessions overlaid on top (spec §3.12). A session whose header has no cwd
// is skipped unless it is live (a row must carry an absolute cwd), sub-agent
// transcripts never appear, and rows are ordered by (UpdatedAt desc, SessionID
// desc) so the opaque cursor can page through them stably.
func (s *Server) handleSessionList(req jsonrpc.InboundRequest) (any, error) {
	var params ListSessionsRequest
	if err := decodeParams(req.Params, &params); err != nil {
		return nil, err
	}
	cwdFilter := ""
	if raw := strings.TrimSpace(params.Cwd); raw != "" {
		if !filepath.IsAbs(raw) {
			return nil, errInvalidParams("cwd %q is not an absolute path", raw)
		}
		cwdFilter = filepath.Clean(raw)
	}
	cursorTime, cursorID, hasCursor, err := decodeListCursor(params.Cursor)
	if err != nil {
		return nil, err
	}

	rows := make(map[string]*listRow)
	if store := s.ensureStore(); store != nil {
		summaries, serr := store.Summaries(0)
		if serr != nil {
			diag.Diagf("acp: session/list cannot read the session store: %v", serr)
			return nil, errInternal("cannot read the session store")
		}
		for _, sum := range summaries {
			h := sum.Header
			if h.IsSubAgent() {
				// A sub-agent transcript is not an ACP session.
				continue
			}
			// A persisted session is kept even when its header records no cwd:
			// a live session whose header has none still owns this row, and its
			// stored title, preview and UpdatedAt are what the listing must
			// report (only the live overlay supplies its cwd). Rows that stay
			// cwd-less are dropped after the overlay, before filtering — the
			// row's cwd is required to be an absolute path (spec §3.12).
			rows[h.ID] = &listRow{
				id:        h.ID,
				cwd:       h.Cwd,
				title:     h.Title,
				preview:   sum.Preview,
				updatedAt: h.UpdatedAt,
			}
		}
	} else {
		diag.Diagf("acp: session/list has no session store; listing live sessions only")
	}

	// Overlay the live sessions: loading/replaying are not ready and closing is
	// on its way out, so only idle/running are listed (spec §3.12) — and a live
	// session in any other state also hides its persisted row, because the
	// session is not serviceable whatever is on disk.
	for _, sess := range s.liveSessions() {
		l := sess.listingSnapshot()
		if l.state != stateIdle && l.state != stateRunning {
			delete(rows, sess.id)
			continue
		}
		row := rows[sess.id]
		if row == nil {
			// A session that has not been persisted yet: its updatedAt is the
			// immutable creation time captured when it was created, never the
			// request time, so a cursor key stays stable across pages.
			row = &listRow{id: sess.id, updatedAt: l.createdAt}
			rows[sess.id] = row
		}
		// The live values win on an id collision (active first, spec §3.12).
		row.cwd = l.cwd
		if l.title != "" {
			row.title = l.title
		}
		if l.firstPrompt != "" {
			row.preview = l.firstPrompt
		}
	}

	list := make([]*listRow, 0, len(rows))
	for _, r := range rows {
		if r.cwd == "" {
			// A row must carry an absolute cwd (spec §3.12). A persisted session
			// whose header records none is only listable through the live
			// overlay above, which fills the live cwd in; a legacy file that is
			// not live stays invisible.
			continue
		}
		if cwdFilter != "" && filepath.Clean(r.cwd) != cwdFilter {
			continue
		}
		list = append(list, r)
	}
	sort.Slice(list, func(i, j int) bool {
		if !list[i].updatedAt.Equal(list[j].updatedAt) {
			return list[i].updatedAt.After(list[j].updatedAt)
		}
		return list[i].id > list[j].id
	})

	// The cursor is a key, not a "first page" flag: a cursor whose updatedAt is
	// the zero time is still a cursor and pages strictly below that key.
	if hasCursor {
		after := list[:0]
		for _, r := range list {
			if rowBeforeCursor(r, cursorTime, cursorID) {
				after = append(after, r)
			}
		}
		list = after
	}

	resp := ListSessionsResponse{Sessions: make([]SessionInfo, 0, SessionListPageSize)}
	page := list
	if len(page) > SessionListPageSize {
		page = page[:SessionListPageSize]
	}
	for _, r := range page {
		resp.Sessions = append(resp.Sessions, SessionInfo{
			SessionID: r.id,
			Cwd:       r.cwd,
			Title:     listRowTitle(r.title, r.preview),
			UpdatedAt: r.updatedAt.UTC().Format(time.RFC3339Nano),
		})
	}
	if len(list) > SessionListPageSize {
		last := page[len(page)-1]
		resp.NextCursor = encodeListCursor(last.updatedAt, last.id)
	}
	return resp, nil
}

// listRowTitle picks the title a session/list row shows: the stored title when
// there is one, otherwise the first line of the prompt preview cut to about 80
// runes (spec §3.12). Empty means the member is omitted.
func listRowTitle(title, preview string) string {
	if t := collapseInline(title); t != "" {
		return t
	}
	return truncateRunes(collapseInline(preview), maxListTitleRunes)
}

// rowBeforeCursor reports whether r sorts strictly after the cursor row in the
// (UpdatedAt desc, SessionID desc) order, i.e. whether it belongs on the page
// the cursor names.
func rowBeforeCursor(r *listRow, cursorTime time.Time, cursorID string) bool {
	if !r.updatedAt.Equal(cursorTime) {
		return r.updatedAt.Before(cursorTime)
	}
	return r.id < cursorID
}

// encodeListCursor renders the opaque session/list cursor (spec §3.12): the
// unpadded base64url of the ListCursor JSON naming the last row of the page.
func encodeListCursor(updatedAt time.Time, sessionID string) string {
	raw, err := json.Marshal(ListCursor{
		UpdatedAt: updatedAt.UTC().Format(time.RFC3339Nano),
		SessionID: sessionID,
	})
	if err != nil {
		// Two strings always marshal; this branch only guards a future change.
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

// decodeListCursor decodes a session/list cursor. It returns the cursor's sort
// key (updatedAt, sessionId) plus hasCursor, which says whether a cursor was
// supplied at all: an empty cursor (hasCursor false) names the first page,
// while a valid non-empty cursor is a key even when its updatedAt is the zero
// time — the zero time is simply the smallest key of the (updatedAt desc,
// sessionId desc) order, so treating it as "no cursor" would restart at page 1
// forever. Existence and the key are therefore separate facts, and presence is
// never inferred from cursorID != "". Every malformed shape is InvalidParams:
// undecodable base64url, invalid JSON, a missing member, an updatedAt that is
// not RFC 3339 with nanoseconds, or a sessionId that is not a safe session id.
func decodeListCursor(raw string) (time.Time, string, bool, error) {
	cursor := strings.TrimSpace(raw)
	if cursor == "" {
		return time.Time{}, "", false, nil
	}
	decoded, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return time.Time{}, "", false, errInvalidParams("invalid cursor")
	}
	var payload ListCursor
	if err := json.Unmarshal(decoded, &payload); err != nil {
		return time.Time{}, "", false, errInvalidParams("invalid cursor")
	}
	if strings.TrimSpace(payload.UpdatedAt) == "" || strings.TrimSpace(payload.SessionID) == "" {
		return time.Time{}, "", false, errInvalidParams("invalid cursor")
	}
	at, err := time.Parse(time.RFC3339Nano, payload.UpdatedAt)
	if err != nil {
		return time.Time{}, "", false, errInvalidParams("invalid cursor")
	}
	if err := sessionstore.ValidateID(payload.SessionID); err != nil {
		return time.Time{}, "", false, errInvalidParams("invalid cursor")
	}
	return at, payload.SessionID, true, nil
}

// ---------------------------------------------------------------------------
// session/set_title (spec §3.12, §4.5)
// ---------------------------------------------------------------------------

// normalizeTitle applies the session/set_title normalization of spec §3.12:
// control characters are dropped, whitespace (newlines and tabs included) is
// collapsed to single spaces, the ends are trimmed and the result is capped at
// 200 runes. The caller rejects an empty result with InvalidParams — a title
// can be replaced but never cleared.
func normalizeTitle(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	pendingSpace := false
	for _, r := range raw {
		switch {
		case unicode.IsSpace(r):
			pendingSpace = true
		case unicode.IsControl(r):
			// A control character that is not whitespace is dropped entirely.
		default:
			if pendingSpace && b.Len() > 0 {
				b.WriteByte(' ')
			}
			pendingSpace = false
			b.WriteRune(r)
		}
	}
	// Truncation can land on the space before a cut; trim once more so a stored
	// title never ends with a blank.
	return strings.TrimSpace(truncateRunes(b.String(), maxSessionTitleRunes))
}

// handleSessionSetTitle renames a session (spec §3.12, §4.5): the title is
// normalized, persisted synchronously (a header-only seed file for a fresh
// session, an in-place rename otherwise) and only then echoed back. A busy
// lifecycle state is -32900; a rename never changes UpdatedAt.
func (s *Server) handleSessionSetTitle(req jsonrpc.InboundRequest) (any, error) {
	var params SetSessionTitleRequest
	if err := decodeParams(req.Params, &params); err != nil {
		return nil, err
	}
	id := strings.TrimSpace(params.SessionID)
	if id == "" {
		return nil, errInvalidParams("sessionId is required")
	}
	if err := sessionstore.ValidateID(id); err != nil {
		return nil, errInvalidParams("invalid sessionId: %s", err.Error())
	}
	title := normalizeTitle(params.Title)
	if title == "" {
		return nil, errInvalidParams("title must not be empty")
	}
	if sess := s.findSession(id); sess != nil {
		return s.setTitleActive(sess, title)
	}
	return s.setTitlePersisted(id, title)
}

// setTitleActive renames a session that is live in memory (spec §3.12): a
// session with a file is renamed in place, a fresh one gets a header-only seed
// file so the rename is on disk before the response returns. The in-memory
// title override is updated only after the store accepted the write.
func (s *Server) setTitleActive(sess *session, title string) (any, error) {
	sess.lifeMu.Lock()
	state := sess.state
	host := sess.host
	sess.lifeMu.Unlock()
	switch state {
	case stateLoading, stateReplaying, stateClosing:
		return nil, errSessionBusy("session %s is busy", sess.id)
	case stateClosed:
		return s.setTitlePersisted(sess.id, title)
	}
	store := s.ensureStore()
	if store == nil {
		return nil, errInternal("the session store is unavailable")
	}

	var err error
	if store.Exists(sess.id) {
		err = store.SetTitle(sess.id, title)
	} else {
		err = store.SetTitleSeed(sess.seedHeader(host, title), title)
	}
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, errResourceNotFound(sess.id)
		}
		diag.Diagf("acp: session %s: set_title failed: %v", sess.id, err)
		return nil, errInternal("cannot persist the session title")
	}
	sess.setTitle(title)
	return SetSessionTitleResponse{Title: title}, nil
}

// setTitlePersisted renames a session that is only on disk (spec §3.12): the
// store's read-modify-write keeps the header, tree and UpdatedAt intact.
func (s *Server) setTitlePersisted(id, title string) (any, error) {
	store := s.ensureStore()
	if store == nil {
		return nil, errInternal("the session store is unavailable")
	}
	hdr, found, err := s.persistedHeader(id)
	if err != nil {
		diag.Diagf("acp: cannot read the header of session %s: %v", id, err)
		return nil, errInternal(fmt.Sprintf("cannot read session %s: %v", id, err))
	}
	if !found {
		return nil, errResourceNotFound(id)
	}
	if hdr.IsSubAgent() {
		return nil, errSubAgentSession(id)
	}
	if err := store.SetTitle(id, title); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, errResourceNotFound(id)
		}
		diag.Diagf("acp: session %s: set_title failed: %v", id, err)
		return nil, errInternal("cannot persist the session title")
	}
	return SetSessionTitleResponse{Title: title}, nil
}

// seedHeader builds the header a rename seeds for a live session that has no
// file yet (spec §3.12): the session's identity, creation time and cwd plus the
// model/provider the host reports. CreatedAt and UpdatedAt are always the ACP
// session's immutable creation time (s.createdAt, captured once when the
// session was created and never moved by a rename), so the row's session/list
// sort key — and its cursor key — stays put. The host's SessionInfo timestamps
// are the agenthost assembly time, a few milliseconds later; adopting them
// here would shift the key the moment a client renames the session. The host
// snapshot therefore only fills Model and Provider. SystemPrompt is not part of
// the host snapshot, so it stays empty. SetTitleSeed writes this header only
// when the file does not exist — an existing file keeps its real header and
// tree.
func (s *session) seedHeader(host agenthost.Host, title string) sessionstore.SessionHeader {
	hdr := sessionstore.SessionHeader{
		ID:        s.id,
		CreatedAt: s.createdAt,
		UpdatedAt: s.createdAt,
		Cwd:       s.cwd,
		Title:     title,
	}
	if host != nil {
		snap := host.Snapshot()
		hdr.Model = snap.Model.ID
		hdr.Provider = snap.Model.Provider
	}
	return hdr
}

// ---------------------------------------------------------------------------
// session/delete (spec §3.4, §3.12)
// ---------------------------------------------------------------------------

// handleSessionDelete deletes a session (spec §3.4): an active session is
// closed first and only a successful close lets its file go; a session that is
// only on disk is removed directly; an unknown or already-deleted session is an
// idempotent success. Only the target file is deleted — sub-agent transcripts
// are never cascaded, and a sub-agent id is not addressable (-32602).
func (s *Server) handleSessionDelete(req jsonrpc.InboundRequest) (any, error) {
	var params SessionIDParams
	if err := decodeParams(req.Params, &params); err != nil {
		return nil, err
	}
	id := strings.TrimSpace(params.SessionID)
	if id == "" {
		return nil, errInvalidParams("sessionId is required")
	}
	if err := sessionstore.ValidateID(id); err != nil {
		return nil, errInvalidParams("invalid sessionId: %s", err.Error())
	}
	if sess := s.findSession(id); sess != nil {
		if err := sess.closeSession(); err != nil {
			return nil, mapCloseError(err)
		}
	} else if s.isSubAgentTranscript(id) {
		return nil, errSubAgentSession(id)
	}
	store := s.ensureStore()
	if store == nil {
		return nil, errInternal("the session store is unavailable")
	}
	if err := store.Delete(id); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// Already gone, or never persisted: deleting is idempotent.
			return DeleteSessionResponse{}, nil
		}
		diag.Diagf("acp: session %s: delete failed: %v", id, err)
		return nil, errInternal("cannot delete the session file")
	}
	return DeleteSessionResponse{}, nil
}
