// This file implements the host's lifecycle: construction, binding the local
// endpoint, the accept loop, shutdown and the on-disk footprint
// (spec-host-standard-interface §5.1, §6.4).
//
// The transport owns no protocol state. A connection's lifetime is a lease in
// the manager; a session's events are a subscription in the manager; shutdown is
// the manager's Shutdown. What is left here is socket plumbing plus the one
// thing only the transport can do: turning "the host is going away" into a
// closed listener, a written server.shutdown frame and a clean state directory.
package hostserver

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/roberChen/pigo/internal/diag"
	"github.com/roberChen/pigo/internal/hostapi"
	"github.com/roberChen/pigo/internal/hosthttp"
	"github.com/roberChen/pigo/internal/hostmanager"
	"github.com/roberChen/pigo/internal/hostpath"
)

const (
	// defaultWriteGrace bounds one outbound frame write. A client that stopped
	// reading would otherwise block its writer goroutine until the pipe drained.
	// Only a connection whose write blocks that long is closed (§5.1).
	defaultWriteGrace = 2 * time.Second
	// defaultWriteQueueItems is the bounded outbound queue of one connection: a
	// slow consumer feels back-pressure here and never in the manager.
	defaultWriteQueueItems = 256
	// handlerShutdownGrace bounds how long shutdown waits for in-flight request
	// handlers and connection writers to finish once the clients are cut off.
	handlerShutdownGrace = 5 * time.Second
	// shutdownReplyMargin is added to the manager's session close grace when
	// shutdown waits for an in-flight host.shutdown reply. The reply is only
	// produced once every session finished finalizing, so cutting the connection
	// at the close grace would turn a clean shutdown into a read error on the
	// client (`pigo serve stop`).
	shutdownReplyMargin = 5 * time.Second
	// shutdownFlushGrace bounds the final flush of already-queued frames (the
	// server.shutdown notification, the last response) before the sockets are
	// closed.
	shutdownFlushGrace = 1 * time.Second
	// probeTimeout bounds the liveness dial that refuses a second host.
	probeTimeout = 200 * time.Millisecond
)

