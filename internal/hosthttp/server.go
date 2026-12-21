// This file implements the HTTP transport's lifecycle and its endpoint chrome
// (spec-host-standard-interface §5.2, §5.4, §6.4): construction and binding,
// the Host/Origin/CORS gate, the unauthenticated /healthz probe, GET /v2/host,
// GET /v2/schema and the shutdown sequence shared with the manager.
package hosthttp

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hostmanager"
)

// Server is one HTTP + SSE listener for a host manager. It owns the listener and
// the net/http server; every request is authenticated here and dispatched to the
// manager, which owns all business state.
type Server struct {
	cfg Config
	mgr *hostmanager.Manager

	scheme   string
	listenTo string
	tlsOn    bool
	tlsCfg   *tls.Config

	ownerHash    [sha256.Size]byte
	observerHash [sha256.Size]byte
	tokenRole    string
	ownerPath    string
	observerPath string

	allowedOrigins map[string]bool

	handler http.Handler

	active *activeTracker
	sse    *sseCounters
	rate   *rateLimiter
	inRPC  *concurrencyGate

	mu        sync.Mutex
	ln        net.Listener
	httpSrv   *http.Server
	started   bool
	boundAddr string
	serveDone chan struct{}

	// closeCh is closed by Close so the finishOnShutdown goroutine started by
	// Start exits when the server is stopped without a manager shutdown (an
	// error path such as a failed state-file publish).
	closeCh   chan struct{}
	closeOnce sync.Once

	down atomic.Bool

	// onStreamExit, when set, is told why an SSE handler returned ("ended",
	// "superseded", "truncated", "client-gone", "write-failed", "panic"). It is a
	// test seam: production leaves it nil, and tests must set it before Start.
	onStreamExit func(reason string)
}

// New validates cfg and prepares a server without binding anything yet.
//
// It fails early on the misconfigurations the security model forbids: a missing
// manager, an invalid listen address, a non-loopback address without both
// AllowRemote and TLS, a half-configured or unloadable certificate pair, an
// invalid Origin allowlist, an unknown token role, an empty or wrong-owner token
// file, a missing state directory when a token must be generated, and identical
// owner/observer tokens. Token values never appear in an error.
func New(cfg Config) (*Server, error) {
	if cfg.Manager == nil {
		return nil, errors.New("hosthttp: Config.Manager is required")
	}
	cfg = cfg.withDefaults()
	if cfg.TokenRole != hostapi.RoleOwner && cfg.TokenRole != hostapi.RoleObserver {
		return nil, fmt.Errorf("hosthttp: invalid TokenRole %q (want %q or %q)",
			cfg.TokenRole, hostapi.RoleOwner, hostapi.RoleObserver)
	}

	listenAddr, loopback, err := resolveListenAddr(cfg.Addr)
	if err != nil {
		return nil, err
	}
	tlsCfg, tlsOn, err := resolveTLS(cfg)
	if err != nil {
		return nil, err
	}
	if !loopback {
		var missing []string
		if !cfg.AllowRemote {
			missing = append(missing, "AllowRemote (--http-allow-remote)")
		}
		if !tlsOn {
			missing = append(missing, "TLS (TLSCertFile/TLSKeyFile or TLSConfig)")
		}
		if len(missing) > 0 {
			return nil, fmt.Errorf(nonLoopbackRefusalTemplate, listenAddr, strings.Join(missing, " and "))
		}
	}

	origins, err := normalizeAllowedOrigins(cfg.AllowedOrigins)
	if err != nil {
		return nil, err
	}

	ownerToken, ownerPath, err := resolveToken(cfg.OwnerToken, cfg.TokenFile, cfg.Dir, ownerTokenFileName)
	if err != nil {
		return nil, err
	}
	observerToken, observerPath, err := resolveToken(cfg.ObserverToken, cfg.ObserverTokenFile, cfg.Dir, observerTokenFileName)
	if err != nil {
		return nil, err
	}
	if ownerToken == observerToken {
		return nil, errors.New("hosthttp: the owner and observer tokens must be different values")
	}

	scheme := "http"
	if tlsOn {
		scheme = "https"
	}
	s := &Server{
		cfg:            cfg,
		mgr:            cfg.Manager,
		scheme:         scheme,
		listenTo:       listenAddr,
		tlsOn:          tlsOn,
		tlsCfg:         tlsCfg,
		ownerHash:      hashToken(ownerToken),
		observerHash:   hashToken(observerToken),
		tokenRole:      cfg.TokenRole,
		ownerPath:      ownerPath,
		observerPath:   observerPath,
		allowedOrigins: origins,
		active:         newActiveTracker(),
		sse:            newSSECounters(cfg.MaxSSEPerLease, cfg.MaxSSEPerPrincipal),
		rate:           newRateLimiter(cfg.RPCRatePerSecond, cfg.RPCRateBurst, cfg.Now),
		inRPC:          newConcurrencyGate(cfg.MaxConcurrentRPC),
		closeCh:        make(chan struct{}),
	}
	s.handler = http.HandlerFunc(s.serveHTTP)
	return s, nil
}

