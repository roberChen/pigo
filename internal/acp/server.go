// This file implements the ACP server (spec-acp-osc §3.1–§3.4, §4.1, §4.4): the
// jsonrpc connection wiring, the initialize handshake and capability
// negotiation, the inbound request dispatch (session/new, session/prompt,
// session/set_mode, session/set_config_option, session/close, the lifecycle
// methods in session_lifecycle.go, and the honest -32601 answers for everything
// else), the inbound notification handling (session/cancel and
// $/cancel_request) and the shutdown sweep.
//
// One connection carries any number of sessions, keyed by sessionId. The
// server never owns a session's state machine — it only routes by id, maps the
// incoming JSON-RPC shape onto the session methods, and turns their errors into
// protocol codes (errors.go).
package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/roberChen/pigo/internal/agenthost"
	"github.com/roberChen/pigo/internal/diag"
	"github.com/roberChen/pigo/internal/jsonrpc"
	"github.com/roberChen/pigo/internal/mcp"
	sessionstore "github.com/roberChen/pigo/internal/session"
)

// maxLineBytes is the inbound line cap of the ACP connection (spec-acp-osc
// §3.1): 64 MiB instead of the 16 MiB default, because a prompt can carry
// base64-inlined images and a session/load replay can carry a long history. An
// overlong line is fatal: jsonrpc.Conn answers -32700 and shuts the connection
// down rather than truncating a message.
const maxLineBytes = 64 << 20

// Server is one ACP stdio server: one connection, one session table. It is
// built with NewServer and driven by Serve.
type Server struct {
	opts       Options
	closeGrace time.Duration

	// conn is the live connection. It is set by Serve before the read loop
	// starts and read by session goroutines afterwards; sessions only ever call
	// Notify/BeginCall on it, which are safe for concurrent use.
	conn *jsonrpc.Conn

	mu           sync.Mutex
	initialized  bool
	clientCaps   ClientCapabilities
	sessions     map[string]*session
	closedIDs    map[string]struct{}
	store        *sessionstore.Store
	storeChecked bool
	// promptArrivals maps a session/prompt arrival ticket to the session its
	// handler will join, so the ticket can be released even when the request
	// turns out to be malformed or its session vanishes (spec §3.5 step 2).
	// Guarded by mu; lock order mu → session.arrivalMu.
	promptArrivals map[uint64]*session
}

// NewServer builds an ACP server for one connection.
func NewServer(opts Options) (*Server, error) {
	if opts.Factory == nil {
		return nil, errors.New("acp: Options.Factory is required")
	}
	if opts.Version == "" {
		opts.Version = "dev"
	}
	return &Server{
		opts:           opts,
		closeGrace:     opts.effectiveCloseGrace(),
		sessions:       make(map[string]*session),
		closedIDs:      make(map[string]struct{}),
		store:          opts.Store,
		promptArrivals: make(map[uint64]*session),
	}, nil
}

// Run builds a server and serves it until the connection ends, then shuts every
// session down. It is the whole life of a `pigo acp` process (spec §5): a
// returned error is a startup failure reported on stderr, and nil is exit 0.
func Run(ctx context.Context, opts Options, in io.Reader, out io.Writer) error {
	srv, err := NewServer(opts)
	if err != nil {
		return err
	}
	return srv.Serve(ctx, in, out)
}

// Serve runs the connection until the peer closes stdin, the context is
// cancelled or the transport fails, then closes every session (bounded by
// CloseGrace) and returns the transport error. Clean EOF returns nil.
func (s *Server) Serve(ctx context.Context, r io.Reader, w io.Writer) error {
	if ctx == nil {
		ctx = context.Background()
	}
	conn := jsonrpc.NewConn(jsonrpc.ConnConfig{
		Reader:           r,
		Writer:           w,
		MaxLineBytes:     maxLineBytes,
		Handler:          s.handleRequest,
		OnNotification:   s.handleNotification,
		OnInboundArrival: s.handleInboundArrival,
		CloseGrace:       s.closeGrace,
	})
	s.mu.Lock()
	s.conn = conn
	s.mu.Unlock()

	err := conn.Serve(ctx)
	s.Shutdown()
	return err
}