// Config controls a host server. The zero value is usable once Factory is set:
// every field that has a protocol default is filled from hostapi or the manager.
type Config struct {
	// Dir is the state directory (socket, token, state file). Empty uses
	// DefaultDir().
	Dir string
	// Socket overrides the endpoint; empty derives it from Dir.
	Socket string
	// SpecFactory builds the runtime behind each session. Required: the
	// transport never assembles a provider or a tool registry itself. The name
	// mirrors the manager's SpecFactory seam; it is not the retired
	// hostserver.Factory type.
	SpecFactory hostmanager.SpecFactory

	// SessionsDir is the session store directory. Empty uses the default store.
	SessionsDir string
	// Daemon records whether the host was started detached; host.status reports
	// it.
	Daemon bool
	// Build is the version string reported to clients ("dev" from source).
	Build string
	// Approve is --approve: local socket sessions skip the permission prompt for
	// side-effect tools whose directory is trusted. It applies to local socket
	// sessions only, which is all this transport serves.
	Approve bool
	// PermissionTimeout bounds how long a tool permission request waits for its
	// owning client. Zero uses the protocol default; a negative value waits
	// until the client answers or the turn is cancelled.
	PermissionTimeout time.Duration
	// AskTimeout bounds an ask.request; zero uses the protocol default.
	AskTimeout time.Duration
	// StartupCwd is the host's startup directory: the empty-cwd fallback and the
	// default cwd allowlist (§5.4). Empty uses the process working directory.
	StartupCwd string
	// RestrictLocalCwd applies AllowedCwds to local socket clients too.
	RestrictLocalCwd bool
	// AllowedCwds is the cwd allowlist; empty means the startup cwd.
	AllowedCwds []string

	// Limits is the hello.limits object (§4.2). The zero value uses
	// hostapi.DefaultLimits(); MaxFrameBytes is the NDJSON line cap and Batch is
	// the batch cap.
	Limits hostapi.Limits
	// ReconnectGrace, SessionCloseGrace, HistorySnapshotTTL, StateDebounce and
	// SweepInterval are the manager knobs passed through; zero uses the
	// manager's defaults.
	ReconnectGrace     time.Duration
	SessionCloseGrace  time.Duration
	HistorySnapshotTTL time.Duration
	StateDebounce      time.Duration
	SweepInterval      time.Duration
	ControlQueueItems  int
	ControlQueueBytes  int

	// WriteGrace bounds one frame write to a client. Zero uses 2s.
	WriteGrace time.Duration
	// WriteQueueItems bounds a connection's outbound queue. Zero uses 256.
	WriteQueueItems int
	// Diagf receives diagnostics. Nil uses diag.Diagf (silent unless PIGO_DEBUG).
	Diagf func(format string, args ...any)

	// HTTPAddr is --http: the address the HTTP + SSE transport listens on
	// (§5.2). Empty (the default) leaves HTTP disabled and the host serves only
	// the local endpoint. A port of 0 lets the kernel pick a free port, which is
	// published in the state file's http block. A non-loopback address needs
	// both HTTPAllowRemote and TLS, otherwise Listen fails.
	HTTPAddr string
	// HTTPAllowRemote is --http-allow-remote: it permits binding a non-loopback
	// address, and only together with TLS (§5.4 item 1).
	HTTPAllowRemote bool
	// HTTPTLSCertFile / HTTPTLSKeyFile are --http-tls-cert / --http-tls-key.
	// Both must be set together; either one absent means plaintext.
	HTTPTLSCertFile string
	HTTPTLSKeyFile  string
	// HTTPAllowedOrigins is --http-cors-origins: the exact cross-origin
	// allowlist. Empty means no cross-origin request is accepted.
	HTTPAllowedOrigins []string
	// HTTPInvokeAllow is --http-invoke-allow: the command allowlist for
	// session.invoke on HTTP (§5.4 item 4). Empty grants no invoke.
	HTTPInvokeAllow []string
	// HTTPAllowShell is --http-allow-shell: the second switch /sh needs. A shell
	// command also has to be in HTTPInvokeAllow, and /trust is never invokable.
	HTTPAllowShell bool
	// HTTPDenySideEffects is --http-deny-side-effects: HTTP sessions may only
	// run read_only tools, even with an owner's approval (§5.4 item 4).
	HTTPDenySideEffects bool
	// HTTPTokenFile is --http-token-file: an existing owner token file to read
	// and permission-check instead of generating <Dir>/http.token.
	HTTPTokenFile string
	// HTTPTokenRole is --http-token-role: "owner" (default) or "observer" for
	// the main token, for a single-token read-only deployment.
	HTTPTokenRole string
	// HTTPObserverTokenFile is --http-observer-token-file: an existing observer
	// token file; when empty the host generates <Dir>/http.observer.token.
	HTTPObserverTokenFile string
	// HTTPObserverHistory is --http-observer-history: it grants the observer
	// role the history capability (session.history only).
	HTTPObserverHistory bool
	// EventTicketTTL caps the lifetime of an SSE event ticket (§5.2
	// host.issueEventTicket). Zero uses the protocol default (10m).
	EventTicketTTL time.Duration
}

// ErrAlreadyRunning reports that another host owns the endpoint.
type ErrAlreadyRunning struct {
	PID int
}

func (e *ErrAlreadyRunning) Error() string {
	if e.PID > 0 {
		return fmt.Sprintf("a pigo host is already running (pid %d)", e.PID)
	}
	return "a pigo host is already running"
}