// Handler returns the HTTP handler Start serves. It exists so unit tests can
// drive the exact handler without a listener.
func (s *Server) Handler() http.Handler { return s.handler }

// Start binds the listener, publishes the effective HTTP metadata to the
// manager and starts serving in the background. It does not block.
//
// The manager's shutdown hook is registered here: on host.shutdown the listener
// stops accepting at once, active SSE streams drain the server.shutdown /
// session.closed frames the manager publishes, and the HTTP server is shut down
// gracefully with ShutdownGrace once the manager finished finalizing (§5.2).
func (s *Server) Start() error {
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return errors.New("hosthttp: server already started")
	}
	s.mu.Unlock()

	ln, err := net.Listen("tcp", s.listenTo)
	if err != nil {
		return fmt.Errorf("hosthttp: listen %s: %w", s.listenTo, err)
	}
	if s.tlsOn {
		ln = tls.NewListener(ln, s.tlsCfg)
	}

	serveDone := make(chan struct{})
	httpSrv := &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: defaultReadHeaderTimeout,
		ReadTimeout:       defaultReadTimeout,
		// Long RPCs (compact/rebuild/reload/fetchModels/invoke) must not be cut
		// by a server write timeout; SSE frames carry their own per-frame write
		// deadline (§5.2).
		WriteTimeout: 0,
		IdleTimeout:  defaultIdleTimeout,
		ErrorLog:     log.New(diagWriter{s.cfg.Diagf}, "", 0),
	}

	s.mu.Lock()
	s.ln = ln
	s.httpSrv = httpSrv
	s.boundAddr = ln.Addr().String()
	s.started = true
	s.serveDone = serveDone
	bound := s.boundAddr
	s.mu.Unlock()

	s.mgr.SetHTTP(&hostapi.WireHTTPInfo{Addr: bound, Scheme: s.scheme, TLS: s.tlsOn})
	s.mgr.AddShutdownHook(s.onShutdown)

	go func() {
		defer close(serveDone)
		if serveErr := httpSrv.Serve(ln); serveErr != nil &&
			!errors.Is(serveErr, http.ErrServerClosed) && !errors.Is(serveErr, net.ErrClosed) {
			s.cfg.Diagf("hosthttp: serve: %v", serveErr)
		}
	}()
	go s.finishOnShutdown(httpSrv)
	return nil
}

// onShutdown is the manager's shutdown hook (§6.4 step 1): it stops accepting
// new connections but deliberately leaves accepted ones open, because the
// manager still has to publish server.shutdown, finalize every session
// (session.closed) and end the subscriptions the active SSE streams drain.
func (s *Server) onShutdown(string) {
	s.down.Store(true)
	s.mu.Lock()
	ln := s.ln
	s.mu.Unlock()
	if ln != nil {
		_ = ln.Close()
	}
}