// Shutdown closes every live session concurrently, bounded by CloseGrace plus
// the pump drain grace. A session that times out is logged and abandoned; the
// process is exiting anyway (spec §3.4). It is idempotent: a session that
// already left the table is not closed twice.
func (s *Server) Shutdown() {
	s.mu.Lock()
	live := make([]*session, 0, len(s.sessions))
	for _, sess := range s.sessions {
		live = append(live, sess)
	}
	s.mu.Unlock()
	if len(live) == 0 {
		return
	}

	var wg sync.WaitGroup
	for _, sess := range live {
		wg.Add(1)
		go func(se *session) {
			defer wg.Done()
			se.lifeMu.Lock()
			activate := !se.closeActivated
			se.closeActivated = true
			se.lifeMu.Unlock()
			if activate {
				se.cancelSession()
				se.cancelAllInteractions()
			}
			if err := se.closeSession(); err != nil {
				diag.Diagf("acp: session %s: shutdown close: %v", se.id, err)
			}
		}(sess)
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(s.closeGrace + pumpDrainGrace):
		diag.Diagf("acp: shutdown: %d session(s) did not close within %s", len(live), s.closeGrace+pumpDrainGrace)
	}
}

// ---------------------------------------------------------------------------
// read-loop arrival hook (spec §3.5 step 2, §4.2)
// ---------------------------------------------------------------------------

// handleInboundArrival runs on the connection's read loop the moment a request
// is accepted, before its handler goroutine starts (jsonrpc.ArrivalHandler:
// quick, no I/O, no large decode). It is what makes "same-session prompts queue
// in read-loop order" true even though handlers decode concurrently: a prompt
// whose body is large registers its ticket here, so a later, smaller prompt
// cannot overtake it while it is still being decoded.
//
// Only session/prompt takes part; every other method returns at once. A prompt
// for a session that does not exist (or has already closed) is not registered —
// its handler will answer -32602/-32002 and there is nothing to order it with.
func (s *Server) handleInboundArrival(method string, params json.RawMessage, seq uint64) {
	if method != MethodSessionPrompt {
		return
	}
	sid := peekPromptSessionID(params)
	if sid == "" {
		return
	}
	sess := s.findSession(sid)
	if sess == nil {
		return
	}
	s.mu.Lock()
	if s.promptArrivals == nil {
		s.promptArrivals = make(map[uint64]*session)
	}
	s.promptArrivals[seq] = sess
	s.mu.Unlock()
	sess.announceArrival(seq)
}

// releasePromptArrival drops one session/prompt arrival ticket. Every exit path
// of handleSessionPrompt calls it: a prompt that never reaches the queue (bad
// params, unknown session, busy lifecycle, cancellation) must not leave the
// dispatcher waiting for a ticket that will never resolve.
func (s *Server) releasePromptArrival(seq uint64) {
	s.mu.Lock()
	sess := s.promptArrivals[seq]
	delete(s.promptArrivals, seq)
	s.mu.Unlock()
	if sess != nil {
		sess.releaseArrival(seq)
	}
}

// peekPromptSessionID extracts only the sessionId member of a session/prompt
// request. It exists for the read-loop arrival hook, so it decodes one string
// field and skips everything else without allocating: the prompt body (up to
// the 64 MiB line cap) is never decoded twice.
func peekPromptSessionID(params json.RawMessage) string {
	if len(params) == 0 {
		return ""
	}
	var probe struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(params, &probe); err != nil {
		return ""
	}
	return strings.TrimSpace(probe.SessionID)
}

// ---------------------------------------------------------------------------
// inbound notification handling (spec §3.1)
// ---------------------------------------------------------------------------