// Server is a running host.
type Server struct {
	cfg    Config
	dir    string
	socket string

	mgr *hostmanager.Manager

	ln    net.Listener
	token string
	// http is the optional HTTP + SSE listener (§5.2). It is nil unless
	// Config.HTTPAddr was set, and it is created in Listen after the local
	// endpoint is bound so a failure there can still clean the whole footprint
	// up. It owns its own listener; the manager owns every request behind it.
	http *hosthttp.Server
	// lock is the state directory's single-instance lock, held from Listen until
	// cleanup removed the host's files. It serializes concurrent starts and keeps
	// a dying host's cleanup from unlinking a new host's socket (§5.1).
	lock *hostpath.FileLock

	mu    sync.Mutex
	conns map[*conn]struct{}

	// down is set once shutdown began; new requests answer ERR_CLOSED and the
	// accept loop stops. downCh is the same signal for the goroutines waiting on
	// it.
	down     atomic.Bool
	downOnce sync.Once
	downCh   chan struct{}
	// hookDone is closed when the manager's shutdown hook finished queueing the
	// shutdown frames. cleanup waits for it so it can never cut a socket before
	// the server.shutdown notification was queued for it.
	hookDone chan struct{}

	// tasks tracks in-flight request handlers, subscription drains and
	// connection writers, so shutdown can bound its wait for them. It is not a
	// sync.WaitGroup because a reader may still register a task while shutdown
	// is already waiting.
	tasks taskGroup
	// shutdownRPCs counts host.shutdown handlers whose reply has not reached the
	// wire yet (see waitShutdownReply).
	shutdownRPCs atomic.Int32

	// done is closed once cleanup finished and the host's files are gone.
	done chan struct{}
}

// NewServer validates cfg and builds the host and its manager. Listen must be
// called before Serve.
func NewServer(cfg Config) (*Server, error) {
	if cfg.SpecFactory == nil {
		return nil, errors.New("host: Config.SpecFactory is required")
	}
	dir := cfg.Dir
	if dir == "" {
		dir = DefaultDir()
	}
	if dir == "" {
		return nil, errors.New("host: cannot resolve the state directory (set PIGO_HOME)")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("host: create state dir: %w", err)
	}
	socket := cfg.Socket
	if socket == "" {
		socket = SocketPath(dir)
	}
	if cfg.WriteGrace <= 0 {
		cfg.WriteGrace = defaultWriteGrace
	}
	if cfg.WriteQueueItems <= 0 {
		cfg.WriteQueueItems = defaultWriteQueueItems
	}
	if cfg.Diagf == nil {
		cfg.Diagf = diag.Diagf
	}
	s := &Server{
		cfg:      cfg,
		dir:      dir,
		socket:   socket,
		conns:    make(map[*conn]struct{}),
		downCh:   make(chan struct{}),
		hookDone: make(chan struct{}),
		done:     make(chan struct{}),
	}
	mgr, err := hostmanager.New(hostmanager.Config{
		SessionsDir:        cfg.SessionsDir,
		Factory:            cfg.SpecFactory,
		Limits:             cfg.Limits,
		ReconnectGrace:     cfg.ReconnectGrace,
		SessionCloseGrace:  cfg.SessionCloseGrace,
		HistorySnapshotTTL: cfg.HistorySnapshotTTL,
		StateDebounce:      cfg.StateDebounce,
		ControlQueueItems:  cfg.ControlQueueItems,
		ControlQueueBytes:  cfg.ControlQueueBytes,
		SweepInterval:      cfg.SweepInterval,
		PID:                os.Getpid(),
		Build:              cfg.Build,
		Daemon:             cfg.Daemon,
		Socket:             socket,
		StartupCwd:         cfg.StartupCwd,
		AllowedCwds:        cfg.AllowedCwds,
		RestrictLocalCwd:   cfg.RestrictLocalCwd,
		Approve:            cfg.Approve,
		// The HTTP capabilities are manager policy, not transport plumbing: the
		// command allowlist, the shell switch and the deny-side-effects policy
		// are enforced where the session is created and driven (§5.4 item 4).
		InvokeAllow:     cfg.HTTPInvokeAllow,
		AllowShell:      cfg.HTTPAllowShell,
		DenySideEffects: cfg.HTTPDenySideEffects,
		EventTicketTTL:  cfg.EventTicketTTL,
		// A local socket connection is a trusted local client: it may list the
		// configured provider's models.
		ModelFetch:        true,
		PermissionTimeout: cfg.PermissionTimeout,
		AskTimeout:        cfg.AskTimeout,
		Diagf:             cfg.Diagf,
		OnServerShutdown:  s.onServerShutdown,
	})
	if err != nil {
		return nil, err
	}
	s.mgr = mgr
	return s, nil
}