// finishOnShutdown waits for the manager to finish releasing every lease and
// finalizing every session, then shuts the HTTP server down gracefully within
// ShutdownGrace, force-closing the remaining connections when that grace runs out.
func (s *Server) finishOnShutdown(httpSrv *http.Server) {
	select {
	case <-s.mgr.ShutdownDone():
	case <-s.closeCh:
		// Close was called without a manager shutdown (an error path): the
		// listener and connections are already cut, nothing is left to drain.
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), s.cfg.ShutdownGrace)
	defer cancel()
	if err := httpSrv.Shutdown(ctx); err != nil && !errors.Is(err, net.ErrClosed) {
		// Shutdown reports the listener it closed; the shutdown hook already
		// closed it, so only a real grace overrun reaches this branch.
		s.cfg.Diagf("hosthttp: graceful shutdown did not finish, closing: %v", err)
		_ = httpSrv.Close()
	}
}

// Addr returns the address the listener is bound to (host:port), or the
// configured listen address before Start.
func (s *Server) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.boundAddr != "" {
		return s.boundAddr
	}
	return s.listenTo
}

// Scheme returns "http" or "https" for this listener.
func (s *Server) Scheme() string { return s.scheme }

// OwnerTokenPath returns the path of the owner token file: the configured
// TokenFile, the generated <Dir>/http.token, or "" when the token was injected.
// The token value itself is never exposed.
func (s *Server) OwnerTokenPath() string { return s.ownerPath }

// ObserverTokenPath returns the path of the observer token file: the configured
// ObserverTokenFile, the generated <Dir>/http.observer.token, or "" when the
// token was injected.
func (s *Server) ObserverTokenPath() string { return s.observerPath }

// Close stops the server immediately: the listener is closed and every active
// connection (SSE streams included) is cut. It is the error-path/test stop and
// does not shut the manager down.
func (s *Server) Close() error {
	s.closeOnce.Do(func() { close(s.closeCh) })
	s.mu.Lock()
	ln := s.ln
	httpSrv := s.httpSrv
	s.mu.Unlock()
	var firstErr error
	if ln != nil {
		if err := ln.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			firstErr = err
		}
	}
	if httpSrv != nil {
		// Close closes the server's listeners too; the one above is already
		// closed, so its net.ErrClosed is not an error to report.
		if err := httpSrv.Close(); err != nil && !errors.Is(err, net.ErrClosed) && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// Wait blocks until the HTTP server stopped serving and every handler — the SSE
// streams included — returned, bounded by ShutdownGrace. It returns immediately
// when Start was never called.
func (s *Server) Wait() {
	s.mu.Lock()
	started := s.started
	serveDone := s.serveDone
	s.mu.Unlock()
	if !started || serveDone == nil {
		return
	}
	<-serveDone
	ctx, cancel := context.WithTimeout(context.Background(), s.cfg.ShutdownGrace)
	defer cancel()
	if err := s.active.waitIdle(ctx); err != nil {
		s.cfg.Diagf("hosthttp: handlers did not finish within the shutdown grace")
	}
}

// streamExit reports why an SSE handler returned to the test seam.
func (s *Server) streamExit(reason string) {
	if s.onStreamExit != nil {
		s.onStreamExit(reason)
	}
}

// ---------- request chrome ----------

// serveHTTP is the single entry point of every path. Unknown paths (including
// every /v1/* path) answer 404 with no hint of the route table (§5.5,
// TC-SEC-015). /healthz is the unauthenticated liveness probe and is exempt from
// the Host, Origin and shutdown checks: it exposes nothing but "ok".
func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	end := s.active.begin()
	defer end()

	if r.URL.Path == "/healthz" {
		s.handleHealthz(w, r)
		return
	}
	switch r.URL.Path {
	case "/v2/rpc", "/v2/events", "/v2/host", "/v2/schema":
	default:
		writePlain(w, http.StatusNotFound, "not found")
		return
	}

	// The browser security gate runs before authentication, parsing or any
	// handler: a DNS-rebinding Host or a foreign Origin never reaches the RPC
	// layer (§5.4 item 3, TC-HTTP-017).
	if !s.hostAllowed(r) {
		writePlain(w, http.StatusForbidden, "forbidden")
		return
	}
	corsOrigin, originOK := s.checkOrigin(r)
	if !originOK {
		writePlain(w, http.StatusForbidden, "forbidden")
		return
	}
	if corsOrigin != "" {
		w.Header().Set("Access-Control-Allow-Origin", corsOrigin)
		w.Header().Add("Vary", "Origin")
	}
	if s.down.Load() {
		writePlain(w, http.StatusServiceUnavailable, "shutting down")
		return
	}
	if r.Method == http.MethodOptions {
		s.handlePreflight(w, r, corsOrigin)
		return
	}
	switch r.URL.Path {
	case "/v2/rpc":
		s.handleRPC(w, r)
	case "/v2/events":
		s.handleEvents(w, r)
	case "/v2/host":
		s.handleHost(w, r)
	case "/v2/schema":
		s.handleSchema(w, r)
	}
}