// handleNotification observes one inbound notification. It runs on the read
// loop, so it only hands work to a goroutine and returns immediately.
func (s *Server) handleNotification(method string, params json.RawMessage) {
	if s.isOwnEcho(method) {
		return
	}
	switch method {
	case MethodSessionCancel:
		var note CancelNotification
		if err := json.Unmarshal(params, &note); err != nil {
			diag.Diagf("acp: session/cancel with malformed params ignored")
			return
		}
		go func() {
			sess := s.findSession(note.SessionID)
			if sess == nil {
				diag.Diagf("acp: session/cancel for unknown session %q ignored", note.SessionID)
				return
			}
			sess.cancelSession()
		}()
	case MethodCancelRequest:
		var note CancelRequestNotification
		if err := json.Unmarshal(params, &note); err != nil {
			diag.Diagf("acp: $/cancel_request with malformed params ignored")
			return
		}
		id, ok := parseRequestID(note.RequestID)
		if !ok {
			diag.Diagf("acp: $/cancel_request with an unusable requestId ignored")
			return
		}
		go s.handleCancelRequest(id)
	default:
		// Unknown notifications are ignored (JSON-RPC: never answer a
		// notification), with a diagnostic so an unexpected client message is
		// visible under PIGO_DEBUG (spec §3.1: "unknown notifications are
		// logged with diag.Diagf and ignored"). A client echoing one of pigo's
		// own outbound notifications never reaches this branch: isOwnEcho drops
		// those silently above.
		diag.Diagf("acp: unknown notification %q ignored", method)
	}
}

// isOwnEcho filters notifications this side sends itself; a client echoing one
// back must not be treated as a request.
func (s *Server) isOwnEcho(method string) bool {
	switch method {
	case MethodSessionUpdate, MethodSessionRequestPermission, MethodElicitationCreate:
		return true
	}
	return false
}

// handleCancelRequest cancels one in-flight inbound request (spec §3.1): the
// cancellation of a session/prompt turns it into stopReason "cancelled", one of
// session/new|load|resume into -32800. An id that names none is ignored with a
// diagnostic (spec §3.1: "unknown or already finished requestId -> ignore and
// diag.Diagf"; still never answered, $/cancel_request is a notification). When
// the id names a pending outbound interaction (a client withdrawing its own
// answer), the wait is cancelled fail-closed instead.
func (s *Server) handleCancelRequest(id jsonrpc.ID) {
	if s.conn != nil && s.conn.CancelInbound(id) {
		return
	}
	if s.cancelOutboundInteraction(id) {
		return
	}
	diag.Diagf("acp: $/cancel_request for unknown or finished request id %s ignored", id.String())
}

// cancelOutboundInteraction cancels a pending session/request_permission or
// elicitation/create wait by its outbound id, without echoing $/cancel_request
// back. It reports whether anything matched.
func (s *Server) cancelOutboundInteraction(id jsonrpc.ID) bool {
	s.mu.Lock()
	live := make([]*session, 0, len(s.sessions))
	for _, sess := range s.sessions {
		live = append(live, sess)
	}
	s.mu.Unlock()

	for _, sess := range live {
		sess.interMu.Lock()
		var hit *pendingInteraction
		for pi := range sess.outbound {
			if pi.id == id {
				hit = pi
				delete(sess.outbound, pi)
				break
			}
		}
		sess.interMu.Unlock()
		if hit != nil {
			if hit.cancel != nil {
				hit.cancel()
			}
			return true
		}
	}
	return false
}

// parseRequestID rebuilds a jsonrpc.ID from a raw requestId member: a JSON
// string or an integral number, nothing else.
func parseRequestID(raw json.RawMessage) (jsonrpc.ID, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return jsonrpc.ID{}, false
	}
	switch trimmed[0] {
	case '"':
		var str string
		if err := json.Unmarshal(raw, &str); err != nil {
			return jsonrpc.ID{}, false
		}
		return jsonrpc.StringID(str), true
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		var num int64
		if err := json.Unmarshal(raw, &num); err != nil {
			return jsonrpc.ID{}, false
		}
		return jsonrpc.NumID(num), true
	default:
		return jsonrpc.ID{}, false
	}
}

// ---------------------------------------------------------------------------
// inbound request dispatch (spec §3.1, §3.2)
// ---------------------------------------------------------------------------