// Socket returns the bound endpoint path (valid after Listen).
func (s *Server) Socket() string { return s.socket }

// Dir returns the state directory.
func (s *Server) Dir() string { return s.dir }

// Listen binds the endpoint and publishes the token and state files. It refuses
// to start when another live host owns the state directory: an OS advisory lock
// held for the host's whole lifetime serializes concurrent starts (a probe alone
// races two processes into unlinking and binding the same endpoint), and a
// stale socket left by a crashed host is removed (see probeExisting). A leftover
// lock file without a holder does not block startup.
func (s *Server) Listen() error {
	lock, err := lockDir(s.dir)
	if err != nil {
		if errLockHeld(err) {
			return &ErrAlreadyRunning{PID: s.statePID()}
		}
		return fmt.Errorf("host: lock %s: %w", s.dir, err)
	}
	s.mu.Lock()
	s.lock = lock
	s.mu.Unlock()
	fail := func(err error) error {
		s.releaseLock()
		return err
	}
	if probeExisting(s.socket, probeTimeout) {
		return fail(&ErrAlreadyRunning{PID: s.statePID()})
	}
	// Only remove an endpoint when the platform proves it is stale. A timeout or
	// a permission failure is not evidence that a live listener may be unlinked.
	if !canCleanEndpoint(s.socket) {
		return fail(fmt.Errorf("host: cannot verify endpoint %s", s.socket))
	}
	cleanEndpoint(s.socket)
	// The transport restricts the endpoint to its owner (socket mode on POSIX, a
	// one-ACE pipe DACL on Windows); the token is the explicit second factor for
	// a same-user process that found it.
	ln, err := listen(s.socket)
	if err != nil {
		// A second bind on an existing name is "already running", not a raw
		// transport error. On Windows it is also the common startup race:
		// probeExisting dials, and a named pipe only accepts a connection while
		// its owner is in Accept (Serve), so a host that has bound the pipe but
		// not reached Serve yet probes as dead.
		if endpointInUse(err) {
			return fail(&ErrAlreadyRunning{PID: s.statePID()})
		}
		return fail(fmt.Errorf("host: listen %s: %w", s.socket, err))
	}
	token, err := NewToken()
	if err != nil {
		_ = ln.Close()
		return fail(err)
	}
	if err := WriteToken(s.dir, token); err != nil {
		_ = ln.Close()
		return fail(err)
	}
	// The HTTP listener starts before the state file is published: the file
	// carries the address the kernel actually bound, which only the listener
	// knows (§5.2). A failure here leaves nothing behind — the footprint is
	// cleaned exactly as it would be after a shutdown.
	if s.cfg.HTTPAddr != "" {
		hs, herr := hosthttp.New(hosthttp.Config{
			Manager:           s.mgr,
			Addr:              s.cfg.HTTPAddr,
			Dir:               s.dir,
			TokenFile:         s.cfg.HTTPTokenFile,
			TokenRole:         s.cfg.HTTPTokenRole,
			ObserverTokenFile: s.cfg.HTTPObserverTokenFile,
			ObserverHistory:   s.cfg.HTTPObserverHistory,
			AllowRemote:       s.cfg.HTTPAllowRemote,
			TLSCertFile:       s.cfg.HTTPTLSCertFile,
			TLSKeyFile:        s.cfg.HTTPTLSKeyFile,
			AllowedOrigins:    s.cfg.HTTPAllowedOrigins,
			Diagf:             s.cfg.Diagf,
		})
		if herr != nil {
			_ = ln.Close()
			s.cleanupFiles()
			return fail(fmt.Errorf("host: http: %w", herr))
		}
		if herr := hs.Start(); herr != nil {
			_ = hs.Close()
			_ = ln.Close()
			s.cleanupFiles()
			return fail(fmt.Errorf("host: http: %w", herr))
		}
		s.http = hs
	}
	if err := s.publishState(); err != nil {
		if s.http != nil {
			_ = s.http.Close()
			s.http = nil
		}
		_ = ln.Close()
		s.cleanupFiles()
		return fail(err)
	}
	s.token = token
	s.ln = ln
	return nil
}