// handleHealthz answers GET /healthz with "ok" without any authentication. It
// stays available for as long as the listener is up (even while shutting down)
// and carries no sensitive information (§5.2).
func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writePlain(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, "ok\n")
}

// hostAllowed matches the request's Host header against the bound listener
// (§5.4 item 3, anti DNS rebinding). The port must be the listener's port; a
// Host without a port is accepted only when the listener is on the scheme's
// default port. On a loopback listener the usual aliases (localhost, 127.0.0.1,
// 127.x.x.x, ::1) are accepted with that same port. A wildcard listener
// (0.0.0.0 / ::, which --http-allow-remote + TLS permits) has no single host
// name to pin, so any Host with the listener's port is accepted.
func (s *Server) hostAllowed(r *http.Request) bool {
	raw := r.Host
	if raw == "" {
		return false
	}
	lHost, lPort, err := net.SplitHostPort(s.Addr())
	if err != nil {
		return false
	}
	host, port, ok := splitHostPortLoose(raw)
	if !ok {
		return false
	}
	if port == "" {
		if lPort != defaultPortFor(s.scheme) {
			return false
		}
		port = lPort
	}
	if port != lPort {
		return false
	}
	if isUnspecifiedHost(lHost) {
		return true
	}
	if strings.EqualFold(host, lHost) {
		return true
	}
	if isLoopbackHost(lHost) {
		if strings.EqualFold(host, "localhost") || isLoopbackIP(host) {
			return true
		}
	}
	return false
}

// splitHostPortLoose splits a Host header value into host and port. A missing
// port is reported as "" (the caller applies the default-port rule); a bracketed
// IPv6 literal without a port is accepted, anything else malformed is refused.
func splitHostPortLoose(hostport string) (host, port string, ok bool) {
	if h, p, err := net.SplitHostPort(hostport); err == nil {
		return h, p, true
	}
	if strings.HasPrefix(hostport, "[") && strings.HasSuffix(hostport, "]") {
		return hostport[1 : len(hostport)-1], "", true
	}
	if strings.ContainsAny(hostport, ":/") {
		return "", "", false
	}
	return hostport, "", true
}