// handleRequest answers one inbound request. It never panics out: jsonrpc.Conn
// isolates panics, and every error returned here is either a *jsonrpc.Error
// (sent verbatim) or wrapped by the conn as -32603.
func (s *Server) handleRequest(ctx context.Context, req jsonrpc.InboundRequest) (any, error) {
	if req.Method == MethodInitialize {
		return s.handleInitialize(req)
	}
	if !s.isInitialized() {
		return nil, rpcError(CodeInvalidRequest, "server not initialized: send initialize first")
	}
	switch req.Method {
	case MethodAuthenticate:
		// pigo has no auth method (authMethods is always empty), but the pinned
		// protocol has clients call authenticate unconditionally: answer {} so
		// they can proceed (spec §3.2).
		return struct{}{}, nil
	case MethodSessionNew:
		return s.handleSessionNew(ctx, req)
	case MethodSessionPrompt:
		return s.handleSessionPrompt(ctx, req)
	case MethodSessionSetMode:
		return s.handleSessionSetMode(req)
	case MethodSessionSetConfigOption:
		return s.handleSessionSetConfigOption(ctx, req)
	case MethodSessionClose:
		return s.handleSessionClose(req)
	case MethodSessionLoad:
		return s.handleSessionLoad(ctx, req)
	case MethodSessionResume:
		return s.handleSessionResume(ctx, req)
	case MethodSessionList:
		return s.handleSessionList(req)
	case MethodSessionDelete:
		return s.handleSessionDelete(req)
	case MethodSessionSetTitle:
		return s.handleSessionSetTitle(req)
	case MethodSessionCancel:
		// session/cancel is a notification; as a request it is not a method.
		return nil, s.methodNotFound(req.Method)
	case MethodCancelRequest:
		return nil, s.methodNotFound(req.Method)
	default:
		// Everything else is deliberately unimplemented and answered -32601:
		// session/options, session/fork, session/set_model, fs/*, terminal/*.
		return nil, s.methodNotFound(req.Method)
	}
}

// methodNotFound answers -32601 for an unimplemented method and leaves a
// diagnostic behind: the wire response alone does not tell an operator which
// method a client expected pigo to serve (spec §3.1: unknown notifications are
// logged, unknown methods are answered -32601).
func (s *Server) methodNotFound(method string) error {
	diag.Diagf("acp: unimplemented method %q answered -32601", method)
	return errMethodNotFound(method)
}

func (s *Server) isInitialized() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.initialized
}

// handleInitialize performs the single handshake: protocol version 1, the fixed
// capability set (BaselineAgentCapabilities), and the client capability record
// that gates notices and form elicitation (spec §3.2).
func (s *Server) handleInitialize(req jsonrpc.InboundRequest) (any, error) {
	var params InitializeRequest
	if err := decodeParams(req.Params, &params); err != nil {
		return nil, err
	}
	// A client may send a newer protocolVersion: pigo still answers the version
	// it speaks (1) and lets the client decide whether to continue (spec §3.2).
	if params.ProtocolVersion != SupportedProtocolVersion {
		diag.Diagf("acp: client requested protocolVersion %d; answering %d", params.ProtocolVersion, SupportedProtocolVersion)
	}

	s.mu.Lock()
	if s.initialized {
		s.mu.Unlock()
		return nil, rpcError(CodeInvalidRequest, "server already initialized")
	}
	s.initialized = true
	s.clientCaps = params.ClientCapabilities
	s.mu.Unlock()

	return InitializeResponse{
		ProtocolVersion:   SupportedProtocolVersion,
		AgentCapabilities: BaselineAgentCapabilities(),
		AgentInfo:         Implementation{Name: "pigo", Title: "pigo", Version: s.opts.Version},
		AuthMethods:       []AuthMethod{},
	}, nil
}

// clientSupportsFormElicitation reports whether the client declared form
// elicitation: clientCapabilities.elicitation present and its `form` member a
// present, non-null JSON object ({} counts, spec §3.2, D7). The gate delegates
// to the frozen predicate so the wire decision and the contract cannot drift:
// a `form` of the wrong type ("yes", 7, true, []) is not form support.
func (s *Server) clientSupportsFormElicitation() bool {
	s.mu.Lock()
	caps := s.clientCaps
	s.mu.Unlock()
	if caps.Elicitation == nil {
		return false
	}
	return caps.Elicitation.SupportsForm()
}