// releaseLock drops the single-instance lock (idempotent).
func (s *Server) releaseLock() {
	s.mu.Lock()
	lock := s.lock
	s.lock = nil
	s.mu.Unlock()
	if lock != nil {
		if err := lock.Release(); err != nil {
			s.cfg.Diagf("host: release state lock: %v", err)
		}
	}
}

// publishState publishes the informational state file ({pid, version, startedAt,
// socket, http?}) that `serve status` falls back to when no host answers. The
// http block appears only when the HTTP transport is enabled, and it carries the
// effective listener (never a token or a lease).
func (s *Server) publishState() error {
	st := State{
		PID:       os.Getpid(),
		Version:   Version,
		StartedAt: s.mgr.Config().StartedAt,
		Socket:    s.socket,
	}
	if s.http != nil {
		scheme := s.http.Scheme()
		st.HTTP = &hostpath.HTTPInfo{
			Addr:   s.http.Addr(),
			Scheme: scheme,
			TLS:    scheme == "https",
		}
	}
	if err := writeState(s.dir, st); err != nil {
		return fmt.Errorf("host: write state: %w", err)
	}
	return nil
}

// HTTPAddr returns the bound HTTP listen address (host:port), or "" when the
// HTTP transport is disabled. After Listen it is the address the kernel picked,
// so a configured port of 0 resolves to a real one.
func (s *Server) HTTPAddr() string {
	if s.http == nil {
		return ""
	}
	return s.http.Addr()
}

// HTTPScheme returns "http" or "https" for the HTTP listener, or "" when the
// HTTP transport is disabled.
func (s *Server) HTTPScheme() string {
	if s.http == nil {
		return ""
	}
	return s.http.Scheme()
}

// OwnerTokenPath returns the HTTP owner token file path: the configured
// --http-token-file, the generated <Dir>/http.token, or "" when HTTP is disabled
// or the token was injected. The token value itself is never exposed.
func (s *Server) OwnerTokenPath() string {
	if s.http == nil {
		return ""
	}
	return s.http.OwnerTokenPath()
}

// ObserverTokenPath returns the HTTP observer token file path, or "" when HTTP
// is disabled or the observer token was injected.
func (s *Server) ObserverTokenPath() string {
	if s.http == nil {
		return ""
	}
	return s.http.ObserverTokenPath()
}

// statePID is the pid another host reported in the state file, or 0.
func (s *Server) statePID() int {
	if st, err := ReadState(s.dir); err == nil {
		return st.PID
	}
	return 0
}

// Serve accepts connections until ctx is cancelled or the host is shut down. It
// is safe to call after Listen only.
//
// Serve does not return until the shutdown finished removing the host's files:
// a caller that exits the process as soon as the listener closes would leave
// socket, token and state behind.
func (s *Server) Serve(ctx context.Context) error {
	if s.ln == nil {
		return errors.New("host: Serve called before Listen")
	}
	// A cancelled ctx is the signal path: it runs the same shutdown as
	// host.shutdown, with the reason the client sees in server.shutdown.
	stop := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			s.Shutdown(hostapi.ShutdownReasonSignal)
		case <-s.downCh:
		case <-stop:
		}
	}()
	defer close(stop)

	var serveErr error
	for {
		nc, err := s.ln.Accept()
		if err != nil {
			if s.down.Load() || ctx.Err() != nil {
				break
			}
			serveErr = fmt.Errorf("host: accept: %w", err)
			s.Shutdown(hostapi.ShutdownReasonShutdown)
			break
		}
		if s.down.Load() {
			// Accepted after the decision to stop: the client must see a closed
			// connection, not a lease on a host that is going away.
			_ = nc.Close()
			break
		}
		s.startConn(nc)
	}
	s.cleanup()
	return serveErr
}