// checkOrigin evaluates the Origin header (§5.4 item 3): a missing header is
// allowed, "null" is refused, a same-origin request is allowed without CORS
// headers, and a cross-origin request is allowed only when it matches the
// configured allowlist — in which case the value to echo in
// Access-Control-Allow-Origin is returned. With an empty allowlist no
// cross-origin request is ever accepted and no CORS header is ever emitted.
func (s *Server) checkOrigin(r *http.Request) (corsOrigin string, ok bool) {
	values, present := r.Header["Origin"]
	if !present || len(values) == 0 {
		return "", true
	}
	origin := strings.TrimSpace(values[0])
	if origin == "" || strings.EqualFold(origin, "null") {
		return "", false
	}
	norm, valid := normalizeOrigin(origin)
	if !valid {
		return "", false
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if reqNorm, reqOK := normalizeOrigin(scheme + "://" + r.Host); reqOK && reqNorm == norm {
		return "", true
	}
	if s.allowedOrigins[norm] {
		return origin, true
	}
	return "", false
}

// handlePreflight answers an OPTIONS preflight. With no Origin header the
// request is not a preflight and answers 405; with an allowed Origin it answers
// 204 with the CORS capability headers. CORS response headers are emitted only
// for an origin that matched the explicit allowlist — the same-origin case and
// the default configuration stay CORS-header free (§5.4 item 3, TC-HTTP-018).
func (s *Server) handlePreflight(w http.ResponseWriter, r *http.Request, corsOrigin string) {
	if _, present := r.Header["Origin"]; !present {
		w.Header().Set("Allow", s.allowForPath(r.URL.Path))
		writePlain(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if corsOrigin != "" {
		// serveHTTP already set Access-Control-Allow-Origin and Vary: Origin.
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-Pigo-Lease, Last-Event-ID")
	}
	w.WriteHeader(http.StatusNoContent)
}

// allowForPath returns the Allow header value for a path: the handler's own
// method plus OPTIONS.
func (s *Server) allowForPath(path string) string {
	switch path {
	case "/v2/rpc":
		return "POST, OPTIONS"
	case "/v2/events", "/v2/host", "/v2/schema":
		return "GET, OPTIONS"
	default:
		return "GET, OPTIONS"
	}
}

// ---------- GET /v2/host and GET /v2/schema ----------

// hostInfoResponse is GET /v2/host: the frozen host.status fields plus the
// PRINCIPAL-level capability set (§4.2, §5.2). history.page is lease-level and
// never appears here; tokens and lease details never appear at all.
type hostInfoResponse struct {
	hostapi.WireHostStatus
	Capabilities []string `json:"capabilities"`
}

// handleHost serves GET /v2/host (§5.2): Bearer required, no lease needed.
func (s *Server) handleHost(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", s.allowForPath(r.URL.Path))
		writePlain(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	p, _, ok := s.authenticate(r)
	if !ok {
		writePlain(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	body := hostInfoResponse{
		WireHostStatus: s.mgr.HostStatus(),
		Capabilities:   s.mgr.PrincipalCapabilities(p),
	}
	raw, err := json.Marshal(body)
	if err != nil {
		s.cfg.Diagf("hosthttp: marshal GET /v2/host: %v", err)
		writePlain(w, http.StatusInternalServerError, "internal error")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSONBytes(w, http.StatusOK, raw)
}

// handleSchema serves GET /v2/schema (§5.2): Bearer required, the read-only
// schema document of hostapi.BuildSchema().
func (s *Server) handleSchema(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", s.allowForPath(r.URL.Path))
		writePlain(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if _, _, ok := s.authenticate(r); !ok {
		writePlain(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	raw, err := json.Marshal(hostapi.BuildSchema())
	if err != nil {
		s.cfg.Diagf("hosthttp: marshal GET /v2/schema: %v", err)
		writePlain(w, http.StatusInternalServerError, "internal error")
		return
	}
	w.Header().Set("Cache-Control", "private, max-age=300")
	writeJSONBytes(w, http.StatusOK, raw)
}

// ---------- response helpers ----------

// writePlain writes a minimal text/plain HTTP-level error. Transport-level
// errors never carry tokens, lease ids, paths or other internals.
func writePlain(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, message+"\n")
}

// writeJSONBytes writes a JSON body with the given status.
func writeJSONBytes(w http.ResponseWriter, status int, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// writeBusyJSON answers a limit refusal with the JSON-RPC error body of §4.5
// (code 1003, id null) and a Retry-After hint (§5.4 item 5).
func writeBusyJSON(w http.ResponseWriter, message string) {
	body, err := json.Marshal(hostapi.ErrorResponse(json.RawMessage("null"),
		hostapi.NewError(hostapi.ErrCodeBusy, message)))
	if err != nil {
		writePlain(w, http.StatusTooManyRequests, "too many requests")
		return
	}
	w.Header().Set("Retry-After", "1")
	writeJSONBytes(w, http.StatusTooManyRequests, body)
}

// isJSONContentType reports whether the request carries application/json or the
// accepted application/json-rpc media type (§4.1). Parameters such as charset
// are allowed.
func isJSONContentType(r *http.Request) bool {
	ct := r.Header.Get("Content-Type")
	if ct == "" {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return false
	}
	return mediaType == "application/json" || mediaType == "application/json-rpc"
}