// clientSupportsNotices reports whether the client declared session.notices: a
// present, non-null JSON object. Like the form gate it delegates to the frozen
// predicate (protocol.go), so a wrong-typed `notices` never enables notice
// frames.
func (s *Server) clientSupportsNotices() bool {
	s.mu.Lock()
	caps := s.clientCaps
	s.mu.Unlock()
	if caps.Session == nil {
		return false
	}
	return caps.Session.SupportsNotices()
}

// ---------------------------------------------------------------------------
// session lookup
// ---------------------------------------------------------------------------

// findSession returns the live session for id, or nil.
func (s *Server) findSession(id string) *session {
	if id == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions[id]
}

// lookupSession resolves an id for a request that needs a live session: an
// unknown id (or a closed one) is -32002 with data.sessionId (spec §3.1).
func (s *Server) lookupSession(id string) (*session, error) {
	if id == "" {
		return nil, errInvalidParams("sessionId is required")
	}
	if err := sessionstore.ValidateID(id); err != nil {
		// A malformed id is a bad argument, not an unknown session (spec §4.5).
		return nil, errInvalidParams("invalid sessionId: %s", err.Error())
	}
	if sess := s.findSession(id); sess != nil {
		return sess, nil
	}
	// A sub-agent transcript is not addressable as an ACP session (spec §3.1).
	if s.isSubAgentTranscript(id) {
		return nil, errSubAgentSession(id)
	}
	return nil, errResourceNotFound(id)
}

// isSubAgentTranscript reports whether id names a persisted sub-agent
// transcript. Such a transcript is never an addressable ACP session, whichever
// request asks (spec §3.1, §3.4).
func (s *Server) isSubAgentTranscript(id string) bool {
	hdr, err := s.loadHeader(id)
	return err == nil && hdr.IsSubAgent()
}

// loadHeader reads one session header from the shared store, if there is one.
func (s *Server) loadHeader(id string) (sessionstore.SessionHeader, error) {
	store := s.ensureStore()
	if store == nil {
		return sessionstore.SessionHeader{}, errors.New("no session store")
	}
	return store.LoadHeader(id)
}

// removeSession drops a session from the table and remembers that it was
// closed, so a repeated session/close is still idempotent (spec §3.4).
func (s *Server) removeSession(id string, sess *session) {
	s.mu.Lock()
	if cur, ok := s.sessions[id]; ok && (sess == nil || cur == sess) {
		delete(s.sessions, id)
	}
	s.closedIDs[id] = struct{}{}
	s.mu.Unlock()
}

// ensureStore lazily opens the shared session store; nil (with a diagnostic)
// when the default directory cannot be resolved, in which case id uniqueness is
// checked against the live table only.
func (s *Server) ensureStore() *sessionstore.Store {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.store != nil || s.storeChecked {
		return s.store
	}
	s.storeChecked = true
	st, err := sessionstore.OpenDefaultStore()
	if err != nil {
		diag.Diagf("acp: cannot open the default session store: %v", err)
		return nil
	}
	s.store = st
	return s.store
}

// newSessionID allocates a fresh session id, retrying if it collides with a
// live session or an existing transcript file.
func (s *Server) newSessionID() string {
	store := s.ensureStore()
	for i := 0; i < 32; i++ {
		id := sessionstore.NewID(time.Now())
		s.mu.Lock()
		_, live := s.sessions[id]
		s.mu.Unlock()
		if live {
			continue
		}
		if store != nil && store.Exists(id) {
			continue
		}
		return id
	}
	// Practically unreachable: 32 random suffixes collided.
	id := sessionstore.NewID(time.Now())
	return id + "-x"
}

// ---------------------------------------------------------------------------
// session/new (spec §3.3)
// ---------------------------------------------------------------------------