// Shutdown asks the host to stop: sessions are cancelled and persisted, the
// listener closes, clients are told and the host's files are removed. It is
// idempotent and safe to call from a request handler, a signal watcher or a
// test. Serve returns once the cleanup finished; Wait blocks until then.
func (s *Server) Shutdown(reason string) {
	if reason == "" {
		reason = hostapi.ShutdownReasonShutdown
	}
	// The manager owns the order (§6.4): control frame, session finalization,
	// lease and subscription release. The transport only reacts to
	// OnServerShutdown and to the accept loop ending.
	s.mgr.Shutdown(context.Background(), reason)
}

// Wait blocks until shutdown cleanup has finished: the endpoint, token and state
// files are gone and in-flight work had its bounded window.
func (s *Server) Wait() { <-s.done }

// onServerShutdown is the manager's shutdown hook (§6.4 step 1): it runs right
// after the server.shutdown frame was published to every session hub and before
// any session is cancelled. Stopping the listener here is what makes "stop
// accepting new work" true while the sessions are still draining — a
// finalization that blocks past the close grace must not keep the endpoint
// answering.
func (s *Server) onServerShutdown(reason string) {
	s.downOnce.Do(func() {
		defer close(s.hookDone)
		s.down.Store(true)
		close(s.downCh)
		// A connection with no subscription (it detached, or it never resumed a
		// session) has no hub to deliver the frame, so the transport tells it.
		// Connections that do have a subscription already got the frame from
		// their hub; sending it twice would make the client print the reason
		// twice for one shutdown.
		//
		// The frames are queued before the listener closes: closing it wakes the
		// accept loop, and the cleanup that follows must not cut a socket whose
		// notification is still on its way.
		line := shutdownFrame(reason)
		for _, c := range s.snapshotConns() {
			if c.drainCount() == 0 {
				_ = c.notify(line)
			}
		}
		if s.ln != nil {
			_ = s.ln.Close()
		}
	})
}

// cleanup is the transport's half of shutdown: let an in-flight host.shutdown
// reply reach its client, cut the remaining connections, wait a bounded time for
// their handlers and writers, and only then remove the host's files.
func (s *Server) cleanup() {
	// The shutdown hook queues the last frames and closes the listener; wait for
	// it to finish before flushing and cutting the connections.
	select {
	case <-s.hookDone:
	case <-time.After(shutdownFlushGrace):
		s.cfg.Diagf("host: shutdown hook did not finish in time")
	}
	// Wait for the manager to finish cancelling and persisting every session
	// before anything is cut: the connections stay open while a client's
	// host.shutdown reply is still on its way, and the state files stay until the
	// last transcript write landed (§6.4, TC-LIFE-001).
	s.waitManagerShutdown()
	s.waitShutdownReply()
	conns := s.snapshotConns()
	// What is already queued — the server.shutdown frame, the last response —
	// gets a bounded chance to reach the client before the socket is cut.
	flushConns(conns, shutdownFlushGrace)
	for _, c := range conns {
		c.close()
	}
	ctx, cancel := context.WithTimeout(context.Background(), handlerShutdownGrace)
	defer cancel()
	if err := s.tasks.wait(ctx); err != nil {
		s.cfg.Diagf("host: %d task(s) still running after shutdown grace", s.tasks.count())
	}
	// The HTTP listener drains last and must finish before the files go: its
	// SSE streams are what carry server.shutdown / session.closed to a remote
	// client, and its own tokens are part of the footprint removed below. The
	// manager already released every lease and finalized every session (the
	// wait above), so this only bounds the HTTP server's graceful shutdown
	// (§5.2, §6.4).
	if s.http != nil {
		s.http.Wait()
	}
	// Remove the host's files first, then release the single-instance lock: a new
	// host may only claim the directory once this host's footprint is gone, and a
	// dying host can then no longer unlink the new host's socket (§5.1).
	s.cleanupFiles()
	s.releaseLock()
	close(s.done)
}