// handleSessionNew validates the request, installs a loading placeholder so
// concurrent traffic sees a busy session, builds the host through the factory
// and answers with modes + configOptions.
func (s *Server) handleSessionNew(ctx context.Context, req jsonrpc.InboundRequest) (any, error) {
	var params NewSessionRequest
	if err := decodeParams(req.Params, &params); err != nil {
		return nil, err
	}
	if err := validateSeedFields(params.AdditionalDirectories, params.SystemPrompt, params.ConfigOptions); err != nil {
		return nil, err
	}
	cwd, err := validateCwd(params.Cwd)
	if err != nil {
		return nil, err
	}
	cwd = filepath.Clean(cwd)
	servers, err := convertMCPServers(params.MCPServers)
	if err != nil {
		return nil, err
	}

	id := s.newSessionID()
	sess := newSession(s, id, cwd)
	// The canonical client MCP snapshot is what a later active session/load or
	// session/resume compares against (spec §4.4).
	sess.setMCPSnapshot(servers)
	// The session was built before Serve wired the connection in a test that
	// injects one; keep them the same object.
	if conn := s.currentConn(); conn != nil {
		sess.conn = conn
	}

	s.mu.Lock()
	s.sessions[id] = sess
	s.mu.Unlock()

	// The build context is the request context (so $/cancel_request on this
	// request cancels it) plus the session's own build cancel (so close and
	// shutdown can cancel it too).
	buildCtx, buildCancel := context.WithCancel(ctx)
	sess.setBuildContext(buildCtx, buildCancel)
	defer buildCancel()

	host, err := s.callFactory(buildCtx, HostRequest{
		SessionID:  id,
		Cwd:        cwd,
		MCPServers: servers,
		ReadOnly:   s.opts.ReadOnly,
		Approver:   &acpApprover{sess: sess},
		Prompter:   &acpPrompter{sess: sess},
	})
	if err != nil {
		sess.failLoad()
		if buildCtx.Err() != nil || isContextError(err) {
			return nil, errRequestCancelled()
		}
		return nil, errInternal(fmt.Sprintf("session assembly failed: %v", err))
	}
	if !sess.completeLoad(host) {
		// A concurrent session/close (or shutdown) took the placeholder while
		// the factory ran: close what was built and answer -32800.
		gctx, cancel := context.WithTimeout(context.Background(), s.closeGrace)
		_ = host.Close(gctx)
		cancel()
		sess.failLoad()
		return nil, errRequestCancelled()
	}

	return NewSessionResponse{
		SessionID:     id,
		Modes:         sess.modeState(),
		ConfigOptions: sess.configOptions(ctx),
	}, nil
}

// callFactory invokes the HostFactory with panic isolation, so a factory bug
// becomes an internal error rather than a dead handler.
func (s *Server) callFactory(ctx context.Context, req HostRequest) (host agenthost.Host, err error) {
	type result struct {
		h   agenthost.Host
		err error
	}
	ch := make(chan result, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				ch <- result{err: fmt.Errorf("host factory panicked: %v", r)}
			}
		}()
		h, e := s.opts.Factory(ctx, req)
		ch <- result{h: h, err: e}
	}()
	res := <-ch
	return res.h, res.err
}

// validateCwd checks the session cwd: required, absolute, an existing
// directory, cleaned but not symlink-resolved (spec §3.3).
func validateCwd(raw string) (string, error) {
	cwd := strings.TrimSpace(raw)
	if cwd == "" {
		return "", errInvalidParams("cwd is required")
	}
	if !filepath.IsAbs(cwd) {
		return "", errInvalidParams("cwd %q is not an absolute path", cwd)
	}
	info, err := os.Stat(cwd)
	if err != nil {
		return "", errInvalidParams("cwd %q is not accessible: %v", cwd, err)
	}
	if !info.IsDir() {
		return "", errInvalidParams("cwd %q is not a directory", cwd)
	}
	return filepath.Clean(cwd), nil
}

// convertMCPServers validates the client-supplied MCP definitions and converts
// them to the config shape run.WithMCPServers consumes (spec §4.4): stdio
// (command) and HTTP/SSE (url) are supported; a definition that names neither,
// both, or a name twice is InvalidParams before anything is spawned.
//
// §4.4 is the detailed validation rule and is authoritative over the §3.4
// overview sentence: an env/header entry needs a non-empty name, while an empty
// value is legal (a client routinely sends one for a variable it has not set)
// and is passed through verbatim.
func convertMCPServers(list []MCPServer) ([]mcp.ServerConfig, error) {
	if len(list) == 0 {
		return nil, nil
	}
	out := make([]mcp.ServerConfig, 0, len(list))
	seen := make(map[string]bool, len(list))
	for i, srv := range list {
		name := strings.TrimSpace(srv.Name)
		if name == "" {
			return nil, errInvalidParams("mcpServers[%d]: name is required", i)
		}
		if !validMCPServerName(name) {
			return nil, errInvalidParams("mcpServers[%d]: name %q contains characters that are not allowed", i, name)
		}
		if seen[name] {
			return nil, errInvalidParams("mcpServers[%d]: duplicate name %q", i, name)
		}
		seen[name] = true

		kind := strings.ToLower(strings.TrimSpace(srv.Type))
		command := strings.TrimSpace(srv.Command)
		url := strings.TrimSpace(srv.URL)
		switch kind {
		case "", MCPTypeStdio:
			// An omitted type is the stdio variant (spec §4.4).
			if command == "" {
				return nil, errInvalidParams("mcpServers[%d] %q: command is required for a stdio server", i, name)
			}
			if url != "" {
				return nil, errInvalidParams("mcpServers[%d] %q: command and url are mutually exclusive", i, name)
			}
			cfg := mcp.ServerConfig{
				Name:    name,
				Command: command,
				Args:    append([]string(nil), srv.Args...),
				// Transport stays "" = auto: stdio for a command.
			}
			if len(srv.Env) > 0 {
				cfg.Env = make(map[string]string, len(srv.Env))
				for _, ev := range srv.Env {
					key := strings.TrimSpace(ev.Name)
					if key == "" {
						return nil, errInvalidParams("mcpServers[%d] %q: env entry is missing its name", i, name)
					}
					// The name must be non-empty; the value may be empty (spec
					// §4.4, the detailed validation rule §3.4 points at). An
					// empty value is a legitimate client request — an unset
					// variable the server should see as blank — so it is passed
					// through verbatim rather than refused.
					cfg.Env[key] = ev.Value
				}
			}
			out = append(out, cfg)
		case MCPTypeHTTP, MCPTypeSSE:
			if url == "" {
				return nil, errInvalidParams("mcpServers[%d] %q: url is required for a %s server", i, name, kind)
			}
			if command != "" {
				return nil, errInvalidParams("mcpServers[%d] %q: command and url are mutually exclusive", i, name)
			}
			if !strings.HasPrefix(strings.ToLower(url), "http://") && !strings.HasPrefix(strings.ToLower(url), "https://") {
				return nil, errInvalidParams("mcpServers[%d] %q: url %q must be http(s)", i, name, url)
			}
			transport := ""
			if kind == MCPTypeSSE {
				transport = MCPTypeSSE
			}
			cfg := mcp.ServerConfig{Name: name, URL: url, Transport: transport}
			if len(srv.Headers) > 0 {
				cfg.Headers = make(map[string]string, len(srv.Headers))
				for _, h := range srv.Headers {
					key := strings.TrimSpace(h.Name)
					if key == "" {
						return nil, errInvalidParams("mcpServers[%d] %q: header entry is missing its name", i, name)
					}
					// Same rule as env (spec §4.4): the name must be non-empty,
					// the value may be empty and is passed through verbatim.
					cfg.Headers[key] = h.Value
				}
			}
			out = append(out, cfg)
		default:
			return nil, errInvalidParams("mcpServers[%d] %q: unsupported type %q (use stdio, http or sse)", i, name, srv.Type)
		}
	}
	return out, nil
}