// flushConns waits, bounded by grace, until every connection wrote what was
// already queued for it. A client that stopped reading holds up only its own
// flush; the grace caps the total wait.
func flushConns(conns []*conn, grace time.Duration) {
	if len(conns) == 0 {
		return
	}
	done := make(chan struct{})
	var wg sync.WaitGroup
	for _, c := range conns {
		wg.Add(1)
		go func(c *conn) {
			defer wg.Done()
			_ = c.flush()
		}(c)
	}
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(grace):
	}
}

// waitManagerShutdown waits until the manager's Shutdown returned — every
// session finalized and persisted — bounded by the close grace plus the reply
// margin. On the signal path (Manager.ShutdownDone covers both that and the
// host.shutdown rpc) there is no reply to wait for, so without this the cleanup
// would remove the state directory while a session's Host.Close was still
// writing its transcript (§6.4, TC-LIFE-001).
//
// Waiting here cannot deadlock the host.shutdown RPC path: that handler runs the
// manager shutdown and answers only afterwards, and the connection is still open
// and draining while this waits. waitShutdownReply then covers the reply.
func (s *Server) waitManagerShutdown() {
	grace := s.mgr.Config().SessionCloseGrace + shutdownReplyMargin
	if grace <= 0 {
		grace = shutdownReplyMargin
	}
	deadline := time.NewTimer(grace)
	defer deadline.Stop()
	select {
	case <-s.mgr.ShutdownDone():
	case <-deadline.C:
		s.cfg.Diagf("host: manager shutdown did not finish within %s", grace)
	}
}

// waitShutdownReply waits until every host.shutdown handler wrote its reply, or
// the grace elapsed. Nothing to wait for when shutdown was triggered by a signal
// or a local Shutdown call.
func (s *Server) waitShutdownReply() {
	if s.shutdownRPCs.Load() == 0 {
		return
	}
	grace := s.mgr.Config().SessionCloseGrace + shutdownReplyMargin
	deadline := time.Now().Add(grace)
	for s.shutdownRPCs.Load() > 0 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
}

// startConn registers one accepted connection and starts its reader.
func (s *Server) startConn(nc net.Conn) {
	c := newConn(s, nc)
	s.mu.Lock()
	s.conns[c] = struct{}{}
	s.mu.Unlock()
	go c.serve()
}

// unregisterConn drops a closed connection.
func (s *Server) unregisterConn(c *conn) {
	s.mu.Lock()
	delete(s.conns, c)
	s.mu.Unlock()
}

// snapshotConns copies the live connection set.
func (s *Server) snapshotConns() []*conn {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*conn, 0, len(s.conns))
	for c := range s.conns {
		out = append(out, c)
	}
	return out
}

// taskGroup counts in-flight goroutines. It exists instead of sync.WaitGroup
// because a connection's reader may still register a request handler while
// shutdown is already waiting for the counter to reach zero, which is a
// documented misuse of WaitGroup.
type taskGroup struct {
	mu   sync.Mutex
	n    int
	idle chan struct{}
}

// add registers one task.
func (g *taskGroup) add() {
	g.mu.Lock()
	if g.n == 0 {
		g.idle = make(chan struct{})
	}
	g.n++
	g.mu.Unlock()
}

// done retires one task.
func (g *taskGroup) done() {
	g.mu.Lock()
	g.n--
	if g.n == 0 && g.idle != nil {
		close(g.idle)
	}
	g.mu.Unlock()
}

// count reports the number of running tasks.
func (g *taskGroup) count() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.n
}

// wait blocks until no task is running or ctx is done.
func (g *taskGroup) wait(ctx context.Context) error {
	for {
		g.mu.Lock()
		if g.n == 0 {
			g.mu.Unlock()
			return nil
		}
		ch := g.idle
		g.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