// validMCPServerName accepts the characters an MCP server name may use in
// mcp__<name>__<tool>: letters, digits, underscore, hyphen and dot.
func validMCPServerName(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '_', c == '-', c == '.':
		default:
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------------------
// session/prompt, session/set_mode, session/set_config_option, session/close
// ---------------------------------------------------------------------------

// handleSessionPrompt resolves the session and blocks on its explicit FIFO
// (spec §3.5). The inbound request context going away is the request's cancel.
func (s *Server) handleSessionPrompt(ctx context.Context, req jsonrpc.InboundRequest) (any, error) {
	// The read loop registered this prompt's arrival ticket; it must be
	// released whatever happens, or a queued prompt would wait for it forever
	// (session.prompt consumes it as soon as the waiter is in the queue, which
	// makes this call a no-op on the happy path).
	defer s.releasePromptArrival(req.Seq)

	var params PromptRequest
	if err := decodeParams(req.Params, &params); err != nil {
		return nil, err
	}
	sess, err := s.lookupSession(strings.TrimSpace(params.SessionID))
	if err != nil {
		return nil, err
	}
	return sess.prompt(ctx, params.Prompt, req.Seq)
}

// handleSessionSetMode switches the session mode (spec §3.11).
func (s *Server) handleSessionSetMode(req jsonrpc.InboundRequest) (any, error) {
	var params SetSessionModeRequest
	if err := decodeParams(req.Params, &params); err != nil {
		return nil, err
	}
	sess, err := s.lookupSession(strings.TrimSpace(params.SessionID))
	if err != nil {
		return nil, err
	}
	if err := sess.setMode(params.ModeID); err != nil {
		return nil, asRPCError(err)
	}
	return SetSessionModeResponse{}, nil
}

// handleSessionSetConfigOption applies one mode/model/thinking change and
// returns the refreshed option list (spec §3.11).
func (s *Server) handleSessionSetConfigOption(ctx context.Context, req jsonrpc.InboundRequest) (any, error) {
	var params SetSessionConfigOptionRequest
	if err := decodeParams(req.Params, &params); err != nil {
		return nil, err
	}
	sess, err := s.lookupSession(strings.TrimSpace(params.SessionID))
	if err != nil {
		return nil, err
	}
	opts, err := sess.setConfigOption(ctx, strings.TrimSpace(params.ConfigID), params.Value)
	if err != nil {
		return nil, asRPCError(err)
	}
	return SetSessionConfigOptionResponse{ConfigOptions: opts}, nil
}

// handleSessionClose closes one session (spec §3.4): the first call runs the
// teardown, a concurrent or repeated call waits on the same one, and closing an
// already-closed id is a success. A well-formed id that is not active is an
// idempotent success as well (D16) — except a sub-agent transcript, which is
// not addressable as an ACP session and answers InvalidParams.
func (s *Server) handleSessionClose(req jsonrpc.InboundRequest) (any, error) {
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

	sess := s.findSession(id)
	if sess == nil {
		// A sub-agent transcript is not addressable as an ACP session, so
		// closing one is InvalidParams — never the idempotent success below
		// (spec §3.4).
		if s.isSubAgentTranscript(id) {
			return nil, errSubAgentSession(id)
		}
		// A valid id that is not active — never created here, closed, or
		// persisted-only — is an idempotent success (spec §3.4, D16).
		return CloseSessionResponse{}, nil
	}
	if err := sess.closeSession(); err != nil {
		return nil, mapCloseError(err)
	}
	return CloseSessionResponse{}, nil
}

// mapCloseError turns a host finalizer failure into the protocol answer of
// session/close and session/delete: a timed-out finalizer is -32603 and leaves
// the session closing (spec §3.4).
func mapCloseError(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return errInternal("session close timed out")
	}
	if strings.Contains(err.Error(), "timed out") {
		return errInternal("session close timed out")
	}
	return errInternal(err.Error())
}

// currentConn reads the connection pointer.
func (s *Server) currentConn() *jsonrpc.Conn {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conn
}

// asRPCError returns err unchanged when it is already a protocol error and
// wraps anything else as an internal error.
func asRPCError(err error) error {
	if err == nil {
		return nil
	}
	var rpcErr *jsonrpc.Error
	if errors.As(err, &rpcErr) {
		return rpcErr
	}
	return errInternal(err.Error())
}
